// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
)

// realRedis starts a redis-server for the test and returns its address and
// a client of it.
func realRedis(t *testing.T) (string, *redis.Client) {
	t.Helper()
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: 5 * time.Second})
	t.Cleanup(func() { _ = client.Close() })
	return server.Addr, client
}

// storedSnapshotJSON is the JSON of a replica's snapshot as the store wrote
// it, its compressed value inflated.
func storedSnapshotJSON(t *testing.T, client *redis.Client, store *RedisStore, replica string) string {
	t.Helper()
	stored, err := client.Get(context.Background(), store.compressedSnapshotKey(replica)).Bytes()
	if err != nil {
		t.Fatalf("the compressed snapshot of %s: %v", replica, err)
	}
	raw, err := decodeSnapshotPayload(stored)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// summarizedSnapshot is a replica's snapshot with rows, and more owned
// objects than a small budget lets its list carry.
func summarizedSnapshot(replica string, owned int) Snapshot {
	snapshot := snapshotsWithAnomalies(2)[0]
	snapshot.Replica, snapshot.TakenAt = replica, now
	snapshot.OwnedObjects = nil
	for n := 0; n < owned; n++ {
		snapshot.OwnedObjects = append(snapshot.OwnedObjects, replica+"-object-"+string(rune('a'+n%26))+string(rune('a'+n/26)))
	}
	snapshot.Owned, snapshot.Determined = owned, owned
	for index := range snapshot.Anomalies {
		snapshot.Anomalies[index].Replica = replica
	}
	return snapshot
}

// A summarized publish writes the snapshot, its summary and its whole owned
// list, each readable for the store's TTL: the summary is the one the reader
// would make from the snapshot as written, and the owned list is the whole
// set, kept once beside a snapshot written without one, which a load reads
// back with the whole list where the budget would have cut it.
func TestASummarizedPublishWritesTheSnapshotItsSummaryAndItsWholeOwnedList(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 256)
	meter := &storeMeterRecord{}
	store.Meter(meter)
	snapshot := summarizedSnapshot("pod-a", 40)
	if _, err := store.PublishSummarized(context.Background(), snapshot, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	written, err := store.Load(context.Background(), []string{"pod-a"})
	if err != nil || len(written) != 1 || !reflect.DeepEqual(written[0].OwnedObjects, snapshot.OwnedObjects) {
		t.Fatalf("snapshot %+v error %v, want it read back with its whole owned list", written, err)
	}
	if raw := storedSnapshotJSON(t, client, store, "pod-a"); strings.Contains(raw, "owned_objects") {
		t.Fatalf("snapshot written with an owned list: %s", raw)
	}
	summaries, err := store.LoadSummaries(context.Background(), []string{"pod-a", "pod-gone"})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("summaries %+v error %v, want pod-a's alone", summaries, err)
	}
	sameJSON(t, "summary", summaries[0], SummaryOf(written[0], snapshot.OwnedObjects, 10*time.Minute))
	if summaries[0].Owned != DigestOf(snapshot.OwnedObjects) {
		t.Fatalf("owned digest %+v, want the whole set's", summaries[0].Owned)
	}
	owned, err := store.LoadOwned(context.Background(), []string{"pod-a", "pod-gone"})
	if err != nil || len(owned) != 1 || len(owned["pod-a"]) != len(snapshot.OwnedObjects) {
		t.Fatalf("owned %v error %v, want pod-a's whole list alone", owned, err)
	}
	for _, key := range []string{store.compressedSnapshotKey("pod-a"), store.summaryKey("pod-a"), store.ownedKey("pod-a")} {
		if ttl := client.TTL(context.Background(), key).Val(); ttl <= 0 || ttl > time.Minute {
			t.Errorf("%s ttl %v, want the store's", key, ttl)
		}
	}
	summary := client.Get(context.Background(), store.summaryKey("pod-a")).Val()
	if len(meter.summaries) != 1 || meter.summaries[0] != len(summary) || len(meter.summaryLoads) != 1 ||
		meter.summaryLoads[0] != [2]int{1, len(summary)} || len(meter.ownedLoads) != 2 || meter.ownedLoads[0][0] != 1 ||
		meter.ownedLoads[1][0] != 1 {
		t.Fatalf("meter %+v, want the summary's bytes written and each read counted, the load's of the owned list as well", meter)
	}
}

