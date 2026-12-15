// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

var (
	sourcePlanA = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "cpu-a"}
	sourcePlanB = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "cpu-b"}
)

// piecesOf is a realtime Query Group's Plans: piece index of both strategies.
func piecesOf(index int) []execution.PlanKey {
	return []execution.PlanKey{{PlanIdentity: sourcePlanA, ShardIndex: index}, {PlanIdentity: sourcePlanB, ShardIndex: index}}
}

// A realtime Query Group new to a publication is cut from the realtime Query Groups of the publication before that held
// series of it, where a strategy of it is in another number of pieces than it was (016 B9 6.1, level 0): one split
// from 1 to 2, or 2 to 4, from the piece it is part of; one merged from several, from each. The first publication read
// has nothing before it, and names none; a Query Group new under the same count of pieces is no piece of a re-split.
// A piece keeps its sources while it stands in the publication.
func TestAPieceIsCutFromTheRealtimeGroupsBeforeThatHeldItsSeries(t *testing.T) {
	var sources pieceSources
	step := func(name string, plans map[execution.QueryGroupIdentity][]execution.PlanKey, want map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity) {
		t.Helper()
		got := sources.next(1, plans, nil)
		if len(got) == 0 && len(want) == 0 {
			return
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: pieces cut %v, want %v", name, got, want)
		}
	}
	step("the first publication read", map[execution.QueryGroupIdentity][]execution.PlanKey{"rt": piecesOf(0)}, nil)
	step("split in two", map[execution.QueryGroupIdentity][]execution.PlanKey{"rt-0": piecesOf(0), "rt-1": piecesOf(1)},
		map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"rt-0": {"rt"}, "rt-1": {"rt"}})
	four := map[execution.QueryGroupIdentity][]execution.PlanKey{"q-0": piecesOf(0), "q-1": piecesOf(1), "q-2": piecesOf(2), "q-3": piecesOf(3)}
	cutFour := map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"q-0": {"rt-0"}, "q-1": {"rt-1"}, "q-2": {"rt-0"}, "q-3": {"rt-1"}}
	step("split in four", four, cutFour)
	step("the same publication again", four, cutFour)
	renamed := map[execution.QueryGroupIdentity][]execution.PlanKey{"q-0": piecesOf(0), "q-1": piecesOf(1), "q-2": piecesOf(2), "q-3b": piecesOf(3)}
	step("a piece renamed under four", renamed,
		map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"q-0": {"rt-0"}, "q-1": {"rt-1"}, "q-2": {"rt-0"}})
	step("merged in two", map[execution.QueryGroupIdentity][]execution.PlanKey{"m-0": piecesOf(0), "m-1": piecesOf(1)},
		map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"m-0": {"q-0", "q-2"}, "m-1": {"q-1", "q-3b"}})
}

// The Leader round gives the cost ledger the pieces it reads off the publication and the publication before, so a
// piece placed before it has run is counted at its source's peak; the polled Query Groups carry no Plans into it. A
// Leader that has just taken over has no publication before, and its pieces are counted at the estimate (016 B9 3).
func TestTheLeaderRoundCountsAPieceAtItsSourcesPeak(t *testing.T) {
	live := time.Now().Add(time.Minute)
	workers := []ownership.WorkerRegistration{{WorkerID: "worker-a", AssignmentReadiness: ownership.WorkerReady, ExpiresAt: live,
		Load: &ownership.WorkerLoad{RetainedPoolBytes: 1000}}}
	whole := &realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-9", PublicationEpoch: 2},
		groups: map[execution.QueryGroupIdentity]bool{"rt": true, "polled": false},
		plans: map[execution.QueryGroupIdentity][]execution.PlanKey{"rt": piecesOf(0),
			"polled": {{PlanIdentity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "disk"}}}}}
	split := &realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-10", PublicationEpoch: 3},
		groups: map[execution.QueryGroupIdentity]bool{"rt-0": true, "rt-1": true, "polled": false},
		plans:  map[execution.QueryGroupIdentity][]execution.PlanKey{"rt-0": piecesOf(0), "rt-1": piecesOf(1), "polled": whole.plans["polled"]}}
	// leader reads each publication in a round of the term beside it.
	leader := func(ledger *scheduler.CostLedger, terms []uint64, publications ...*realtimeContentSource) *productionPhaseTwoOwnership {
		t.Helper()
		reading := publications[0]
		runtime := &productionPhaseTwoOwnership{dependencies: productionPhaseTwoOwnershipDependencies{
			RealtimePlacement: &realtimePlacement{}, Costs: ledger,
			RealtimeGroups: func(ctx context.Context) (placementGroups, error) { return currentRealtimeGroups(reading)(ctx) },
		}}
		for index, publication := range publications {
			reading = publication
			runtime.readRealtimePlacement(context.Background(), terms[index])
		}
		return runtime
	}

	ledger := scheduler.NewCostLedger(nil)
	ledger.Record("worker-a", []scheduler.QueryGroupCostReport{{QueryGroup: "rt", RetainedBytesPeak: 600}})
	runtime := leader(ledger, []uint64{1, 1}, whole, split)
	if groups := runtime.dependencies.RealtimePlacement.groups.Load(); groups == nil || len(groups.Plans) != 2 || groups.Plans["polled"] != nil {
		t.Fatalf("the round's placement groups %+v, want the Plans of the two realtime pieces alone", groups)
	}
	readings := ledger.Readings(map[execution.QueryGroupIdentity]string{}, workers)
	if readings.Peak["rt-0"] != 600 || readings.Peak["rt-1"] != 600 || !readings.Cut["rt-0"] {
		t.Fatalf("peaks %v cut %v, want each piece at rt's 600", readings.Peak, readings.Cut)
	}

	restarted := scheduler.NewCostLedger(nil)
	restarted.Record("worker-a", []scheduler.QueryGroupCostReport{{QueryGroup: "rt", RetainedBytesPeak: 600}})
	leader(restarted, []uint64{1}, split)
	if peak, read := restarted.Readings(map[execution.QueryGroupIdentity]string{}, workers).Peak["rt-0"]; read {
		t.Fatalf("a Leader that read only the split publication counts rt-0 at %d, want no reading", peak)
	}

	// The same process led before and leads again: the split publication is the first of its new term, and the
	// one it read in the term before may be long past.
	returned := scheduler.NewCostLedger(nil)
	returned.Record("worker-a", []scheduler.QueryGroupCostReport{{QueryGroup: "rt", RetainedBytesPeak: 600}})
	leader(returned, []uint64{1, 2}, whole, split)
	if readings := returned.Readings(map[execution.QueryGroupIdentity]string{}, workers); len(readings.Cut) != 0 || len(readings.CutUnread) != 0 {
		t.Fatalf("a Leader in a new term names pieces %v, unread %v off the publication of its last term, want none", readings.Cut,
			readings.CutUnread)
	}
}

