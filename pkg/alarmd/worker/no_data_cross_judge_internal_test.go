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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// splitStore keeps every piece's records and hashes, and piece 0's taken-over groups and watermark, as the store
// does, by piece index; a read of failRead's hash fails.
type splitStore struct {
	records   map[int]execution.CrossPieceRecordRead
	hashes    map[int]map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime
	judged    map[string]execution.CrossPieceJudgedGroup
	confirmed execution.CrossPieceConfirmation
	failRead  execution.CrossPieceGroupSet
	rosters   map[int]execution.CrossPieceRosterRead
}

func (store *splitStore) WriteCrossPieceRoster(context.Context, execution.CrossPieceIdentity, execution.EvaluationTime,
	execution.CrossPieceRoster,
) error {
	return nil
}

func (store *splitStore) ReadCrossPieceRosters(_ context.Context, pieces []execution.CrossPieceIdentity, _ execution.EvaluationTime,
) ([]execution.CrossPieceRosterRead, error) {
	reads := make([]execution.CrossPieceRosterRead, len(pieces))
	for index, piece := range pieces {
		read, kept := store.rosters[piece.Shard.Index]
		if !kept {
			read.Status = execution.CrossPieceRecordMissing
		}
		reads[index] = read
	}
	return reads, nil
}

func (store *splitStore) WriteCrossPieceRecord(context.Context, execution.CrossPieceIdentity, execution.EvaluationTime,
	execution.CrossPieceRecord,
) error {
	return nil
}

func (store *splitStore) ReadCrossPieceRecords(_ context.Context, pieces []execution.CrossPieceIdentity, _ execution.EvaluationTime,
) ([]execution.CrossPieceRecordRead, error) {
	reads := make([]execution.CrossPieceRecordRead, len(pieces))
	for index, piece := range pieces {
		read, kept := store.records[piece.Shard.Index]
		if !kept {
			read.Status = execution.CrossPieceRecordMissing
		}
		reads[index] = read
	}
	return reads, nil
}

func (store *splitStore) ApplyCrossPieceGroups(context.Context, execution.CrossPieceIdentity, execution.CrossPieceGroupSet,
	map[string]execution.EvaluationTime, []string,
) error {
	return nil
}

func (store *splitStore) ReadCrossPieceGroups(_ context.Context, piece execution.CrossPieceIdentity, set execution.CrossPieceGroupSet,
) (map[string]execution.EvaluationTime, error) {
	if set == store.failRead {
		return nil, errors.New("unreachable")
	}
	return store.hashes[piece.Shard.Index][set], nil
}

func (store *splitStore) ApplyCrossPieceReturned(context.Context, execution.CrossPieceIdentity,
	map[string]execution.CrossPieceReturn, []string,
) error {
	return nil
}

func (store *splitStore) ReadCrossPieceReturned(_ context.Context, piece execution.CrossPieceIdentity,
) (map[string]execution.CrossPieceReturn, error) {
	if store.failRead == execution.CrossPieceReturned {
		return nil, errors.New("unreachable")
	}
	returned := map[string]execution.CrossPieceReturn{}
	for group, at := range store.hashes[piece.Shard.Index][execution.CrossPieceReturned] {
		returned[group] = execution.CrossPieceReturn{At: at}
	}
	return returned, nil
}

func (store *splitStore) WriteCrossPieceConfirmation(_ context.Context, _ execution.CrossPieceIdentity,
	confirmation execution.CrossPieceConfirmation,
) error {
	store.confirmed = confirmation
	return nil
}

func (store *splitStore) ReadCrossPieceConfirmations(_ context.Context, pieces []execution.CrossPieceIdentity,
) ([]execution.CrossPieceConfirmationRead, error) {
	reads := make([]execution.CrossPieceConfirmationRead, len(pieces))
	for index := range reads {
		reads[index] = execution.CrossPieceConfirmationRead{Status: execution.CrossPieceRecordFound, Confirmation: store.confirmed}
	}
	return reads, nil
}

func (store *splitStore) ApplyCrossPieceJudged(_ context.Context, _ execution.CrossPieceJudgedIdentity,
	_ execution.GenerationRetention, put map[string]execution.CrossPieceJudgedGroup, drop []string,
) error {
	if store.judged == nil {
		store.judged = map[string]execution.CrossPieceJudgedGroup{}
	}
	for group, judged := range put {
		store.judged[group] = judged
	}
	for _, group := range drop {
		delete(store.judged, group)
	}
	return nil
}

