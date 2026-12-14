// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Plan's compact table holds the Slot digests its members' versions name,
// each once, and lets one go when no member names it any more. A member
// written at every Slot names that Slot's digest; the table kept every digest
// it had ever been handed, one a Slot for as long as the Plan had a member, so
// a process held one digest string a Query Group and one map entry a Plan for
// every round it had run, none of it charged to the cache's budget, and its
// live heap and its collector's marking grew with its age (some 1.3 million
// digests at five days). The rounds here name each Slot by its own digest, as
// a Slot's version does (execution.BuildApplyVersion): the rig's version()
// names every Slot alike, under which no table could grow.
func TestACompactTableHoldsTheSlotDigestsItsMembersNameAndNoMore(t *testing.T) {
	const series = 2
	every := func(int) bool { return true }

	// Every member written at every Slot: the Slot's digest is the one
	// held, whatever the Slots before it.
	rig := newCacheRig(t, 1<<20)
	for round := 0; round < 10; round++ {
		rig.roundOwnDigest(slotAt(round, 1), series, every, func(int) uint64 { return uint64(round) })
		rig.requireSlotDigests(round, digestOf(t, slotAt(round, 1)))
		rig.now = rig.now.Add(time.Minute)
	}
	// The Query Group let go, its tables go with it, and their digests.
	rig.store.DropStateCacheQueryGroup(frozenRef().Slot.QueryGroup)
	rig.requireSlotDigests(10)

	// One member left unwritten - looked up and served, as a stable member
	// its round leaves is: the digest of the first Slot, the one it was
	// written at, stays beside the one the other member was last written
	// at, and no other.
	rig = newCacheRig(t, 1<<20)
	for round := 0; round < 4; round++ {
		written := func(index int) bool { return index == 0 || round == 0 }
		rig.roundOwnDigest(slotAt(round, 1), series, written, func(index int) uint64 {
			if index == 0 {
				return uint64(round)
			}
			return 0
		})
		want := []execution.SlotIdentityDigest{digestOf(t, slotAt(0, 1))}
		if round > 0 {
			want = append(want, digestOf(t, slotAt(round, 1)))
		}
		rig.requireSlotDigests(round, want...)
		rig.now = rig.now.Add(time.Minute)
	}

	// Members no round reads any more, swept untouched two of their Plan's
	// intervals on: their digests go with them.
	rig = newCacheRig(t, 1<<20)
	for round := 0; round < 3; round++ {
		rig.roundOwnDigest(slotAt(round, 1), series, every, func(int) uint64 { return uint64(round) })
		rig.now = rig.now.Add(time.Minute)
	}
	rig.now = rig.now.Add(2 * time.Minute)
	later := slotAt(5, 1)
	version, err := execution.BuildApplyVersion(later.contract(), later.epoch)
	if err != nil {
		t.Fatal(err)
	}
	// A key no round wrote: the read sweeps the group and keeps nothing.
	if _, err := rig.store.LoadRuntime(context.Background(), execution.StatePreflightRequest{Contract: later.contract(),
		Items: []execution.StatePreflightItem{{Identity: seriesIdentity(series), ApplyVersion: version}}, OwnerFence: later.fence}); err != nil {
		t.Fatal(err)
	}
	if untouched := rig.store.StateCacheStats().StateDepartures[StateCacheDepartUntouched]; untouched != series {
		t.Fatalf("fixture: %d members swept untouched, want %d", untouched, series)
	}
	rig.requireSlotDigests(5)

	// Written under another activation, the table is let go whole and the
	// new one holds the new Slot's digest alone.
	rig = newCacheRig(t, 1<<20)
	for round := 0; round < 3; round++ {
		rig.roundOwnDigest(slotAt(round, 1), series, every, func(int) uint64 { return uint64(round) })
		rig.now = rig.now.Add(time.Minute)
	}
	rig.roundOwnDigest(slotAt(3, 2), series, every, func(int) uint64 { return 3 })
	rig.requireSlotDigests(3, digestOf(t, slotAt(3, 2)))
}

// digestOf is the Slot digest s's own version names (execution.BuildApplyVersion).
func digestOf(t *testing.T, s slot) execution.SlotIdentityDigest {
	t.Helper()
	version, err := execution.BuildApplyVersion(s.contract(), s.epoch)
	if err != nil {
		t.Fatal(err)
	}
	return version.SlotDigest
}

// slotAt is the rig's Query Group's Slot of the round-th minute under epoch,
// one owner fence and one Segment throughout.
func slotAt(round int, epoch execution.StateApplyEpoch) slot {
	return slot{at: execution.EvaluationTime(60 * (round + 1)), epoch: epoch, segmentStart: 60, fence: fenceOf(3)}
}

