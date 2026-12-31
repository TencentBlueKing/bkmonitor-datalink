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
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// The point is the first of its period, the minute from 400, to cross; the
// Slot of that period evaluates at 460. The periods before it start at 340
// and 280.
const (
	earlyPeriod  = int64(400)
	earlyBefore  = int64(340)
	earlyEarlier = int64(280)
)

// earlyRequest is the point's record over its committed history, as the
// period's Slot would evaluate it: one series, one Plan, its State read.
func earlyRequest(t *testing.T, plan *strategy.CompiledPlan, value string, history []execution.StateHistoryPoint) execution.EvaluationRequest {
	t.Helper()
	return requestFixtureAt(t, plan, earlyPeriod+60, []contract.CanonicalRecordV2{{RecordID: strings.Repeat("b", 64),
		SourceTime: earlyPeriod, BusinessID: "2", DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
		Values: map[string]json.RawMessage{"value": json.RawMessage(value)}, Dimensions: map[string]json.RawMessage{},
		ReceivedTime: earlyPeriod}}, history)
}

// committed is a period's point as its Slot committed it, every Level of
// plan at result.
func committed(plan *strategy.CompiledPlan, id string, start int64, result execution.LevelFactResult) execution.StateHistoryPoint {
	point := execution.StateHistoryPoint{RecordID: strings.Repeat(id, 64), SourceTime: start}
	for _, level := range plan.Levels().Copy() {
		point.Levels = append(point.Levels, execution.StateLevelFact{LevelID: level.Definition().LevelID,
			DetectFingerprint: level.Fingerprints().Detect, Result: result})
	}
	return point
}

// abnormalEvents is the ABNORMAL events an evaluation of one Plan wrote.
func abnormalEvents(plan execution.PlanEvaluationResult) []string {
	var ids []string
	for _, state := range plan.StateResults {
		for _, event := range state.Events {
			if event.EventKind == contract.TriggerEventAbnormal {
				ids = append(ids, event.EventID)
			}
		}
	}
	return ids
}

// closingEvents is the ABNORMAL events the period's Slot writes as it
// closes with history committed: the evaluation the early one has to match.
func closingEvents(t *testing.T, req execution.EvaluationRequest) []string {
	t.Helper()
	result, err := newEvaluator(t).Evaluate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := result.Validate(req); err != nil {
		t.Fatal(err)
	}
	return abnormalEvents(result.Plans[0])
}

func judgeEarly(t *testing.T, req execution.EvaluationRequest, open ...int64) EarlyJudgement {
	t.Helper()
	judged, err := newEvaluator(t).JudgeEarly(context.Background(), req, open)
	if err != nil {
		t.Fatalf("judged early: %v", err)
	}
	return judged
}

// A trigger of one in one has no period before it to turn on: the first
// point to cross fires, with the event its Slot writes as the period closes
// (016 B5 section 6, cell 1).
func TestAPointThatCrossesATriggerOfOneInOneFiresEarlyWithItsClosingEvent(t *testing.T) {
	plan := compiled(t)
	req := earlyRequest(t, plan, "60", nil)
	judged := judgeEarly(t, req)
	if judged.Result != EarlyAbnormal {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyAbnormal)
	}
	early, closing := abnormalEvents(judged.Plan), closingEvents(t, req)
	if len(closing) != 1 || len(early) != 1 || early[0] != closing[0] {
		t.Fatalf("early events %v, the closing Slot's %v: want the one event", early, closing)
	}
}

// A point that does not cross is not ABNORMAL whichever way: nothing early.
func TestAPointThatDoesNotCrossIsNotAbnormalEarly(t *testing.T) {
	judged := judgeEarly(t, earlyRequest(t, compiled(t), "10", nil))
	if judged.Result != EarlyNotAbnormal || len(abnormalEvents(judged.Plan)) != 0 {
		t.Fatalf("judged %q with %v, want %q and no event", judged.Result, abnormalEvents(judged.Plan), EarlyNotAbnormal)
	}
}

// Two in three, the period before still open and none anomalous committed:
// crossing it the record is ABNORMAL, not crossing or a hole it is not. The
// point waits for its period to close (016 B5 section 6,
// cell 2).
func TestAPointWhoseTriggerTurnsOnAnOpenPeriodIsDeferred(t *testing.T) {
	plan := compiledWindow(t, 3, 2)
	req := earlyRequest(t, plan, "60", []execution.StateHistoryPoint{committed(plan, "a", earlyEarlier, execution.LevelFactNormal)})
	if judged := judgeEarly(t, req, earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyDeferredOpenPeriod)
	}
}

