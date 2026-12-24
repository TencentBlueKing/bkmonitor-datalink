// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package storage

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/remote"
)

const (
	relationKeyA = "__name__=apm_service_with_apm_service_instance_relation,bk_biz_id=2,apm_application_name=app,apm_service_name=svc-a,apm_service_instance_name=192.0.2.1:8080"
	relationKeyB = "__name__=apm_service_with_apm_service_instance_relation,bk_biz_id=2,apm_application_name=app,apm_service_name=svc-b,apm_service_instance_name=192.0.2.2:8080"
	relationKeyC = "__name__=apm_service_with_apm_service_instance_relation,bk_biz_id=2,apm_application_name=app,apm_service_name=svc-c,apm_service_instance_name=192.0.2.3:8080"
)

// relationSeriesA/B/C are the label sets a relation key is written with: every pair of the key, __name__ included.
var (
	relationSeriesA = map[string]string{
		"__name__": "apm_service_with_apm_service_instance_relation", "bk_biz_id": "2", "apm_application_name": "app",
		"apm_service_name": "svc-a", "apm_service_instance_name": "192.0.2.1:8080",
	}
	relationSeriesB = map[string]string{
		"__name__": "apm_service_with_apm_service_instance_relation", "bk_biz_id": "2", "apm_application_name": "app",
		"apm_service_name": "svc-b", "apm_service_instance_name": "192.0.2.2:8080",
	}
	relationSeriesC = map[string]string{
		"__name__": "apm_service_with_apm_service_instance_relation", "bk_biz_id": "2", "apm_application_name": "app",
		"apm_service_name": "svc-c", "apm_service_instance_name": "192.0.2.3:8080",
	}
)

// recordingWriter records every write request. When release is set, each write
// announces itself on entered and then waits until release is closed.
type recordingWriter struct {
	mu      sync.Mutex
	writes  []prompb.WriteRequest
	entered chan struct{}
	release chan struct{}
}

func (w *recordingWriter) WriteBatch(_ context.Context, _ string, req prompb.WriteRequest) error {
	if w.release != nil {
		w.entered <- struct{}{}
		<-w.release
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, req)
	return nil
}

func (w *recordingWriter) snapshot() []prompb.WriteRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]prompb.WriteRequest(nil), w.writes...)
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestMetricHandler(t *testing.T, dataId string, ttl, interval time.Duration, w metricsWriter) (*MetricDimensionsHandler, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := newMetricDimensionHandler(ctx, dataId, w, MetricConfigOptions{
		relationMetricMemDuration: ttl,
		relationMetricInterval:    interval,
		flowMetricMemDuration:     time.Hour,
		flowMetricBuckets:         []float64{1e6, math.MaxFloat64},
	})
	return h, cancel
}

func useClock(h *MetricDimensionsHandler, start time.Time) *fakeClock {
	c := &fakeClock{t: start}
	h.relationMetricDimensions.now = c.Now
	return c
}

func observeRelations(h *MetricDimensionsHandler, keys ...string) {
	h.Add(PrometheusStorageData{Kind: PromRelationMetric, Value: keys})
}

func labelsKey(labels []prompb.Label) string {
	pairs := make([]string, 0, len(labels))
	for _, l := range labels {
		pairs = append(pairs, l.Name+"="+l.Value)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

func mapKey(m map[string]string) string {
	pairs := make([]string, 0, len(m))
	for k, v := range m {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	return strings.Join(pairs, ",")
}

// samplesOf returns the samples written in req for the series with exactly the given labels.
func samplesOf(req prompb.WriteRequest, want map[string]string) []prompb.Sample {
	var res []prompb.Sample
	key := mapKey(want)
	for _, s := range req.Timeseries {
		if labelsKey(s.Labels) == key {
			res = append(res, s.Samples...)
		}
	}
	return res
}

func samplesInAll(reqs []prompb.WriteRequest, want map[string]string) []prompb.Sample {
	var res []prompb.Sample
	for _, req := range reqs {
		res = append(res, samplesOf(req, want)...)
	}
	return res
}

func selfMetricValue(t *testing.T, name, dataId string) (float64, bool) {
	t.Helper()
	mfs, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() != "data_id" || lp.GetValue() != dataId {
					continue
				}
				if m.GetGauge() != nil {
					return m.GetGauge().GetValue(), true
				}
				return m.GetCounter().GetValue(), true
			}
		}
	}
	return 0, false
}

