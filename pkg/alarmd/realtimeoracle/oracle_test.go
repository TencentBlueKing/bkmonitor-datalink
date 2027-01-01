// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeoracle

import (
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

func cond(key, method string, values ...string) contract.RealtimeConditionV2 {
	return contract.RealtimeConditionV2{Key: key, Method: method, Values: values}
}

// A realtime item's conditions select, in process, the series
// VictoriaMetrics selects for the same conditions on the queried path: for
// every method with one value and several, values carrying the regular
// expression metacharacters an exact match must take literally and an
// expression must not, a missing label and an empty one, and or and and
// mixed. The expectation is the queried path's: the compiler's operators,
// unify-query's VMString, MetricsQL's parse of the selector, judged by
// Prometheus' matchers - never this tree's judgement.
func TestARealtimeItemsConditionsSelectTheSeriesVictoriaMetricsSelects(t *testing.T) {
	cases := [][][]contract.RealtimeConditionV2{
		{{cond("ip", "eq", "192.0.2.1")}},
		{{cond("ip", "eq", "192.0.2.1", "192.0.2.2")}},
		{{cond("module", "eq", "a.b", "c*d", "e+f", "(g)", "h|i")}},
		{{cond("module", "eq", "")}},
		{{cond("ip", "neq", "192.0.2.1")}},
		{{cond("module", "neq", "a.b", "h|i")}},
		{{cond("module", "neq", "")}},
		{{cond("module", "include", "db-.*")}},
		{{cond("module", "include", "db-.*", "cache")}},
		{{cond("host", "include", `.*\.example\.com`)}},
		{{cond("module", "include", "a", "")}},
		{{cond("module", "exclude", "db-.*")}},
		{{cond("module", "exclude", "db-.*", "cache")}},
		{{cond("module", "reg", "h|i")}},
		{{cond("module", "nreg", "(g)|a.b")}},
		{{cond("module", "include", "^db-.*$")}},
		{{cond("module", "exclude", "^db-.*$")}},
		{{cond("module", "include", "^db-")}},
		{{cond("module", "include", "cache$")}},
		{{cond("env", "eq", "prod"), cond("module", "include", "db-.*")}, {cond("ip", "eq", "192.0.2.9")}},
		{{cond("env", "neq", "test")}, {cond("module", "exclude", "db-.*")}},
		{{cond("env", "eq", "prod", "test"), cond("ip", "neq", "192.0.2.1")}},
	}
	series := []map[string]string{
		{}, {"ip": ""}, {"ip": "192.0.2.1"}, {"ip": "192.0.2.2"}, {"ip": "192x0x2x1"}, {"ip": "192.0.2.10"},
		{"ip": "192.0.2.9", "env": "test", "module": "db-1"}, {"env": "prod", "module": "db-1"}, {"env": "prod", "module": "web"},
		{"module": ""}, {"module": "cache"}, {"module": "a-cache"}, {"module": "a"}, {"module": "a.b"}, {"module": "axb"},
		{"module": "c*d"}, {"module": "ccd"}, {"module": "e+f"}, {"module": "eef"}, {"module": "(g)"}, {"module": "g"},
		{"module": "h|i"}, {"module": "h"}, {"module": "i"}, {"host": "www.example.com"}, {"host": "www.exampleXcom"},
		{"env": "test", "ip": "192.0.2.1"}, {"env": "prod", "ip": "192.0.2.2"},
		{"module": "db-1"}, {"module": "a-db-1"}, {"module": "cache-a"},
	}
	selected, rejected := 0, 0
	for index, groups := range cases {
		conditions, err := admission.NewRealtimeConditions(groups)
		if err != nil {
			t.Fatalf("case %d: %v", index, err)
		}
		selector, err := uqSelector(groups)
		if err != nil {
			t.Fatalf("case %d: %v", index, err)
		}
		for _, labels := range series {
			want := selects(selector, labels)
			got := conditions.Pass(func(key string) string { return labels[key] })
			if got != want {
				t.Fatalf("case %d %s, series %v: judged %v in process, VictoriaMetrics selects %v", index, describe(groups), labels, got, want)
			}
			if want {
				selected++
			} else {
				rejected++
			}
		}
	}
	if selected == 0 || rejected == 0 {
		t.Fatalf("the cases selected %d series and turned away %d: one side was never compared", selected, rejected)
	}
}

// A realtime expression condition selects what the polled read of its item
// selects, both in process and on the queried path this module builds: the
// computing platform's PromQL service rewrites the values joined by | by
// whether the joined text starts with ^ and whether it ends with $, before
// VictoriaMetrics matches the whole value - both, kept as written; ^ alone, a
// prefix; $ alone, a suffix; neither, a substring. The anchors are read off the
// joined text, not off each value. Each row's want is written from that rule,
// one series it selects and one it does not for each of the four, not computed
// by the code under test.
func TestARealtimeExpressionSelectsWhatThePlatformsRewriteSelects(t *testing.T) {
	// Keep every want below written out from the rule; never compute one with
	// contract.RealtimeConditionV2.Pattern or anything that calls it. The
	// queried path this module builds (platformMatcher) and the judgement both
	// read an expression by Pattern, so a mistake in Pattern is made on both
	// sides alike and the comparison above still passes: these rows are the
	// only check of the rewrite rule itself.
	rows := []struct {
		condition contract.RealtimeConditionV2
		value     string
		want      bool
	}{
		// neither anchor: a substring anywhere in the value.
		{cond("module", "include", "db-.*", "cache"), "a-cache", true},
		{cond("module", "include", "db-.*", "cache"), "web", false},
		// the joined text, not each value, carries the anchors: ^db-|cache starts
		// with ^ and so is a prefix as a whole; read value by value, cache would be
		// a substring and select a-cache.
		{cond("module", "include", "^db-", "cache"), "a-cache", false},
		// ^ and $ both: kept, the whole value.
		{cond("module", "include", "^db-.*$"), "db-1", true},
		{cond("module", "include", "^db-.*$"), "a-cache", false},
		{cond("module", "include", "^db-.*$"), "a-db-1", false},
		// ^ alone: a prefix.
		{cond("module", "include", "^db-"), "db-1", true},
		{cond("module", "include", "^db-"), "a-db-1", false},
		// $ alone: a suffix.
		{cond("module", "include", "cache$"), "a-cache", true},
		{cond("module", "include", "cache$"), "cache-a", false},
		// exclude is the rewritten expression's negation.
		{cond("module", "exclude", "db-.*", "cache"), "a-cache", false},
		{cond("module", "exclude", "^db-.*$"), "a-db-1", true},
	}
	for _, row := range rows {
		groups := [][]contract.RealtimeConditionV2{{row.condition}}
		labels := map[string]string{row.condition.Key: row.value}
		conditions, err := admission.NewRealtimeConditions(groups)
		if err != nil {
			t.Fatalf("%s: %v", describe(groups), err)
		}
		if got := conditions.Pass(func(key string) string { return labels[key] }); got != row.want {
			t.Errorf("%s, %s=%q: judged %v in process, the platform's rewrite selects %v", describe(groups),
				row.condition.Key, row.value, got, row.want)
		}
		selector, err := uqSelector(groups)
		if err != nil {
			t.Fatalf("%s: %v", describe(groups), err)
		}
		if got := selects(selector, labels); got != row.want {
			t.Errorf("%s, %s=%q: the queried path built here selects %v, the platform's rewrite selects %v",
				describe(groups), row.condition.Key, row.value, got, row.want)
		}
	}
}

func describe(groups [][]contract.RealtimeConditionV2) string {
	return fmt.Sprintf("%+v", groups)
}
