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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// crossPieceRedis is an execution store over a real Redis, and a client on it to look at what the store wrote.
func crossPieceRedis(t *testing.T) (*ExecutionStore, *redis.Client) {
	t.Helper()
	executable := redistest.Server(t)
	address := reserveTCPAddress(t)
	startRedisServer(t, executable, address)
	backend, err := NewRedisBackend(RedisBackendOptions{Address: address, DialTimeout: time.Second, ReadTimeout: time.Second,
		WriteTimeout: time.Second, PoolSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	waitRedisReady(t, backend)
	router, err := NewFixedRouter("target", backend)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewExecutionStore(ExecutionStoreOptions{Prefix: "alarmd", Router: router, MaxValueBytes: 4096, MaxItemsPerCall: 4,
		MinTTL: time.Minute, MaxTTL: 30 * 24 * time.Hour, RestartMargin: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return store, client
}

// crossPieceOf is piece index of count of one Plan.
func crossPieceOf(index, count int) execution.CrossPieceIdentity {
	return execution.CrossPieceIdentity{
		Plan:            execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"},
		StateGeneration: "generation-1", Shard: execution.SeriesHashShard(index, count),
	}
}

// Each piece's record of a period is read back by any piece of the split, in the order asked: a piece that wrote none
// of the period is missing, one written by a later build unreadable. A record lives the periods piece 0 may still read
// it in - the lag it judges after, the periods a realtime Slot may run late by, and one more (016 B9 section 6.2, item
// 4) - and no longer. The read is one MGET, counted as the store's reads are.
func TestAPiecesRecordOfAPeriodIsReadByEveryPieceForThePeriodsPieceZeroMayReadIt(t *testing.T) {
	if want := execution.CrossPieceJudgeLagPeriods + execution.RealtimeCompletionDeadlineOffsetSeconds/execution.RealtimePeriodSeconds + 1; execution.CrossPieceRecordPeriods < want {
		t.Fatalf("records kept %d periods, want at least %d", execution.CrossPieceRecordPeriods, want)
	}
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	const period = execution.EvaluationTime(1_700_000_040)
	pieces := crossPieceOf(0, 4).Pieces()
	if err := store.WriteCrossPieceRecord(ctx, pieces[0], period,
		execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompletePartial}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCrossPieceRecord(ctx, pieces[2], period, execution.CrossPieceRecord{SawAny: true, Candidates: 3}); err != nil {
		t.Fatal(err)
	}
	later, err := CrossPieceRecordKeyV1("alarmd", pieces[3], period)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, later, `{"schema":"alarmd-cross-piece-record","version":2,"saw_any":true}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	before := store.StateReadStats()
	reads, err := store.ReadCrossPieceRecords(ctx, pieces, period)
	if err != nil {
		t.Fatal(err)
	}
	after := store.StateReadStats()
	if calls, keys := after.Calls[StateReadCrossPieceRecords]-before.Calls[StateReadCrossPieceRecords],
		after.Keys[StateReadCrossPieceRecords]-before.Keys[StateReadCrossPieceRecords]; calls != 1 || keys != 4 {
		t.Fatalf("the read counted %d calls of %d keys under %s, want one of the four pieces' records", calls, keys,
			StateReadCrossPieceRecords)
	}
	want := []execution.CrossPieceRecordRead{
		{Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompletePartial}},
		{Status: execution.CrossPieceRecordMissing},
		{Status: execution.CrossPieceRecordFound, Record: execution.CrossPieceRecord{SawAny: true, Candidates: 3}},
		{Status: execution.CrossPieceRecordUnreadable},
	}
	if !reflect.DeepEqual(reads, want) {
		t.Fatalf("records of the period %+v, want %+v", reads, want)
	}
	if reads[0].Record.Complete() || !reads[2].Record.Complete() {
		t.Fatalf("piece 0's record complete %t, piece 2's %t; want piece 0's incomplete and piece 2's complete",
			reads[0].Record.Complete(), reads[2].Record.Complete())
	}
	next, err := store.ReadCrossPieceRecords(ctx, pieces, period+execution.RealtimePeriodSeconds)
	if err != nil {
		t.Fatal(err)
	}
	for index, read := range next {
		if read.Status != execution.CrossPieceRecordMissing {
			t.Fatalf("piece %d's record of the next period %+v, want missing", index, read)
		}
	}
	key, err := CrossPieceRecordKeyV1("alarmd", pieces[2], period)
	if err != nil {
		t.Fatal(err)
	}
	life := time.Duration(execution.CrossPieceRecordPeriods*execution.RealtimePeriodSeconds) * time.Second
	if ttl := client.PTTL(ctx, key).Val(); ttl <= life-time.Second || ttl > life {
		t.Fatalf("a record lives %s, want %s", ttl, life)
	}
}

// Each of a piece's two hashes keeps each group with its period across writes: a write puts some and drops others at
// once, the other hash and every other piece's untouched; each lives a generation's floor from its last write (016
// B9 section 6.2, items 2 and 3). A group put and dropped at once, a piece that is no piece, and a hash a later build
// wrote are refused.
func TestAPiecesGroupHashesKeepEachGroupsPeriodAcrossWrites(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	piece, other := crossPieceOf(1, 2), crossPieceOf(0, 2)
	steps := []struct {
		set  execution.CrossPieceGroupSet
		put  map[string]execution.EvaluationTime
		drop []string
	}{
		{execution.CrossPieceCandidates, map[string]execution.EvaluationTime{"host=a": 100, "host=b": 160}, nil},
		{execution.CrossPieceCandidates, map[string]execution.EvaluationTime{"host=c": 220}, []string{"host=a"}},
	}
	for _, step := range steps {
		if err := store.ApplyCrossPieceGroups(ctx, piece, step.set, step.put, step.drop); err != nil {
			t.Fatal(err)
		}
	}
	for _, check := range []struct {
		piece execution.CrossPieceIdentity
		set   execution.CrossPieceGroupSet
		want  map[string]execution.EvaluationTime
	}{
		{piece, execution.CrossPieceCandidates, map[string]execution.EvaluationTime{"host=b": 160, "host=c": 220}},
		{other, execution.CrossPieceCandidates, map[string]execution.EvaluationTime{}},
	} {
		got, err := store.ReadCrossPieceGroups(ctx, check.piece, check.set)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, check.want) {
			t.Fatalf("piece %d's %s %v, want %v", check.piece.Shard.Index, check.set, got, check.want)
		}
	}
	back := map[string]execution.CrossPieceReturn{"host=x": {At: 280, Since: 160}}
	if err := store.ApplyCrossPieceReturned(ctx, piece, back, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ReadCrossPieceReturned(ctx, piece); err != nil || !reflect.DeepEqual(got, back) {
		t.Fatalf("piece's returned %v (%v), want %v", got, err, back)
	}
	key, err := CrossPieceGroupsKeyV1("alarmd", piece, execution.CrossPieceCandidates)
	if err != nil {
		t.Fatal(err)
	}
	if ttl := client.PTTL(ctx, key).Val(); ttl <= GenerationScopedFloor-time.Minute || ttl > GenerationScopedFloor {
		t.Fatalf("a hash lives %s, want %s", ttl, GenerationScopedFloor)
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates,
		map[string]execution.EvaluationTime{"host=b": 340}, []string{"host=b"}); err == nil {
		t.Fatal("a group put and dropped at once was written")
	}
	unsplit := piece
	unsplit.Shard = execution.ShardRef{}
	if err := store.ApplyCrossPieceGroups(ctx, unsplit, execution.CrossPieceCandidates,
		map[string]execution.EvaluationTime{"host=b": 340}, nil); err == nil {
		t.Fatal("a Plan not split wrote cross-piece groups")
	}
	if err := client.HSet(ctx, key, crossPieceHeaderField, `{"schema":"alarmd-cross-piece-groups","version":2,"revision":9}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates,
		map[string]execution.EvaluationTime{"host=d": 400}, nil); err == nil {
		t.Fatal("a hash a later build wrote was written over")
	}
	if _, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates); err == nil {
		t.Fatal("a hash a later build wrote was read")
	}
}

// A piece is a piece of a series hash split: its pieces are named by that, so a piece cut any other way is refused by
// name rather than read as N pieces that never wrote. A write of more groups than one script should carry - a piece
// whose every remembered group went absent at once, its candidates its whole memory - goes in chunks, each proving
// the header the chunk before it wrote, and every group lands. A group named as the header is refused (016 B9 section
// 6.2, items 2 and 9).
func TestACrossPieceWriteIsOfASeriesHashPieceInChunksAndNeverOverTheHeader(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	host := crossPieceOf(1, 2)
	host.Shard = execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	if err := store.ApplyCrossPieceGroups(ctx, host, execution.CrossPieceCandidates,
		map[string]execution.EvaluationTime{"host=a": 100}, nil); err == nil || !strings.Contains(err.Error(), execution.SeriesHashDimension) {
		t.Fatalf("a piece cut by a host key: %v, want it refused as not a series hash piece", err)
	}
	if err := store.WriteCrossPieceRecord(ctx, host, 100, execution.CrossPieceRecord{}); err == nil {
		t.Fatal("a piece cut by a host key wrote a record")
	}
	piece := crossPieceOf(1, 2)
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates,
		map[string]execution.EvaluationTime{crossPieceHeaderField: 100}, nil); err == nil {
		t.Fatal("a group named as the header was written")
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates, nil, []string{crossPieceHeaderField}); err == nil {
		t.Fatal("a group named as the header was dropped")
	}
	const groups = 2*crossPieceGroupsChunk + 1
	put := make(map[string]execution.EvaluationTime, groups)
	for index := 0; index < groups; index++ {
		put[fmt.Sprintf("host=%06d", index)] = execution.EvaluationTime(index)
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates, put, nil); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, put) {
		t.Fatalf("%d groups read back of %d written", len(got), len(put))
	}
	key, err := CrossPieceGroupsKeyV1("alarmd", piece, execution.CrossPieceCandidates)
	if err != nil {
		t.Fatal(err)
	}
	var header crossPieceGroupsHeader
	if err := json.Unmarshal([]byte(client.HGet(ctx, key, crossPieceHeaderField).Val()), &header); err != nil || header.Revision != 3 {
		t.Fatalf("the header after a write of %d groups: %+v (%v), want revision 3, one a chunk of %d", groups, header, err,
			crossPieceGroupsChunk)
	}
}

