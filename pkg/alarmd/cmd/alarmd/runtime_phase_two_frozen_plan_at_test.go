// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// peekingPhaseTwoQueryGroup is a Query Group runtime whose Runner peeks its Slots, as the production one's Slot
// source does, recording when.
type peekingPhaseTwoQueryGroup struct {
	*fakePhaseTwoQueryGroup
	contract execution.FrozenExecutionContractRef
	peeked   []execution.EvaluationTime
}

func (runtime *peekingPhaseTwoQueryGroup) peekSlotContract(_ context.Context, at execution.EvaluationTime) (
	execution.FrozenExecutionContractRef, error) {
	runtime.peeked = append(runtime.peeked, at)
	contract := runtime.contract
	contract.Slot.EvaluationTime = at
	return contract, nil
}

// resolvingFrozenPlans resolves every contract to one Plan, recording the contracts it was asked to resolve as
// peeked apart from those resolved as frozen.
type resolvingFrozenPlans struct {
	plan          access.FrozenPlan
	asked, frozen []execution.FrozenExecutionContractRef
}

func (plans *resolvingFrozenPlans) ResolveFrozenPlan(_ context.Context, contract execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	plans.frozen = append(plans.frozen, contract)
	return plans.plan, nil
}

func (plans *resolvingFrozenPlans) ResolvePeekedFrozenPlan(_ context.Context, contract execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	plans.asked = append(plans.asked, contract)
	return plans.plan, nil
}

// The Plans a Slot will be frozen with are its Runner's peek of the Slot resolved by the worker: the Slot source the
// Runner freezes with is asked at the Slot's time, and the worker resolves the contract it answers (016 B5, B6). A Query
// Group not held here, or whose runtime peeks no Slot, has none.
func TestTheFrozenPlanOfASlotAheadIsItsRunnersPeekResolved(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	runtime := &peekingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(),
		contract: execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: queryGroup}, SnapshotRevision: "snapshot-1"}}
	plans := &resolvingFrozenPlans{plan: access.FrozenPlan{DuePlans: []execution.DuePlan{{Identity: execution.PlanIdentity{
		TenantID: "tenant", BusinessID: "2", StrategyID: "7"}}}}}
	bundle := &phaseTwoWorkerBundle{dependencies: phaseTwoWorkerBundleDependencies{FrozenPlans: plans},
		runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{
			queryGroup: {runner: runtime}, "not-peeking": {runner: newFakePhaseTwoQueryGroup()}}}
	contract, plan, err := bundle.FrozenPlanAt(context.Background(), queryGroup, 1_788_000_180)
	if err != nil {
		t.Fatal(err)
	}
	if len(runtime.peeked) != 1 || runtime.peeked[0] != 1_788_000_180 || contract.Slot.EvaluationTime != 1_788_000_180 ||
		contract.SnapshotRevision != "snapshot-1" {
		t.Errorf("peeked at %v, contract %+v, want the Slot at 1788000180 peeked and its contract", runtime.peeked, contract)
	}
	if len(plans.asked) != 1 || plans.asked[0] != contract || len(plans.frozen) != 0 || len(plan.DuePlans) != 1 ||
		plan.DuePlans[0].Identity.StrategyID != "7" {
		t.Errorf("resolved %+v as peeked and %+v as frozen to %+v, want the peeked contract resolved as peeked to its Plans",
			plans.asked, plans.frozen, plan)
	}
	for _, other := range []execution.QueryGroupIdentity{"not-held", "not-peeking"} {
		if _, _, err := bundle.FrozenPlanAt(context.Background(), other, 1_788_000_180); err == nil {
			t.Errorf("%s: a frozen Plan answered, want none", other)
		}
	}
}
