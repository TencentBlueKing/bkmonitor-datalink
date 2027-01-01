// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package cmdbcache

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"
)

func (client *markerClient) MGet(_ context.Context, keys ...string) *redis.SliceCmd {
	values := make([]interface{}, len(keys))
	for index, key := range keys {
		client.noteScan("GET " + key)
		if err, failing := client.failing[key]; failing {
			return redis.NewSliceResult(nil, err)
		}
		if value, found := client.strings[key]; found {
			values[index] = value
		}
	}
	return redis.NewSliceResult(values, nil)
}

const (
	unchangedPrefix       = "bk_monitorv3.ce"
	unchangedHostKey      = unchangedPrefix + ".cache.cmdb.host"
	unchangedPublished    = unchangedPrefix + ".cache.cmdb_published_at.host_topo"
	unchangedInstances    = unchangedPrefix + ".cache.cmdb_published_at.service_instance"
	unchangedInstanceHash = unchangedPrefix + ".cache.cmdb.service_instance"
	unchangedRefreshed    = unchangedPrefix + ".cache.cmdb_last_refresh_all_time.host_topo"
)

// unchangedHarness is a store over a reader whose client answers the marker
// keys and the host hash, on a clock the test moves a minute at a time.
type unchangedHarness struct {
	t        *testing.T
	client   *markerClient
	store    *Store
	now      time.Time
	observed []string
}

func newUnchangedHarness(t *testing.T, markers map[string]string) *unchangedHarness {
	t.Helper()
	harness := &unchangedHarness{t: t, now: time.Unix(1700000000, 0).UTC(),
		client: &markerClient{hashClient: &hashClient{hashes: map[string][]string{unchangedHostKey: {"501", hostUnderSet}}},
			strings: markers}}
	reader, err := NewReader(harness.client, unchangedPrefix)
	if err != nil {
		t.Fatal(err)
	}
	harness.store, err = NewStore(reader, StoreOptions{RefreshInterval: time.Minute, MaxAge: 10 * time.Minute,
		PublishedMaxAge: 15 * time.Minute, Now: func() time.Time { return harness.now },
		ObserveRead: func(result, reason string) { harness.observed = append(harness.observed, result+"/"+reason) }})
	if err != nil {
		t.Fatal(err)
	}
	return harness
}

// refresh moves the clock by step and refreshes once, and reports whether
// the host hash was read.
func (harness *unchangedHarness) refresh(step time.Duration) (scanned bool, err error) {
	harness.now = harness.now.Add(step)
	harness.client.resetScans()
	err = harness.store.Refresh(context.Background())
	for _, read := range harness.client.scanned() {
		if read == unchangedHostKey {
			scanned = true
		}
	}
	return scanned, err
}

func (harness *unchangedHarness) wantScans(want ...bool) {
	harness.t.Helper()
	for round, wanted := range want {
		scanned, err := harness.refresh(time.Minute)
		if err != nil {
			harness.t.Fatalf("round %d: %v", round, err)
		}
		if scanned != wanted {
			harness.t.Fatalf("round %d read the host hash: %v, want %v", round, scanned, wanted)
		}
	}
}

func epoch(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }

// A writer that publishes whole snapshots with a publish time, and no second
// writer: a refresh that finds the time where the held index has it keeps
// the index without reading the hosts, for as long as that lasts -- past
// alarmd's own read staleness bound too, since the facts age on the publish
// time -- and a new time is read in full.
func TestAnUnchangedPublishTimeKeepsTheHeldIndexWithoutReadingTheHosts(t *testing.T) {
	published := time.Unix(1699999990, 0).UTC()
	harness := newUnchangedHarness(t, map[string]string{unchangedPublished: epoch(published), unchangedInstances: epoch(published)})
	harness.wantScans(true, false, false)
	if health := harness.store.Health(); health.Unchanged != 2 || health.Refreshes != 1 || health.Degraded {
		t.Fatalf("health = %+v, want one full read and two unchanged", health)
	}
	harness.client.strings[unchangedPublished] = epoch(harness.now)
	harness.wantScans(true, false)
	if got := harness.store.Health().PublishedAge; got != 2*time.Minute {
		t.Fatalf("published age = %s, want two minutes: the kept index keeps the new publish time", got)
	}
	// Twelve minutes more with no publish: kept throughout, and judged on
	// the publish time, not degraded until that is past its own bound.
	unchanged := make([]bool, 12)
	harness.wantScans(unchanged...)
	if health := harness.store.Health(); health.Degraded || health.PublishedAge != 14*time.Minute {
		t.Fatalf("health = %+v, want kept, published 14 minutes ago and not yet stale", health)
	}
	harness.wantScans(false, false)
	if health := harness.store.Health(); !health.Degraded || health.DegradedReason != IndexStale {
		t.Fatalf("health = %+v, want stale once the publish time is past its bound", health)
	}
	want := []string{"full/first", "unchanged/none", "unchanged/none", "full/published"}
	for range 15 {
		want = append(want, "unchanged/none")
	}
	if !reflect.DeepEqual(harness.observed, want) {
		t.Fatalf("observed %v, want %v", harness.observed, want)
	}
}

