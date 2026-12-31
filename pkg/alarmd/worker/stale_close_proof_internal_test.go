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
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// staleSeededEntry is the entry a round seeds for an open alert: under a series of its own.
func staleSeededEntry(fingerprint string, last int64) execution.NoDataEndEntry {
	entry := noDataEndEntryFor("0", fingerprint, last)
	entry.Series = seedSeries(fingerprint)
	return entry
}

// putOf is what a round writes of an entry, and whether it does.
func putOf(decision noDataEndDecision, key execution.NoDataEndEntryKey) (put execution.NoDataEndEntry, found bool) {
	for _, entry := range decision.write.Puts {
		if entry.Key() == key {
			put, found = entry, true
		}
	}
	return put, found
}

// An alert of several series is gone once its latest is: timed from the newest record any of its entries holds.
func TestAStaleCloseIsTimedFromItsAlertsLatestSeries(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	gone := noDataEndEntryFor("a", "fa", staleNow-7200)
	missedOne := noDataEndEntryFor("b", "fa", staleNow-60)
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"c"}, gone, missedOne), nil, held, staleNow, 10); len(decided.ends) != 0 {
		t.Fatalf("ends %+v, want none: b, under the same alert, reported a minute ago", decided.ends)
	}
	missedOne.LastRealPoint = staleNow - staleAfter
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"c"}, gone, missedOne), nil, held, staleNow, 10); len(decided.ends) != 2 {
		t.Fatalf("ends %+v, want the alert's, both its series gone through the tolerance", decided.ends)
	}
}

// Whatever a round makes of an alert - its answer complete or not, the alert judged or not, room for a new entry or
// not - it moves the entries of the alerts its series report on: a series present with nothing said of its alert, and
// another series of the alert reporting. An entry is never moved back, nor written for less than a stride.
func TestEveryRoundThatSeesAnAlertMovesItsEntries(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	stale := noDataEndEntryFor("a", "fa", staleNow-1800)
	sibling := noDataEndEntryFor("b", "fa", staleNow-60)
	for _, test := range []struct {
		name     string
		present  []string
		updates  []execution.NoDataEndUpdate
		complete bool
		capacity int
		want     int64
	}{
		{"its series present, nothing said of its alert", []string{"a"}, nil, true, 10, staleNow},
		{"the same in an incomplete round", []string{"a"}, nil, false, 10, staleNow},
		{"another series of the alert, judged open", []string{"b"}, []execution.NoDataEndUpdate{{Entry: sibling, Open: true, Judged: true}}, true, 10, staleNow - 60},
		{"another, the alert not judged", []string{"b"}, []execution.NoDataEndUpdate{{Entry: sibling}}, true, 10, staleNow - 60},
		{"another, in an incomplete round", []string{"b"}, []execution.NoDataEndUpdate{{Entry: sibling, Open: true, Judged: true}}, false, 10, staleNow - 60},
		{"another, no room for its entry", []string{"b"}, []execution.NoDataEndUpdate{{Entry: sibling, Open: true, Judged: true}}, true, 1, staleNow - 60},
	} {
		round := staleRound(nil, test.present, stale)
		round.complete = test.complete
		decided := decideNoDataEnds(due, round, test.updates, held, staleNow, test.capacity)
		if put, found := putOf(decided, stale.Key()); !found || put.LastRealPoint != test.want || len(decided.ends) != 0 {
			t.Fatalf("%s: wrote %+v, ends %+v; want a's entry moved to %d and nothing closed", test.name, decided.write.Puts, decided.ends, test.want)
		}
	}
	fresh := noDataEndEntryFor("a", "fa", staleNow-299)
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"a"}, fresh), nil, held, staleNow, 10); len(decided.write.Puts) != 0 {
		t.Fatalf("299 s on wrote %+v, want nothing within a stride", decided.write.Puts)
	}
	earlier := []execution.NoDataEndUpdate{{Entry: noDataEndEntryFor("a", "fa", staleNow-900), Open: true, Judged: true}}
	if decided := decideNoDataEnds(due, staleRound(nil, []string{"a"}, noDataEndEntryFor("a", "fa", staleNow)), earlier, held, staleNow-900, 10); len(decided.write.Puts) != 0 {
		t.Fatalf("an earlier period judged again wrote %+v, want the entry left at its later point", decided.write.Puts)
	}
}

