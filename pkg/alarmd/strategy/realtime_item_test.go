// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package strategy

import (
	"reflect"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// A Plan whose realtime part holds compiles as the queried Plan it sits on
// does; one whose part does not - a regular expression that does not
// compile here - is refused as an invalid Plan at realtime, with what was
// wrong, wherever the Plan is read, rather than run.
func TestAPlanWhoseRealtimePartDoesNotHoldIsRefusedWhereItIsRead(t *testing.T) {
	plan := validPlan()
	plan.Realtime = &contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: 1001, ItemID: 1, QueryMD5: "query-1"}, Metric: "cpu_usage", Conditions: [][]contract.RealtimeConditionV2{
		{{Key: "ip", Method: contract.RealtimeConditionEq, Values: []string{"127.0.0.1"}}}}}
	if terminal := mustCompileResult(t, newTestCompiler(t), plan).PlanTerminal(); terminal != nil {
		t.Fatalf("a realtime part that holds refused: %#v", terminal)
	}
	plan.Realtime.Conditions[0][0] = contract.RealtimeConditionV2{Key: "module", Method: contract.RealtimeConditionReg, Values: []string{"db-("}}
	terminal := mustCompileResult(t, newTestCompiler(t), plan).PlanTerminal()
	if terminal == nil || terminal.ReasonCode != contract.ReasonPlanInvalid || terminal.FieldPath != "realtime" ||
		!strings.Contains(terminal.Detail, "regular expression") {
		t.Fatalf("plan terminal = %#v, want PLAN_INVALID at realtime with the expression refused", terminal)
	}
}

// A compiled realtime Plan keeps its realtime part - the metric its points
// are filed under and the condition groups their series are judged by - as
// the Plan was frozen with it: the point stream reads both off the Plan it
// holds, and nothing else carries them (016 B6). The part is the compiled
// Plan's own: the frozen Plan it was compiled from changing after does not
// change it, nor does what it hands out changing - a view cannot mutate the
// frozen Plan. A Plan with no realtime part keeps none.
func TestACompiledRealtimePlanKeepsItsMetricAndConditionsAsFrozen(t *testing.T) {
	frozen := func() *contract.RealtimeItemV2 {
		return &contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: 1001, ItemID: 1, QueryMD5: "query-1"}, Metric: "cpu_usage",
			Conditions: [][]contract.RealtimeConditionV2{
				{{Key: "ip", Method: contract.RealtimeConditionEq, Values: []string{"127.0.0.1", "127.0.0.2"}}},
				{{Key: "module", Method: contract.RealtimeConditionReg, Values: []string{"db-.*"}}}}}
	}
	plan := validPlan()
	plan.Realtime = frozen()
	compiled, ok := mustCompileResult(t, newTestCompiler(t), plan).Plan()
	if !ok {
		t.Fatal("a realtime Plan that holds did not compile")
	}
	if got := compiled.Realtime(); !reflect.DeepEqual(got, frozen()) {
		t.Fatalf("compiled realtime part = %#v, want the frozen one %#v", got, frozen())
	}
	plan.Realtime.Metric = "mem_usage"
	plan.Realtime.Conditions[0][0].Values[0] = "changed-after"
	plan.Realtime.Conditions[1] = nil
	if got := compiled.Realtime(); !reflect.DeepEqual(got, frozen()) {
		t.Fatalf("compiled realtime part after the frozen Plan changed = %#v, want it as compiled %#v", got, frozen())
	}
	view := compiled.Realtime()
	view.Metric = "changed-after"
	view.Conditions[0][0].Values[0] = "changed-after"
	if got := compiled.Realtime(); !reflect.DeepEqual(got, frozen()) {
		t.Fatalf("compiled realtime part after what it handed out changed = %#v, want it as compiled %#v", got, frozen())
	}
	queried, ok := mustCompileResult(t, newTestCompiler(t), validPlan()).Plan()
	if !ok {
		t.Fatal("a queried Plan did not compile")
	}
	if got := queried.Realtime(); got != nil {
		t.Fatalf("a queried Plan's realtime part = %#v, want none", got)
	}
	if got := (*CompiledPlan)(nil).Realtime(); got != nil {
		t.Fatalf("no Plan's realtime part = %#v, want none", got)
	}
}
