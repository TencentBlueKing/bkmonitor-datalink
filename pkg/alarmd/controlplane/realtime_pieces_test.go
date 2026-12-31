// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// everyWorkerSplits is a ready set of three workers that each declare what a split needs.
var everyWorkerSplits = controlplane.PieceSplitAdmission{Known: true, Ready: 3}

// buildRealtimeOver builds sources' Catalog over lastGood, the last publication.
func buildRealtimeOver(t *testing.T, input controlplane.RealtimeInput, lastGood *controlplane.PublishedSnapshot,
	sources ...controlplane.SourceStrategy,
) controlplane.Catalog {
	t.Helper()
	planner, err := controlplane.NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", testLegacyQueryRuntimeFacts())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{Strategies: sources, Planner: planner,
		Now: realtimeNow, Realtime: input, LastGood: lastGood})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// publishedAs is catalog as the last publication a round builds over.
func publishedAs(catalog controlplane.Catalog) *controlplane.PublishedSnapshot {
	return &controlplane.PublishedSnapshot{QueryGroups: catalog.QueryGroups}
}

// realtimeGroupsOf are catalog's realtime Query Groups, by their piece's index.
func realtimeGroupsOf(catalog controlplane.Catalog) []controlplane.QueryGroup {
	var groups []controlplane.QueryGroup
	for _, group := range catalog.QueryGroups {
		if group.QueryPlan.Realtime != nil {
			groups = append(groups, group)
		}
	}
	sort.Slice(groups, func(left, right int) bool {
		return execution.ShardOf(groups[left].QueryPlan.Shard).Index < execution.ShardOf(groups[right].QueryPlan.Shard).Index
	})
	return groups
}

// heldNotes are the PIECE_SPLIT_HELD notes catalog's Plans carry, by strategy.
func heldNotes(catalog controlplane.Catalog) map[string]string {
	notes := map[string]string{}
	for _, disposition := range catalog.Dispositions {
		if disposition.Reason == controlplane.ReasonPieceSplitHeld && disposition.Disposition == controlplane.DispositionConfigNoted &&
			disposition.Scope == "PLAN" {
			notes[disposition.SourceID] = disposition.Detail
		}
	}
	return notes
}

// detectingNoData is s's document with its item detecting no-data.
func detectingNoData(t *testing.T, s realtimeStrategy) controlplane.SourceStrategy {
	t.Helper()
	source := s.source()
	var document map[string]any
	if err := json.Unmarshal(source.Document, &document); err != nil {
		t.Fatal(err)
	}
	item := document["items"].([]any)[0].(map[string]any)
	item["no_data_config"] = map[string]any{"is_enabled": true, "continuous": 5, "level": 2}
	edited, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	source.Document = edited
	return source
}

// wantPieces fails unless catalog holds its realtime group split into count pieces of series hash, each a Query Group
// of its own over the input the unsplit group reads, holding each of strategies' Plans of that piece.
func wantPieces(t *testing.T, name string, catalog controlplane.Catalog, unsplit controlplane.QueryGroup, count int, strategies ...string) {
	t.Helper()
	groups := realtimeGroupsOf(catalog)
	if len(groups) != count {
		t.Fatalf("%s: %d realtime Query Groups, want the group split into %d pieces (dispositions %+v)", name, len(groups), count,
			catalog.Dispositions)
	}
	identities := map[execution.QueryGroupIdentity]bool{}
	for index, group := range groups {
		want := execution.SeriesHashShard(index, count)
		if count == 1 {
			if group.QueryPlan.Shard != nil || group.Identity != unsplit.Identity {
				t.Fatalf("%s: the one group %s is split as %+v, want it unsplit as %s", name, group.Identity, group.QueryPlan.Shard, unsplit.Identity)
			}
		} else if group.QueryPlan.Shard == nil || *group.QueryPlan.Shard != want {
			t.Fatalf("%s: piece %d's facts are split as %+v, want %+v", name, index, group.QueryPlan.Shard, want)
		}
		if *group.QueryPlan.Realtime != *unsplit.QueryPlan.Realtime {
			t.Fatalf("%s: piece %d reads %+v, want the unsplit group's input %+v", name, index, group.QueryPlan.Realtime, unsplit.QueryPlan.Realtime)
		}
		identities[group.Identity] = true
		var held []string
		for _, plan := range group.Plans {
			held = append(held, plan.Identity.StrategyID)
			if count > 1 && (plan.Shard == nil || *plan.Shard != want) {
				t.Fatalf("%s: strategy %s's Plan in piece %d is %+v, want %+v", name, plan.Identity.StrategyID, index, plan.Shard, want)
			}
		}
		sort.Strings(held)
		if strings.Join(held, ",") != strings.Join(strategies, ",") {
			t.Fatalf("%s: piece %d holds the Plans of %v, want %v", name, index, held, strategies)
		}
	}
	if len(identities) != count {
		t.Fatalf("%s: %d pieces under %d identities, want each a Query Group of its own", name, count, len(identities))
	}
}