func (store *splitStore) ClearCrossPieceSplit(context.Context, execution.CrossPieceJudgedIdentity, []execution.CrossPieceIdentity) error {
	return nil
}

func (store *splitStore) ReadCrossPieceJudged(context.Context, execution.CrossPieceJudgedIdentity, []execution.StateRetentionRequirement,
) (map[string]execution.CrossPieceJudgedGroup, error) {
	held := make(map[string]execution.CrossPieceJudgedGroup, len(store.judged))
	for group, judged := range store.judged {
		held[group] = judged
	}
	return held, nil
}

// piecesMemory is every piece's no-data memory by piece index; a piece absent from it has none.
type piecesMemory struct {
	*horizonNoDataStore
	memory  map[int][]execution.NoDataGroupMemory
	present int64
	// closes are the strategy's manual closes, on every piece's memory as the load reads them.
	closes map[string]int64
}

func (store *piecesMemory) LoadNoData(_ context.Context, request execution.NoDataLoadRequest) (execution.NoDataLoadResult, error) {
	result := execution.NoDataLoadResult{Items: make([]execution.NoDataMemorySnapshot, len(request.Items))}
	for index, item := range request.Items {
		groups, held := store.memory[item.Identity.Shard.Index]
		snapshot := execution.NoDataMemorySnapshot{Identity: item.Identity, Status: execution.NoDataMemoryMissing,
			Representation: execution.NoDataRepresentationNone}
		if held {
			snapshot = execution.NoDataMemorySnapshot{
				Identity: item.Identity, Status: execution.NoDataMemoryFound, MarkerRevision: 1,
				SchemaVersion: execution.NoDataMemorySchemaV3, PersistedApplyVersion: item.ApplyVersion,
				PersistedMutationDigest: "digest", LastScheduleRevision: item.ScheduleRevision,
				RosterVersion: "HISTORY/1", Representation: execution.NoDataRepresentationPerGroup,
				PresentAsOf: store.present, Groups: groups, ManualCloses: store.closes,
			}
		}
		result.Items[index] = snapshot
	}
	return result, nil
}

func (store *piecesMemory) ReadNoDataHeaders(ctx context.Context, request execution.NoDataLoadRequest) (execution.NoDataLoadResult, error) {
	return LoadedRoster(store.LoadNoData).Headers(ctx, request)
}

func (store *piecesMemory) ReadNoDataGroups(ctx context.Context, request execution.NoDataGroupsRequest) (execution.NoDataGroupsResult, error) {
	return LoadedRoster(store.LoadNoData).Read(ctx, request)
}

// pieceZeroOf is a stream whose Slot has piece 0 of a two-piece split due, over the split's store and its pieces'
// memories, and the judged period: one period behind the Slot.
func pieceZeroOf(t *testing.T, store *splitStore, memory map[int][]execution.NoDataGroupMemory,
) (*streamedExecution, execution.DuePlan, int64) {
	t.Helper()
	due := noDataWiredPlan(t)
	due.Shard = execution.SeriesHashShard(0, 2)
	stream := noDataWiredStream(t, due, &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, memory: memory})
	stream.coordinator.ports.CrossPieces = store
	return stream, due, int64(stream.header.Contract.Slot.EvaluationTime) - 60
}

