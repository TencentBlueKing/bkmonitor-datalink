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
	"encoding/json"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// realtimeProof is the proof the fixture Plan's Level is registered with.
var realtimeProof = execution.PartialProofRef{EvidenceKind: execution.PartialEvidenceOmissionStable, EvidenceVersion: 1,
	RuleID: "realtime_point_threshold", RuleVersion: 1, ProofDigest: strings.Repeat("e", 64)}

// partialRequest is the fixture request for plan with value, its PRIMARY
// come back PARTIAL with evidence its Level 5 is registered to prove an
// abnormal outcome from when registered, and the Plan's gap marker loaded
// open for that PARTIAL - the guard a round under it already has.
func partialRequest(t *testing.T, plan *strategy.CompiledPlan, value string, registered bool) execution.EvaluationRequest {
	t.Helper()
	// The Slot at 460 reads the minute from 400: far enough from zero for a
	// window of three minutes to look back over.
	req := requestFixtureAt(t, plan, 460, []contract.CanonicalRecordV2{{RecordID: strings.Repeat("b", 64), SourceTime: 400,
		BusinessID: "2", DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
		Values: map[string]json.RawMessage{"value": json.RawMessage(value)}, Dimensions: map[string]json.RawMessage{}, ReceivedTime: 400}}, nil)
	due := &req.Header.DuePlans[0]
	if registered {
		proof := realtimeProof
		due.PartialCapabilities = []execution.LevelPartialCapability{{LevelID: 5, Policy: execution.PartialProvableAbnormalOnly, Proof: &proof}}
	}
	digest, err := execution.DeriveDuePlanSetDigest(req.Header.DuePlans, req.Header.Requirements)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Contract.DuePlanSetDigest = digest
	for index := range req.Inputs {
		req.Inputs[index].Contract = req.Header.Contract
	}
	binding := &req.Inputs[0].Inputs[0]
	binding.Completeness, binding.Disposition = execution.CompletenessPartial, execution.AccessDegraded
	binding.ReasonCode = execution.ReasonCode(contract.ReasonQueryPartial)
	binding.PartialEvidence = &execution.PartialEvidence{Kind: execution.PartialEvidenceOmissionStable, Version: 1,
		EvidenceDigest: strings.Repeat("f", 64), OmissionOnly: true, ReturnedRecordsStable: true}
	applyVersion, err := execution.BuildApplyVersion(req.Header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	req.Gaps.Items[0] = execution.GapGuardSnapshot{
		Identity: execution.PlanGapIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration}, MarkerRevision: 1,
		PersistedApplyVersion: applyVersion, PersistedMutationDigest: "gap-digest", Status: execution.GapFound,
		LastScheduleRevision: due.ScheduleRevision,
		Scopes: []execution.GapScopeState{{Status: execution.GapStatusGapped, ReasonCode: execution.ReasonCode(contract.ReasonQueryPartial),
			RequiredFullSlots: plan.RequiredFullSlots()}},
	}
	return req
}

// evaluatePartial evaluates req and holds its result to the result
// contract, the expectation the evaluation does not write itself.
func evaluatePartial(t *testing.T, req execution.EvaluationRequest) execution.PlanEvaluationResult {
	t.Helper()
	result, err := newEvaluator(t).Evaluate(context.Background(), req)
	if err != nil {
		t.Fatalf("a series whose PRIMARY came back PARTIAL, provable, was not evaluated: %v", err)
	}
	if err := result.Validate(req); err != nil {
		t.Fatalf("the result contract refused the evaluation's result: %v", err)
	}
	if len(result.Plans) != 1 {
		t.Fatalf("plans=%+v", result.Plans)
	}
	return result.Plans[0]
}

// levelFact is the fact the round's State writes for Level 5 at the record,
// "" when it writes none.
func levelFact(plan execution.PlanEvaluationResult) (execution.LevelFactResult, execution.RuntimeLevelStateMutation) {
	if len(plan.StateResults) != 1 {
		return "", execution.RuntimeLevelStateMutation{}
	}
	mutation := plan.StateResults[0].Mutation
	var level execution.RuntimeLevelStateMutation
	for _, candidate := range mutation.Levels {
		if candidate.LevelID == 5 {
			level = candidate
		}
	}
	for _, point := range mutation.Points {
		if point.SourceTime != 400 {
			continue
		}
		for _, fact := range point.Levels {
			if fact.LevelID == 5 {
				return fact.Result, level
			}
		}
	}
	return "", level
}

