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
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
)

const staleNow = int64(1_788_000_000)

// staleAfter is how long after its last real point the fixture's series is closed for: the platform's 30 minutes and
// the Plan's 5 minute stride.
const staleAfter = 30*60 + 5*60

// staleCloseDue is a metric Plan's level 5, check_window 1 at one minute, written to recover: absence closes its
// alert after max(max(1, 5) x 60, 1800) = 1800 s, a stride of 300 s late at most (016 B16 sections 3.3, 3.4).
func staleCloseDue(t *testing.T) execution.DuePlan {
	t.Helper()
	plan := internalCompiledPlanShaped(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":1}`), 7, nil,
		func(p *contract.EvaluationPlanV2) { p.SignalType = contract.SignalTypeMetric })
	return execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "301"}, CompiledPlan: plan}
}

// staleRound is a complete round of entries, with present the series this round decided.
func staleRound(source *noDataEndSource, present []string, entries ...execution.NoDataEndEntry) noDataEndPlan {
	round := noDataEndPlan{loaded: execution.NoDataEndLoaded{Entries: entries}, complete: true,
		present: map[execution.SeriesIdentityDigest]struct{}{}, source: source}
	for _, series := range present {
		round.present[noDataEndEntryFor(series, "", 0).Series] = struct{}{}
	}
	return round
}

// An absent series' alert closes span + stride after its last real point, the entry's point being up to a stride
// behind - staleAfter here - and not a second before; only while the consumer's set holds it open.
func TestAStaleCloseIsDueAStrideAfterTheTolerance(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true, "fb": true}, judged: true}
	gone, almost := noDataEndEntryFor("a", "fa", staleNow-staleAfter), noDataEndEntryFor("b", "fb", staleNow-staleAfter+1)
	decided := decideNoDataEnds(due, staleRound(nil, []string{"c"}, gone, almost), nil, held, staleNow, 10)
	if len(decided.ends) != 1 || decided.ends[gone.Series] == nil {
		t.Fatalf("ends %+v, want a's alone", decided.ends)
	}
	closed := fakeOpenAlertJudge{held: map[string]bool{}, judged: true}
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"c"}, gone), nil, closed, staleNow, 10); len(decided.ends) != 0 ||
		len(decided.write.Deletes) != 1 {
		t.Fatalf("an alert no longer open: %+v, want its entry removed and nothing closed", decided)
	}
}

// An alert is closed only once every series of it is gone: one of its series reporting this round (an update under
// its fingerprint) keeps it open, though the series whose entry is due is absent (016 B16 section 7).
func TestAnAlertOneOfWhoseSeriesStillReportsIsNotClosed(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	gone := noDataEndEntryFor("a", "fa", staleNow-staleAfter)
	sibling := noDataEndEntryFor("b", "fa", staleNow)
	updates := []execution.NoDataEndUpdate{{Entry: sibling, Open: true, Judged: true}}
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"b"}, gone), updates, held, staleNow, 10); len(decided.ends) != 0 {
		t.Fatalf("ends %+v, want none while b reports under the same alert", decided.ends)
	}
}

// A present series' entry is written once its last real point moved a stride (300 s) on, not each round; anything
// else of the entry that moved is written at once. Its absence is then timed a stride longer, never shorter.
func TestAPresentSeriesEntryIsWrittenOnceItsPointMovedAStride(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	stored := noDataEndEntryFor("a", "fa", staleNow-299)
	puts := func(next execution.NoDataEndEntry) int {
		updates := []execution.NoDataEndUpdate{{Entry: next, Open: true, Judged: true}}
		return len(decideNoDataEnds(due, staleRound(nil, []string{"a"}, stored), updates, held, staleNow, 10).write.Puts)
	}
	if got := puts(noDataEndEntryFor("a", "fa", staleNow)); got != 0 {
		t.Fatalf("a point 299 s on wrote %d entries, want none", got)
	}
	if got := puts(noDataEndEntryFor("a", "fa", staleNow+1)); got != 1 {
		t.Fatalf("a point 300 s on wrote %d entries, want it", got)
	}
	moved := noDataEndEntryFor("a", "fa", staleNow)
	moved.Dimensions = map[string]json.RawMessage{"host": json.RawMessage(`"host-b"`)}
	if got := puts(moved); got != 1 {
		t.Fatalf("its dimensions moved and %d entries were written, want it", got)
	}
}

