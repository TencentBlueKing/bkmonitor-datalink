// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package window

import (
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/storage"
)

func TestMetricsHandleResult(t *testing.T) {
	dataId := "12345"
	appKey := core.AppKey{BkBizId: "2", AppName: "testApp"}
	p := initialProcessor(t, dataId, true)

	t.Run("single-trace", func(t *testing.T) {
		actual := runMetricCase(p, "single.json")
		expected := []storage.SaveRequest{
			{
				Target: storage.Prometheus,
				Data: storage.PrometheusStorageData{
					AppKey: appKey,
					Kind:   storage.PromRelationMetric,
					Value:  sortedLabels(fileExceptToTypeInstance("single-expect-metrics.json", "list").([]string)),
				},
			},
		}
		assert.Equal(t, expected, actual)
	})

	t.Run("complex-trace", func(t *testing.T) {
		actual := runMetricCase(p, "complex.json")
		expected := []storage.SaveRequest{
			{
				Target: storage.Prometheus,
				Data: storage.PrometheusStorageData{
					AppKey: appKey,
					Kind:   storage.PromRelationMetric,
					Value:  sortedLabels(fileExceptToTypeInstance("complex-expect-metrics-relation.json", "list").([]string)),
				},
			},
			{
				Target: storage.Prometheus,
				Data: storage.PrometheusStorageData{
					AppKey: appKey,
					Kind:   storage.PromFlowMetric,
					Value:  sortedLabels(fileExceptToTypeInstance("complex-expect-metrics-flow.json", "list").([]string)),
				},
			},
		}
		assert.Equal(t, expected, actual)
	})
}

func TestDynamicRelationFlowMetric(t *testing.T) {
	dataId := "12345"
	p := initialProcessor(t, dataId, true)
	p.metricProcessor.dynamicRelationFlowReportEnabled = true

	actual := runMetricCase(p, "complex.json")
	prefix := "__name__=" + storage.SystemFlow + ",from_bk_target_ip="
	for _, request := range actual {
		data, ok := request.Data.(storage.PrometheusStorageData)
		if !ok || data.Kind != storage.PromRelationMetric {
			continue
		}
		for _, label := range prometheusLabels(data.Value) {
			if !strings.HasPrefix(label, prefix) {
				continue
			}
			parts := strings.Split(label, ",")
			if assert.Len(t, parts, 3) {
				assert.NotEmpty(t, strings.TrimPrefix(parts[1], "from_bk_target_ip="))
				assert.NotEmpty(t, strings.TrimPrefix(parts[2], "to_bk_target_ip="))
			}
			return
		}
	}
	t.Fatalf("dynamic relation metric request not found")
}

func TestDynamicRelationPodToPodDoesNotEmitSystemEdges(t *testing.T) {
	processor := &MetricProcessor{baseInfo: core.BaseInfo{AppName: "app"}}
	labels := make([]string, 0)
	metricCount := make(map[string]int)
	pairs := [2]Node{
		{
			StandardSpan: StandardSpan{Collections: packSpanCollections(map[string]string{
				core.K8sNamespace.DisplayKey(): "default",
			})},
		},
		{
			StandardSpan: StandardSpan{Collections: packSpanCollections(map[string]string{
				core.K8sNamespace.DisplayKey(): "default",
			})},
		},
	}

	processor.addDynamicRelationFlowMetrics(
		&labels,
		metricCount,
		pairs,
		"caller",
		"callee",
		"BCS-K8S-00001",
		"BCS-K8S-00001",
		"caller-pod",
		"callee-pod",
		"192.0.2.1",
		"192.0.2.2",
	)

	assert.Contains(t, labels, "__name__=pod_to_pod_flow,from_bcs_cluster_id=BCS-K8S-00001,from_namespace=default,from_pod=caller-pod,to_bcs_cluster_id=BCS-K8S-00001,to_namespace=default,to_pod=callee-pod")
	assert.NotContains(t, metricCount, storage.PodToSystemFlow)
	assert.NotContains(t, metricCount, storage.SystemToPodFlow)
	assert.NotContains(t, metricCount, storage.SystemFlow)
}

