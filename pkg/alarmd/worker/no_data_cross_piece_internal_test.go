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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
)

// orderedCrossPieces keeps a piece's hashes and records as a store would, each call noted in order. It answers a
// watermark read with confirmations, or fails it with confirmErr; a returned hash read with the hash it keeps, or fails
// it with returnedErr.
type orderedCrossPieces struct {
	order         *[]string
	hashes        map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime
	records       map[execution.EvaluationTime]execution.CrossPieceRecord
	confirmations []execution.CrossPieceConfirmationRead
	confirmErr    error
	returnedErr   error
	groupReads    int
	// failJudged fails the write of piece 0's taken-over groups.
	failJudged bool
}

func (store *orderedCrossPieces) WriteCrossPieceRoster(_ context.Context, _ execution.CrossPieceIdentity, _ execution.EvaluationTime,
	_ execution.CrossPieceRoster,
) error {
	*store.order = append(*store.order, "roster")
	return nil
}

func (store *orderedCrossPieces) ReadCrossPieceRosters(context.Context, []execution.CrossPieceIdentity, execution.EvaluationTime,
) ([]execution.CrossPieceRosterRead, error) {
	return nil, errors.New("not read here")
}

func (store *orderedCrossPieces) ApplyCrossPieceJudged(context.Context, execution.CrossPieceJudgedIdentity,
	execution.GenerationRetention, map[string]execution.CrossPieceJudgedGroup, []string,
) error {
	*store.order = append(*store.order, "judged")
	if store.failJudged {
		return errors.New("taken-over groups unreachable")
	}
	return nil
}

func (store *orderedCrossPieces) ClearCrossPieceSplit(context.Context, execution.CrossPieceJudgedIdentity, []execution.CrossPieceIdentity) error {
	return nil
}

func (store *orderedCrossPieces) ReadCrossPieceJudged(context.Context, execution.CrossPieceJudgedIdentity,
	[]execution.StateRetentionRequirement,
) (map[string]execution.CrossPieceJudgedGroup, error) {
	return nil, errors.New("not read here")
}

func (store *orderedCrossPieces) WriteCrossPieceConfirmation(context.Context, execution.CrossPieceIdentity,
	execution.CrossPieceConfirmation,
) error {
	*store.order = append(*store.order, "confirmation")
	return nil
}

func (store *orderedCrossPieces) ReadCrossPieceConfirmations(_ context.Context, pieces []execution.CrossPieceIdentity,
) ([]execution.CrossPieceConfirmationRead, error) {
	if store.confirmErr != nil {
		return nil, store.confirmErr
	}
	if len(store.confirmations) == len(pieces) {
		return store.confirmations, nil
	}
	reads := make([]execution.CrossPieceConfirmationRead, len(pieces))
	for index := range reads {
		reads[index].Status = execution.CrossPieceRecordMissing
	}
	return reads, nil
}

func (store *orderedCrossPieces) WriteCrossPieceRecord(_ context.Context, _ execution.CrossPieceIdentity,
	period execution.EvaluationTime, record execution.CrossPieceRecord,
) error {
	*store.order = append(*store.order, "record")
	store.records[period] = record
	return nil
}

func (store *orderedCrossPieces) ReadCrossPieceRecords(context.Context, []execution.CrossPieceIdentity, execution.EvaluationTime,
) ([]execution.CrossPieceRecordRead, error) {
	return nil, errors.New("not read here")
}

func (store *orderedCrossPieces) ApplyCrossPieceGroups(_ context.Context, _ execution.CrossPieceIdentity,
	set execution.CrossPieceGroupSet, put map[string]execution.EvaluationTime, drop []string,
) error {
	*store.order = append(*store.order, string(set))
	if store.hashes[set] == nil {
		store.hashes[set] = map[string]execution.EvaluationTime{}
	}
	for group, period := range put {
		store.hashes[set][group] = period
	}
	for _, group := range drop {
		delete(store.hashes[set], group)
	}
	return nil
}

func (store *orderedCrossPieces) ApplyCrossPieceReturned(ctx context.Context, piece execution.CrossPieceIdentity,
	put map[string]execution.CrossPieceReturn, drop []string,
) error {
	at := make(map[string]execution.EvaluationTime, len(put))
	for group, back := range put {
		at[group] = back.At
	}
	return store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceReturned, at, drop)
}

func (store *orderedCrossPieces) ReadCrossPieceReturned(ctx context.Context, piece execution.CrossPieceIdentity,
) (map[string]execution.CrossPieceReturn, error) {
	read, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceReturned)
	if err != nil {
		return nil, err
	}
	returned := make(map[string]execution.CrossPieceReturn, len(read))
	for group, at := range read {
		returned[group] = execution.CrossPieceReturn{At: at}
	}
	return returned, nil
}