// A round whose word may be short - one that resumed series, whose alerts it cannot say, or one this process did not
// watch the round before of - times the alerts no series' State answers for from itself, in an incomplete round too:
// a seeded one, and one that may be of several series. An alert of one series is timed as it was, and closed: its
// State is asked. A blind round seeds nothing; an unwatched one, timing what it seeds from itself, does.
func TestAShortRoundTimesTheAlertsOnlyTheRoundsAnswerForAnew(t *testing.T) {
	due := staleCloseDue(t)
	name := func(of string) string { return strings.Repeat(of, 16) }
	judge := fakeOpenAlertJudge{held: map[string]bool{name("a1"): true, name("a2"): true, name("a3"): true, name("a4"): true}, judged: true}
	seeded, one, several := staleSeededEntry(name("a1"), staleNow-staleAfter), noDataEndEntryFor("a", name("a2"), staleNow-staleAfter),
		noDataEndEntryFor("b", name("a3"), staleNow-staleAfter)
	round := staleRound(nil, []string{"c"}, seeded, one, several)
	round.oneSeries = func(entry execution.NoDataEndEntry) bool { return entry.Fingerprint == name("a2") }
	round.seed = &noDataEndSeed{open: map[string]struct{}{name("a4"): {}}, details: &seedDetails{known: map[string]string{name("a4"): "11"}}, levels: []uint32{5}}
	if decided := decideNoDataEnds(due, round, nil, judge, staleNow, 10); len(decided.ends) != 3 || decided.seeded != 1 || decided.retimed != 0 {
		t.Fatalf("a watched round ends %+v, seeds %d, retimes %d; want all three ended, one seeded, none retimed", decided.ends, decided.seeded, decided.retimed)
	}
	for _, test := range []struct {
		name                       string
		blind, unwatched, complete bool
		ends, seeded               int
	}{
		{"blind", true, false, true, 1, 0},
		{"unwatched", false, true, true, 1, 1},
		{"blind, incomplete", true, false, false, 0, 0},
		{"unwatched, incomplete", false, true, false, 0, 0},
	} {
		round.blind, round.unwatched, round.complete = test.blind, test.unwatched, test.complete
		decided := decideNoDataEnds(due, round, nil, judge, staleNow, 10)
		if len(decided.ends) != test.ends || (test.ends == 1 && decided.ends[one.Series] == nil) || decided.seeded != test.seeded || decided.retimed != 2 {
			t.Fatalf("%s: ends %+v, seeded %d, retimed %d; want the one series' alert's %d, %d and two", test.name, decided.ends, decided.seeded,
				decided.retimed, test.ends, test.seeded)
		}
		for _, anew := range []execution.NoDataEndEntry{seeded, several} {
			if put, found := putOf(decided, anew.Key()); !found || put.LastRealPoint != staleNow {
				t.Fatalf("%s: wrote %+v, want %s timed from now", test.name, decided.write.Puts, anew.Fingerprint)
			}
		}
	}
}

// The no-data alert of a strategy that also detects no data is none of its series' absence's to close: absence is what
// raised it, and the platform's close checker leaves it alone. It is not seeded, nor asked for.
func TestARoundSeedsNoNoDataAlert(t *testing.T) {
	fingerprint := strings.Repeat("a1", 16)
	round := staleRound(nil, []string{"c"})
	round.seed = &noDataEndSeed{open: map[string]struct{}{fingerprint: {}}, details: noDataDetails{}, levels: []uint32{5}}
	judge := fakeOpenAlertJudge{held: map[string]bool{fingerprint: true}, judged: true}
	if decided := decideNoDataEnds(staleCloseDue(t), round, nil, judge, staleNow, 10); decided.seeded != 0 || len(decided.write.Puts) != 0 || len(decided.wantDetails) != 0 {
		t.Fatalf("seeded %d with %+v, want nothing for a no-data alert", decided.seeded, decided.write.Puts)
	}
}

// noDataDetails is the link's details of a no-data alert, whichever is asked for.
type noDataDetails struct{}

func (noDataDetails) EpisodeDetail(string, string, string) (map[string]json.RawMessage, string, bool) {
	return map[string]json.RawMessage{"host": json.RawMessage(`"a"`), contract.NoDataDimensionTag: json.RawMessage(`true`)}, "2", true
}

func (noDataDetails) WantEpisodeDetails(string, string, []string) {}

// The alerts closed that alarmd's record did not hold are told from the others: those it lacks, and every one where it
// is not known.
func TestAClosedAlertTheRecordDidNotHoldIsToldFromTheOthers(t *testing.T) {
	closed := map[string]struct{}{"fa": {}, "fb": {}}
	for _, test := range []struct {
		name     string
		recorded map[string]struct{}
		want     int
	}{
		{"held both", map[string]struct{}{"fa": {}, "fb": {}, "fc": {}}, 0},
		{"lacks one", map[string]struct{}{"fa": {}}, 1},
		{"holds none", map[string]struct{}{}, 2},
		{"not known", nil, 2},
	} {
		if got := (noDataEndPlan{recorded: test.recorded}).unrecordedOf(closed); got != test.want {
			t.Errorf("the record %s: %d of two closed unrecorded, want %d", test.name, got, test.want)
		}
	}
}

// An absent alert the consumer's set holds open and alarmd's record lacks is counted: the record is short. It is
// tracked and closed all the same, the entry's rounds having moved it without the record.
func TestAnOpenAlertTheRecordLacksIsCounted(t *testing.T) {
	due := staleCloseDue(t)
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	round := staleRound(nil, []string{"c"}, noDataEndEntryFor("a", "fa", staleNow-staleAfter))
	for _, test := range []struct {
		name     string
		recorded map[string]struct{}
		want     int
	}{
		{"the record not known", nil, 0},
		{"the record holding it", map[string]struct{}{"fa": {}}, 0},
		{"the record holding another", map[string]struct{}{"fb": {}}, 1},
		{"the record empty", map[string]struct{}{}, 1},
	} {
		round.recorded = test.recorded
		if decided := decideNoDataEnds(due, round, nil, held, staleNow, 10); decided.recordMissing != test.want || len(decided.ends) != 1 {
			t.Fatalf("%s: counted %d, ends %+v; want %d and the alert ended", test.name, decided.recordMissing, decided.ends, test.want)
		}
	}
}