func TestDynamicRelationIncompletePodDoesNotBecomeSystem(t *testing.T) {
	for _, tc := range []struct {
		name            string
		callerNamespace string
		calleeNamespace string
	}{
		{name: "callee missing namespace", callerNamespace: "default"},
		{name: "caller missing namespace", calleeNamespace: "default"},
		{name: "both missing namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processor := &MetricProcessor{baseInfo: core.BaseInfo{AppName: "app"}}
			labels := make([]string, 0)
			metricCount := make(map[string]int)
			pairs := [2]Node{
				{StandardSpan: StandardSpan{Collections: packSpanCollections(map[string]string{core.K8sNamespace.DisplayKey(): tc.callerNamespace})}},
				{StandardSpan: StandardSpan{Collections: packSpanCollections(map[string]string{core.K8sNamespace.DisplayKey(): tc.calleeNamespace})}},
			}

			processor.addDynamicRelationFlowMetrics(
				&labels, metricCount, pairs, "caller", "callee",
				"BCS-K8S-00001", "BCS-K8S-00001", "caller-pod", "callee-pod",
				"192.0.2.1", "192.0.2.2",
			)

			assert.NotContains(t, metricCount, storage.PodToPodFlow)
			assert.NotContains(t, metricCount, storage.PodToSystemFlow)
			assert.NotContains(t, metricCount, storage.SystemToPodFlow)
			assert.NotContains(t, metricCount, storage.SystemFlow)
		})
	}
}

func TestServiceInstanceSystemRelationHostIP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		resourceIP any
		hostIP     any
		attrIP     any
		kind       core.SpanKind
		wantIP     string
	}{
		{name: "server attribute only", kind: core.KindServer, attrIP: "192.0.2.1", wantIP: "192.0.2.1"},
		{name: "client attribute alone is not local host", kind: core.KindClient, attrIP: "192.0.2.1"},
		{name: "resource wins", kind: core.KindServer, resourceIP: "192.0.2.2", attrIP: "192.0.2.1", wantIP: "192.0.2.2"},
		{name: "client resource IP remains valid", kind: core.KindClient, resourceIP: "192.0.2.2", wantIP: "192.0.2.2"},
		{name: "empty resource falls back", kind: core.KindServer, resourceIP: "", hostIP: "192.0.2.3", attrIP: "192.0.2.1", wantIP: "192.0.2.3"},
		{name: "empty resource fields fall back to server attribute", kind: core.KindServer, resourceIP: "", hostIP: "", attrIP: "192.0.2.1", wantIP: "192.0.2.1"},
		{name: "missing IP produces no system relation", kind: core.KindServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := map[string]any{"service.name": "service", "bk.instance.id": "instance"}
			if tc.resourceIP != nil {
				resource["net.host.ip"] = tc.resourceIP
			}
			if tc.hostIP != nil {
				resource["host.ip"] = tc.hostIP
			}
			attributes := map[string]any{}
			if tc.attrIP != nil {
				attributes["net.host.ip"] = tc.attrIP
			}
			graph := NewDiGraph()
			graph.AddNode(Node{StandardSpan: ToStandardSpan(Span{
				TraceId: "trace", SpanId: "span", SpanName: "operation",
				Resource: resource, Attributes: attributes, Kind: int(tc.kind),
			})})
			receiver := make(chan storage.SaveRequest, 1)
			processor := MetricProcessor{baseInfo: core.BaseInfo{BkBizId: "2", AppName: "app"}}
			processor.findSpanMetric(receiver, graph)
			request := <-receiver
			labels := request.Data.(storage.PrometheusStorageData).Value.([]string)
			var systemRelation string
			for _, label := range labels {
				if strings.HasPrefix(label, "__name__="+storage.ApmServiceSystemRelation+",") {
					systemRelation = label
					break
				}
			}
			if tc.wantIP == "" {
				assert.Empty(t, systemRelation)
			} else {
				assert.Contains(t, systemRelation, "bk_target_ip="+tc.wantIP)
			}
		})
	}
}

