// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Each piece of a split strategy keeps its own no-data end index (016 B9): its key names the piece, a Plan not split
// names none, and a piece's generation carry reads its own old index, never the other piece's - pieces sharing one
// would end each other's series, count their entries against one bound and end a series truly gone once a piece.
func TestEachPieceKeepsItsOwnNoDataEndIndex(t *testing.T) {
	due, _, _ := carryFixture(t)
	first, second := due, due
	first.Shard = execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 0, Count: 2, MatcherDigest: "piece-0"}
	second.Shard = execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 1, Count: 2, MatcherDigest: "piece-1"}
	if key := noDataEndKeyOf(due, "new"); !key.Shard.IsZero() || key.Plan != due.Identity || key.StateGeneration != "new" {
		t.Fatalf("a Plan not split: %+v", key)
	}
	if noDataEndKeyOf(first, "new") == noDataEndKeyOf(second, "new") {
		t.Fatal("two pieces share one index")
	}
	own, other := noDataEndEntryFor("a", "fa", 100), noDataEndEntryFor("b", "fb", 100)
	index := &fakeNoDataEndIndex{held: map[execution.NoDataEndKey][]execution.NoDataEndEntry{
		noDataEndKeyOf(first, "old"): {own}, noDataEndKeyOf(second, "old"): {other}}}
	stream := &streamedExecution{
		slotStream: &slotStream{
			coordinator: &SlotExecutionCoordinator{},
			header:      execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{first}},
			noDataEnds:  map[execution.PlanIdentity]execution.NoDataEndLoaded{first.Identity: {Key: noDataEndKeyOf(first, "new")}},
		},
	}
	stream.carryNoDataEnds(context.Background(), index)
	if got := stream.noDataEnds[first.Identity].Entries; !reflect.DeepEqual(got, []execution.NoDataEndEntry{own}) {
		t.Fatalf("the first piece carries %+v, want its own entry alone", got)
	}
}

