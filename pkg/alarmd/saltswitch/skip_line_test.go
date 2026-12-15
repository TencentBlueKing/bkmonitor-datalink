// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package saltswitch

import (
	"context"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A round skipped is said with what skipped it: the Plan and the round, the table whose switchover its read crosses -
// for a Plan held to its tenant, the table of its tenant's it crosses - that switchover, and the seconds the read
// spans, a PromQL selector's own. A round judged is not said.
func TestASkippedRoundSaysTheTableSwitchoverAndReadThatSkippedIt(t *testing.T) {
	// The Slot's window is [199880, 199940].
	const slot = int64(200_000)
	switchover := Window{Kind: KindRekey, From: 199_900}
	promql := func(expression string) execution.QueryPlanFacts {
		return execution.QueryPlanFacts{PromQL: &execution.PromQLQuery{Expression: expression}}
	}
	skip := func(result string, start int64) []Skip {
		return []Skip{{Plan: planA, EvaluationTime: execution.EvaluationTime(slot), Result: result, Table: "tenant|system.cpu_summary",
			Switchover: switchover, ReadStart: start, ReadEnd: 199_940}}
	}
	for _, test := range []struct {
		name  string
		query execution.QueryPlanFacts
		want  []Skip
	}{
		{"its own table", table("system.cpu_summary"), skip(RoundSkipped, 199_580)},
		{"its tenant's", table("mylabel"), skip(RoundSkippedTenant, 199_580)},
		{"a PromQL selector's own seconds", promql(`rate(bkmonitor:system:cpu_summary:usage[1h])`), skip(RoundSkipped, 196_280)},
		{"another table", table("system.mem"), nil},
	} {
		var said []Skip
		skips := skipsOver(t, map[string]string{"tenant|system.cpu_summary": `[{"kind":"rekey","from":199900,"to":null,"applied":false}]`}, &heard{})
		skips.Skipped = func(skip Skip) { said = append(said, skip) }
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {test.query, -120, -60}})
		skips.PlanSkips(context.Background(), execution.EvaluationTime(slot), frozen, true)
		if !reflect.DeepEqual(said, test.want) {
			t.Errorf("%s: said %+v, want %+v", test.name, said, test.want)
		}
	}
}