func (store *orderedCrossPieces) ReadCrossPieceGroups(_ context.Context, _ execution.CrossPieceIdentity,
	set execution.CrossPieceGroupSet,
) (map[string]execution.EvaluationTime, error) {
	store.groupReads++
	if set != execution.CrossPieceReturned {
		return nil, errors.New("not read here")
	}
	if store.returnedErr != nil {
		return nil, store.returnedErr
	}
	return store.hashes[set], nil
}

// orderedMemory writes a Plan's no-data memory, noting it, and fails the write while failing is set.
type orderedMemory struct {
	*answeringNoDataStore
	order   *[]string
	failing bool
}

func (store *orderedMemory) ApplyNoData(ctx context.Context, request execution.NoDataApplyRequest) (execution.NoDataApplyResult, error) {
	*store.order = append(*store.order, "memory")
	if store.failing {
		return execution.NoDataApplyResult{}, errors.New("memory store unreachable")
	}
	return store.answeringNoDataStore.ApplyNoData(ctx, request)
}

// orderedProgress notes the Progress commit before the fixture's store takes it.
type orderedProgress struct {
	execution.ProgressStore
	order *[]string
}

func (store *orderedProgress) CommitProgress(ctx context.Context, request execution.ProgressCommitRequest) (execution.ProgressCommitResult, error) {
	*store.order = append(*store.order, "progress")
	return store.ProgressStore.CommitProgress(ctx, request)
}

// pieceActivations answers the activations as the store does for a piece: its fact, and the activation it selects,
// name the piece.
type pieceActivations struct {
	execution.PlanActivationSource
	piece execution.DuePlan
}

func (source *pieceActivations) LoadActivations(ctx context.Context, request execution.PlanActivationRequest) (execution.PlanActivationResult, error) {
	result, err := source.PlanActivationSource.LoadActivations(ctx, request)
	for index := range result.Facts {
		if result.Facts[index].Plan == source.piece.Identity {
			fact, selected := source.piece.Shard, source.piece.Shard
			result.Facts[index].Shard, result.Facts[index].Selected.Shard = &fact, &selected
		}
	}
	return result, err
}

// pieceSlotFixture is the plan-isolation fixture with its second Plan a piece of a Plan split by series hash judging
// no-data, its Progress targets set, and every write to the hashes, the memory, the records and Progress noted in
// order.
type pieceSlotFixture struct {
	*planIsolationFixture
	order  *[]string
	cross  *orderedCrossPieces
	memory *orderedMemory
	piece  execution.DuePlan
	period execution.EvaluationTime
}

func newPieceSlotFixture(t *testing.T) *pieceSlotFixture {
	t.Helper()
	f := newPlanIsolationFixture(t, nil)
	piece := &f.header.DuePlans[1]
	piece.CompiledPlan = noDataPreflightPlan(t, piece.Identity.StrategyID, &contract.NoDataConfigV1{
		Continuous: 1, Level: 2, AggDimension: []string{"host"},
	})
	piece.Shard = execution.SeriesHashShard(1, 2)
	evaluatedAt := int64(f.request.Contract.Slot.EvaluationTime) * 1000
	f.request.EarliestQueryDeadlineUnixMilli = evaluatedAt + 55_000
	f.request.RecoveryUntilUnixMilli = evaluatedAt + 600_000
	f.request.KeepUntilUnixMilli = evaluatedAt + 3_600_000
	f.request.DuePlanTargets = execution.FrozenDuePlanTargets{DuePlanSetDigest: f.request.Contract.DuePlanSetDigest}
	for _, due := range f.header.DuePlans {
		f.request.DuePlanTargets.Plans = append(f.request.DuePlanTargets.Plans, due.Key())
	}
	order := &[]string{}
	fixture := &pieceSlotFixture{planIsolationFixture: f, order: order, piece: *piece, period: f.request.Contract.Slot.EvaluationTime,
		cross: &orderedCrossPieces{order: order, hashes: map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{},
			records: map[execution.EvaluationTime]execution.CrossPieceRecord{}},
		memory: &orderedMemory{answeringNoDataStore: &answeringNoDataStore{status: execution.NoDataApplied}, order: order},
	}
	f.coordinator.ports.CrossPieces, f.coordinator.ports.NoData = fixture.cross, fixture.memory
	f.coordinator.ports.Progress = &orderedProgress{ProgressStore: f.coordinator.ports.Progress, order: order}
	f.coordinator.ports.Activation = &pieceActivations{PlanActivationSource: f.coordinator.ports.Activation, piece: *piece}
	return fixture
}