// A Plan whose activation names its piece's sources, and whose own end index holds nothing, takes up from their
// indexes the entries of the series that are its own, as its index is loaded for the Slot: a piece split by series
// hash the series that hash into it and only those, so it does not end an alert the other piece still reads; a Plan
// joined back every source's. The sources are not cleared - the other piece takes its own from them. Nothing is taken
// by a piece split by salt, by a Plan whose own index holds entries, by one that has consumed its sources since their
// cutover, or by one whose round waits for them.
func TestAPlanTakesUpItsOwnSeriesEndEntriesFromItsSourcesAsItsIndexIsLoaded(t *testing.T) {
	plan := internalCompiledPlanIdentified(t, "311", 1, 60,
		json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`), 7,
		&contract.MonitorOutputIdentity{DimensionFields: []string{"host"}})
	due := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "311"},
		CompiledPlan: plan, StateGeneration: "state-v1"}
	inPiece := func(index int) execution.NoDataEndEntry {
		t.Helper()
		for _, candidate := range []string{"a", "b", "c", "d", "e", "f", "0", "1", "2", "3"} {
			entry := noDataEndEntryFor(candidate, "f"+candidate, 100)
			if execution.SeriesHashPiece(string(entry.Series), 2) == index {
				return entry
			}
		}
		t.Fatalf("no candidate series falls in piece %d", index)
		return execution.NoDataEndEntry{}
	}
	mine, theirs := inPiece(0), inPiece(1)
	piece := func(index int) execution.ShardRef {
		return execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: index, Count: 2, MatcherDigest: "pieces"}
	}
	unsplit := execution.NoDataEndKey{Plan: due.Identity, StateGeneration: due.StateGeneration}
	const from = execution.EvaluationTime(1_788_000_000)
	type slot struct {
		shard    execution.ShardRef
		sources  []execution.ShardSource
		own      []execution.NoDataEndEntry
		consumed execution.EvaluationTime
		held     bool
	}
	load := func(held map[execution.NoDataEndKey][]execution.NoDataEndEntry, of slot) (*streamedExecution, *fakeNoDataEndIndex, execution.DuePlan) {
		t.Helper()
		split := due
		split.Shard = of.shard
		split.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{of.sources}, Since: 1, From: from}
		index := &fakeNoDataEndIndex{held: map[execution.NoDataEndKey][]execution.NoDataEndEntry{}}
		for key, entries := range held {
			index.held[key] = entries
		}
		index.held[noDataEndKeyOf(split, split.StateGeneration)] = of.own
		consumed := &execution.PlansConsumed{}
		if of.consumed != 0 {
			consumed.Plans = []execution.PlanSourcesFrom{{Plan: split.Key(), From: of.consumed}}
		}
		var gaps execution.GapLoadResult
		if of.held {
			gaps.Items = []execution.GapGuardSnapshot{{Identity: split.GapIdentity(), Status: execution.GapUnavailable,
				ReasonCode: execution.ReasonCode(contract.ReasonPieceSourceUnsettled)}}
		}
		stream := &streamedExecution{slotStream: &slotStream{
			coordinator: &SlotExecutionCoordinator{ports: Ports{NoDataEnds: index, OpenAlerts: &levelCopy{}}},
			header:      execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{split}},
			request:     execution.SlotExecutionRequest{SourcesConsumed: consumed},
			gaps:        gaps,
		}}
		if err := stream.loadNoDataEnds(context.Background()); err != nil {
			t.Fatal(err)
		}
		return stream, index, split
	}
	fromUnsplit := []execution.ShardSource{{QueryGroup: "unsplit"}}

	stream, _, split := load(map[execution.NoDataEndKey][]execution.NoDataEndEntry{unsplit: {mine, theirs}},
		slot{shard: piece(0), sources: fromUnsplit})
	if got := stream.noDataEnds[split.Identity].Entries; !reflect.DeepEqual(got, []execution.NoDataEndEntry{mine}) {
		t.Fatalf("the piece decides on %+v, want its own series' entry alone", got)
	}
	if carry := stream.noDataEndCarries[split.Identity]; carry.from != unsplit || !carry.shared {
		t.Fatalf("carry %+v, want from the unsplit index, shared and not cleared", carry)
	}
	// So does a Plan whose alerts its series' absence closes (016 B16): a piece split off it times its own series'
	// absence on, from the entries the unsplit Plan kept.
	due.CompiledPlan = internalCompiledPlanShaped(t, "311", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2}`), 7,
		&contract.MonitorOutputIdentity{DimensionFields: []string{"host"}},
		func(p *contract.EvaluationPlanV2) { p.SignalType = contract.SignalTypeMetric })
	stream, _, split = load(map[execution.NoDataEndKey][]execution.NoDataEndEntry{unsplit: {mine, theirs}},
		slot{shard: piece(0), sources: fromUnsplit})
	if got := stream.noDataEnds[split.Identity].Entries; !reflect.DeepEqual(got, []execution.NoDataEndEntry{mine}) {
		t.Fatalf("a stale close's piece decides on %+v, want its own series' entry alone", got)
	}
	due.CompiledPlan = plan

	// Joined back: every piece's entries.
	left, right := piece(0), piece(1)
	stream, _, split = load(map[execution.NoDataEndKey][]execution.NoDataEndEntry{
		{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: left}:  {mine},
		{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: right}: {theirs},
	}, slot{sources: []execution.ShardSource{{QueryGroup: "left", Shard: &left}, {QueryGroup: "right", Shard: &right}}})
	if got := stream.noDataEnds[split.Identity].Entries; len(got) != 2 {
		t.Fatalf("joined back, the Plan decides on %+v, want both pieces' entries", got)
	}

	for name, of := range map[string]slot{
		"a salt piece":             {shard: execution.ShardRef{Dimension: execution.SaltDimension, Index: 0, Count: 2, MatcherDigest: "salt"}, sources: fromUnsplit},
		"its own entries":          {shard: piece(0), sources: fromUnsplit, own: []execution.NoDataEndEntry{theirs}},
		"its sources consumed":     {shard: piece(0), sources: fromUnsplit, consumed: from},
		"its round waits for them": {shard: piece(0), sources: fromUnsplit, held: true},
	} {
		stream, index, split := load(map[execution.NoDataEndKey][]execution.NoDataEndEntry{unsplit: {mine, theirs}}, of)
		if len(stream.noDataEndCarries) != 0 || len(index.read) != 1 {
			t.Fatalf("%s: carried %+v after reading %v, want its own index read alone", name, stream.noDataEndCarries, index.read)
		}
		if got := stream.noDataEnds[split.Identity].Entries; !reflect.DeepEqual(got, of.own) && (len(got) != 0 || len(of.own) != 0) {
			t.Fatalf("%s: decides on %+v, want its own %+v", name, got, of.own)
		}
	}
}