// A stale close asks its source first, as a no-data end does: shown alive, it closes; not shown alive, it waits - a
// day past its last real point at most (strategy.AbsenceSourceFallback), then closes all the same, counted. A source
// the probe cannot judge, and a Plan with no probe, take a series of this round's as the source's evidence of life:
// none present is no evidence, and waits likewise.
func TestAStaleCloseOnASourceNotShownAliveWaitsADay(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	unknown := sourceliveness.Verdict{Result: sourceliveness.ResultUnknown, Reason: sourceliveness.ReasonStatus}
	unsupported := sourceliveness.Verdict{Result: sourceliveness.ResultUnsupported, Reason: sourceliveness.ReasonPromQL}
	alive := sourceliveness.Verdict{Result: sourceliveness.ResultAlive}
	for _, test := range []struct {
		name            string
		verdict         *sourceliveness.Verdict
		present         []string
		gone            int64
		closes          bool
		waits, fellBack int
	}{
		{"alive", &alive, nil, staleAfter, true, 0, 0},
		{"unknown", &unknown, []string{"c"}, staleAfter, false, 1, 0},
		{"unknown a second short of a day", &unknown, nil, 86399, false, 1, 0},
		{"unknown a day on", &unknown, nil, 86400, true, 0, 1},
		{"unsupported, a series present", &unsupported, []string{"c"}, staleAfter, true, 0, 0},
		{"unsupported, none present", &unsupported, nil, staleAfter, false, 1, 0},
		{"unsupported, none present a day on", &unsupported, nil, 86400, true, 0, 1},
		{"no probe, a series present", nil, []string{"c"}, staleAfter, true, 0, 0},
		{"no probe, none present", nil, nil, staleAfter, false, 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var source *noDataEndSource
			if test.verdict != nil {
				source = &noDataEndSource{judge: &fixedJudge{verdict: *test.verdict}, found: true, plan: due.Identity, judged: staleNow}
			}
			gone := noDataEndEntryFor("a", "fa", staleNow-test.gone)
			decided := decideNoDataEnds(due, staleRound(source, test.present, gone), nil, held, staleNow, 10)
			if closes := decided.ends[gone.Series] != nil; closes != test.closes || decided.sourceUnknown != test.waits ||
				decided.sourceFallback != test.fellBack || len(decided.write.Deletes) != 0 {
				t.Fatalf("decided %+v, want closes %t, waiting %d, past the day %d, nothing removed", decided, test.closes,
					test.waits, test.fellBack)
			}
		})
	}
}