// judgeOnce runs piece 0's judgement in its Slot, returning it and the series it said.
func judgeOnce(t *testing.T, stream *streamedExecution, due execution.DuePlan) (*crossPieceJudging, []completedSeries) {
	t.Helper()
	view, err := execution.PlanViewFor(due, execution.SeriesKindNoData)
	if err != nil {
		t.Fatal(err)
	}
	version, err := execution.BuildApplyVersion(stream.header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	var said []completedSeries
	judging, err := stream.judgeCrossPieces(context.Background(), due, view, version, func(entry completedSeries) error {
		said = append(said, entry)
		return nil
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if judging == nil {
		t.Fatal("piece 0 judged nothing of its split's period, not even that it is stuck")
	}
	return judging, said
}

const (
	crossGroupTwo   = "bk_target_cloud_id=0,bk_target_ip=192.0.2.2," + contract.NoDataDimensionTag + "=true"
	crossGroupThree = "bk_target_cloud_id=0,bk_target_ip=192.0.2.3," + contract.NoDataDimensionTag + "=true"
)

// Piece 0 judges its split one period behind its Slot (016 B9 section 6.2, item 3): a group piece 1 listed and no
// piece's memory has seen since is taken over, said absent in this Slot - its event's time the Slot's, its point's the
// judged period's (one period before it) - and the watermark moves to the period; both written after its record.
func TestPieceZeroJudgesItsSplitAPeriodBehindAndSaysItInItsSlot(t *testing.T) {
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}}
	stream, due, judged := pieceZeroOf(t, store, nil)
	// Piece 1 remembers two, last seen two periods before the one judged and listed since.
	stream.coordinator.ports.NoData = &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, present: judged,
		memory: map[int][]execution.NoDataGroupMemory{1: {{GroupKey: crossGroupTwo, LastSeen: judged - 120, FirstAbsent: judged - 60}}}}
	store.hashes = map[int]map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{
		1: {execution.CrossPieceCandidates: {crossGroupTwo: execution.EvaluationTime(judged - 120)}},
	}
	judging, said := judgeOnce(t, stream, due)
	if judging == nil || !judging.advanced || judging.confirmation != (execution.CrossPieceConfirmation{Confirmed: execution.EvaluationTime(judged)}) {
		t.Fatalf("judging %+v, want the watermark moved to %d", judging, judged)
	}
	// Absent since piece 1 first missed it, the period before the one judged (016 B9 section 6.1, item 3, point 6).
	if !reflect.DeepEqual(judging.put, map[string]execution.CrossPieceJudgedGroup{crossGroupTwo: {FirstAbsent: judged - 60, LastSeen: judged - 120}}) {
		t.Fatalf("taken over %+v, want two from %d, last seen %d", judging.put, judged-60, judged-120)
	}
	if len(said) != 1 {
		t.Fatalf("said %d series, want one", len(said))
	}
	input := said[0].inputs[0]
	records := input.Inputs[0].Dataset.Records()
	if input.Contract.Slot.EvaluationTime != stream.header.Contract.Slot.EvaluationTime || len(records) != 1 ||
		records[0].SourceTime != judged-60 {
		t.Fatalf("said at Slot %d, points %+v; want the Slot's time %d and the point at %d", input.Contract.Slot.EvaluationTime,
			records, stream.header.Contract.Slot.EvaluationTime, judged-60)
	}
}

// A period piece 0 cannot judge leaves the watermark where it stood, saying since which period, at which piece and
// why; a period after it stuck for the same keeps the period it stuck since (016 B9 section 6.2, item 4). A hash that
// does not read is stuck read_failed. Nothing is said or taken over.
func TestAPeriodPieceZeroCannotJudgeLeavesTheWatermarkSayingWhy(t *testing.T) {
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{0: {Status: execution.CrossPieceRecordFound}}}
	stream, due, judged := pieceZeroOf(t, store, nil)
	stream.crossConfirmed = map[execution.PlanIdentity]crossPieceConfirmed{due.Identity: {
		confirmation: execution.CrossPieceConfirmation{Confirmed: execution.EvaluationTime(judged - 300)}}}
	judging, said := judgeOnce(t, stream, due)
	want := execution.CrossPieceConfirmation{Confirmed: execution.EvaluationTime(judged - 300),
		StuckSince: execution.EvaluationTime(judged), StuckPiece: 1, StuckReason: nodata.CrossPieceStuckRecordMissing}
	if judging.confirmation != want || judging.advanced || len(judging.put) != 0 || len(said) != 0 {
		t.Fatalf("stuck: %+v, said %d; want %+v and nothing else", judging, len(said), want)
	}
	stream.crossConfirmed[due.Identity] = crossPieceConfirmed{confirmation: execution.CrossPieceConfirmation{
		Confirmed: execution.EvaluationTime(judged - 300), StuckSince: execution.EvaluationTime(judged - 60), StuckPiece: 1,
		StuckReason: nodata.CrossPieceStuckRecordMissing}}
	judging, _ = judgeOnce(t, stream, due)
	if judging.confirmation.StuckSince != execution.EvaluationTime(judged-60) {
		t.Fatalf("stuck again: since %d, want the period it stuck since, %d", judging.confirmation.StuckSince, judged-60)
	}
	store.records[1] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordFound}
	store.failRead = execution.CrossPieceReturned
	judging, _ = judgeOnce(t, stream, due)
	if judging.confirmation.StuckReason != nodata.CrossPieceStuckReadFailed || judging.advanced {
		t.Fatalf("a hash that did not read: %+v, want stuck read_failed", judging.confirmation)
	}
}