// Two in three, the period before it anomalous and committed, the one before
// that open: two anomalous whichever way it closes. The point fires, with
// the event its Slot writes as the period closes, whether the open period
// closes crossing, not crossing or as a hole (016 B5 section 6, cell 3).
func TestAPointWhoseTriggerHoldsHoweverTheOpenPeriodClosesFiresEarly(t *testing.T) {
	plan := compiledWindow(t, 3, 2)
	anomalous := committed(plan, "a", earlyEarlier, execution.LevelFactAnomalous)
	judged := judgeEarly(t, earlyRequest(t, plan, "60", []execution.StateHistoryPoint{anomalous}), earlyBefore)
	if judged.Result != EarlyAbnormal {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyAbnormal)
	}
	early := abnormalEvents(judged.Plan)
	for _, closed := range []execution.LevelFactResult{execution.LevelFactAnomalous, execution.LevelFactNormal, execution.LevelFactUnavailable} {
		closing := closingEvents(t, earlyRequest(t, plan, "60", []execution.StateHistoryPoint{anomalous,
			committed(plan, "d", earlyBefore, closed)}))
		if len(closing) != 1 || len(early) != 1 || early[0] != closing[0] {
			t.Errorf("the open period closed %s: early events %v, the closing Slot's %v", closed, early, closing)
		}
	}
}

// An event written early counts the anomalies known by then and begins at the first of them: it is the event of the
// open period closing without crossing, whole - its content, its count, when it began. However the period does close,
// the event its Slot writes counts no fewer and begins no later, so nothing the early one said is taken back.
func TestAnEventWrittenEarlyCountsTheAnomaliesKnownByThen(t *testing.T) {
	plan := compiledWindow(t, 3, 2)
	for name, test := range map[string]struct {
		known, open int64
	}{"the open period last": {earlyEarlier, earlyBefore}, "the open period first": {earlyBefore, earlyEarlier}} {
		t.Run(name, func(t *testing.T) {
			event := func(judged execution.PlanEvaluationResult) (contract.TriggerEventV1, contract.TriggerWindowEvidenceV1) {
				t.Helper()
				for _, state := range judged.StateResults {
					for _, event := range state.Events {
						if event.EventKind == contract.TriggerEventAbnormal && len(event.LevelResults) == 1 {
							return event, event.LevelResults[0].DecisionWindow.Trigger
						}
					}
				}
				t.Fatal("no ABNORMAL event")
				return contract.TriggerEventV1{}, contract.TriggerWindowEvidenceV1{}
			}
			known := committed(plan, "a", test.known, execution.LevelFactAnomalous)
			judged := judgeEarly(t, earlyRequest(t, plan, "60", []execution.StateHistoryPoint{known}), test.open)
			if judged.Result != EarlyAbnormal {
				t.Fatalf("judged %q, want %q", judged.Result, EarlyAbnormal)
			}
			early, said := event(judged.Plan)
			if said.ObservedAnomalies != 2 || said.AnomalyBeginTime != test.known {
				t.Errorf("early: %d anomalies since %d, want the two known, since %d", said.ObservedAnomalies, said.AnomalyBeginTime, test.known)
			}
			for _, closed := range []execution.LevelFactResult{execution.LevelFactAnomalous, execution.LevelFactNormal, execution.LevelFactUnavailable} {
				history := []execution.StateHistoryPoint{known, committed(plan, "d", test.open, closed)}
				slices.SortFunc(history, func(left, right execution.StateHistoryPoint) int { return int(left.SourceTime - right.SourceTime) })
				req := earlyRequest(t, plan, "60", history)
				result, err := newEvaluator(t).Evaluate(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				closing, window := event(result.Plans[0])
				if window.ObservedAnomalies < said.ObservedAnomalies || window.AnomalyBeginTime > said.AnomalyBeginTime {
					t.Errorf("the open period closed %s: %d anomalies since %d, the early event said %d since %d", closed,
						window.ObservedAnomalies, window.AnomalyBeginTime, said.ObservedAnomalies, said.AnomalyBeginTime)
				}
				if closed == execution.LevelFactNormal && !reflect.DeepEqual(early, closing) {
					t.Errorf("the open period closed without crossing: the early event\n%+v\nis not the closing one\n%+v", early, closing)
				}
			}
		})
	}
}

// More periods open than are judged: deferred without an evaluation - the
// request, with no input, is one the evaluator refuses (016 B5 section 6,
// cell 4c).
func TestAPointWithMorePeriodsOpenThanJudgedIsDeferredUnevaluated(t *testing.T) {
	req := earlyRequest(t, compiledWindow(t, 4, 2), "60", nil)
	if _, err := newEvaluator(t).Evaluate(context.Background(), execution.EvaluationRequest{Header: req.Header}); err == nil {
		t.Fatal("fixture: a request without input was evaluated")
	}
	req.Inputs = nil
	if judged := judgeEarly(t, req, earlyPeriod-180, earlyEarlier, earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyDeferredOpenPeriod)
	}
}