const (
	aliveKeyMetric   = "bmw_apm_pre_calc_relation_metric_alive_key_count"
	expiredKeyMetric = "bmw_apm_pre_calc_relation_metric_expired_key_total"
)

// A relation that keeps being observed is written once in every interval, stamped with the collect time.
func TestRelationMetricWrittenEveryIntervalWhileObserved(t *testing.T) {
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, "relation-every-interval", 3*time.Minute, time.Minute, w)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := useClock(h, t0)

	observeRelations(h, relationKeyA)
	for i := 1; i <= 6; i++ {
		clock.Advance(30 * time.Second)
		observeRelations(h, relationKeyA)
		clock.Advance(30 * time.Second)
		h.cleanUpAndReport(h.relationMetricDimensions)

		writes := w.snapshot()
		require.Len(t, writes, i)
		last := writes[i-1]
		require.Len(t, last.Timeseries, 1, "cycle %d", i)
		assert.Equal(t,
			[]prompb.Sample{{Value: 1, Timestamp: t0.Add(time.Duration(i) * time.Minute).UnixMilli()}},
			samplesOf(last, relationSeriesA), "cycle %d", i)
	}
}

// A relation not observed for longer than ttl is dropped and not written again; one never observed is never written.
func TestRelationMetricDroppedAfterTTLWithoutObservation(t *testing.T) {
	const dataId = "relation-expire"
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, dataId, 3*time.Minute, time.Minute, w)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := useClock(h, t0)

	observeRelations(h, relationKeyA, relationKeyB)
	for i := 1; i <= 6; i++ {
		clock.Advance(30 * time.Second)
		observeRelations(h, relationKeyA)
		clock.Advance(30 * time.Second)
		h.cleanUpAndReport(h.relationMetricDimensions)
	}

	writes := w.snapshot()
	require.Len(t, writes, 6)
	for i, req := range writes {
		cycle := i + 1
		assert.Len(t, samplesOf(req, relationSeriesA), 1, "A in cycle %d", cycle)
		// B was last observed at t0: kept while t0 >= now-ttl (cycles 1..3), dropped afterwards.
		if cycle <= 3 {
			assert.Len(t, samplesOf(req, relationSeriesB), 1, "B in cycle %d", cycle)
		} else {
			assert.Empty(t, samplesOf(req, relationSeriesB), "B in cycle %d", cycle)
		}
	}
	assert.Empty(t, samplesInAll(writes, relationSeriesC), "C was never observed")

	alive, ok := selfMetricValue(t, aliveKeyMetric, dataId)
	require.True(t, ok)
	assert.Equal(t, float64(1), alive)
	expired, ok := selfMetricValue(t, expiredKeyMetric, dataId)
	require.True(t, ok)
	assert.Equal(t, float64(1), expired)
}

func TestRelationMetricNeverObservedNotWritten(t *testing.T) {
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, "relation-never-observed", 3*time.Minute, time.Minute, w)
	clock := useClock(h, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	clock.Advance(time.Minute)
	h.cleanUpAndReport(h.relationMetricDimensions)
	observeRelations(h, relationKeyA)
	clock.Advance(time.Minute)
	h.cleanUpAndReport(h.relationMetricDimensions)

	writes := w.snapshot()
	require.Len(t, writes, 2)
	assert.Empty(t, writes[0].Timeseries, "nothing observed, nothing written")
	require.Len(t, writes[1].Timeseries, 1)
	assert.Len(t, samplesOf(writes[1], relationSeriesA), 1)
}

// A ttl shorter than the interval is raised to the interval, so every observed relation is written at least once.
func TestRelationMetricTTLShorterThanIntervalUsesInterval(t *testing.T) {
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, "relation-short-ttl", 10*time.Second, time.Minute, w)
	assert.Equal(t, time.Minute, h.relationMetricDimensions.Ttl())
	assert.Equal(t, time.Minute, h.relationMetricDimensions.Interval())
	clock := useClock(h, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	observeRelations(h, relationKeyA)
	clock.Advance(time.Minute)
	h.cleanUpAndReport(h.relationMetricDimensions)
	clock.Advance(time.Minute)
	h.cleanUpAndReport(h.relationMetricDimensions)

	writes := w.snapshot()
	require.Len(t, writes, 2)
	assert.Len(t, samplesOf(writes[0], relationSeriesA), 1, "written in the first interval after it was observed")
	assert.Empty(t, samplesOf(writes[1], relationSeriesA), "dropped once not observed for longer than the interval")
}

