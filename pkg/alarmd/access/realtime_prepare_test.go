// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// realtimeFrozenExecution is a realtime Query Group's Slot of Plans each
// judging an item of its own over the group's one input, frozen as the
// control plane freezes it (controlplane primaryRequirements): one primary
// requirement of the window, consumed by each Level of every Plan.
func realtimeFrozenExecution(t *testing.T, items ...*contract.RealtimeItemKey) (execution.FrozenExecutionContractRef, FrozenPlan) {
	t.Helper()
	contractRef, frozen := frozenExecution(t)
	input := execution.RealtimeInputFacts{ResultTableID: "2_bkmonitor_time_series_1", Cluster: "inner", Topic: "realtime_2_1",
		SourceKind: "custom_report", PeriodSeconds: execution.RealtimePeriodSeconds}
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderRealtime, TenantID: "tenant",
		BusinessID: "2", Realtime: &input})
	if err != nil {
		t.Fatal(err)
	}
	ref := execution.LogicalQueryRef(facts.QueryRevision)
	template, requirement := frozen.DuePlans[0], frozen.Requirements[0]
	consumer := requirement.Consumers[0]
	requirement.LogicalQueryRef, requirement.Consumers = ref, nil
	frozen.DuePlans = nil
	for index, item := range items {
		due := template
		due.Identity.StrategyID = []string{"7", "8"}[index]
		due.RealtimeItem = item
		// Two Levels, so each Plan's part of the requirement is more than one
		// consumer: a warning at 50 and a fatal at 90.
		plan := evaluationPlanForStrategy(due.Identity.StrategyID)
		fatal := plan.StrategyIR.Levels[0]
		fatal.Definition = contract.LevelDefinitionV2{LevelID: 2, Priority: 2}
		fatal.DetectPlan.Algorithms = append([]contract.AlgorithmIRV2(nil), fatal.DetectPlan.Algorithms...)
		fatal.DetectPlan.Algorithms[0].Config = json.RawMessage(strings.Replace(string(fatal.DetectPlan.Algorithms[0].Config), `"50"`, `"90"`, 1))
		plan.StrategyIR.Levels = append(plan.StrategyIR.Levels, fatal)
		due.CompiledPlan = compileEvaluationPlan(t, plan)
		frozen.DuePlans = append(frozen.DuePlans, due)
		for _, level := range []uint32{1, 2} {
			consumer.Consumer = execution.ConsumerRef{Plan: due.Identity, LevelID: level, HasLevel: true}
			requirement.Consumers = append(requirement.Consumers, consumer)
		}
	}
	frozen.Requirements = []execution.DataRequirement{requirement}
	frozen.QueryFacts = map[execution.LogicalQueryRef]execution.QueryPlanFacts{ref: facts}
	contractRef.QueryRevision = facts.QueryRevision
	return bindFrozenDueDigest(t, contractRef, frozen), frozen
}

// Each Plan of a realtime Query Group is prepared a physical query of its
// own, naming its item, over the group's one input: two Plans, two queries,
// each serving the group's requirement to its own Plan's Levels alone.
func TestEachRealtimePlanIsPreparedAPhysicalQueryOfItsOwn(t *testing.T) {
	first := &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"}
	second := &contract.RealtimeItemKey{StrategyID: 8, ItemID: 1, QueryMD5: "q8"}
	contractRef, frozen := realtimeFrozenExecution(t, first, second)
	prepared, err := Prepare(contractRef, frozen, time.Second)
	if err != nil {
		t.Fatalf("Prepare() error=%v", err)
	}
	if len(prepared.Queries) != 2 {
		t.Fatalf("queries %+v, want one for each of the two Plans", prepared.Queries)
	}
	byItem := map[contract.RealtimeItemKey]PlannedQuery{}
	for _, query := range prepared.Queries {
		if query.Spec.RealtimeItem == nil {
			t.Fatalf("query %+v names no item", query.Spec)
		}
		byItem[*query.Spec.RealtimeItem] = query
	}
	for _, item := range []*contract.RealtimeItemKey{first, second} {
		query, found := byItem[*item]
		if !found || len(query.Requirements) != 1 || query.Requirements[0].RequirementID != frozen.Requirements[0].RequirementID {
			t.Fatalf("item %+v's query %+v, want the group's requirement", item, query)
		}
		levels := map[uint32]bool{}
		for _, consumer := range query.Requirements[0].Consumers {
			if consumer.Consumer.Plan.StrategyID != map[int64]string{7: "7", 8: "8"}[item.StrategyID] {
				t.Fatalf("item %+v's query serves %+v, another Plan's Level", item, consumer.Consumer)
			}
			levels[consumer.Consumer.LevelID] = true
		}
		if len(levels) != 2 {
			t.Fatalf("item %+v's query serves Levels %v, want both of its Plan's", item, levels)
		}
	}
	if len(frozen.Requirements[0].Consumers) != 4 {
		t.Fatalf("the frozen requirement was changed: %+v", frozen.Requirements[0].Consumers)
	}
}

// A realtime Plan whose item the frozen Plan does not name is refused: its
// physical query has nothing to be its own by.
func TestARealtimePlanWithoutItsItemIsNotPrepared(t *testing.T) {
	contractRef, frozen := realtimeFrozenExecution(t, &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"}, nil)
	if _, err := Prepare(contractRef, frozen, time.Second); err == nil {
		t.Fatal("a realtime Plan without its item was prepared")
	}
}