// A round's evaluation is told the alerts its Plan's index holds a stale close's entry of, and those alone: a series
// of one says it is there whatever alarmd's record of its open episodes says.
func TestAnEvaluationIsToldTheAlertsItsIndexHolds(t *testing.T) {
	stale := staleCloseDue(t)
	nodata := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "302"},
		CompiledPlan: internalCompiledPlanRecovering(t, "302", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`))}
	quiet := stale
	quiet.Identity.StrategyID = "303"
	held := staleCloseAlerts([]execution.DuePlan{stale, nodata, quiet}, map[execution.PlanIdentity]execution.NoDataEndLoaded{
		stale.Identity:  {Entries: []execution.NoDataEndEntry{noDataEndEntryFor("a", "fa", 1), noDataEndEntryFor("b", "fb", 1)}},
		nodata.Identity: {Entries: []execution.NoDataEndEntry{noDataEndEntryFor("a", "fc", 1)}},
		quiet.Identity:  {},
	})
	if len(held) != 1 || len(held[stale.Identity]) != 2 {
		t.Fatalf("held %v, want the stale close's Plan's two alerts alone", held)
	}

	// As the Slot tells it: from the index it loaded, in the request each series is evaluated by.
	// A Plan naming no alert identity has no index read.
	header, _, _ := resumeFixture(t)
	stale.StateGeneration = "state-v1"
	stale.CompiledPlan = internalCompiledPlanShaped(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":1}`), 7,
		&contract.MonitorOutputIdentity{DimensionFields: []string{"host"}},
		func(p *contract.EvaluationPlanV2) { p.SignalType = contract.SignalTypeMetric })
	header.DuePlans = []execution.DuePlan{stale}
	now := time.Unix(staleNow, 0)
	effective, err := PrepareEffectiveTimeFacts(context.Background(), header, nil, staleNow)
	if err != nil {
		t.Fatal(err)
	}
	index := &fakeNoDataEndIndex{held: map[execution.NoDataEndKey][]execution.NoDataEndEntry{
		noDataEndKeyOf(stale, stale.StateGeneration): {noDataEndEntryFor("a", "fa", 1)}}}
	stream := &streamedExecution{slotStream: &slotStream{header: header, effective: effective,
		coordinator: &SlotExecutionCoordinator{ports: Ports{NoDataEnds: index, OpenAlerts: &levelCopy{}, Now: func() time.Time { return now }}}}}
	if err := stream.loadNoDataEnds(context.Background()); err != nil {
		t.Fatal(err)
	}
	identity := execution.StateKeyIdentity{Plan: stale.Identity, StateGeneration: stale.StateGeneration, SeriesIdentityDigest: noDataEndEntryFor("a", "", 0).Series}
	job, err := stream.prepareSeriesEvaluation(context.Background(), completedSeries{due: stale, series: identity.SeriesIdentityDigest,
		item: execution.StatePreflightItem{Identity: identity}}, execution.RuntimeStateView{Identity: identity}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, told := job.request.AbsenceHeld["fa"]; !told || len(job.request.AbsenceHeld) != 1 {
		t.Fatalf("a series' evaluation is told of %v, want the alert the index holds", job.request.AbsenceHeld)
	}
}

// A seeded entry is filed under a series of its own, which hashes into some piece of a split, not the one its alert's
// series hashes into: that piece never sees the series report again, and would close its alert.
func TestAPieceTakesNoSeededEntry(t *testing.T) {
	due := staleCloseDue(t)
	seeded := staleSeededEntry(strings.Repeat("a1", 16), staleNow-60)
	source := execution.NoDataEndKey{Plan: due.Identity, StateGeneration: due.StateGeneration}
	take := func(shard execution.ShardRef) []execution.NoDataEndEntry {
		due.Shard = shard
		stream := &streamedExecution{slotStream: &slotStream{coordinator: &SlotExecutionCoordinator{}}}
		stream.noDataEnds = map[execution.PlanIdentity]execution.NoDataEndLoaded{due.Identity: {}}
		stream.takePieceNoDataEnds(due, [][]execution.NoDataEndKey{{source}},
			map[execution.NoDataEndKey]execution.NoDataEndLoaded{source: {Key: source, Entries: []execution.NoDataEndEntry{seeded}}}, map[string]int{})
		return stream.noDataEnds[due.Identity].Entries
	}
	for index := range 2 {
		if taken := take(execution.ShardRef{Dimension: execution.SeriesHashDimension, Count: 2, MatcherDigest: "piece", Index: index}); len(taken) != 0 {
			t.Fatalf("piece %d took %+v, want no seeded entry", index, taken)
		}
	}
	if taken := take(execution.ShardRef{}); len(taken) != 1 {
		t.Fatalf("a Plan joined back took %+v, want the entry: it reads every series", taken)
	}
}