// A Leader in a new term reads the publication of its first round as the first it reads: the one it read in its
// last term may be long past - pieces split since have long run, their sources long gone from the roster - and a
// piece named off it would be counted unread for nothing. Within a term it names the pieces of each re-split.
func TestANewTermNamesNoPieceOfItsFirstPublication(t *testing.T) {
	var sources pieceSources
	sources.next(1, map[execution.QueryGroupIdentity][]execution.PlanKey{"rt": piecesOf(0)}, nil)
	if cut := sources.next(2, map[execution.QueryGroupIdentity][]execution.PlanKey{"rt-0": piecesOf(0), "rt-1": piecesOf(1)}, nil); len(cut) != 0 {
		t.Fatalf("the first publication of a new term names %v, want none", cut)
	}
	cut := sources.next(2, map[execution.QueryGroupIdentity][]execution.PlanKey{"q-0": piecesOf(0), "q-1": piecesOf(1), "q-2": piecesOf(2), "q-3": piecesOf(3)}, nil)
	if want := map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity{"q-0": {"rt-0"}, "q-1": {"rt-1"}, "q-2": {"rt-0"}, "q-3": {"rt-1"}}; !reflect.DeepEqual(cut, want) {
		t.Fatalf("a re-split within the term names %v, want %v", cut, want)
	}
}

// splitOf is a publication's realtime Query Groups of a split of count pieces, named <prefix>-<index>.
func splitOf(prefix string, count int) map[execution.QueryGroupIdentity][]execution.PlanKey {
	plans := make(map[execution.QueryGroupIdentity][]execution.PlanKey, count)
	for index := 0; index < count; index++ {
		plans[execution.QueryGroupIdentity(fmt.Sprintf("%s-%d", prefix, index))] = piecesOf(index)
	}
	return plans
}

// groupsOf is the set of a split's Query Groups.
func groupsOf(plans map[execution.QueryGroupIdentity][]execution.PlanKey) map[execution.QueryGroupIdentity]struct{} {
	set := make(map[execution.QueryGroupIdentity]struct{}, len(plans))
	for group := range plans {
		set[group] = struct{}{}
	}
	return set
}

// A piece of a salt split is cut from the Query Groups before that held its rows (016 section 4), as a series hash
// piece is: switched from series hash at the same count of eight, from every piece of it - a series' salt and its
// digest are unrelated - not left uncounted for its count being the same; split again into twelve, piece 1 from
// pieces 1 and 5 of eight, the pieces of eight its salts fall in; and back to series hash, from every salt piece.
func TestASaltPieceIsCutFromTheGroupsBeforeThatHeldItsRows(t *testing.T) {
	var sources pieceSources
	hash := splitOf("hash", 8)
	sources.next(1, hash, nil)
	salt := splitOf("salt", 8)
	cut := sources.next(1, salt, groupsOf(salt))
	allHash := []execution.QueryGroupIdentity{"hash-0", "hash-1", "hash-2", "hash-3", "hash-4", "hash-5", "hash-6", "hash-7"}
	if len(cut) != 8 || !reflect.DeepEqual(cut["salt-3"], allHash) {
		t.Fatalf("salt pieces switched from series hash at eight: %v, want each cut from every series hash piece", cut)
	}
	twelve := splitOf("twelve", 12)
	cut = sources.next(1, twelve, groupsOf(twelve))
	if want := []execution.QueryGroupIdentity{"salt-1", "salt-5"}; !reflect.DeepEqual(cut["twelve-1"], want) {
		t.Fatalf("piece 1 of twelve cut from %v, want %v", cut["twelve-1"], want)
	}
	back := splitOf("back", 2)
	cut = sources.next(1, back, nil)
	if got := cut["back-0"]; len(got) != 12 {
		t.Fatalf("a series hash piece back from twelve salt pieces cut from %v, want all twelve", got)
	}
}
