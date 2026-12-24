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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// sourcedRecord is one piece's no-data memory record.
type sourcedRecord struct {
	revision  uint64
	epoch     execution.StateApplyEpoch
	present   int64
	exhausted int64
	groups    []execution.NoDataGroupMemory
}

// sourcedNoData is the no-data memories of a piece and its sources, by piece, read as the store reads them; the
// pieces whose header was read without renewal, in order; failSources fails every such read.
type sourcedNoData struct {
	*horizonNoDataStore
	records     map[execution.ShardRef]sourcedRecord
	unrenewed   []execution.ShardRef
	failSources bool
	// unreadable reads every source's record as one this build cannot read; closes is the strategy's manual closes,
	// read with every record.
	unreadable bool
	closes     map[string]int64
}

func (store *sourcedNoData) LoadNoData(_ context.Context, request execution.NoDataLoadRequest) (execution.NoDataLoadResult, error) {
	result := execution.NoDataLoadResult{Items: make([]execution.NoDataMemorySnapshot, len(request.Items))}
	for index, item := range request.Items {
		record, held := store.records[item.Identity.Shard]
		snapshot := execution.NoDataMemorySnapshot{Identity: item.Identity, Status: execution.NoDataMemoryMissing,
			Representation: execution.NoDataRepresentationNone}
		if held {
			written := item.ApplyVersion
			written.StateApplyEpoch, written.EvaluationTime, written.SlotDigest = record.epoch, written.EvaluationTime-60, "older"
			snapshot = execution.NoDataMemorySnapshot{Identity: item.Identity, Status: execution.NoDataMemoryFound,
				MarkerRevision: record.revision, SchemaVersion: execution.NoDataMemorySchemaV3, PersistedApplyVersion: written,
				PersistedMutationDigest: "digest", LastScheduleRevision: item.ScheduleRevision, RosterVersion: "HISTORY/1",
				Representation: execution.NoDataRepresentationPerGroup, PresentAsOf: record.present,
				TrackingExhaustedAt: record.exhausted, Groups: record.groups, ManualCloses: store.closes}
			if store.unreadable && item.WithoutRenewal {
				snapshot = execution.NoDataMemorySnapshot{Identity: item.Identity, Status: execution.NoDataMemoryUnreadable,
					Representation: execution.NoDataRepresentationNone,
					ReasonCode:     execution.ReasonCode(contract.ReasonStateSchemaUnsupported)}
			}
		}
		result.Items[index] = snapshot
	}
	return result, nil
}

func (store *sourcedNoData) ReadNoDataHeaders(ctx context.Context, request execution.NoDataLoadRequest) (execution.NoDataLoadResult, error) {
	for _, item := range request.Items {
		if item.WithoutRenewal {
			store.unrenewed = append(store.unrenewed, item.Identity.Shard)
			if store.failSources {
				return execution.NoDataLoadResult{}, errors.New("unreachable")
			}
		}
	}
	return LoadedRoster(store.LoadNoData).Headers(ctx, request)
}

func (store *sourcedNoData) RecheckNoDataHeader(ctx context.Context, identity execution.PlanNoDataIdentity) (execution.NoDataMemorySnapshot, error) {
	return LoadedRoster(store.LoadNoData).Recheck(ctx, identity)
}

func (store *sourcedNoData) ScanNoDataGroups(ctx context.Context, request execution.NoDataScanRequest) (execution.NoDataScanPage, error) {
	return LoadedRoster(store.LoadNoData).Scan(ctx, request)
}

func (store *sourcedNoData) ReadNoDataGroups(ctx context.Context, request execution.NoDataGroupsRequest) (execution.NoDataGroupsResult, error) {
	return LoadedRoster(store.LoadNoData).Read(ctx, request)
}

// sourceGroupProgress is the groups' Progress: each at its next Slot, none where not named.
type sourceGroupProgress struct {
	execution.ProgressStore
	next map[execution.QueryGroupIdentity]execution.EvaluationTime
}