// A realtime Query Group whose readings say its (series, Plan) records do not fit 0.8 of what one Slot holds is
// split into the fewest pieces, a power of two, that do (016 B9 section 4): 300,000 records against a bound of
// 100,000 are four pieces of 75,000, two of 150,000 being past 80,000. Each piece is a Query Group of its own over
// the same input, its facts and every Plan in it carrying the piece (execution.SeriesHashShard), and the group's
// strategies are each judged in every piece.
func TestARealtimeGroupIsSplitIntoThePiecesItsReadingsCallFor(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref(), second.ref()), Pieces: everyWorkerSplits})
	unsplit := buildRealtimeOver(t, input, nil, first.source(), second.source())
	groups := realtimeGroupsOf(unsplit)
	if len(groups) != 1 {
		t.Fatalf("the fixture's realtime groups: %d, want one", len(groups))
	}
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
		groups[0].Identity: {Observed: 300_000, Bound: 100_000},
	}
	split := buildRealtimeOver(t, input, publishedAs(unsplit), first.source(), second.source())
	wantPieces(t, "300,000 records against 100,000", split, groups[0], 4, "1001", "1002")
	if notes := heldNotes(split); len(notes) != 0 {
		t.Fatalf("held notes %v, want none", notes)
	}
}

// A split is held while a ready worker does not declare what it needs (016 B9 sections 5, 6.2 and 11, 3c): the split
// contract and taking its piece's series alone for any group, and, for a group a Plan of which detects no-data,
// judging absence across pieces. The group
// keeps the pieces it has, every strategy in it judged, and each of its Plans is noted PIECE_SPLIT_HELD naming the
// capability and the workers. A group of thresholds alone is split whatever a worker says of absence.
func TestASplitIsHeldWhileAReadyWorkerCannotTakeIt(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	channels := appliedChannel(first.ref(), second.ref())
	for name, test := range map[string]struct {
		noData   bool
		pieces   controlplane.PieceSplitAdmission
		count    int
		detailed []string
	}{
		"a no-data Plan, a worker not judging absence across pieces": {noData: true,
			pieces: controlplane.PieceSplitAdmission{Known: true, Ready: 3, NoDataUnaware: []string{"worker-b"}},
			count:  1, detailed: []string{"cross-piece-no-data.v1", "worker-b"}},
		"thresholds alone, a worker not judging absence across pieces": {
			pieces: controlplane.PieceSplitAdmission{Known: true, Ready: 3, NoDataUnaware: []string{"worker-b"}}, count: 4},
		"a no-data Plan, every worker judging absence across pieces": {noData: true, pieces: everyWorkerSplits, count: 4},
		"a worker not declaring the split contract": {
			pieces: controlplane.PieceSplitAdmission{Known: true, Ready: 3, ShardUnaware: []string{"worker-c"}},
			count:  1, detailed: []string{"shard-aware.v1", "worker-c"}},
		"a worker judging every series of a piece's input": {
			pieces: controlplane.PieceSplitAdmission{Known: true, Ready: 3, PieceUnaware: []string{"worker-d"}},
			count:  1, detailed: []string{"series-hash-pieces.v1", "worker-d"}},
		"the workers not known": {count: 1, detailed: []string{"not known"}},
	} {
		sources := []controlplane.SourceStrategy{first.source(), second.source()}
		if test.noData {
			sources[0] = detectingNoData(t, first)
		}
		input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: channels, Pieces: test.pieces})
		unsplit := buildRealtimeOver(t, input, nil, sources...)
		groups := realtimeGroupsOf(unsplit)
		detecting := false
		for _, group := range groups {
			for _, plan := range group.Plans {
				detecting = detecting || plan.Plan.NoData != nil
			}
		}
		if len(groups) != 1 || detecting != test.noData {
			t.Fatalf("%s: the fixture's realtime groups %d, detecting no-data %t; want one, %t", name, len(groups), detecting, test.noData)
		}
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
			groups[0].Identity: {Observed: 300_000, Bound: 100_000},
		}
		catalog := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
		wantPieces(t, name, catalog, groups[0], test.count, "1001", "1002")
		notes := heldNotes(catalog)
		if len(test.detailed) == 0 {
			if len(notes) != 0 {
				t.Fatalf("%s: held notes %v, want none", name, notes)
			}
			continue
		}
		if len(notes) != 2 {
			t.Fatalf("%s: held notes %v, want one on each strategy of the group", name, notes)
		}
		for strategy, detail := range notes {
			for _, word := range test.detailed {
				if !strings.Contains(detail, word) {
					t.Fatalf("%s: strategy %s's note %q does not name %q", name, strategy, detail, word)
				}
			}
		}
	}
}

