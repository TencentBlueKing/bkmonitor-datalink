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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// guardedRecordAt is where the records of these cells lie: far enough from
// zero that six hour-long periods back is still after it.
const guardedRecordAt = 2 * 86400

// windowPlanEvery is a Level of a window of 5 positions, 2 of them to fire,
// recovering on one window - 5 required points, the trigger's window and its
// recovery's less the position they share - detected every interval seconds.
func windowPlanEvery(t *testing.T, interval uint32) *strategy.CompiledPlan {
	t.Helper()
	plan := compiledWindowEdited(t, 5, 2, nil, false, func(p *contract.EvaluationPlanV2) {
		p.StrategyIR.ExecutionSemantics.EvaluationInterval = interval
		level := &p.StrategyIR.Levels[0]
		config := map[string]any{}
		if err := json.Unmarshal(level.TriggerPlan.Config, &config); err != nil {
			t.Fatal(err)
		}
		config["step_seconds"] = interval
		payload, err := json.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		level.TriggerPlan.Config = payload
	})
	if points := plan.Levels().At(0).RequiredDetectHistoryPoints(); points != 5 {
		t.Fatalf("fixture: %d required points, want 5", points)
	}
	return plan
}

// windowRoundUnder is the Level's round of one quiet point at
// guardedRecordAt, its window holding nothing else, under a guard a query
// timeout raised; written is when the Level was last written with a fact of
// its own.
func windowRoundUnder(t *testing.T, plan *strategy.CompiledPlan, written int64) execution.EvaluationRequest {
	t.Helper()
	request := requestFixtureForPlan(t, plan, []contract.CanonicalRecordV2{{
		RecordID: strings.Repeat("b", 64), SourceTime: guardedRecordAt,
		DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
		Values:            map[string]json.RawMessage{"value": json.RawMessage(`10`)},
		Dimensions:        map[string]json.RawMessage{},
	}}, nil)
	guardLevel(&request, contract.ReasonQueryTimeout, written)
	return request
}

// guardLevel loads the series' Level GAPPED under reason, last written with
// a fact of its own at written.
func guardLevel(request *execution.EvaluationRequest, reason string, written int64) {
	request.State.Items[0].Status = execution.StateFoundGapped
	level := &request.State.Items[0].Levels[0]
	level.HistoryCompleteness, level.GapReasonCode = execution.HistoryGapped, execution.ReasonCode(reason)
	level.LastProcessedEventTime = written
}

func evaluated(t *testing.T, request execution.EvaluationRequest) execution.EvaluationResult {
	t.Helper()
	result, err := newEvaluator(t).Evaluate(context.Background(), request)
	if err != nil {
		t.Fatalf("Evaluate() error = %v", err)
	}
	return result
}

// A guard the Level's State holds carries its reason for as long as the
// Level was last written with a fact of its own no more than its required
// points, the Plan's period apart, before the record. Five periods back, the
// UNKNOWN carries it; six back, the round says its own reason - the GAPPED
// history the guard still holds it to - never NORMAL. A minute's period and
// an hour's alike.
func TestALevelGuardCarriesItsReasonForItsWindowsSpanAfterItsLastWrite(t *testing.T) {
	for _, interval := range []uint32{60, 3600} {
		plan := windowPlanEvery(t, interval)
		span := 5 * int64(interval)
		t.Run("its span back", func(t *testing.T) {
			plan, verdict := evaluateWhole(t, windowRoundUnder(t, plan, guardedRecordAt-span))
			if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
				plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryTimeout) {
				t.Fatalf("every %d s, written %d s back: outcomes %+v; want UNKNOWN under the guard", interval, span, plan.LevelOutcomes)
			}
			if verdict != nil {
				t.Fatalf("result contract: %v", verdict)
			}
		})
		t.Run("a period further", func(t *testing.T) {
			plan, verdict := evaluateWhole(t, windowRoundUnder(t, plan, guardedRecordAt-span-int64(interval)))
			if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
				plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonHistoryGapped) || plan.LevelOutcomes[0].ReasonCarried {
				t.Fatalf("every %d s, written %d s back: outcomes %+v; want UNKNOWN for its own GAPPED history", interval,
					span+int64(interval), plan.LevelOutcomes)
			}
			if verdict != nil {
				t.Fatalf("result contract: %v", verdict)
			}
		})
	}
}