func (progress *sourceGroupProgress) LoadProgress(_ context.Context, identity execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	at, held := progress.next[identity.QueryGroup]
	if !held {
		return execution.ProgressLoadResult{}, nil
	}
	return execution.ProgressLoadResult{Progress: &execution.ScheduleProgress{NextSlot: at}}, nil
}

const (
	pieceGroupG = "bk_target_cloud_id=0,bk_target_ip=192.0.2.30," + contract.NoDataDimensionTag + "=true"
	pieceGroupH = "bk_target_cloud_id=0,bk_target_ip=192.0.2.31," + contract.NoDataDimensionTag + "=true"
	piecesSince = execution.StateApplyEpoch(5)
)

// inheritingPiece is a stream whose Slot has piece 1 of four due, its sources named by levels, over memory; its
// process has settled the piece's holding already, so only a take-up makes its round relist. Heard is every take-up
// the Slot hears.
func inheritingPiece(t *testing.T, memory *sourcedNoData, levels ...[]execution.ShardSource) (*streamedExecution, execution.DuePlan, *[]string, int64) {
	t.Helper()
	due := noDataWiredPlan(t)
	due.Shard = execution.SeriesHashShard(1, 4)
	due.ShardSources = &execution.ShardSourceLevels{Levels: levels, Since: piecesSince, From: 1}
	if memory.horizonNoDataStore == nil {
		memory.horizonNoDataStore = &horizonNoDataStore{}
	}
	stream := noDataWiredStream(t, due, memory)
	stream.coordinator.ports.Progress = &sourceGroupProgress{}
	stream.coordinator.ports.CrossPieces = &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}
	heard := &[]string{}
	stream.coordinator.ports.ObservePieceInherited = func(kind, result string) { *heard = append(*heard, kind+"/"+result) }
	stream.coordinator.crossRelists.landed(crossPieceOf(due), "", stream.request.OwnerFence)
	if memory.records == nil {
		memory.records = map[execution.ShardRef]sourcedRecord{}
	}
	return stream, due, heard, int64(stream.header.Contract.Slot.EvaluationTime)
}

func pieceRound(t *testing.T, stream *streamedExecution, due execution.DuePlan, seen ...string) noDataRound {
	t.Helper()
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	var series []map[string]string
	for _, ip := range seen {
		series = append(series, map[string]string{"bk_target_ip": ip, "bk_target_cloud_id": "0"})
	}
	decided, err := stream.noDataRoundFor(due, series, execution.CompletenessFull)
	if err != nil {
		t.Fatal(err)
	}
	if decided.cross == nil {
		t.Fatalf("%q: no cross-piece round", decided.outcome)
	}
	return decided
}

func setOf(t *testing.T, mutation *execution.PlanNoDataMutation) map[string]execution.NoDataGroupAbsence {
	t.Helper()
	if mutation == nil {
		t.Fatal("the round wrote no memory")
	}
	set := map[string]execution.NoDataGroupAbsence{}
	for _, group := range mutation.Set {
		absence := execution.NoDataGroupAbsence{}
		if group.Absent != nil {
			absence = *group.Absent
		}
		set[group.GroupKey] = absence
	}
	return set
}

var unsplitSource = []execution.ShardSource{{QueryGroup: "source-group"}}

