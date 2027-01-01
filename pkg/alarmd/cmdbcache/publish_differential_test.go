// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package cmdbcache

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// publishScript is the CMDB cache writer's own publish step, but for its
// lease: every staged hash renamed over its key and the group's publish time
// written, all in one script.
const publishScript = `
local pairs_end = 2 * tonumber(ARGV[1])
for index = 1, pairs_end, 2 do
    redis.call('rename', KEYS[index], KEYS[index + 1])
    redis.call('hdel', KEYS[index + 1], '__empty__')
end
for index = pairs_end + 1, #KEYS do
    redis.call('set', KEYS[index], ARGV[2], 'EX', 604800)
end
return 1`

// publishingWriter is that writer over a real Redis, on a clock a test
// moves: a round of its host group, or of its service instance group alone.
type publishingWriter struct {
	t      *testing.T
	client *redis.Client
	now    int64
}

func (writer *publishingWriter) publish(marker string, hashes map[string]map[string]string) {
	writer.t.Helper()
	ctx := context.Background()
	writer.now += 1 + writer.now%7
	var keys []string
	for key, fields := range hashes {
		staged := key + ".staged"
		pipe := writer.client.Pipeline()
		pipe.HSet(ctx, staged, "__empty__", "1")
		for field, value := range fields {
			pipe.HSet(ctx, staged, field, value)
		}
		if _, err := pipe.Exec(ctx); err != nil {
			writer.t.Fatal(err)
		}
		keys = append(keys, staged, key)
	}
	pairs := len(keys) / 2
	if marker != "" {
		keys = append(keys, marker)
	}
	if err := writer.client.Eval(ctx, publishScript, keys, pairs, writer.now).Err(); err != nil {
		writer.t.Fatal(err)
	}
}

const differentialPrefix = "bk_monitorv3.ce.cache."

// publishedHost is host's record in one version of it: the version is its
// business, its module and its agent.
func publishedHost(host, version int) string {
	return fmt.Sprintf(`{"bk_host_id":%d,"bk_host_innerip":"10.0.%d.%d","bk_cloud_id":0,"bk_biz_id":%d,"bk_agent_id":"agent-%d-%d",`+
		`"model_id":"host","model_inst_id":"%d","bk_tenant_id":"system","target_address":{"bk_target_ip":"10.0.%d.%d","bk_target_cloud_id":0},`+
		`"topo_link":{"module|%d":[{"bk_obj_id":"module","bk_inst_id":%d},{"bk_obj_id":"set","bk_inst_id":%d}]}}`,
		host, host>>8, host&255, 2+version%3, host, version, host, host>>8, host&255, 100+version%17, 100+version%17, 10+version%5)
}

// publishedHosts is what one round of the writer's host group publishes: hosts,
// each of its version.
func publishedHosts(versions map[int]int) map[string]map[string]string {
	hosts, agents, topo := map[string]string{}, map[string]string{}, map[string]string{}
	for host, version := range versions {
		record := publishedHost(host, version)
		hosts[strconv.Itoa(host)], hosts[fmt.Sprintf("10.0.%d.%d|0", host>>8, host&255)] = record, record
		agents[fmt.Sprintf("agent-%d-%d", host, version)] = strconv.Itoa(host)
		topo[fmt.Sprintf("module|%d", 100+version%17)] = "{}"
	}
	return map[string]map[string]string{
		differentialPrefix + "cmdb.host": hosts, differentialPrefix + "cmdb.agent_id": agents, differentialPrefix + "cmdb.topo": topo,
		differentialPrefix + "cmdb.bcs_cluster_business": {"BCS-K8S-00000": strconv.Itoa(2 + len(versions)%4)},
	}
}

func publishedInstances(instances, version int) map[string]map[string]string {
	fields := map[string]string{}
	for id := 1; id <= instances; id++ {
		fields[strconv.Itoa(id)] = fmt.Sprintf(`{"service_instance_id":%d,"bk_host_id":%d,"ip":"10.0.0.%d","topo_link":{"module|%d":[{"bk_obj_id":"module","bk_inst_id":%d}]}}`,
			id, id, id&255, 100+version, 100+version)
	}
	return map[string]map[string]string{differentialPrefix + "cmdb.service_instance": fields}
}

// comparableIndex puts an index's slices in one order and leaves out when it was
// built, so two of them are compared by what they say.
func comparableIndex(index *Index) Index {
	sortHostNodes(index)
	for _, instance := range index.serviceInstances {
		sort.Strings(instance.TopoNodes)
	}
	for _, hosts := range index.byNode {
		sort.Slice(hosts, func(i, j int) bool { return hosts[i].HostID < hosts[j].HostID })
	}
	said := *index
	said.builtAt = time.Time{}
	return said
}

