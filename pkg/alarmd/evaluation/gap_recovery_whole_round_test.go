// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package evaluation

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// ringRatioOfZeros is a ring-ratio Level's round over a series whose every
// point is 0: its previous minute is in the dependency, whole, and 0 - which
// the history loader drops as Python does - so the Level cannot compare and
// is UNKNOWN for its own history, freezing, writing no State. previous, when
// given, replaces the dependency's rows.
func ringRatioOfZeros(t *testing.T, previous []contract.CanonicalRecordV2) execution.EvaluationRequest {
	t.Helper()
	return ringRatioOfZerosAt(t, 720, 1, previous)
}

// ringRatioOfZerosAt is ringRatioOfZeros for the record at source, its Level
// firing on one anomalous point in a window of window.
func ringRatioOfZerosAt(t *testing.T, source int64, window uint32, previous []contract.CanonicalRecordV2) execution.EvaluationRequest {
	t.Helper()
	plan := compiledG4PlanWithTrigger(t, strategy.DetectorKindRingRatioAmplitude, map[string]any{"ratio": 0, "shock": 1, "threshold": 0,
		"data_unit": "none", "algorithm_unit": "", "precision": 6},
		strategy.AlgorithmInputProjection{ValueFields: []string{"value"}, IdentityFields: []string{"host"}}, window, 1)
	request := requestFixtureForPlan(t, plan, []contract.CanonicalRecordV2{g4Record(source, "0", nil)}, nil)
	if previous == nil {
		previous = []contract.CanonicalRecordV2{g4Record(source-60, "0", nil)}
	}
	request.Inputs = []execution.SeriesEvaluationInputRequest{g4Input(t, request, map[string][]contract.CanonicalRecordV2{
		"primary": {g4Record(source, "0", nil)}, strategy.TraditionalHistoryDataset(strategy.DetectorKindRingRatioAmplitude, []int64{60}): previous})}
	return request
}

// evaluateWhole is the Plan request evaluated to, and what the result
// contract says of it.
func evaluateWhole(t *testing.T, request execution.EvaluationRequest) (execution.PlanEvaluationResult, error) {
	t.Helper()
	result, err := newEvaluator(t).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate() error = %v", err)
	}
	return result.Plans[0], result.Validate(request)
}

// A round whose inputs were whole is a healthy Slot for the Plan's gap
// marker, its Levels judged or not: the marker guards the round whose answer
// is unknown, and windows are cut by time, so once its warmup's worth of
// whole rounds has passed the unknown round is outside every window
// (execution.PlanGapRecoveryMutation). A Level that could not compare for its
// own history writes no State, and the marker a query timeout opened long
// before still warms on its rounds, and clears; until it does, the Level's
// UNKNOWN carries its reason. The round it clears on hands the guard to the
// Level's State - the reason and where it came from - as a round that writes
// the Level does. With no guard at all, the Level says its own reason.
func TestAGapMarkerWarmsOnRoundsWhoseInputsWereWholeThoughItsLevelCouldNotCompare(t *testing.T) {
	level := execution.GapScope{LevelID: 5, HasLevel: true}
	opened := execution.ReasonOrigin{Slot: 60, Cause: execution.ReasonCode(contract.ReasonQueryTimeout)}
	for _, c := range []struct {
		name     string
		observed uint32
		want     execution.GapMutationKind
	}{
		{"short of its warmup", 1, execution.GapWarmup},
		{"its last round", 4, execution.GapClear},
	} {
		t.Run(c.name, func(t *testing.T) {
			request := planGapMarkerFixtureOn(t, ringRatioOfZeros(t, nil), level, contract.ReasonQueryTimeout, 5, c.observed, "")
			request.Gaps.Items[0].Scopes[0].ReasonOriginSlot, request.Gaps.Items[0].Scopes[0].ReasonOriginCause = opened.Slot, opened.Cause
			plan, verdict := evaluateWhole(t, request)
			if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
				plan.LevelOutcomes[0].ReasonCode != opened.Cause {
				t.Fatalf("fixture: outcomes %+v; want UNKNOWN under the marker's reason", plan.LevelOutcomes)
			}
			if len(plan.GuardAfterState) != 1 || len(plan.GuardAfterState[0].Scopes) != 1 ||
				plan.GuardAfterState[0].Scopes[0].Kind != c.want || plan.GuardAfterState[0].Scopes[0].Scope != level {
				t.Fatalf("after a whole round, observed %d of 5: %+v; want a %s of its scope", c.observed, plan.GuardAfterState, c.want)
			}
			if c.want == execution.GapWarmup && len(plan.StateResults) != 0 {
				t.Fatalf("under the marker: %d State writes; want none", len(plan.StateResults))
			}
			if c.want == execution.GapClear {
				if len(plan.StateResults) != 1 || len(plan.StateResults[0].Mutation.Levels) != 1 {
					t.Fatalf("as the marker comes down: %d State writes; want the Level's", len(plan.StateResults))
				}
				if written := plan.StateResults[0].Mutation.Levels[0]; written.LevelID != level.LevelID ||
					written.HistoryCompleteness != execution.HistoryGapped || written.GapReasonCode != opened.Cause ||
					written.ReasonOrigin() != opened {
					t.Fatalf("the Level's State as the marker comes down: %+v; want it GAPPED under the marker's reason and origin", written)
				}
			}
			if verdict != nil {
				t.Fatalf("result contract: %v", verdict)
			}
		})
	}
	// No guard at all: the round says its own reason.
	plan, verdict := evaluateWhole(t, ringRatioOfZeros(t, nil))
	if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
		plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonHistoryGapped) || len(plan.GuardAfterState) != 0 || verdict != nil {
		t.Fatalf("no marker: outcomes %+v, recovery %+v, contract %v; want UNKNOWN for its own history, nothing to recover",
			plan.LevelOutcomes, plan.GuardAfterState, verdict)
	}
}

