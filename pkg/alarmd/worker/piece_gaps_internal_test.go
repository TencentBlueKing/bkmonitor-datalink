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
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// pieceGapFixture is one piece's due Plan, its own marker, and the markers its sources' pieces hold.
type pieceGapFixture struct {
	due      execution.DuePlan
	item     execution.PlanGapLoadItem
	held     map[execution.PlanGapIdentity]execution.GapGuardSnapshot
	consumed map[execution.PlanKey]execution.EvaluationTime
	// asked is every item the sources were read with; progressReads how often what was consumed was read.
	asked         []execution.PlanGapLoadItem
	progressReads int
	// observed is how each Plan that read its sources was heard to take them up.
	observed []string
	// sourceProgress is each source group's Progress, MISSING for one not listed; progressAsked the groups whose
	// Progress was read; now the round's clock; unsettledHeard each source group heard taken up unsettled.
	sourceProgress map[execution.QueryGroupIdentity]execution.ProgressLoadResult
	progressAsked  []execution.QueryGroupIdentity
	now            time.Time
	unsettledHeard []string
	// progressUnread has every source group's Progress read fail.
	progressUnread bool
	// readHold is the round's read hold, in milliseconds.
	readHold int64
}

// reads is the fixture's reads of the piece's sources, what the group consumed read by consumed.
func (fixture *pieceGapFixture) reads(consumed consumedReader) pieceSourceReads {
	return pieceSourceReads{consumed: consumed, load: fixture.load, observe: fixture.observe,
		progress: func(_ context.Context, group execution.QueryGroupIdentity) (execution.ProgressLoadResult, error) {
			fixture.progressAsked = append(fixture.progressAsked, group)
			if fixture.progressUnread {
				return execution.ProgressLoadResult{}, errors.New("progress unreadable")
			}
			if load, listed := fixture.sourceProgress[group]; listed {
				return load, nil
			}
			return execution.ProgressLoadResult{Status: execution.ProgressMissing}, nil
		},
		now: func() time.Time { return fixture.now },
		unsettled: func(_ context.Context, _ execution.DuePlan, source execution.QueryGroupIdentity, next execution.EvaluationTime) {
			fixture.unsettledHeard = append(fixture.unsettledHeard, fmt.Sprintf("%s@%d", source, next))
		}}
}

func (fixture *pieceGapFixture) observe(result string) {
	fixture.observed = append(fixture.observed, result)
}

var piecePlan = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "31"}

// pieceSourceIdentity is the marker identity of the piece's Plan on the source piece shard.
func pieceSourceIdentity(shard *execution.ShardRef) execution.PlanGapIdentity {
	return execution.PlanGapIdentity{Plan: piecePlan, StateGeneration: "generation", Shard: execution.ShardOf(shard)}
}

// newPieceGapFixture is piece 1 of 4, cut from piece 1 of 2 - itself cut from the unsplit group - at 600 under the
// activation of epoch 5, its schedule now plan-r2.
func newPieceGapFixture() *pieceGapFixture {
	piece, before := execution.SeriesHashShard(1, 4), execution.SeriesHashShard(1, 2)
	due := execution.DuePlan{Identity: piecePlan, Shard: piece, StateGeneration: "generation", StateApplyEpoch: 5,
		ScheduleRevision: "plan-r2", ScheduleSpec: execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Timezone: "UTC",
			CompletionDeadlineOffsetSeconds: execution.RealtimeCompletionDeadlineOffsetSeconds}, ShardSources: &execution.ShardSourceLevels{
			Levels: [][]execution.ShardSource{{{QueryGroup: "qg-2-1", Shard: &before}}, {{QueryGroup: "qg-1"}}}, Since: 5, From: 600}}
	version := execution.ApplyVersion{StateApplyEpoch: 5, EvaluationTime: 660, SlotDigest: "slot"}
	return &pieceGapFixture{due: due, held: map[execution.PlanGapIdentity]execution.GapGuardSnapshot{},
		item: execution.PlanGapLoadItem{Identity: due.GapIdentity(), ApplyVersion: version, ScheduleRevision: "plan-r2"}}
}