// interruption runs its act once, before the read of a refresh it counts
// down to: what happens while a rebuild is part way.
type interruption struct {
	reads int
	act   func()
	fail  error
}

func (hook *interruption) BeforeProcess(ctx context.Context, command redis.Cmder) (context.Context, error) {
	if command.Name() != "hscan" || hook.reads == 0 {
		return ctx, nil
	}
	if hook.reads--; hook.reads > 0 {
		return ctx, nil
	}
	if hook.act != nil {
		hook.act()
	}
	return ctx, hook.fail
}

func (hook *interruption) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (hook *interruption) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (hook *interruption) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

type differentialRig struct {
	*publishingWriter
	hook   *interruption
	reader *Reader
	store  *Store
	seen   []string
}

func newDifferentialRig(t *testing.T) *differentialRig {
	t.Helper()
	options := &redis.Options{Addr: redistest.Start(t).Addr}
	read, write := redis.NewClient(options), redis.NewClient(options)
	t.Cleanup(func() { _, _ = read.Close(), write.Close() })
	rig := &differentialRig{publishingWriter: &publishingWriter{t: t, client: write, now: time.Now().Unix() - 100000}, hook: &interruption{}}
	read.AddHook(rig.hook)
	reader, err := NewReader(read, "bk_monitorv3.ce")
	if err != nil {
		t.Fatal(err)
	}
	reader.sleep = func(time.Duration) {}
	rig.reader = reader
	rig.store, err = NewStore(reader, StoreOptions{RefreshInterval: time.Minute, MaxAge: 100 * time.Hour, PublishedMaxAge: 100 * time.Hour,
		ObserveRead: func(result, reason string) { rig.seen = append(rig.seen, result+"/"+reason) }})
	if err != nil {
		t.Fatal(err)
	}
	return rig
}

// wantAsReadWhole fails unless the held index says what a load of the whole
// cache by a reader that never held one says now.
func (rig *differentialRig) wantAsReadWhole(when string) {
	rig.t.Helper()
	fresh, err := NewReader(rig.client, "bk_monitorv3.ce")
	if err != nil {
		rig.t.Fatal(err)
	}
	whole, err := fresh.Load(context.Background(), time.Now())
	if err != nil {
		rig.t.Fatal(err)
	}
	held, want := comparableIndex(rig.store.Current()), comparableIndex(whole)
	if reflect.DeepEqual(held, want) {
		return
	}
	for name, each := range map[string][2]any{"byIdentity": {held.byIdentity, want.byIdentity}, "byAgent": {held.byAgent, want.byAgent},
		"byHostID": {held.byHostID, want.byHostID}, "serviceInstances": {held.serviceInstances, want.serviceInstances},
		"byNode": {held.byNode, want.byNode}, "topoNodes": {held.topoNodes, want.topoNodes},
		"hostsAt": {held.hostsAt, want.hostsAt}, "clusterBusiness": {held.clusterBusiness, want.clusterBusiness},
		"namespaceBusiness": {held.namespaceBusiness, want.namespaceBusiness}, "refused": {held.refused, want.refused},
		"publishedAt": {held.publishedAt, want.publishedAt}, "serviceInstancePublishedAt": {held.serviceInstancePublishedAt, want.serviceInstancePublishedAt},
		"sourceRefreshedAt": {held.sourceRefreshedAt, want.sourceRefreshedAt}, "agentsUnreadable": {held.agentsUnreadable, want.agentsUnreadable}} {
		if !reflect.DeepEqual(each[0], each[1]) {
			rig.t.Logf("differs in %s", name)
		}
	}
	rig.t.Fatalf("%s: the held index (%d hosts, %d instances) is not what the cache read whole says (%d hosts, %d instances); reads %v", when,
		held.hosts, len(held.serviceInstances), want.hosts, len(want.serviceInstances), rig.seen[max(0, len(rig.seen)-6):])
}