// A piece cut from an unsplit Plan starts from that Plan's no-data memory, read without renewing it: a group absent
// there is listed by the piece's first round with the time it was last seen there, and kept as absent since then -
// the absence goes on where it started; a group present there and seen by the piece is said returned (016 B9 6.1,
// item 3).
func TestAPieceStartsFromItsSourcesNoDataMemoryUnrenewed(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, heard, e := inheritingPiece(t, memory, unsplitSource)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60, groups: []execution.NoDataGroupMemory{
		{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}, {GroupKey: pieceGroupH, LastSeen: e - 60}}}
	decided := pieceRound(t, stream, due, "192.0.2.31")
	if lastSeen, put := decided.cross.Put[pieceGroupG]; !put || lastSeen != e-240 {
		t.Fatalf("put %v, want g listed with the time it was last seen at, %d", decided.cross.Put, e-240)
	}
	if _, back := decided.cross.Returned[pieceGroupH]; !back {
		t.Fatalf("returned %v, want h, seen in the inheriting round", decided.cross.Returned)
	}
	if got := setOf(t, decided.mutation)[pieceGroupG]; got.FirstAbsent != e-180 || got.LastSeen != e-240 {
		t.Fatalf("g written %+v, want absent since %d, last seen at %d", got, e-180, e-240)
	}
	if decided.mutation.DerivedFrom != execution.NoDataRepresentationNone {
		t.Fatalf("a piece with no record of its own wrote derived from %q, want from none", decided.mutation.DerivedFrom)
	}
	if !reflect.DeepEqual(memory.unrenewed, []execution.ShardRef{{}}) || !reflect.DeepEqual(*heard, []string{"no_data/inherited"}) {
		t.Fatalf("read unrenewed %v, heard %v; want the unsplit Plan's read once, taken up", memory.unrenewed, *heard)
	}
}

// A piece whose own memory was written since its sources were named reads none of them; nor does one its group
// consumed them for (016 B9 6.1, item 3).
func TestAPieceWithANewerMemoryOrConsumedSourcesReadsNoneOfThem(t *testing.T) {
	for name, consumed := range map[string]bool{"own newer": false, "consumed": true} {
		memory := &sourcedNoData{}
		stream, due, _, e := inheritingPiece(t, memory, unsplitSource)
		memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60,
			groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
		if consumed {
			stream.request.SourcesConsumed = &execution.PlansConsumed{Plans: []execution.PlanSourcesFrom{{Plan: due.Key(), From: 1}}}
		} else {
			memory.records[due.Shard] = sourcedRecord{revision: 1, epoch: piecesSince, present: e - 60}
		}
		decided := pieceRound(t, stream, due)
		if len(memory.unrenewed) != 0 || len(decided.cross.Put) != 0 {
			t.Errorf("%s: read sources %v, put %v; want none read, nothing listed", name, memory.unrenewed, decided.cross.Put)
		}
	}
}

// A piece reads up a level only past a source that never judged a round - no record - and stops at one that did, its
// record emptied to no group all the same: the level above is older, and its absences long settled (016 B9 6.1,
// item 3).
func TestAPieceReadsUpALevelOnlyPastASourceThatHoldsNoRecord(t *testing.T) {
	half := execution.SeriesHashShard(1, 2)
	levels := [][]execution.ShardSource{{{QueryGroup: "half-group", Shard: &half}}, unsplitSource}
	for name, test := range map[string]struct {
		ran    bool
		listed bool
		read   []execution.ShardRef
	}{
		"never ran":    {listed: true, read: []execution.ShardRef{half, {}}},
		"ran, emptied": {ran: true, read: []execution.ShardRef{half}},
	} {
		memory := &sourcedNoData{}
		stream, due, _, e := inheritingPiece(t, memory, levels...)
		memory.records[execution.ShardRef{}] = sourcedRecord{revision: 9, epoch: 1, present: e - 600,
			groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 660, FirstAbsent: e - 600}}}
		if test.ran {
			memory.records[half] = sourcedRecord{revision: 2, epoch: 3, present: e - 60}
		}
		decided := pieceRound(t, stream, due)
		if _, listed := decided.cross.Put[pieceGroupG]; listed != test.listed || !reflect.DeepEqual(memory.unrenewed, test.read) {
			t.Errorf("%s: g listed %t, read %v; want %t, %v", name, listed, memory.unrenewed, test.listed, test.read)
		}
	}
}

