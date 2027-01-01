// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import "testing"

// Which queries are asked from earlier (018 section 4 step 2 and section 5),
// and which of them an Elasticsearch source answers in groups it caps and
// fills with zeros.
func TestWhichQueriesAreAskedFromEarlier(t *testing.T) {
	capped, filled := EarlierShape{GroupCap: 10000}, EarlierShape{GroupCap: 10000, ZeroFilledGroups: true}
	promQL := func(expression string) QueryPlanFacts {
		return QueryPlanFacts{Provider: ProviderUQ, SourceSemantics: []string{"prometheus/time_series"}, PromQL: &PromQLQuery{Expression: expression}}
	}
	clause := func(source string, dimensions []string, method string) QueryClause {
		return QueryClause{DataSource: source, ReferenceName: "a", Dimensions: dimensions,
			Functions: []QueryFunction{{Method: "sum", Dimensions: dimensions}}, TimeAggregation: QueryFunction{Method: method, Window: "60s"}}
	}
	structured := func(source string, clauses ...QueryClause) QueryPlanFacts {
		return QueryPlanFacts{Provider: ProviderUQ, SourceSemantics: []string{source}, QueryList: clauses, MetricMerge: "a"}
	}
	grouped := []string{"host"}
	second := clause("bklog", grouped, "count_over_time")
	second.ReferenceName = "b"
	twice := clause("bklog", grouped, "count_over_time")
	twice.Functions = append(twice.Functions, QueryFunction{Method: "max"})
	without := clause("bklog", grouped, "count_over_time")
	without.Functions = []QueryFunction{{Method: "sum", Dimensions: grouped, Without: true}}
	merged := structured("bk_log_search/log", clause("bklog", grouped, "count_over_time"))
	merged.MetricMerge = "a * 2"
	named := structured("bk_monitor/time_series", clause("bkmonitor", grouped, "avg_over_time"))
	named.NamedOutputs = &NamedOutputs{}
	for _, test := range []struct {
		name  string
		facts QueryPlanFacts
		want  EarlierShape
		ok    bool
	}{
		{"a metric", structured("bk_monitor/time_series", clause("bkmonitor", grouped, "avg_over_time")), EarlierShape{}, true},
		{"two metrics", structured("bk_monitor/time_series", clause("bkmonitor", grouped, "avg_over_time"), clause("bkmonitor", grouped, "avg_over_time")), EarlierShape{}, true},
		{"a query with named outputs", named, EarlierShape{}, false},
		{"a realtime input", QueryPlanFacts{Provider: ProviderRealtime}, EarlierShape{}, false},
		{"an event count", structured("custom/event", clause("bkapm", grouped, "count_over_time")), filled, true},
		{"a log count", structured("bk_log_search/log", clause("bklog", grouped, "count_over_time")), filled, true},
		{"a log count of no groups", structured("bk_log_search/log", clause("bklog", nil, "count_over_time")), EarlierShape{}, true},
		{"a log field's sum", structured("bk_log_search/time_series", clause("bklog", grouped, "sum_over_time")), filled, true},
		{"a log field's most", structured("bk_log_search/time_series", clause("bklog", grouped, "max_over_time")), capped, true},
		{"an APM table by its source alone", structured("bk_apm/time_series", clause("bkapm", grouped, "count_over_time")), filled, true},
		{"two log counts", structured("bk_log_search/log", clause("bklog", grouped, "count_over_time"), second), EarlierShape{}, false},
		{"a log count aggregated twice", structured("bk_log_search/log", twice), EarlierShape{}, false},
		{"a log count grouped by all but some", structured("bk_log_search/log", without), EarlierShape{}, false},
		{"a log count in an expression", merged, EarlierShape{}, false},

		{"a PromQL metric", promQL(`sum by (host) (rate(bkmonitor:system:cpu:usage[2m])) / on(host) group_left max by (host) (x)`), EarlierShape{}, true},
		{"the word start in a label and a value", promQL(`sum by (start) (x{end="now()", a='start('})`), EarlierShape{}, true},
		{"a metric whose name ends in now", promQL(`up_now(x)`), EarlierShape{}, true},
		{"the range's start", promQL(`x @ start()`), EarlierShape{}, false},
		{"the range's end", promQL(`rate(x[1m] @ end ())`), EarlierShape{}, false},
		{"the time it is run at", promQL(`now() - x`), EarlierShape{}, false},
		{"APM spans by trace", promQL(`sum by (app, trace_id) (count_over_time(bkapm:2_bkapm_trace_a:_index{kind="3", x=~"a|b"}[10m]))`), filled, true},
		{"the same over a number", promQL(`sum by (trace_id) (sum_over_time(bkapm:t:elapsed_time[10m])) / 1000000`), filled, true},
		{"the grouping written after", promQL(`sum(count_over_time(bklog:i:_index[1m] offset 5m)) by (host) * 1.5e3`), filled, true},
		{"of no groups", promQL(`sum(count_over_time(bklog:i:_index[1m]))`), EarlierShape{}, true},
		{"the most of a log field", promQL(`max by (host) (max_over_time(bklog:i:latency[1m]))`), capped, true},
		{"a custom event's table", promQL(`sum by (target) (count_over_time(custom:2_bkmonitor_event_5:_index[1m]))`), filled, true},
		{"named by a matcher", promQL(`sum by (host) (count_over_time({__name__="bklog:i:_index", a="b"}[1m]))`), filled, true},
		{"named by a pattern", promQL(`sum({__name__=~"bklog.*"})`), EarlierShape{}, false},
		{"named by what it is not", promQL("sum({__name__!=`x`})"), EarlierShape{}, false},
		{"over nothing", promQL(`sum by (host) (count_over_time(bklog:i:_index[1m])) / 0`), EarlierShape{}, false},
		{"plus a number", promQL(`sum by (host) (count_over_time(bklog:i:_index[1m])) + 1`), EarlierShape{}, false},
		{"compared", promQL(`sum by (host) (count_over_time(bklog:i:_index[1m])) > 5`), EarlierShape{}, false},
		{"two logs", promQL(`sum(count_over_time(bklog:i:_index[1m])) / sum(count_over_time(bklog:j:_index[1m]))`), EarlierShape{}, false},
		{"a log beside a metric", promQL(`sum(count_over_time(bklog:i:_index[1m])) / sum(x)`), EarlierShape{}, false},
		{"the least of counts", promQL(`min by (host) (count_over_time(bklog:i:_index[1m]))`), EarlierShape{}, false},
		{"grouped by all but some", promQL(`sum without (host) (count_over_time(bklog:i:_index[1m]))`), EarlierShape{}, false},
		{"not aggregated", promQL(`count_over_time(bklog:i:_index[1m])`), EarlierShape{}, false},
	} {
		if got, ok := ShapeAskedFromEarlier(test.facts); ok != test.ok || got != test.want {
			t.Errorf("%s: asked from earlier %t with %+v, want %t with %+v", test.name, ok, got, test.ok, test.want)
		}
	}
}