// The index outlives the longest wait of its levels twice over, a day at least: a stale close's wait is a day where
// its source cannot be shown alive, so its index lives two; a no-data end's of four minutes keeps the day.
func TestTheIndexOutlivesADayLongWait(t *testing.T) {
	if got := noDataEndTTL(staleCloseDue(t)); got != 48*time.Hour {
		t.Fatalf("a stale close's index lives %v, want 48h", got)
	}
	plan := internalCompiledPlanRecovering(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`))
	if got := noDataEndTTL(execution.DuePlan{CompiledPlan: plan}); got != 24*time.Hour {
		t.Fatalf("a no-data end's index lives %v, want 24h", got)
	}
}

// A stale close closes the alert at the level it is at, when the set can say which: the level's own entry due, one
// event closes it at every level. Where the set cannot say - an alert this process did not open - it closes once every
// level of the series it closes is due, naming the most severe; a level of the series not yet due waits, its entries
// kept, counted. Nothing is closed twice: each close is one event.
func TestAStaleCloseNamesTheAlertsLevelOrWaitsForTheLongest(t *testing.T) {
	due := staleCloseDue(t)
	fingerprint := strings.Repeat("fa", 16)
	gone := noDataEndEntryFor("a", fingerprint, staleNow-staleAfter)
	for _, test := range []struct {
		name   string
		open   []uint32
		known  bool
		levels int
		closed bool
		waits  int
	}{
		{"the alert at level 5", []uint32{5}, true, 1, true, 0},
		{"its level unknown, every level due", nil, false, 1, true, 0},
		{"its level unknown, a level not due", nil, false, 2, false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			sink := &reportingSink{}
			coordinator := &SlotExecutionCoordinator{ports: Ports{Events: sink, OpenAlerts: &levelCopy{open: test.open, known: test.known}}}
			request := execution.SlotExecutionRequest{Operation: execution.OperationNormal}
			request.Contract.Slot.EvaluationTime = execution.EvaluationTime(staleNow)
			sends := coordinator.sendNoDataEnds(context.Background(), request, "execution-1", staleNow-60, due,
				map[execution.SeriesIdentityDigest][]execution.NoDataEndEntry{gone.Series: {gone}},
				map[execution.SeriesIdentityDigest]int{gone.Series: test.levels})
			if _, closed := sends.staleClosed[gone.Fingerprint]; closed != test.closed || sends.levelUnknown != test.waits || sends.failed != 0 {
				t.Fatalf("sends %+v, want closed %t and %d waiting", sends, test.closed, test.waits)
			}
			if !test.closed {
				if sink.calls != 0 || len(sends.sent) != 0 || len(sends.held) != 0 {
					t.Fatalf("sink calls %d, sends %+v: want nothing sent and the entry kept", sink.calls, sends)
				}
				return
			}
			if sink.calls != 1 || len(sink.received[0]) != 1 {
				t.Fatalf("sink calls %d, want one close", sink.calls)
			}
			event := sink.received[0][0]
			if len(event.LevelResults) != 1 || event.LevelResults[0].LevelID != 5 ||
				event.LevelResults[0].DecisionWindow.Recovery.EndedBy != contract.RecoveryEndedBySeriesAbsent || event.DedupeMD5 != fingerprint {
				t.Fatalf("close %+v, want level 5 closed by its series' absence under fa", event)
			}
		})
	}
}

// heldLevelCopy is a levelCopy that holds every alert open, judged.
type heldLevelCopy struct{ *levelCopy }

func (heldLevelCopy) Holds(string, string, string) (bool, bool) { return true, true }

// An alert its series' absence closed is closed at every level, so every entry of the series leaves the index - the
// level the alert was at, due, and one whose longer window is not due yet alike: left, it would close the closed
// alert again once due.
func TestEveryEntryOfASeriesWhoseAlertItsAbsenceClosedLeavesTheIndex(t *testing.T) {
	plan := internalCompiledPlanShaped(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":1}`), 7, nil,
		func(p *contract.EvaluationPlanV2) {
			p.SignalType = contract.SignalTypeMetric
			p.StrategyIR.ExecutionSemantics.QueryWindow = 2400
			longer := p.StrategyIR.Levels[0]
			longer.Definition = contract.LevelDefinitionV2{LevelID: 6, Priority: 2}
			longer.TriggerPlan.Config = json.RawMessage(`{"window_size":40,"required_anomalies":1,"step_seconds":60}`)
			p.StrategyIR.Levels = append(p.StrategyIR.Levels, longer)
		})
	if plan.AbsenceSpanSeconds(6) != 2400 || plan.Levels().Len() != 2 {
		t.Fatalf("fixture: level 6's span %d s of %d levels, want 2400 s of two", plan.AbsenceSpanSeconds(6), plan.Levels().Len())
	}
	due := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "301"}, CompiledPlan: plan}
	fingerprint := strings.Repeat("fa", 16)
	atFive := noDataEndEntryFor("a", fingerprint, staleNow-staleAfter)
	atSix := atFive
	atSix.LevelID = 6
	key := execution.NoDataEndKey{Plan: due.Identity, StateGeneration: "state-v1"}
	round := noDataEndPlan{loaded: execution.NoDataEndLoaded{Key: key, Entries: []execution.NoDataEndEntry{atFive, atSix}}, complete: true,
		present: map[execution.SeriesIdentityDigest]struct{}{noDataEndEntryFor("c", "", 0).Series: {}}}
	sink, index := &reportingSink{}, &fakeNoDataEndIndex{}
	coordinator := &SlotExecutionCoordinator{ports: Ports{Events: sink, OpenAlerts: heldLevelCopy{&levelCopy{open: []uint32{5}, known: true}}}}
	request := execution.SlotExecutionRequest{Operation: execution.OperationNormal}
	request.Contract.Slot.EvaluationTime = execution.EvaluationTime(staleNow)
	if err := coordinator.applyPlanNoDataEnds(context.Background(), request, "execution-1", staleNow, due, round, nil, index); err != nil {
		t.Fatal(err)
	}
	if sink.calls != 1 {
		t.Fatalf("sink calls %d, want the one close", sink.calls)
	}
	deleted := map[execution.NoDataEndEntryKey]bool{}
	for _, write := range index.writes {
		for _, gone := range write.Deletes {
			deleted[gone] = true
		}
	}
	if !deleted[atFive.Key()] || !deleted[atSix.Key()] {
		t.Fatalf("deleted %v, want both of a's entries", deleted)
	}
}

// forgettingCopy is a copy whose set judges every alert not open, and that hears which episodes the walk lets go of.
type forgettingCopy struct {
	*levelCopy
	forgot map[string][]string
}

func (forgettingCopy) Holds(string, string, string) (bool, bool) { return false, true }

func (copy forgettingCopy) ForgetEpisodes(tenantID, strategyID string, fingerprints []string) {
	copy.forgot[tenantID+"/"+strategyID] = append(copy.forgot[tenantID+"/"+strategyID], fingerprints...)
}

