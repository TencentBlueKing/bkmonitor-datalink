// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// A piece of a re-split group is read, until its holder reports it, at the
// sum of the peaks of the groups it was cut from: a piece cut from one group
// at that group's whole peak, not a share of it; one that merged several at
// theirs added. The sources' readings outlive their leaving the roster while a
// piece still reads them, and go once none does. A piece's own report takes
// over, and the estimate an unread Query Group is counted at is drawn from
// Query Groups' own readings alone (016 B9 3).
func TestAPieceIsReadAtItsSourcesPeaksUntilItsHolderReportsIt(t *testing.T) {
	now := rolloutNow
	ledger := NewCostLedger(func() time.Time { return now })
	live := now.Add(time.Minute)
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), byteWorker("b", 1000, live)}
	ledger.Record("a", []QueryGroupCostReport{{QueryGroup: "src", RetainedBytesPeak: 600}, {QueryGroup: "half-0", RetainedBytesPeak: 200}})
	ledger.Record("b", []QueryGroupCostReport{{QueryGroup: "other", RetainedBytesPeak: 100}, {QueryGroup: "half-1", RetainedBytesPeak: 300}})

	// The publication cuts src in two and merges half-0 and half-1 into one:
	// the sources are off the roster, the pieces not placed yet.
	cut := map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{
		"src-0": {"src"}, "src-1": {"src"}, "whole": {"half-0", "half-1"},
	}
	ledger.Cut(cut)
	owners := map[execution.QueryGroupIdentity]string{"other": "b"}
	readings := ledger.Readings(owners, workers)
	if readings.Peak["src-0"] != 600 || readings.Peak["src-1"] != 600 || readings.Peak["whole"] != 500 {
		t.Fatalf("peaks %v before placement, want each piece of src at its 600 and the merged one at 200 + 300", readings.Peak)
	}
	if !readings.Cut["src-0"] || !readings.Cut["whole"] || readings.Cut["other"] {
		t.Fatalf("cut %v, want the pieces named and the Query Group read on its own not", readings.Cut)
	}

	// Placed and not reported yet: the round's end keeps the sources'
	// readings for them.
	owners = map[execution.QueryGroupIdentity]string{"other": "b", "src-0": "a", "src-1": "b", "whole": "a"}
	ledger.Retain(owners)
	ledger.Cut(cut)
	readings = ledger.Readings(owners, workers)
	if readings.Peak["src-0"] != 600 || readings.Peak["src-1"] != 600 || readings.Peak["whole"] != 500 {
		t.Fatalf("peaks %v after the round placed them, want the sources' still", readings.Peak)
	}
	// other's 100 is the only reading of a Query Group's own: the estimate,
	// not src's 600 counted once a piece.
	if estimate := newByteProjection(owners, readings).estimate; estimate != 100 {
		t.Fatalf("placement estimate %d, want 100 from other alone", estimate)
	}
	if plan := NewRouter(nil).PlanByteMoves(owners, workers, readings, now); plan.UnreadEstimate != 100 {
		t.Fatalf("byte plan estimate %d, want 100 from other alone", plan.UnreadEstimate)
	}

	// a reports src-0 itself: its number takes over; src-1 still reads src.
	ledger.Record("a", []QueryGroupCostReport{{QueryGroup: "src-0", RetainedBytesPeak: 80}})
	readings = ledger.Readings(owners, workers)
	if readings.Peak["src-0"] != 80 || readings.Cut["src-0"] || readings.Peak["src-1"] != 600 {
		t.Fatalf("peaks %v cut %v, want src-0 at its own 80 and src-1 still at src's", readings.Peak, readings.Cut)
	}

	// Every piece has reported: no piece reads the sources any more, and
	// their readings go - a piece naming src after it reads nothing.
	ledger.Record("b", []QueryGroupCostReport{{QueryGroup: "src-1", RetainedBytesPeak: 90}})
	ledger.Record("a", []QueryGroupCostReport{{QueryGroup: "whole", RetainedBytesPeak: 450}})
	ledger.Retain(owners)
	cut["src-2"] = []execution.QueryGroupIdentity{"src"}
	ledger.Cut(cut)
	if peak, read := ledger.Readings(owners, workers).Peak["src-2"]; read {
		t.Fatalf("a piece naming src once every piece reported reads %d, want no reading", peak)
	}
}