func (fixture *pieceGapFixture) load(_ context.Context, request execution.GapLoadRequest) (execution.GapLoadResult, error) {
	var result execution.GapLoadResult
	for _, item := range request.Items {
		fixture.asked = append(fixture.asked, item)
		snapshot, held := fixture.held[item.Identity]
		if !held {
			snapshot = execution.GapGuardSnapshot{Identity: item.Identity, Status: execution.GapMissing}
		}
		result.Items = append(result.Items, snapshot)
	}
	return result, nil
}

func (fixture *pieceGapFixture) readConsumed(context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
	fixture.progressReads++
	return fixture.consumed, nil
}

// takeUp runs takeUpPieceGaps over the piece's own marker own, and returns what stands for it.
func (fixture *pieceGapFixture) takeUp(t *testing.T, own execution.GapGuardSnapshot) execution.GapGuardSnapshot {
	t.Helper()
	own.Identity = fixture.item.Identity
	gaps, err := takeUpPieceGaps(context.Background(), execution.FrozenExecutionContractRef{ReadHoldMillis: fixture.readHold},
		[]execution.DuePlan{fixture.due},
		[]execution.PlanGapLoadItem{fixture.item}, execution.GapLoadResult{Items: []execution.GapGuardSnapshot{own}},
		fixture.reads(fixture.readConsumed))
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps.Items) != 1 || gaps.Items[0].Identity != fixture.item.Identity {
		t.Fatalf("gaps %+v, want the piece's own marker alone", gaps.Items)
	}
	for _, asked := range fixture.asked {
		if !asked.WithoutRenewal {
			t.Fatalf("a source's marker was read with renewal: %+v", asked)
		}
	}
	return gaps.Items[0]
}

func gapped(level uint32, required uint32) execution.GapScopeState {
	return execution.GapScopeState{Scope: execution.GapScope{LevelID: level, HasLevel: level != 0}, Status: execution.GapStatusGapped,
		ReasonCode: execution.ReasonCode(contract.ReasonHistoryGapped), RequiredFullSlots: required}
}

func warming(level uint32, observed, required uint32) execution.GapScopeState {
	return execution.GapScopeState{Scope: execution.GapScope{LevelID: level, HasLevel: level != 0}, Status: execution.GapStatusWarming,
		ReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming), ObservedFullSlots: observed, RequiredFullSlots: required}
}

func foundGap(identity execution.PlanGapIdentity, revision uint64, epoch execution.StateApplyEpoch, schedule execution.PlanScheduleRevision,
	scopes ...execution.GapScopeState) execution.GapGuardSnapshot {
	return execution.GapGuardSnapshot{Identity: identity, MarkerRevision: revision, PersistedMutationDigest: "digest",
		PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: epoch, EvaluationTime: 540, SlotDigest: "before"},
		Status:                execution.GapFound, LastScheduleRevision: schedule, Scopes: scopes}
}

// A piece whose own marker was not written since its sources were named, and which has not consumed them, stands
// under the hole its sources hold: found, the source's scopes and their state, under the piece's own schedule - not
// the source's, which would start its counts over - and its own marker's revision, the one its write is checked
// against, none when it has none. It is marked as taken from the sources at their cutover, held.
func TestAPieceStandsUnderTheHoleItsSourceHolds(t *testing.T) {
	fixture := newPieceGapFixture()
	before := execution.SeriesHashShard(1, 2)
	fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3), warming(2, 3, 5))
	got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
	if got.Status != execution.GapFound || !reflect.DeepEqual(got.Scopes, []execution.GapScopeState{gapped(1, 3), warming(2, 3, 5)}) ||
		got.LastScheduleRevision != "plan-r2" || got.MarkerRevision != 0 || got.PersistedMutationDigest != "" ||
		got.PersistedApplyVersion != (execution.ApplyVersion{}) {
		t.Fatalf("the piece stands under %+v, want its source's two scopes found under its own schedule and no revision", got)
	}
	if got.PieceSources == nil || *got.PieceSources != (execution.PieceSourcesTaken{From: 600, Held: true}) {
		t.Fatalf("taken %+v, want from 600, held", got.PieceSources)
	}
	if len(fixture.asked) != 1 || fixture.progressReads != 1 {
		t.Fatalf("read %d source markers and what was consumed %d times, want the one level-0 source and once", len(fixture.asked), fixture.progressReads)
	}
}