// A split's confirmed watermark is written by its piece 0 alone and read by every piece of the split, in the order
// asked, one MGET counted as the store's reads are (016 B9 section 6.2, item 4): a split cut again names a new piece 0
// and reads missing - its J unknown - and a watermark a later build wrote reads unreadable. It lives as the pieces'
// hashes do.
func TestASplitsConfirmedWatermarkIsWrittenByPieceZeroAndReadByEveryPiece(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	pieces := crossPieceOf(0, 4).Pieces()
	confirmation := execution.CrossPieceConfirmation{Confirmed: 1_700_000_040, StuckSince: 1_700_000_100, StuckPiece: 2,
		StuckReason: "record_missing"}
	if err := store.WriteCrossPieceConfirmation(ctx, pieces[1], confirmation); err == nil {
		t.Fatal("piece 1 wrote its split's watermark; only piece 0 does")
	}
	if err := store.WriteCrossPieceConfirmation(ctx, pieces[0], confirmation); err != nil {
		t.Fatal(err)
	}
	other := crossPieceOf(0, 4)
	other.Plan.StrategyID = "1002"
	later, err := CrossPieceConfirmationKeyV1("alarmd", other)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, later, `{"schema":"alarmd-cross-piece-confirmed","version":2,"confirmed":1}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	asked := []execution.CrossPieceIdentity{pieces[3], crossPieceOf(1, 8), other, pieces[0]}
	before := store.StateReadStats()
	reads, err := store.ReadCrossPieceConfirmations(ctx, asked)
	if err != nil {
		t.Fatal(err)
	}
	after := store.StateReadStats()
	if calls, keys := after.Calls[StateReadCrossPieceConfirmations]-before.Calls[StateReadCrossPieceConfirmations],
		after.Keys[StateReadCrossPieceConfirmations]-before.Keys[StateReadCrossPieceConfirmations]; calls != 1 || keys != 4 {
		t.Fatalf("the read counted %d calls of %d keys under %s, want one of the four asked", calls, keys,
			StateReadCrossPieceConfirmations)
	}
	want := []execution.CrossPieceConfirmationRead{
		{Status: execution.CrossPieceRecordFound, Confirmation: confirmation},
		{Status: execution.CrossPieceRecordMissing},
		{Status: execution.CrossPieceRecordUnreadable},
		{Status: execution.CrossPieceRecordFound, Confirmation: confirmation},
	}
	if !reflect.DeepEqual(reads, want) {
		t.Fatalf("watermarks %+v, want %+v", reads, want)
	}
	key, err := CrossPieceConfirmationKeyV1("alarmd", pieces[2])
	if err != nil {
		t.Fatal(err)
	}
	if ttl := client.TTL(ctx, key).Val(); ttl <= GenerationScopedFloor-time.Minute || ttl > GenerationScopedFloor {
		t.Fatalf("the watermark lives %v, want about %v", ttl, GenerationScopedFloor)
	}
}

// Piece 0's record of the groups it took over is one hash a Plan's generation, not a piece's (016 B9 section 6.2, item
// 3): it is read back as written, a group's three periods each, its changes put and dropped at once; a group both put
// and dropped, or named as the header, is refused. It lives what the Plan's no-data memory a write gives lives, and a
// read renews it as a memory read is renewed. A new generation reads empty and leaves the old one to expire: nothing
// reading the new one renews the old.
func TestPieceZerosTakenOverGroupsLiveAsTheNoDataMemoryAndANewGenerationStartsEmpty(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	piece := crossPieceOf(0, 4)
	identity := execution.CrossPieceJudgedIdentity{Plan: piece.Plan, StateGeneration: piece.StateGeneration}
	levels := retentionEvery(4320, time.Minute)
	retention := execution.GenerationRetention{ByPlan: map[execution.PlanIdentity][]execution.StateRetentionRequirement{piece.Plan: levels}}
	put := map[string]execution.CrossPieceJudgedGroup{
		"host=a": {FirstAbsent: 1_700_000_100, LastSeen: 1_700_000_040},
		"host=b": {FirstAbsent: 1_700_000_160, LastSeen: 1_700_000_100, SuppressedAt: 1_700_003_700},
		"host=c": {FirstAbsent: 1_700_000_220, LastSeen: 1_700_000_160},
	}
	if err := store.ApplyCrossPieceJudged(ctx, identity, retention, put, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyCrossPieceJudged(ctx, identity, retention,
		map[string]execution.CrossPieceJudgedGroup{"host=d": {FirstAbsent: 1_700_000_280, LastSeen: 1_700_000_220}}, []string{"host=c"}); err != nil {
		t.Fatal(err)
	}
	for name, drop := range map[string][]string{"both": {"host=a"}, "header": {"_ header"}} {
		if err := store.ApplyCrossPieceJudged(ctx, identity, retention, map[string]execution.CrossPieceJudgedGroup{
			"host=a": {FirstAbsent: 1}}, drop); err == nil {
			t.Fatalf("%s: a write putting and dropping %v was taken", name, drop)
		}
	}
	key, err := CrossPieceJudgedKeyV1("alarmd", identity)
	if err != nil {
		t.Fatal(err)
	}
	lives := renewedTo(t, levels)
	if lives <= GenerationScopedFloor {
		t.Fatalf("fixture: the memory lives %v, want it past the floor %v, so a hash living the floor reads apart", lives,
			GenerationScopedFloor)
	}
	if ttl := client.TTL(ctx, key).Val(); ttl <= lives-time.Minute || ttl > lives {
		t.Fatalf("the hash lives %v from its write, want about %v, the memory's", ttl, lives)
	}
	// Shortened, then read: first by a new generation, which reads nothing and renews nothing of the old one; then by
	// its own, which renews it - the first ask of the key, before the renewal gate holds any answer about it.
	if err := client.Expire(ctx, key, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	next := identity
	next.StateGeneration = "generation-2"
	if fresh, err := store.ReadCrossPieceJudged(ctx, next, levels); err != nil || len(fresh) != 0 {
		t.Fatalf("a new generation read %+v (%v), want nothing taken over", fresh, err)
	}
	if ttl := client.TTL(ctx, key).Val(); ttl > time.Hour {
		t.Fatalf("reading the new generation renewed the old one to %v", ttl)
	}
	got, err := store.ReadCrossPieceJudged(ctx, identity, levels)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]execution.CrossPieceJudgedGroup{"host=a": put["host=a"], "host=b": put["host=b"],
		"host=d": {FirstAbsent: 1_700_000_280, LastSeen: 1_700_000_220}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("taken over %+v, want %+v", got, want)
	}
	if ttl := client.TTL(ctx, key).Val(); ttl <= lives-time.Minute {
		t.Fatalf("a read left the hash %v, want it renewed to about %v", ttl, lives)
	}
	if err := client.HSet(ctx, key, "host=e", "not,three").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadCrossPieceJudged(ctx, identity, levels); err == nil {
		t.Fatal("a group whose periods do not read was read")
	}
}

// Each piece's roster account of a period is read back by piece 0, in the order asked, one MGET counted as the store's
// reads are, its bits as written: a piece that wrote none of the period is missing, one a later build wrote
// unreadable. It lives as the piece's record of the period does (016 B9 section 6.2, item 5).
func TestAPiecesRosterAccountOfAPeriodIsReadAsItsRecordIs(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	const period = execution.EvaluationTime(1_700_000_040)
	pieces := crossPieceOf(0, 3).Pieces()
	written := execution.CrossPieceRoster{Version: "TARGET_PLAN/v2/abc", PublishedAtMillis: 1_700_000_000_000, Seen: []byte{0b101, 0xff}}
	if err := store.WriteCrossPieceRoster(ctx, pieces[0], period, written); err != nil {
		t.Fatal(err)
	}
	later, err := CrossPieceRosterKeyV1("alarmd", pieces[2], period)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, later, `{"schema":"alarmd-cross-piece-roster","version":2}`, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	before := store.StateReadStats()
	reads, err := store.ReadCrossPieceRosters(ctx, pieces, period)
	if err != nil {
		t.Fatal(err)
	}
	after := store.StateReadStats()
	if calls, keys := after.Calls[StateReadCrossPieceRosters]-before.Calls[StateReadCrossPieceRosters],
		after.Keys[StateReadCrossPieceRosters]-before.Keys[StateReadCrossPieceRosters]; calls != 1 || keys != 3 {
		t.Fatalf("the read counted %d calls of %d keys under %s, want one of the three pieces'", calls, keys, StateReadCrossPieceRosters)
	}
	want := []execution.CrossPieceRosterRead{
		{Status: execution.CrossPieceRecordFound, Roster: written},
		{Status: execution.CrossPieceRecordMissing},
		{Status: execution.CrossPieceRecordUnreadable},
	}
	if !reflect.DeepEqual(reads, want) {
		t.Fatalf("rosters %+v, want %+v", reads, want)
	}
	key, err := CrossPieceRosterKeyV1("alarmd", pieces[0], period)
	if err != nil {
		t.Fatal(err)
	}
	lives := time.Duration(execution.CrossPieceRecordPeriods*execution.RealtimePeriodSeconds) * time.Second
	if ttl := client.TTL(ctx, key).Val(); ttl <= lives-time.Minute || ttl > lives {
		t.Fatalf("the account lives %v, want about %v, as the record", ttl, lives)
	}
}

// A split's candidates, returned and taken-over hashes are read a page a command, never whole: each may hold every
// group of a piece's memory, and one HGETALL of a hundred thousand holds Redis for tens of milliseconds (016 B9
// section 6.1, item 3, point 12). A field a page returns again reads once.
func TestASplitsHashesAreReadAPageACommand(t *testing.T) {
	backend := &casMemoryBackend{values: map[string][]byte{}}
	store := mergeStore(t, backend)
	ctx := context.Background()
	piece := crossPieceOf(1, 2)
	candidates := make(map[string]execution.EvaluationTime, 2500)
	for index := range 2500 {
		candidates[fmt.Sprintf("host=%04d", index)] = execution.EvaluationTime(1_700_000_000 + index)
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates, candidates, nil); err != nil {
		t.Fatal(err)
	}
	identity := execution.CrossPieceJudgedIdentity{Plan: piece.Plan, StateGeneration: piece.StateGeneration}
	levels := retentionEvery(4320, time.Minute)
	retention := execution.GenerationRetention{ByPlan: map[execution.PlanIdentity][]execution.StateRetentionRequirement{piece.Plan: levels}}
	judged := make(map[string]execution.CrossPieceJudgedGroup, 1500)
	for index := range 1500 {
		judged[fmt.Sprintf("host=%04d", index)] = execution.CrossPieceJudgedGroup{FirstAbsent: 1_700_000_100, LastSeen: 1_700_000_040}
	}
	if err := store.ApplyCrossPieceJudged(ctx, identity, retention, judged, nil); err != nil {
		t.Fatal(err)
	}
	backend.commands, backend.replyFields, backend.scanRepeat = nil, nil, true
	read, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates)
	if err != nil || !reflect.DeepEqual(read, candidates) {
		t.Fatalf("read %d candidates, %v; want the %d written", len(read), err, len(candidates))
	}
	held, err := store.ReadCrossPieceJudged(ctx, identity, levels)
	if err != nil || !reflect.DeepEqual(held, judged) {
		t.Fatalf("read %d taken over, %v; want the %d written", len(held), err, len(judged))
	}
	for index, command := range backend.commands {
		if command == "HGETALL" {
			t.Fatalf("command %d read a hash whole: %v", index, backend.commands)
		}
	}
	pages := 0
	for _, fields := range backend.replyFields {
		if fields > crossPieceScanCount+1 {
			t.Fatalf("a page of %d fields, want at most %d (and the one repeated)", fields, crossPieceScanCount)
		}
		pages++
	}
	if pages < 5 {
		t.Fatalf("%d pages for %d fields; want them read a page a command", pages, len(candidates)+len(judged))
	}
}

// Once a Plan is joined back unsplit, what its split kept of its groups spanning pieces is cleared (016 B9 section 6.1,
// item 3, point 4): each piece's candidates and returned hashes and the taken-over hash a page a command, HSCAN then
// HDEL, never one DEL of the whole; the split's watermark, one small key, by DEL. A piece's record of a period is left
// to its lifetime: no later split reads it. A piece of another dimension or another Plan is refused.
func TestAJoinedSplitsHashesAndWatermarkAreClearedAPageACommand(t *testing.T) {
	backend := &casMemoryBackend{values: map[string][]byte{}}
	store := mergeStore(t, backend)
	ctx := context.Background()
	pieces := []execution.CrossPieceIdentity{crossPieceOf(0, 2), crossPieceOf(1, 2)}
	groups := make(map[string]execution.EvaluationTime, 2500)
	for index := range 2500 {
		groups[fmt.Sprintf("host=%04d", index)] = execution.EvaluationTime(1_700_000_000 + index)
	}
	backs := make(map[string]execution.CrossPieceReturn, len(groups))
	for group, at := range groups {
		backs[group] = execution.CrossPieceReturn{At: at, Since: at - 60}
	}
	for _, piece := range pieces {
		if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates, groups, nil); err != nil {
			t.Fatal(err)
		}
		if err := store.ApplyCrossPieceReturned(ctx, piece, backs, nil); err != nil {
			t.Fatal(err)
		}
	}
	identity := execution.CrossPieceJudgedIdentity{Plan: pieces[0].Plan, StateGeneration: pieces[0].StateGeneration}
	levels := retentionEvery(4320, time.Minute)
	retention := execution.GenerationRetention{ByPlan: map[execution.PlanIdentity][]execution.StateRetentionRequirement{identity.Plan: levels}}
	if err := store.ApplyCrossPieceJudged(ctx, identity, retention,
		map[string]execution.CrossPieceJudgedGroup{"host=a": {FirstAbsent: 1_700_000_100, LastSeen: 1_700_000_040}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCrossPieceConfirmation(ctx, pieces[0], execution.CrossPieceConfirmation{Confirmed: 1_700_000_100}); err != nil {
		t.Fatal(err)
	}
	backend.commands, backend.replyFields = nil, nil
	if err := store.ClearCrossPieceSplit(ctx, identity, pieces); err != nil {
		t.Fatal(err)
	}
	commands, pages := append([]string(nil), backend.commands...), append([]int(nil), backend.replyFields...)
	deletes := 0
	for _, command := range commands {
		switch command {
		case "DEL":
			deletes++
		case "HSCAN", "HDEL":
		default:
			t.Fatalf("cleared with %s: %v", command, commands)
		}
	}
	if deletes != 1 {
		t.Fatalf("%d DEL among %v; want the watermark's alone, a record of a period not among them", deletes, commands)
	}
	for _, fields := range pages {
		if fields > crossPieceScanCount {
			t.Fatalf("a page of %d fields, want at most %d", fields, crossPieceScanCount)
		}
	}
	for _, piece := range pieces {
		if left, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceCandidates); err != nil || len(left) != 0 {
			t.Fatalf("piece %d candidates: %d left, %v; want none", piece.Shard.Index, len(left), err)
		}
		if left, err := store.ReadCrossPieceReturned(ctx, piece); err != nil || len(left) != 0 {
			t.Fatalf("piece %d returned: %d left, %v; want none", piece.Shard.Index, len(left), err)
		}
	}
	if held, err := store.ReadCrossPieceJudged(ctx, identity, levels); err != nil || len(held) != 0 {
		t.Fatalf("taken over: %d left, %v; want none", len(held), err)
	}
	if read, err := store.ReadCrossPieceConfirmations(ctx, pieces[:1]); err != nil || read[0].Status != execution.CrossPieceRecordMissing {
		t.Fatalf("watermark %+v, %v; want it gone", read, err)
	}
	host := crossPieceOf(1, 2)
	host.Shard = execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	other := crossPieceOf(1, 2)
	other.Plan.StrategyID = "1002"
	for name, piece := range map[string]execution.CrossPieceIdentity{"another dimension": host, "another Plan": other} {
		if err := store.ClearCrossPieceSplit(ctx, identity, []execution.CrossPieceIdentity{piece}); err == nil {
			t.Errorf("a piece of %s was cleared", name)
		}
	}
}

// A piece's returned hash keeps each group's return with the last sighting before it, as one entry (016 B9 section 6.2,
// item 3). One of another shape - an entry of the return alone, a header of another schema - is one this build cannot
// read, refused by name, as is a candidate hash's entry that is no round; and the candidate hash's methods do not reach
// the returned hash.
func TestAReturnedHashOfAnotherShapeIsRefusedByName(t *testing.T) {
	store, client := crossPieceRedis(t)
	ctx := context.Background()
	piece, other := crossPieceOf(1, 2), crossPieceOf(0, 2)
	if err := store.ApplyCrossPieceReturned(ctx, piece, map[string]execution.CrossPieceReturn{"host=a": {At: 300, Since: 120},
		"host=b": {At: 300}}, nil); err != nil {
		t.Fatal(err)
	}
	key, err := CrossPieceGroupsKeyV1("alarmd", piece, execution.CrossPieceReturned)
	if err != nil {
		t.Fatal(err)
	}
	if got := client.HGet(ctx, key, "host=a").Val(); got != "300:120" {
		t.Fatalf("host=a stored as %q, want 300:120", got)
	}
	if err := store.ApplyCrossPieceGroups(ctx, piece, execution.CrossPieceReturned,
		map[string]execution.EvaluationTime{"host=c": 300}, nil); err == nil {
		t.Fatal("the candidate hash's method wrote the returned hash")
	}
	if _, err := store.ReadCrossPieceGroups(ctx, piece, execution.CrossPieceReturned); err == nil {
		t.Fatal("the candidate hash's method read the returned hash")
	}
	client.HSet(ctx, key, "host=c", "300")
	if _, err := store.ReadCrossPieceReturned(ctx, piece); !errors.Is(err, execution.ErrCrossPieceGroupsUnreadable) {
		t.Fatalf("an entry of the return alone read as %v, want it refused as unreadable", err)
	}
	otherKey, err := CrossPieceGroupsKeyV1("alarmd", other, execution.CrossPieceReturned)
	if err != nil {
		t.Fatal(err)
	}
	client.HSet(ctx, otherKey, crossPieceHeaderField, `{"schema":"alarmd-cross-piece-groups","version":1,"revision":1}`,
		"host=a", "300:120")
	if _, err := store.ReadCrossPieceReturned(ctx, other); !errors.Is(err, execution.ErrCrossPieceGroupsUnreadable) {
		t.Fatalf("a header of another schema read as %v, want it refused as unreadable", err)
	}
	candidates, err := CrossPieceGroupsKeyV1("alarmd", other, execution.CrossPieceCandidates)
	if err != nil {
		t.Fatal(err)
	}
	client.HSet(ctx, candidates, crossPieceHeaderField, `{"schema":"alarmd-cross-piece-groups","version":1,"revision":1}`,
		"host=a", "soon")
	if _, err := store.ReadCrossPieceGroups(ctx, other, execution.CrossPieceCandidates); !errors.Is(err, execution.ErrCrossPieceGroupsUnreadable) {
		t.Fatalf("a candidate entry that is no round read as %v, want it refused as unreadable", err)
	}
}

// Inject the other piece's last high and seal after the first real Redis reply.
type afterFirstAlertRead struct {
	redisClient
	between func()
}

func (r *afterFirstAlertRead) Eval(ctx context.Context, script string, keys []string, args ...interface{}) *redis.Cmd {
	cmd := r.redisClient.Eval(ctx, script, keys, args...)
	if cmd.Err() == nil && r.between != nil {
		f := r.between
		r.between = nil
		f()
	}
	return cmd
}

func TestAlertWindowDoesNotCertifyAnEarlierEmptyBatch(t *testing.T) {
	store, _ := crossPieceRedis(t)
	ctx := context.Background()
	p := crossPieceOf(0, 2)
	a := execution.AlertWindow{Plan: p.Plan, At: 1798684380, Shard: p.Shard, Compatibility: "compatible"}
	b := a
	b.Shard = crossPieceOf(1, 2).Shard
	backend, err := store.options.Router.Route(p.Plan.TenantID, p.Plan.StrategyID)
	if err != nil {
		t.Fatal(err)
	}
	redisBackend := backend.Backend.(*RedisBackend)
	lows := make([]execution.AlertChoice, 513)
	for i := range lows {
		lows[i].Fingerprint = fmt.Sprintf("%032x", i+1)
	}
	high := lows[0]
	high.HighID = fmt.Sprintf("%064x", 71)
	if _, complete, err := store.SelectAlerts(ctx, a, nil, true); err != nil || complete {
		t.Fatalf("first seal %v %v", complete, err)
	}
	redisBackend.client = &afterFirstAlertRead{redisClient: redisBackend.client, between: func() {
		if _, _, err := store.SelectAlerts(ctx, b, []execution.AlertChoice{high}, false); err != nil {
			t.Fatal(err)
		}
		if _, complete, err := store.SelectAlerts(ctx, b, nil, true); err != nil || !complete {
			t.Fatalf("other seal %v %v", complete, err)
		}
	}}
	first, complete, err := store.SelectAlerts(ctx, a, lows, false)
	if err != nil || len(first) != len(lows) {
		t.Fatalf("first read %d %v", len(first), err)
	}
	again, sealed, err := store.SelectAlerts(ctx, a, lows, false)
	if err != nil || !sealed || len(again) != len(lows) || again[0] != high.HighID || again[512] != "" {
		t.Fatalf("sealed view did not return high and unrelated low: %v %v", sealed, err)
	}
	t.Logf("first complete=%t high=%q; retry complete=%t high=%q", complete, first[0], sealed, again[0])
	if complete && first[0] != high.HighID {
		t.Error("last batch certified a stale miss for a fingerprint with a high")
	}
}

func TestAlertWindowSeparatesOfferFromReceipt(t *testing.T) {
	store, _ := crossPieceRedis(t)
	ctx := context.Background()
	split := crossPieceOf(0, 2)
	w := execution.AlertWindow{Plan: split.Plan, Shard: split.Shard, At: 1798684380, Compatibility: "one"}
	other := w
	other.Shard = crossPieceOf(1, 2).Shard
	high := execution.AlertChoice{Fingerprint: strings.Repeat("a", 32), HighID: strings.Repeat("1", 64)}
	at := int64(w.At) - 60
	send := func(w execution.AlertWindow, o execution.AlertChoice, want string) {
		t.Helper()
		r, _, err := store.SelectAlerts(ctx, w, []execution.AlertChoice{o}, false)
		if err != nil || len(r) != 1 || r[0] != want {
			t.Fatalf("got %v %v want %q", r, err, want)
		}
	}
	probe := execution.AlertChoice{Fingerprint: high.Fingerprint, ReadACK: true}
	send(w, high, high.HighID)
	// The first batch may have landed. Its alias cannot replace it,
	// nor can an acknowledgement for that alias prove the first landed.
	alias := high
	alias.HighID = strings.Repeat("2", 64)
	send(other, alias, high.HighID)
	alias.AcknowledgeAt = at
	send(other, alias, high.HighID)
	send(other, probe, "")
	high.AcknowledgeAt = at
	send(w, high, high.HighID)
	send(other, probe, fmt.Sprint(at))
	changed := other
	changed.At += 60
	send(changed, probe, "")
	changed = other
	changed.Compatibility = "two"
	send(changed, probe, "")
	changed = other
	changed.Plan.TenantID = "other"
	send(changed, probe, "")
	if _, ok, err := store.SelectAlerts(ctx, w, nil, true); err != nil || ok {
		t.Fatal(ok, err)
	}
	// A legacy peer has advanced on a completed input. This fallback
	// alone must never write a declaration on behalf of that peer.
	passed := w
	passed.Passed = "1"
	if _, ok, err := store.SelectAlerts(ctx, passed, nil, false); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, err := store.SelectAlerts(ctx, w, nil, false); err != nil || ok {
		t.Fatal(ok, err)
	}
}
