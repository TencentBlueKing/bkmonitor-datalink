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
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/prometheus/prompb"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// InstanceType
const (
	ApmService = "apm_service"
	System     = "system"
	Pod        = "pod"
)

// MetricsName
const (
	ApmServiceInstanceRelation = "apm_service_with_apm_service_instance_relation"
	ApmServicePodRelation      = "apm_service_instance_with_pod_relation"
	ApmServiceSystemRelation   = "apm_service_instance_with_system_relation"

	ApmServiceFlow = "apm_service_to_apm_service_flow"
	// ApmServiceCallCount counts the calls of ApmServiceFlow in the minute they started. ApmServiceFlow is stamped with
	// the time it is written, minutes after the calls: a trace has to be complete before its calls are known.
	ApmServiceCallCount  = "apm_service_to_apm_service_call_count"
	SystemApmServiceFlow = "system_to_apm_service_flow"
	ApmServiceSystemFlow = "apm_service_to_system_flow"
	SystemFlow           = "system_to_system_flow"

	InstanceErrorFlow = "instance_to_instance_error_flow"

	PodToPodFlow    = "pod_to_pod_flow"
	PodToSystemFlow = "pod_to_system_flow"
	SystemToPodFlow = "system_to_pod_flow"
)

// Flow metrics category and kind
const (
	CategoryHttp       = "http"
	CategoryDb         = "db"
	CategoryMessaging  = "messaging"
	KindService        = "service"
	KindComponent      = "component"
	KindVirtualService = "virtualService"
	KindCustomService  = "remote_service"
)

type MetricCollector interface {
	Observe(value any)
	Collect() prompb.WriteRequest
	Ttl() time.Duration
	// Interval is how often the collector is collected and written out.
	Interval() time.Duration
}

func dimensionKeyToNameAndLabel(dimensionKey string, ignoreName bool) (string, []prompb.Label) {
	pairs := strings.Split(dimensionKey, ",")
	var labels []prompb.Label
	var name string
	for _, pair := range pairs {
		composition := strings.Split(pair, "=")
		if len(composition) == 2 {
			label := prompb.Label{Name: composition[0], Value: composition[1]}
			if !ignoreName || composition[0] != "__name__" {
				labels = append(labels, label)
			}
			if composition[0] == "__name__" {
				name = composition[1]
			}
		}
	}
	return name, labels
}

type FlowMetricRecordStats struct {
	DurationValues []float64
	// CallCounts is the number of calls by the minute they started, unix seconds. Set for ApmServiceFlow only.
	CallCounts map[int64]int
}

// callCountLabels are the labels ApmServiceCallCount keeps of ApmServiceFlow: which services call each other, and
// whether either end failed. Without the span names and status codes it has a small part of the series.
var callCountLabels = map[string]struct{}{
	"from_apm_service_name":     {},
	"from_apm_application_name": {},
	"from_apm_service_category": {},
	"from_apm_service_kind":     {},
	"from_span_error":           {},
	"to_apm_service_name":       {},
	"to_apm_application_name":   {},
	"to_apm_service_category":   {},
	"to_apm_service_kind":       {},
	"to_span_error":             {},
}

func callCountDimensionKey(flowDimensionKey string) string {
	var kept []string
	for _, pair := range strings.Split(flowDimensionKey, ",") {
		name, _, _ := strings.Cut(pair, "=")
		if _, ok := callCountLabels[name]; ok {
			kept = append(kept, pair)
		}
	}
	return strings.Join(kept, ",")
}

type callCountKey struct {
	dimensionKey string
	minute       int64
}

// callCountTimestamp places what is written at now for a minute inside that minute, in milliseconds.
// The calls of a minute are written over several rounds, and each write needs a timestamp of its own to be added up
// rather than replace the one before. Rounds are a minute apart to the millisecond, so the time within the minute is
// the same for all of them; the delay is not. An hour of delay is scaled to the minute, and the next starts it again.
// The start of the minute is left out: a range that ends there holds it.
func callCountTimestamp(minute int64, now time.Time) int64 {
	const offsets = 59_999
	start := minute * 1000
	offset := (now.UnixMilli() - start) / 60 % offsets
	if offset < 0 { // the clock is behind that of the services
		offset += offsets
	}
	return start + 1 + offset
}

type flowMetricStats struct {
	FlowDurationMax, FlowDurationMin, FlowDurationSum, FlowDurationCount float64
	FlowDurationBucket                                                   []float64
}