// Joined from several pieces, a scope stands at the worst any of them holds it: GAPPED over WARMING, the most full
// Slots any requires and the fewest any has seen - read for this round only, since the write counts from what is
// stored - its reason the worst one's. A scope one piece holds and another does not stands as the one holds it.
func TestAJoinedPieceStandsUnderTheWorstOfItsSourcesHoles(t *testing.T) {
	fixture := newPieceGapFixture()
	left, right := execution.SeriesHashShard(0, 2), execution.SeriesHashShard(1, 2)
	fixture.due.Shard = execution.ShardRef{}
	fixture.due.ShardSources.Levels = [][]execution.ShardSource{{{QueryGroup: "qg-2-0", Shard: &left}, {QueryGroup: "qg-2-1", Shard: &right}}}
	fixture.item.Identity = fixture.due.GapIdentity()
	worstReason := warming(0, 3, 5)
	worstReason.ReasonOriginSlot, worstReason.ReasonOriginCause = 480, "left"
	other := warming(0, 1, 4)
	other.ReasonCode, other.ReasonOriginSlot, other.ReasonOriginCause = execution.ReasonCode(contract.ReasonHistoryGapped), 420, "right"
	fixture.held[pieceSourceIdentity(&left)] = foundGap(pieceSourceIdentity(&left), 4, 2, "plan-r1", worstReason, gapped(1, 3))
	fixture.held[pieceSourceIdentity(&right)] = foundGap(pieceSourceIdentity(&right), 9, 2, "plan-r1", other, warming(1, 2, 6), warming(2, 2, 5))
	got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
	planScope := worstReason
	planScope.ObservedFullSlots = 1
	levelOne := gapped(1, 6)
	want := []execution.GapScopeState{planScope, levelOne, warming(2, 2, 5)}
	if got.Status != execution.GapFound || !reflect.DeepEqual(got.Scopes, want) {
		t.Fatalf("the joined piece stands under %+v, want %+v", got.Scopes, want)
	}
	if len(fixture.asked) != 2 {
		t.Fatalf("read %d source markers, want both pieces'", len(fixture.asked))
	}
}

// Where every source of a level holds no marker, the piece reads the level above - the pieces those were cut from -
// and stands under the first level that holds one.
func TestAPieceReadsUpALevelWhereNoneOfItsSourcesHoldsAMarker(t *testing.T) {
	fixture := newPieceGapFixture()
	fixture.held[pieceSourceIdentity(nil)] = foundGap(pieceSourceIdentity(nil), 2, 1, "plan-r1", gapped(1, 2))
	got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
	if got.Status != execution.GapFound || !reflect.DeepEqual(got.Scopes, []execution.GapScopeState{gapped(1, 2)}) {
		t.Fatalf("the piece stands under %+v, want the unsplit group's hole", got)
	}
	if len(fixture.asked) != 2 {
		t.Fatalf("read %d source markers, want one per level", len(fixture.asked))
	}
}