// A split group is split further only when every one of its pieces has a reading from its current owner, their
// records summed against the least of their bounds (016 B9 section 11, 3c), and never joined back: a piece without a
// reading, a reading left under the identity the group had unsplit, readings far below what the pieces hold, or none
// at all - a Leader that has just started - keep the pieces it was published as. 300,000 records against bounds of
// 100,000 and 50,000 are eight pieces of 37,500, four of 75,000 being past 0.8 of 50,000.
func TestASplitGroupWaitsForEveryPiecesReadingAndIsNeverJoinedBack(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	sources := []controlplane.SourceStrategy{first.source(), second.source()}
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref(), second.ref()), Pieces: everyWorkerSplits})
	unsplit := buildRealtimeOver(t, input, nil, sources...)
	group := realtimeGroupsOf(unsplit)[0]
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 150_000, Bound: 100_000}}
	two := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
	pieces := realtimeGroupsOf(two)
	if len(pieces) != 2 {
		t.Fatalf("150,000 records against 100,000: %d pieces, want two", len(pieces))
	}
	for name, test := range map[string]struct {
		readings map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading
		count    int
	}{
		"one piece read": {map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
			pieces[0].Identity: {Observed: 900_000, Bound: 100_000}}, 2},
		"a reading left under the unsplit identity": {map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
			group.Identity: {Observed: 900_000, Bound: 100_000}}, 2},
		"both read, far below": {map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
			pieces[0].Identity: {Observed: 10, Bound: 100_000}, pieces[1].Identity: {Observed: 10, Bound: 100_000}}, 2},
		"none read": {nil, 2},
		"both read, past the least bound": {map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
			pieces[0].Identity: {Observed: 150_000, Bound: 100_000}, pieces[1].Identity: {Observed: 150_000, Bound: 50_000}}, 8},
	} {
		input.SeriesPlans = test.readings
		wantPieces(t, name, buildRealtimeOver(t, input, publishedAs(two), sources...), group, test.count, "1001", "1002")
	}
}

// A bound of zero is a reading, a share that holds not one (series, Plan) record: a group that observed any is split
// into twice the pieces it has, and judged again once the new pieces have readings, never joined back (016 B9 sections
// 3 and 4). One such reading - a State that peaked as the group was taken over - is one step, the
// readings after it keeping the two pieces; readings of zero on every piece round after round double the pieces each
// time up to the most, 64, and keep them there. A group that observed none keeps its one.
func TestABoundOfZeroDoublesAGroupsPiecesAStepAtATime(t *testing.T) {
	first := defaultRealtimeStrategy(1001)
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref()), Pieces: everyWorkerSplits})
	unsplit := buildRealtimeOver(t, input, nil, first.source())
	group := realtimeGroupsOf(unsplit)[0]
	readEach := func(catalog controlplane.Catalog, reading controlplane.SeriesPlanReading) {
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{}
		for _, piece := range realtimeGroupsOf(catalog) {
			input.SeriesPlans[piece.Identity] = reading
		}
	}
	readEach(unsplit, controlplane.SeriesPlanReading{})
	wantPieces(t, "none observed", buildRealtimeOver(t, input, publishedAs(unsplit), first.source()), group, 1, "1001")

	readEach(unsplit, controlplane.SeriesPlanReading{Observed: 1})
	once := buildRealtimeOver(t, input, publishedAs(unsplit), first.source())
	wantPieces(t, "one reading of zero", once, group, 2, "1001")
	readEach(once, controlplane.SeriesPlanReading{Observed: 10, Bound: 100_000})
	wantPieces(t, "the readings after it", buildRealtimeOver(t, input, publishedAs(once), first.source()), group, 2, "1001")

	current := unsplit
	for _, want := range []int{2, 4, 8, 16, 32, 64, 64} {
		readEach(current, controlplane.SeriesPlanReading{Observed: 1})
		current = buildRealtimeOver(t, input, publishedAs(current), first.source())
		wantPieces(t, fmt.Sprintf("zero on every piece, toward %d", want), current, group, want, "1001")
	}
}