// memoryOf is the piece's memory after a round that listed host=a, last seen a period before.
func (f *pieceSlotFixture) memoryOf(t *testing.T) execution.PlanNoDataMutation {
	t.Helper()
	mutation, err := execution.BuildPlanNoDataMutation(execution.PlanNoDataMemoryUpdate{
		DerivedFrom:            execution.NoDataRepresentationPerGroup,
		LoadedApplyVersion:     execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: f.period - 60, SlotDigest: "slot"},
		ExpectedMarkerRevision: 1, Identity: f.piece.NoDataIdentity(),
		ApplyVersion:     execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: f.period, SlotDigest: "slot"},
		ScheduleRevision: f.piece.ScheduleRevision, RosterVersion: "HISTORY/1", PresentAsOf: int64(f.period),
		Memory: []execution.NoDataGroupMemory{{GroupKey: "host=a", LastSeen: int64(f.period) - 60, FirstAbsent: int64(f.period)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return mutation
}

// roundOf is the piece's round that listed host=a and saw host=b come back.
func (f *pieceSlotFixture) roundOf() crossPieceWrite {
	return crossPieceWrite{piece: crossPieceOf(f.piece), period: f.period,
		delta: nodata.CrossPieceDelta{Put: map[string]int64{"host=a": int64(f.period) - 60},
			Returned: map[string]execution.CrossPieceReturn{"host=b": {At: f.period}}, SawAny: true, Listed: 1},
		record: execution.CrossPieceRecord{SawAny: true, Candidates: 1}}
}

// attempt runs the Slot's apply with the pieces' rounds and the memory given; nil rounds is an execution whose no-data
// pass handed none (a supplement).
func (f *pieceSlotFixture) attempt(rounds *crossPieceRounds, memory ...execution.PlanNoDataMutation) error {
	_, err := f.coordinator.finalizePreparedWithGaps(withCrossPieces(context.Background(), rounds), f.request, f.header,
		f.bindings, f.loaded, execution.GapLoadResult{}, f.evaluated, memory,
		queryAvailabilityEvidence{}, seriesCensus{Due: len(f.loaded.Items), Read: len(f.loaded.Items)}, nil)
	return err
}

// A piece of a split Plan writes its hashes' changes before its no-data memory, and its record of the period after
// it, before Progress (016 B9 section 6.2, item 2). An attempt whose memory write fails after its hashes landed fails
// whole - no record, no Progress - and the attempt after it, from the same memory, writes the same changes again: the
// candidate is there once, not lost, not twice, and the period committed has its record.
func TestAPiecesHashesLandBeforeItsMemoryAndItsRecordBeforeProgress(t *testing.T) {
	f := newPieceSlotFixture(t)
	rounds := &crossPieceRounds{writes: []crossPieceWrite{f.roundOf()}}
	memory := f.memoryOf(t)
	f.memory.failing = true
	if err := f.attempt(rounds, memory); err == nil {
		t.Fatal("an attempt whose memory write failed succeeded")
	}
	if want := []string{"returned", "candidates", "memory"}; !reflect.DeepEqual(*f.order, want) {
		t.Fatalf("the failed attempt wrote %v, want %v: the hashes before the memory, nothing after it", *f.order, want)
	}
	*f.order, f.memory.failing = nil, false
	_ = f.attempt(rounds, memory)
	if want := []string{"returned", "candidates", "memory", "record", "progress"}; !reflect.DeepEqual(*f.order, want) {
		t.Fatalf("the attempt after wrote %v, want %v", *f.order, want)
	}
	if got := f.cross.hashes[execution.CrossPieceCandidates]; !reflect.DeepEqual(got, map[string]execution.EvaluationTime{"host=a": f.period - 60}) {
		t.Fatalf("candidates after both attempts %v, want host=a once with its last seen period", got)
	}
	if got, kept := f.cross.records[f.period]; !kept || got != (execution.CrossPieceRecord{SawAny: true, Candidates: 1}) {
		t.Fatalf("the record of the period %+v (kept %t), want the round's", got, kept)
	}
}

// A piece whose memory of the period was not kept records it not_kept, so piece 0 judges no group off it and J does
// not pass groups the piece never listed (016 B9 section 6.2, item 2): its memory's write refused - its hashes'
// changes landed before it - or no round of it handed to the apply, which changes neither hash. An execution that
// decided no absence, a supplement, writes nothing of the period: the record there is the Slot's own.
func TestAPieceThatKeptNoMemoryOfThePeriodRecordsItNotKept(t *testing.T) {
	notKept := execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompleteNotKept}
	t.Run("memory refused", func(t *testing.T) {
		f := newPieceSlotFixture(t)
		f.memory.status = execution.NoDataRejected
		_ = f.attempt(&crossPieceRounds{writes: []crossPieceWrite{f.roundOf()}}, f.memoryOf(t))
		if got := f.cross.records[f.period]; got.Incomplete != execution.CrossPieceIncompleteNotKept {
			t.Fatalf("the record of a period whose memory was refused %+v, want not_kept", got)
		}
	})
	t.Run("no round", func(t *testing.T) {
		f := newPieceSlotFixture(t)
		_ = f.attempt(&crossPieceRounds{})
		if want := []string{"record", "progress"}; !reflect.DeepEqual(*f.order, want) {
			t.Fatalf("a piece with no round wrote %v, want %v", *f.order, want)
		}
		if got := f.cross.records[f.period]; got != notKept {
			t.Fatalf("the record of a period the piece had no round of %+v, want %+v", got, notKept)
		}
	})
	t.Run("supplement", func(t *testing.T) {
		f := newPieceSlotFixture(t)
		_ = f.attempt(nil)
		if want := []string{"progress"}; !reflect.DeepEqual(*f.order, want) {
			t.Fatalf("an execution that decided no absence wrote %v, want %v", *f.order, want)
		}
	})
}

// Of the Slot's due Plans only the pieces of a split by series hash judging no-data write, on a worker keeping the
// pieces' records; a piece whose output was withheld writes no change to its hashes - its memory is not written
// either - and records not_kept.
func TestOnlyAPieceOfASeriesHashSplitWritesAndAWithheldOneKeepsNothing(t *testing.T) {
	f := newPieceSlotFixture(t)
	hostKey := f.piece
	hostKey.Identity.StrategyID = "host-key"
	hostKey.Shard = execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: "d"}
	unsplit := f.piece
	unsplit.Identity.StrategyID, unsplit.Shard = "unsplit", execution.ShardRef{}
	withheld := f.piece
	withheld.Identity.StrategyID = "withheld"
	apply := &slotApply{coordinator: f.coordinator,
		header:         execution.InternalExecutionHeader{Contract: f.header.Contract, DuePlans: []execution.DuePlan{f.header.DuePlans[0], f.piece, hostKey, unsplit, withheld}},
		withheldNoData: map[execution.PlanIdentity]struct{}{withheld.Identity: {}},
	}
	round := f.roundOf()
	withheldRound := round
	withheldRound.piece = crossPieceOf(withheld)
	got := apply.crossPieceWrites(&crossPieceRounds{writes: []crossPieceWrite{round, withheldRound}})
	want := []crossPieceWrite{round, {piece: crossPieceOf(withheld), period: f.period,
		record: execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompleteNotKept}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("writes %+v, want %+v", got, want)
	}
	f.coordinator.ports.CrossPieces = nil
	if got := apply.crossPieceWrites(&crossPieceRounds{writes: []crossPieceWrite{round}}); got != nil {
		t.Fatalf("a worker without the store writes %+v, want nothing", got)
	}
}