// A round whose PRIMARY came back PARTIAL, its evidence one its Level is
// registered for, and whose point crosses the Level and its trigger (one in
// one), is ABNORMAL with one proof for the PARTIAL input - its requirement,
// dataset and evidence, the Level's proof - and writes the point ANOMALOUS,
// the Level GAPPED for the PARTIAL; the Plan decided degraded for it.
func TestAProvablePartialRoundThatCrossesItsTriggerIsAbnormalWithItsProof(t *testing.T) {
	plan := evaluatePartial(t, partialRequest(t, compiled(t), "60", true))
	if plan.Disposition != execution.PlanDecidedDegraded || plan.ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("Plan %q %q, want DECIDED_DEGRADED for QUERY_PARTIAL", plan.Disposition, plan.ReasonCode)
	}
	if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeAbnormal {
		t.Fatalf("outcomes %+v, want Level 5 ABNORMAL", plan.LevelOutcomes)
	}
	proofs := plan.LevelOutcomes[0].PartialProofs
	if len(proofs) != 1 || proofs[0].RequirementID != "main" || proofs[0].DatasetName != "main" ||
		proofs[0].EvidenceDigest != strings.Repeat("f", 64) || proofs[0].Proof != realtimeProof ||
		proofs[0].Result != execution.PartialProofProvenAbnormal {
		t.Fatalf("proofs %+v, want one closing the PARTIAL input with the Level's proof", proofs)
	}
	fact, level := levelFact(plan)
	if fact != execution.LevelFactAnomalous || level.HistoryCompleteness != execution.HistoryGapped ||
		level.GapReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("State fact %q, Level %+v; want the point ANOMALOUS, the Level GAPPED for QUERY_PARTIAL", fact, level)
	}
}

// A round of such an input whose point does not cross the Level is UNKNOWN
// for the PARTIAL, never NORMAL - points that did not arrive may have
// crossed - and writes the point UNAVAILABLE, the Level GAPPED: a hole, not
// a quiet minute.
func TestAProvablePartialRoundThatDoesNotCrossIsUnknownAndItsPointUnavailable(t *testing.T) {
	plan := evaluatePartial(t, partialRequest(t, compiled(t), "10", true))
	if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
		plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) || len(plan.LevelOutcomes[0].PartialProofs) != 0 {
		t.Fatalf("outcomes %+v, want Level 5 UNKNOWN for QUERY_PARTIAL, no proof", plan.LevelOutcomes)
	}
	fact, level := levelFact(plan)
	if fact != execution.LevelFactUnavailable || level.HistoryCompleteness != execution.HistoryGapped {
		t.Fatalf("State fact %q, Level %+v; want the point UNAVAILABLE, the Level GAPPED", fact, level)
	}
}

// A round whose point crosses the Level but not its trigger (two in three,
// nothing anomalous before) is UNKNOWN, and writes the point UNAVAILABLE, not
// ANOMALOUS: the result contract takes no anomalous fact for an UNKNOWN
// outcome of an input not whole (016 B3b, the second way).
func TestAProvablePartialRoundThatCrossesShortOfItsTriggerIsUnknownAndItsPointUnavailable(t *testing.T) {
	plan := evaluatePartial(t, partialRequest(t, compiledWindow(t, 3, 2), "60", true))
	if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown || len(plan.LevelOutcomes[0].PartialProofs) != 0 {
		t.Fatalf("outcomes %+v, want Level 5 UNKNOWN, no proof", plan.LevelOutcomes)
	}
	if fact, _ := levelFact(plan); fact != execution.LevelFactUnavailable {
		t.Fatalf("State fact %q, want the point UNAVAILABLE", fact)
	}
}

// A series whose PRIMARY came back PARTIAL and whose Level is not registered
// to prove anything from it is refused by the evaluation as before: the
// worker sets such a series aside, and nothing else may hand it over.
func TestAPartialRoundNotProvableIsRefusedAsBefore(t *testing.T) {
	_, err := newEvaluator(t).Evaluate(context.Background(), partialRequest(t, compiled(t), "60", false))
	if err == nil || !strings.Contains(err.Error(), "PRIMARY named input is not FULL and available") {
		t.Fatalf("Evaluate()=%v, want the PRIMARY refused as not FULL", err)
	}
}

// A series whose PRIMARY came back PARTIAL, provable, under a Plan marker
// open for another reason is refused as before: its proofs would need the
// guard held for the PARTIAL, which the stronger reason folds away.
func TestAPartialRoundUnderAMarkerOpenForAnotherReasonIsRefusedAsBefore(t *testing.T) {
	req := partialRequest(t, compiled(t), "60", true)
	req.Gaps.Items[0].Scopes[0].ReasonCode = execution.ReasonCode(contract.ReasonQueryTimeout)
	_, err := newEvaluator(t).Evaluate(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "PRIMARY named input is not FULL and available") {
		t.Fatalf("Evaluate()=%v, want the PRIMARY refused as not FULL", err)
	}
}

