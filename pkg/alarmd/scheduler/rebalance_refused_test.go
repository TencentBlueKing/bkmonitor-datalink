// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package scheduler

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// refusalOwners is a holding 12 Query Groups and b 8, each read at peak:
// past the stop spread, so the count correction plans a move from a to b.
func refusalOwners(peak uint64) (map[execution.QueryGroupIdentity]string, map[execution.QueryGroupIdentity]uint64) {
	owners := map[execution.QueryGroupIdentity]string{}
	peaks := map[execution.QueryGroupIdentity]uint64{}
	for index := 0; index < 12; index++ {
		queryGroup := execution.QueryGroupIdentity(fmt.Sprintf("a-%02d", index))
		owners[queryGroup], peaks[queryGroup] = "a", peak
	}
	for index := 0; index < 8; index++ {
		queryGroup := execution.QueryGroupIdentity(fmt.Sprintf("b-%02d", index))
		owners[queryGroup], peaks[queryGroup] = "b", peak
	}
	return owners, peaks
}

// A round that plans no move while the gap is past the stop spread names
// why, candidate by candidate, one reason from the closed set each; a round
// that moves refuses none. Every case is a with 12 Query Groups of 10 bytes
// and b with 8, pools of 1000 and a line of 800, the batch one move.
func TestARoundThatMovesNothingSaysWhyByReason(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	live := now.Add(time.Minute)
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), byteWorker("b", 1000, live)}
	owners, peaks := refusalOwners(10)
	landingOnA := map[execution.QueryGroupIdentity]bool{}
	for queryGroup, owner := range owners {
		if owner == "a" {
			landingOnA[queryGroup] = true
		}
	}
	pool := map[string]uint64{"a": 1000, "b": 1000}
	cases := []struct {
		name     string
		readings ByteReadings
		moves    int
		refused  map[string]int
	}{
		{
			// The deployment's shape: both over the line in the term's first
			// hour, when no move is made on the ground that it relieves.
			name:     "first hour, both over",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 960, "b": 840}, HoldByteMoves: true},
			refused:  map[string]int{RebalanceRefusedByteHeld: 12},
		},
		{
			// The same hour over: 840 + 10 leaves b below a's 960.
			name:     "past the first hour, both over",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 960, "b": 840}},
			moves:    1,
		},
		{
			name:     "destination over, source not",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 700, "b": 900}},
			refused:  map[string]int{RebalanceRefusedByteOverLine: 12},
		},
		{
			name: "both over, every candidate landing",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 960, "b": 840},
				Arrived: landingOnA},
			refused: map[string]int{RebalanceRefusedByteLanding: 12},
		},
		{
			// 900 + 10 is not below 900.
			name:     "both over, level",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 900, "b": 900}},
			refused:  map[string]int{RebalanceRefusedByteNotRelieving: 12},
		},
		{
			name: "past the destination's share",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 100, "b": 100},
				Share: map[string]uint64{"b": 5}},
			refused: map[string]int{RebalanceRefusedByteShare: 12},
		},
		{
			name:     "room on the destination",
			readings: ByteReadings{Pool: pool, Peak: peaks, Occupancy: map[string]uint64{"a": 100, "b": 100}},
			moves:    1,
		},
	}
	for _, test := range cases {
		plan := NewRouter(nil).PlanRebalanceWithin(owners, workers, test.readings, now, -1)
		if plan.MostOwned != 12 || plan.LeastOwned != 8 || plan.Batch != 1 {
			t.Fatalf("%s: plan = %+v, want a 12 to b 8 with a batch of one", test.name, plan)
		}
		if len(plan.Moves) != test.moves || !reflect.DeepEqual(plan.Refused, test.refused) {
			t.Fatalf("%s: moves %v refused %v, want %d moves refused %v", test.name, plan.Moves, plan.Refused, test.moves, test.refused)
		}
		for reason := range plan.Refused {
			if !slices.Contains(RebalanceRefusedReasons(), reason) {
				t.Fatalf("%s: reason %q is not in the closed set", test.name, reason)
			}
		}
	}
}

// Within the stop spread nothing is looked at, so nothing is refused: an
// empty Refused never stands for a balanced fleet's quiet round as a refusal.
func TestARoundWithinTheStopSpreadRefusesNothing(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	live := now.Add(time.Minute)
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), byteWorker("b", 1000, live)}
	owners, peaks := refusalOwners(10)
	for index := 8; index < 10; index++ {
		owners[execution.QueryGroupIdentity(fmt.Sprintf("a-%02d", index))] = "b"
	}
	readings := ByteReadings{Pool: map[string]uint64{"a": 1000, "b": 1000}, Peak: peaks,
		Occupancy: map[string]uint64{"a": 960, "b": 840}, HoldByteMoves: true}
	plan := NewRouter(nil).PlanRebalanceWithin(owners, workers, readings, now, -1)
	if len(plan.Moves) != 0 || plan.Refused != nil {
		t.Fatalf("a 10 to b 10: moves %v refused %v, want neither", plan.Moves, plan.Refused)
	}
}

