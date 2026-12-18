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
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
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
