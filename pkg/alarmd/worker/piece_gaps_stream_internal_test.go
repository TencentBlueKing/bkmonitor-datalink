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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// pieceStreamStore holds a piece's sources' markers and records every item it is asked for.
type pieceStreamStore struct {
	held  map[execution.PlanGapIdentity]execution.GapGuardSnapshot
	asked []execution.PlanGapLoadItem
}

func (*pieceStreamStore) LoadGaps(context.Context, execution.GapLoadRequest) (execution.GapLoadResult, error) {
	return execution.GapLoadResult{}, errors.New("unexpected whole-result load")
}

func (store *pieceStreamStore) LoadGapsInto(ctx context.Context, request execution.GapLoadRequest, accept func(execution.GapGuardSnapshot) error) error {
	for _, item := range request.Items {
		store.asked = append(store.asked, item)
		snapshot, held := store.held[item.Identity]
		if !held {
			snapshot = execution.GapGuardSnapshot{Identity: item.Identity, Status: execution.GapMissing}
		}
		if err := accept(snapshot); err != nil {
			return err
		}
	}
	return nil
}

func (*pieceStreamStore) ApplyGap(context.Context, execution.GapGuardApplyRequest) (execution.GapGuardApplyResult, error) {
	return execution.GapGuardApplyResult{}, errors.New("unexpected gap write")
}

// pieceStreamProgress is the Slot's group's Progress as the Slot would read it itself, counting those reads; any
// other group - a source the piece was cut from - has none.
type pieceStreamProgress struct {
	consumed []execution.PlanSourcesFrom
	reads    int
}

func (progress *pieceStreamProgress) LoadProgress(_ context.Context, identity execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	if identity.QueryGroup != pieceStreamGroup {
		return execution.ProgressLoadResult{Status: execution.ProgressMissing}, nil
	}
	progress.reads++
	return execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
		Identity: identity, NextSlot: 60, SourcesConsumed: progress.consumed}}, nil
}

// pieceStreamGroup is the Query Group the stream's Slot is of (noDataPreflightContract).
const pieceStreamGroup execution.QueryGroupIdentity = "query-group"

func (*pieceStreamProgress) BeginSlot(context.Context, execution.ProgressBeginRequest) (execution.ProgressBeginResult, error) {
	return execution.ProgressBeginResult{}, errors.New("unexpected begin")
}

func (*pieceStreamProgress) CommitProgress(context.Context, execution.ProgressCommitRequest) (execution.ProgressCommitResult, error) {
	return execution.ProgressCommitResult{}, errors.New("unexpected commit")
}