// From the ledger, as the Leader reads it, round by round with the ledger
// retaining each round's owners: a new term on a fleet that has just rolled
// counts every Query Group as landing on its holder, both Workers read over
// the line, and the rounds name the first hour. The first round past the
// hour still counts the landings - they go when a round's owners are
// retained - and names them; the next one moves.
func TestANewTermsFirstHourIsNamedAsTheReasonTheCountCorrectionWaits(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	ledger := NewCostLedger(func() time.Time { return now })
	owners, _ := refusalOwners(0)
	ledger.Lead(3)
	records := map[execution.QueryGroupIdentity]ownership.AssignmentRecord{}
	for queryGroup, owner := range owners {
		records[queryGroup] = ownership.AssignmentRecord{QueryGroup: queryGroup, DesiredWorkerID: owner, AssignedAt: now}
	}
	ledger.Settle(records)
	byWorker := map[string][]QueryGroupCostReport{}
	for queryGroup, owner := range owners {
		byWorker[owner] = append(byWorker[owner], QueryGroupCostReport{QueryGroup: queryGroup, RetainedBytesPeak: 30})
	}
	for workerID, reports := range byWorker {
		ledger.Record(workerID, reports)
	}
	now = now.Add(5 * time.Minute)
	live := now.Add(3 * time.Hour)
	// High-waters of 600 each; landing adds 12 x 30 to a and 8 x 30 to b.
	workers := []ownership.WorkerRegistration{occupancyWorker("a", 1000, 600, 0, live), occupancyWorker("b", 1000, 600, 0, live)}
	router := NewRouter(nil)
	plan := router.PlanRebalanceWithin(owners, workers, ledger.Readings(owners, workers), now, -1)
	if len(plan.Moves) != 0 || !reflect.DeepEqual(plan.Refused, map[string]int{RebalanceRefusedByteHeld: 12}) {
		t.Fatalf("first hour: moves %v refused %v, want none moved and all twelve held", plan.Moves, plan.Refused)
	}
	ledger.Retain(owners)

	now = now.Add(InFlightWindow)
	ledger.Lead(3)
	plan = router.PlanRebalanceWithin(owners, workers, ledger.Readings(owners, workers), now, -1)
	if len(plan.Moves) != 0 || !reflect.DeepEqual(plan.Refused, map[string]int{RebalanceRefusedByteLanding: 12}) {
		t.Fatalf("first round past the hour: moves %v refused %v, want none moved and all twelve landing", plan.Moves, plan.Refused)
	}
	ledger.Retain(owners)

	now = now.Add(5 * time.Second)
	ledger.Lead(3)
	plan = router.PlanRebalanceWithin(owners, workers, ledger.Readings(owners, workers), now, -1)
	if len(plan.Moves) != 1 || plan.Refused != nil {
		t.Fatalf("the round after: moves %v refused %v, want one move and nothing refused", plan.Moves, plan.Refused)
	}
}

// refusingEligibility refuses the Query Groups it names, on every Worker.
type refusingEligibility map[execution.QueryGroupIdentity]bool

func (refusing refusingEligibility) Eligible(queryGroup execution.QueryGroupIdentity, _ ownership.WorkerRegistration, _ time.Time) bool {
	return !refusing[queryGroup]
}

// Judged by the sum of peaks no move is made on relief, so with every
// Worker over the line the refusal is byte_over_line, not one of the
// all-over reasons occupancy has.
func TestUnderThePeakSumEveryWorkerOverIsRefusedAsOverTheLine(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	live := now.Add(time.Minute)
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), byteWorker("b", 1000, live)}
	owners, peaks := refusalOwners(110)
	// a sums 1320 and b 880, both past 800.
	readings := ByteReadings{Pool: map[string]uint64{"a": 1000, "b": 1000}, Peak: peaks}
	plan := NewRouter(nil).PlanRebalanceWithin(owners, workers, readings, now, -1)
	if len(plan.Moves) != 0 || !reflect.DeepEqual(plan.Refused, map[string]int{RebalanceRefusedByteOverLine: 12}) {
		t.Fatalf("peak_sum, both over: moves %v refused %v, want none moved and all twelve over the line", plan.Moves, plan.Refused)
	}
}

// A round refuses the candidates it looks at before the one it moves, each
// by its own reason, and stops looking once the batch is moved: the ones
// after are not counted.
func TestARoundCountsWhatItRefusedBeforeItMoved(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	live := now.Add(time.Minute)
	b := byteWorker("b", 1000, live)
	b.Declined = []ownership.DeclinedQueryGroup{{QueryGroup: "a-01"}}
	workers := []ownership.WorkerRegistration{byteWorker("a", 1000, live), b}
	owners, peaks := refusalOwners(5)
	// a-00 is ineligible, a-01 declined by b, a-02 and a-03 too large for
	// b's 790 under the 800 line, a-04 fits and is moved: the batch is one.
	peaks["a-02"], peaks["a-03"] = 50, 50
	readings := ByteReadings{Pool: map[string]uint64{"a": 1000, "b": 1000}, Peak: peaks,
		Occupancy: map[string]uint64{"a": 100, "b": 790}}
	plan := NewRouter(refusingEligibility{"a-00": true}).PlanRebalanceWithin(owners, workers, readings, now, -1)
	want := map[string]int{RebalanceRefusedIneligible: 1, RebalanceRefusedDeclined: 1, RebalanceRefusedByteOverLine: 2}
	if !reflect.DeepEqual(plan.Moves, []RebalanceMove{{QueryGroup: "a-04", From: "a", To: "b"}}) || !reflect.DeepEqual(plan.Refused, want) {
		t.Fatalf("moves %v refused %v, want a-04 moved after %v", plan.Moves, plan.Refused, want)
	}
}