// An interval that is unset, negative or below 1s (a bare 60 is read as 60ns) falls back to 1m.
func TestRelationMetricIntervalBelowMinimumUsesDefault(t *testing.T) {
	cases := []struct {
		name     string
		interval time.Duration
		want     time.Duration
	}{
		{"unset", 0, time.Minute},
		{"negative", -time.Second, time.Minute},
		{"bare number read as nanoseconds", 60, time.Minute},
		{"below one second", 999 * time.Millisecond, time.Minute},
		{"one second", time.Second, time.Second},
		{"configured", 30 * time.Second, 30 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := newTestMetricHandler(t, "relation-interval-floor", 10*time.Minute, c.interval, &recordingWriter{})
			assert.Equal(t, c.want, h.relationMetricDimensions.Interval())
			assert.Equal(t, 10*time.Minute, h.relationMetricDimensions.Ttl())
		})
	}
}

// The remote write runs outside every lock Add uses: Add returns while a write is still in flight.
func TestMetricHandlerAddNotBlockedByRemoteWrite(t *testing.T) {
	w := &recordingWriter{entered: make(chan struct{}, 16), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(w.release) }) }
	t.Cleanup(release)
	h, _ := newTestMetricHandler(t, "relation-add-during-write", 10*time.Minute, time.Minute, w)

	observeRelations(h, relationKeyA)
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		h.cleanUpAndReport(h.relationMetricDimensions)
	}()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("remote write was not started")
	}

	addDone := make(chan struct{})
	go func() {
		defer close(addDone)
		observeRelations(h, relationKeyB)
		h.Add(PrometheusStorageData{Kind: PromFlowMetric, Value: map[string]*FlowMetricRecordStats{
			"__name__=apm_service_to_apm_service_flow,from_apm_service_name=svc-a,to_apm_service_name=svc-b": {DurationValues: []float64{5}},
		}})
	}()
	select {
	case <-addDone:
	case <-time.After(2 * time.Second):
		release()
		t.Fatal("Add blocked while a remote write was in flight")
	}

	release()
	<-writeDone
	h.cleanUpAndReport(h.relationMetricDimensions)
	writes := w.snapshot()
	require.Len(t, writes, 2)
	assert.Len(t, samplesOf(writes[1], relationSeriesA), 1)
	assert.Len(t, samplesOf(writes[1], relationSeriesB), 1, "the relation added during the write is kept")
}

// LoopCollect writes relations every interval, not every ttl.
func TestMetricHandlerLoopCollectUsesInterval(t *testing.T) {
	w := &recordingWriter{}
	h, cancel := newTestMetricHandler(t, "relation-loop", time.Hour, time.Second, w)
	observeRelations(h, relationKeyA)

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		h.LoopCollect(h.relationMetricDimensions)
	}()

	deadline := time.Now().Add(6 * time.Second)
	for len(samplesInAll(w.snapshot(), relationSeriesA)) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-loopDone

	writes := w.snapshot()
	require.GreaterOrEqual(t, len(writes), 3, "expected a write every 1s within 6s")
	for i, req := range writes {
		assert.Len(t, samplesOf(req, relationSeriesA), 1, "write %d", i)
	}
}

// Close writes every alive relation exactly once, even when a second worker closes while the first is writing.
func TestMetricHandlerCloseWritesAliveRelationsOnce(t *testing.T) {
	const dataId = "relation-close"
	w := &recordingWriter{entered: make(chan struct{}, 16), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(w.release) }) }
	t.Cleanup(release)
	h, _ := newTestMetricHandler(t, dataId, 10*time.Minute, time.Minute, w)

	observeRelations(h, relationKeyA, relationKeyB)
	var wg sync.WaitGroup
	closeAsync := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.Close()
		}()
	}
	closeAsync()
	select {
	case <-w.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not write")
	}
	closeAsync()
	time.Sleep(300 * time.Millisecond)
	release()
	wg.Wait()

	writes := w.snapshot()
	assert.Len(t, samplesInAll(writes, relationSeriesA), 1)
	assert.Len(t, samplesInAll(writes, relationSeriesB), 1)
	alive, ok := selfMetricValue(t, aliveKeyMetric, dataId)
	require.True(t, ok)
	assert.Equal(t, float64(0), alive, "a closed handler no longer counts as alive")
}