// Once a holding of piece 0 in a process, until it has moved a split's watermark, piece 0 reads every group it took
// over by name: one a piece saw again while no returned hash says so - it came back while another process held the
// split - is back. Once the watermark moved, the same group is not read again by name and is said absent; piece 0
// moved away and back, the next holding reads it by name again (016 B9 section 6.2, items 3 and 6).
func TestPieceZeroRechecksItsTakenOverGroupsOnceAHolding(t *testing.T) {
	records := map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}
	store := &splitStore{records: records}
	stream, due, judged := pieceZeroOf(t, store, nil)
	stream.coordinator.ports.NoData = &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, present: judged,
		memory: map[int][]execution.NoDataGroupMemory{1: {{GroupKey: crossGroupThree, LastSeen: judged - 60}}}}
	store.judged = map[string]execution.CrossPieceJudgedGroup{crossGroupThree: {FirstAbsent: judged - 240, LastSeen: judged - 300}}
	judging, said := judgeOnce(t, stream, due)
	if !reflect.DeepEqual(judging.drop, []string{crossGroupThree}) || len(said) != 1 {
		t.Fatalf("the first judgement of the process: dropped %v, said %d; want three back", judging.drop, len(said))
	}
	if err := stream.coordinator.writeCrossPieceJudgings(context.Background(), []crossPieceWrite{{judging: judging}}, stream.request.OwnerFence); err != nil {
		t.Fatal(err)
	}
	store.judged = map[string]execution.CrossPieceJudgedGroup{crossGroupThree: {FirstAbsent: judged - 240, LastSeen: judged - 300}}
	judging, said = judgeOnce(t, stream, due)
	if len(judging.drop) != 0 || len(said) != 1 {
		t.Fatalf("after the watermark moved: dropped %v, said %d; want three still absent, read by name no more", judging.drop, len(said))
	}
	stream.request.OwnerFence = execution.OwnerFence{QueryGroup: "query-group", OwnerID: "worker-1", OwnerEpoch: 2, LeaseToken: "lease-2"}
	store.judged = map[string]execution.CrossPieceJudgedGroup{crossGroupThree: {FirstAbsent: judged - 240, LastSeen: judged - 300}}
	judging, said = judgeOnce(t, stream, due)
	if !reflect.DeepEqual(judging.drop, []string{crossGroupThree}) || len(said) != 1 {
		t.Fatalf("under another holding: dropped %v, said %d; want three read by name again and back", judging.drop, len(said))
	}
}

// Only piece 0 judges the split, and it does so through its round, whatever its own round read; piece 1's round
// judges nothing of the split (016 B9 section 6.2, item 3).
func TestOnlyPieceZerosRoundJudgesTheSplit(t *testing.T) {
	for index, judges := range map[int]bool{0: true, 1: false} {
		store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
			0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
			1: {Status: execution.CrossPieceRecordFound},
		}}
		due := noDataWiredPlan(t)
		due.Shard = execution.SeriesHashShard(index, 2)
		stream := noDataWiredStream(t, due, &piecesMemory{horizonNoDataStore: &horizonNoDataStore{},
			memory: map[int][]execution.NoDataGroupMemory{0: nil, 1: nil}})
		stream.coordinator.ports.CrossPieces = store
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("piece %d: %v", index, err)
		}
		decided, err := stream.noDataRoundFor(due, nil, execution.CompletenessFull)
		if err != nil {
			t.Fatalf("piece %d: %v", index, err)
		}
		if judged := decided.judging != nil && decided.judging.advanced; judged != judges {
			t.Errorf("piece %d's round judged the split %t, want %t", index, judged, judges)
		}
	}
}

// targetedPieceZeroOf is pieceZeroOf for a Plan whose no-data roster is a host target, its own round having read the
// roster of keys at version.
func targetedPieceZeroOf(t *testing.T, store *splitStore) (*streamedExecution, execution.DuePlan, int64) {
	t.Helper()
	due := noDataWiredPlan(t)
	due.CompiledPlan = noDataPreflightPlanTargeted(t, contract.StrategyRefV2{TenantID: "tenant", StrategyID: "7", Revision: "strategy-v1"},
		&contract.NoDataConfigV1{Continuous: 1, Level: 2, AggDimension: []string{"bk_host_id"}}, nil,
		&contract.TargetPlanV1{SchemaVersion: 1, ModelID: "cw-Host", Rule: contract.TargetPlanRuleHostID,
			Identity: contract.TargetPlanIdentityV1{Dimensions: []string{"bk_host_id"}, HostIdentity: true}, StaticKeys: []string{"101"}})
	due.Shard = execution.SeriesHashShard(0, 2)
	stream := noDataWiredStream(t, due, &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, memory: map[int][]execution.NoDataGroupMemory{}})
	stream.coordinator.ports.CrossPieces = store
	return stream, due, int64(stream.header.Contract.Slot.EvaluationTime) - 60
}