// A Plan cut beyond the Slot's budget keeps neither its memory nor its piece's round: the round's changes to the
// hashes would land without the memory they follow.
func TestAPlanCutBeyondTheSlotBudgetKeepsNoRoundOfItsPiece(t *testing.T) {
	f := newPieceSlotFixture(t)
	other := f.piece
	other.Identity.StrategyID = "other"
	kept, cut := f.roundOf(), f.roundOf()
	cut.piece = crossPieceOf(other)
	stream := &streamedExecution{slotStream: &slotStream{coordinator: f.coordinator,
		header: execution.InternalExecutionHeader{Contract: f.header.Contract, DuePlans: []execution.DuePlan{f.piece, other}}}}
	stream.crossPieces = []crossPieceWrite{kept, cut}
	stream.closeNoDataBeyondSlotBudget(context.Background(), map[execution.PlanIdentity]struct{}{f.piece.Identity: {}})
	if !reflect.DeepEqual(stream.crossPieces, []crossPieceWrite{kept}) {
		t.Fatalf("rounds after the cut %+v, want only the landed Plan's", stream.crossPieces)
	}
}

// A piece's record says why a round's period is incomplete by the round's outcome (016 B9 section 6.2, item 2): a
// period read PARTIAL or short of the series its group has, an answer cut short, expected groups not resolved; any other
// skip kept no memory of the period.
// Only a round judged whole is complete.
func TestAPiecesRecordSaysWhyItsPeriodIsIncomplete(t *testing.T) {
	want := map[nodata.SlotOutcome]string{
		nodata.OutcomeEvaluated:                        "",
		nodata.OutcomeSkippedQueryNotFull:              "partial",
		nodata.OutcomeSkippedRealtimeReadShort:         "partial",
		nodata.OutcomeSkippedAnswerTruncated:           "answer_truncated",
		nodata.OutcomeSkippedTargetSelectorUnavailable: "roster_unresolved",
		nodata.OutcomeSkippedTargetMembersDropped:      "roster_unresolved",
	}
	for _, outcome := range nodata.SlotOutcomes {
		expected, named := want[outcome]
		if !named {
			expected = "not_kept"
		}
		if got := crossPieceIncompleteOf(outcome); got != expected {
			t.Errorf("a round %s records %q, want %q", outcome, got, expected)
		}
	}
}