// An absent entry the consumer's set judges not open leaves the index, and its episode leaves alarmd's record of its
// open episodes too (016 B16 section 7 b): the record would otherwise keep the strategy's rounds tracking an alert
// nobody holds. A round's own RECOVERY is not taken out here - its episode leaves the record once the sink took it.
func TestAnAbsentEntryJudgedNotOpenLeavesTheRecordOfOpenEpisodes(t *testing.T) {
	due := staleCloseDue(t)
	gone := noDataEndEntryFor("a", strings.Repeat("fa", 16), staleNow-60)
	recovered := noDataEndEntryFor("b", strings.Repeat("fb", 16), staleNow)
	key := execution.NoDataEndKey{Plan: due.Identity, StateGeneration: "state-v1"}
	round := noDataEndPlan{loaded: execution.NoDataEndLoaded{Key: key, Entries: []execution.NoDataEndEntry{gone, recovered}}, complete: true,
		present: map[execution.SeriesIdentityDigest]struct{}{recovered.Series: {}}}
	copy := forgettingCopy{levelCopy: &levelCopy{}, forgot: map[string][]string{}}
	coordinator := &SlotExecutionCoordinator{ports: Ports{Events: &reportingSink{}, OpenAlerts: copy}}
	updates := []execution.NoDataEndUpdate{{Entry: recovered, Open: false, Judged: true}}
	if err := coordinator.applyPlanNoDataEnds(context.Background(), execution.SlotExecutionRequest{}, "execution-1", staleNow, due, round,
		updates, &fakeNoDataEndIndex{}); err != nil {
		t.Fatal(err)
	}
	if got := copy.forgot["tenant/301"]; len(got) != 1 || got[0] != gone.Fingerprint {
		t.Fatalf("forgot %v, want a's alone", copy.forgot)
	}
}

// seedDetails is the link's details of the open episodes in known, and the ones a round asked for.
type seedDetails struct {
	known  map[string]string
	wanted []string
}

func (details *seedDetails) EpisodeDetail(_, _, fingerprint string) (map[string]json.RawMessage, string, bool) {
	business, ok := details.known[fingerprint]
	if !ok {
		return nil, "", false
	}
	return map[string]json.RawMessage{"host": json.RawMessage(`"` + fingerprint + `"`)}, business, true
}

func (details *seedDetails) WantEpisodeDetails(_, _ string, fingerprints []string) {
	details.wanted = append(details.wanted, fingerprints...)
}

// A complete round seeds an absent entry for each open episode of the strategy that no series of the round reports,
// no entry holds and the consumer's set judges open (016 B16 section 7): one per level absence closes, timed from this
// period, under a series of its own, with the alert's dimensions and - for a global business Plan - its business as
// the link holds them. An episode whose details are not read yet is asked for; one judged not open is let go of; one
// reporting or held is left alone. A seeded entry whose alert reports again leaves the index.
func TestARoundSeedsTheAbsentEntriesOfOpenEpisodesItHasNone(t *testing.T) {
	due := staleCloseDue(t)
	fingerprint := func(name string) string { return strings.Repeat(name, 16) }
	gone, unread, reporting, heldOne, closed := fingerprint("a1"), fingerprint("a2"), fingerprint("a3"), fingerprint("a4"), fingerprint("a5")
	open := map[string]struct{}{gone: {}, unread: {}, reporting: {}, heldOne: {}, closed: {}}
	details := &seedDetails{known: map[string]string{gone: "11", reporting: "11", heldOne: "11", closed: "11"}}
	judge := fakeOpenAlertJudge{held: map[string]bool{gone: true, unread: true, reporting: true, heldOne: true}, judged: true}
	indexed := noDataEndEntryFor("d", heldOne, staleNow-60)
	round := staleRound(nil, []string{"c"}, indexed)
	round.seed = &noDataEndSeed{open: open, details: details, levels: []uint32{5}}
	updates := []execution.NoDataEndUpdate{{Entry: noDataEndEntryFor("c", reporting, staleNow), Open: true, Judged: true}}
	decided := decideNoDataEnds(due, round, updates, judge, staleNow, 10)
	var seeded []execution.NoDataEndEntry
	for _, put := range decided.write.Puts {
		if put.Series == seedSeries(put.Fingerprint) {
			seeded = append(seeded, put)
		}
	}
	if decided.seeded != 1 || len(seeded) != 1 || seeded[0].Fingerprint != gone || seeded[0].LastRealPoint != staleNow ||
		seeded[0].LevelID != 5 || string(seeded[0].Dimensions["host"]) != `"`+gone+`"` || seeded[0].AttributedBusinessID != "" {
		t.Fatalf("seeded %+v (%d), want gone's level 5 timed from now, with its dimensions", seeded, decided.seeded)
	}
	if len(decided.wantDetails) != 1 || decided.wantDetails[0] != unread {
		t.Fatalf("wanted %v, want the unread episode's details", decided.wantDetails)
	}
	if _, letGo := decided.notOpenAlerts[closed]; !letGo {
		t.Fatalf("let go of %v, want the episode judged not open", decided.notOpenAlerts)
	}

	round.seed.global = true
	if decided := decideNoDataEnds(due, round, updates, judge, staleNow, 10); decided.seeded != 1 ||
		decided.write.Puts[len(decided.write.Puts)-1].AttributedBusinessID != "11" {
		t.Fatalf("a global business Plan seeded %+v, want it filed under the alert's business 11", decided.write.Puts)
	}

	seed := seeded[0]
	back := staleRound(nil, []string{"e"}, seed)
	returned := []execution.NoDataEndUpdate{{Entry: noDataEndEntryFor("e", gone, staleNow+60), Open: true, Judged: true}}
	if decided := decideNoDataEnds(due, back, returned, judge, staleNow+60, 10); len(decided.write.Deletes) != 1 ||
		decided.write.Deletes[0] != seed.Key() || len(decided.ends) != 0 {
		t.Fatalf("its alert reporting again: %+v, want the seeded entry removed and nothing closed", decided)
	}
}