// Piece 0 of a Plan whose roster is a target reads the groups no piece saw from the pieces' accounts, by the roster
// its own round holds, and takes them over (016 B9 section 6.2, item 5). A piece whose record of the period is there
// and whose account is not judges nothing: missing is no account of seeing none.
func TestPieceZeroReadsATargetRostersUnseenGroupsFromThePiecesAccounts(t *testing.T) {
	keys := []string{"bk_host_id=101," + contract.NoDataDimensionTag + "=true", "bk_host_id=102," + contract.NoDataDimensionTag + "=true"}
	own := &nodata.CrossPieceDelta{Roster: &execution.CrossPieceRoster{Version: "v1"}, RosterKeys: keys}
	records := map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}
	store := &splitStore{records: records, rosters: map[int]execution.CrossPieceRosterRead{
		0: {Status: execution.CrossPieceRecordFound, Roster: execution.CrossPieceRoster{Version: "v1", Seen: []byte{0b01}}},
		1: {Status: execution.CrossPieceRecordFound, Roster: execution.CrossPieceRoster{Version: "v1", Seen: []byte{0b00}}},
	}}
	stream, due, judged := targetedPieceZeroOf(t, store)
	judging := judgeTargeted(t, stream, due, own)
	if !judging.advanced || !reflect.DeepEqual(judging.put, map[string]execution.CrossPieceJudgedGroup{keys[1]: {FirstAbsent: judged}}) {
		t.Fatalf("judging %+v, want 102 - seen by no piece - taken over from %d and the watermark moved", judging, judged)
	}
	delete(store.rosters, 1)
	judging = judgeTargeted(t, stream, due, own)
	if judging.advanced || len(judging.put) != 0 || judging.confirmation.StuckReason != nodata.CrossPieceStuckRosterMissing ||
		judging.confirmation.StuckPiece != 1 {
		t.Fatalf("piece 1's record there and its account not: %+v; want nothing judged, stuck roster_missing at piece 1", judging)
	}
}

func judgeTargeted(t *testing.T, stream *streamedExecution, due execution.DuePlan, own *nodata.CrossPieceDelta) *crossPieceJudging {
	t.Helper()
	view, err := execution.PlanViewFor(due, execution.SeriesKindNoData)
	if err != nil {
		t.Fatal(err)
	}
	version, err := execution.BuildApplyVersion(stream.header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	judging, err := stream.judgeCrossPieces(context.Background(), due, view, version, func(completedSeries) error { return nil }, own, nil)
	if err != nil {
		t.Fatal(err)
	}
	if judging == nil {
		t.Fatal("piece 0 judged nothing of its split's period")
	}
	return judging
}

// namedMemory records the names each by-name read of a piece's memory asked for.
type namedMemory struct {
	*piecesMemory
	names []string
}

func (store *namedMemory) ReadNoDataGroups(ctx context.Context, request execution.NoDataGroupsRequest) (execution.NoDataGroupsResult, error) {
	store.names = append(store.names, request.Keys...)
	return store.piecesMemory.ReadNoDataGroups(ctx, request)
}

// Piece 0 reads every candidate by name in each piece's memory - one a piece saw again included, as what a piece saw
// since never speaks for the period: only its memory's sighting in the period does (016 B9 section 6.2) - and takes
// them over from where each piece's memory says their absence began, one start a piece (section 6.1, item 3, points 3
// and 6): a start past the period - piece 0's own memory, which never saw the group since it took it up - is not where
// it began; piece 1's is. Three, back in piece 0 and seen there in the period, is present.
func TestPieceZeroReadsEveryCandidateByNameAndTakesItOverFromItsStart(t *testing.T) {
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}}
	stream, due, judged := pieceZeroOf(t, store, nil)
	memory := &namedMemory{piecesMemory: &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, present: judged,
		memory: map[int][]execution.NoDataGroupMemory{
			0: {{GroupKey: crossGroupTwo, LastSeen: judged - 240, FirstAbsent: judged + 60}, {GroupKey: crossGroupThree, LastSeen: judged}},
			1: {{GroupKey: crossGroupTwo, LastSeen: judged - 180, FirstAbsent: judged - 120}},
		}}}
	stream.coordinator.ports.NoData = memory
	store.hashes = map[int]map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{
		0: {execution.CrossPieceReturned: {crossGroupThree: execution.EvaluationTime(judged - 60)}},
		1: {execution.CrossPieceCandidates: {crossGroupTwo: execution.EvaluationTime(judged - 180), crossGroupThree: execution.EvaluationTime(judged - 180)}},
	}
	judging, _ := judgeOnce(t, stream, due)
	if !reflect.DeepEqual(memory.names, []string{crossGroupTwo, crossGroupThree, crossGroupTwo, crossGroupThree}) {
		t.Fatalf("read by name %v; want two and three in each piece's memory", memory.names)
	}
	if !reflect.DeepEqual(judging.put, map[string]execution.CrossPieceJudgedGroup{crossGroupTwo: {FirstAbsent: judged - 120, LastSeen: judged - 180}}) {
		t.Fatalf("taken over %+v; want two from piece 1's start %d", judging.put, judged-120)
	}
}