// A piece whose own marker was written since its sources were named stands under its own and reads nothing - neither
// its sources nor what it consumed - marked taken, not held: there is nothing for it to carry.
func TestAPieceWhoseOwnMarkerIsNewerThanItsSourcesReadsNothing(t *testing.T) {
	for name, own := range map[string]execution.GapGuardSnapshot{
		"found":   foundGap(execution.PlanGapIdentity{}, 6, 5, "plan-r2", warming(1, 1, 5)),
		"cleared": {Status: execution.GapClearedTombstone, MarkerRevision: 7, PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: 6}},
	} {
		fixture := newPieceGapFixture()
		before := execution.SeriesHashShard(1, 2)
		fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3))
		got := fixture.takeUp(t, own)
		if got.Status != own.Status || !reflect.DeepEqual(got.Scopes, own.Scopes) || got.MarkerRevision != own.MarkerRevision {
			t.Errorf("%s: the piece stands under %+v, want its own %+v", name, got, own)
		}
		if got.PieceSources == nil || *got.PieceSources != (execution.PieceSourcesTaken{From: 600}) {
			t.Errorf("%s: taken %+v, want from 600, not held", name, got.PieceSources)
		}
		if len(fixture.asked) != 0 || fixture.progressReads != 0 {
			t.Errorf("%s: read %d source markers and what was consumed %d times, want neither", name, len(fixture.asked), fixture.progressReads)
		}
	}
}

// A piece whose own marker is older than its sources - the same piece under an activation before, come back - stands
// under its sources' hole, keeping its own marker's revision and digest for its write to be checked against.
func TestAPieceWhoseOwnMarkerIsOlderThanItsSourcesStandsUnderThem(t *testing.T) {
	fixture := newPieceGapFixture()
	before := execution.SeriesHashShard(1, 2)
	fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3))
	own := foundGap(execution.PlanGapIdentity{}, 11, 3, "plan-r0", gapped(3, 2))
	got := fixture.takeUp(t, own)
	if got.Status != execution.GapFound || !reflect.DeepEqual(got.Scopes, []execution.GapScopeState{gapped(1, 3)}) ||
		got.MarkerRevision != 11 || got.PersistedMutationDigest != own.PersistedMutationDigest ||
		got.PersistedApplyVersion != own.PersistedApplyVersion || got.LastScheduleRevision != "plan-r2" {
		t.Fatalf("the piece stands under %+v, want its source's hole on its own marker's revision", got)
	}
}

// A piece that consumed its sources at their cutover never reads them again, whatever its own marker says, and is not
// marked: there is nothing more to record. Consumed at a cutover before, its sources are new, and it reads them.
func TestAPieceThatConsumedItsSourcesNeverReadsThemAgain(t *testing.T) {
	before := execution.SeriesHashShard(1, 2)
	for name, test := range map[string]struct {
		consumed execution.EvaluationTime
		read     bool
	}{"at this cutover": {600, false}, "at a cutover before": {300, true}} {
		fixture := newPieceGapFixture()
		fixture.consumed = map[execution.PlanKey]execution.EvaluationTime{fixture.due.Key(): test.consumed}
		fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3))
		got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
		if read := len(fixture.asked) != 0; read != test.read || (got.Status == execution.GapFound) != test.read {
			t.Errorf("%s: read its sources %t, stands under %+v; want read %t", name, read, got, test.read)
		}
		if !test.read && got.PieceSources != nil {
			t.Errorf("%s: marked %+v, want unmarked", name, got.PieceSources)
		}
	}
}

// Sources that hold nothing to carry - no marker on any level, or a marker cleared - leave the piece under its own
// marker, marked taken and not held. Sources that cannot be read leave it under its own, unmarked: it has not taken
// them up, and the next round asks again; the round goes on.
func TestAPieceWhoseSourcesGiveNothingStandsUnderItsOwn(t *testing.T) {
	before := execution.SeriesHashShard(1, 2)
	for name, test := range map[string]struct {
		source *execution.GapGuardSnapshot
		taken  *execution.PieceSourcesTaken
	}{
		"no marker on any level": {nil, &execution.PieceSourcesTaken{From: 600}},
		"a marker cleared": {&execution.GapGuardSnapshot{Status: execution.GapClearedTombstone, MarkerRevision: 3},
			&execution.PieceSourcesTaken{From: 600}},
		"unreadable": {&execution.GapGuardSnapshot{Status: execution.GapUnavailable,
			ReasonCode: execution.ReasonCode(contract.ReasonRedisUnavailable)}, nil},
	} {
		fixture := newPieceGapFixture()
		if test.source != nil {
			source := *test.source
			source.Identity = pieceSourceIdentity(&before)
			fixture.held[source.Identity] = source
		}
		got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
		if got.Status != execution.GapMissing || !reflect.DeepEqual(got.PieceSources, test.taken) {
			t.Errorf("%s: the piece stands under %+v taken %+v, want its own, taken %+v", name, got, got.PieceSources, test.taken)
		}
	}
}

