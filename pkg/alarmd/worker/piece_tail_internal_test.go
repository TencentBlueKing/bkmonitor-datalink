// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// tailGapWrites records the gap statements a Slot writes, every one applied.
type tailGapWrites struct{ written []execution.PlanGapMutation }

func (*tailGapWrites) LoadGaps(context.Context, execution.GapLoadRequest) (execution.GapLoadResult, error) {
	return execution.GapLoadResult{}, errors.New("unexpected load")
}

func (*tailGapWrites) LoadGapsInto(context.Context, execution.GapLoadRequest, func(execution.GapGuardSnapshot) error) error {
	return errors.New("unexpected load")
}

func (writes *tailGapWrites) ApplyGap(_ context.Context, request execution.GapGuardApplyRequest) (execution.GapGuardApplyResult, error) {
	writes.written = append(writes.written, request.Items...)
	result := execution.GapGuardApplyResult{}
	for _, item := range request.Items {
		result.Items = append(result.Items, execution.GapGuardApplyItemResult{Identity: item.Identity, Status: execution.GapGuardApplied})
	}
	return result, nil
}

// A Plan the Slot's budget replaced, read window by window, has the budget's statement over the Plan written in the
// tail; where it took up a hole from its piece's sources, that statement opens the hole beside it under the Plan's own
// name, with the hole's own Required - the Plan's statement clears after one Slot, the hole only after its own (016 B9
// 6.1).
func TestTheTailWritesTheHoleAReplacedPieceTookUpBesideTheBudgetsStatement(t *testing.T) {
	due := execution.DuePlan{Identity: piecePlan, Shard: execution.SeriesHashShard(1, 4), StateGeneration: "generation",
		StateApplyEpoch: 5, ScheduleRevision: "plan-r2", CompiledPlan: noDataPreflightPlan(t, "31", nil)}
	contractRef := noDataPreflightContract(t, []execution.DuePlan{due})
	version, err := execution.BuildApplyVersion(contractRef, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	budget, err := execution.BuildPlanGapMutation(execution.PlanGapMutation{Identity: due.GapIdentity(), ApplyVersion: version,
		ScheduleRevision: due.ScheduleRevision, Scopes: []execution.GapScopeMutation{{Kind: execution.GapOpen,
			ReasonCode: execution.ReasonCode(contract.ReasonExecutionBudgetExhausted), RequiredFullSlots: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	writes := &tailGapWrites{}
	apply := &slotApply{
		coordinator: &SlotExecutionCoordinator{ports: Ports{GapGuard: writes, Admission: admitEverything{},
			Observer: observability.ObserverFunc(func(context.Context, observability.Observation) {})},
			budget: ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxGapMutations: 10}},
		request: execution.SlotExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal},
		header:  execution.InternalExecutionHeader{Contract: contractRef, DuePlans: []execution.DuePlan{due}},
		loadedGaps: execution.GapLoadResult{Items: []execution.GapGuardSnapshot{{Identity: due.GapIdentity(), Status: execution.GapFound,
			Scopes: []execution.GapScopeState{gapped(2, 3)}, LastScheduleRevision: due.ScheduleRevision,
			PieceSources: &execution.PieceSourcesTaken{From: 600, Held: true}}}},
	}
	wrote, err := apply.tailStatements(context.Background(), due, execution.PlanEvaluationResult{Plan: due.Identity,
		Disposition: execution.PlanUnavailable, GuardBeforeEvents: []execution.PlanGapMutation{budget}})
	if err != nil || !wrote {
		t.Fatalf("tailStatements() = (%t, %v), want a statement written", wrote, err)
	}
	var planWide, hole bool
	for _, mutation := range writes.written {
		for _, scope := range mutation.Scopes {
			planWide = planWide || scope.Scope == (execution.GapScope{}) && scope.RequiredFullSlots == 1
			hole = hole || scope.Scope == (execution.GapScope{LevelID: 2, HasLevel: true}) && scope.Kind == execution.GapOpen &&
				scope.RequiredFullSlots == 3
		}
	}
	if !planWide || !hole {
		t.Fatalf("the tail wrote %+v, want the budget's statement over the Plan and Level 2 opened for 3 beside it", writes.written)
	}
	if _, stated := apply.gapStated[due.Identity]; !stated {
		t.Fatal("the replaced Plan's statement was not noted as stated")
	}
}