// A piece reads its split's watermark at the Slot's start and, where it is known, its returned groups J has passed -
// those piece 0 has read - to drop (016 B9 section 6.2, items 2 and 4). A watermark missing, unreadable or whose read
// failed is unknown, never 0: no tracking is known and no returned hash is read. A returned hash that could not be read
// drops nothing; J stays known.
func TestAPieceReadsItsSplitsWatermarkAndTheReturnedGroupsItPassed(t *testing.T) {
	plan := noDataWiredPlan(t)
	plan.Shard = execution.SeriesHashShard(1, 2)
	const confirmed = execution.EvaluationTime(1_788_000_000)
	returned := map[string]execution.EvaluationTime{"gone": confirmed - 60, "edge": confirmed, "fresh": confirmed + 60}
	found := []execution.CrossPieceConfirmationRead{{Status: execution.CrossPieceRecordFound,
		Confirmation: execution.CrossPieceConfirmation{Confirmed: confirmed}}}
	for name, test := range map[string]struct {
		confirmations []execution.CrossPieceConfirmationRead
		confirmErr    error
		returnedErr   error
		want          crossPieceConfirmed
		known         bool
	}{
		"found": {confirmations: found, known: true, want: crossPieceConfirmed{
			tracking:     nodata.CrossPieceTracking{Confirmed: int64(confirmed), ConfirmedKnown: true},
			returnedDrop: []string{"edge", "gone"}, confirmation: execution.CrossPieceConfirmation{Confirmed: confirmed}}},
		"found, its returned hash unread": {confirmations: found, returnedErr: errors.New("unreachable"), known: true,
			want: crossPieceConfirmed{tracking: nodata.CrossPieceTracking{Confirmed: int64(confirmed), ConfirmedKnown: true},
				confirmation: execution.CrossPieceConfirmation{Confirmed: confirmed}}},
		"missing":     {confirmations: []execution.CrossPieceConfirmationRead{{Status: execution.CrossPieceRecordMissing}}},
		"unreadable":  {confirmations: []execution.CrossPieceConfirmationRead{{Status: execution.CrossPieceRecordUnreadable}}},
		"read failed": {confirmErr: errors.New("unreachable")},
	} {
		heard := map[string]string{"found": nodata.CrossPieceConfirmationKnown,
			"found, its returned hash unread": nodata.CrossPieceConfirmationReturnedUnread, "missing": nodata.CrossPieceConfirmationMissing,
			"unreadable": nodata.CrossPieceConfirmationUnreadable, "read failed": nodata.CrossPieceConfirmationReadFailed}[name]
		store := &orderedCrossPieces{order: &[]string{}, confirmations: test.confirmations, confirmErr: test.confirmErr,
			returnedErr: test.returnedErr, hashes: map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{
				execution.CrossPieceReturned: returned}}
		stream := noDataWiredStream(t, plan, &horizonNoDataStore{})
		stream.coordinator.ports.CrossPieces = store
		var said []string
		stream.coordinator.ports.ObserveCrossPieceConfirmation = func(result string) { said = append(said, result) }
		stream.readCrossPieceConfirmations(context.Background())
		if !reflect.DeepEqual(said, []string{heard}) {
			t.Errorf("%s: heard %v, want %s", name, said, heard)
		}
		got, read := stream.crossConfirmed[plan.Identity]
		if read != test.known || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: read %t as %+v, want %t as %+v", name, read, got, test.known, test.want)
		}
		if !test.known && store.groupReads != 0 {
			t.Errorf("%s: the returned hash was read %d times with J unknown, want never", name, store.groupReads)
		}
	}
}

// A piece forgets a listed group once the watermark it read is a whole period past the group's last sight here, and
// not while J is unknown (016 B9 section 6.2, item 4): the round reads J as the Slot did.
func TestAPieceForgetsByTheWatermarkItsSlotRead(t *testing.T) {
	plan := noDataWiredPlan(t)
	plan.Shard = execution.SeriesHashShard(1, 2)
	evaluation := int64(noDataPreflightContract(t, []execution.DuePlan{plan}).Slot.EvaluationTime)
	const groupKey = "bk_target_cloud_id=0,bk_target_ip=192.0.2.30," + contract.NoDataDimensionTag + "=true"
	open := execution.NoDataGroupMemory{GroupKey: groupKey, LastSeen: evaluation - 300, FirstAbsent: evaluation - 240}
	for name, test := range map[string]struct {
		confirmations []execution.CrossPieceConfirmationRead
		forgets       bool
	}{
		"J a whole period past its last sight": {confirmations: []execution.CrossPieceConfirmationRead{{
			Status: execution.CrossPieceRecordFound, Confirmation: execution.CrossPieceConfirmation{
				Confirmed: execution.EvaluationTime(evaluation - 240)}}}, forgets: true},
		"J short of it": {confirmations: []execution.CrossPieceConfirmationRead{{
			Status: execution.CrossPieceRecordFound, Confirmation: execution.CrossPieceConfirmation{
				Confirmed: execution.EvaluationTime(evaluation - 241)}}}},
		"J unknown": {},
	} {
		stream := noDataWiredStream(t, plan, &horizonNoDataStore{groups: []execution.NoDataGroupMemory{open}, present: open.LastSeen})
		stream.coordinator.ports.CrossPieces = &orderedCrossPieces{order: &[]string{}, confirmations: test.confirmations}
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		decided, err := stream.noDataRoundFor(plan, nil, execution.CompletenessFull)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if decided.cross == nil {
			t.Fatalf("%s: %q, no cross-piece round", name, decided.outcome)
		}
		if forgot := reflect.DeepEqual(decided.cross.Drop, []string{groupKey}); forgot != test.forgets {
			t.Errorf("%s: dropped %v, want the group forgotten %t", name, decided.cross.Drop, test.forgets)
		}
	}
}

