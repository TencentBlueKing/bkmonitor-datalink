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

// linkedOpenAlerts is a consumer's open alert set that holds every alert and says whether a consumer's set stands
// behind it (execution.OpenAlertLink), as the worker's copy of the link's does: linked where the deployment keeps one.
type linkedOpenAlerts struct{ linked bool }

func (linkedOpenAlerts) Contains(string, string, string) bool { return true }

func (linkedOpenAlerts) Holds(string, string, string) (bool, bool) { return true, true }

func (set linkedOpenAlerts) Linked() bool { return set.linked }

// Through the evaluator, on a metric Plan whose levels are written to recover - the levels whose alerts a series'
// absence closes (016 B16) - a round of a present series keeps each Level's last real point in its State and says
// its alert is open to the no-data end index, as a Level written to end on no data does: the absence is timed from
// there. Beside a consumer's set that is not linked (a deployment that keeps no link, whose index is never read) it
// keeps neither, the State bytes what they were; nor does a Plan whose signal this build cannot name.
func TestARoundOfAPresentSeriesKeepsWhatItsAbsenceIsTimedFrom(t *testing.T) {
	compile := func(signal string) *strategy.CompiledPlan {
		return compiledTwoLevelsShaped(t, "50", "50", func(p *contract.EvaluationPlanV2) {
			nativeOutputForTest(p)
			p.SignalType = signal
		})
	}
	run := func(plan *strategy.CompiledPlan, set contract.OpenAlertSet) execution.PlanEvaluationResult {
		t.Helper()
		history := []execution.StateHistoryPoint{{RecordID: strings.Repeat("a", 64), SourceTime: 40, Levels: []execution.StateLevelFact{
			{LevelID: 5, DetectFingerprint: plan.Levels().At(0).Fingerprints().Detect, Result: execution.LevelFactAnomalous},
			{LevelID: 6, DetectFingerprint: plan.Levels().At(1).Fingerprints().Detect, Result: execution.LevelFactAnomalous},
		}}}
		req := requestFixtureTwoLevels(t, plan, json.RawMessage(`70`), history)
		req.OpenAlerts = set
		for index := range req.State.Items[0].Levels {
			req.State.Items[0].Levels[index].LastRealPointTime = 40
		}
		result, err := newEvaluator(t).Evaluate(context.Background(), req)
		if err != nil {
			t.Fatalf("Evaluate()=%v", err)
		}
		if err := result.Validate(req); err != nil {
			t.Fatalf("the result contract refused the evaluator's own result: %v", err)
		}
		return result.Plans[0]
	}
	written := func(plan execution.PlanEvaluationResult) []int64 {
		var times []int64
		for _, level := range plan.StateResults[0].Mutation.Levels {
			times = append(times, level.LastRealPointTime)
		}
		return times
	}

	tracked := run(compile(contract.SignalTypeMetric), linkedOpenAlerts{linked: true})
	if got := written(tracked); len(got) != 2 || got[0] != 100 || got[1] != 100 {
		t.Fatalf("linked: last real points written %v, want the record's 100 on both Levels", got)
	}
	if len(tracked.NoDataEnds) != 2 {
		t.Fatalf("linked: index updates %+v, want one per Level", tracked.NoDataEnds)
	}
	for _, update := range tracked.NoDataEnds {
		if !update.Open || !update.Judged || update.Entry.LastRealPoint != 100 || update.Entry.Fingerprint == "" ||
			update.Entry.Series == "" {
			t.Fatalf("linked: update %+v, want the series' open alert at its last real point 100", update)
		}
	}

	for name, plan := range map[string]execution.PlanEvaluationResult{
		"not linked":     run(compile(contract.SignalTypeMetric), linkedOpenAlerts{linked: false}),
		"no signal type": run(compile(""), linkedOpenAlerts{linked: true}),
	} {
		if got := written(plan); len(got) != 2 || got[0] != 0 || got[1] != 0 {
			t.Fatalf("%s: last real points written %v, want none", name, got)
		}
		if len(plan.NoDataEnds) != 0 {
			t.Fatalf("%s: index updates %+v, want none", name, plan.NoDataEnds)
		}
	}
}

// gatedOpenAlerts is a linked set beside alarmd's record of its open episodes, which says known with the
// fingerprints open, or not known.
type gatedOpenAlerts struct {
	linkedOpenAlerts
	open  map[string]struct{}
	known bool
}

func (set gatedOpenAlerts) OpenEpisodes(string, string) (map[string]struct{}, bool) {
	return set.open, set.known
}