// Every edge counts a call of a trace once, in the minute its caller started, also when the trace comes back with later
// spans: the stored spans are then added to the graph again, those that just arrived among them.
func TestCallsCountedOnceInTheMinuteTheyStarted(t *testing.T) {
	const minute = 1_797_953_040
	span := func(id, parent, service string, kind core.SpanKind, second int, attributes map[string]any) StandardSpan {
		start := (minute + second) * 1e6
		return ToStandardSpan(Span{
			TraceId: "trace", SpanId: id, ParentSpanId: parent, SpanName: "operation",
			Resource: map[string]any{"service.name": service}, Attributes: attributes,
			Kind: int(kind), StartTime: start, EndTime: start + 1,
		})
	}
	first := []StandardSpan{
		span("web-1", "", "web", core.KindServer, 1, nil),
		span("web-2", "web-1", "web", core.KindClient, 59, nil),
		span("api-1", "web-2", "api", core.KindServer, 61, nil), // starts a minute after its caller
		span("api-2", "api-1", "api", core.KindClient, 62, map[string]any{"db.system": "mysql"}),
		span("api-3", "api-1", "api", core.KindClient, 63, map[string]any{"peer.service": "pay"}),
		span("api-4", "api-1", "api", core.KindClient, 64, nil), // nobody reports its other end, so far
		span("api-6", "api-1", "api", core.KindProducer, 65, map[string]any{"messaging.system": "kafka"}),
		span("api-7", "api-1", "api", core.KindClient, 67, map[string]any{"db.system": "redis", "peer.service": "cache"}),
		span("job-2", "", "job", core.KindConsumer, 66, map[string]any{"messaging.system": "kafka"}),
	}
	later := []StandardSpan{
		span("api-5", "api-1", "api", core.KindClient, 180, nil),
		span("job-1", "api-5", "job", core.KindServer, 181, nil),
		span("stock-1", "api-4", "stock", core.KindServer, 182, nil), // the other end of a call that came before
	}
	processor := MetricProcessor{baseInfo: core.BaseInfo{BkBizId: "2", AppName: "app"}, customServiceDiscoverType: MatchFromSpan}
	counted := func(arrived, stored []StandardSpan) map[string]map[int64]int {
		graph := NewDiGraph()
		for _, item := range arrived {
			graph.AddNode(Node{StandardSpan: item})
		}
		for _, item := range stored {
			item.fromHistory = true
			graph.AddNode(Node{StandardSpan: item})
		}
		graph.RefreshEdges()
		receiver := make(chan storage.SaveRequest, 10)
		processor.ToMetrics(receiver, graph)
		res := make(map[string]map[int64]int)
		for _, request := range drainSaveRequests(receiver, len(receiver)) {
			stats, _ := request.Data.(storage.PrometheusStorageData).Value.(map[string]*storage.FlowMetricRecordStats)
			for key, item := range stats {
				labels := make(map[string]string)
				for _, label := range strings.Split(key, ",") {
					name, value, _ := strings.Cut(label, "=")
					labels[name] = value
				}
				for at, count := range item.CallCounts {
					edge := labels["from_apm_service_name"] + ">" + labels["to_apm_service_name"]
					if res[edge] == nil {
						res[edge] = make(map[int64]int)
					}
					res[edge][at-minute] += count
				}
			}
		}
		return res
	}

	assert.Equal(t, map[string]map[int64]int{
		"web-bk_vServiceCaller>web": {0: 1},
		"web>api":                   {0: 1},
		"api>api-mysql":             {60: 1},
		"api>http:pay":              {60: 1},
		"api>api-bk_vServiceCallee": {60: 1},
		"api>api-kafka":             {60: 1},
		"api>api-redis":             {60: 1},
		"api>http:cache":            {60: 1},
		"job-kafka>job":             {60: 1},
	}, counted(first, nil))
	assert.Equal(t, map[string]map[int64]int{"api>job": {180: 1}, "api>stock": {60: 1}}, counted(later, append(append([]StandardSpan(nil), first...), later...)))

	// Each subtest is a separate trace history. ES can see a span before its batch reaches the worker.
	x, caller, callee, next := first[0], first[1], first[2], first[3]
	edge := func(arrived, stored []StandardSpan) int {
		return counted(arrived, stored)["web>api"][0]
	}
	for _, tc := range []struct {
		name      string
		firstRead []StandardSpan
	}{
		{"ordinary late parent", []StandardSpan{x, callee}},
		{"parent already in ES", []StandardSpan{x, caller, callee}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processor = MetricProcessor{customServiceDiscoverType: MatchFromSpan}
			edge([]StandardSpan{x}, nil)
			n := edge([]StandardSpan{callee}, tc.firstRead)
			n += edge([]StandardSpan{caller}, []StandardSpan{x, caller, callee})
			assert.Equal(t, 1, n)
			assert.Zero(t, edge([]StandardSpan{next}, []StandardSpan{caller, callee}))
		})
	}
	t.Run("lookup throttled then restored", func(t *testing.T) {
		processor = MetricProcessor{customServiceDiscoverType: MatchFromSpan}
		assert.Zero(t, edge([]StandardSpan{caller}, nil))
		assert.Zero(t, edge([]StandardSpan{callee}, nil))
		assert.Equal(t, 1, edge([]StandardSpan{next}, []StandardSpan{caller, callee, next}))
		assert.Zero(t, edge([]StandardSpan{x}, []StandardSpan{caller, callee}))
	})
	t.Run("history alone cannot prove a missed pair", func(t *testing.T) {
		processor = MetricProcessor{customServiceDiscoverType: MatchFromSpan}
		assert.Zero(t, edge([]StandardSpan{next}, []StandardSpan{caller, callee}))
	})
	t.Run("both ends redelivered after an unmatched callee", func(t *testing.T) {
		processor = MetricProcessor{customServiceDiscoverType: MatchFromSpan}
		assert.Zero(t, edge([]StandardSpan{callee}, nil))
		assert.Equal(t, 1, edge([]StandardSpan{caller, callee}, nil))
		assert.Zero(t, edge([]StandardSpan{next}, []StandardSpan{caller, callee}))
		assert.Zero(t, edge([]StandardSpan{caller, callee}, nil))
	})
	t.Run("ordinary complete calls use no cross-batch state", func(t *testing.T) {
		processor = MetricProcessor{customServiceDiscoverType: MatchFromSpan}
		assert.Equal(t, 1, edge([]StandardSpan{caller, callee}, nil))
		assert.Nil(t, processor.splitCalls.pairs)
	})
}