// A split strategy a round does not build again - its source incomplete, or gone from the active set within the
// grace - keeps every piece it was published as, not one (016 B9 section 11, 3d): each piece of the group holds it
// beside the strategy built this round.
func TestASplitStrategyIsRetainedWithEveryPieceItWasPublishedAs(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	sources := []controlplane.SourceStrategy{first.source(), second.source()}
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref(), second.ref()), Pieces: everyWorkerSplits})
	unsplit := buildRealtimeOver(t, input, nil, sources...)
	group := realtimeGroupsOf(unsplit)[0]
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 150_000, Bound: 100_000}}
	two := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
	input.SeriesPlans = nil
	incomplete := second.source()
	incomplete.SourceDisposition = &controlplane.ObjectDisposition{SourceID: "1002", Scope: "STRATEGY",
		Disposition: controlplane.DispositionSourceIncomplete, Reason: "SOURCE_DOCUMENT_UNREADABLE"}
	for name, round := range map[string][]controlplane.SourceStrategy{
		"its source incomplete":    {first.source(), incomplete},
		"gone from the active set": {first.source()},
	} {
		wantPieces(t, name, buildRealtimeOver(t, input, publishedAs(two), round...), group, 2, "1001", "1002")
	}
}

// realtimeSplitHarness is the change gate harness with strategy 1002 a REAL_TIME item its table's channel applied, its
// rounds reading the readings and the split gates the cell sets.
type realtimeSplitHarness struct {
	*changeGateHarness
	readings func() map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading
	pieces   controlplane.PieceSplitAdmission
	input    func(context.Context) controlplane.RealtimeInput
}

func newRealtimeSplitHarness(t *testing.T) *realtimeSplitHarness {
	t.Helper()
	harness := newChangeGateHarness(t)
	harness.edit("1002", 1, `"agg_method":"avg"`, `"agg_method":"REAL_TIME"`)
	harness.edit("1002", 1, `"agg_dimension":["host"]`, `"agg_dimension":[]`)
	var decoded struct {
		Items []struct {
			ID       int64  `json:"id"`
			QueryMD5 string `json:"query_md5"`
		} `json:"items"`
	}
	if err := json.Unmarshal(harness.documents[1], &decoded); err != nil || len(decoded.Items) != 1 {
		t.Fatalf("decode the fixture: %v (%d items)", err, len(decoded.Items))
	}
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	item := controlplane.RealtimeItemRef{StrategyID: 1002, ItemID: decoded.Items[0].ID, QueryMD5: decoded.Items[0].QueryMD5}
	split := &realtimeSplitHarness{changeGateHarness: harness, pieces: everyWorkerSplits,
		readings: func() map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading { return nil }}
	split.input = func(context.Context) controlplane.RealtimeInput {
		return routed(controlplane.RealtimeInput{Admission: controlplane.RealtimeInputAdmission{Admitted: true, Known: true},
			Channels: map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel, Topic: "inner_system_cpu",
				KafkaCluster: "kafka-inner", SchemaVersion: 1, SourceKind: "plugin_flat", Phase: "Ok",
				AppliedItems: []controlplane.RealtimeItemRef{item}, AppliedAt: harness.clock.Add(-time.Hour)}},
			SeriesPlans: split.readings(), Pieces: split.pieces})
	}
	if err := harness.reconciler.ConfigureRealtimeInput(split.input); err != nil {
		t.Fatal(err)
	}
	return split
}

// piecesOf are the realtime Query Groups of a publication, by their piece's index.
func (split *realtimeSplitHarness) piecesOf(publication controlplane.SnapshotPublicationRef) []controlplane.QueryGroup {
	split.t.Helper()
	snapshot, err := loadPublishedSnapshot(split.ctx, split.repository, publication)
	if err != nil {
		split.t.Fatal(err)
	}
	return realtimeGroupsOf(controlplane.Catalog{QueryGroups: snapshot.QueryGroups})
}