// A piece of a split closes an alert only where no other piece can be reading a series of it: every field that tells
// series apart is one the alert's fingerprint is taken over, the entry's own series is what they derive, and no host
// overlay can have written the alert over another series' own. Any other due entry is kept, counted.
func TestAPieceClosesOnlyAnAlertOfItsOwnSeriesAlone(t *testing.T) {
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	text := func(value string) json.RawMessage { return json.RawMessage(`"` + value + `"`) }
	for _, test := range []struct {
		name     string
		identity []string
		dynamic  bool
		series   []string
		reported map[string]json.RawMessage
		alerted  map[string]json.RawMessage
		closes   bool
	}{
		{"the alert named by the series' fields", []string{"host"}, false, []string{"host"},
			map[string]json.RawMessage{"host": text("a")}, map[string]json.RawMessage{"host": text("a")}, true},
		{"the alert's fields leave one of the series' out", []string{"host"}, false, []string{"host", "disk"},
			map[string]json.RawMessage{"host": text("a"), "disk": text("sda")}, map[string]json.RawMessage{"host": text("a"), "disk": text("sda")}, false},
		{"an alert of every dimension", []string{}, true, []string{"host", "disk"},
			map[string]json.RawMessage{"host": text("a"), "disk": text("sda")}, map[string]json.RawMessage{"host": text("a"), "disk": text("sda")}, true},
		{"an alert of every dimension, one added to the series' own", []string{}, true, []string{"host"},
			map[string]json.RawMessage{"host": text("a")}, map[string]json.RawMessage{"host": text("a"), "bk_host_id": text("1")}, false},
		{"an overlay wrote over one", []string{"bk_target_ip"}, false, []string{"bk_target_ip"},
			map[string]json.RawMessage{"bk_target_ip": text("192.0.2.1")}, map[string]json.RawMessage{"bk_target_ip": text("192.0.2.2")}, false},
		{"an overlay may write over another's", []string{"bk_host_id", "bk_target_ip"}, false, []string{"bk_host_id", "bk_target_ip"},
			map[string]json.RawMessage{"bk_host_id": text("1"), "bk_target_ip": text("192.0.2.1")},
			map[string]json.RawMessage{"bk_host_id": text("1"), "bk_target_ip": text("192.0.2.1")}, false},
		{"a host named by its address alone", []string{"bk_target_ip", "bk_target_cloud_id"}, false, []string{"bk_target_ip", "bk_target_cloud_id"},
			map[string]json.RawMessage{"bk_target_ip": text("192.0.2.1"), "bk_target_cloud_id": text("0")},
			map[string]json.RawMessage{"bk_target_ip": text("192.0.2.1"), "bk_target_cloud_id": text("0"), "bk_host_id": text("1")}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			due := staleCloseDue(t)
			due.CompiledPlan = internalCompiledPlanShaped(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":1}`), 7,
				&contract.MonitorOutputIdentity{DimensionFields: test.identity, DynamicDimensions: test.dynamic},
				func(p *contract.EvaluationPlanV2) {
					p.SignalType = contract.SignalTypeMetric
					p.InputProjection.DynamicDimensions, p.StrategyIR.InputProjection.DynamicDimensions = test.dynamic, test.dynamic
				})
			due.Shard = execution.ShardRef{Dimension: execution.SeriesHashDimension, Count: 2, MatcherDigest: "piece"}
			facts := execution.QueryPlanFacts{TenantID: "tenant", BusinessID: "2"}
			facts.Normalization.DatasetContract.IdentityFields, facts.Normalization.DatasetContract.DynamicDimensions = test.series, test.dynamic
			derived, err := execution.DeriveSeriesIdentity(facts, test.reported)
			if err != nil {
				t.Fatal(err)
			}
			requirement := execution.DataRequirement{Role: execution.InputRolePrimary, LogicalQueryRef: "primary",
				Consumers: []execution.DataRequirementConsumer{{Consumer: execution.ConsumerRef{Plan: due.Identity}}}}
			stream := &streamedExecution{slotStream: &slotStream{header: execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{due},
				Requirements: []execution.DataRequirement{requirement},
				QueryFacts:   map[execution.LogicalQueryRef]execution.QueryPlanFacts{"primary": facts}}}}
			entry := noDataEndEntryFor("a", "fa", staleNow-staleAfter)
			entry.Series, entry.Dimensions = execution.SeriesIdentityDigest(derived.Encoding.Digest), test.alerted
			round := staleRound(nil, []string{"c"}, entry)
			round.oneSeries, round.split = stream.alertOfOneSeries(due), true
			decided := decideNoDataEnds(due, round, nil, held, staleNow, 10)
			if closes := len(decided.ends) == 1; closes != test.closes || (decided.acrossPieces == 1) == test.closes || len(decided.write.Deletes) != 0 {
				t.Fatalf("ends %+v, held across pieces %d; want closed %t", decided.ends, decided.acrossPieces, test.closes)
			}
			round.split = false
			if decided := decideNoDataEnds(due, round, nil, held, staleNow, 10); len(decided.ends) != 1 {
				t.Fatalf("a Plan not split ends %+v, want the alert's: it reads every series", decided.ends)
			}
			stream.header.QueryFacts = nil
			if stream.alertOfOneSeries(due)(entry) {
				t.Fatal("a piece whose query facts are not to hand says its alert is of one series")
			}
		})
	}
}