// A Plan whose activation names no sources is left as it was, and nothing is read for it.
func TestAPlanWithoutSourcesIsLeftAsItWas(t *testing.T) {
	fixture := newPieceGapFixture()
	fixture.due.ShardSources = nil
	got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
	if got.Status != execution.GapMissing || got.PieceSources != nil || len(fixture.asked) != 0 || fixture.progressReads != 0 {
		t.Fatalf("a Plan without sources stands under %+v after %d reads", got, len(fixture.asked)+fixture.progressReads)
	}
}

// A piece reads up from each source that holds no marker, not from a whole level: joined back from four pieces of
// which two never ran a Slot - cut and joined again before either did - the series of those two are found in the
// unsplit group the four were cut from, and the joined piece stands under its hole beside the two pieces' own. A
// level's source is read once, however many sources below share series with it; a source that holds a marker, even
// a cleared one, is not read past.
func TestAJoinedPieceReadsUpFromEachSourceThatHoldsNoMarker(t *testing.T) {
	fixture := newPieceGapFixture()
	quarters := make([]execution.ShardRef, 4)
	level := make([]execution.ShardSource, 4)
	for index := range quarters {
		quarters[index] = execution.SeriesHashShard(index, 4)
		level[index] = execution.ShardSource{QueryGroup: execution.QueryGroupIdentity("qg-4-" + string(rune('0'+index))), Shard: &quarters[index]}
	}
	fixture.due.Shard = execution.ShardRef{}
	fixture.due.ShardSources.Levels = [][]execution.ShardSource{level, {{QueryGroup: "qg-1"}}}
	fixture.item.Identity = fixture.due.GapIdentity()
	fixture.held[pieceSourceIdentity(&quarters[0])] = foundGap(pieceSourceIdentity(&quarters[0]), 3, 4, "plan-r1", warming(1, 2, 5))
	fixture.held[pieceSourceIdentity(&quarters[1])] = execution.GapGuardSnapshot{Identity: pieceSourceIdentity(&quarters[1]),
		Status: execution.GapClearedTombstone, MarkerRevision: 5}
	fixture.held[pieceSourceIdentity(nil)] = foundGap(pieceSourceIdentity(nil), 2, 1, "plan-r0", gapped(2, 3))
	got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
	if want := []execution.GapScopeState{warming(1, 2, 5), gapped(2, 3)}; got.Status != execution.GapFound || !reflect.DeepEqual(got.Scopes, want) {
		t.Fatalf("the joined piece stands under %+v, want the first quarter's warmup and the unsplit group's hole %+v", got.Scopes, want)
	}
	if len(fixture.asked) != 5 {
		t.Fatalf("read %d source markers, want the four quarters' and the unsplit group's once", len(fixture.asked))
	}
}