// A source a Plan took its entries from is left as it is once the Plan's own index holds them, where a generation's
// carry clears them from the index it moved from: the other piece takes its own from the same source.
func TestASourceAPieceTookItsEndEntriesFromIsLeftForTheOthers(t *testing.T) {
	due, newKey, source := carryFixture(t)
	entry := noDataEndEntryFor("a", "fa", 100)
	plan := noDataEndPlan{loaded: execution.NoDataEndLoaded{Key: newKey, Entries: []execution.NoDataEndEntry{entry}},
		present: map[execution.SeriesIdentityDigest]struct{}{},
		carry:   &noDataEndCarry{from: source, entries: []execution.NoDataEndEntry{entry}, shared: true}}
	index := &fakeNoDataEndIndex{}
	if err := (&SlotExecutionCoordinator{}).applyPlanNoDataEnds(context.Background(), execution.SlotExecutionRequest{}, "execution", 1000,
		due, plan, nil, index); err != nil {
		t.Fatal(err)
	}
	held := false
	for _, write := range index.writes {
		if write.Key == source {
			t.Fatalf("writes %+v, want the source left as it is", index.writes)
		}
		held = held || write.Key == newKey && len(write.Puts) == 1
	}
	if !held {
		t.Fatalf("writes %+v, want the entry held under the Plan's own index", index.writes)
	}
}

// unreadableEndIndex answers its keys named unreadable as a store that could not read them, and a read of more than
// one key - the sources' - not at all when silent.
type unreadableEndIndex struct {
	*fakeNoDataEndIndex
	unreadable map[execution.NoDataEndKey]bool
	silent     bool
}

func (index *unreadableEndIndex) LoadNoDataEnds(ctx context.Context, keys []execution.NoDataEndKey) ([]execution.NoDataEndLoaded, error) {
	if index.silent && len(index.fakeNoDataEndIndex.read) != 0 {
		return nil, errors.New("the store did not answer")
	}
	loaded, err := index.fakeNoDataEndIndex.LoadNoDataEnds(ctx, keys)
	for at := range loaded {
		if index.unreadable[loaded[at].Key] {
			loaded[at] = execution.NoDataEndLoaded{Key: loaded[at].Key, Unavailable: true}
		}
	}
	return loaded, err
}

