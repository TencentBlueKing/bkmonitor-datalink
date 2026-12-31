// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package openepisodes_test

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
)

// pagedLink is the link's search over pages of alerts: each call answers the next page, naming the one after it,
// for ever when endless.
type pagedLink struct {
	pages    [][]linkdmanage.Alert
	endless  bool
	queries  []string
	tenants  []string
	searched int
}

func (link *pagedLink) Search(_ context.Context, tenantID string, query json.RawMessage, after string, _ int) (linkdmanage.SearchPage, error) {
	link.searched++
	link.queries, link.tenants = append(link.queries, string(query)), append(link.tenants, tenantID)
	page := 0
	if after != "" {
		page, _ = strconv.Atoi(after)
	}
	if link.endless {
		return linkdmanage.SearchPage{Items: []linkdmanage.Alert{linkAlert(fp(page), "7")}, Next: strconv.Itoa(page + 1)}, nil
	}
	if page >= len(link.pages) {
		return linkdmanage.SearchPage{}, nil
	}
	next := ""
	if page+1 < len(link.pages) {
		next = strconv.Itoa(page + 1)
	}
	return linkdmanage.SearchPage{Items: link.pages[page], Next: next}, nil
}

// linkAlert is an active alert of alarmd's events at a strategy version; none for "".
func linkAlert(fingerprint, version string) linkdmanage.Alert {
	alert := linkdmanage.Alert{Fingerprint: fingerprint, Status: "active", CreateAt: time.Unix(1_799_000_000, 0),
		Labels: map[string]json.RawMessage{"strategy_id": json.RawMessage(`"41"`)}}
	if version != "" {
		alert.Labels["strategy_version"] = json.RawMessage(strconv.Quote(version))
	}
	return alert
}

var gateKey = openepisodes.Key{TenantID: "tenant-a", StrategyID: "41"}

// gateFixture is a gate on a test redis-server, tracking strategy 41, and the link it backfills from.
func gateFixture(t *testing.T, link *pagedLink) (*openepisodes.Gate, *openepisodes.Store, *redis.Client, *clock) {
	t.Helper()
	server := redistest.Start(t)
	if server == nil {
		t.Skip("no redis-server")
	}
	client := server.Client()
	store, err := openepisodes.NewStore(client, prefix)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	gate, err := openepisodes.NewGate(openepisodes.GateOptions{Store: store, Link: link, EventSourceID: "source-a", Owner: "worker-1",
		Now: func() time.Time { return clk.at }})
	if err != nil {
		t.Fatal(err)
	}
	gate.Track("group-1", time.Minute, gateKey)
	return gate, store, client, clk
}

// passAt runs a pass at the clock moved on by step.
func passAt(gate *openepisodes.Gate, clk *clock, step time.Duration) {
	clk.at = clk.at.Add(step)
	gate.Pass(context.Background())
}

// A strategy that never sent an alert has no record, so its word is not known and its rounds track every series.
// The gate starts its record - the start now - and once the link's search can see what opened before it
// (BackfillAfter), asks the link for the strategy's active alerts of this deployment's events, once: none, its record is
// marked backfilled and reads known and empty, and its rounds need not track its series (016 B16 section 7).
func TestAQuietStrategysRecordIsBackfilledOnceAndThenReadEmpty(t *testing.T) {
	link := &pagedLink{}
	gate, store, _, clk := gateFixture(t, link)
	passAt(gate, clk, 0)
	if _, known := gate.Word(gateKey); known || link.searched != 0 {
		t.Fatalf("first pass: known %t, searched %d: want not known, the search waiting for the link to see what opened before", known, link.searched)
	}
	record, err := store.Load(context.Background(), gateKey)
	if err != nil || !record.Exists || !record.Since.Equal(clk.at) || !record.Backfilled.IsZero() {
		t.Fatalf("record %+v (%v), want its start now and not backfilled", record, err)
	}
	passAt(gate, clk, time.Minute)
	if link.searched != 0 {
		t.Fatalf("a minute on: searched %d, want none before %v", link.searched, openepisodes.BackfillAfter)
	}
	passAt(gate, clk, time.Minute)
	if link.searched != 1 || !strings.Contains(link.queries[0], `"labels.strategy_id":"41"`) ||
		!strings.Contains(link.queries[0], `"event_source_id":"source-a"`) || !strings.Contains(link.queries[0], `"status":"active"`) ||
		link.tenants[0] != "tenant-a" {
		t.Fatalf("searched %d %v in %v, want one search of 41's active alerts of this source", link.searched, link.queries, link.tenants)
	}
	passAt(gate, clk, time.Second)
	if open, known := gate.Word(gateKey); !known || len(open) != 0 {
		t.Fatalf("after the backfill: %v known %t, want known and empty", open, known)
	}
	passAt(gate, clk, 2*openepisodes.GateReadEvery)
	if link.searched != 1 {
		t.Fatalf("searched %d, want the one backfill only", link.searched)
	}
}