// A piece over an older record of its own takes only that record's revision and version from it - what its write
// replaces the record whole at - and all else from its sources: their groups, their PresentAsOf and their
// TrackingExhaustedAt, never the older record's exhaustion, which the write would be refused or misjudged by (016 B9
// 6.1, item 3).
func TestAPieceOverItsOwnOlderRecordTakesOnlyItsRevisionFromIt(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, _, e := inheritingPiece(t, memory, unsplitSource)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 120,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	memory.records[due.Shard] = sourcedRecord{revision: 7, epoch: piecesSince - 1, present: e - 60, exhausted: e - 90}
	decided := pieceRound(t, stream, due)
	mutation := decided.mutation
	if mutation == nil || mutation.DerivedFrom != execution.NoDataRepresentationSources || mutation.ExpectedMarkerRevision != 7 {
		t.Fatalf("wrote %+v; want a statement from the sources replacing revision 7", mutation)
	}
	if mutation.TrackingExhaustedAt != 0 || mutation.PresentAsOf != e-120 {
		t.Fatalf("wrote exhausted at %d, present as of %d; want the sources' 0 and %d, not the older record's", mutation.TrackingExhaustedAt, mutation.PresentAsOf, e-120)
	}
	if got := setOf(t, mutation); len(got) != 1 || got[pieceGroupG].FirstAbsent != e-180 {
		t.Fatalf("wrote %v, want only g, the sources' group, absent since %d", got, e-180)
	}
}

// A piece whose sources cannot be read once the wait for them has ended starts from its own memory - none - and the
// Slot goes on, the read heard (016 B9 6.1, item 3). The fixture's schedule has no deadline, so the wait is over.
func TestAPieceWhoseSourcesCannotBeReadStartsFromItsOwn(t *testing.T) {
	memory := &sourcedNoData{failSources: true}
	stream, due, heard, e := inheritingPiece(t, memory, unsplitSource)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	decided := pieceRound(t, stream, due)
	if len(decided.cross.Put) != 0 || !reflect.DeepEqual(*heard, []string{"no_data/source_unread"}) {
		t.Fatalf("put %v, heard %v; want nothing listed and the read heard unread", decided.cross.Put, *heard)
	}
}

// A piece whose sources have not settled past the cutover holds its round by its gap marker, as the gap markers'
// take-up holds one, and reads no source yet: the Slot is retried by that name (016 B9 6.1, items 3 and 4).
func TestAPieceWhoseSourcesHaveNotSettledHoldsItsRound(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, _, e := inheritingPiece(t, memory, unsplitSource)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	due.ShardSources.From = execution.EvaluationTime(e)
	stream.header.DuePlans[0].ScheduleSpec = execution.ScheduleSpec{EvaluationIntervalSeconds: execution.RealtimePeriodSeconds,
		Timezone: "UTC", CompletionDeadlineOffsetSeconds: execution.RealtimeCompletionDeadlineOffsetSeconds}
	stream.coordinator.ports.Progress = &sourceGroupProgress{next: map[execution.QueryGroupIdentity]execution.EvaluationTime{
		"source-group": execution.EvaluationTime(e - 120)}}
	stream.coordinator.ports.Now = func() time.Time { return time.Unix(e, 0) }
	stream.gaps = execution.GapLoadResult{Items: []execution.GapGuardSnapshot{{Identity: due.GapIdentity(), Status: execution.GapMissing}}}
	stream.gapItems = []execution.PlanGapLoadItem{{Identity: due.GapIdentity()}}
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	marker, _ := stream.gaps.Find(due.GapIdentity())
	if marker.Status != execution.GapUnavailable || marker.ReasonCode != execution.ReasonCode(contract.ReasonPieceSourceUnsettled) ||
		len(memory.unrenewed) != 0 {
		t.Fatalf("marker %+v, sources read %v; want the round held unsettled and no source read", marker, memory.unrenewed)
	}
}