// What a round is not sure of reaches the decision with it: that its Plan is a piece of a split, that an alert may be of
// several series, and that it resumed series whose alerts it cannot say. An alert that may be of several series is
// closed by a whole Plan that watched, held by a piece, and timed anew by a round that resumed one.
func TestARoundCarriesWhatItIsNotSureOfToItsCloses(t *testing.T) {
	held := fakeOpenAlertJudge{held: map[string]bool{"fa": true}, judged: true}
	entry := noDataEndEntryFor("a", "fa", staleNow-staleAfter)
	for _, test := range []struct {
		name                          string
		shard                         execution.ShardRef
		resumed                       bool
		ends, acrossPieces, timedAnew int
	}{
		{"a whole Plan", execution.ShardRef{}, false, 1, 0, 0},
		{"a piece of a split", execution.SeriesHashShard(0, 2), false, 0, 1, 0},
		{"a round that resumed a series", execution.ShardRef{}, true, 0, 0, 1},
	} {
		// The round decides one series and, resuming, finds another written by an earlier attempt of its Slot.
		header, resuming, view := resumeFixture(t)
		due := staleCloseDue(t)
		due.Shard, due.StateGeneration, due.StateApplyEpoch = test.shard, resuming.StateGeneration, resuming.StateApplyEpoch
		view.Identity.Plan = due.Identity
		header.DuePlans = []execution.DuePlan{due}
		// No query facts: nothing says the alert is of one series.
		stream := &streamedExecution{slotStream: &slotStream{
			coordinator: &SlotExecutionCoordinator{budget: sideEffectTestBudget("")}, header: header,
			noDataEnds: map[execution.PlanIdentity]execution.NoDataEndLoaded{due.Identity: {Entries: []execution.NoDataEndEntry{entry}}},
		}}
		decidedOne := execution.PlanEvaluationResult{Plan: due.Identity, Disposition: execution.PlanDecided, LevelOutcomes: []execution.LevelOutcome{
			{Plan: due.Identity, LevelID: 5, SeriesIdentityDigest: noDataEndEntryFor("c", "", 0).Series, Outcome: execution.LevelOutcomeNormal}}}
		if err := stream.mergeProvisional(context.Background(), execution.EvaluationResult{Contract: header.Contract, Result: observability.ResultSuccess,
			Plans: []execution.PlanEvaluationResult{decidedOne}}, 0); err != nil {
			t.Fatal(err)
		}
		if test.resumed {
			if err := stream.mergeResumedSeries(context.Background(), completedSeries{due: due, item: execution.StatePreflightItem{Identity: view.Identity}}, view); err != nil {
				t.Fatal(err)
			}
		}
		decided := decideNoDataEnds(due, stream.noDataEndRound()[due.Identity], nil, held, staleNow, 10)
		stream.releaseProvisional()
		if len(decided.ends) != test.ends || decided.acrossPieces != test.acrossPieces || decided.retimed != test.timedAnew {
			t.Errorf("%s: ends %+v, held across pieces %d, timed anew %d; want %d, %d and %d", test.name, decided.ends,
				decided.acrossPieces, decided.retimed, test.ends, test.acrossPieces, test.timedAnew)
		}
	}
}

// seriesState is a State store that answers the last record of each series in last, none for others, and the ones in
// dark as unreadable; err fails the read. It keeps what it was asked.
type seriesState struct {
	execution.StateStore
	last  map[execution.SeriesIdentityDigest]int64
	real  map[execution.SeriesIdentityDigest]int64
	dark  map[execution.SeriesIdentityDigest]bool
	err   error
	asked []execution.StatePreflightRequest
}

func (state *seriesState) LoadRuntime(_ context.Context, request execution.StatePreflightRequest) (execution.StatePreflightResult, error) {
	state.asked = append(state.asked, request)
	if state.err != nil {
		return execution.StatePreflightResult{}, state.err
	}
	var result execution.StatePreflightResult
	for _, item := range request.Items {
		view := execution.RuntimeStateView{Identity: item.Identity, Status: execution.StateMissingWarming}
		if state.dark[item.Identity.SeriesIdentityDigest] {
			view.Status, view.ReasonCode = execution.StateRetryableIO, execution.ReasonCode(contract.ReasonRedisUnavailable)
		} else if last := state.last[item.Identity.SeriesIdentityDigest]; last != 0 {
			view.Status, view.BlobRevision, view.PersistedMutationDigest, view.PersistedApplyVersion = execution.StateFoundReady, 1, "digest", item.ApplyVersion
			view.LastProcessedEventTime = last
			view.Levels = []execution.RuntimeLevelStateView{{LevelID: 5, LevelStateCompatibility: "level", WarmupRequirementRef: "warm",
				HistoryCompleteness: execution.HistoryFull, LastRealPointTime: state.real[item.Identity.SeriesIdentityDigest]}}
		}
		result.Items = append(result.Items, view)
	}
	return result, nil
}

