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
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// mergeMemory is casMemoryBackend with a hook before each staged write.
type mergeMemory struct {
	*casMemoryBackend
	writes int
	before func(write int)
}

func (backend *mergeMemory) StageHashSegment(ctx context.Context, segment HashStageSegment) (HashDeltaOutcome, error) {
	backend.writes++
	if backend.before != nil {
		backend.before(backend.writes)
	}
	return backend.casMemoryBackend.StageHashSegment(ctx, segment)
}

func (backend *casMemoryBackend) RemoveStagedFields(_ context.Context, key, markerField string, marker []byte, fields []string,
) (HashDeltaOutcome, error) {
	if found, ok := backend.hashes[key][markerField]; !ok || string(found) != string(marker) {
		return HashDeltaOutcome{Status: HashStageLost}, nil
	}
	for _, field := range fields {
		delete(backend.hashes[key], field)
	}
	return HashDeltaOutcome{Status: HashDeltaApplied}, nil
}

func (backend *casMemoryBackend) SealStagedInPlace(_ context.Context, seal HashStageSeal) (HashDeltaOutcome, error) {
	if found, ok := backend.hashes[seal.Key][seal.MarkerField]; !ok || string(found) != string(seal.Marker) {
		return HashDeltaOutcome{Status: HashStageLost}, nil
	}
	delete(backend.hashes[seal.Key], seal.MarkerField)
	backend.hashes[seal.Key][seal.HeaderField] = append([]byte(nil), seal.Header...)
	return HashDeltaOutcome{Status: HashDeltaApplied}, nil
}

func (backend *casMemoryBackend) RemoveKeys(_ context.Context, keys []string) error {
	backend.commands = append(backend.commands, "DEL")
	for _, key := range keys {
		delete(backend.values, key)
		delete(backend.hashes, key)
	}
	return nil
}

func (backend *casMemoryBackend) RemoveHashFields(_ context.Context, key string, fields []string) error {
	backend.commands = append(backend.commands, "HDEL")
	backend.replyFields = append(backend.replyFields, len(fields))
	for _, field := range fields {
		delete(backend.hashes[key], field)
	}
	if len(backend.hashes[key]) == 0 {
		delete(backend.hashes, key)
	}
	return nil
}

func (backend *casMemoryBackend) HashLength(_ context.Context, key string) (int64, error) {
	return int64(len(backend.hashes[key])), nil
}

func (backend *casMemoryBackend) RankAdd(_ context.Context, key string, members []RankedMember, _ time.Duration) error {
	if backend.ranks == nil {
		backend.ranks = map[string]map[string]float64{}
	}
	if backend.ranks[key] == nil {
		backend.ranks[key] = map[string]float64{}
	}
	for _, member := range members {
		backend.ranks[key][member.Member] = member.Score
	}
	return nil
}

func (backend *casMemoryBackend) ranked(key string) []string {
	members := make([]string, 0, len(backend.ranks[key]))
	for member := range backend.ranks[key] {
		members = append(members, member)
	}
	sort.Slice(members, func(i, j int) bool {
		left, right := backend.ranks[key][members[i]], backend.ranks[key][members[j]]
		return left < right || (left == right && members[i] < members[j])
	})
	return members
}

func (backend *casMemoryBackend) RankRange(_ context.Context, key string, start, stop int64) ([]string, error) {
	members := backend.ranked(key)
	if start >= int64(len(members)) {
		return nil, nil
	}
	return members[start:min(stop+1, int64(len(members)))], nil
}

func (backend *casMemoryBackend) RankTrim(_ context.Context, key string, count int64) (int64, error) {
	members := backend.ranked(key)
	removed := min(count, int64(len(members)))
	for _, member := range members[:removed] {
		delete(backend.ranks[key], member)
	}
	if len(backend.ranks[key]) == 0 {
		delete(backend.ranks, key)
	}
	return removed, nil
}