// The strategies a replica's objects evaluate are counted into the summary
// it writes and are not written with its snapshot: no reader of a stored
// snapshot needs them, and they would grow every write by one entry per
// strategy.
func TestASummarizedPublishCountsTheEvaluatingStrategiesWithoutWritingThem(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	snapshot := summarizedSnapshot("pod-a", 2)
	snapshot.EvaluatingStrategies = []StrategyRef{{StrategyID: "854", BusinessID: "2"}, {StrategyID: "900", BusinessID: "2"}}
	snapshot.EvaluatingStrategiesKnown = true
	summary, err := store.PublishSummarized(context.Background(), snapshot, 10*time.Minute)
	if err != nil || summary.Part.RunningStrategies == nil {
		t.Fatalf("summary %+v error %v, want the running strategies counted", summary.Part, err)
	}
	raw := storedSnapshotJSON(t, client, store, "pod-a")
	if raw == "" || strings.Contains(raw, "evaluating_strategies") {
		t.Fatalf("snapshot written as %s, want it without the strategies list", raw)
	}
	stored := client.Get(context.Background(), store.summaryKey("pod-a")).Val()
	if !strings.Contains(stored, `"running_strategies"`) {
		t.Fatalf("summary written as %s, want the running strategies in it", stored)
	}
	written, err := store.Load(context.Background(), []string{"pod-a"})
	if err != nil || len(written) != 1 || written[0].EvaluatingStrategiesKnown || written[0].EvaluatingStrategies != nil {
		t.Fatalf("snapshot read back %+v error %v, want it saying nothing of its strategies", written, err)
	}
}

// The summarized publish script on a real server, as PublishSummarized
// calls it: the snapshot, the summary and the owned list, each with the
// store's life, on a cold, warm and flushed script cache; refused, the
// server's refusal comes back in the store's words and nothing is written.
func TestThePublishSummarizedScriptRunsAsTheStoreCallsIt(t *testing.T) {
	var written ReplicaSummary
	redistest.CheckScriptSite(t, redistest.ScriptSite{
		Call: func(client *redis.Client) error {
			summary, err := mustStore(t, client, time.Minute, 0).PublishSummarized(context.Background(), summarizedSnapshot("pod-a", 3), 10*time.Minute)
			written = summary
			return err
		},
		Written: func(t *testing.T, client *redis.Client) {
			ctx := context.Background()
			store := mustStore(t, client, time.Minute, 0)
			keys := []string{store.compressedSnapshotKey("pod-a"), store.summaryKey("pod-a"), store.ownedKey("pod-a")}
			values := client.MGet(ctx, keys...).Val()
			if want, err := json.Marshal(written); err != nil || values[1] != string(want) {
				t.Fatalf("stored summary %v, want the one returned %s", values[1], want)
			}
			var owned []string
			if text, _ := values[2].(string); json.Unmarshal([]byte(text), &owned) != nil || len(owned) != 3 {
				t.Fatalf("stored owned list %v, want the three", values[2])
			}
			if values[0] == nil {
				t.Fatal("no snapshot stored")
			}
			for _, key := range keys {
				if ttl := client.PTTL(ctx, key).Val(); ttl <= 0 || ttl > time.Minute {
					t.Fatalf("%s ttl %v, want the store's minute", key, ttl)
				}
			}
		},
		Refused: func(t *testing.T, _ *redis.Client, err error) {
			if !strings.HasPrefix(err.Error(), "alarmd fleet: publish snapshot and summary: ") {
				t.Fatalf("refused publish = %v, want it in the store's words", err)
			}
		},
	})
}