// staleApply runs one round of a stale close Plan through its apply, over an index and a State, and keeps what it
// counted.
type staleApply struct {
	due         execution.DuePlan
	coordinator *SlotExecutionCoordinator
	request     execution.SlotExecutionRequest
	sink        *reportingSink
	index       *fakeNoDataEndIndex
	counted     map[string]int64
}

func newStaleApply(t *testing.T, state execution.StateStore) *staleApply {
	t.Helper()
	apply := &staleApply{due: staleCloseDue(t), sink: &reportingSink{}, index: &fakeNoDataEndIndex{}, counted: map[string]int64{}}
	apply.due.StateGeneration, apply.due.StateApplyEpoch = "state-v1", 1
	apply.request = execution.SlotExecutionRequest{Operation: execution.OperationNormal, Contract: noDataPreflightContract(t, []execution.DuePlan{apply.due})}
	apply.request.Contract.Slot.EvaluationTime = execution.EvaluationTime(staleNow)
	apply.coordinator = &SlotExecutionCoordinator{ports: Ports{Events: apply.sink, State: state, NoDataEnds: apply.index,
		OpenAlerts: heldLevelCopy{&levelCopy{open: []uint32{5}, known: true}},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Stage == observability.StageNoDataEnd {
				apply.counted[observation.NoDataEnd] += observation.Counts.Keys
			}
		})}}
	apply.coordinator.noDataEndWatch.keep(apply.key(), staleNow-120, true)
	return apply
}

func (apply *staleApply) key() execution.NoDataEndKey {
	return execution.NoDataEndKey{Plan: apply.due.Identity, StateGeneration: apply.due.StateGeneration}
}

func (apply *staleApply) round(entries ...execution.NoDataEndEntry) noDataEndPlan {
	round := staleRound(nil, []string{"c"}, entries...)
	round.loaded.Key = apply.key()
	return round
}

func (apply *staleApply) run(t *testing.T, round noDataEndPlan, withheld map[execution.PlanIdentity]struct{}) {
	t.Helper()
	header := execution.InternalExecutionHeader{Contract: apply.request.Contract, ExecutionID: "execution-1", DuePlans: []execution.DuePlan{apply.due}}
	ctx := withNoDataEnds(context.Background(), noDataEndRound{apply.due.Identity: round})
	if err := apply.coordinator.applyNoDataEnds(ctx, apply.request, header, &slotEvaluationSummary{}, withheld); err != nil {
		t.Fatal(err)
	}
}

// Before an alert is closed for its series' absence, the series' own State is asked: the record of every round that
// read it, whichever piece's. One later than the index has it, not through the tolerance from there, keeps the alert
// and sets the entry right; one through it all the same closes; one that cannot be read keeps the alert. A series
// with no State has nothing later. Of an alert of several series, any of them keeps it.
func TestAStaleCloseAsksItsSeriesStateFirst(t *testing.T) {
	fingerprint := strings.Repeat("fa", 16)
	gone, sibling := noDataEndEntryFor("a", fingerprint, staleNow-7200), noDataEndEntryFor("b", fingerprint, staleNow-7200)
	seen := staleNow - 60 - 600
	for _, test := range []struct {
		name    string
		state   seriesState
		entries []execution.NoDataEndEntry
		closes  bool
		counted string
		puts    int
	}{
		{"no State", seriesState{}, []execution.NoDataEndEntry{gone}, true, "", 0},
		{"State no later", seriesState{last: map[execution.SeriesIdentityDigest]int64{gone.Series: staleNow - 7200}}, []execution.NoDataEndEntry{gone}, true, "", 0},
		{"State later, through the tolerance", seriesState{last: map[execution.SeriesIdentityDigest]int64{gone.Series: staleNow - 5000}}, []execution.NoDataEndEntry{gone}, true, "", 0},
		{"State later, within the tolerance", seriesState{last: map[execution.SeriesIdentityDigest]int64{gone.Series: seen}}, []execution.NoDataEndEntry{gone}, false, observability.NoDataEndSeenSince, 1},
		{"another of its series later", seriesState{last: map[execution.SeriesIdentityDigest]int64{sibling.Series: seen}}, []execution.NoDataEndEntry{gone, sibling}, false, observability.NoDataEndSeenSince, 2},
		{"State unreadable", seriesState{dark: map[execution.SeriesIdentityDigest]bool{gone.Series: true}}, []execution.NoDataEndEntry{gone}, false, observability.NoDataEndStateUnread, 0},
		{"another of its series' unreadable", seriesState{dark: map[execution.SeriesIdentityDigest]bool{sibling.Series: true}}, []execution.NoDataEndEntry{gone, sibling}, false, observability.NoDataEndStateUnread, 0},
		{"the read failed", seriesState{err: errors.New("refused")}, []execution.NoDataEndEntry{gone}, false, observability.NoDataEndStateUnread, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := test.state
			apply := newStaleApply(t, &state)
			apply.run(t, apply.round(test.entries...), nil)
			if closes := apply.sink.calls == 1; closes != test.closes {
				t.Fatalf("closes sent %d, want closed %t; counted %v", apply.sink.calls, test.closes, apply.counted)
			}
			if test.counted != "" && apply.counted[test.counted] != int64(len(test.entries)) {
				t.Fatalf("counted %v, want %d %s", apply.counted, len(test.entries), test.counted)
			}
			puts := 0
			for _, write := range apply.index.writes {
				for _, put := range write.Puts {
					puts++
					if put.LastRealPoint != seen {
						t.Fatalf("wrote %+v, want its point %d", put, seen)
					}
				}
				if !test.closes && len(write.Deletes) != 0 {
					t.Fatalf("removed %v, want the entries kept", write.Deletes)
				}
			}
			if puts != test.puts {
				t.Fatalf("wrote %d entries, want %d", puts, test.puts)
			}
			for _, asked := range state.asked {
				if !asked.Unwitnessed || slices.ContainsFunc(asked.Items, func(item execution.StatePreflightItem) bool { return !item.Sharded }) {
					t.Fatalf("asked %+v, want the store itself read, remembered for no write", asked)
				}
			}
		})
	}
}