// loadWritten is request's series loaded as the State mutation wrote it.
func loadWritten(t *testing.T, request *execution.EvaluationRequest, mutation execution.StateMutation) {
	t.Helper()
	history, err := execution.MergedHistory(mutation.BaseHistory, mutation.Points, mutation.RetentionPoints)
	if err != nil {
		t.Fatal(err)
	}
	view := &request.State.Items[0]
	view.History, view.Status = history, execution.StateFoundGapped
	for index, written := range mutation.Levels {
		view.Levels[index] = execution.RuntimeLevelStateView{LevelID: written.LevelID,
			LevelStateCompatibility: written.LevelStateCompatibility, HistoryCompleteness: written.HistoryCompleteness,
			GapReasonCode: written.GapReasonCode, GapReasonOriginSlot: written.GapReasonOriginSlot,
			WarmupRequirementRef: written.WarmupRequirementRef, LastProcessedEventTime: written.LastProcessedEventTime,
			LastRealPointTime: written.LastRealPointTime}
	}
}

// A one-point window, its Level not written for ten periods under a query
// timeout's guard and recovering on nothing - a quiet window is NORMAL, never
// a RECOVERY: the first round that can judge again is quiet and fills the
// window by itself, and releases no NORMAL: it is UNKNOWN. The guard carries its reason
// no longer, but holds the Level until its history converges, as it always
// has: the round advances under it, GAPPED, and the next one, its window full
// at the last processed record, is NORMAL. The result contract holds it there
// too: that first round said NORMAL is refused, the guard still up.
func TestAOnePointLevelLongFrozenAdvancesOnceUnderItsLapsedGuardBeforeItIsNormal(t *testing.T) {
	plan := compiledWindowEdited(t, 1, 1, nil, false, func(p *contract.EvaluationPlanV2) {
		p.StrategyIR.Levels[0].RecoveryPlan.Config = json.RawMessage(`{"enabled":false,"consecutive_windows":1}`)
	})
	quiet := func(source int64) []contract.CanonicalRecordV2 {
		return []contract.CanonicalRecordV2{{RecordID: fmt.Sprintf("%064x", source), SourceTime: source,
			DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
			Values:            map[string]json.RawMessage{"value": json.RawMessage(`10`)},
			Dimensions:        map[string]json.RawMessage{}}}
	}
	first := requestFixtureForPlan(t, plan, quiet(guardedRecordAt), nil)
	guardLevel(&first, contract.ReasonQueryTimeout, guardedRecordAt-10*60)
	once, verdict := evaluateWhole(t, first)
	if len(once.LevelOutcomes) != 1 || once.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
		once.LevelOutcomes[0].ReasonCarried || verdict != nil {
		t.Fatalf("first round: outcomes %+v, contract %v; want UNKNOWN, no reason carried", once.LevelOutcomes, verdict)
	}
	if len(once.StateResults) != 1 || once.StateResults[0].Mutation.Levels[0].HistoryCompleteness != execution.HistoryGapped {
		t.Fatalf("first round: State %+v; want the Level advanced under its guard, GAPPED", once.StateResults)
	}
	said := evaluated(t, first)
	said.Result, said.ReasonCode, said.ReasonCarried, said.ReasonOrigin = observability.ResultSuccess,
		execution.ReasonCode(observability.ReasonNone), false, execution.ReasonOrigin{}
	decided := &said.Plans[0]
	decided.Disposition, decided.ReasonCode, decided.ReasonCarried, decided.ReasonOrigin = execution.PlanDecided,
		execution.ReasonCode(observability.ReasonNone), false, execution.ReasonOrigin{}
	normal := &decided.LevelOutcomes[0]
	normal.Outcome, normal.ReasonCode, normal.GuardTail = execution.LevelOutcomeNormal, execution.ReasonCode(observability.ReasonNone), false
	*normal = normal.WithReasonOrigin(execution.ReasonOrigin{})
	var refused *execution.ResultContractError
	if err := said.Validate(first); !errors.As(err, &refused) || refused.Code() != "OUTCOME_BUSINESS_UNDER_ACTIVE_GUARD" {
		t.Fatalf("first round said NORMAL: %v; want it refused as NORMAL under an active guard", err)
	}
	next := requestFixtureForPlan(t, plan, quiet(guardedRecordAt+60), nil)
	loadWritten(t, &next, once.StateResults[0].Mutation)
	then, verdict := evaluateWhole(t, next)
	if len(then.LevelOutcomes) != 1 || then.LevelOutcomes[0].Outcome != execution.LevelOutcomeNormal || verdict != nil {
		t.Fatalf("next round: outcomes %+v, contract %v; want NORMAL, its window full at the last processed record",
			then.LevelOutcomes, verdict)
	}
}

