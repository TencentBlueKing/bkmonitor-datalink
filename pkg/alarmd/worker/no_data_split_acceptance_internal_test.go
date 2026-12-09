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
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
)

// splitRounds runs the two pieces of a Plan split by series hash against one real store, each piece's Slot as a Slot
// does: load its memory and its split's watermark, decide its round - piece 0 judging the split's groups a period
// behind - and write as the apply does: its hashes, its memory, its record of the period, then piece 0's judgement.
type splitRounds struct {
	t     *testing.T
	store *state.ExecutionStore
	dues  [2]execution.DuePlan
	// coordinators are each piece's, one across its rounds as one process holds it: what it rechecked stays so.
	coordinators [2]*SlotExecutionCoordinator
	// cross is a piece's store of its split's records and hashes where it is not store itself.
	cross [2]execution.CrossPieceStore
	// results is how piece 0's rounds of the split went, behind how many judged a period two behind a piece.
	results []string
	behind  int
}

func newSplitRounds(t *testing.T, address string) *splitRounds {
	t.Helper()
	split := &splitRounds{t: t, store: openLifetimeStore(t, address)}
	for piece := range split.dues {
		due := noDataWiredPlan(t)
		due.Shard = execution.SeriesHashShard(piece, 2)
		split.dues[piece] = due
	}
	return split
}

func (rounds *splitRounds) run(piece int, at int64, seen []map[string]string) noDataRound {
	t := rounds.t
	t.Helper()
	ctx := context.Background()
	due := rounds.dues[piece]
	stream := noDataWiredStream(t, due, rounds.store)
	if rounds.coordinators[piece] == nil {
		stream.coordinator.ports.CrossPieces = rounds.store
		if rounds.cross[piece] != nil {
			stream.coordinator.ports.CrossPieces = rounds.cross[piece]
		}
		stream.coordinator.ports.ObserveCrossPieceJudged = func(result string) { rounds.results = append(rounds.results, result) }
		stream.coordinator.ports.ObserveCrossPieceBehind = func() { rounds.behind++ }
		rounds.coordinators[piece] = stream.coordinator
	}
	stream.coordinator = rounds.coordinators[piece]
	stream.header.Contract.Slot.EvaluationTime = execution.EvaluationTime(at)
	stream.request = execution.SlotExecutionRequest{Contract: stream.header.Contract, Operation: execution.OperationNormal}
	if err := stream.loadNoDataMemory(ctx); err != nil {
		t.Fatalf("piece %d at %d: load: %v", piece, at, err)
	}
	round, err := stream.noDataRoundFor(due, seen, execution.CompletenessFull)
	if err != nil {
		t.Fatalf("piece %d at %d: round: %v", piece, at, err)
	}
	var writes []crossPieceWrite
	if round.cross != nil || round.judging != nil {
		writes = append(writes, crossPieceWriteOf(stream.header, due, round, stream.crossConfirmed[due.Identity].returnedDrop))
	}
	if err := stream.coordinator.applyCrossPieceGroups(ctx, writes); err != nil {
		t.Fatalf("piece %d at %d: hashes: %v", piece, at, err)
	}
	var mutations []execution.PlanNoDataMutation
	if round.mutation != nil {
		mutations = append(mutations, *round.mutation)
	}
	stored, err := stream.coordinator.storeNoDataMemory(ctx, stream.request, stream.header.DuePlans, mutations)
	if err != nil {
		t.Fatalf("piece %d at %d: memory: %v", piece, at, err)
	}
	notKeptCrossPieces(writes, mutations, stored)
	if err := stream.coordinator.writeCrossPieceRecords(ctx, writes, stream.request.OwnerFence); err != nil {
		t.Fatalf("piece %d at %d: record: %v", piece, at, err)
	}
	if err := stream.coordinator.writeCrossPieceJudgings(ctx, writes, stream.request.OwnerFence); err != nil {
		t.Fatalf("piece %d at %d: judgement: %v", piece, at, err)
	}
	return round
}

// betweenWrites is a piece's store that runs another piece's whole round right after the piece's first write of its
// hashes, before the rest of them: piece 0 judging while the piece is mid-write, as two processes interleave.
type betweenWrites struct {
	*state.ExecutionStore
	after func()
}

func (store *betweenWrites) ApplyCrossPieceGroups(ctx context.Context, piece execution.CrossPieceIdentity,
	set execution.CrossPieceGroupSet, put map[string]execution.EvaluationTime, drop []string,
) error {
	defer store.fire()
	return store.ExecutionStore.ApplyCrossPieceGroups(ctx, piece, set, put, drop)
}

func (store *betweenWrites) ApplyCrossPieceReturned(ctx context.Context, piece execution.CrossPieceIdentity,
	put map[string]execution.CrossPieceReturn, drop []string,
) error {
	defer store.fire()
	return store.ExecutionStore.ApplyCrossPieceReturned(ctx, piece, put, drop)
}