// A piece drops the returned groups J passed with its round's returned ones put, but not one the round puts back with
// this round's time: dropped, its return would be lost before piece 0 read it (016 B9 section 6.2, item 2).
func TestAPieceDropsTheReturnedGroupsJPassedButOneItPutsBack(t *testing.T) {
	f := newPieceSlotFixture(t)
	f.cross.hashes[execution.CrossPieceReturned] = map[string]execution.EvaluationTime{"gone": f.period - 120, "back": f.period - 120}
	round := noDataRound{outcome: nodata.OutcomeEvaluated, cross: &nodata.CrossPieceDelta{
		Returned: map[string]execution.CrossPieceReturn{"back": {At: f.period}}, SawAny: true}}
	write := crossPieceWriteOf(f.header, f.piece, round, []string{"back", "gone"})
	if !reflect.DeepEqual(write.returnedDrop, []string{"gone"}) {
		t.Fatalf("dropped %v, want only gone", write.returnedDrop)
	}
	if err := f.coordinator.applyCrossPieceGroups(context.Background(), []crossPieceWrite{write}); err != nil {
		t.Fatal(err)
	}
	if got := f.cross.hashes[execution.CrossPieceReturned]; !reflect.DeepEqual(got, map[string]execution.EvaluationTime{"back": f.period}) {
		t.Fatalf("returned hash %v, want back with this round's time and gone dropped", got)
	}
}

// Piece 0 writes what it judged after its own record and before Progress: its taken-over groups, then the watermark.
// A takeover write that fails fails the attempt before the watermark moves - a watermark past takeovers that did not
// land would have the pieces forget groups nobody holds - and the attempt after writes both (016 B9 section 6.2,
// items 3 and 4).
func TestPieceZeroWritesItsTakeoversThenTheWatermarkBeforeProgress(t *testing.T) {
	f := newPieceSlotFixture(t)
	write := f.roundOf()
	write.judging = &crossPieceJudging{piece: crossPieceOf(f.piece).Pieces()[0],
		put:          map[string]execution.CrossPieceJudgedGroup{"host=a": {FirstAbsent: int64(f.period) - 60, LastSeen: int64(f.period) - 120}},
		confirmation: execution.CrossPieceConfirmation{Confirmed: f.period - 60}, advanced: true}
	rounds := &crossPieceRounds{writes: []crossPieceWrite{write}}
	f.cross.failJudged = true
	if err := f.attempt(rounds, f.memoryOf(t)); err == nil {
		t.Fatal("an attempt whose takeover write failed succeeded")
	}
	if want := []string{"returned", "candidates", "memory", "record", "judged"}; !reflect.DeepEqual(*f.order, want) {
		t.Fatalf("the failed attempt wrote %v, want %v: no watermark, no Progress", *f.order, want)
	}
	*f.order, f.cross.failJudged = nil, false
	_ = f.attempt(rounds, f.memoryOf(t))
	if want := []string{"returned", "candidates", "memory", "record", "judged", "confirmation", "progress"}; !reflect.DeepEqual(*f.order, want) {
		t.Fatalf("the attempt after wrote %v, want %v", *f.order, want)
	}
	// The watermark moved under the request's holding: piece 0 does not recheck under it again.
	if f.coordinator.crossRechecks.due(crossPieceSplit(write.judging.piece), f.request.OwnerFence) {
		t.Fatal("the watermark moved, and piece 0's recheck is still due under the holding it moved it under")
	}
}

// A piece's round tracks by the host snapshot its target was resolved on, which its roster account says, and by its
// split's watermark as the Slot read it (016 B9 section 6.2, item 5); with no snapshot read, none.
func TestAPiecesRoundTracksTheSnapshotItsTargetWasResolvedOn(t *testing.T) {
	due := noDataWiredPlan(t)
	due.Shard = execution.SeriesHashShard(1, 2)
	stream := noDataWiredStream(t, due, &horizonNoDataStore{})
	published := time.UnixMilli(1_700_000_000_000)
	stream.targetResolutions = map[execution.PlanIdentity]*resolvedTarget{due.Identity: newResolvedTarget(&targetplan.Resolution{
		State: targetplan.ResolutionComplete, PublishedAt: published})}
	stream.crossConfirmed = map[execution.PlanIdentity]crossPieceConfirmed{due.Identity: {
		tracking: nodata.CrossPieceTracking{Confirmed: 940, ConfirmedKnown: true}}}
	if got := stream.crossTrackingOf(due); got != (nodata.CrossPieceTracking{Confirmed: 940, ConfirmedKnown: true,
		RosterPublishedAt: published.UnixMilli(), Relist: true}) {
		t.Fatalf("tracking %+v, want the watermark read and the snapshot's time", got)
	}
	stream.targetResolutions[due.Identity] = newResolvedTarget(&targetplan.Resolution{State: targetplan.ResolutionComplete})
	if got := stream.crossTrackingOf(due); got.RosterPublishedAt != 0 {
		t.Fatalf("no snapshot read, tracking %+v; want none said", got)
	}
}