// roundOwnDigest loads the series under s, as a Slot of a frozen Plan does,
// and writes those written says, each at the revision its store holds, under
// the version a Slot's own preflight builds: its Slot's digest.
func (rig *cacheRig) roundOwnDigest(s slot, series int, written func(int) bool, revision func(int) uint64) {
	rig.t.Helper()
	version, err := execution.BuildApplyVersion(s.contract(), s.epoch)
	if err != nil {
		rig.t.Fatal(err)
	}
	items := make([]execution.StatePreflightItem, series)
	var mutations []execution.StateMutation
	for index := range items {
		items[index] = execution.StatePreflightItem{Identity: seriesIdentity(index), ApplyVersion: version}
		if written(index) {
			mutations = append(mutations, seriesMutation(rig.t, seriesIdentity(index), version, revision(index), ""))
		}
	}
	ctx := context.Background()
	if _, err := rig.store.LoadRuntime(ctx, execution.StatePreflightRequest{Contract: s.contract(), Items: items, OwnerFence: s.fence}); err != nil {
		rig.t.Fatalf("LoadRuntime() error = %v", err)
	}
	fence := testApplyFence()
	fence.Fence = s.fence
	result, err := rig.store.ApplyRuntimeFenced(ctx, execution.StateApplyRequest{Contract: s.contract(), Retention: testRetention(),
		Items: mutations}, fence)
	if err != nil {
		rig.t.Fatalf("ApplyRuntimeFenced() error = %v", err)
	}
	for _, item := range result.Items {
		if item.Status != execution.StateApplied {
			rig.t.Fatalf("fixture: a write at %d answered %+v", s.at, result.Items)
		}
	}
	if stats := rig.store.StateCacheStats(); stats.Entries[StateCacheEntryCompact] != int64(series) {
		rig.t.Fatalf("fixture: at %d the cache holds %v, want all %d series compact", s.at, stats.Entries, series)
	}
}

// requireSlotDigests holds the Slot digests the compact tables hold to want,
// as the tables themselves hold them and as the cache's stats report them;
// and each table's digests to its members: every member names one, counted
// once, so the counts sum to the members.
func (rig *cacheRig) requireSlotDigests(round int, want ...execution.SlotIdentityDigest) {
	rig.t.Helper()
	reported := rig.store.StateCacheStats().CompactSlotDigests
	held := map[execution.SlotIdentityDigest]bool{}
	var entries int64
	rig.store.cache.mu.Lock()
	for _, plan := range rig.store.cache.compactPlans {
		named := 0
		for digest, counted := range plan.slotDigests {
			held[digest] = true
			named += counted.members
		}
		entries += int64(len(plan.slotDigests))
		if named != len(plan.members) {
			rig.store.cache.mu.Unlock()
			rig.t.Fatalf("after round %d a table's digests are named %d times by its %d members", round, named, len(plan.members))
		}
	}
	rig.store.cache.mu.Unlock()
	if reported != entries {
		rig.t.Fatalf("after round %d the stats report %d Slot digests and the tables hold %d", round, reported, entries)
	}
	if len(held) != len(want) || entries != int64(len(want)) {
		rig.t.Fatalf("after round %d the compact tables hold %d Slot digests %v, want %d %v", round, entries, held, len(want), want)
	}
	for _, digest := range want {
		if !held[digest] {
			rig.t.Fatalf("after round %d the compact tables hold %v, want %v", round, held, want)
		}
	}
}

// However long a Plan's members go on being written in part - each round a
// different few of them at the round's Slot, the rest left at the Slots they
// were last written at, as the segment skip leaves stable members - the Slot
// digests the cache reports (state_cache_compact_slot_digests) are the
// distinct Slots its members were last written at, as the rounds here keep
// them, so never more than the compact members. The members gone, none is
// reported.
func TestTheSlotDigestsHeldAreNeverMoreThanTheCompactMembers(t *testing.T) {
	const series, rounds = 6, 40
	rig := newCacheRig(t, 1<<20)
	lastWritten, writes := make([]int, series), make([]uint64, series)
	for round := 0; round < rounds; round++ {
		written := func(index int) bool { return round == 0 || (round*7+index*3)%5 == 0 }
		// Each member is written at the revision its store holds: the writes it has had.
		revisions := append([]uint64(nil), writes...)
		for index := range lastWritten {
			if written(index) {
				lastWritten[index] = round
				writes[index]++
			}
		}
		distinct := map[int]bool{}
		for _, at := range lastWritten {
			distinct[at] = true
		}
		rig.roundOwnDigest(slotAt(round, 1), series, written, func(index int) uint64 { return revisions[index] })
		stats := rig.store.StateCacheStats()
		if stats.CompactSlotDigests != int64(len(distinct)) || stats.CompactSlotDigests > stats.Entries[StateCacheEntryCompact] {
			t.Fatalf("after round %d the cache reports %d Slot digests for %d compact members, want the %d Slots they were last written at",
				round, stats.CompactSlotDigests, stats.Entries[StateCacheEntryCompact], len(distinct))
		}
		rig.now = rig.now.Add(time.Minute)
	}
	rig.store.DropStateCacheQueryGroup(frozenRef().Slot.QueryGroup)
	if stats := rig.store.StateCacheStats(); stats.CompactSlotDigests != 0 || stats.Entries[StateCacheEntryCompact] != 0 {
		t.Fatalf("the members gone, the cache reports %d Slot digests and %d compact members, want none", stats.CompactSlotDigests,
			stats.Entries[StateCacheEntryCompact])
	}
}