// Flow metrics keep their behaviour: aggregated per window, written once, then reset.
func TestFlowMetricWrittenOncePerWindow(t *testing.T) {
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, "flow-window", 10*time.Minute, time.Minute, w)
	assert.Equal(t, time.Hour, h.flowMetricCollector.Interval())

	h.Add(PrometheusStorageData{Kind: PromFlowMetric, Value: map[string]*FlowMetricRecordStats{
		"__name__=apm_service_to_apm_service_flow,from_apm_service_name=svc-a,to_apm_service_name=svc-b": {DurationValues: []float64{5, 7}},
	}})
	h.cleanUpAndReport(h.flowMetricCollector)
	h.cleanUpAndReport(h.flowMetricCollector)

	writes := w.snapshot()
	require.Len(t, writes, 2)
	base := map[string]string{"from_apm_service_name": "svc-a", "to_apm_service_name": "svc-b"}
	with := func(name string) map[string]string {
		m := map[string]string{"__name__": name}
		for k, v := range base {
			m[k] = v
		}
		return m
	}
	count := samplesOf(writes[0], with("apm_service_to_apm_service_flow_count"))
	require.Len(t, count, 1)
	assert.Equal(t, float64(2), count[0].Value)
	sum := samplesOf(writes[0], with("apm_service_to_apm_service_flow_sum"))
	require.Len(t, sum, 1)
	assert.Equal(t, float64(12), sum[0].Value)
	assert.Empty(t, writes[1].Timeseries, "flow data is reset after each window")
}

// Calls are counted in the minute they started, whatever minute they are written in, and by the services at both ends
// only. What is written later for the same minute adds to it.
func TestCallCountWrittenInTheMinuteOfTheCalls(t *testing.T) {
	const minute = int64(1_797_953_040)
	key := func(spanName, failed string) string {
		return "__name__=apm_service_to_apm_service_flow,from_span_name=" + spanName +
			",from_apm_service_name=svc-a,from_apm_application_name=app,from_apm_service_category=http,from_apm_service_kind=service" +
			",from_apm_service_span_kind=3,from_span_http_status_code=200,to_span_name=" + spanName +
			",to_apm_service_name=svc-b,to_apm_application_name=app,to_apm_service_category=http,to_apm_service_kind=service" +
			",to_span_http_status_code=200,from_span_error=" + failed + ",to_span_error=false"
	}
	series := func(failed string) map[string]string {
		return map[string]string{
			"__name__":              "apm_service_to_apm_service_call_count",
			"from_apm_service_name": "svc-a", "from_apm_application_name": "app", "from_apm_service_category": "http",
			"from_apm_service_kind": "service", "from_span_error": failed,
			"to_apm_service_name": "svc-b", "to_apm_application_name": "app", "to_apm_service_category": "http",
			"to_apm_service_kind": "service", "to_span_error": "false",
		}
	}
	w := &recordingWriter{}
	h, _ := newTestMetricHandler(t, "call-count", 10*time.Minute, time.Minute, w)
	clock := &fakeClock{t: time.UnixMilli(minute*1000 + 96_131)}
	h.flowMetricCollector.now = clock.Now
	observe := func(stats map[string]*FlowMetricRecordStats) {
		h.Add(PrometheusStorageData{Kind: PromFlowMetric, Value: stats})
	}

	observe(map[string]*FlowMetricRecordStats{
		key("GET, by id", "false"): {DurationValues: []float64{1, 1}, CallCounts: map[int64]int{minute: 2}},
		key("POST", "false"):       {DurationValues: []float64{1, 1}, CallCounts: map[int64]int{minute: 1, minute + 60: 1}},
	})
	observe(map[string]*FlowMetricRecordStats{key("POST", "true"): {DurationValues: []float64{1}, CallCounts: map[int64]int{minute: 1}}})
	h.cleanUpAndReport(h.flowMetricCollector)
	for range 3 { // rounds are a minute apart to the millisecond
		clock.Advance(time.Minute)
		observe(map[string]*FlowMetricRecordStats{key("GET", "false"): {DurationValues: []float64{1}, CallCounts: map[int64]int{minute: 1}}})
		h.cleanUpAndReport(h.flowMetricCollector)
	}

	perMinute := map[int64]float64{}
	seen := map[int64]bool{}
	for _, sample := range samplesInAll(w.snapshot(), series("false")) {
		assert.False(t, seen[sample.Timestamp], "a write at the time of another replaces it")
		seen[sample.Timestamp] = true
		perMinute[sample.Timestamp/60_000*60] += sample.Value
	}
	assert.Equal(t, map[int64]float64{minute: 3 + 3, minute + 60: 1}, perMinute)
	failed := samplesInAll(w.snapshot(), series("true"))
	require.Len(t, failed, 1)
	assert.Equal(t, float64(1), failed[0].Value)
}