// A piece writes its roster account of the period before its record of it: a record piece 0 reads whole is one whose
// account is there too (016 B9 section 6.2, item 5).
func TestAPieceWritesItsRosterAccountBeforeItsRecord(t *testing.T) {
	f := newPieceSlotFixture(t)
	write := f.roundOf()
	write.delta.Roster = &execution.CrossPieceRoster{Version: "TARGET_PLAN/v2/abc", Seen: []byte{1}}
	if err := f.coordinator.writeCrossPieceRecords(context.Background(), []crossPieceWrite{write}, f.request.OwnerFence); err != nil {
		t.Fatal(err)
	}
	if want := []string{"roster", "record"}; !reflect.DeepEqual(*f.order, want) {
		t.Fatalf("wrote %v, want %v", *f.order, want)
	}
}

// A piece's rounds relist - put again every group its memory lists and does not see - while its state is of uncertain
// provenance (016 B9 section 6.2, item 6): the process's first round of it, the round after its record landed
// not_kept, and its first round under another holding; not once its record landed whole under the holding it runs on,
// nor after a record of a partial period, which moved nothing it listed.
func TestAPieceRelistsWhileItsStateIsOfUncertainProvenance(t *testing.T) {
	plan := noDataWiredPlan(t)
	plan.Shard = execution.SeriesHashShard(1, 2)
	evaluation := int64(noDataPreflightContract(t, []execution.DuePlan{plan}).Slot.EvaluationTime)
	const groupKey = "bk_target_cloud_id=0,bk_target_ip=192.0.2.30," + contract.NoDataDimensionTag + "=true"
	open := execution.NoDataGroupMemory{GroupKey: groupKey, LastSeen: evaluation - 300, FirstAbsent: evaluation - 240}
	stream := noDataWiredStream(t, plan, &horizonNoDataStore{groups: []execution.NoDataGroupMemory{open}, present: open.LastSeen})
	stream.coordinator.ports.CrossPieces = &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}
	stream.request.OwnerFence = execution.OwnerFence{QueryGroup: "query-group", OwnerID: "worker-1", OwnerEpoch: 1, LeaseToken: "lease-1"}
	relists := func(step string) bool {
		t.Helper()
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		decided, err := stream.noDataRoundFor(plan, nil, execution.CompletenessFull)
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if decided.cross == nil {
			t.Fatalf("%s: %q, no cross-piece round", step, decided.outcome)
		}
		lastSeen, put := decided.cross.Put[groupKey]
		if put && lastSeen != open.LastSeen {
			t.Fatalf("%s: put with last seen %d, want %d", step, lastSeen, open.LastSeen)
		}
		return put
	}
	land := func(incomplete string) {
		t.Helper()
		write := crossPieceWrite{piece: crossPieceOf(plan), period: stream.header.Contract.Slot.EvaluationTime,
			record: execution.CrossPieceRecord{Incomplete: incomplete}}
		if err := stream.coordinator.writeCrossPieceRecords(context.Background(), []crossPieceWrite{write}, stream.request.OwnerFence); err != nil {
			t.Fatal(err)
		}
	}
	if !relists("the process's first round") {
		t.Fatal("the process's first round of the piece put nothing again")
	}
	land("")
	if relists("after a whole record") {
		t.Fatal("the round after a whole record landed under its holding put the listed group again")
	}
	land(execution.CrossPieceIncompleteNotKept)
	if !relists("after a record not_kept") {
		t.Fatal("the round after a record landed not_kept put nothing again")
	}
	land("")
	land(execution.CrossPieceIncompletePartial)
	if relists("after a partial record") {
		t.Fatal("the round after a partial record put the listed group again")
	}
	stream.request.OwnerFence = execution.OwnerFence{QueryGroup: "query-group", OwnerID: "worker-1", OwnerEpoch: 2, LeaseToken: "lease-2"}
	if !relists("under another holding") {
		t.Fatal("the first round under another holding put nothing again")
	}
	land("")
	if relists("once whole under it") {
		t.Fatal("the round after a whole record under the new holding put the listed group again")
	}
}