// heldPiece is inheritingPiece with the Slot at the cutover, before the deadline its sources are waited to, and its
// gap marker read.
func heldPiece(t *testing.T, memory *sourcedNoData, levels ...[]execution.ShardSource) (*streamedExecution, execution.DuePlan, *[]string, int64) {
	t.Helper()
	if len(levels) == 0 {
		levels = [][]execution.ShardSource{unsplitSource}
	}
	stream, due, heard, e := inheritingPiece(t, memory, levels...)
	due.ShardSources.From = execution.EvaluationTime(e)
	stream.header.DuePlans[0].ScheduleSpec = execution.ScheduleSpec{EvaluationIntervalSeconds: execution.RealtimePeriodSeconds,
		Timezone: "UTC", CompletionDeadlineOffsetSeconds: execution.RealtimeCompletionDeadlineOffsetSeconds}
	stream.coordinator.ports.Now = func() time.Time { return time.Unix(e, 0) }
	stream.gaps = execution.GapLoadResult{Items: []execution.GapGuardSnapshot{{Identity: due.GapIdentity(), Status: execution.GapMissing}}}
	stream.gapItems = []execution.PlanGapLoadItem{{Identity: due.GapIdentity()}}
	return stream, due, heard, e
}

// A piece whose sources' read failed waits for them as it waits for a source not settled - its round held, retried -
// and takes them up the round they read: starting from nothing would forget for good the groups absent there and not
// yet taken over (016 B9 6.1, item 3).
func TestAPieceWaitsOutASourceReadThatFailedAndTakesItUpNext(t *testing.T) {
	memory := &sourcedNoData{failSources: true}
	stream, due, heard, e := heldPiece(t, memory)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if marker, _ := stream.gaps.Find(due.GapIdentity()); marker.Status != execution.GapUnavailable || len(*heard) != 0 {
		t.Fatalf("the read failed: marker %+v, heard %v; want the round held and nothing taken up yet", marker, *heard)
	}
	memory.failSources = false
	next, due, _, _ := heldPiece(t, memory)
	if decided := pieceRound(t, next, due); decided.cross.Put[pieceGroupG] != e-240 {
		t.Fatalf("the round after: put %v, want g taken up and listed", decided.cross.Put)
	}
}

// A piece whose source holds a record this build cannot read starts from nothing at once: waiting would not make it
// readable. It is heard apart from a read that failed (016 B9 6.1, item 3).
func TestAPieceWhoseSourceCannotBeDecodedStartsFromNothingAtOnce(t *testing.T) {
	memory := &sourcedNoData{unreadable: true}
	stream, due, heard, e := heldPiece(t, memory)
	memory.records[execution.ShardRef{}] = sourcedRecord{revision: 4, epoch: 3, present: e - 60,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	decided := pieceRound(t, stream, due)
	marker, _ := stream.gaps.Find(due.GapIdentity())
	if len(decided.cross.Put) != 0 || marker.Status == execution.GapUnavailable || !reflect.DeepEqual(*heard, []string{"no_data/source_unreadable"}) {
		t.Fatalf("put %v, marker %+v, heard %v; want nothing taken up, the round not held, heard unreadable", decided.cross.Put, marker, *heard)
	}
}

// A piece whose sources are several, or none hold a record, starts from nothing over an older record of its own: the
// write replaces that record, its absences long settled, and the strategy's manual closes stand as read (016 B9 6.1,
// item 3).
func TestAPieceOverItsOwnOlderRecordStartsFromNothingWhereNoOneSourceHoldsIt(t *testing.T) {
	low, high := execution.SeriesHashShard(1, 8), execution.SeriesHashShard(5, 8)
	for name, sources := range map[string][]execution.ShardSource{
		"several sources": {{QueryGroup: "low-group", Shard: &low}, {QueryGroup: "high-group", Shard: &high}},
		"none holds one":  {{QueryGroup: "low-group", Shard: &low}},
	} {
		memory := &sourcedNoData{closes: map[string]int64{pieceGroupH: 1_000}}
		stream, due, heard, e := inheritingPiece(t, memory, sources)
		if len(sources) == 2 {
			for _, shard := range []execution.ShardRef{low, high} {
				memory.records[shard] = sourcedRecord{revision: 2, epoch: 3, present: e - 60,
					groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupH, LastSeen: e - 240, FirstAbsent: e - 180}}}
			}
		}
		memory.records[due.Shard] = sourcedRecord{revision: 7, epoch: piecesSince - 1, present: e - 600,
			groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 660, FirstAbsent: e - 600}}}
		decided := pieceRound(t, stream, due)
		mutation := decided.mutation
		if mutation == nil || mutation.DerivedFrom != execution.NoDataRepresentationSources || mutation.ExpectedMarkerRevision != 7 ||
			len(setOf(t, mutation)) != 0 {
			t.Errorf("%s: wrote %+v; want the older record at 7 replaced by nothing", name, mutation)
			continue
		}
		if snapshot, _ := stream.noData.Find(due.NoDataIdentity()); !reflect.DeepEqual(snapshot.ManualCloses, memory.closes) {
			t.Errorf("%s: the round's manual closes %v, want the strategy's %v", name, snapshot.ManualCloses, memory.closes)
		}
		if want := map[bool]string{true: "no_data/source_unread", false: "no_data/source_empty"}[len(sources) == 2]; !reflect.DeepEqual(*heard, []string{want}) {
			t.Errorf("%s: heard %v, want %s", name, *heard, want)
		}
	}
}