func (store *betweenWrites) fire() {
	if after := store.after; after != nil {
		store.after = nil
		after()
	}
}

// saidPoints is each group's point a round said, as its value and the absent periods it counts.
func saidPoints(t *testing.T, series []completedSeries) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, point := range noDataPointsOf(t, series) {
		key := fmt.Sprintf("%s|%s", point.dimensions["bk_target_ip"], point.dimensions["bk_target_cloud_id"])
		if _, twice := out[key]; twice {
			t.Fatalf("two points for %s in one round", key)
		}
		out[key] = point.value + "/" + point.periods
	}
	return out
}

// A realtime group a Plan of which detects no-data, split in two by series hash, judges absence across its pieces as
// the same Plan unsplit does, from the same series, end to end over a real store (016 B9 section 6.2, before
// cross-piece-no-data.v1 is declared): each piece's Slot loads and writes through the store as a Slot
// does, piece 0 judges the split a period behind, and the expectation is the unsplit Plan's own rounds over another
// store. Whichever of the two pieces' rounds of a period lands first - piece 0's judgement before piece 1's next round,
// after it, between that round's first write of its hashes and the rest, or after piece 1 ran a period further - piece
// 0 says the same: what a piece has seen since a period never speaks for the period.
//
// Host A has a series in each piece and goes for three periods, coming back in piece 1 alone; C, in piece 1 alone,
// goes for one period; D goes from piece 0 for one period and comes back in piece 1, new there; F's series in piece 1
// goes for one period while its series in piece 0 stays; B, in piece 0 alone, never goes; N first reports in round 4, in
// piece 1 alone, a group no piece remembered - the unsplit Plan says nothing of it, nor may piece 0. Piece 0 says, a
// period after the unsplit Plan, each absence with the periods it counts and each close; piece 1 says nothing; once
// every series is back, neither piece lists a group. Every round of piece 0 judging a period two behind piece 1's latest
// is counted, a round with nothing to read by name too, and none otherwise. Which series falls in which piece is fixed here: the point stream's dispatch by series hash has
// cells of its own (section 11, item 4).
func TestASplitRealtimeGroupJudgesAbsenceAcrossItsPiecesAsTheUnsplitPlanDoes(t *testing.T) {
	unsplitAddress, _ := startLifetimeRedis(t)
	unsplit := &storeRounds{t: t, store: openLifetimeStore(t, unsplitAddress), due: noDataWiredPlan(t)}
	start := int64(noDataPreflightContract(t, []execution.DuePlan{unsplit.due}).Slot.EvaluationTime)

	type located struct {
		series map[string]string
		piece  int
	}
	host := func(ip, device string, piece int) located {
		return located{series: map[string]string{"bk_target_ip": ip, "bk_target_cloud_id": "0", "device_name": device}, piece: piece}
	}
	a0, a1 := host("192.0.2.1", "eth0", 0), host("192.0.2.1", "eth1", 1)
	b, c := host("192.0.2.2", "eth0", 0), host("192.0.2.3", "eth0", 1)
	d0, d1 := host("192.0.2.4", "eth0", 0), host("192.0.2.4", "eth1", 1)
	f0, f1 := host("192.0.2.5", "eth0", 0), host("192.0.2.5", "eth1", 1)
	n := host("192.0.2.6", "eth0", 1)
	seenAt := [][]located{
		{a0, a1, b, c, d0, f0, f1}, {a0, a1, b, c, d0, f0, f1},
		{b, c, f0, f1},            // A and D go
		{b, d1, f0},               // C goes; D comes back in piece 1, new there; F's series there goes
		{b, c, d1, f0, f1, n},     // C and F's series back; N reports for the first time
		{a1, b, c, d1, f0, f1, n}, // A back in piece 1 alone
		{a0, a1, b, c, d1, f0, f1, n}, {a0, a1, b, c, d1, f0, f1, n},
	}
	at := func(k int) int64 { return start + int64(k)*60 }
	slotOf := func(k, piece int) []map[string]string {
		var series []map[string]string
		for _, entry := range seenAt[k] {
			if entry.piece == piece {
				series = append(series, entry.series)
			}
		}
		return series
	}

	absent := strconv.Itoa(nodata.AbsentValue) + "/"
	expected := make([]map[string]string, len(seenAt))
	wasAbsent := map[string]bool{}
	for k, seen := range seenAt {
		var all []map[string]string
		for _, entry := range seen {
			all = append(all, entry.series)
		}
		round, _ := unsplit.run(at(k), all)
		// Compared: each absence, and the close of a group absent the round before. A group present and never absent
		// is not: a piece says nothing of a group present, by design.
		expected[k] = map[string]string{}
		nowAbsent := map[string]bool{}
		for key, point := range saidPoints(t, round.series) {
			if strings.HasPrefix(point, absent) || wasAbsent[key] {
				expected[k][key] = point
			}
			nowAbsent[key] = strings.HasPrefix(point, absent)
		}
		wasAbsent = nowAbsent
	}
	// The fixture's own check: the unsplit Plan says A absent three periods, C and D one each, closes them as they
	// come back, and nothing of B or F - or the comparison proves nothing of them.
	counts := make([]int, len(expected))
	for k := range expected {
		counts[k] = len(expected[k])
	}
	if !reflect.DeepEqual(counts, []int{0, 0, 2, 3, 2, 1, 0, 0}) {
		t.Fatalf("fixture: the unsplit Plan said %v", expected)
	}

	for _, order := range []struct {
		name        string
		zeroFirst   bool
		between     bool
		ahead       int
		behindCount int
	}{
		{name: "piece 0 judges before piece 1's round of the Slot", zeroFirst: true},
		{name: "piece 1's round of the Slot lands first"},
		{name: "piece 0 judges between piece 1's writes of its hashes", between: true},
		// Piece 0's Slots 1 to 6 judge periods 0 to 5 with piece 1 two past each; its Slot 7, piece 1 having run no
		// further, one past.
		{name: "piece 1 a period ahead", ahead: 1, behindCount: 6},
	} {
		t.Run(order.name, func(t *testing.T) {
			splitAddress, _ := startLifetimeRedis(t)
			split := newSplitRounds(t, splitAddress)
			between := &betweenWrites{ExecutionStore: split.store}
			if order.between {
				split.cross[1] = between
			}
			ran := 0
			pieceOne := func(upTo int) {
				for ; ran <= upTo && ran < len(seenAt); ran++ {
					if round := split.run(1, at(ran), slotOf(ran, 1)); len(round.series) != 0 {
						t.Fatalf("period %d: piece 1 said %v; a piece says nothing of its split's groups", ran,
							saidPoints(t, round.series))
					}
				}
			}
			for k := range seenAt {
				var got map[string]string
				judge := func() { got = saidPoints(t, split.run(0, at(k), slotOf(k, 0)).series) }
				switch {
				case order.between:
					// Piece 0 judges right after piece 1's first write of its hashes this round, or after the round
					// where it wrote none.
					judged := false
					between.after = func() { judge(); judged = true }
					pieceOne(k)
					between.after = nil
					if !judged {
						judge()
					}
				case order.zeroFirst:
					judge()
					pieceOne(k)
				default:
					pieceOne(k + order.ahead)
					judge()
				}
				var want map[string]string
				if k > 0 {
					want = expected[k-1]
				}
				if (len(got) != 0 || len(want) != 0) && !reflect.DeepEqual(got, want) {
					t.Fatalf("piece 0's Slot %d said %v; the unsplit Plan said %v of the period it judges", k, got, want)
				}
			}
			for piece := range split.dues {
				listed, err := split.store.ReadCrossPieceGroups(context.Background(), crossPieceOf(split.dues[piece]),
					execution.CrossPieceCandidates)
				if err != nil || len(listed) != 0 {
					t.Fatalf("piece %d still lists %v (%v) with every series back", piece, listed, err)
				}
			}
			if split.behind != order.behindCount {
				t.Fatalf("%d rounds counted two behind a piece, want %d", split.behind, order.behindCount)
			}
		})
	}
}