// scriptCutter is a proxy to Redis that passes a connection's bytes on
// until it sees a script call, then passes on all of that call but its last
// byte and drops the connection once Redis holds what it was sent: Redis has
// nearly the whole command and never the end of it.
func scriptCutter(t *testing.T, target string) (string, func() bool) {
	t.Helper()
	observer := redis.NewClient(&redis.Options{Addr: target})
	t.Cleanup(func() { _ = observer.Close() })
	var cuts sync.WaitGroup
	var mu sync.Mutex
	sawScript := false
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			cuts.Add(1)
			go func() {
				defer cuts.Done()
				if cutInsideScriptCall(t, client, target, observer) {
					mu.Lock()
					sawScript = true
					mu.Unlock()
				}
			}()
		}
	}()
	return listener.Addr().String(), func() bool {
		cuts.Wait()
		mu.Lock()
		defer mu.Unlock()
		return sawScript
	}
}

// cutInsideScriptCall proxies one connection and says whether it cut one
// short inside a script call that Redis held part of.
func cutInsideScriptCall(t *testing.T, client net.Conn, target string, observer *redis.Client) bool {
	defer client.Close()
	server, err := net.Dial("tcp", target)
	if err != nil {
		return false
	}
	defer server.Close()
	go func() { _, _ = io.Copy(client, server) }()
	var pending []byte
	buffer := make([]byte, 64<<10)
	for {
		n, err := client.Read(buffer)
		pending = append(pending, buffer[:n]...)
		lower := bytes.ToLower(pending)
		if bytes.Contains(lower, []byte("$7\r\nevalsha\r\n")) || bytes.Contains(lower, []byte("$4\r\neval\r\n")) {
			_, _ = server.Write(pending[:len(pending)-1])
			// The cut comes once Redis has read what was sent, not before:
			// cut sooner, Redis would have none of the call to throw away.
			local := server.LocalAddr().String()
			for deadline := testwait.Deadline(t); !holdsPartialCommand(observer, local); {
				if time.Now().After(deadline) {
					return false
				}
				time.Sleep(time.Millisecond) // fixed-wait: the poll interval of a condition wait bounded by the test deadline
			}
			return true
		}
		if err != nil {
			return false
		}
		_, _ = server.Write(pending)
		pending = pending[:0]
	}
}

// holdsPartialCommand reports whether Redis holds the start of a command on
// the connection from local, as its client list says: bytes in the query
// buffer (qbuf), or arguments it has already parsed (argv-mem).
func holdsPartialCommand(observer *redis.Client, local string) bool {
	list, err := observer.ClientList(context.Background()).Result()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if !slices.Contains(fields, "addr="+local) {
			continue
		}
		for _, field := range fields {
			if value, ok := strings.CutPrefix(field, "qbuf="); ok && value != "0" {
				return true
			}
			if value, ok := strings.CutPrefix(field, "argv-mem="); ok && value != "0" {
				return true
			}
		}
	}
	return false
}