// The first PARTIAL round, no marker open yet - its own the worker writes -
// whose point does not cross: UNKNOWN for the PARTIAL, not the NORMAL its
// whole history would have let it be, the point unavailable and the Level
// GAPPED, which is the guard the UNKNOWN stands on until the marker is up.
func TestTheFirstProvablePartialRoundThatDoesNotCrossIsUnknownNotNormal(t *testing.T) {
	req := partialRequest(t, compiled(t), "10", true)
	req.Gaps.Items[0] = execution.GapGuardSnapshot{Identity: req.Gaps.Items[0].Identity, Status: execution.GapMissing}
	plan := evaluatePartial(t, req)
	if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
		plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("outcomes %+v, want Level 5 UNKNOWN for QUERY_PARTIAL", plan.LevelOutcomes)
	}
	fact, level := levelFact(plan)
	if fact != execution.LevelFactUnavailable || level.HistoryCompleteness != execution.HistoryGapped {
		t.Fatalf("State fact %q, Level %+v; want the point UNAVAILABLE, the Level GAPPED", fact, level)
	}
}

// A provable PARTIAL round of a Level that recovers by no window, its
// history whole and no marker open, whose point does not cross: the
// trigger judges it NORMAL - a Level with recovery on would judge it
// RECOVERY, which the evaluation holds for the round's incomplete input
// before it gets this far - and the round reads it UNKNOWN for the PARTIAL
// (the reason folded), the point UNAVAILABLE, the Level GAPPED, the Plan
// decided degraded, and the result contract takes it. Kept NORMAL, the
// contract would refuse the round.
func TestAProvablePartialRoundOfALevelWithoutRecoveryThatDoesNotCrossIsUnknownNotNormal(t *testing.T) {
	plan := compiledWindowEdited(t, 1, 1, nil, false, func(plan *contract.EvaluationPlanV2) {
		plan.StrategyIR.Levels[0].RecoveryPlan.Config = json.RawMessage(`{"enabled":false}`)
	})
	if plan.Levels().At(0).Recovery().Enabled {
		t.Fatal("fixture: the Level still recovers")
	}
	req := partialRequest(t, plan, "10", true)
	req.Gaps.Items[0] = execution.GapGuardSnapshot{Identity: req.Gaps.Items[0].Identity, Status: execution.GapMissing}
	result := evaluatePartial(t, req)
	if len(result.LevelOutcomes) != 1 || result.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
		result.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("outcomes %+v, want Level 5 UNKNOWN for QUERY_PARTIAL, not the NORMAL the trigger judges", result.LevelOutcomes)
	}
	fact, level := levelFact(result)
	if fact != execution.LevelFactUnavailable || level.HistoryCompleteness != execution.HistoryGapped {
		t.Fatalf("State fact %q, Level %+v; want the point UNAVAILABLE, the Level GAPPED", fact, level)
	}
	if result.Disposition != execution.PlanDecidedDegraded || result.ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("disposition %s %s, want DECIDED_DEGRADED for QUERY_PARTIAL", result.Disposition, result.ReasonCode)
	}
}

// A PARTIAL round's Level whose point crossed short of its trigger, its point
// written as a hole, is heard by the counter's observer (the
// count that says when the second way delays an alert); one whose point
// crossed its trigger, and one whose point did not cross, are not.
func TestAPartialRoundHearsTheLevelsItsCrossingWroteAsAHole(t *testing.T) {
	for name, cell := range map[string]struct {
		plan  *strategy.CompiledPlan
		value string
		want  uint32
	}{
		"crossing short of its trigger": {compiledWindow(t, 3, 2), "60", 1},
		"crossing its trigger":          {compiled(t), "60", 0},
		"not crossing":                  {compiled(t), "10", 0},
	} {
		var heard uint32
		evaluator := newEvaluator(t).WithRealtimePartialUnavailableLevels(func(levels uint32) { heard += levels })
		req := partialRequest(t, cell.plan, cell.value, true)
		result, err := evaluator.Evaluate(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := result.Validate(req); err != nil {
			t.Fatalf("%s: the result contract refused the result: %v", name, err)
		}
		if heard != cell.want {
			t.Errorf("%s: heard %d Levels written as a hole, want %d", name, heard, cell.want)
		}
	}
}