// The backfill writes in the alerts the link lists - over every page - where the record has none of its own, and
// leaves the record's own entry as it was; an alert with no strategy version is not one of alarmd's events and is
// left out. The word then names the record's episodes.
func TestABackfillWritesInTheLinksAlertsAndKeepsTheRecordsOwn(t *testing.T) {
	link := &pagedLink{pages: [][]linkdmanage.Alert{{linkAlert(fp(1), "7"), linkAlert(fp(9), "")}, {linkAlert(fp(2), "7")}}}
	gate, store, client, clk := gateFixture(t, link)
	if err := store.Apply(context.Background(), []openepisodes.Change{{Key: gateKey, Fingerprint: fp(1), Open: true,
		Entry: openepisodes.Entry{Version: "6", OpenedAt: clk.at.Unix()}}}, nil); err != nil {
		t.Fatal(err)
	}
	passAt(gate, clk, 0)
	passAt(gate, clk, openepisodes.BackfillAfter)
	passAt(gate, clk, time.Second)
	open, known := gate.Word(gateKey)
	if _, one := open[fp(1)]; !known || len(open) != 2 || !one {
		t.Fatalf("word %v known %t, want fp(1) and fp(2)", open, known)
	}
	record, err := store.Load(context.Background(), gateKey)
	if err != nil || record.Backfilled.IsZero() || len(record.Entries) != 2 {
		t.Fatalf("record %+v (%v), want two entries, backfilled", record, err)
	}
	for _, entry := range record.Entries {
		if entry.Fingerprint == fp(1) && entry.Version != "6" {
			t.Fatalf("the record's own entry became %+v, want version 6 kept", entry)
		}
	}
	if ttl := client.TTL(context.Background(), store.KeyOf(gateKey)).Val(); ttl <= openepisodes.TTL-time.Minute {
		t.Fatalf("ttl %v, want the record's life set", ttl)
	}
}