// A Slot's gap load has a piece stand under what its sources give it: what the group consumed taken from the Slot's
// request where the Progress it was navigated from said it, read from Progress only where the request does not say -
// and then once; the sources read without renewal, each charged as a marker the Slot read, and kept apart from the
// Slot's own markers, which stay one per due Plan.
func TestASlotsGapLoadHasAPieceStandUnderWhatItsSourcesGiveIt(t *testing.T) {
	before := execution.SeriesHashShard(1, 2)
	source := execution.PlanGapIdentity{Plan: piecePlan, StateGeneration: "generation", Shard: before}
	for name, test := range map[string]struct {
		consumed      *execution.PlansConsumed
		progressReads int
		takenUp       bool
	}{
		"the request says none consumed": {&execution.PlansConsumed{Plans: []execution.PlanSourcesFrom{}}, 0, true},
		"the request does not say":       {nil, 1, true},
		"the request says this consumed": {&execution.PlansConsumed{Plans: []execution.PlanSourcesFrom{{
			Plan: execution.PlanKeyOf(piecePlan, execution.SeriesHashShard(1, 4)), From: 600}}}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := &pieceStreamStore{held: map[execution.PlanGapIdentity]execution.GapGuardSnapshot{
				source: foundGap(source, 4, 2, "plan-r1", gapped(1, 3))}}
			progress := &pieceStreamProgress{}
			var inherited, consumedReads []string
			due := execution.DuePlan{Identity: piecePlan, Shard: execution.SeriesHashShard(1, 4), CompiledPlan: noDataPreflightPlan(t, "31", nil),
				StateGeneration: "generation", StateApplyEpoch: 5, ScheduleRevision: "plan-r2",
				ShardSources: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "qg-2-1", Shard: &before}}},
					Since: 5, From: 600}}
			duePlans := []execution.DuePlan{due}
			stream := &streamedExecution{slotStream: &slotStream{
				coordinator: &SlotExecutionCoordinator{
					ports: Ports{GapGuard: store, Progress: progress,
						Observer:                 observability.ObserverFunc(func(context.Context, observability.Observation) {}),
						ObservePieceInherited:    func(kind, result string) { inherited = append(inherited, kind+"/"+result) },
						ObservePieceConsumedRead: func(reason string) { consumedReads = append(consumedReads, reason) }},
					budget: ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxGapMutations: 10},
				},
				header:  execution.InternalExecutionHeader{Contract: noDataPreflightContract(t, duePlans), DuePlans: duePlans},
				request: execution.SlotExecutionRequest{Operation: execution.OperationNormal, SourcesConsumed: test.consumed},
			}}
			defer stream.releaseProvisional()
			if err := stream.loadGaps(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(stream.gaps.Items) != 1 || stream.gaps.Items[0].Identity != due.GapIdentity() {
				t.Fatalf("the Slot's markers are %+v, want the piece's own alone", stream.gaps.Items)
			}
			own := stream.gaps.Items[0]
			if takenUp := own.Status == execution.GapFound; takenUp != test.takenUp ||
				test.takenUp && !reflect.DeepEqual(own.Scopes, []execution.GapScopeState{gapped(1, 3)}) {
				t.Fatalf("the piece stands under %+v, want taken up %t", own, test.takenUp)
			}
			if progress.reads != test.progressReads {
				t.Fatalf("Progress read %d times, want %d", progress.reads, test.progressReads)
			}
			reads := 1
			if test.takenUp {
				reads = 2
			}
			if len(store.asked) != reads || stream.gapFacts != uint64(reads) {
				t.Fatalf("asked for %d markers and charged %d, want %d of each", len(store.asked), stream.gapFacts, reads)
			}
			wantInherited, wantReads := []string(nil), []string(nil)
			if test.takenUp {
				wantInherited = []string{observability.PieceInheritedGap + "/" + observability.PieceInheritedTaken}
			}
			if test.progressReads != 0 {
				wantReads = []string{observability.PieceConsumedReadUnknown}
			}
			if !reflect.DeepEqual(inherited, wantInherited) || !reflect.DeepEqual(consumedReads, wantReads) {
				t.Fatalf("heard taken up %v and consumed read %v, want %v and %v", inherited, consumedReads, wantInherited, wantReads)
			}
			for _, asked := range store.asked[1:] {
				if !asked.WithoutRenewal || asked.Identity != source {
					t.Fatalf("a source read %+v, want the source's marker without renewal", asked)
				}
			}
		})
	}
}

// A Slot that reads what its group consumed itself is heard by why its request did not say: a supplement's, an
// expired range's, or - a Slot navigated from its Progress carries them - unknown, a hop between that dropped them.
func TestWhyASlotReadWhatItsGroupConsumedItselfIsHeard(t *testing.T) {
	for want, request := range map[string]execution.SlotExecutionRequest{
		observability.PieceConsumedReadSupplement:   {Supplement: &execution.SupplementScope{}},
		observability.PieceConsumedReadExpiredRange: {ExpiredRange: &execution.ExpiredRangeProjectionV1{}},
		observability.PieceConsumedReadUnknown:      {},
	} {
		var heard []string
		stream := &streamedExecution{slotStream: &slotStream{
			coordinator: &SlotExecutionCoordinator{ports: Ports{Progress: &pieceStreamProgress{},
				ObservePieceConsumedRead: func(reason string) { heard = append(heard, reason) }}},
			request: request,
		}}
		if request.Supplement != nil {
			stream.supplement = &supplementRun{}
		}
		if _, err := stream.sourcesConsumed(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(heard, []string{want}) {
			t.Errorf("a request of %s: heard %v", want, heard)
		}
	}
}