// A round whose readings call for a split builds it, though nothing else it builds from moved since the round before
// ended UNCHANGED: the round's key carries the pieces decided (016 B9 section 11, 3d). The next Leader, its readings
// not yet in, keeps the pieces the publication has.
func TestARoundWhoseReadingsCallForASplitBuildsAndPublishesIt(t *testing.T) {
	rig := newRealtimeSplitHarness(t)
	harness, input, piecesOf := rig.changeGateHarness, rig.input, rig.piecesOf
	var readings map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading
	rig.readings = func() map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading { return readings }
	settled := harness.settleActive()
	groups := piecesOf(settled.Publication)
	if len(groups) != 1 {
		t.Fatalf("the settled publication's realtime groups: %d, want one", len(groups))
	}
	harness.wantBuild(harness.refresh(controlplane.SourceRefreshUnchanged, controlplane.SourceReadSkipped, controlplane.SourceReadUnchanged, 0),
		controlplane.SourceRefreshReused)
	readings = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{groups[0].Identity: {Observed: 300_000, Bound: 100_000}}
	result, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil || result.Status != controlplane.SourceRefreshPublished {
		t.Fatalf("the round the readings called for a split: (%+v, %v), want it published", result, err)
	}
	split := piecesOf(result.Publication)
	if len(split) != 4 {
		t.Fatalf("the publication's realtime groups: %d, want the group split into four", len(split))
	}
	wantSplits := []controlplane.RealtimePieceSplit{{QueryGroup: groups[0].Identity, From: 1, To: 4, Reason: controlplane.RealtimePieceSplitObserved}}
	if !reflect.DeepEqual(result.PieceSplits, wantSplits) {
		t.Fatalf("the round's splits %+v, want %+v", result.PieceSplits, wantSplits)
	}
	// Every piece reads a bound of zero: the next round doubles the pieces, and says so.
	readings = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{}
	for _, piece := range split {
		readings[piece.Identity] = controlplane.SeriesPlanReading{Observed: 1}
	}
	doubled, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil || doubled.Status != controlplane.SourceRefreshPublished || len(piecesOf(doubled.Publication)) != 8 {
		t.Fatalf("the round every piece read a bound of zero: (%+v, %v), want eight pieces published", doubled, err)
	}
	wantSplits = []controlplane.RealtimePieceSplit{{QueryGroup: groups[0].Identity, From: 4, To: 8, Reason: controlplane.RealtimePieceSplitNMaxZero}}
	if !reflect.DeepEqual(doubled.PieceSplits, wantSplits) {
		t.Fatalf("the round's splits %+v, want %+v", doubled.PieceSplits, wantSplits)
	}
	readings = nil
	if after, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner); err != nil || len(after.PieceSplits) != 0 {
		t.Fatalf("the round after, no reading in: (%+v, %v), want no split", after, err)
	}
	readings = nil
	next, err := controlplane.NewSourceReconciler(harness.repository, harness.compiler, harness.semantics)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.ConfigureClock(func() time.Time { return harness.clock }); err != nil {
		t.Fatal(err)
	}
	if err := next.ConfigureRealtimeInput(input); err != nil {
		t.Fatal(err)
	}
	elected, err := next.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil {
		t.Fatal(err)
	}
	latest := elected.Publication
	if latest == (controlplane.SnapshotPublicationRef{}) {
		latest = elected.Latest
	}
	if kept := piecesOf(latest); len(kept) != 8 || len(elected.PieceSplits) != 0 {
		t.Fatalf("the next Leader's first round, no reading in: %d realtime groups and splits %+v, want the eight published and none",
			len(kept), elected.PieceSplits)
	}
}

