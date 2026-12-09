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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A piece's Plan that took up holes from its sources opens every one of them in its first statement where the
// statement names it nowhere, so its first marker under its own name holds them all and its own marker, newer than
// its sources from then on, guards as they did (016 B9 6.1). Each is opened GAPPED, with the Required and reason it
// was taken up with - a WARMING one too: a warmup would count this round, short of whole, as a full Slot. A round
// short of one Level, and the budget's statement over the whole Plan - whose Required may be shorter than a Level's -
// have them added; a whole round's recovery names every hole already and is left as it is, as is the statement of a
// Plan that took up no hole. A Plan with no statement this round writes nothing, and opens nothing.
func TestAPiecesFirstStatementOpensEveryHoleItTookUp(t *testing.T) {
	due := execution.DuePlan{Identity: piecePlan, Shard: execution.SeriesHashShard(1, 4), StateGeneration: "generation",
		StateApplyEpoch: 5, ScheduleRevision: "plan-r2"}
	version := execution.ApplyVersion{StateApplyEpoch: 5, EvaluationTime: 660, SlotDigest: "slot"}
	statement := func(scopes ...execution.GapScopeMutation) []execution.PlanGapMutation {
		t.Helper()
		mutation, err := execution.BuildPlanGapMutation(execution.PlanGapMutation{Identity: due.GapIdentity(), ApplyVersion: version,
			ScheduleRevision: "plan-r2", Scopes: scopes})
		if err != nil {
			t.Fatal(err)
		}
		return []execution.PlanGapMutation{mutation}
	}
	scope := func(level uint32) execution.GapScope { return execution.GapScope{LevelID: level, HasLevel: level != 0} }
	open := func(level uint32, reason string, required uint32) execution.GapScopeMutation {
		return execution.GapScopeMutation{Scope: scope(level), Kind: execution.GapOpen, ReasonCode: execution.ReasonCode(reason),
			RequiredFullSlots: required}
	}
	recovery := func(level uint32, required uint32) execution.GapScopeMutation {
		return execution.GapScopeMutation{Scope: scope(level), Kind: execution.GapWarmup,
			ReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming), RequiredFullSlots: required}
	}
	held := []execution.GapScopeState{gapped(2, 3), warming(3, 2, 5)}
	takenUp := []execution.GapScopeMutation{open(2, contract.ReasonHistoryGapped, 3), open(3, contract.ReasonHistoryWarming, 5)}
	for name, test := range map[string]struct {
		taken     *execution.PieceSourcesTaken
		statement []execution.PlanGapMutation
		want      []execution.PlanGapMutation
	}{
		"a round short of one Level": {&execution.PieceSourcesTaken{From: 600, Held: true},
			statement(open(1, contract.ReasonQueryPartial, 1)),
			statement(append([]execution.GapScopeMutation{open(1, contract.ReasonQueryPartial, 1)}, takenUp...)...)},
		"the budget's statement over the Plan": {&execution.PieceSourcesTaken{From: 600, Held: true},
			statement(open(0, contract.ReasonExecutionBudgetExhausted, 1)),
			statement(append([]execution.GapScopeMutation{open(0, contract.ReasonExecutionBudgetExhausted, 1)}, takenUp...)...)},
		"a whole round's recovery": {&execution.PieceSourcesTaken{From: 600, Held: true},
			statement(recovery(2, 3), recovery(3, 5)), statement(recovery(2, 3), recovery(3, 5))},
		"no hole taken up": {&execution.PieceSourcesTaken{From: 600},
			statement(open(1, contract.ReasonQueryPartial, 1)), statement(open(1, contract.ReasonQueryPartial, 1))},
		"no sources":   {nil, statement(open(1, contract.ReasonQueryPartial, 1)), statement(open(1, contract.ReasonQueryPartial, 1))},
		"no statement": {&execution.PieceSourcesTaken{From: 600, Held: true}, nil, nil},
	} {
		apply := &slotApply{loadedGaps: execution.GapLoadResult{Items: []execution.GapGuardSnapshot{{Identity: due.GapIdentity(),
			Status: execution.GapFound, Scopes: held, LastScheduleRevision: "plan-r2", PieceSources: test.taken}}}}
		got, err := apply.openTakenUpScopes(due, test.statement)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: the statement is %+v, want %+v", name, got, test.want)
		}
		for _, mutation := range got {
			if err := mutation.ValidateDigest(); err != nil {
				t.Errorf("%s: the statement is not canonical: %v", name, err)
			}
		}
	}
}

// Once a replaced Plan's marker holds the budget's statement over the Plan and the Level it took up, a whole round
// clears the one at its Required and only warms the other: the Level's hole is not let go of with the Plan's shorter
// one (016 B9 6.1).
func TestAHoleOpenedBesideTheBudgetsStatementIsNotClearedWithIt(t *testing.T) {
	due := execution.DuePlan{Identity: piecePlan, Shard: execution.SeriesHashShard(1, 4), StateGeneration: "generation",
		StateApplyEpoch: 5, ScheduleRevision: "plan-r2", CompiledPlan: noDataPreflightPlan(t, "31", nil)}
	planWide := execution.GapScopeState{Status: execution.GapStatusGapped,
		ReasonCode: execution.ReasonCode(contract.ReasonExecutionBudgetExhausted), RequiredFullSlots: 1}
	marker := execution.GapGuardSnapshot{Identity: due.GapIdentity(), Status: execution.GapFound, MarkerRevision: 1,
		LastScheduleRevision: "plan-r2", Scopes: []execution.GapScopeState{planWide, gapped(2, 3)}}
	contractRef := noDataPreflightContract(t, []execution.DuePlan{due})
	recovery, err := execution.PlanGapRecoveryMutation(contractRef, due, execution.GapLoadResult{Items: []execution.GapGuardSnapshot{marker}})
	if err != nil || recovery == nil {
		t.Fatalf("recovery %+v (%v), want one", recovery, err)
	}
	kinds := map[execution.GapScope]execution.GapMutationKind{}
	for _, scope := range recovery.Scopes {
		kinds[scope.Scope] = scope.Kind
	}
	if kinds[execution.GapScope{}] != execution.GapClear || kinds[execution.GapScope{LevelID: 2, HasLevel: true}] != execution.GapWarmup {
		t.Fatalf("a whole round recovers %+v, want the Plan's statement cleared and Level 2 warmed", recovery.Scopes)
	}
}