// So is it asked before an alert is ended on no data, which is timed from the last real point of the series' own Level:
// a point later than the index has it, as a missed round judged late leaves, keeps the alert and sets the entry right.
// A later record with no real point in it does not.
func TestAnEndOnNoDataAsksItsSeriesStateFirst(t *testing.T) {
	gone := noDataEndEntryFor("a", strings.Repeat("fa", 16), staleNow-600)
	// The period judged is the one before staleNow.
	threePeriods, fourPeriods := staleNow-60-180, staleNow-60-240
	at := func(point int64) map[execution.SeriesIdentityDigest]int64 {
		return map[execution.SeriesIdentityDigest]int64{gone.Series: point}
	}
	for _, test := range []struct {
		name    string
		state   seriesState
		ends    bool
		counted string
	}{
		{"no State", seriesState{}, true, ""},
		{"a real point no later", seriesState{last: at(staleNow - 600), real: at(staleNow - 600)}, true, ""},
		{"a later record, no real point in it", seriesState{last: at(staleNow - 60), real: at(staleNow - 600)}, true, ""},
		{"a later real point, four periods ago", seriesState{last: at(fourPeriods), real: at(fourPeriods)}, true, ""},
		{"a later real point, three periods ago", seriesState{last: at(threePeriods), real: at(threePeriods)}, false, observability.NoDataEndSeenSince},
		{"unreadable", seriesState{dark: map[execution.SeriesIdentityDigest]bool{gone.Series: true}}, false, observability.NoDataEndStateUnread},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := test.state
			apply := newStaleApply(t, &state)
			apply.due.CompiledPlan = internalCompiledPlanAtSnapshot(t, "301", 1, 60,
				json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`), 7)
			apply.run(t, apply.round(gone), nil)
			if ends := apply.sink.calls == 1; ends != test.ends {
				t.Fatalf("ends sent %d, want ended %t; counted %v", apply.sink.calls, test.ends, apply.counted)
			}
			if test.counted != "" && apply.counted[test.counted] != 1 {
				t.Fatalf("counted %v, want one %s", apply.counted, test.counted)
			}
			var put []int64
			for _, write := range apply.index.writes {
				for _, entry := range write.Puts {
					put = append(put, entry.LastRealPoint)
				}
				if !test.ends && len(write.Deletes) != 0 {
					t.Fatalf("removed %v, want the entry kept", write.Deletes)
				}
			}
			if want := test.counted == observability.NoDataEndSeenSince; want != (len(put) == 1) || want && put[0] != threePeriods {
				t.Fatalf("the entry was set to %v, want it set right only by a later point", put)
			}
		})
	}
}

// A seeded entry names no series: its close asks no State.
func TestASeededCloseAsksNoState(t *testing.T) {
	state := &seriesState{err: errors.New("refused")}
	apply := newStaleApply(t, state)
	apply.run(t, apply.round(staleSeededEntry(strings.Repeat("a1", 16), staleNow-7200)), nil)
	if apply.sink.calls != 1 || len(state.asked) != 0 {
		t.Fatalf("closes sent %d, State asked %d times; want the close and no question", apply.sink.calls, len(state.asked))
	}
}

// An alert several of whose series are due in one round is closed once, and all its entries leave the index.
func TestAnAlertOfSeveralSeriesIsClosedOnce(t *testing.T) {
	fingerprint := strings.Repeat("fa", 16)
	first, second := noDataEndEntryFor("a", fingerprint, staleNow-7200), noDataEndEntryFor("b", fingerprint, staleNow-7300)
	apply := newStaleApply(t, &seriesState{})
	apply.run(t, apply.round(first, second), nil)
	if apply.sink.calls != 1 || len(apply.sink.received[0]) != 1 {
		t.Fatalf("closes %+v, want one", apply.sink.received)
	}
	deleted := map[execution.NoDataEndEntryKey]bool{}
	for _, write := range apply.index.writes {
		for _, gone := range write.Deletes {
			deleted[gone] = true
		}
	}
	if !deleted[first.Key()] || !deleted[second.Key()] {
		t.Fatalf("deleted %v, want both the alert's entries", deleted)
	}
}

// An alert only the rounds answer for is closed where this process brought the index every round's word through its
// absence: the first round it runs of the Plan, one after a round that did not run, and one after a round whose word
// the index did not get - its output withheld, the index not read, its write refused - time it anew instead, and the
// rounds that follow close it once gone through the tolerance from there.
func TestAnAlertOnlyTheRoundsAnswerForIsClosedWhereEveryRoundWasWatched(t *testing.T) {
	seeded := staleSeededEntry(strings.Repeat("a1", 16), staleNow-7200)
	for name, miss := range map[string]func(*testing.T, *staleApply){
		"the process's first round": func(_ *testing.T, apply *staleApply) { apply.coordinator.noDataEndWatch.lose(apply.key()) },
		"a round did not run": func(_ *testing.T, apply *staleApply) {
			apply.coordinator.noDataEndWatch.lose(apply.key())
			apply.coordinator.noDataEndWatch.keep(apply.key(), staleNow-180, true)
		},
		"the last round's output withheld": func(t *testing.T, apply *staleApply) {
			apply.run(t, apply.round(seeded), map[execution.PlanIdentity]struct{}{apply.due.Identity: {}})
		},
		"the last round's index not read": func(t *testing.T, apply *staleApply) {
			round := apply.round()
			round.loaded.Unavailable = true
			apply.run(t, round, nil)
		},
		"the last round's write refused": func(t *testing.T, apply *staleApply) {
			apply.index.failWrites = apply.due.StateGeneration
			round := apply.round(noDataEndEntryFor("d", strings.Repeat("fd", 16), staleNow-900))
			round.present[noDataEndEntryFor("d", "", 0).Series] = struct{}{}
			apply.run(t, round, nil)
			apply.index.failWrites = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			apply := newStaleApply(t, &seriesState{})
			miss(t, apply)
			if apply.sink.calls != 0 || len(apply.index.writes) != 0 {
				t.Fatalf("fixture: the missed round sent %d and wrote %+v", apply.sink.calls, apply.index.writes)
			}
			apply.run(t, apply.round(seeded), nil)
			if apply.sink.calls != 0 || apply.counted[observability.NoDataEndRetimed] != 1 || len(apply.index.writes) != 1 ||
				len(apply.index.writes[0].Puts) != 1 || apply.index.writes[0].Puts[0].LastRealPoint != staleNow-60 {
				t.Fatalf("the round after: sent %d, counted %v, wrote %+v; want the entry timed from it alone", apply.sink.calls, apply.counted, apply.index.writes)
			}
			apply.run(t, apply.round(seeded), nil)
			if apply.sink.calls != 1 {
				t.Fatalf("the round after that sent %d, want the close: it follows one watched", apply.sink.calls)
			}
		})
	}
	apply := newStaleApply(t, &seriesState{})
	apply.run(t, apply.round(seeded), nil)
	if apply.sink.calls != 1 {
		t.Fatalf("every round watched: sent %d, want the close", apply.sink.calls)
	}
}

// A round that seeds an alert into an index holding none watches the index from there: the next round follows it, and
// does not time the alert anew.
func TestARoundThatSeedsWatchesItsIndex(t *testing.T) {
	fingerprint := strings.Repeat("a4", 16)
	apply := newStaleApply(t, &seriesState{})
	apply.coordinator.noDataEndWatch.lose(apply.key())
	round := apply.round()
	round.seed = &noDataEndSeed{open: map[string]struct{}{fingerprint: {}}, details: &seedDetails{known: map[string]string{fingerprint: "11"}}, levels: []uint32{5}}
	apply.run(t, round, nil)
	if apply.counted[observability.NoDataEndSeeded] != 1 || !apply.coordinator.noDataEndWatch.follows(apply.key(), staleNow, 60) {
		t.Fatalf("counted %v, watching %v; want the alert seeded and its index watched", apply.counted, apply.coordinator.noDataEndWatch.last)
	}
}

// The watch keeps the indexes that hold an alert to close, and lets go of those no round follows any more.
func TestTheWatchLetsGoOfIndexesNoRoundFollows(t *testing.T) {
	var watch noDataEndWatch
	key := func(n int) execution.NoDataEndKey {
		return execution.NoDataEndKey{Plan: execution.PlanIdentity{StrategyID: strconv.Itoa(n)}}
	}
	watch.keep(key(0), staleNow, false)
	if watch.follows(key(0), staleNow+60, 60) || len(watch.last) != 0 {
		t.Fatal("an index that holds nothing to close is watched")
	}
	watch.keep(key(0), staleNow, true)
	watch.keep(key(0), staleNow-60, true)
	if !watch.follows(key(0), staleNow+60, 60) || watch.follows(key(0), staleNow+61, 60) || !watch.follows(key(0), staleNow-60, 60) {
		t.Fatal("want the round an interval on, and one judged again, to follow; a later one not")
	}
	for n := range noDataEndWatchSweep {
		watch.keep(key(n), staleNow, true)
	}
	const later = staleNow + noDataEndWatchLife + 1
	for n := noDataEndWatchSweep; n < 2*noDataEndWatchSweep; n++ {
		watch.keep(key(n), later, true)
	}
	if got := len(watch.last); got != noDataEndWatchSweep || !watch.follows(key(noDataEndWatchSweep), later+60, 60) {
		t.Fatalf("watching %d indexes, want the %d still followed", got, noDataEndWatchSweep)
	}
}