// A period before its split's cutover is not its pieces': a split joined back and split again in the generation names
// its pieces as the last one did, and that one's records and roster accounts may still be there (016 B9 section 6.1,
// item 3, point 4). Piece 0 judges nothing of it - no target taken over by the old accounts, nothing stuck - and
// judges the first period from its cutover on.
func TestPieceZeroJudgesNoPeriodBeforeItsSplitsCutover(t *testing.T) {
	keys := []string{"bk_host_id=101," + contract.NoDataDimensionTag + "=true", "bk_host_id=102," + contract.NoDataDimensionTag + "=true"}
	own := &nodata.CrossPieceDelta{Roster: &execution.CrossPieceRoster{Version: "v1"}, RosterKeys: keys}
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}, rosters: map[int]execution.CrossPieceRosterRead{
		0: {Status: execution.CrossPieceRecordFound, Roster: execution.CrossPieceRoster{Version: "v1", Seen: []byte{0b01}}},
		1: {Status: execution.CrossPieceRecordFound, Roster: execution.CrossPieceRoster{Version: "v1", Seen: []byte{0b00}}},
	}}
	stream, due, judged := targetedPieceZeroOf(t, store)
	due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "joined"}}}, Since: 5,
		From: execution.EvaluationTime(judged + 60)}
	view, err := execution.PlanViewFor(due, execution.SeriesKindNoData)
	if err != nil {
		t.Fatal(err)
	}
	version, err := execution.BuildApplyVersion(stream.header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	judging, err := stream.judgeCrossPieces(context.Background(), due, view, version, func(completedSeries) error { return nil }, own, nil)
	if err != nil || judging != nil {
		t.Fatalf("a period before the cutover: judged %+v, %v; want nothing judged and nothing stuck", judging, err)
	}
	due.ShardSources.From = execution.EvaluationTime(judged)
	judging = judgeTargeted(t, stream, due, own)
	if !judging.advanced || !reflect.DeepEqual(judging.put, map[string]execution.CrossPieceJudgedGroup{keys[1]: {FirstAbsent: judged}}) {
		t.Fatalf("the cutover's own period: judging %+v, want it judged", judging)
	}
}

// How piece 0's round of its split went is heard once a round: stuck and why, judged, or a period before the split's
// cutover; a judged round keeps how many groups were listed absent somewhere and how many it read by name, for its
// Slot's progress line (016 B9 section 6.2, item 8).
func TestPieceZerosRoundIsHeardAndKeepsWhatItRead(t *testing.T) {
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}}}}
	stream, due, judged := pieceZeroOf(t, store, nil)
	var heard []string
	stream.coordinator.ports.ObserveCrossPieceJudged = func(result string) { heard = append(heard, result) }
	_, _ = judgeOnce(t, stream, due)
	store.records[1] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordFound}
	stream.coordinator.ports.NoData = &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, present: judged,
		memory: map[int][]execution.NoDataGroupMemory{1: {{GroupKey: crossGroupTwo, LastSeen: judged - 120, FirstAbsent: judged - 60}}}}
	store.hashes = map[int]map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{
		0: {execution.CrossPieceReturned: {crossGroupThree: execution.EvaluationTime(judged - 60)}},
		1: {execution.CrossPieceCandidates: {crossGroupTwo: execution.EvaluationTime(judged - 120), crossGroupThree: execution.EvaluationTime(judged - 120)}},
	}
	judging, _ := judgeOnce(t, stream, due)
	if judging.candidates != 2 || judging.byName != 2 {
		t.Fatalf("kept %d candidates and %d read by name, want 2 and 2: three, back in piece 0, read too", judging.candidates,
			judging.byName)
	}
	due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "joined"}}}, Since: 5,
		From: execution.EvaluationTime(judged + 60)}
	view, err := execution.PlanViewFor(due, execution.SeriesKindNoData)
	if err != nil {
		t.Fatal(err)
	}
	version, err := execution.BuildApplyVersion(stream.header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.judgeCrossPieces(context.Background(), due, view, version, func(completedSeries) error { return nil }, nil, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{nodata.CrossPieceStuckRecordMissing, nodata.CrossPieceJudged, nodata.CrossPieceBeforeCutover}
	if !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %v, want %v", heard, want)
	}
}