// A strategy with more alerts open than BackfillPages pages is not marked backfilled - its word stays not known and
// its rounds track every series - and a strategy another process is backfilling is left to it.
func TestABackfillTooLongOrClaimedElsewhereLeavesTheWordNotKnown(t *testing.T) {
	link := &pagedLink{endless: true}
	gate, store, client, clk := gateFixture(t, link)
	passAt(gate, clk, 0)
	passAt(gate, clk, openepisodes.BackfillAfter)
	if link.searched != openepisodes.BackfillPages || gate.Stats()[openepisodes.GateBackfillTooMany] != 1 {
		t.Fatalf("searched %d pages, stats %v, want %d and too many", link.searched, gate.Stats(), openepisodes.BackfillPages)
	}
	if record, err := store.Load(context.Background(), gateKey); err != nil || !record.Backfilled.IsZero() {
		t.Fatalf("record %+v (%v), want not backfilled", record, err)
	}

	quiet := &pagedLink{}
	other, _, otherClient, otherClock := gateFixture(t, quiet)
	if err := otherClient.Set(context.Background(), store.KeyOf(gateKey)+":backfill", "worker-2", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	passAt(other, otherClock, 0)
	passAt(other, otherClock, openepisodes.BackfillAfter)
	if _, known := other.Word(gateKey); known || quiet.searched != 0 || other.Stats()[openepisodes.GateBackfillElse] == 0 {
		t.Fatalf("known %t, searched %d, stats %v: want it left to the process that holds it", known, quiet.searched, other.Stats())
	}
	_ = client
}

// A pass asks the link for at most BackfillsPerPass strategies, and only a question takes a place: a strategy whose
// record it just started, or that another process is backfilling, leaves its place to one ready to ask.
func TestOnlyAStrategyThatAsksTheLinkTakesAPlaceInThePass(t *testing.T) {
	link := &pagedLink{}
	gate, store, client, clk := gateFixture(t, link)
	const ready, waiting = openepisodes.BackfillsPerPass + 1, 3 * openepisodes.BackfillsPerPass
	key := func(name string, n int) openepisodes.Key {
		return openepisodes.Key{TenantID: "tenant-a", StrategyID: name + strconv.Itoa(n)}
	}
	for n := range ready - 1 {
		gate.Track("group-1", time.Minute, key("9", n))
	}
	passAt(gate, clk, 0)
	if got := gate.Stats()[openepisodes.GateBackfillWaiting]; got != ready {
		t.Fatalf("a first pass started %d records, want all %d: none asks the link yet", got, ready)
	}
	// Strategies ordered before the ready ones: one half new, one half held by another process.
	for n := range waiting {
		gate.Track("group-1", time.Minute, key("1", n))
		if n%2 == 0 {
			if err := client.Set(context.Background(), store.KeyOf(key("1", n))+":backfill", "worker-2", time.Hour).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	passAt(gate, clk, openepisodes.BackfillAfter)
	if link.searched != openepisodes.BackfillsPerPass {
		t.Fatalf("the pass asked %d strategies of %d ready beside %d that are not, want %d", link.searched, ready, waiting, openepisodes.BackfillsPerPass)
	}
}

// A record holding an episode keeps its life while the strategy is evaluated, though nothing new is sent: its
// alerts wait for their stale close (016 B16 section 7 b). Set once per RefreshEvery, not each read.
func TestARecordHoldingAnEpisodeKeepsItsLifeWhileItsStrategyIsEvaluated(t *testing.T) {
	link := &pagedLink{pages: [][]linkdmanage.Alert{{linkAlert(fp(1), "7")}}}
	gate, store, client, clk := gateFixture(t, link)
	passAt(gate, clk, 0)
	passAt(gate, clk, openepisodes.BackfillAfter)
	if err := client.Expire(context.Background(), store.KeyOf(gateKey), time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	passAt(gate, clk, time.Second)
	if ttl := client.TTL(context.Background(), store.KeyOf(gateKey)).Val(); ttl <= openepisodes.TTL-time.Minute {
		t.Fatalf("ttl %v after a read, want the record's life set again", ttl)
	}
	passAt(gate, clk, openepisodes.GateReadEvery)
	if refreshed := gate.Stats()[openepisodes.GateRefreshed]; refreshed != 1 {
		t.Fatalf("refreshed %d times within %v, want once", refreshed, openepisodes.RefreshEvery)
	}
}

// An episode the consumer's set judged not open leaves the word at once - a word already handed out is not changed
// - and the record on the next pass.
func TestAnEpisodeJudgedNotOpenLeavesTheWordAndTheRecord(t *testing.T) {
	link := &pagedLink{pages: [][]linkdmanage.Alert{{linkAlert(fp(1), "7"), linkAlert(fp(2), "7")}}}
	gate, store, _, clk := gateFixture(t, link)
	passAt(gate, clk, 0)
	passAt(gate, clk, openepisodes.BackfillAfter)
	passAt(gate, clk, time.Second)
	handed, _ := gate.Word(gateKey)
	gate.Forget(gateKey, fp(1))
	if open, _ := gate.Word(gateKey); len(open) != 1 || len(handed) != 2 {
		t.Fatalf("word %v, handed %v: want fp(1) gone from the word and the handed word as it was", open, handed)
	}
	passAt(gate, clk, time.Second)
	if record, err := store.Load(context.Background(), gateKey); err != nil || len(record.Entries) != 1 || record.Entries[0].Fingerprint != fp(2) {
		t.Fatalf("record %+v (%v), want fp(2) alone", record, err)
	}
}

// The details a round wants of open episodes it seeds are read on the next pass, one search of the strategy's active
// alerts among those fingerprints: each found alert's dimensions and the business it was raised under. One the link
// no longer lists active has none; one judged not open is dropped with its episode.
func TestTheDetailsARoundWantsAreReadOnTheNextPass(t *testing.T) {
	alert := linkAlert(fp(1), "7")
	alert.Dimensions = map[string]json.RawMessage{"bk_target_ip": json.RawMessage(`"192.0.2.2"`)}
	alert.Labels["bk_biz_id"] = json.RawMessage(`11`)
	link := &pagedLink{pages: [][]linkdmanage.Alert{{alert}}}
	gate, _, _, clk := gateFixture(t, link)
	gate.WantDetails(gateKey, fp(1), fp(2))
	if _, ok := gate.Detail(gateKey, fp(1)); ok {
		t.Fatal("a detail answered before a pass read it")
	}
	passAt(gate, clk, 0)
	detail, ok := gate.Detail(gateKey, fp(1))
	if !ok || string(detail.Dimensions["bk_target_ip"]) != `"192.0.2.2"` || detail.BusinessID != "11" {
		t.Fatalf("detail %+v %t, want fp(1)'s dimensions and business 11", detail, ok)
	}
	if !strings.Contains(link.queries[len(link.queries)-1], `"fingerprint":[`) {
		t.Fatalf("searched %s, want the fingerprints asked for", link.queries[len(link.queries)-1])
	}
	if _, ok := gate.Detail(gateKey, fp(2)); ok || gate.Stats()[openepisodes.GateDetailMissing] != 1 {
		t.Fatalf("fp(2), not listed active, answered: stats %v", gate.Stats())
	}
	gate.Forget(gateKey, fp(1))
	if _, ok := gate.Detail(gateKey, fp(1)); ok {
		t.Fatal("a detail kept past its episode's forgetting")
	}
}

// A strategy evaluated every hour is read between its rounds like any other: the round finds the word the passes since
// the last one read, and the details it wanted then. Dropped ten minutes after each round, both were gone at every one.
func TestTheWordOfAStrategyOfALongPeriodIsThereAtItsNextRound(t *testing.T) {
	link := &pagedLink{pages: [][]linkdmanage.Alert{{linkAlert("fp-1", "3")}}}
	gate, _, _, clk := gateFixture(t, link)
	gate.Track("group-1", time.Hour, gateKey)
	hour := func() {
		for minute := 0; minute < 60; minute++ {
			passAt(gate, clk, time.Minute)
		}
		gate.Track("group-1", time.Hour, gateKey)
	}
	hour()
	if open, known := gate.Word(gateKey); !known || len(open) != 1 {
		t.Fatalf("an hour after the first round the word is %v known %t, want the link's one alert", open, known)
	}
	gate.WantDetails(gateKey, "fp-1")
	hour()
	if _, read := gate.Detail(gateKey, "fp-1"); !read {
		t.Fatal("the details wanted in one round are not there for the next")
	}
}

// More strategies than a pass reads take turns, the one read longest ago first: every record of three passes' worth
// is reached by the third, though all of them are due at each.
func TestTheStrategiesReadLongestAgoAreReadFirst(t *testing.T) {
	gate, store, _, clk := gateFixture(t, &pagedLink{})
	keys := []openepisodes.Key{gateKey}
	for id := 1000; len(keys) < 3*openepisodes.GateReadsPerPass; id++ {
		keys = append(keys, openepisodes.Key{TenantID: "tenant-a", StrategyID: strconv.Itoa(id)})
	}
	for pass := 0; pass < 3; pass++ {
		gate.Track("group-1", time.Minute, keys...)
		passAt(gate, clk, openepisodes.GateReadEvery)
	}
	missed := 0
	for _, key := range keys {
		// The first read of a strategy with no record starts it.
		if record, err := store.Load(context.Background(), key); err != nil {
			t.Fatal(err)
		} else if !record.Exists {
			missed++
		}
	}
	if missed > 0 {
		t.Fatalf("%d of %d strategies not read in three passes", missed, len(keys))
	}
}

// A strategy tracked for the first time, or again after its word was let go of, is said so: its round reads what the
// record holds open, before any pass does and whether or not the record is backfilled. A record that cannot be read is
// not waited for.
func TestTheRecordOfAStrategyTrackedForTheFirstTimeIsReadInItsRound(t *testing.T) {
	gate, store, client, clk := gateFixture(t, &pagedLink{})
	key := func(id string) openepisodes.Key { return openepisodes.Key{TenantID: "tenant-a", StrategyID: id} }
	if err := store.Apply(context.Background(), []openepisodes.Change{{Key: key("7"), Fingerprint: "fp-1", Open: true, Entry: openepisodes.Entry{Version: "3", OpenedAt: clk.at.Unix()}},
		{Key: key("7"), Fingerprint: "fp-2", Open: true, Entry: openepisodes.Entry{Version: "3", OpenedAt: clk.at.Unix()}}}, nil); err != nil {
		t.Fatal(err)
	}
	if first := gate.Track("group-1", time.Minute, gateKey, key("7"), key("8")); !reflect.DeepEqual(first, []openepisodes.Key{key("7"), key("8")}) {
		t.Fatalf("first tracked = %v, want the two not tracked before", first)
	}
	opened := gate.Opened(context.Background(), []openepisodes.Key{key("7"), key("8")})
	sort.Strings(opened[key("7")])
	if !reflect.DeepEqual(opened, map[openepisodes.Key][]string{key("7"): {"fp-1", "fp-2"}}) {
		t.Fatalf("open by the record = %v, want strategy 7's two", opened)
	}
	clk.at = clk.at.Add(9 * time.Minute)
	if first := gate.Track("group-1", time.Minute, key("7")); len(first) != 0 {
		t.Fatalf("tracked for the first time again nine minutes later: %v", first)
	}
	clk.at = clk.at.Add(11 * time.Minute)
	if first := gate.Track("group-1", time.Minute, key("7")); len(first) != 1 {
		t.Fatal("not first after eleven minutes untracked, past which its word is let go of")
	}
	// Another slice of the strategy comes here from another process: its alerts are in the record since, though the
	// strategy is evaluated here already. So are those of one let go of and given back; the slice that stayed is known.
	if first := gate.Track("group-2", time.Minute, key("7")); len(first) != 1 {
		t.Fatal("not new to a Query Group come here, another of its strategy's being here already")
	}
	gate.LetGo("group-2")
	if first := gate.Track("group-1", time.Minute, key("7")); len(first) != 0 {
		t.Fatalf("new again to the Query Group that stayed: %v", first)
	}
	if first := gate.Track("group-2", time.Minute, key("7")); len(first) != 1 {
		t.Fatal("not new to a Query Group given back")
	}
	_ = client.Close()
	if opened := gate.Opened(context.Background(), []openepisodes.Key{key("7")}); len(opened) != 0 {
		t.Fatalf("open by a record that cannot be read = %v", opened)
	}
}
