// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package cmdbcache

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"
)

// corpusPairs is the corpus's fields and records in some order.
func corpusPairs(rng *rand.Rand) [][2]string {
	pairs := make([][2]string, 0, len(dedupCorpus)/2)
	for position := 0; position < len(dedupCorpus); position += 2 {
		pairs = append(pairs, [2]string{dedupCorpus[position], dedupCorpus[position+1]})
	}
	rng.Shuffle(len(pairs), func(i, j int) { pairs[i], pairs[j] = pairs[j], pairs[i] })
	return pairs
}

func pairFields(pairs [][2]string) []string {
	fields := make([]string, 0, 2*len(pairs))
	for _, pair := range pairs {
		fields = append(fields, pair[0], pair[1])
	}
	return fields
}

// Whatever index is held - one of the same records met in another order, with
// some of them absent, or with one host's record under another host's field -
// the index read over it is, field for field, the one every record read whole
// makes: which of a host's two records is its own is decided by this read's
// order, not by the one before.
func TestAnIndexReadOverAHeldOneIsTheOneReadAlone(t *testing.T) {
	at := time.Unix(1_788_000_000, 0)
	for seed := int64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewSource(seed))
		before := newIndexBuilder(at)
		earlier := corpusPairs(rng)
		earlier = earlier[:rng.Intn(len(earlier)+1)]
		for range rng.Intn(3) {
			if len(earlier) > 1 {
				earlier[rng.Intn(len(earlier))][1] = earlier[rng.Intn(len(earlier))][1]
			}
		}
		before.addFields(pairFields(earlier))

		fields := pairFields(corpusPairs(rng))
		over, reference := newIndexBuilder(at), newIndexBuilder(at)
		over.held = before.index
		over.addFields(fields)
		reference.addFieldsDecodingEveryRecord(fields)
		if !reflect.DeepEqual(over.index, reference.index) {
			t.Fatalf("seed %d: over a held index the read is\n %+v\nand alone\n %+v", seed, over.index, reference.index)
		}
	}
}

// A host whose record is the one the held index read keeps the facts it had,
// one whose record changed or is new is read, one that is gone is gone; and
// the held index still says what it said.
func TestOnlyAChangedRecordIsReadOverTheHeldIndex(t *testing.T) {
	record := func(host, business, module int) string {
		return fmt.Sprintf(`{"bk_host_id":%d,"bk_host_innerip":"192.0.2.%d","bk_cloud_id":0,"bk_biz_id":%d,"bk_tenant_id":"system",`+
			`"target_address":{"bk_target_ip":"192.0.2.%d","bk_target_cloud_id":0},"topo_link":{"module|%d":[{"bk_obj_id":"module","bk_inst_id":%d},{"bk_obj_id":"set","bk_inst_id":"text"}]}}`,
			host, host, business, host, module, module)
	}
	fields := func(records map[int]string) []string {
		var page []string
		for host := 1; host <= 4; host++ {
			if text, there := records[host]; there {
				page = append(page, fmt.Sprint(host), text, fmt.Sprintf("192.0.2.%d|0", host), text)
			}
		}
		return page
	}
	at := time.Unix(1_788_000_000, 0)
	first := newIndexBuilder(at)
	first.addFields(fields(map[int]string{1: record(1, 2, 10), 2: record(2, 2, 10), 3: record(3, 2, 10)}))
	held := first.index
	second := newIndexBuilder(at)
	second.held = held
	second.addFields(fields(map[int]string{1: record(1, 2, 10), 2: record(2, 7, 10), 4: record(4, 2, 10)}))
	index := second.index

	if index.byHostID["1"] != held.byHostID["1"] {
		t.Error("the host whose record did not change was read again")
	}
	if host := index.byHostID["2"]; host == nil || host.BusinessID != "7" || held.byHostID["2"].BusinessID != "2" {
		t.Errorf("the host that moved business is %+v, and in the held index %+v", host, held.byHostID["2"])
	}
	if _, found := index.Lookup("3"); found || index.Hosts() != 3 {
		t.Errorf("the index holds %d hosts, the one that is gone among them: %v", index.Hosts(), found)
	}
	if host, count := index.AddressHost("system", "192.0.2.3|0"); host != nil || count != 0 {
		t.Errorf("the address of the host that is gone has %d hosts", count)
	}
	for _, host := range []string{"1", "2", "4"} {
		facts := index.byHostID[host]
		if named, count := index.AddressHost("system", "192.0.2."+host+"|0"); named != facts || count != 1 {
			t.Errorf("host %s is not the one at its address: %+v of %d", host, named, count)
		}
		if tenant, key, found := index.HostAddress(host); !found || tenant != "system" || key != "192.0.2."+host+"|0" {
			t.Errorf("host %s's address is %s %s %v", host, tenant, key, found)
		}
		// Read in two loads or in one, the hosts of one module hold one list.
		if &facts.TopoNodes[0] != &held.byHostID["1"].TopoNodes[0] {
			t.Errorf("host %s has a list of its own for the nodes of host 1", host)
		}
	}
	// A node refused is refused in each load that files its host.
	if index.Refused().TopoNodes != 3 || held.Refused().TopoNodes != 3 {
		t.Errorf("topology nodes refused: %d, and %d in the held index, want one for each of 3 hosts", index.Refused().TopoNodes, held.Refused().TopoNodes)
	}
}

// The same for service instances read alone onto held hosts.
func TestOnlyAChangedServiceInstanceIsReadOverTheHeldIndex(t *testing.T) {
	record := func(instance, module int) string {
		return fmt.Sprintf(`{"service_instance_id":%d,"bk_host_id":1,"ip":"192.0.2.1","topo_link":{"module|%d":[{"bk_obj_id":"module","bk_inst_id":%d},{"bk_obj_id":"set"}]}}`, instance, module, module)
	}
	at := time.Unix(1_788_000_000, 0)
	first := newIndexBuilder(at)
	first.addServiceInstanceFields([]string{"1", record(1, 10), "2", record(2, 10), "3", record(3, 10)})
	held := first.index
	fields := []string{"1", record(1, 10), "2", record(2, 11), "4", record(4, 10)}
	over, alone := newIndexBuilder(at), newIndexBuilder(at)
	over.held = held
	over.addServiceInstanceFields(fields)
	alone.addServiceInstanceFields(fields)
	if !reflect.DeepEqual(over.index, alone.index) {
		t.Fatalf("over a held index the read is\n %+v\nand alone\n %+v", over.index, alone.index)
	}
	if over.index.serviceInstances["1"] != held.serviceInstances["1"] {
		t.Error("the instance whose record did not change was read again")
	}
	if over.index.refused.TopoNodes != 3 || over.index.refusedInstanceNodes != 3 {
		t.Errorf("topology nodes refused: %d and %d of instances, want 3", over.index.refused.TopoNodes, over.index.refusedInstanceNodes)
	}
}