// What the group consumed that cannot be read is taken as a source that cannot be read: the piece stands under its
// own marker, unmarked, and the round goes on - a failed read is no reason to fail the Slot or the early judgment.
func TestAPieceWhoseConsumedCannotBeReadStandsUnderItsOwn(t *testing.T) {
	fixture := newPieceGapFixture()
	before := execution.SeriesHashShard(1, 2)
	fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3))
	own := execution.GapGuardSnapshot{Identity: fixture.item.Identity, Status: execution.GapMissing}
	gaps, err := takeUpPieceGaps(context.Background(), execution.FrozenExecutionContractRef{}, []execution.DuePlan{fixture.due},
		[]execution.PlanGapLoadItem{fixture.item}, execution.GapLoadResult{Items: []execution.GapGuardSnapshot{own}},
		fixture.reads(func(context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
			return nil, errors.New("progress unreadable")
		}))
	if err != nil || len(gaps.Items) != 1 || gaps.Items[0].Status != execution.GapMissing || gaps.Items[0].PieceSources != nil ||
		len(fixture.asked) != 0 {
		t.Fatalf("gaps %+v (%v) after %d source reads, want the piece under its own marker, unmarked, nothing read", gaps, err, len(fixture.asked))
	}
}

// How each piece that read its sources took them up is heard once a round, by name: a hole taken up, sources holding
// nothing to carry, a source unread, what the group consumed unread. A piece that read no source - its own marker
// newer, its sources consumed - is not heard.
func TestHowAPieceTookUpItsSourcesIsHeard(t *testing.T) {
	before := execution.SeriesHashShard(1, 2)
	for name, test := range map[string]struct {
		source   *execution.GapGuardSnapshot
		own      execution.GapGuardSnapshot
		consumed execution.EvaluationTime
		heard    []string
	}{
		"a hole":           {source: &execution.GapGuardSnapshot{Status: execution.GapFound}, heard: []string{observability.PieceInheritedTaken}},
		"nothing to carry": {heard: []string{observability.PieceInheritedSourceEmpty}},
		"a source unread":  {source: &execution.GapGuardSnapshot{Status: execution.GapUnavailable}, heard: []string{observability.PieceInheritedSourceUnread}},
		"its own newer":    {own: foundGap(execution.PlanGapIdentity{}, 6, 5, "plan-r2", warming(1, 1, 5))},
		"consumed already": {consumed: 600},
	} {
		fixture := newPieceGapFixture()
		if test.source != nil {
			source := *test.source
			source.Identity = pieceSourceIdentity(&before)
			if source.Status == execution.GapFound {
				source = foundGap(source.Identity, 4, 2, "plan-r1", gapped(1, 3))
			}
			fixture.held[source.Identity] = source
		}
		if test.consumed != 0 {
			fixture.consumed = map[execution.PlanKey]execution.EvaluationTime{fixture.due.Key(): test.consumed}
		}
		own := test.own
		if own.Status == "" {
			own.Status = execution.GapMissing
		}
		fixture.takeUp(t, own)
		if !reflect.DeepEqual(fixture.observed, test.heard) {
			t.Errorf("%s: heard %v, want %v", name, fixture.observed, test.heard)
		}
	}
	fixture := newPieceGapFixture()
	if _, err := takeUpPieceGaps(context.Background(), execution.FrozenExecutionContractRef{}, []execution.DuePlan{fixture.due},
		[]execution.PlanGapLoadItem{fixture.item},
		execution.GapLoadResult{Items: []execution.GapGuardSnapshot{{Identity: fixture.item.Identity, Status: execution.GapMissing}}},
		fixture.reads(func(context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
			return nil, errors.New("unreadable")
		})); err != nil {
		t.Fatal(err)
	}
	if want := []string{observability.PieceInheritedConsumedUnread}; !reflect.DeepEqual(fixture.observed, want) {
		t.Fatalf("consumed unread: heard %v, want %v", fixture.observed, want)
	}
}