// A piece's returned hash of a shape this build does not know - a header of the hash before each return kept the last
// sighting before it - stops piece 0 by name: the period's groups are not judged, nothing is said, and the round counts
// groups_unreadable, the reason on its watermark (016 B9 section 6.2). No build wrote that shape, and
// none is read some other way.
func TestAReturnedHashOfAnotherShapeStopsPieceZeroByName(t *testing.T) {
	address, admin := startLifetimeRedis(t)
	split := newSplitRounds(t, address)
	start := int64(noDataPreflightContract(t, []execution.DuePlan{split.dues[0]}).Slot.EvaluationTime)
	seen := []map[string]string{{"bk_target_ip": "192.0.2.1", "bk_target_cloud_id": "0"}}
	for k := range 2 {
		split.run(1, start+int64(k)*60, seen)
		split.run(0, start+int64(k)*60, nil)
	}
	key, err := state.CrossPieceGroupsKeyV1("alarmd", crossPieceOf(split.dues[1]), execution.CrossPieceReturned)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.HSet(context.Background(), key, "_ header", `{"schema":"alarmd-cross-piece-groups","version":1,"revision":1}`,
		"host=x", strconv.FormatInt(start, 10)).Err(); err != nil {
		t.Fatal(err)
	}
	split.results = nil
	round := split.run(0, start+120, nil)
	if len(round.series) != 0 || round.judging == nil || round.judging.advanced ||
		round.judging.confirmation.StuckReason != nodata.CrossPieceStuckGroupsUnreadable ||
		!reflect.DeepEqual(split.results, []string{nodata.CrossPieceStuckGroupsUnreadable}) {
		t.Fatalf("said %v, judging %+v, heard %v; want nothing said, the watermark stuck groups_unreadable and that heard",
			saidPoints(t, round.series), round.judging, split.results)
	}
}