// An episode a series of the round reports is not seeded even where the evaluation could not say whether its alert is
// open and the index holds nothing of it, the consumer's set judging it open by the time the round is applied: its
// series is present, and an absent entry would time a close of it from now.
func TestARoundSeedsNoEpisodeWhoseSeriesReportsUnjudged(t *testing.T) {
	reporting := strings.Repeat("a3", 16)
	round := staleRound(nil, []string{"c"})
	round.seed = &noDataEndSeed{open: map[string]struct{}{reporting: {}},
		details: &seedDetails{known: map[string]string{reporting: "11"}}, levels: []uint32{5}}
	updates := []execution.NoDataEndUpdate{{Entry: noDataEndEntryFor("c", reporting, staleNow)}}
	judge := fakeOpenAlertJudge{held: map[string]bool{reporting: true}, judged: true}
	if decided := decideNoDataEnds(staleCloseDue(t), round, updates, judge, staleNow, 10); decided.seeded != 0 || len(decided.write.Puts) != 0 {
		t.Fatalf("seeded %d with %+v, want nothing for an alert whose series reports", decided.seeded, decided.write.Puts)
	}
}

// seedingCopy is a consumer's set beside alarmd's record of its open episodes, which holds one, and its details.
type seedingCopy struct {
	*levelCopy
	*seedDetails
	open map[string]struct{}
}

func (copy seedingCopy) OpenEpisodes(string, string) (map[string]struct{}, bool) {
	return copy.open, true
}

// A round seeds only for a Plan not split, with a level absence closes, beside a record that knows the strategy's
// open episodes: a piece's series are not told apart by the alert's dimensions (016 B16 section 7), so a piece seeds
// nothing; nor does a Plan only written to end on no data.
func TestOnlyAPlanNotSplitSeeds(t *testing.T) {
	copy := seedingCopy{levelCopy: &levelCopy{}, seedDetails: &seedDetails{}, open: map[string]struct{}{strings.Repeat("a1", 16): {}}}
	stream := &streamedExecution{slotStream: &slotStream{coordinator: &SlotExecutionCoordinator{ports: Ports{OpenAlerts: copy}}}}
	due := staleCloseDue(t)
	if seed := stream.noDataEndSeed(due, stream.openEpisodes(due)); seed == nil || len(seed.levels) != 1 || seed.levels[0] != 5 {
		t.Fatalf("a Plan not split: seed %+v, want level 5's", seed)
	}
	piece := due
	piece.Shard = execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 1, Count: 2, MatcherDigest: "piece-1"}
	if seed := stream.noDataEndSeed(piece, stream.openEpisodes(piece)); seed != nil {
		t.Fatalf("a piece seeds %+v, want none", seed)
	}
	nodata := execution.DuePlan{Identity: due.Identity, CompiledPlan: internalCompiledPlanRecovering(t, "301", 1, 60,
		json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`))}
	if seed := stream.noDataEndSeed(nodata, stream.openEpisodes(nodata)); seed != nil {
		t.Fatalf("a Plan written to end on no data seeds %+v, want none", seed)
	}
}