// The three writes of a summarized publish are one script call, so a
// connection lost while it is being sent leaves all three keys as the
// publish before left them: Redis runs a command it has whole or not at
// all, and no reader finds a summary beside a snapshot it was not made
// from. (It was one MULTI/EXEC before, cut between the queued writes and
// EXEC; a script has no such between.)
func TestASummarizedPublishCutInsideItsScriptCallLeavesAllThreeAsTheyWere(t *testing.T) {
	address, client := realRedis(t)
	before := mustStore(t, client, time.Minute, 0)
	if _, err := before.PublishSummarized(context.Background(), summarizedSnapshot("pod-a", 3), 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	keys := []string{before.compressedSnapshotKey("pod-a"), before.summaryKey("pod-a"), before.ownedKey("pod-a")}
	old := client.MGet(context.Background(), keys...).Val()

	proxy, cutScript := scriptCutter(t, address)
	cut := redis.NewClient(&redis.Options{Addr: proxy, DialTimeout: time.Second, ReadTimeout: 5 * time.Second, MaxRetries: -1})
	t.Cleanup(func() { _ = cut.Close() })
	next := summarizedSnapshot("pod-a", 5)
	next.TakenAt = now.Add(time.Minute)
	if _, err := mustStore(t, cut, time.Minute, 0).PublishSummarized(context.Background(), next, 10*time.Minute); err == nil {
		t.Fatal("a publish whose script call never arrived whole reported success")
	}
	_ = cut.Close()
	if !cutScript() {
		t.Fatal("the proxy never cut a script call Redis held part of: the test proves nothing")
	}
	after := client.MGet(context.Background(), keys...).Val()
	for index := range keys {
		if after[index] != old[index] {
			t.Errorf("%s changed though its script never ran", keys[index])
		}
	}
	// The same publish straight to Redis replaces all three, each with the
	// store's life: the cut is what kept them.
	if _, err := before.PublishSummarized(context.Background(), next, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	for index, value := range client.MGet(context.Background(), keys...).Val() {
		if value == old[index] {
			t.Errorf("%s unchanged by a publish that ran", keys[index])
		}
		if ttl := client.PTTL(context.Background(), keys[index]).Val(); ttl <= 0 || ttl > time.Minute {
			t.Errorf("%s ttl = %v, want the store's minute", keys[index], ttl)
		}
	}
}

// The service reads a replica that published a summary from it, and one
// that did not -- an older build during a rollout -- from its snapshot, at
// the snapshot's own moment, and the answer is the one every snapshot gives.
// The owned lists are read only when the digests disagree.
func TestTheServiceSummarizesAReplicaThatPublishedNoSummaryFromItsSnapshot(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	meter := &storeMeterRecord{}
	store.Meter(meter)
	current, older := summarizedSnapshot("pod-a", 3), summarizedSnapshot("pod-b", 2)
	if _, err := store.PublishSummarized(context.Background(), current, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.Publish(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	expected := append(append([]string(nil), current.OwnedObjects...), older.OwnedObjects...)
	for name, ids := range map[string][]string{"agreeing": expected, "disagreeing": append(expected[1:], "nobody-holds-this")} {
		meter.ownedLoads, meter.summaryLoads = nil, nil
		expectation := Expectation{QueryGroups: len(ids), Known: true, IDs: ids}
		service := mustService(t, stubExpectations{expectation: expectation}, stubRegistry{replicas: replicas()}, store)
		view, part := service.Summarized(context.Background(), 10*time.Minute)
		// The service's reads, before the case's own load of the snapshots,
		// which reads pod-a's list from its key as every load does.
		ownedReads, summaryReads := append([][2]int(nil), meter.ownedLoads...), len(meter.summaryLoads)
		snapshots, err := store.Load(context.Background(), replicas())
		if err != nil {
			t.Fatal(err)
		}
		want := healthFromSnapshots(Aggregate(expectation, snapshots, replicas(), now, freshness), now, 10*time.Minute)
		sameJSON(t, name, healthOf(&view, part, now), want)
		// pod-b's list came from its snapshot; only pod-a's is read, and only
		// when the digests disagree.
		if read := len(ownedReads) == 1; read != (name == "disagreeing") || summaryReads != 1 {
			t.Errorf("%s: owned reads %v, %d summary reads", name, ownedReads, summaryReads)
		}
	}
}

// A summary decodes into what was written, and the summary that decodes
// encodes to the same bytes: the strategies of the impact carried as an
// ordered list, not dropped with the set's struct keys.
func TestASummaryReadsBackAsWritten(t *testing.T) {
	for _, snapshot := range partReplicas() {
		summary := SummaryOf(snapshot, nil, 10*time.Minute)
		encoded, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		var read ReplicaSummary
		if err := json.Unmarshal(encoded, &read); err != nil {
			t.Fatal(err)
		}
		again, _ := json.Marshal(read)
		if !bytes.Equal(encoded, again) {
			t.Fatalf("%s: read back as\n%s\nwritten as\n%s", snapshot.Replica, again, encoded)
		}
		strategies := 0
		for _, part := range read.Part.Impact.Parts {
			strategies += len(part.Strategies)
		}
		if strategies == 0 || len(read.Part.CohortRows) == 0 || read.Part.PrunedSkipsTotal == 0 {
			t.Fatalf("%s: the fixture carries no strategies, cohorts or lists: %s", snapshot.Replica, encoded)
		}
	}
}

// Every list a snapshot carries a row or an object per entry of is left out
// of its head; every other list is kept. A list added to the snapshot later
// fails here until it is put on one side: a row list kept in the head grows
// every summary with the rows it exists to leave behind.
func TestEveryListOfASnapshotIsEitherRowsOrKeptInItsHead(t *testing.T) {
	rows := map[string]bool{"OwnedObjects": true, "Anomalies": true, "Demoted": true, "Undecidable": true, "ByDesign": true,
		"PrunedSkips": true, "GapSkips": true, "NoData": true, "NoDataMemory": true, "RetainedShare": true, "ReadEarly": true,
		"LateSeries": true, "ReadHolds": true, "ReadHeld": true, "OverdueEpisodes": true, "EvaluatingStrategies": true,
		"LookbackLate": true, "SeriesPlans": true}
	kept := map[string]bool{"AwaitingFirstRound": true, "Recovered": true, "Dependencies": true, "AddressDiffers": true, "Undetermined": true, "EffectiveTimeUnread": true, "LookbackUncovered": true, "ReadinessSlack": true, "FallbackWrites": true, "CrossPieceSplits": true,
		"TargetsUnresolved": true, "OutputUnwritten": true}
	var full Snapshot
	fill(reflect.ValueOf(&full).Elem(), 0)
	head := reflect.ValueOf(headOf(full))
	for index := 0; index < head.NumField(); index++ {
		field := head.Field(index)
		if kind := field.Kind(); kind != reflect.Slice && kind != reflect.Map {
			continue
		}
		name, value := head.Type().Field(index).Name, field.Len()
		switch {
		case rows[name] == kept[name]:
			t.Errorf("Snapshot.%s is in neither or both lists: decide whether its head carries it", name)
		case rows[name] && value != 0:
			t.Errorf("Snapshot.%s is rows and is still in the head", name)
		case kept[name] && value == 0:
			t.Errorf("Snapshot.%s is kept and is not in the head", name)
		}
	}
}

// A published tally that names a strategy past the end of its own list is
// refused, not read as a smaller set or a crash.
func TestATallyNamingAStrategyItDoesNotListIsRefused(t *testing.T) {
	var tally ImpactTally
	err := json.Unmarshal([]byte(`{"strategies":[["901","2"]],"parts":{"anomalies":{"objects":1,"listed":1,"strategies":[1]}}}`), &tally)
	if err == nil {
		t.Fatalf("read %+v, want a refusal", tally)
	}
	if err := json.Unmarshal([]byte(`{"strategies":[["901","2"]],"parts":{"anomalies":{"objects":1,"listed":1,"strategies":[0]}}}`),
		&tally); err != nil || len(tally.Parts[ImpactAnomalies].Strategies) != 1 {
		t.Fatalf("read %+v error %v, want the one strategy", tally, err)
	}
}

// A summary read under one replica's key that names another is refused, as
// a snapshot that does: read as the key's replica it would put one
// replica's numbers under another's name.
func TestASummaryUnderAnotherReplicasKeyIsRefused(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	misplaced, err := json.Marshal(SummaryOf(summarizedSnapshot("pod-b", 2), nil, time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(context.Background(), store.summaryKey("pod-a"), misplaced, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if summaries, err := store.LoadSummaries(context.Background(), []string{"pod-a"}); err == nil {
		t.Fatalf("read %+v, want a refusal", summaries)
	}
}

// A summarized publish writes the replica's lookback late list to a key of
// its own beside the snapshot, with the same life, and leaves it out of the
// snapshot: the control plane's planning reads every replica's list each
// round without loading a snapshot. A list past the budget keeps the same
// Query Groups on every publish.
func TestASummarizedPublishWritesTheLookbackLateListBesideTheSnapshot(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	snapshot := summarizedSnapshot("pod-a", 2)
	snapshot.LookbackLate = map[string]int{"qg-late": 2, "qg-later": 4}
	if _, err := store.PublishSummarized(context.Background(), snapshot, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	lists, err := store.LoadLookbackLate(context.Background(), []string{"pod-a", "pod-gone"})
	if err != nil || len(lists) != 1 || len(lists["pod-a"]) != 2 || lists["pod-a"]["qg-late"] != 2 || lists["pod-a"]["qg-later"] != 4 {
		t.Fatalf("lookback late lists %v error %v, want pod-a's two entries alone", lists, err)
	}
	if ttl := client.TTL(context.Background(), store.lookbackKey("pod-a")).Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("lookback late list ttl %v, want the store's", ttl)
	}
	if raw := storedSnapshotJSON(t, client, store, "pod-a"); strings.Contains(raw, "qg-later") {
		t.Fatalf("the snapshot carries the lookback late list: %s", raw)
	}
	for publish := 0; publish < 20; publish++ {
		cut := withinLookbackBudget(map[string]int{"qg-a": 1, "qg-b": 1, "qg-c": 1}, 2+2*(len("qg-a")+6))
		if len(cut) != 2 || cut["qg-a"] != 1 || cut["qg-b"] != 1 {
			t.Fatalf("publish %d: a list cut to two entries' budget = %v, want the first two by name every time", publish, cut)
		}
	}
}

// The kept plan set is read without the entries expired by the time it is
// read, whatever the key still holds: a Leader elected after a gap longer
// than an entry's life starts from nothing.
func TestTheKeptPlanSetIsReadWithoutItsExpiredEntries(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	now := time.Unix(1_700_000_000, 0)
	entries := map[string]LookbackPlanEntry{"qg-old": {Rung: 1, ExpiresAtMs: now.Add(time.Minute).UnixMilli()},
		"qg-new": {Rung: 2, ExpiresAtMs: now.Add(time.Hour).UnixMilli()}}
	if err := store.SaveLookbackPlan(context.Background(), entries, now); err != nil {
		t.Fatal(err)
	}
	read, err := store.LoadLookbackPlan(context.Background(), now.Add(2*time.Minute))
	if err != nil || len(read) != 1 || read["qg-new"].Rung != 2 {
		t.Fatalf("the kept set read two minutes on = %v error %v, want qg-new alone", read, err)
	}
	if err := store.SaveLookbackPlan(context.Background(), nil, now); err != nil {
		t.Fatal(err)
	}
	if exists := client.Exists(context.Background(), store.lookbackPlanKey()).Val(); exists != 0 {
		t.Fatal("an empty plan set left its key behind")
	}
}

// A replica's lookback late list lives as long as the snapshot it is
// written beside: a rollout names every replica anew, and a list of a
// replica that stopped publishing is gone with its snapshot, not left
// behind under a name nobody will write again.
func TestADepartedReplicasLookbackLateListGoesWithItsSnapshot(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, 300*time.Millisecond, 0)
	snapshot := summarizedSnapshot("pod-gone", 2)
	snapshot.LookbackLate = map[string]int{"qg-late": 2}
	if _, err := store.PublishSummarized(context.Background(), snapshot, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if lists, err := store.LoadLookbackLate(context.Background(), []string{"pod-gone"}); err != nil || len(lists) != 1 {
		t.Fatalf("lists just after the publish = %v error %v, want pod-gone's", lists, err)
	}
	time.Sleep(400 * time.Millisecond) // fixed-wait: past the store's 300 ms life on the Redis server's clock, which the fixture cannot move; waiting until the keys go would pass a longer life too
	if exists := client.Exists(context.Background(), store.lookbackKey("pod-gone"), store.compressedSnapshotKey("pod-gone"),
		store.ownedKey("pod-gone"), store.summaryKey("pod-gone")).Val(); exists != 0 {
		t.Fatalf("%d of the departed replica's lists, snapshot and summary remain past the store's life, want none", exists)
	}
}