// A Slot's progress line carries what its pieces 0 read judging their splits, summed over its Plans; a Slot no piece 0
// judged in carries none (016 B9 section 6.2, item 8).
func TestASlotsProgressLineSaysWhatItsPiecesZeroRead(t *testing.T) {
	stream := noDataWiredStream(t, noDataWiredPlan(t), &horizonNoDataStore{})
	observer := &skipFlagObserver{}
	stream.coordinator.ports.Observer = observer
	rounds := &crossPieceRounds{writes: []crossPieceWrite{{judging: &crossPieceJudging{candidates: 3, byName: 2, advanced: true}}, {},
		{judging: &crossPieceJudging{candidates: 4, byName: 1, advanced: true}}, {judging: &crossPieceJudging{candidates: 9}}}}
	for _, test := range []struct {
		ctx  context.Context
		want *observability.CrossPieceFacts
	}{
		{withCrossPieces(context.Background(), rounds), &observability.CrossPieceFacts{Candidates: 7, ByName: 3}},
		{context.Background(), nil},
	} {
		observer.seen = nil
		stream.coordinator.observeCommittedProgress(test.ctx, execution.OperationNormal, time.Now(), observability.ResultSuccess, "",
			string(execution.CompletionFull), "", "", nil, nil, execution.HistoryCoverage{}, nil, nil)
		if len(observer.seen) != 1 {
			t.Fatalf("%d lines, want the progress line", len(observer.seen))
		}
		if got := observer.seen[0].CrossPiece; !reflect.DeepEqual(got, test.want) {
			t.Fatalf("the progress line says %+v, want %+v", got, test.want)
		}
	}
}

// After its watermark is written, piece 0's round says each split's watermark on a line of its own: a success where it
// moved, degraded where it stands, with since when, at which piece and why; a round that judged no split says none
// (016 B9 section 6.2, item 4).
func TestPieceZeroSaysEachSplitsWatermarkOnceWritten(t *testing.T) {
	stream := noDataWiredStream(t, noDataWiredPlan(t), &horizonNoDataStore{})
	observer := &skipFlagObserver{}
	stream.coordinator.ports.Observer = observer
	piece := execution.CrossPieceIdentity{Plan: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"},
		StateGeneration: "g-1", Shard: execution.SeriesHashShard(0, 4)}
	writes := []crossPieceWrite{
		{judging: &crossPieceJudging{piece: piece, advanced: true, confirmation: execution.CrossPieceConfirmation{Confirmed: 1_700_000_000}}},
		{},
		{judging: &crossPieceJudging{piece: piece, confirmation: execution.CrossPieceConfirmation{Confirmed: 1_700_000_000,
			StuckSince: 1_700_000_060, StuckPiece: 2, StuckReason: "record_missing"}}},
	}
	stream.coordinator.observeCrossPieceWatermarks(context.Background(), stream.request, writes)
	want := []observability.CrossPieceWatermarkFacts{
		{TenantID: "tenant", BusinessID: "2", StrategyID: "7", Generation: "g-1", Pieces: 4, Confirmed: 1_700_000_000},
		{TenantID: "tenant", BusinessID: "2", StrategyID: "7", Generation: "g-1", Pieces: 4, Confirmed: 1_700_000_000,
			StuckSince: 1_700_000_060, StuckPiece: 2, StuckReason: "record_missing"},
	}
	var got []observability.CrossPieceWatermarkFacts
	for _, observation := range observer.seen {
		if observation.Stage == observability.StageRealtimeCrossPieceWatermark {
			got = append(got, *observation.CrossPieceWatermark)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("said %+v, want %+v", got, want)
	}
	observer.seen = nil
	stream.coordinator.observeCrossPieceWatermarks(context.Background(), stream.request, []crossPieceWrite{{}})
	if len(observer.seen) != 0 {
		t.Fatalf("a round that judged no split said %+v", observer.seen)
	}
}

// crossGroupFingerprint is the fingerprint a close of the group under key is recorded by, for the Plan due.
func crossGroupFingerprint(t *testing.T, due execution.DuePlan, key string) string {
	t.Helper()
	group, named := nodata.ParseGroupKey(key)
	if !named {
		t.Fatalf("fixture: %s names no group", key)
	}
	identity := noDataOutputIdentity(due)
	if identity == nil {
		t.Fatal("fixture: the Plan has no output identity")
	}
	fingerprint, err := nodata.GroupFingerprint(due.Identity.StrategyID, due.Identity.BusinessID, *identity, group)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint
}

// closedPieceZeroOf is piece 0 of a two-piece split of the manual-close fixture's Plan - one with an output identity,
// which a close's fingerprint is computed through - its split holding two taken over, absent since four periods before
// the one judged; with the judged period.
func closedPieceZeroOf(t *testing.T, memory *piecesMemory) (*streamedExecution, execution.DuePlan, int64) {
	t.Helper()
	store := &splitStore{records: map[int]execution.CrossPieceRecordRead{
		0: {Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true}},
		1: {Status: execution.CrossPieceRecordFound},
	}}
	due := manualCloseDue(t)
	due.Shard = execution.SeriesHashShard(0, 2)
	stream := noDataWiredStream(t, due, memory)
	stream.coordinator.ports.CrossPieces = store
	judged := int64(stream.header.Contract.Slot.EvaluationTime) - 60
	store.judged = map[string]execution.CrossPieceJudgedGroup{crossGroupTwo: {FirstAbsent: judged - 240, LastSeen: judged - 300}}
	return stream, due, judged
}