func (harness *unchangedHarness) wantObserved(want ...string) {
	harness.t.Helper()
	if !reflect.DeepEqual(harness.observed, want) {
		harness.t.Fatalf("observed %v, want %v", harness.observed, want)
	}
}

// Every refresh reads the hosts when the writer publishes no time for them,
// when a second writer's refresh time is there (it may change the hashes in
// place), and when that second writer appears after the held index was read;
// and each says why.
func TestEveryRefreshReadsTheHostsUnlessTheOnlyWriterSaysItHasNotPublishedThem(t *testing.T) {
	published := epoch(time.Unix(1699999990, 0))
	t.Run("no publish time", func(t *testing.T) {
		harness := newUnchangedHarness(t, map[string]string{})
		harness.wantScans(true, true)
		harness.wantObserved("full/first", "full/no_publish_time")
	})
	t.Run("a publish time that is gone", func(t *testing.T) {
		harness := newUnchangedHarness(t, map[string]string{unchangedPublished: published, unchangedInstances: published})
		harness.wantScans(true, false)
		delete(harness.client.strings, unchangedPublished)
		harness.wantScans(true, true)
		harness.wantObserved("full/first", "unchanged/none", "full/no_publish_time", "full/no_publish_time")
	})
	t.Run("a second writer", func(t *testing.T) {
		harness := newUnchangedHarness(t, map[string]string{unchangedPublished: published, unchangedInstances: published,
			unchangedRefreshed: published})
		harness.wantScans(true, true)
		harness.wantObserved("full/first", "full/other_writer")
	})
	t.Run("a second writer that appears later", func(t *testing.T) {
		harness := newUnchangedHarness(t, map[string]string{unchangedPublished: published, unchangedInstances: published})
		harness.wantScans(true, false)
		harness.client.strings[unchangedRefreshed] = published
		harness.wantScans(true, true)
		harness.wantObserved("full/first", "unchanged/none", "full/other_writer", "full/other_writer")
	})
}

// A writer whose service instance group keeps failing: it publishes the
// hosts with a time, and neither the service instance hash nor a time for
// it. The hosts are not read again while their time stands, no hash is
// scanned at all, and each such refresh is counted by name, not as one that
// found both groups unmoved.
func TestAMissingServiceInstancePublishTimeDoesNotHaveTheHostsRead(t *testing.T) {
	harness := newUnchangedHarness(t, map[string]string{unchangedPublished: epoch(time.Unix(1699999990, 0))})
	harness.wantScans(true)
	first, _ := harness.store.Usable()
	for range 3 {
		harness.wantScans(false)
		for _, read := range harness.client.scanned() {
			if !strings.HasPrefix(read, "GET ") && read != "EXISTS "+unchangedInstanceHash {
				t.Fatalf("a refresh with nothing published read %q", read)
			}
		}
	}
	if held, _ := harness.store.Usable(); held != first {
		t.Fatal("the index was replaced with nothing published")
	}
	harness.wantObserved("full/first", "unchanged/service_instances_absent", "unchanged/service_instances_absent",
		"unchanged/service_instances_absent")

	// The hash appears, still with no time: its instances are held from the
	// next refresh, on the same hosts, and it is read again each refresh
	// since nothing says whether it moved - which finds the one that goes.
	harness.client.hashes[unchangedInstanceHash] = []string{"7", instanceOnSpareHost, "8", instanceOnSpareHost}
	harness.wantScans(false)
	held, _ := harness.store.Usable()
	if _, found := held.LookupServiceInstance("7"); !found || held.Hosts() != 1 || held.byHostID["501"] != first.byHostID["501"] {
		t.Fatalf("instance held %v on %d hosts, want it, on the hosts already held", found, held.Hosts())
	}
	harness.client.hashes[unchangedInstanceHash] = []string{"8", instanceOnSpareHost}
	harness.wantScans(false)
	if held, _ = harness.store.Usable(); held.ServiceInstances() != 1 {
		t.Fatalf("%d instances held after one was deleted, want 1", held.ServiceInstances())
	}
	delete(harness.client.hashes, unchangedInstanceHash)
	harness.wantScans(false, false)
	if held, _ = harness.store.Usable(); held.ServiceInstances() != 0 {
		t.Fatalf("%d instances held after the hash went, want none", held.ServiceInstances())
	}
	harness.wantObserved("full/first", "unchanged/service_instances_absent", "unchanged/service_instances_absent",
		"unchanged/service_instances_absent", "service_instances/service_instances_no_publish_time",
		"service_instances/service_instances_no_publish_time", "service_instances/service_instances_no_publish_time",
		"unchanged/service_instances_absent")
	// The hosts published again are read, whatever the instances' time says.
	harness.client.strings[unchangedPublished] = epoch(harness.now)
	harness.wantScans(true, false)
}