func mergeStore(t *testing.T, backend Backend) *ExecutionStore {
	t.Helper()
	router, err := NewFixedRouter("target", backend)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewExecutionStore(ExecutionStoreOptions{
		Prefix: "alarmd", Router: router, MaxValueBytes: 4096, MaxItemsPerCall: 4,
		MinTTL: time.Minute, MaxTTL: 30 * 24 * time.Hour, RestartMargin: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// mergeRule is the rule a merge is given, as nodata.MergeSourceGroup states it: the entry last seen latest, the
// present one of entries seen as late; absent in all, piece 0's start where it took the group over, else the latest
// start.
func mergeRule(entries []execution.NoDataGroupMemory, judged *execution.CrossPieceJudgedGroup) execution.NoDataGroupMemory {
	var merged, latest execution.NoDataGroupMemory
	for index, entry := range entries {
		if index == 0 || entry.LastSeen > merged.LastSeen || (entry.LastSeen == merged.LastSeen && entry.FirstAbsent == 0) {
			merged = entry
		}
		if entry.FirstAbsent > latest.FirstAbsent {
			latest = entry
		}
	}
	if merged.FirstAbsent == 0 {
		return merged
	}
	if judged != nil {
		merged.FirstAbsent, merged.SuppressedAt, merged.LastSeen = judged.FirstAbsent, judged.SuppressedAt, max(merged.LastSeen, judged.LastSeen)
		return merged
	}
	merged.FirstAbsent, merged.SuppressedAt = latest.FirstAbsent, latest.SuppressedAt
	return merged
}

// mergeSource writes a source piece's memory - the Plan's, at shard - and returns its header as a load reads it.
func mergeSource(t *testing.T, store *ExecutionStore, shard execution.ShardRef, present int64, groups ...execution.NoDataGroupMemory,
) execution.NoDataMemorySnapshot {
	t.Helper()
	identity := noDataIdentityV2()
	identity.Shard = shard
	applied, err := store.ApplyNoData(context.Background(), execution.NoDataApplyRequest{Retention: planRetention(retentionEvery(5, time.Minute)),
		Contract: frozenRef(), Items: []execution.PlanNoDataMutation{noDataMutationFrom(t, execution.PlanNoDataMemoryUpdate{
			DerivedFrom: execution.NoDataRepresentationNone, Identity: identity, ApplyVersion: applyVersion(), ScheduleRevision: "plan-r1",
			RosterVersion: "HISTORY/1", PresentAsOf: present, Memory: groups})}})
	if err != nil || applied.Items[0].Status != execution.NoDataApplied {
		t.Fatalf("source %+v = %+v, %v", shard, applied, err)
	}
	headers, err := store.ReadNoDataHeaders(context.Background(), execution.NoDataLoadRequest{Contract: frozenRef(),
		Items: []execution.PlanNoDataLoadItem{{Identity: identity, ApplyVersion: applyVersion(), ScheduleRevision: "plan-r1", WithoutRenewal: true}}})
	if err != nil || headers.Items[0].Status != execution.NoDataMemoryFound {
		t.Fatalf("source %+v header = %+v, %v", shard, headers, err)
	}
	return headers.Items[0]
}

// mergeTarget is the merge identity of piece 0 of none: the unsplit Plan a re-split joined back into.
func mergeTarget() execution.PlanNoDataIdentity {
	identity := noDataIdentityV2()
	identity.Shard = execution.MergeShardOf(execution.ShardRef{})
	return identity
}

func mergeRequest(marker string, limit int, judged map[string]execution.CrossPieceJudgedGroup, sources ...execution.NoDataMemorySnapshot,
) execution.NoDataMergeRequest {
	present := int64(0)
	for _, source := range sources {
		present = max(present, source.PresentAsOf)
	}
	return execution.NoDataMergeRequest{Target: mergeTarget(), Sources: sources, Judged: judged, Limit: limit, Marker: []byte(marker),
		Merge: mergeRule, PresentAsOf: present, ApplyVersion: applyVersion(), ScheduleRevision: "plan-r1", RosterVersion: "HISTORY/1"}
}

// mergedGroups reads the merged record back as a load reads any memory.
func mergedGroups(t *testing.T, store *ExecutionStore) (execution.NoDataMemorySnapshot, map[string]execution.NoDataGroupMemory) {
	t.Helper()
	loaded, err := store.LoadNoData(context.Background(), execution.NoDataLoadRequest{Contract: frozenRef(),
		Items: []execution.PlanNoDataLoadItem{{Identity: mergeTarget(), ApplyVersion: applyVersion(), ScheduleRevision: "plan-r1",
			WithoutRenewal: true}}})
	if err != nil || loaded.Items[0].Status != execution.NoDataMemoryFound {
		t.Fatalf("the merged record = %+v, %v; want found", loaded, err)
	}
	groups := map[string]execution.NoDataGroupMemory{}
	for _, group := range loaded.Items[0].Groups {
		groups[group.GroupKey] = group
	}
	return loaded.Items[0], groups
}

var (
	mergeLow  = execution.SeriesHashShard(0, 2)
	mergeHigh = execution.SeriesHashShard(1, 2)
)

// A piece's several sources merge into one record, read as any memory: a group in several takes the entry seen latest;
// a group only in the source of the earlier PresentAsOf keeps the time that source saw it, not the later one the
// merged record is present as of; a group piece 0 took over starts where piece 0 said, and one no source still holds
// is there as piece 0 holds it (016 B9 6.1, item 3, point 14).
func TestAPiecesSourcesMergeIntoOneRecordAsTheirRuleSays(t *testing.T) {
	backend := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	store := mergeStore(t, backend)
	low := mergeSource(t, store, mergeLow, 900,
		execution.NoDataGroupMemory{GroupKey: "both", LastSeen: 900},
		execution.NoDataGroupMemory{GroupKey: "low-only", LastSeen: 900},
		execution.NoDataGroupMemory{GroupKey: "absent", LastSeen: 600, FirstAbsent: 660})
	high := mergeSource(t, store, mergeHigh, 1_000,
		execution.NoDataGroupMemory{GroupKey: "both", LastSeen: 840, FirstAbsent: 900},
		execution.NoDataGroupMemory{GroupKey: "absent", LastSeen: 720, FirstAbsent: 780})
	judged := map[string]execution.CrossPieceJudgedGroup{"absent": {FirstAbsent: 780, LastSeen: 720, SuppressedAt: 1_200},
		"forgotten": {FirstAbsent: 300, LastSeen: 240}}
	result, err := store.MergeNoDataSources(context.Background(), mergeRequest("one", 0, judged, low, high))
	if err != nil || result.Status != execution.NoDataMerged || result.Groups != 4 {
		t.Fatalf("merge = %+v, %v; want merged, four groups", result, err)
	}
	header, groups := mergedGroups(t, store)
	want := map[string]execution.NoDataGroupMemory{
		"both":      {GroupKey: "both", LastSeen: 900},
		"low-only":  {GroupKey: "low-only", LastSeen: 900},
		"absent":    {GroupKey: "absent", LastSeen: 720, FirstAbsent: 780, SuppressedAt: 1_200},
		"forgotten": {GroupKey: "forgotten", LastSeen: 240, FirstAbsent: 300},
	}
	if header.PresentAsOf != 1_000 || !reflect.DeepEqual(groups, want) {
		t.Fatalf("merged present as of %d, groups %v; want 1000 and %v", header.PresentAsOf, groups, want)
	}
}

// Two merges of one record that overlap leave what one merge alone leaves: the later one starts the record over under
// its own marker, and the earlier one, writing behind a marker no longer its own, stops (016 B9 6.1, item 3, point
// 14).
func TestTwoOverlappingMergesLeaveWhatOneLeaves(t *testing.T) {
	sources := func(store *ExecutionStore) []execution.NoDataMemorySnapshot {
		return []execution.NoDataMemorySnapshot{
			mergeSource(t, store, mergeLow, 900, execution.NoDataGroupMemory{GroupKey: "a", LastSeen: 900},
				execution.NoDataGroupMemory{GroupKey: "b", LastSeen: 600, FirstAbsent: 660}),
			mergeSource(t, store, mergeHigh, 1_000, execution.NoDataGroupMemory{GroupKey: "b", LastSeen: 1_000})}
	}
	alone := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	aloneStore := mergeStore(t, alone)
	if result, err := aloneStore.MergeNoDataSources(context.Background(), mergeRequest("alone", 0, nil, sources(aloneStore)...)); err != nil ||
		result.Status != execution.NoDataMerged {
		t.Fatalf("one merge = %+v, %v", result, err)
	}
	_, want := mergedGroups(t, aloneStore)

	backend := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	store := mergeStore(t, backend)
	given := sources(store)
	var later execution.NoDataMergeResult
	afterLater := 0
	backend.writes = 0
	backend.before = func(write int) {
		if write == 2 {
			backend.before = nil
			later, _ = store.MergeNoDataSources(context.Background(), mergeRequest("later", 0, nil, given...))
			afterLater = backend.writes
		}
	}
	earlier, err := store.MergeNoDataSources(context.Background(), mergeRequest("earlier", 0, nil, given...))
	if err != nil || earlier.Status != execution.NoDataMergeLost || later.Status != execution.NoDataMerged {
		t.Fatalf("the earlier merge %+v (%v), the later %+v; want the earlier lost and the later merged", earlier, err, later)
	}
	if backend.writes != afterLater {
		t.Fatalf("the earlier merge wrote %d times past the write it lost the record on, want it stopped there", backend.writes-afterLater)
	}
	if _, got := mergedGroups(t, store); !reflect.DeepEqual(got, want) {
		t.Fatalf("after two merges the record holds %v, want what one merge leaves, %v", got, want)
	}
}

// Past its limit the record keeps the groups piece 0 took over, then the other absent ones, then the present ones seen
// latest - of groups ranked alike, the first by key - and drops the rest, its ranked index removed with them (016 B9
// 6.1, item 3, point 14).
func TestAMergedRecordPastItsLimitKeepsTheTakenOverAndAbsentFirst(t *testing.T) {
	backend := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	store := mergeStore(t, backend)
	low := mergeSource(t, store, mergeLow, 1_000,
		execution.NoDataGroupMemory{GroupKey: "present-b", LastSeen: 1_000}, execution.NoDataGroupMemory{GroupKey: "present-a", LastSeen: 1_000},
		execution.NoDataGroupMemory{GroupKey: "present-old", LastSeen: 999},
		execution.NoDataGroupMemory{GroupKey: "absent", LastSeen: 1_000, FirstAbsent: 1_060})
	high := mergeSource(t, store, mergeHigh, 1_000, execution.NoDataGroupMemory{GroupKey: "taken", LastSeen: 600, FirstAbsent: 660})
	judged := map[string]execution.CrossPieceJudgedGroup{"taken": {FirstAbsent: 660, LastSeen: 600}}
	result, err := store.MergeNoDataSources(context.Background(), mergeRequest("one", 3, judged, low, high))
	if err != nil || result.Status != execution.NoDataMerged || result.Groups != 3 || result.Dropped != 2 {
		t.Fatalf("merge = %+v, %v; want three kept, two dropped", result, err)
	}
	_, groups := mergedGroups(t, store)
	kept := make([]string, 0, len(groups))
	for key := range groups {
		kept = append(kept, key)
	}
	sort.Strings(kept)
	if !reflect.DeepEqual(kept, []string{"absent", "present-a", "taken"}) || len(backend.ranks) != 0 {
		t.Fatalf("kept %v, indexes left %v; want taken, absent and present-a - present-b ranks alike and after it by key, "+
			"present-old a second older - and no index", kept, backend.ranks)
	}
}

// A group's rank orders by its class before its time: a taken-over group seen a second later than an absent one, and
// an absent one a second later than a present one, still rank first (016 B9 6.1, item 3, point 14).
func TestAMergedGroupsRankOrdersByClassBeforeTime(t *testing.T) {
	taken := noDataMergeRank(execution.NoDataGroupMemory{LastSeen: 1_788_000_001, FirstAbsent: 1_788_000_060}, true)
	absent := noDataMergeRank(execution.NoDataGroupMemory{LastSeen: 1_788_000_000, FirstAbsent: 1_788_000_060}, false)
	present := noDataMergeRank(execution.NoDataGroupMemory{LastSeen: 1_787_999_999}, false)
	later := noDataMergeRank(execution.NoDataGroupMemory{LastSeen: 1_788_000_000}, false)
	if !(taken < absent && absent < present && later < present) {
		t.Fatalf("ranks taken %v, absent %v, present %v, present later %v; want taken < absent < present, later present first",
			taken, absent, present, later)
	}
}

// A group a later source saw later than an earlier one listed it absent is present in the merged record: the merge
// applies its rule to what the record already holds of the group, not first come first kept (016 B9 6.1, item 3,
// point 14).
func TestALaterSourceThatSawAGroupLaterWinsTheMerge(t *testing.T) {
	backend := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	store := mergeStore(t, backend)
	low := mergeSource(t, store, mergeLow, 900, execution.NoDataGroupMemory{GroupKey: "back", LastSeen: 600, FirstAbsent: 660})
	high := mergeSource(t, store, mergeHigh, 1_000, execution.NoDataGroupMemory{GroupKey: "back", LastSeen: 1_000})
	if result, err := store.MergeNoDataSources(context.Background(), mergeRequest("one", 0, nil, low, high)); err != nil ||
		result.Status != execution.NoDataMerged {
		t.Fatalf("merge = %+v, %v", result, err)
	}
	if _, groups := mergedGroups(t, store); groups["back"] != (execution.NoDataGroupMemory{GroupKey: "back", LastSeen: 1_000}) {
		t.Fatalf("back merged as %+v, want present as of 1000, as the later source saw it", groups["back"])
	}
}

// A merge given no limit of the Plan's own keeps the store's: the bound the record's write is held to, so the merge
// never hands a round more groups than its write may keep (016 B9 6.1, item 3, point 14).
func TestAMergeWithNoLimitOfItsOwnKeepsTheStores(t *testing.T) {
	backend := &mergeMemory{casMemoryBackend: &casMemoryBackend{values: map[string][]byte{}}}
	router, err := NewFixedRouter("target", backend)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewExecutionStore(ExecutionStoreOptions{Prefix: "alarmd", Router: router, MaxValueBytes: 4096, MaxItemsPerCall: 4,
		MinTTL: time.Minute, MaxTTL: 30 * 24 * time.Hour, RestartMargin: time.Minute, MaxNoDataGroups: 2})
	if err != nil {
		t.Fatal(err)
	}
	low := mergeSource(t, store, mergeLow, 1_000, execution.NoDataGroupMemory{GroupKey: "a", LastSeen: 1_000},
		execution.NoDataGroupMemory{GroupKey: "b", LastSeen: 999})
	high := mergeSource(t, store, mergeHigh, 1_000, execution.NoDataGroupMemory{GroupKey: "c", LastSeen: 998})
	result, err := store.MergeNoDataSources(context.Background(), mergeRequest("one", 0, nil, low, high))
	if err != nil || result.Status != execution.NoDataMerged || result.Groups != 2 || result.Dropped != 1 {
		t.Fatalf("merge = %+v, %v; want the store's two kept, one dropped", result, err)
	}
}