// ringRatioOfZerosUnder is a ring ratio's round over a series of zeros at
// source, in a window of five, with the Level's State GAPPED for a query
// timeout opened at the Slot of origin, last written with a fact of its own
// at written.
func ringRatioOfZerosUnder(t *testing.T, source, written int64) execution.EvaluationRequest {
	t.Helper()
	request := ringRatioOfZerosAt(t, source, 5, nil)
	guardLevel(&request, contract.ReasonQueryTimeout, written)
	request.State.Items[0].Levels[0].GapReasonOriginSlot = 60
	return request
}

// A ring ratio over a series of zeros, in a window of five, its inputs whole:
// the Level cannot compare and writes nothing, and the guard the gap marker
// handed its State as it came down carries its reason for five periods, then
// no longer; from then on the Level says its own reason, HISTORY_GAPPED, and
// writes its own guard.
func TestALevelThatCannotCompareSaysItsOwnReasonOnceItsHandedGuardLapses(t *testing.T) {
	level := execution.GapScope{LevelID: 5, HasLevel: true}
	clearing := planGapMarkerFixtureOn(t, ringRatioOfZerosAt(t, 720, 5, nil), level, contract.ReasonQueryTimeout, 5, 4, "")
	if points := clearing.Header.DuePlans[0].CompiledPlan.Levels().At(0).RequiredDetectHistoryPoints(); points != 5 {
		t.Fatalf("fixture: %d required points, want 5", points)
	}
	handed, verdict := evaluateWhole(t, clearing)
	if verdict != nil || len(handed.StateResults) != 1 || len(handed.GuardAfterState) != 1 {
		t.Fatalf("fixture: the marker's last round wrote %+v, recovered %+v, contract %v", handed.StateResults, handed.GuardAfterState, verdict)
	}
	for _, c := range []struct {
		name    string
		periods int64
		want    string
		writes  int
	}{
		{"five periods on, its span", 5, contract.ReasonQueryTimeout, 0},
		{"six periods on, past it", 6, contract.ReasonHistoryGapped, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			request := ringRatioOfZerosAt(t, 720+60*c.periods, 5, nil)
			loadWritten(t, &request, handed.StateResults[0].Mutation)
			plan, verdict := evaluateWhole(t, request)
			if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
				plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(c.want) {
				t.Fatalf("outcomes %+v; want UNKNOWN for %s", plan.LevelOutcomes, c.want)
			}
			if len(plan.StateResults) != c.writes {
				t.Fatalf("%d State writes; want %d", len(plan.StateResults), c.writes)
			}
			if c.writes == 1 {
				if own := plan.StateResults[0].Mutation.Levels[0]; own.HistoryCompleteness != execution.HistoryGapped ||
					own.GapReasonCode != execution.ReasonCode(contract.ReasonHistoryGapped) {
					t.Fatalf("the Level's own guard: %+v; want it GAPPED for HISTORY_GAPPED", own)
				}
			}
			if verdict != nil {
				t.Fatalf("result contract: %v", verdict)
			}
		})
	}
}