// Piece 0 stops an absence across pieces a user closed by hand: held suppressed from the period, said nothing, and
// its round's line counts it closed beside the piece's own closes, in manual_closed and no other column
// (decision-024, 016 B9 section 6.2).
func TestPieceZeroStopsATakenOverAbsenceAUserClosed(t *testing.T) {
	stream, due, judged := closedPieceZeroOf(t, &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}})
	observer := &skipFlagObserver{}
	stream.coordinator.ports.Observer = observer
	view, err := execution.PlanViewFor(due, execution.SeriesKindNoData)
	if err != nil {
		t.Fatal(err)
	}
	version, err := execution.BuildApplyVersion(stream.header.Contract, due.StateApplyEpoch)
	if err != nil {
		t.Fatal(err)
	}
	var said int
	judging, err := stream.judgeCrossPieces(context.Background(), due, view, version, func(completedSeries) error {
		said++
		return nil
	}, nil, manualClosesFor(due, map[string]int64{crossGroupFingerprint(t, due, crossGroupTwo): judged - 60}))
	if err != nil {
		t.Fatal(err)
	}
	want := execution.CrossPieceJudgedGroup{FirstAbsent: judged - 240, LastSeen: judged - 300, SuppressedAt: judged}
	if judging.put[crossGroupTwo] != want || said != 0 || judging.manualClosed != 1 {
		t.Fatalf("put %+v, said %d, closed %d; want two held suppressed from %d, nothing said, one closed", judging.put, said,
			judging.manualClosed, judged)
	}
	stream.observeNoDataAbsence(context.Background(), due, noDataRound{outcome: nodata.OutcomeEvaluated,
		facts: nodata.AbsenceFacts{ManualClosed: 1}, judging: judging})
	if len(observer.seen) != 1 || observer.seen[0].NoDataAbsence == nil {
		t.Fatalf("lines %+v, want the round's no-data line", observer.seen)
	}
	if line := observer.seen[0].NoDataAbsence; line.ManualClosed != 2 || line.Absent != 0 || line.Suppressed != 0 {
		t.Fatalf("the line says %d closed, %d absent, %d suppressed; want the piece's one and piece 0's one closed, none else",
			line.ManualClosed, line.Absent, line.Suppressed)
	}
}

// Piece 0's round judges its split by the closes its own memory load read - kept by strategy, so the same every piece
// reads - and stops the absence across pieces a user closed there, as the judgement given them does (decision-024,
// 016 B9 section 6.2).
func TestPieceZerosRoundJudgesByTheClosesItsMemoryRead(t *testing.T) {
	memory := &piecesMemory{horizonNoDataStore: &horizonNoDataStore{}, memory: map[int][]execution.NoDataGroupMemory{0: nil}}
	stream, due, judged := closedPieceZeroOf(t, memory)
	memory.closes = map[string]int64{crossGroupFingerprint(t, due, crossGroupTwo): judged - 60}
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	round, err := stream.noDataRoundFor(due, nil, execution.CompletenessFull)
	if err != nil {
		t.Fatal(err)
	}
	if round.judging == nil || round.judging.manualClosed != 1 || round.judging.put[crossGroupTwo].SuppressedAt != judged {
		t.Fatalf("judging %+v; want two held suppressed from %d and one closed", round.judging, judged)
	}
}