// A split held at a gate keys the round by the gate, not by the workers its note names (016 B9 section 11, 3c): the
// workers that do not declare it change with every restart of a roll, and a round that reads another list of them
// stands on the Catalog before it. A split held at another gate is built again, and one let through is published.
func TestAHeldSplitKeysTheRoundByItsGateNotItsWorkers(t *testing.T) {
	split := newRealtimeSplitHarness(t)
	harness := split.changeGateHarness
	split.pieces = controlplane.PieceSplitAdmission{Known: true, Ready: 3, PieceUnaware: []string{"worker-a"}}
	settled := harness.settleActive()
	groups := split.piecesOf(settled.Publication)
	if len(groups) != 1 {
		t.Fatalf("the settled publication's realtime groups: %d, want one", len(groups))
	}
	readings := map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{groups[0].Identity: {Observed: 300_000, Bound: 100_000}}
	split.readings = func() map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading { return readings }
	unchanged := func() controlplane.SourceRefreshResult {
		t.Helper()
		return harness.refresh(controlplane.SourceRefreshUnchanged, controlplane.SourceReadSkipped, controlplane.SourceReadUnchanged, 0)
	}
	harness.wantBuild(unchanged(), controlplane.SourceRefreshRebuilt)
	harness.wantBuild(unchanged(), controlplane.SourceRefreshReused)
	split.pieces = controlplane.PieceSplitAdmission{Known: true, Ready: 3, PieceUnaware: []string{"worker-b", "worker-c"}}
	harness.wantBuild(unchanged(), controlplane.SourceRefreshReused)
	split.pieces = controlplane.PieceSplitAdmission{Known: true, Ready: 3, ShardUnaware: []string{"worker-b"}}
	harness.wantBuild(unchanged(), controlplane.SourceRefreshRebuilt)
	split.pieces = everyWorkerSplits
	result, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil || result.Status != controlplane.SourceRefreshPublished || len(split.piecesOf(result.Publication)) != 4 {
		t.Fatalf("the round the gates let the split through: (%+v, %v), want four pieces published", result, err)
	}
}

// Warm pieces decide whether to split. Only their replacements need room at the cold bound.
func TestColdBoundSizesOnlyNewHashPieces(t *testing.T) {
	first := defaultRealtimeStrategy(1001)
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref()), Pieces: everyWorkerSplits, Now: saltRound})
	unsplit := buildRealtimeOver(t, input, nil, first.source())
	group := realtimeGroupsOf(unsplit)[0]
	for _, tt := range []struct {
		name                     string
		observed, bound, initial uint64
		want                     int
	}{
		{"warm at 80 percent", 80_000, 100_000, 48_865, 1},
		{"new pieces start cold", 90_000, 100_000, 48_865, 4},
		{"two cold pieces fit", 78_184, 90_000, 48_865, 2},
		{"one over two cold pieces", 78_185, 90_000, 48_865, 4},
		{"unknown share", 90_000, 100_000, 0, 2},
		{"lower actual bound", 90_000, 20_000, 48_865, 8},
		{"zero doubles once", 90_000, 0, 48_865, 2},
	} {
		input.Pieces.InitialBound = tt.initial
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: tt.observed, Bound: tt.bound}}
		got := buildRealtimeOver(t, input, publishedAs(unsplit), first.source())
		wantPieces(t, tt.name, got, group, tt.want, "1001")
	}
	input.Pieces.InitialBound = 48_865
	input.SeriesPlans[group.Identity] = controlplane.SeriesPlanReading{Observed: 90_000, Bound: 100_000}
	input.Pieces.PieceUnaware = []string{"old"}
	held := buildRealtimeOver(t, input, publishedAs(unsplit), first.source())
	wantPieces(t, "capability held", held, group, 1, "1001")
	input.Pieces.PieceUnaware = nil
	table := group.QueryPlan.TenantID + "|" + strings.ToLower(group.QueryPlan.Realtime.ResultTableID)
	input.Salt = controlplane.RealtimeSaltInput{Known: true, Acks: true, Tables: map[string]controlplane.RealtimeSaltTable{table: saltedTable(2)}}
	salted := buildRealtimeOver(t, input, publishedAs(unsplit), first.source())
	if dim, n, _, _ := saltPiecesOf(t, salted); dim != execution.SaltDimension || n != 2 {
		t.Fatalf("salt mode changed: %s %d", dim, n)
	}
	input.Salt = controlplane.RealtimeSaltInput{}
	split := buildRealtimeOver(t, input, publishedAs(unsplit), first.source())
	input.Pieces.InitialBound = 0
	for _, piece := range realtimeGroupsOf(split) {
		input.SeriesPlans[piece.Identity] = controlplane.SeriesPlanReading{Observed: 10, Bound: 100_000}
	}
	wantPieces(t, "no join after loss of the estimate", buildRealtimeOver(t, input, publishedAs(split), first.source()), group, 4, "1001")
}