// piecesPreferring is count Query Groups named after prefix that rendezvous
// places on worker among workers: the cases name the pieces by the routing's
// own answer, so the rendezvous choice alone would put every one there.
func piecesPreferring(t *testing.T, router *Router, workers []ownership.WorkerRegistration, worker, prefix string,
	count int) []execution.QueryGroupIdentity {
	t.Helper()
	var pieces []execution.QueryGroupIdentity
	for index := 0; len(pieces) < count && index < 64*count; index++ {
		piece := execution.QueryGroupIdentity(fmt.Sprintf("%s-%02d", prefix, index))
		selected, err := router.Select(piece, workers, rolloutNow)
		if err != nil {
			t.Fatal(err)
		}
		if selected.WorkerID == worker {
			pieces = append(pieces, piece)
		}
	}
	if len(pieces) < count {
		t.Fatalf("found %d Query Groups %s prefers, want %d", len(pieces), worker, count)
	}
	return pieces
}

// occupancyFleet is pools of 1,000 bytes, a line of 800, with the high-water
// each Worker reports.
func occupancyFleet(highs map[string]uint64, ids ...string) []ownership.WorkerRegistration {
	workers := projectionWorkers(ids...)
	for index := range workers {
		workers[index].Load = &ownership.WorkerLoad{RetainedPoolBytes: projectionPool,
			RetainedHigh: &ownership.RetainedHighReading{Bytes: highs[workers[index].WorkerID], WindowSeconds: 3600}}
	}
	return workers
}

// Two pieces cut from a group that took most of a line do not share a
// Worker: each is placed at its source's peak, the whole of it, before it
// has run anywhere. Two cut from a small group may share one (016 B9 3).
func TestTwoPiecesCutFromALargeGroupGoToTwoWorkers(t *testing.T) {
	// The source ran on w-3; w-1 and w-2 hold nothing, and rendezvous puts
	// both pieces on w-1.
	workers := occupancyFleet(map[string]uint64{"w-3": 700}, "w-1", "w-2", "w-3")
	for _, source := range []struct {
		peak   uint64
		shared bool
	}{{peak: 700, shared: false}, {peak: 200, shared: true}} {
		store := &countingAssignmentStore{workers: workers, records: map[execution.QueryGroupIdentity]ownership.AssignmentRecord{}}
		reconciler := newRolloutReconciler(t, store)
		pieces := piecesPreferring(t, reconciler.router, workers, "w-1", fmt.Sprintf("cut-%d", source.peak), 2)
		ledger := NewCostLedger(func() time.Time { return rolloutNow })
		ledger.Record("w-3", []QueryGroupCostReport{{QueryGroup: "src", RetainedBytesPeak: source.peak}})
		ledger.Cut(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{pieces[0]: {"src"}, pieces[1]: {"src"}})
		settlement, err := reconciler.ReconcileRoundSettlingWithBytes(context.Background(), ownership.PublicationAuthority{}, pieces,
			workers, rolloutNow, ContentScopes{}, func(owners map[execution.QueryGroupIdentity]string) ByteReadings {
				return ledger.Readings(owners, workers)
			})
		if err != nil {
			t.Fatal(err)
		}
		first, second := settlement.Records[pieces[0]].DesiredWorkerID, settlement.Records[pieces[1]].DesiredWorkerID
		if (first == second) != source.shared || first == "" || second == "" {
			t.Fatalf("pieces of a %d-byte source on %q and %q, want them sharing a Worker %v", source.peak, first, second, source.shared)
		}
	}
}