// The result contract reads a Level's stored guard as the evaluator does: a
// record's result under the guard, carrying its reason and writing nothing,
// is refused for the same record once the guard has lapsed - a lapsed guard
// is no durable guard of that reason - and the result of a record whose guard
// lapsed, its own reason under a guard of its own, is refused while the guard
// holds, for not carrying the guard's reason.
func TestTheResultContractReadsALevelGuardsLapseAsTheEvaluatorDoes(t *testing.T) {
	source := int64(720 + 6*60)
	holding, lapsed := ringRatioOfZerosUnder(t, source, source-5*60), ringRatioOfZerosUnder(t, source, source-6*60)
	underGuard, afterIt := evaluated(t, holding), evaluated(t, lapsed)
	if err := underGuard.Validate(holding); err != nil {
		t.Fatalf("fixture: the guarded record's result: %v", err)
	}
	if err := afterIt.Validate(lapsed); err != nil {
		t.Fatalf("fixture: the lapsed record's result: %v", err)
	}
	if err := underGuard.Validate(lapsed); err == nil {
		t.Fatalf("a result carrying a lapsed guard's reason, nothing written, %+v: accepted", underGuard.Plans[0].LevelOutcomes)
	}
	if err := afterIt.Validate(holding); err == nil {
		t.Fatalf("a result dropping a holding guard's reason, %+v: accepted", afterIt.Plans[0].LevelOutcomes)
	}
}

// A Level the Plan's gap marker still covers stays under it whatever became
// of the guard its State holds: lapsed, the marker's reason is carried; held
// for another reason - the marker re-opened for a new one after a batch of
// the Slot handed the old one to the Level's State - the marker's too.
func TestALevelUnderTheMarkerCarriesItsReasonWhateverItsOwnGuard(t *testing.T) {
	level := execution.GapScope{LevelID: 5, HasLevel: true}
	source := int64(720 + 6*60)
	for _, c := range []struct {
		name    string
		written int64
	}{
		{"its own guard lapsed", source - 6*60},
		{"its own guard holding", source - 60},
	} {
		t.Run(c.name, func(t *testing.T) {
			request := ringRatioOfZerosUnder(t, source, c.written)
			request = planGapMarkerFixtureOn(t, request, level, contract.ReasonQueryRejected, 5, 0, "")
			plan, verdict := evaluateWhole(t, request)
			if len(plan.LevelOutcomes) != 1 || plan.LevelOutcomes[0].Outcome != execution.LevelOutcomeUnknown ||
				plan.LevelOutcomes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryRejected) {
				t.Fatalf("outcomes %+v; want UNKNOWN under the marker's reason", plan.LevelOutcomes)
			}
			if verdict != nil {
				t.Fatalf("result contract: %v", verdict)
			}
		})
	}
}

// Two records of one series in one Slot, the guard loaded written five
// periods before the first - in its span for the first, past it for the
// second: the first advances under the guard and writes the Level, and the
// second reads that write, so its guard holds and its UNKNOWN carries the
// reason. The result contract reads the State as it was loaded, the guard
// lapsed for the second record, and so asks no reason of it; the exact
// durable guard is the one the record writes. Only looser, never refused.
func TestASecondRecordOfASlotReadsTheGuardItsFirstWrote(t *testing.T) {
	plan := windowPlanEvery(t, 60)
	first := int64(guardedRecordAt)
	request := requestFixtureForPlan(t, plan, []contract.CanonicalRecordV2{
		{RecordID: fmt.Sprintf("%064x", first), SourceTime: first,
			DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
			Values:            map[string]json.RawMessage{"value": json.RawMessage(`10`)}, Dimensions: map[string]json.RawMessage{}},
		{RecordID: fmt.Sprintf("%064x", first+60), SourceTime: first + 60,
			DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
			Values:            map[string]json.RawMessage{"value": json.RawMessage(`10`)}, Dimensions: map[string]json.RawMessage{}},
	}, nil)
	guardLevel(&request, contract.ReasonQueryTimeout, first-5*60)
	plan2, verdict := evaluateWhole(t, request)
	if len(plan2.LevelOutcomes) != 2 {
		t.Fatalf("outcomes %+v; want one a record", plan2.LevelOutcomes)
	}
	for _, outcome := range plan2.LevelOutcomes {
		if outcome.Outcome != execution.LevelOutcomeUnknown || outcome.ReasonCode != execution.ReasonCode(contract.ReasonQueryTimeout) {
			t.Fatalf("record at %d: %+v; want UNKNOWN under the guard", outcome.Record.SourceTime, outcome)
		}
	}
	if verdict != nil {
		t.Fatalf("result contract: %v", verdict)
	}
}