// A piece waits for the group it was cut from to settle past the cutover - the Slot that group had in flight then to
// land - before it takes up its sources: unsettled, its Plan stands under its own marker unavailable by the wait's
// name, PIECE_SOURCE_UNSETTLED, and the round is retried, its sources unread. The wait ends at that Slot's own
// deadline - a period before the cutover, and its completion offset, two realtime periods (660 here), read as late as
// the round's read hold says - after which it lands as a replay, if at all; past it the Plan takes its sources up as
// they are, heard source_unsettled, and the group heard with the Slot its Progress stood at. A group whose Progress is past the cutover, or which has none, is settled; one whose Progress
// cannot be read leaves the Plan under its own marker, heard source_unread. Only the groups the piece was cut from
// this cutover are waited for, not those above them, whose own cutovers the record does not keep.
func TestAPieceWaitsForTheGroupItWasCutFromToSettle(t *testing.T) {
	before := execution.SeriesHashShard(1, 2)
	behind := execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
		Identity: execution.ProgressIdentity{QueryGroup: "qg-2-1"}, NextSlot: 540}}
	past := behind
	past.Progress = &execution.ScheduleProgress{Identity: behind.Progress.Identity, NextSlot: 600}
	for name, test := range map[string]struct {
		progress  *execution.ProgressLoadResult
		unread    bool
		now       int64
		readHold  int64
		status    execution.GapLoadStatus
		reason    execution.ReasonCode
		heard     []string
		unsettled []string
	}{
		"unsettled within the deadline": {progress: &behind, now: 660, status: execution.GapUnavailable,
			reason: execution.ReasonCode(contract.ReasonPieceSourceUnsettled)},
		"unsettled past the deadline": {progress: &behind, now: 661, status: execution.GapFound,
			heard: []string{observability.PieceInheritedSourceUnsettled}, unsettled: []string{"qg-2-1@540"}},
		"unsettled within a read hold's later deadline": {progress: &behind, now: 665, readHold: 5000,
			status: execution.GapUnavailable, reason: execution.ReasonCode(contract.ReasonPieceSourceUnsettled)},
		"unsettled past a read hold's later deadline": {progress: &behind, now: 666, readHold: 5000, status: execution.GapFound,
			heard: []string{observability.PieceInheritedSourceUnsettled}, unsettled: []string{"qg-2-1@540"}},
		"settled past the cutover": {progress: &past, now: 700, status: execution.GapFound,
			heard: []string{observability.PieceInheritedTaken}},
		"no Progress": {now: 700, status: execution.GapFound, heard: []string{observability.PieceInheritedTaken}},
		"Progress unreadable": {unread: true, now: 700, status: execution.GapMissing,
			heard: []string{observability.PieceInheritedSourceUnread}},
	} {
		fixture := newPieceGapFixture()
		fixture.held[pieceSourceIdentity(&before)] = foundGap(pieceSourceIdentity(&before), 4, 2, "plan-r1", gapped(1, 3))
		fixture.now, fixture.progressUnread, fixture.readHold = time.Unix(test.now, 0), test.unread, test.readHold
		if test.progress != nil {
			fixture.sourceProgress = map[execution.QueryGroupIdentity]execution.ProgressLoadResult{"qg-2-1": *test.progress}
		}
		got := fixture.takeUp(t, execution.GapGuardSnapshot{Status: execution.GapMissing})
		if got.Status != test.status || got.ReasonCode != test.reason {
			t.Errorf("%s: the piece stands under %+v, want %s %s", name, got, test.status, test.reason)
		}
		if waiting := test.status == execution.GapUnavailable; waiting && (len(fixture.asked) != 0 || got.PieceSources != nil) {
			t.Errorf("%s: read %d source markers, marked %+v, want nothing read and no mark while it waits", name,
				len(fixture.asked), got.PieceSources)
		}
		if !reflect.DeepEqual(fixture.observed, test.heard) || !reflect.DeepEqual(fixture.unsettledHeard, test.unsettled) {
			t.Errorf("%s: heard %v and unsettled %v, want %v and %v", name, fixture.observed, fixture.unsettledHeard, test.heard,
				test.unsettled)
		}
		if !reflect.DeepEqual(fixture.progressAsked, []execution.QueryGroupIdentity{"qg-2-1"}) {
			t.Errorf("%s: read the Progress of %v, want the group the piece was cut from this cutover alone", name, fixture.progressAsked)
		}
	}
}