// compiledTwoLevelsEarly is Level 5 two in three and Level 6, beside it, one
// in one: a point crossing both fires Level 6 alone.
func compiledTwoLevelsEarly(t *testing.T) *strategy.CompiledPlan {
	t.Helper()
	return compiledWindowEdited(t, 3, 2, nil, false, func(plan *contract.EvaluationPlanV2) {
		second := plan.StrategyIR.Levels[0]
		second.Definition.LevelID, second.Definition.Priority = 6, 2
		second.TriggerPlan.Config = json.RawMessage(`{"window_size":1,"required_anomalies":1,"step_seconds":60}`)
		plan.StrategyIR.Levels = append(plan.StrategyIR.Levels, second)
	})
}

// Two Levels, one satisfied by the point alone and one that needs the open
// period: the record is ABNORMAL however the period closes, but not at the
// same Levels, so its event is not the one its Slot writes as it closes. It
// waits (016 B5 section 6, cell 4).
func TestAPointWhoseLevelsTurnOnAnOpenPeriodIsDeferredThoughItsRecordIsAbnormal(t *testing.T) {
	plan := compiledTwoLevelsEarly(t)
	if plan.Levels().Len() != 2 {
		t.Fatalf("fixture: %d Levels", plan.Levels().Len())
	}
	history := []execution.StateHistoryPoint{committed(plan, "a", earlyEarlier, execution.LevelFactNormal)}
	req := requestFixtureTwoLevelsAt(t, plan, json.RawMessage(`60`), history, earlyPeriod)
	for _, closed := range []execution.LevelFactResult{execution.LevelFactAnomalous, execution.LevelFactNormal} {
		closing := closingEvents(t, requestFixtureTwoLevelsAt(t, plan, json.RawMessage(`60`),
			append(slices.Clone(history), committed(plan, "d", earlyBefore, closed)), earlyPeriod))
		if len(closing) != 1 {
			t.Fatalf("fixture: the open period closed %s, the closing Slot wrote %v, want one ABNORMAL event", closed, closing)
		}
	}
	if judged := judgeEarly(t, req, earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyDeferredOpenPeriod)
	}
}

// recoveringAfter is plan with Level id's recovery asking for windows
// consecutive windows its trigger misses.
func recoveringAfter(t *testing.T, plan *contract.EvaluationPlanV2, id uint32, windows string) {
	t.Helper()
	for index := range plan.StrategyIR.Levels {
		level := &plan.StrategyIR.Levels[index]
		if level.Definition.LevelID != id {
			continue
		}
		config := string(level.RecoveryPlan.Config)
		if !strings.Contains(config, `"consecutive_windows":1`) {
			t.Fatalf("fixture: Level %d recovery %s", id, config)
		}
		level.RecoveryPlan.Config = json.RawMessage(strings.Replace(config, `"consecutive_windows":1`, `"consecutive_windows":`+windows, 1))
		return
	}
	t.Fatalf("fixture: no Level %d", id)
}

// earlyHeldHistory is the series' committed history for a point at n whose
// Level of three in three is held from recovering: n-5 to n-3 anomalous,
// n-2 normal, at every Level.
func earlyHeldHistory(plan *strategy.CompiledPlan) []execution.StateHistoryPoint {
	return []execution.StateHistoryPoint{
		committed(plan, "1", earlyPeriod-300, execution.LevelFactAnomalous),
		committed(plan, "2", earlyPeriod-240, execution.LevelFactAnomalous),
		committed(plan, "3", earlyPeriod-180, execution.LevelFactAnomalous),
		committed(plan, "4", earlyEarlier, execution.LevelFactNormal),
	}
}