// Eight pieces of a group, each at its source's whole peak, fit no Worker
// of two: every one is placed in the round all the same, each where it is
// least over the line, four and four, and counted landing at that peak. Once
// they have run and reported, their own peaks decide: the Worker they put
// over the line gives one up to the other (016 B9 3).
func TestPiecesThatFitNowhereAreAllPlacedEvenlyThenRepackedByTheirOwnPeaks(t *testing.T) {
	now := rolloutNow
	ledger := NewCostLedger(func() time.Time { return now })
	ledger.Record("w-1", []QueryGroupCostReport{{QueryGroup: "src", RetainedBytesPeak: 600}})
	ledger.Record("w-2", []QueryGroupCostReport{{QueryGroup: "other", RetainedBytesPeak: 100}})
	ledger.Lead(1)
	ledger.Settle(map[execution.QueryGroupIdentity]ownership.AssignmentRecord{
		"src":   {QueryGroup: "src", DesiredWorkerID: "w-1", AssignedAt: now.Add(-3 * time.Hour)},
		"other": {QueryGroup: "other", DesiredWorkerID: "w-2", AssignedAt: now.Add(-3 * time.Hour)},
	})
	now = now.Add(InFlightWindow + time.Minute)

	workers := occupancyFleet(map[string]uint64{"w-1": 600, "w-2": 100}, "w-1", "w-2")
	store := &countingAssignmentStore{workers: workers, records: map[execution.QueryGroupIdentity]ownership.AssignmentRecord{
		"other": {QueryGroup: "other", DesiredWorkerID: "w-2", AssignmentGeneration: 1, RecordRevision: 1, ControlEpoch: 1,
			PlacementReason: ownership.PlacementRendezvous, AssignedAt: rolloutNow.Add(-3 * time.Hour)},
	}}
	reconciler := newRolloutReconciler(t, store)
	pieces := piecesPreferring(t, reconciler.router, workers, "w-1", "piece", 8)
	cut := make(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity, len(pieces))
	for _, piece := range pieces {
		cut[piece] = []execution.QueryGroupIdentity{"src"}
	}
	ledger.Cut(cut)
	queryGroups := append([]execution.QueryGroupIdentity{"other"}, pieces...)
	settlement, err := reconciler.ReconcileRoundSettlingWithBytes(context.Background(), ownership.PublicationAuthority{}, queryGroups,
		workers, rolloutNow, ContentScopes{}, func(owners map[execution.QueryGroupIdentity]string) ByteReadings {
			return ledger.Readings(owners, workers)
		})
	if err != nil {
		t.Fatal(err)
	}
	owners := map[execution.QueryGroupIdentity]string{}
	on := map[string]int{}
	for _, queryGroup := range queryGroups {
		holder := settlement.Records[queryGroup].DesiredWorkerID
		owners[queryGroup] = holder
		on[holder]++
	}
	if on["w-1"] != 4 || on["w-2"] != 5 || settlement.Unfit != 7 {
		t.Fatalf("held w-1 %d, w-2 %d (with other), unfit %d; want every piece placed four and four, the seven after the first unfit",
			on["w-1"], on["w-2"], settlement.Unfit)
	}
	ledger.Retain(owners)

	// A minute on, nothing reported: each Worker has four pieces landing at
	// src's 600.
	now = now.Add(time.Minute)
	readings := ledger.Readings(owners, workers)
	for _, workerID := range []string{"w-1", "w-2"} {
		if part := readings.Parts[workerID]; part.Arriving != 4 || part.ArrivingBytes != 2400 {
			t.Fatalf("%s landing %+v, want four pieces at 600", workerID, part)
		}
	}

	// The hour passes and the pieces have run: w-1's held 225 each, over the
	// line together; w-2's 50 each.
	now = now.Add(InFlightWindow)
	for _, piece := range pieces {
		peak := uint64(50)
		if owners[piece] == "w-1" {
			peak = 225
		}
		ledger.Record(owners[piece], []QueryGroupCostReport{{QueryGroup: piece, RetainedBytesPeak: peak}})
	}
	workers = occupancyFleet(map[string]uint64{"w-1": 900, "w-2": 300}, "w-1", "w-2")
	ledger.Retain(owners)
	ledger.Cut(cut)
	plan := reconciler.PlanByteMoves(owners, workers, ledger.Readings(owners, workers), rolloutNow)
	if len(plan.Moves) != 1 || plan.Moves[0].From != "w-1" || plan.Moves[0].To != "w-2" || plan.Moves[0].Bytes != 225 {
		t.Fatalf("byte moves %+v, want one piece of 225 from w-1 to w-2", plan.Moves)
	}
}