// A Plan whose end index was not taken up from its sources this round consumes none of them, as its no-data memory
// does not until written (016 B9 6.1, item 3, point 8): a source it could not read, a level of which it read one
// source and not the other, its own index's write failing. Each time the Slot's consumed fact leaves it out, and the
// next round, the store answering, takes the entries up and consumes. Before, the gap marker's take-up consumed the
// sources whatever became of the index, and the entries were lost with them - the alerts no longer ending on no data.
func TestAPlanThatDidNotTakeUpItsEndIndexConsumesNoSourceAndTakesItUpNextRound(t *testing.T) {
	plan := internalCompiledPlanIdentified(t, "311", 1, 60,
		json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`), 7,
		&contract.MonitorOutputIdentity{DimensionFields: []string{"host"}})
	entry := noDataEndEntryFor("a", "fa", 100)
	left, right := execution.SeriesHashShard(0, 2), execution.SeriesHashShard(1, 2)
	piece := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "311"},
		CompiledPlan: plan, StateGeneration: "state-v1", Shard: execution.SeriesHashShard(execution.SeriesHashPiece(string(entry.Series), 2), 2),
		ShardSources: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "unsplit"}}}, Since: 1, From: 600}}
	joined := piece
	joined.Shard = execution.ShardRef{}
	joined.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "left", Shard: &left},
		{QueryGroup: "right", Shard: &right}}}, Since: 1, From: 600}
	keyOf := func(due execution.DuePlan, shard execution.ShardRef) execution.NoDataEndKey {
		return execution.NoDataEndKey{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: shard}
	}
	// round loads the Plan's index from index as a Slot does, with the rounds the Slot carries to its apply.
	round := func(due execution.DuePlan, index execution.NoDataEndIndex, alerts execution.OpenAlertCopy) (*streamedExecution, *crossPieceRounds) {
		t.Helper()
		if alerts == nil {
			alerts = &levelCopy{}
		}
		stream := &streamedExecution{slotStream: &slotStream{
			coordinator: &SlotExecutionCoordinator{ports: Ports{NoDataEnds: index, OpenAlerts: alerts}},
			header:      execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{due}},
			request:     execution.SlotExecutionRequest{SourcesConsumed: &execution.PlansConsumed{}},
		}}
		if err := stream.loadNoDataEnds(context.Background()); err != nil {
			t.Fatal(err)
		}
		return stream, stream.crossPieceRounds()
	}
	consumed := func(due execution.DuePlan, rounds *crossPieceRounds) bool {
		t.Helper()
		header, gaps := sourcedSlot([]execution.DuePlan{due})
		fact := (&slotApply{header: header, loadedGaps: gaps}).sourcesFact(context.Background(), rounds, nil)
		return fact != nil && len(fact.Consumed) == 1
	}
	held := func(source execution.NoDataEndKey, entries ...execution.NoDataEndEntry) *fakeNoDataEndIndex {
		return &fakeNoDataEndIndex{held: map[execution.NoDataEndKey][]execution.NoDataEndEntry{source: entries}}
	}

	for name, test := range map[string]struct {
		due        execution.DuePlan
		unreadable execution.NoDataEndKey
		silent     bool
		unlinked   bool
		index      *fakeNoDataEndIndex
	}{
		"its source unread": {due: piece, unreadable: keyOf(piece, execution.ShardRef{}), index: held(keyOf(piece, execution.ShardRef{}), entry)},
		"one source of its level unread": {due: joined, unreadable: keyOf(joined, left),
			index: held(keyOf(joined, right), entry)},
		"the store not answering for its sources": {due: piece, silent: true, index: held(keyOf(piece, execution.ShardRef{}), entry)},
		"its own index unread":                    {due: piece, unreadable: keyOf(piece, piece.Shard), index: held(keyOf(piece, execution.ShardRef{}), entry)},
		"the alerts not linked":                   {due: piece, unlinked: true, index: held(keyOf(piece, execution.ShardRef{}), entry)},
	} {
		var alerts execution.OpenAlertCopy
		if test.unlinked {
			alerts = unlinkedCopy{&levelCopy{}}
		}
		stream, rounds := round(test.due, &unreadableEndIndex{fakeNoDataEndIndex: test.index,
			unreadable: map[execution.NoDataEndKey]bool{test.unreadable: true}, silent: test.silent}, alerts)
		if len(stream.noDataEndCarries) != 0 || consumed(test.due, rounds) {
			t.Fatalf("%s: carried %+v, consumed %v; want nothing taken up and its sources not consumed", name,
				stream.noDataEndCarries, consumed(test.due, rounds))
		}
		test.index.read = nil
		stream, rounds = round(test.due, test.index, nil)
		if got := stream.noDataEnds[test.due.Identity].Entries; !reflect.DeepEqual(got, []execution.NoDataEndEntry{entry}) ||
			!consumed(test.due, rounds) {
			t.Fatalf("%s, next round: decides on %+v, consumed %v; want the entry taken up and its sources consumed", name,
				got, consumed(test.due, rounds))
		}
	}

	// Taken up, and its own index's write refused: not consumed; written the next round, consumed.
	source := keyOf(piece, execution.ShardRef{})
	for _, refuse := range []execution.StateGeneration{piece.StateGeneration, ""} {
		index := held(source, entry)
		stream, rounds := round(piece, index, nil)
		carry, carried := stream.noDataEndCarries[piece.Identity]
		if !carried {
			t.Fatalf("nothing taken up from %+v", index.held)
		}
		index.failWrites = refuse
		ctx := withCrossPieces(context.Background(), rounds)
		endPlan := noDataEndPlan{loaded: stream.noDataEnds[piece.Identity], present: map[execution.SeriesIdentityDigest]struct{}{}, carry: &carry}
		if err := (&SlotExecutionCoordinator{}).applyPlanNoDataEnds(ctx, execution.SlotExecutionRequest{}, "execution", 1000,
			piece, endPlan, nil, index); err != nil {
			t.Fatal(err)
		}
		if got, want := consumed(piece, crossPiecesFrom(ctx)), refuse == ""; got != want {
			t.Fatalf("its write refused %v: consumed %v, want %v", refuse != "", got, want)
		}
	}
}

// unlinkedCopy is an open-alert copy not linked to the alerts it copies.
type unlinkedCopy struct{ *levelCopy }

func (unlinkedCopy) Linked() bool { return false }