// What a missed round's read has to be for a query to be asked from earlier
// for it.
func TestAMissedRoundReadsTheSameQueryWholeStepsEarlier(t *testing.T) {
	spec := func(revision QueryRevision, start int64) PhysicalQuerySpec {
		return PhysicalQuerySpec{PlanFacts: QueryPlanFacts{QueryRevision: revision, StepMillis: 60_000}, ProviderRange: QueryWindow{Start: start, End: start + 60}}
	}
	own := spec("r", 6000)
	for start, want := range map[int64]bool{5940: true, 5400: true, 5970: false, 6000: false, 6060: false} {
		earlier := &EarlierReads{Reads: []PhysicalQuerySpec{spec("r", start)}}
		if err := earlier.validate(own); (err == nil) != want {
			t.Errorf("from %d for a query from 6000: %v, want allowed %t", start, err, want)
		}
		if got := earlier.Start(own); got != min(start, 6000) {
			t.Errorf("asked from %d, want %d", got, min(start, 6000))
		}
	}
	if (&EarlierReads{Reads: []PhysicalQuerySpec{spec("other", 5940)}}).validate(own) == nil || (&EarlierReads{}).validate(own) == nil {
		t.Error("another query's round and none at all are refused")
	}
	var none *EarlierReads
	if none.validate(own) != nil || none.Start(own) != 6000 {
		t.Error("a query with no missed rounds is asked for its own range")
	}
}