// The service instance hash published on its own schedule is read alone when
// its time moves, and not when it stands; what it refused replaces what it
// had refused, and the hosts' count stays.
func TestAServiceInstancePublishAloneReadsThatHashAlone(t *testing.T) {
	published := epoch(time.Unix(1699999990, 0))
	harness := newUnchangedHarness(t, map[string]string{unchangedPublished: published, unchangedInstances: published})
	const badNode = `{"service_instance_id":7,"bk_host_id":501,"topo_link":{"a":[{"bk_obj_id":"","bk_inst_id":1}]}}`
	harness.client.hashes[unchangedHostKey] = append(harness.client.hashes[unchangedHostKey], "bad", "{")
	harness.client.hashes[unchangedInstanceHash] = []string{"7", badNode, "9", "{"}
	harness.wantScans(true, false)
	if refused := harness.store.Health().Refused; refused != (RefusedRecords{Hosts: 1, ServiceInstances: 1, TopoNodes: 1}) {
		t.Fatalf("setup: refused %+v", refused)
	}
	harness.client.hashes[unchangedInstanceHash] = []string{"7", instanceOnSpareHost}
	harness.client.strings[unchangedInstances] = epoch(harness.now)
	harness.wantScans(false, false)
	if refused := harness.store.Health().Refused; refused != (RefusedRecords{Hosts: 1}) {
		t.Fatalf("refused %+v, want only the host record", refused)
	}
	harness.wantObserved("full/first", "unchanged/none", "service_instances/service_instances_published", "unchanged/none")
}

// The first load runs at full speed, since the replica's start waits for
// it; a rebuild beside the Slots stops for them every slice.
func TestARebuildGivesWayAndTheFirstLoadDoesNot(t *testing.T) {
	fields := make([]string, 0, 40000)
	for host := range 20000 {
		fields = append(fields, strconv.Itoa(host+1), `{"bk_host_id":`+strconv.Itoa(host+1)+`,"bk_biz_id":2}`)
	}
	reader, err := NewReader(&hashClient{hashes: map[string][]string{unchangedHostKey: fields}}, unchangedPrefix)
	if err != nil {
		t.Fatal(err)
	}
	rests := 0
	reader.sleep = func(time.Duration) { rests++ }
	load := func() (int, time.Duration) {
		t.Helper()
		rests = 0
		start := time.Now()
		if index, err := reader.Load(context.Background(), start); err != nil || index.Hosts() != 20000 {
			t.Fatal(err)
		}
		return rests, time.Since(start)
	}
	if rested, _ := load(); rested != 0 {
		t.Fatalf("the first load gave way %d times, want none", rested)
	}
	for range 2 {
		if rested, took := load(); rested == 0 || time.Duration(rested) > took/readSlice {
			t.Fatalf("a rebuild gave way %d times in %s, want once a slice of %s", rested, took, readSlice)
		}
	}
}

// The publish marks unreadable: the refresh reads in full, which fails on
// the same store and keeps the held index, counted as failed.
func TestUnreadablePublishMarksFallBackToTheFullRead(t *testing.T) {
	published := epoch(time.Unix(1699999990, 0))
	harness := newUnchangedHarness(t, map[string]string{unchangedPublished: published, unchangedInstances: published})
	harness.wantScans(true)
	harness.client.failing = map[string]error{unchangedPublished: errors.New("i/o timeout")}
	if _, err := harness.refresh(time.Minute); err == nil {
		t.Fatal("a refresh whose publish marks could not be read succeeded")
	}
	if last := harness.observed[len(harness.observed)-1]; last != "failed/marks_unreadable" {
		t.Fatalf("observed %v, want the last read failed", harness.observed)
	}
	if index, reason := harness.store.Usable(); index == nil || reason != "" {
		t.Fatalf("after a failed read the store holds %v (%q), want the held index", index, reason)
	}
}