// Whatever order the writer's rounds come in - the hosts published or not,
// the service instances published with a time, without one, gone, another
// writer's time there and gone again, a rebuild that fails part way - a
// refresh nothing was published during leaves the store holding what the
// cache read whole holds then.
func TestAStoreRefreshedOverAnyRoundsHoldsWhatTheCacheReadWholeHolds(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			rig := newDifferentialRig(t)
			ctx := context.Background()
			versions := map[int]int{}
			for host := 1; host <= 1500; host++ {
				versions[host] = 0
			}
			rig.publish(rig.reader.publishedKey(), publishedHosts(versions))
			kinds, unread := map[string]int{}, &failedKey{}
			rig.reader.client.(*redis.Client).AddHook(unread)
			for round := 0; round < 60; round++ {
				var did []string
				for range 1 + rng.Intn(2) {
					kind := []string{"none", "none", "hosts", "hosts", "instances", "instances untimed", "instances gone", "other writer", "failed", "mapping unread"}[rng.Intn(10)]
					did = append(did, kind)
					kinds[kind]++
					switch kind {
					case "hosts":
						for range 40 {
							host := 1 + rng.Intn(2200)
							if _, there := versions[host]; there && rng.Intn(4) == 0 {
								delete(versions, host)
							} else {
								versions[host] = rng.Intn(1000)
							}
						}
						rig.publish(rig.reader.publishedKey(), publishedHosts(versions))
					case "instances":
						rig.publish(rig.reader.serviceInstancePublishedKey(), publishedInstances(rng.Intn(1200), rng.Intn(9)))
					case "instances untimed":
						rig.client.Del(ctx, rig.reader.serviceInstancePublishedKey())
						rig.publish("", publishedInstances(1+rng.Intn(1200), rng.Intn(9)))
					case "instances gone":
						rig.client.Del(ctx, rig.reader.serviceInstancePublishedKey(), rig.reader.serviceInstanceKey())
					case "other writer":
						if rig.client.Exists(ctx, rig.reader.refreshedKey()).Val() == 0 {
							rig.client.Set(ctx, rig.reader.refreshedKey(), rig.now, 0)
						} else {
							rig.client.Del(ctx, rig.reader.refreshedKey())
						}
					case "mapping unread":
						// Hosts published with their mappings, one of the mappings failing to
						// be read with them, and in half the rounds once more on its own.
						versions[1+rng.Intn(1500)] = rng.Intn(1000)
						group := publishedHosts(versions)
						group[differentialPrefix+"cmdb.bcs_namespace_business"] = map[string]string{"BCS-K8S-00000|default": strconv.Itoa(2 + rng.Intn(5))}
						rig.publish(rig.reader.publishedKey(), group)
						unread.key, unread.met = differentialPrefix+[]string{"cmdb.bcs_cluster_business", "cmdb.bcs_namespace_business"}[rng.Intn(2)], false
						for range 1 + rng.Intn(2) {
							if err := rig.store.Refresh(ctx); err != nil {
								t.Fatal(err)
							}
						}
						if !unread.met {
							t.Fatal("the mapping was not read")
						}
						unread.key = ""
					case "failed":
						rig.hook.reads, rig.hook.fail = 1+rng.Intn(4), errors.New("connection reset by peer")
						_ = rig.store.Refresh(ctx)
						rig.hook.reads, rig.hook.fail = 0, nil
					}
				}
				if err := rig.store.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				rig.wantAsReadWhole(fmt.Sprintf("round %d after %s", round, strings.Join(did, ", ")))
			}
			reads := map[string]int{}
			for _, read := range rig.seen {
				reads[read]++
			}
			t.Logf("rounds %v; reads %v", kinds, reads)
			if reads["unchanged/none"]+reads["unchanged/service_instances_absent"] == 0 || reads["full/published"] == 0 {
				t.Fatalf("reads %v: want refreshes that kept the index among them", reads)
			}
		})
	}
}

// The hosts published again while a rebuild is part way: every host both
// rounds have is in the index the rebuild makes, by either round's record,
// whatever the hash grew or shrank to - one left out would read as a host
// that is gone - and the refresh after reads the round whole.
func TestAPublishWhileARebuildIsPartWayLosesNoHostAndIsReadNext(t *testing.T) {
	for _, sizes := range [][2]int{{3000, 3000}, {3000, 9000}, {9000, 3000}, {1500, 20000}, {20000, 1500}} {
		for _, at := range []int{1, 2, 4} {
			t.Run(fmt.Sprintf("%d to %d hosts before read %d", sizes[0], sizes[1], at), func(t *testing.T) {
				rig := newDifferentialRig(t)
				ctx := context.Background()
				group := func(hosts, version int) map[string]map[string]string {
					versions := make(map[int]int, hosts)
					for host := 1; host <= hosts; host++ {
						versions[host] = version
					}
					return publishedHosts(versions)
				}
				rig.publish(rig.reader.publishedKey(), group(100, 1))
				if err := rig.store.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				rig.publish(rig.reader.publishedKey(), group(sizes[0], 2))
				published := false
				rig.hook.reads, rig.hook.act = at, func() { published = true; rig.publish(rig.reader.publishedKey(), group(sizes[1], 3)) }
				if err := rig.store.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				if !published {
					t.Fatal("nothing was published during the rebuild")
				}
				held := rig.store.Current()
				lost, versions := 0, map[string]int{}
				for host := 1; host <= min(sizes[0], sizes[1]); host++ {
					facts, found := held.Lookup(strconv.Itoa(host))
					byAddress, foundByAddress := held.Lookup(fmt.Sprintf("10.0.%d.%d|0", host>>8, host&255))
					if !found || !foundByAddress || facts != byAddress {
						lost++
						continue
					}
					versions[facts.BusinessID]++
				}
				if lost > 0 {
					t.Errorf("%d hosts both rounds have are not in the index under both their keys", lost)
				}
				t.Logf("held %d hosts, by business %v", held.Hosts(), versions)
				if err := rig.store.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				rig.wantAsReadWhole("the refresh after")
			})
		}
	}
}