// fakeMerger merges as a store would be asked to: it keeps each request, answers result, and where that is MERGED
// puts merged where the merge identity's record lives; it keeps what it is asked to clear, and clears it.
type fakeMerger struct {
	memory   *sourcedNoData
	result   execution.NoDataMergeResult
	merged   sourcedRecord
	requests []execution.NoDataMergeRequest
	cleared  []execution.PlanNoDataIdentity
}

func (merger *fakeMerger) MergeNoDataSources(_ context.Context, request execution.NoDataMergeRequest) (execution.NoDataMergeResult, error) {
	merger.requests = append(merger.requests, request)
	if merger.result.Status == execution.NoDataMerged {
		merger.memory.records[request.Target.Shard] = merger.merged
	}
	return merger.result, nil
}

func (merger *fakeMerger) ClearNoDataMerge(_ context.Context, identity execution.PlanNoDataIdentity) error {
	merger.cleared = append(merger.cleared, identity)
	delete(merger.memory.records, identity.Shard)
	return nil
}

// judgedCrossPieces is a split's store whose taken-over groups are judged.
type judgedCrossPieces struct {
	*orderedCrossPieces
	judged map[string]execution.CrossPieceJudgedGroup
}

func (store *judgedCrossPieces) ReadCrossPieceJudged(context.Context, execution.CrossPieceJudgedIdentity, []execution.StateRetentionRequirement,
) (map[string]execution.CrossPieceJudgedGroup, error) {
	return store.judged, nil
}

var (
	joinLow    = execution.SeriesHashShard(1, 8)
	joinHigh   = execution.SeriesHashShard(5, 8)
	joinLevels = []execution.ShardSource{{QueryGroup: "low-group", Shard: &joinLow}, {QueryGroup: "high-group", Shard: &joinHigh}}
)

// joinedSources writes both sources' records, a group absent in one, and has merger answer with what they merge to.
func joinedSources(memory *sourcedNoData, merger *fakeMerger, e int64, result execution.NoDataMergeResult) {
	memory.records[joinLow] = sourcedRecord{revision: 2, epoch: 3, present: e - 60,
		groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}}}
	memory.records[joinHigh] = sourcedRecord{revision: 3, epoch: 3, present: e - 60, groups: []execution.NoDataGroupMemory{{GroupKey: pieceGroupH, LastSeen: e - 60}}}
	merger.result = result
	merger.merged = sourcedRecord{revision: 1, epoch: 3, present: e - 60, groups: []execution.NoDataGroupMemory{
		{GroupKey: pieceGroupG, LastSeen: e - 240, FirstAbsent: e - 180}, {GroupKey: pieceGroupH, LastSeen: e - 60}}}
}

// A piece joined from several sources starts from their merge: it asks once, by its merge identity, a fresh marker
// each time, under its Plan's bound and with no taken-over groups - its own split judges those - and its round takes
// the merged record up as one source's, read without renewal; the round done, the record is cleared (016 B9 6.1,
// item 3, point 14).
func TestAPieceJoinedFromSeveralSourcesStartsFromTheirMerge(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, heard, e := inheritingPiece(t, memory, joinLevels)
	merger := &fakeMerger{memory: memory}
	stream.coordinator.ports.NoDataMerges = merger
	joinedSources(memory, merger, e, execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2})
	decided := pieceRound(t, stream, due)
	target := due.NoDataIdentity()
	target.Shard = execution.MergeShardOf(due.Shard)
	if len(merger.requests) != 1 {
		t.Fatalf("asked %d merges, want one", len(merger.requests))
	}
	request := merger.requests[0]
	if request.Target != target || len(request.Sources) != 2 || request.Judged != nil || len(request.Marker) == 0 || request.Merge == nil ||
		request.Limit != int(due.CompiledPlan.NoData().MaxGroups) {
		t.Fatalf("asked %+v; want the merge identity, both sources, no taken-over groups, a marker, the rule and the Plan's bound", request)
	}
	if decided.cross.Put[pieceGroupG] != e-240 || !reflect.DeepEqual(*heard, []string{"no_data/merged"}) {
		t.Fatalf("put %v, heard %v; want g taken up from the merge and listed, heard merged", decided.cross.Put, *heard)
	}
	if !reflect.DeepEqual(merger.cleared, []execution.PlanNoDataIdentity{target}) || memory.unrenewed[len(memory.unrenewed)-1] != target.Shard {
		t.Fatalf("cleared %v, read unrenewed %v; want the merged record read without renewal and cleared", merger.cleared, memory.unrenewed)
	}
	next, nextDue, _, _ := inheritingPiece(t, memory, joinLevels)
	next.coordinator.ports.NoDataMerges = merger
	_ = pieceRound(t, next, nextDue)
	if len(merger.requests) != 2 || string(merger.requests[1].Marker) == string(request.Marker) {
		t.Fatalf("a second merge's marker %q, the first's %q; want each its own", merger.requests[len(merger.requests)-1].Marker, request.Marker)
	}
}

// An unsplit Plan joined back from a split's pieces merges them with piece 0's taken-over groups, the start of an
// absence across pieces (016 B9 6.1, item 3, point 14).
func TestAnUnsplitPlanJoinedBackMergesWithPieceZerosTakeOvers(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, _, e := inheritingPiece(t, memory, joinLevels)
	due.Shard = execution.ShardRef{}
	stream.header.DuePlans[0].Shard = due.Shard
	merger := &fakeMerger{memory: memory}
	stream.coordinator.ports.NoDataMerges = merger
	judged := map[string]execution.CrossPieceJudgedGroup{pieceGroupG: {FirstAbsent: e - 180, LastSeen: e - 240}}
	stream.coordinator.ports.CrossPieces = &judgedCrossPieces{orderedCrossPieces: &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}, judged: judged}
	joinedSources(memory, merger, e, execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2})
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	decided, err := stream.noDataRoundFor(due, nil, execution.CompletenessFull)
	if err != nil {
		t.Fatal(err)
	}
	if len(merger.requests) != 1 || !reflect.DeepEqual(merger.requests[0].Judged, judged) {
		t.Fatalf("asked %+v; want one merge with piece 0's taken-over groups", merger.requests)
	}
	if got := setOf(t, decided.mutation)[pieceGroupG]; got.FirstAbsent != e-180 {
		t.Fatalf("g written %+v, want absent since %d, from the merge", got, e-180)
	}
}

