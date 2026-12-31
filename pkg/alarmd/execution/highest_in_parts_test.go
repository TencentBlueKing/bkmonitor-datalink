// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Which queries are asked in parts: one selection grouped and then ranked,
// nothing after but numbers.
func TestWhichQueriesOfTheHighestAreAskedInParts(t *testing.T) {
	number := func(value string) []execution.QueryScalar {
		return []execution.QueryScalar{{Kind: execution.QueryScalarNumber, NumberValue: value}}
	}
	ranked := func(change func(*execution.QueryPlanFacts)) execution.QueryPlanFacts {
		facts := groupedFacts("channel", "bcs_cluster_id")
		facts.QueryList[0].Functions = append(facts.QueryList[0].Functions, execution.QueryFunction{Method: "topk", Arguments: number("10")})
		facts.QueryList[0].ReferenceName, facts.MetricMerge = "a", "(a / 10^9) >= 5"
		if change != nil {
			change(&facts)
		}
		return facts
	}
	rank := func(change func(*execution.QueryFunction)) execution.QueryPlanFacts {
		return ranked(func(facts *execution.QueryPlanFacts) {
			functions := facts.QueryList[0].Functions
			change(&functions[len(functions)-1])
		})
	}
	for name, test := range map[string]struct {
		facts      execution.QueryPlanFacts
		keep       int
		dimensions []string
	}{
		"grouped and ranked": {facts: ranked(nil), keep: 10, dimensions: []string{"channel", "bcs_cluster_id"}},
		"named in capitals":  {facts: rank(func(f *execution.QueryFunction) { f.Method = "TopK" }), keep: 10, dimensions: []string{"channel", "bcs_cluster_id"}},
		"nothing around it":  {facts: ranked(func(f *execution.QueryPlanFacts) { f.MetricMerge = "a" }), keep: 10, dimensions: []string{"channel", "bcs_cluster_id"}},
		"no merge":           {facts: ranked(func(f *execution.QueryPlanFacts) { f.MetricMerge = "" }), keep: 10, dimensions: []string{"channel", "bcs_cluster_id"}},
		"no table named": {facts: ranked(func(f *execution.QueryPlanFacts) { f.QueryList[0].TableID = "" }), keep: 10,
			dimensions: []string{"channel"}},
		"not ranked":       {facts: groupedFacts("channel")},
		"the lowest":       {facts: rank(func(f *execution.QueryFunction) { f.Method = "bottomk" })},
		"ranked in groups": {facts: rank(func(f *execution.QueryFunction) { f.Dimensions = []string{"channel"} })},
		"ranked without":   {facts: rank(func(f *execution.QueryFunction) { f.Without = true })},
		"over a window":    {facts: rank(func(f *execution.QueryFunction) { f.Window = "5m" })},
		"of a subquery":    {facts: rank(func(f *execution.QueryFunction) { f.Subquery = true })},
		"half of one":      {facts: rank(func(f *execution.QueryFunction) { f.Arguments = number("2.5") })},
		"none":             {facts: rank(func(f *execution.QueryFunction) { f.Arguments = number("0") })},
		"no number":        {facts: rank(func(f *execution.QueryFunction) { f.Arguments = nil })},
		"rounded after": {facts: ranked(func(f *execution.QueryPlanFacts) {
			f.QueryList[0].Functions = append(f.QueryList[0].Functions, execution.QueryFunction{Method: "round"})
		})},
		"of ungrouped ones": {facts: ranked(func(f *execution.QueryPlanFacts) {
			f.QueryList[0].Functions = f.QueryList[0].Functions[len(f.QueryList[0].Functions)-1:]
		})},
		"of one sum": {facts: ranked(func(f *execution.QueryPlanFacts) { f.QueryList[0].Functions[0].Dimensions = nil })},
		"used twice": {facts: ranked(func(f *execution.QueryPlanFacts) { f.MetricMerge = "a > 5 and a < 10" })},
		"ranked by the merge": {facts: ranked(func(f *execution.QueryPlanFacts) {
			f.QueryList[0].Functions, f.MetricMerge = f.QueryList[0].Functions[:1], "topk(10, a)"
		})},
		"two selections": {facts: ranked(func(f *execution.QueryPlanFacts) { f.QueryList = append(f.QueryList, f.QueryList[0]) })},
		"of logs":        {facts: ranked(func(f *execution.QueryPlanFacts) { f.SourceSemantics = []string{"bk_log_search/time_series"} })},
		"named outputs":  {facts: ranked(func(f *execution.QueryPlanFacts) { f.NamedOutputs = &execution.NamedOutputs{} })},
	} {
		facts := test.facts
		asked := facts.QueryList[0].Functions
		before := append([]execution.QueryFunction(nil), asked...)
		parts, ok := execution.HighestInPartsOf(facts)
		if ok != (test.keep > 0) || parts.Keep != test.keep || !reflect.DeepEqual(parts.Dimensions, test.dimensions) {
			t.Errorf("%s: %+v, %t; want %d of %v", name, parts, ok, test.keep, test.dimensions)
		}
		if !reflect.DeepEqual(before, asked) {
			t.Errorf("%s: the query was changed to %+v", name, asked)
		}
		if ok && parts.Reference != "a" {
			t.Errorf("%s: a part is asked for %q alone", name, parts.Reference)
		}
	}
	parts, _ := execution.HighestInPartsOf(ranked(nil))
	if got, there := parts.Outside.Of(6e9); got != 6 || !there {
		t.Errorf("around it %v, %t; want 6", got, there)
	}
}