// Also when the clock of the services is ahead, or the calls are hours old.
func TestCallCountTimestampsDifferWithinTheirMinute(t *testing.T) {
	const minute = int64(1_797_953_040)
	written := map[int64]time.Duration{}
	for delay := -5 * time.Minute; delay <= 48*time.Hour; delay += time.Minute {
		at := callCountTimestamp(minute, time.Unix(minute, 0).Add(delay))
		assert.Greater(t, at, minute*1000, "written %s later", delay)
		assert.Less(t, at, (minute+60)*1000, "written %s later", delay)
		assert.NotContains(t, written, at, "written %s later", delay)
		written[at] = delay
	}
}

// Hold the relation request open while the receiver reads the flow batch and
// drops its response. The sender cannot infer whether that batch was stored.
func TestMetricHandlerConcurrentFlowLostResponse(t *testing.T) {
	relationStarted := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var received []prompb.WriteRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		raw, err := snappy.Decode(nil, body)
		if !assert.NoError(t, err) {
			return
		}
		var req prompb.WriteRequest
		if !assert.NoError(t, req.Unmarshal(raw)) {
			return
		}
		mu.Lock()
		received = append(received, req)
		first := len(received) == 1
		mu.Unlock()
		if first {
			close(relationStarted)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else if len(samplesOf(req, relationSeriesA)) == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	writer := remote.NewPrometheusWriterClient("test", server.URL, nil)
	defer writer.Close(context.Background())
	h, _ := newTestMetricHandler(t, "lost-response", 10*time.Minute, time.Minute, writer)
	defer h.relationMetricDimensions.reset()
	observeRelations(h, relationKeyA)
	h.Add(PrometheusStorageData{Kind: PromFlowMetric, Value: map[string]*FlowMetricRecordStats{
		"__name__=apm_service_to_apm_service_flow,from_apm_service_name=svc-a,to_apm_service_name=svc-b": {
			DurationValues: []float64{5, 7},
			CallCounts:     map[int64]int{1_797_953_040: 2},
		},
	}})
	const failed = "bmw_apm_pre_calc_operate_storage_failed"
	before, _ := selfMetricValue(t, failed, h.dataId)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.cleanUpAndReport(h.relationMetricDimensions)
	}()
	select {
	case <-relationStarted:
	case <-done:
		t.Fatal("relation request failed to reach receiver")
	}
	h.cleanUpAndReport(h.flowMetricCollector)
	close(release)
	<-done
	h.cleanUpAndReport(h.flowMetricCollector)
	h.cleanUpAndReport(h.relationMetricDimensions)
	after, _ := selfMetricValue(t, failed, h.dataId)
	require.Equal(t, before+1, after)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, received, 3)
	require.Len(t, samplesInAll(received, relationSeriesA), 2)
	for _, name := range []string{ApmServiceFlow + "_count", ApmServiceCallCount} {
		samples := samplesOf(received[1], map[string]string{"__name__": name, "from_apm_service_name": "svc-a", "to_apm_service_name": "svc-b"})
		require.Len(t, samples, 1, name)
		require.Equal(t, 2.0, samples[0].Value)
	}
}