// A merge that did not come through - lost to another, or the store not answering - is waited for as a read that
// failed, and past the wait the piece starts from nothing; one that met a group this build cannot read starts it from
// nothing at once; one that dropped groups past the bound is heard so (016 B9 6.1, item 3, point 14).
func TestAPiecesMergeThatDidNotComeThroughIsWaitedForOrStartsFromNothing(t *testing.T) {
	for name, test := range map[string]struct {
		result execution.NoDataMergeResult
		held   bool
		waited bool
		heard  []string
	}{
		"lost, in the wait":   {result: execution.NoDataMergeResult{Status: execution.NoDataMergeLost}, held: true},
		"lost, past the wait": {result: execution.NoDataMergeResult{Status: execution.NoDataMergeLost}, waited: true, heard: []string{"no_data/source_unread"}},
		"unreadable":          {result: execution.NoDataMergeResult{Status: execution.NoDataMergeUnreadable}, heard: []string{"no_data/source_unreadable"}},
		"truncated": {result: execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2, Dropped: 3},
			heard: []string{"no_data/truncated_over_limit", "no_data/merged"}},
	} {
		memory := &sourcedNoData{}
		var stream *streamedExecution
		var due execution.DuePlan
		var heard *[]string
		var e int64
		if test.waited {
			stream, due, heard, e = inheritingPiece(t, memory, joinLevels)
		} else {
			stream, due, heard, e = heldPiece(t, memory, joinLevels)
		}
		merger := &fakeMerger{memory: memory}
		stream.coordinator.ports.NoDataMerges = merger
		joinedSources(memory, merger, e, test.result)
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		marker, _ := stream.gaps.Find(due.GapIdentity())
		if held := marker.Status == execution.GapUnavailable; held != test.held || (len(*heard) != 0 || len(test.heard) != 0) && !reflect.DeepEqual(*heard, test.heard) {
			t.Errorf("%s: held %t, heard %v; want held %t, heard %v", name, held, *heard, test.held, test.heard)
		}
	}
}

// A Plan joined back unsplit merges even one piece's record: the merge brings in piece 0's taken-over groups, where
// each absence across pieces began (016 B9 section 6.1, item 3, point 4).
func TestAPlanJoinedBackFromOnePieceHoldingARecordStillMerges(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, _, e := inheritingPiece(t, memory, joinLevels)
	due.Shard = execution.ShardRef{}
	stream.header.DuePlans[0].Shard = due.Shard
	merger := &fakeMerger{memory: memory}
	stream.coordinator.ports.NoDataMerges = merger
	judged := map[string]execution.CrossPieceJudgedGroup{pieceGroupG: {FirstAbsent: e - 180, LastSeen: e - 240}}
	stream.coordinator.ports.CrossPieces = &judgedCrossPieces{orderedCrossPieces: &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}, judged: judged}
	joinedSources(memory, merger, e, execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2})
	delete(memory.records, joinHigh)
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(merger.requests) != 1 || len(merger.requests[0].Sources) != 1 || !reflect.DeepEqual(merger.requests[0].Judged, judged) {
		t.Fatalf("asked %+v; want one merge of the one piece's record with piece 0's taken-over groups", merger.requests)
	}
}

// A round that took its sources' no-data memory up hands its apply that it did, so its sources count consumed only
// once that memory is written (016 B9 section 6.1, item 3, point 8).
func TestARoundHandsItsApplyThePlansThatTookMemoryUp(t *testing.T) {
	memory := &sourcedNoData{}
	stream, due, _, e := inheritingPiece(t, memory, joinLevels)
	merger := &fakeMerger{memory: memory}
	stream.coordinator.ports.NoDataMerges = merger
	joinedSources(memory, merger, e, execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2})
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rounds := stream.crossPieceRounds(); rounds == nil || !rounds.inherited[due.Identity] {
		t.Fatalf("handed %+v; want the Plan named as having taken memory up", rounds)
	}
}

// A piece of a split whose one source holding a record is a piece takes it up as it is, with no merge: piece 0 of its
// own split judges the absences across pieces (016 B9 section 6.1, item 3, point 4).
func TestAPieceFromOnePieceHoldingARecordTakesItUpWithoutAMerge(t *testing.T) {
	memory := &sourcedNoData{}
	stream, _, heard, e := inheritingPiece(t, memory, joinLevels)
	merger := &fakeMerger{memory: memory}
	stream.coordinator.ports.NoDataMerges = merger
	joinedSources(memory, merger, e, execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: 2})
	delete(memory.records, joinHigh)
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(merger.requests) != 0 || !reflect.DeepEqual(*heard, []string{"no_data/inherited"}) {
		t.Fatalf("asked %d merges, heard %v; want the one record taken up as it is", len(merger.requests), *heard)
	}
}