// A Query Group landing with no reading anywhere is counted at the estimate,
// drawn from Query Groups' own readings: the pieces landing beside it, read at
// their source's peak, are not among them, whatever order the readings are
// made in (016 B9 3).
func TestALandingWithNoReadingIsCountedAtTheEstimateOfOwnReadings(t *testing.T) {
	now := rolloutNow
	ledger := NewCostLedger(func() time.Time { return now })
	ledger.Record("w-1", []QueryGroupCostReport{{QueryGroup: "src", RetainedBytesPeak: 600}})
	ledger.Record("w-2", []QueryGroupCostReport{{QueryGroup: "other", RetainedBytesPeak: 100}})
	ledger.Lead(1)
	ledger.Settle(map[execution.QueryGroupIdentity]ownership.AssignmentRecord{
		"src":   {QueryGroup: "src", DesiredWorkerID: "w-1", AssignedAt: now.Add(-3 * time.Hour)},
		"other": {QueryGroup: "other", DesiredWorkerID: "w-2", AssignedAt: now.Add(-3 * time.Hour)},
	})
	now = now.Add(InFlightWindow + time.Minute)
	workers := occupancyFleet(map[string]uint64{"w-1": 600, "w-2": 100}, "w-1", "w-2")
	ledger.Cut(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"src-0": {"src"}, "src-1": {"src"}})
	owners := map[execution.QueryGroupIdentity]string{"other": "w-2", "src-0": "w-1", "src-1": "w-1", "fresh": "w-2"}
	ledger.Retain(owners)
	readings := ledger.Readings(owners, workers)
	if part := readings.Parts["w-1"]; part.Arriving != 2 || part.ArrivingBytes != 1200 {
		t.Fatalf("w-1 landing %+v, want the two pieces at src's 600", part)
	}
	if part := readings.Parts["w-2"]; part.Arriving != 1 || part.ArrivingBytes != 100 {
		t.Fatalf("w-2 landing %+v, want fresh at other's 100, the only reading of a Query Group's own", part)
	}
}

// A piece named whose sources the ledger holds no reading of - its source
// left the roster before a round named it - is counted at the estimate, and
// named: the round's byte plan says how many and which (016 B9 3).
func TestAPieceWhoseSourcesHaveNoReadingIsNamed(t *testing.T) {
	now := rolloutNow
	ledger := NewCostLedger(func() time.Time { return now })
	live := now.Add(time.Minute)
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), byteWorker("b", 1000, live)}
	ledger.Record("a", []QueryGroupCostReport{{QueryGroup: "kept", RetainedBytesPeak: 300}})
	ledger.Cut(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{
		"gone-1": {"gone"}, "gone-0": {"gone"}, "kept-0": {"kept"},
	})
	owners := map[execution.QueryGroupIdentity]string{"gone-0": "a", "gone-1": "b", "kept-0": "b"}
	readings := ledger.Readings(owners, workers)
	if want := []execution.QueryGroupIdentity{"gone-0", "gone-1"}; !reflect.DeepEqual(readings.CutUnread, want) || readings.Peak["kept-0"] != 300 {
		t.Fatalf("cut unread %v, peaks %v; want %v named and kept-0 at kept's 300", readings.CutUnread, readings.Peak, want)
	}
	plan := NewRouter(nil).PlanByteMoves(owners, workers, readings, now)
	if plan.CutUnread != 2 || !reflect.DeepEqual(plan.CutUnreadSample, []execution.QueryGroupIdentity{"gone-0", "gone-1"}) {
		t.Fatalf("byte plan cut unread %d %v, want the two named", plan.CutUnread, plan.CutUnreadSample)
	}
}