// The Slot's apply settles a piece's holding as its record lands whole - the request's holding, the one its rounds run
// under - and a record landing not_kept unsettles it (016 B9 section 6.2, item 6).
func TestAPiecesRecordLandingSettlesTheHoldingItRanUnder(t *testing.T) {
	f := newPieceSlotFixture(t)
	piece := crossPieceOf(f.piece)
	_ = f.attempt(&crossPieceRounds{writes: []crossPieceWrite{f.roundOf()}}, f.memoryOf(t))
	if f.coordinator.crossRelists.due(piece, f.request.OwnerFence) {
		t.Fatal("a whole record landed under the request's holding, and its next round still relists")
	}
	f = newPieceSlotFixture(t)
	f.coordinator.crossRelists.landed(piece, "", f.request.OwnerFence)
	f.memory.status = execution.NoDataRejected
	_ = f.attempt(&crossPieceRounds{writes: []crossPieceWrite{f.roundOf()}}, f.memoryOf(t))
	if !f.coordinator.crossRelists.due(piece, f.request.OwnerFence) {
		t.Fatal("a record landed not_kept, and the next round does not relist")
	}
}

// A process keeps the holdings of so many pieces and splits, the one used least recently going when full: a piece
// dropped relists once more, a split dropped rechecks once more, the safe way (016 B9 section 6.2, item 6). Kept to
// one, two pieces run in turn relist every round; kept to two, the one used last stays when a third comes.
func TestAProcessKeepsSoManyHoldingsAndOneDroppedRelistsAgain(t *testing.T) {
	fence := execution.OwnerFence{QueryGroup: "query-group", OwnerID: "worker-1", OwnerEpoch: 1, LeaseToken: "lease-1"}
	piece := func(index int) execution.CrossPieceIdentity {
		return execution.CrossPieceIdentity{Plan: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"},
			StateGeneration: "state-v1", Shard: execution.SeriesHashShard(index, 4)}
	}
	var one crossPieceRelists
	one.settled.kept = 1
	for round := 0; round < 4; round++ {
		turn := piece(round % 2)
		if !one.due(turn, fence) {
			t.Fatalf("kept to one, round %d: piece %d settled though the other took its place", round, round%2)
		}
		one.landed(turn, "", fence)
		if one.due(turn, fence) {
			t.Fatalf("kept to one, round %d: piece %d not settled as its record landed whole", round, round%2)
		}
	}
	var two crossPieceRelists
	two.settled.kept = 2
	two.landed(piece(0), "", fence)
	two.landed(piece(1), "", fence)
	_ = two.due(piece(0), fence)
	two.landed(piece(2), "", fence)
	if two.due(piece(0), fence) || !two.due(piece(1), fence) || two.due(piece(2), fence) {
		t.Fatalf("kept to two: piece 0 relists %t, 1 %t, 2 %t; want only 1, used least recently, dropped",
			two.due(piece(0), fence), two.due(piece(1), fence), two.due(piece(2), fence))
	}
	var rechecks crossPieceRechecks
	rechecks.held.kept = 1
	rechecks.note("split-a", fence)
	rechecks.note("split-b", fence)
	if !rechecks.due("split-a", fence) || rechecks.due("split-b", fence) {
		t.Fatal("kept to one: split a not due again once split b took its place, or split b due")
	}
}

// Piece 0's watermark line is said by the attempt that wrote its watermark, and by none that failed before it
// (016 B9 section 6.2, item 4).
func TestPieceZerosWatermarkLineFollowsItsWrite(t *testing.T) {
	f := newPieceSlotFixture(t)
	observer := &skipFlagObserver{}
	f.coordinator.ports.Observer = observer
	write := f.roundOf()
	write.judging = &crossPieceJudging{piece: crossPieceOf(f.piece).Pieces()[0],
		put: map[string]execution.CrossPieceJudgedGroup{"host=a": {FirstAbsent: int64(f.period) - 180, LastSeen: int64(f.period) - 240}},
		confirmation: execution.CrossPieceConfirmation{Confirmed: f.period - 120, StuckSince: f.period - 60, StuckPiece: 1,
			StuckReason: "record_missing"}}
	rounds := &crossPieceRounds{writes: []crossPieceWrite{write}}
	said := func() []observability.CrossPieceWatermarkFacts {
		var facts []observability.CrossPieceWatermarkFacts
		for _, observation := range observer.seen {
			if observation.Stage == observability.StageRealtimeCrossPieceWatermark {
				facts = append(facts, *observation.CrossPieceWatermark)
			}
		}
		return facts
	}
	f.cross.failJudged = true
	_ = f.attempt(rounds, f.memoryOf(t))
	if got := said(); len(got) != 0 {
		t.Fatalf("an attempt that failed before the watermark said %+v", got)
	}
	f.cross.failJudged = false
	_ = f.attempt(rounds, f.memoryOf(t))
	if got := said(); len(got) != 1 || got[0].StuckReason != "record_missing" || got[0].StuckPiece != 1 {
		t.Fatalf("the attempt that wrote it said %+v, want one line standing at piece 1, record_missing", got)
	}
}