// A Level that advances on the round the marker comes down writes its State
// as it did before a frozen Level was handed the guard: under the marker's
// completeness - WARMING, for a marker warming - and its reason.
func TestALevelThatAdvancesAsTheMarkerComesDownWritesItsStateAsBefore(t *testing.T) {
	level := execution.GapScope{LevelID: 5, HasLevel: true}
	request := planGapMarkerFixtureOn(t, unevidencedRecoveryFixture(t), level, contract.ReasonQueryTimeout, 2, 1, "")
	plan, verdict := evaluateWhole(t, request)
	if len(plan.GuardAfterState) != 1 || len(plan.GuardAfterState[0].Scopes) != 1 ||
		plan.GuardAfterState[0].Scopes[0].Kind != execution.GapClear {
		t.Fatalf("fixture: recovery %+v; want the marker's scope cleared", plan.GuardAfterState)
	}
	if len(plan.StateResults) != 1 || len(plan.StateResults[0].Mutation.Levels) != 1 {
		t.Fatalf("fixture: %d State writes; want the Level's", len(plan.StateResults))
	}
	if written := plan.StateResults[0].Mutation.Levels[0]; written.HistoryCompleteness != execution.HistoryWarming ||
		written.GapReasonCode != execution.ReasonCode(contract.ReasonQueryTimeout) {
		t.Fatalf("the advancing Level's State as the marker comes down: %+v; want it WARMING under the marker's reason", written)
	}
	if verdict != nil {
		t.Fatalf("result contract: %v", verdict)
	}
}

// A round is no healthy Slot for the marker when an input it read for the
// Plan did not come back whole - a dependency not completed, or completed
// empty: the series could not be judged for want of it, which is the
// marker's business, not the Level's own history - nor when the series'
// State could not be read. None of them warms it.
func TestAGapMarkerDoesNotWarmOnARoundShortOfItsInputsOrItsState(t *testing.T) {
	level := execution.GapScope{LevelID: 5, HasLevel: true}
	for _, c := range []struct {
		name  string
		shape func(*execution.EvaluationRequest)
	}{
		{"its dependency not completed", func(request *execution.EvaluationRequest) {
			for index := range request.Inputs[0].Inputs {
				binding := &request.Inputs[0].Inputs[index]
				if binding.Role != execution.InputRolePrimary {
					binding.Completeness, binding.Disposition = execution.CompletenessUnavailable, execution.AccessUnavailable
					binding.DataState, binding.ReasonCode = execution.DataStateUnknown, execution.ReasonCode(contract.ReasonQueryTimeout)
					binding.Dataset, binding.View = nil, nil
				}
			}
		}},
		{"its dependency completed empty", func(request *execution.EvaluationRequest) {
			*request = ringRatioOfZeros(t, []contract.CanonicalRecordV2{})
		}},
		{"its State not read", func(request *execution.EvaluationRequest) {
			request.State.Items[0].Status = execution.StateRetryableIO
			request.State.Items[0].ReasonCode = execution.ReasonCode(contract.ReasonRedisUnavailable)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			request := ringRatioOfZeros(t, nil)
			c.shape(&request)
			request = planGapMarkerFixtureOn(t, request, level, contract.ReasonQueryTimeout, 5, 4, "")
			result, err := newEvaluator(t).Evaluate(context.Background(), request)
			if err != nil {
				t.Fatalf("Evaluate() error = %v", err)
			}
			if plan := result.Plans[0]; len(plan.GuardAfterState) != 0 {
				t.Fatalf("warmed %+v on a round short of what it read; want nothing", plan.GuardAfterState)
			}
		})
	}
}