type flowMetricsCollector struct {
	mu  sync.Mutex
	ttl time.Duration

	data       map[string]*flowMetricStats
	callCounts map[callCountKey]int
	buckets    []float64
	now        func() time.Time
}

func (c *flowMetricsCollector) Ttl() time.Duration { return c.ttl }

// Interval flow metrics are aggregated per window and written once per window.
func (c *flowMetricsCollector) Interval() time.Duration { return c.ttl }

func (c *flowMetricsCollector) Observe(value any) {
	c.mu.Lock()
	defer c.mu.Unlock()

	mapping := value.(map[string]*FlowMetricRecordStats)
	for dimensionKey, v := range mapping {
		for _, duration := range v.DurationValues {
			s, exist := c.data[dimensionKey]
			if !exist {
				s = &flowMetricStats{
					FlowDurationMax:    math.SmallestNonzeroFloat64,
					FlowDurationMin:    math.MaxFloat64,
					FlowDurationBucket: make([]float64, len(c.buckets)),
				}
			}

			s.FlowDurationCount++
			s.FlowDurationSum += duration

			if s.FlowDurationMax < duration {
				s.FlowDurationMax = duration
			}

			if s.FlowDurationMin > duration {
				s.FlowDurationMin = duration
			}

			for i := 0; i < len(c.buckets); i++ {
				if c.buckets[i] >= duration {
					s.FlowDurationBucket[i]++
				}
			}

			c.data[dimensionKey] = s
		}
		if len(v.CallCounts) > 0 {
			key := callCountDimensionKey(dimensionKey)
			for minute, count := range v.CallCounts {
				c.callCounts[callCountKey{dimensionKey: key, minute: minute}] += count
			}
		}
	}
}

func (c *flowMetricsCollector) Collect() prompb.WriteRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := c.convert()
	c.data = make(map[string]*flowMetricStats)
	c.callCounts = make(map[callCountKey]int)
	return res
}

func (c *flowMetricsCollector) convert() prompb.WriteRequest {
	if len(c.data) == 0 {
		return prompb.WriteRequest{}
	}

	copyLabels := func(labels []prompb.Label, extra int) []prompb.Label {
		newLabels := make([]prompb.Label, len(labels), len(labels)+extra)
		copy(newLabels, labels)
		return newLabels
	}
	series := make([]prompb.TimeSeries, 0, len(c.data)*(4+len(c.buckets))+len(c.callCounts))

	now := c.now()
	ts := now.UnixMilli()
	for key, stats := range c.data {
		name, labels := dimensionKeyToNameAndLabel(key, true)

		series = append(series, prompb.TimeSeries{
			Labels:  append(copyLabels(labels, 1), prompb.Label{Name: "__name__", Value: name + "_min"}),
			Samples: []prompb.Sample{{Value: stats.FlowDurationMin, Timestamp: ts}},
		})

		series = append(series, prompb.TimeSeries{
			Labels:  append(copyLabels(labels, 1), prompb.Label{Name: "__name__", Value: name + "_max"}),
			Samples: []prompb.Sample{{Value: stats.FlowDurationMax, Timestamp: ts}},
		})

		series = append(series, prompb.TimeSeries{
			Labels:  append(copyLabels(labels, 1), prompb.Label{Name: "__name__", Value: name + "_sum"}),
			Samples: []prompb.Sample{{Value: stats.FlowDurationSum, Timestamp: ts}},
		})

		series = append(series, prompb.TimeSeries{
			Labels:  append(copyLabels(labels, 1), prompb.Label{Name: "__name__", Value: name + "_count"}),
			Samples: []prompb.Sample{{Value: stats.FlowDurationCount, Timestamp: ts}},
		})

		for i := 0; i < len(stats.FlowDurationBucket); i++ {
			le := strconv.FormatFloat(c.buckets[i], 'f', -1, 64)
			if c.buckets[i] == math.MaxFloat64 {
				le = "+Inf"
			}
			series = append(series, prompb.TimeSeries{
				Labels: append(
					copyLabels(labels, 2), []prompb.Label{
						{Name: "__name__", Value: name + "_bucket"},
						{Name: "le", Value: le},
					}...),
				Samples: []prompb.Sample{{Value: stats.FlowDurationBucket[i], Timestamp: ts}},
			})
		}
	}

	for key, count := range c.callCounts {
		_, labels := dimensionKeyToNameAndLabel(key.dimensionKey, true)
		series = append(series, prompb.TimeSeries{
			Labels:  append(labels, prompb.Label{Name: "__name__", Value: ApmServiceCallCount}),
			Samples: []prompb.Sample{{Value: float64(count), Timestamp: callCountTimestamp(key.minute, now)}},
		})
	}

	return prompb.WriteRequest{Timeseries: series}
}