func TestSplitCalls(t *testing.T) {
	parent := StandardSpan{TraceId: "a", SpanId: "client", fromHistory: true}
	child := StandardSpan{TraceId: "a", SpanId: "server", ParentSpanId: "client"}
	var calls splitCalls
	claimed := make(chan bool, 16)
	for i := 0; i < cap(claimed); i++ {
		go func() { claimed <- calls.claim(parent, child) }()
	}
	n := 0
	for i := 0; i < cap(claimed); i++ {
		if <-claimed {
			n++
		}
	}
	assert.Equal(t, 1, n)
	calls.pending(child) // an overlapping batch cannot revert a counted pair
	assert.False(t, calls.claim(parent, child))
	child.SpanId = "server2"
	assert.True(t, calls.claim(parent, child))
	child.TraceId, parent.TraceId = "b", "b"
	assert.True(t, calls.claim(parent, child))

	child.SpanId = "missing"
	calls.pending(child)
	for i := 0; i < core.SpanMaxSize; i++ {
		other := child
		other.SpanId = strconv.Itoa(i)
		calls.pending(other)
	}
	assert.Equal(t, core.SpanMaxSize, calls.pairs.Len())
	child.fromHistory = true
	assert.False(t, calls.claim(parent, child))
	// After eviction a fresh end with a historical peer is indistinguishable from first delivery.
	child.SpanId, child.fromHistory = "server2", false
	assert.True(t, calls.claim(parent, child))
}

func runMetricCase(p Processor, traceFileName string) []storage.SaveRequest {
	event := fileTracesToEvent(traceFileName)
	resultChan := make(chan storage.SaveRequest, 1000)
	p.PreProcess(resultChan, event)
	return normalizePrometheusRequests(drainSaveRequests(resultChan, len(resultChan)))
}

func drainSaveRequests(resultChan chan storage.SaveRequest, count int) []storage.SaveRequest {
	requests := make([]storage.SaveRequest, 0, count)
	for i := 0; i < count; i++ {
		requests = append(requests, <-resultChan)
	}
	return requests
}

func normalizePrometheusRequests(requests []storage.SaveRequest) []storage.SaveRequest {
	grouped := make(map[core.AppKey]map[int][]string)
	for _, request := range requests {
		if request.Target != storage.Prometheus {
			continue
		}
		data := request.Data.(storage.PrometheusStorageData)
		if grouped[data.AppKey] == nil {
			grouped[data.AppKey] = make(map[int][]string)
		}
		grouped[data.AppKey][data.Kind] = append(grouped[data.AppKey][data.Kind], prometheusLabels(data.Value)...)
	}

	normalized := make([]storage.SaveRequest, 0, len(grouped))
	for appKey, byKind := range grouped {
		kinds := make([]int, 0, len(byKind))
		for kind := range byKind {
			kinds = append(kinds, kind)
		}
		sort.Ints(kinds)
		for _, kind := range kinds {
			normalized = append(normalized, storage.SaveRequest{
				Target: storage.Prometheus,
				Data: storage.PrometheusStorageData{
					AppKey: appKey,
					Kind:   kind,
					Value:  sortedLabels(byKind[kind]),
				},
			})
		}
	}

	sort.Slice(normalized, func(i, j int) bool {
		left := normalized[i].Data.(storage.PrometheusStorageData)
		right := normalized[j].Data.(storage.PrometheusStorageData)
		if left.AppKey != right.AppKey {
			if left.AppKey.BkBizId != right.AppKey.BkBizId {
				return left.AppKey.BkBizId < right.AppKey.BkBizId
			}
			return left.AppKey.AppName < right.AppKey.AppName
		}
		return left.Kind < right.Kind
	})
	return normalized
}

func prometheusLabels(value any) []string {
	switch v := value.(type) {
	case []string:
		return append([]string(nil), v...)
	case map[string]*storage.FlowMetricRecordStats:
		labels := make([]string, 0, len(v))
		for label := range v {
			labels = append(labels, label)
		}
		return labels
	default:
		return nil
	}
}

func sortedLabels(labels []string) []string {
	res := append([]string(nil), labels...)
	sort.Strings(res)
	return res
}