// alarmd's record of a strategy's open episodes gates a round's stale close entries (016 B16 section 10): known to
// hold none, a series that decided nothing this round keeps no entry - its fingerprint not computed - and known to
// hold others, a series whose alert is not among them keeps none either; a record that cannot say, or one that holds
// the series' alert, keeps it as before. A Level written to end on no data is not gated, nor is a round that decides
// the alert (an ABNORMAL keeps its entry whatever the record says yet: it is opening the alert now).
func TestAlarmdsRecordOfItsOpenEpisodesGatesARoundsStaleCloseEntries(t *testing.T) {
	compile := func(missingData bool) *strategy.CompiledPlan {
		return compiledTwoLevelsShaped(t, "50", "50", func(p *contract.EvaluationPlanV2) {
			nativeOutputForTest(p)
			p.SignalType = contract.SignalTypeMetric
			// Recovery off: a normal point decides nothing, and absence still closes the alert (the platform's close
			// checker does whatever the recovery switch says).
			for index := range p.StrategyIR.Levels {
				p.StrategyIR.Levels[index].RecoveryPlan.Config = json.RawMessage(`{"enabled":false,"consecutive_windows":0}`)
			}
			if missingData {
				p.StrategyIR.Levels[0].RecoveryPlan.Config = json.RawMessage(`{"enabled":true,"consecutive_windows":1,"missing_data":"evaluate_as_zero"}`)
			}
		})
	}
	// value 10 after a normal point: under the thresholds, no window met, nothing decided; 70 opens the alert.
	run := func(plan *strategy.CompiledPlan, set contract.OpenAlertSet, value string, held ...string) execution.PlanEvaluationResult {
		t.Helper()
		history := []execution.StateHistoryPoint{{RecordID: strings.Repeat("a", 64), SourceTime: 40, Levels: []execution.StateLevelFact{
			{LevelID: 5, DetectFingerprint: plan.Levels().At(0).Fingerprints().Detect, Result: execution.LevelFactNormal},
			{LevelID: 6, DetectFingerprint: plan.Levels().At(1).Fingerprints().Detect, Result: execution.LevelFactNormal},
		}}}
		req := requestFixtureTwoLevels(t, plan, json.RawMessage(value), history)
		req.OpenAlerts = set
		for _, fingerprint := range held {
			req.AbsenceHeld = map[string]struct{}{fingerprint: {}}
		}
		result, err := newEvaluator(t).Evaluate(context.Background(), req)
		if err != nil {
			t.Fatalf("Evaluate()=%v", err)
		}
		return result.Plans[0]
	}
	levels := func(plan execution.PlanEvaluationResult) []uint32 {
		var got []uint32
		for _, update := range plan.NoDataEnds {
			got = append(got, update.Entry.LevelID)
		}
		return got
	}
	plain := compile(false)
	tracked := run(plain, gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}}, `10`)
	if len(tracked.NoDataEnds) != 2 {
		t.Fatalf("record not known: updates %+v, want both Levels'", tracked.NoDataEnds)
	}
	fingerprint := tracked.NoDataEnds[0].Entry.Fingerprint
	for _, outcome := range tracked.LevelOutcomes {
		if outcome.Outcome != execution.LevelOutcomeNormal {
			t.Fatalf("fixture: the round decided %+v, want nothing decided", tracked.LevelOutcomes)
		}
	}
	for name, test := range map[string]struct {
		set  gatedOpenAlerts
		want int
	}{
		"known, none open":          {gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}, known: true}, 0},
		"known, another alert open": {gatedOpenAlerts{linkedOpenAlerts{linked: true}, map[string]struct{}{"other": {}}, true}, 0},
		"known, the series' alert":  {gatedOpenAlerts{linkedOpenAlerts{linked: true}, map[string]struct{}{fingerprint: {}}, true}, 2},
		"not known, none read":      {gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}}, 2},
	} {
		if got := run(plain, test.set, `10`); len(got.NoDataEnds) != test.want {
			t.Fatalf("%s: updates of Levels %v, want %d", name, levels(got), test.want)
		}
	}
	// An alert the index holds an entry of is said to be there whatever the record says - one short of it, or empty: the
	// entry would otherwise stand still while its series reports, and close it.
	for name, set := range map[string]gatedOpenAlerts{
		"known, none open":          {linkedOpenAlerts: linkedOpenAlerts{linked: true}, known: true},
		"known, another alert open": {linkedOpenAlerts{linked: true}, map[string]struct{}{"other": {}}, true},
	} {
		if got := run(plain, set, `10`, fingerprint); len(got.NoDataEnds) != 2 || got.NoDataEnds[0].Entry.LastRealPoint != 100 {
			t.Fatalf("%s, the index holding the alert: updates %+v, want both Levels' at the record's 100", name, got.NoDataEnds)
		}
		if got := run(plain, set, `10`, "another"); len(got.NoDataEnds) != 0 {
			t.Fatalf("%s, the index holding another alert: updates of Levels %v, want none", name, levels(got))
		}
	}
	// A round that could not judge its value decided nothing and read no real point: the series reported all the same,
	// and its absence is timed from the round's record - whether the record of open episodes cannot say, holds the
	// alert, or holds none and the index does.
	for name, test := range map[string]struct {
		set  gatedOpenAlerts
		held []string
	}{
		"not known": {set: gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}}},
		"known, the series' alert, the index holding it": {gatedOpenAlerts{linkedOpenAlerts{linked: true}, map[string]struct{}{fingerprint: {}}, true}, []string{fingerprint}},
		"known, none open, the index holding it":         {gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}, known: true}, []string{fingerprint}},
	} {
		undecided := run(plain, test.set, `"not a number"`, test.held...)
		for _, outcome := range undecided.LevelOutcomes {
			if outcome.Outcome != execution.LevelOutcomeUnknown {
				t.Fatalf("fixture: the round decided %+v, want its value not judged", undecided.LevelOutcomes)
			}
		}
		if len(undecided.LevelOutcomes) != 2 || len(undecided.NoDataEnds) != 2 || undecided.NoDataEnds[0].Entry.LastRealPoint != 100 ||
			undecided.NoDataEnds[1].Entry.LastRealPoint != 100 {
			t.Fatalf("%s: a round that could not judge its value: outcomes %+v, updates %+v; want both Levels' at the record's 100",
				name, undecided.LevelOutcomes, undecided.NoDataEnds)
		}
	}
	none := gatedOpenAlerts{linkedOpenAlerts: linkedOpenAlerts{linked: true}, known: true}
	if got := levels(run(compile(true), none, `10`)); len(got) != 1 || got[0] != 5 {
		t.Fatalf("a no-data Level beside the record holding none: updates of Levels %v, want Level 5's alone", got)
	}
	if got := levels(run(plain, none, `70`)); len(got) != 2 {
		t.Fatalf("a round that opens the alert beside the record holding none: updates of Levels %v, want both", got)
	}
}