func newFlowMetricCollector(buckets []float64, ttl time.Duration) *flowMetricsCollector {
	return &flowMetricsCollector{
		ttl:        ttl,
		data:       make(map[string]*flowMetricStats),
		callCounts: make(map[callCountKey]int),
		buckets:    buckets,
		now:        time.Now,
	}
}

const (
	// defaultRelationMetricInterval is used when the relation report interval is unset or invalid.
	defaultRelationMetricInterval = time.Minute
	// minRelationMetricInterval rejects mistyped intervals, e.g. a bare 60 is read as 60ns.
	minRelationMetricInterval = time.Second
)

type relationEntry struct {
	lastSeen time.Time
	labels   []prompb.Label
}

// relationMetricsCollector writes every relation observed within the last ttl once per interval.
// A relation that has not been observed for longer than ttl is dropped.
type relationMetricsCollector struct {
	mu       sync.Mutex
	data     map[string]*relationEntry
	ttl      time.Duration
	interval time.Duration
	dataId   string
	now      func() time.Time

	// reportedAlive is this collector's contribution to the per-dataId alive key gauge.
	reportedAlive int
}

func (r *relationMetricsCollector) Ttl() time.Duration { return r.ttl }

func (r *relationMetricsCollector) Interval() time.Duration { return r.interval }

func (r *relationMetricsCollector) Observe(value any) {
	keys := value.([]string)
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range keys {
		if e, exist := r.data[s]; exist {
			e.lastSeen = now
			continue
		}
		_, labels := dimensionKeyToNameAndLabel(s, false)
		r.data[s] = &relationEntry{lastSeen: now, labels: labels}
	}
}

// Collect drops relations not observed within ttl and returns one point for each remaining relation.
func (r *relationMetricsCollector) Collect() prompb.WriteRequest {
	now := r.now()
	edge := now.Add(-r.ttl)

	r.mu.Lock()
	alive := make([][]prompb.Label, 0, len(r.data))
	expired := 0
	for dimensionKey, e := range r.data {
		if e.lastSeen.Before(edge) {
			monitorLogger.Debugf("[RelationMetricsCollector] key: %s expired, last seen: %s", dimensionKey, e.lastSeen)
			delete(r.data, dimensionKey)
			expired++
			continue
		}
		alive = append(alive, e.labels)
	}
	aliveDelta := len(alive) - r.reportedAlive
	r.reportedAlive = len(alive)
	r.mu.Unlock()

	metrics.AddApmRelationMetricAliveKeyCount(r.dataId, aliveDelta)
	metrics.AddApmRelationMetricExpiredKeyTotal(r.dataId, expired)

	if len(alive) == 0 {
		return prompb.WriteRequest{}
	}
	// labels are never modified after the entry is created, so they are shared with the request.
	ts := now.UnixMilli()
	series := make([]prompb.TimeSeries, 0, len(alive))
	for _, labels := range alive {
		series = append(series, prompb.TimeSeries{
			Labels:  labels,
			Samples: []prompb.Sample{{Value: 1, Timestamp: ts}},
		})
	}
	return prompb.WriteRequest{Timeseries: series}
}

// reset drops all relations and withdraws this collector from the alive key gauge.
func (r *relationMetricsCollector) reset() {
	r.mu.Lock()
	aliveDelta := -r.reportedAlive
	r.reportedAlive = 0
	r.data = make(map[string]*relationEntry)
	r.mu.Unlock()

	metrics.AddApmRelationMetricAliveKeyCount(r.dataId, aliveDelta)
}

func newRelationMetricCollector(dataId string, ttl, interval time.Duration) *relationMetricsCollector {
	if interval < minRelationMetricInterval {
		monitorLogger.Warnf(
			"[RelationMetricsCollector] dataId: %s interval %s is shorter than %s, use default %s",
			dataId, interval, minRelationMetricInterval, defaultRelationMetricInterval,
		)
		interval = defaultRelationMetricInterval
	}
	// A relation must outlive one report cycle, otherwise it could expire before it is ever written.
	if ttl < interval {
		monitorLogger.Warnf(
			"[RelationMetricsCollector] dataId: %s ttl %s is shorter than interval %s, use %s as ttl",
			dataId, ttl, interval, interval,
		)
		ttl = interval
	}
	return &relationMetricsCollector{
		data:     make(map[string]*relationEntry),
		ttl:      ttl,
		interval: interval,
		dataId:   dataId,
		now:      time.Now,
	}
}