// Level 6 one in one fires on the point. Level 5 three in three, its
// recovery four windows long, is held: crossing or not, the open period
// leaves its window whole and the Level NORMAL, in the event's Levels; as a
// hole it leaves the window short and the Level UNKNOWN, out of them, so the
// event the period's Slot writes as it closes is another. Only the hole
// tells the point to wait (016 B5 section 2.1, cell 4b).
func TestAPointWhoseEventTurnsOnAnOpenPeriodClosingAsAHoleIsDeferred(t *testing.T) {
	plan := compiledTwoLevelsShaped(t, "50", "50", func(plan *contract.EvaluationPlanV2) {
		for index := range plan.StrategyIR.Levels {
			if plan.StrategyIR.Levels[index].Definition.LevelID == 5 {
				plan.StrategyIR.Levels[index].TriggerPlan.Config = json.RawMessage(`{"window_size":3,"required_anomalies":3,"step_seconds":60}`)
			}
		}
		recoveringAfter(t, plan, 5, "4")
	})
	history := earlyHeldHistory(plan)
	closing := map[execution.LevelFactResult][]string{}
	for _, closed := range []execution.LevelFactResult{execution.LevelFactAnomalous, execution.LevelFactNormal, execution.LevelFactUnavailable} {
		closing[closed] = closingEvents(t, requestFixtureTwoLevelsAt(t, plan, json.RawMessage(`60`),
			append(slices.Clone(history), committed(plan, "d", earlyBefore, closed)), earlyPeriod))
		if len(closing[closed]) != 1 {
			t.Fatalf("fixture: the open period closed %s, the closing Slot wrote %v, want one ABNORMAL event", closed, closing[closed])
		}
	}
	if !slices.Equal(closing[execution.LevelFactAnomalous], closing[execution.LevelFactNormal]) ||
		slices.Equal(closing[execution.LevelFactNormal], closing[execution.LevelFactUnavailable]) {
		t.Fatalf("fixture: closing events %v, want crossing and not crossing alike and the hole apart", closing)
	}
	req := requestFixtureTwoLevelsAt(t, plan, json.RawMessage(`60`), history, earlyPeriod)
	if judged := judgeEarly(t, req, earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyDeferredOpenPeriod)
	}
}

// One Level three in three, held from recovering: NORMAL whether the open
// period crosses or not, UNKNOWN as a hole. Nothing fires either way; the
// point is deferred, for it is a Level's result that turns on the period,
// not judged not abnormal.
func TestAPointWhoseLevelTurnsUnknownOnAHoleIsDeferredNotNotAbnormal(t *testing.T) {
	plan := compiledWindowEdited(t, 3, 3, nil, false, func(plan *contract.EvaluationPlanV2) { recoveringAfter(t, plan, 5, "4") })
	if judged := judgeEarly(t, earlyRequest(t, plan, "60", earlyHeldHistory(plan)), earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q", judged.Result, EarlyDeferredOpenPeriod)
	}
}

// The request an early judgement is asked is the one its period's Slot
// evaluates the series by: its header holds every due Plan of the group,
// and the series' Plan is the one its inputs name, as Evaluate takes it.
// Judged on that request the point fires with the event the Slot writes as
// the period closes (016 B5 4b).
func TestAnEarlyJudgementIsOfThePlanItsInputsNameAmongTheGroupsDuePlans(t *testing.T) {
	plan := compiled(t)
	req := earlyRequest(t, plan, "60", nil)
	// Another Plan of the group, due beside it, first: two in three, which a
	// lone anomalous point does not trigger.
	other := req.Header.DuePlans[0]
	other.Identity.StrategyID = "8"
	other.CompiledPlan = compiledWindow(t, 3, 2)
	req.Header.DuePlans = append([]execution.DuePlan{other}, req.Header.DuePlans...)
	judged := judgeEarly(t, req)
	if judged.Result != EarlyAbnormal {
		t.Fatalf("judged %q, want %q by the Plan the inputs name", judged.Result, EarlyAbnormal)
	}
	early, closing := abnormalEvents(judged.Plan), closingEvents(t, req)
	if len(closing) != 1 || len(early) != 1 || early[0] != closing[0] {
		t.Fatalf("early events %v, the closing Slot's %v: want the one event", early, closing)
	}
}

// Over an open period the series' Plan is also the one whose Levels the
// open period's ways of closing are written for: a point of two in three,
// the period before it open, waits on it, whatever another Plan due
// beside it, of other Levels, would make of the period (016 B5 4b).
func TestAnEarlyJudgementOverAnOpenPeriodIsOfThePlanItsInputsName(t *testing.T) {
	plan := compiledWindow(t, 3, 2)
	req := earlyRequest(t, plan, "60", []execution.StateHistoryPoint{committed(plan, "a", earlyEarlier, execution.LevelFactNormal)})
	other := req.Header.DuePlans[0]
	other.Identity.StrategyID = "8"
	other.CompiledPlan = compiledTwoLevelsWithThresholds(t, "1", "1")
	req.Header.DuePlans = append([]execution.DuePlan{other}, req.Header.DuePlans...)
	if judged := judgeEarly(t, req, earlyBefore); judged.Result != EarlyDeferredOpenPeriod {
		t.Fatalf("judged %q, want %q by the Plan the inputs name", judged.Result, EarlyDeferredOpenPeriod)
	}
}