// A mapping or the agents a load could not read are read again at the next
// refresh, not at the writer's next round: until then the events that need
// them go without a business, or their hosts.
func TestWhatALoadCouldNotReadIsReadAgainAtTheNextRefresh(t *testing.T) {
	for _, suffix := range []string{"cmdb.bcs_cluster_business", "cmdb.bcs_namespace_business", "cmdb.agent_id"} {
		t.Run(suffix, func(t *testing.T) {
			rig := newDifferentialRig(t)
			ctx := context.Background()
			group := publishedHosts(map[int]int{1: 1, 2: 2})
			group[differentialPrefix+"cmdb.bcs_namespace_business"] = map[string]string{"BCS-K8S-00000|default": "3"}
			rig.publish(rig.reader.publishedKey(), group)
			failing := &failedKey{key: differentialPrefix + suffix}
			rig.reader.client.(*redis.Client).AddHook(failing)
			if err := rig.store.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			if !failing.met {
				t.Fatal("the hash was not read")
			}
			failing.key = ""
			if err := rig.store.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			rig.wantAsReadWhole("the refresh after the one that could not read it")
		})
	}
}

// failedKey fails the scans of one key, as a read that timed out does.
type failedKey struct {
	key string
	met bool
}

func (hook *failedKey) BeforeProcess(ctx context.Context, command redis.Cmder) (context.Context, error) {
	if args := command.Args(); hook.key != "" && command.Name() == "hscan" && len(args) > 1 && args[1] == hook.key {
		hook.met = true
		return ctx, errors.New("i/o timeout")
	}
	return ctx, nil
}

func (hook *failedKey) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (hook *failedKey) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (hook *failedKey) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

// A mapping that keeps failing to be read is tried again alone, each refresh
// once: the hosts the writer did not publish again are not read for it, what
// the mapping held before stands and says it was not read, and the refresh
// after it can be read has it as the cache does.
func TestAMappingThatKeepsFailingIsTriedAloneOnTheHeldHosts(t *testing.T) {
	const mapping, hosts = differentialPrefix + "cmdb.bcs_cluster_business", differentialPrefix + "cmdb.host"
	rig := newDifferentialRig(t)
	ctx := context.Background()
	refresh := func() {
		t.Helper()
		if err := rig.store.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rig.publish(rig.reader.publishedKey(), publishedHosts(map[int]int{1: 1, 2: 2}))
	refresh()
	before := rig.store.Current().clusterBusiness.entries
	if len(before) != 1 {
		t.Fatalf("setup: the mapping held is %v", before)
	}
	failing, scans := &failedKey{key: mapping}, scanCounts{}
	client := rig.reader.client.(*redis.Client)
	client.AddHook(scans)
	client.AddHook(failing)
	// The round with one more host maps the cluster to another business.
	rig.publish(rig.reader.publishedKey(), publishedHosts(map[int]int{1: 1, 2: 2, 3: 3}))
	refresh()
	for tried := 1; tried <= 3; tried++ {
		if held := rig.store.Current().clusterBusiness; !held.readFailed || !reflect.DeepEqual(held.entries, before) {
			t.Fatalf("the mapping that was not read is %+v, want %v kept and said unread", held, before)
		}
		clear(scans)
		refresh()
		if scans[mapping] != 1 || scans[hosts] != 0 {
			t.Fatalf("refresh %d read %v, want the mapping alone, once", tried, scans)
		}
	}
	failing.key = ""
	refresh()
	rig.wantAsReadWhole("the refresh after the mapping can be read")
	clear(scans)
	refresh()
	if len(scans) != 0 {
		t.Fatalf("with everything read a refresh read %v", scans)
	}
}

// scanCounts is the hash scans begun, by key.
type scanCounts map[string]int

func (counts scanCounts) BeforeProcess(ctx context.Context, command redis.Cmder) (context.Context, error) {
	if args := command.Args(); command.Name() == "hscan" && len(args) > 2 && fmt.Sprint(args[2]) == "0" {
		counts[fmt.Sprint(args[1])]++
	}
	return ctx, nil
}

func (counts scanCounts) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (counts scanCounts) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (counts scanCounts) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }
