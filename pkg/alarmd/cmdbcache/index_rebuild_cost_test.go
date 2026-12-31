// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package cmdbcache

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// rebuildCostHostsEnv names how many hosts the cost of a rebuild is measured at: a measurement run by hand, for the
// sizing table, skipped without it.
const rebuildCostHostsEnv = "ALARMD_CMDB_REBUILD_HOSTS"

// rebuildCostInstancesEnv is how many service instances are published beside them, none without it;
// rebuildCostMemoryEnv the container memory in MiB whose garbage collection settings the loads run under, the
// runtime's own without it.
const (
	rebuildCostInstancesEnv = "ALARMD_CMDB_REBUILD_INSTANCES"
	rebuildCostMemoryEnv    = "ALARMD_CMDB_REBUILD_MEMORY_MIB"
)

// rebuildCostRecord is one host record of the writer's shape and a middling size: its links name three nodes each.
// version is the module it moved to, a change of the record.
func rebuildCostRecord(host, version int) string {
	var record strings.Builder
	fmt.Fprintf(&record, `{"bk_host_id":%d,"bk_host_innerip":"10.%d.%d.%d","bk_cloud_id":0,"bk_biz_id":%d,"bk_state":"运营中[需告警]",`+
		`"bk_agent_id":"0200000000%012d","bk_host_name":"host-%d","bk_os_name":"linux centos","bk_isp_name":"1","bk_province_name":"440000",`+
		`"operator":["admin","operator"],"bk_bak_operator":["admin"],"model_id":"host","model_inst_id":"%d",`+
		`"bk_tenant_id":"system","target_address":{"bk_target_ip":"10.%d.%d.%d","bk_target_cloud_id":0},"topo_link":{`,
		1000000+host, host>>16&255, host>>8&255, host&255, 2+host%200, host, host, 1000000+host, host>>16&255, host>>8&255, host&255)
	for link := 0; link < 2; link++ {
		module := (host+version)%12000 + link*12000
		if link > 0 {
			record.WriteString(",")
		}
		fmt.Fprintf(&record, `"module|%d":[{"bk_inst_id":%d,"bk_inst_name":"module-%d","bk_obj_id":"module","bk_obj_name":"模块"},`+
			`{"bk_inst_id":%d,"bk_inst_name":"set-%d","bk_obj_id":"set","bk_obj_name":"集群"},`+
			`{"bk_inst_id":%d,"bk_inst_name":"biz-%d","bk_obj_id":"biz","bk_obj_name":"业务"}]`,
			module, module, module, module%2100, module%2100, 2+host%200, 2+host%200)
	}
	record.WriteString("}}")
	return record.String()
}

// rebuildCostInstance is one service instance record on that host.
func rebuildCostInstance(instance, hosts int) string {
	host := instance % hosts
	return fmt.Sprintf(`{"service_instance_id":%d,"name":"instance-%d","bk_host_id":%d,"bk_module_id":%d,"service_category_id":2,"ip":"10.%d.%d.%d",`+
		`"bk_cloud_id":0,"process_instances":[],"topo_link":{"module|%d":[{"bk_inst_id":%d,"bk_inst_name":"module-%d","bk_obj_id":"module"},`+
		`{"bk_inst_id":%d,"bk_inst_name":"set-%d","bk_obj_id":"set"},{"bk_inst_id":%d,"bk_inst_name":"biz-%d","bk_obj_id":"biz"}]}}`,
		5000000+instance, instance, 1000000+host, host%12000, host>>16&255, host>>8&255, host&255, host%12000, host%12000, host%12000,
		host%2100, host%2100, 2+host%200, 2+host%200)
}

// residentHighest is the most memory this process has had resident since the last call, and starts it over; zero where
// the system does not say.
func residentHighest() uint64 {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0)
	for _, line := range strings.Split(string(status), "\n") {
		if text, found := strings.CutPrefix(line, "VmHWM:"); found {
			kilobytes, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "kB")), 10, 64)
			return kilobytes << 10
		}
	}
	return 0
}

func processCPU(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// What a rebuild costs on one P: its time and CPU, beside the index it replaces the heap in use, the heap a collection
// found live and the memory the process has resident at their highest, and what a Redis round trip of another goroutine
// takes meanwhile. One host in fifty has another record at the second rebuild.
func TestWhatARebuildCosts(t *testing.T) {
	hosts, _ := strconv.Atoi(os.Getenv(rebuildCostHostsEnv))
	if hosts <= 0 {
		t.Skip(rebuildCostHostsEnv + " is not set")
	}
	const prefix = "bk_monitorv3.ce"
	ctx := context.Background()
	options := &redis.Options{Addr: redistest.Start(t).Addr, ReadTimeout: time.Minute}
	client, probe := redis.NewClient(options), redis.NewClient(options)
	defer client.Close()
	defer probe.Close()
	pipe, size := client.Pipeline(), 0
	flush := func(at, of int) {
		if at%1000 == 999 || at == of-1 {
			if _, err := pipe.Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	for host := 0; host < hosts; host++ {
		record := rebuildCostRecord(host, 0)
		size += len(record)
		pipe.HSet(ctx, prefix+".cache.cmdb.host", strconv.Itoa(1000000+host), record,
			fmt.Sprintf("10.%d.%d.%d|0", host>>16&255, host>>8&255, host&255), record)
		pipe.HSet(ctx, prefix+".cache.cmdb.agent_id", fmt.Sprintf("0200000000%012d", host), strconv.Itoa(1000000+host))
		flush(host, hosts)
	}
	instances, _ := strconv.Atoi(os.Getenv(rebuildCostInstancesEnv))
	for instance := 0; instance < instances; instance++ {
		pipe.HSet(ctx, prefix+".cache.cmdb.service_instance", strconv.Itoa(5000000+instance), rebuildCostInstance(instance, hosts))
		flush(instance, instances)
	}
	if limit, _ := strconv.ParseInt(os.Getenv(rebuildCostMemoryEnv), 10, 64); limit > 0 {
		debug.SetGCPercent(300)
		debug.SetMemoryLimit(limit << 20 / 8 * 5)
	}
	client.Set(ctx, prefix+"."+hostTopoPublishedField, time.Now().Unix(), 0)
	reader, err := NewReader(client, prefix)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GOMAXPROCS(1)
	latency := func(during func()) string {
		stop, done := make(chan struct{}), make(chan struct{})
		var took []time.Duration
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				probe.Ping(ctx)
				took = append(took, time.Since(start))
				time.Sleep(5 * time.Millisecond) // fixed-wait: the interval the round trips are sampled at
			}
		}()
		during()
		close(stop)
		<-done
		sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
		at := func(p int) time.Duration { return took[(len(took)-1)*p/100].Round(10 * time.Microsecond) }
		return fmt.Sprintf("round trips %d: p50 %s p95 %s p99 %s max %s", len(took), at(50), at(95), at(99), at(100))
	}
	heap := func() uint64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	t.Logf("%d hosts, %d bytes a record, %d service instances; idle %s", hosts, size/hosts, instances, latency(func() {
		time.Sleep(2 * time.Second) // fixed-wait: the idle window the round trips are sampled over
	}))
	empty := heap()
	var held *Index
	for _, load := range []string{"first load", "rebuild", "rebuild with one host in fifty changed"} {
		if strings.HasSuffix(load, "changed") {
			for host := 0; host < hosts; host++ {
				if record := rebuildCostRecord(host, 1); host%50 == 0 {
					pipe.HSet(ctx, prefix+".cache.cmdb.host", strconv.Itoa(1000000+host), record,
						fmt.Sprintf("10.%d.%d.%d|0", host>>16&255, host>>8&255, host&255), record)
				}
				flush(host, hosts)
			}
		}
		var index *Index
		var wall, cpu time.Duration
		highest, live := uint64(0), []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		highestLive := uint64(0)
		heap()
		debug.FreeOSMemory()
		residentHighest()
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				case <-time.After(50 * time.Millisecond): // fixed-wait: the interval the heap is sampled at
					var stats runtime.MemStats
					runtime.ReadMemStats(&stats)
					metrics.Read(live)
					highest, highestLive = max(highest, stats.HeapInuse), max(highestLive, live[0].Value.Uint64())
				}
			}
		}()
		trips := latency(func() {
			start, before := time.Now(), processCPU(t)
			if index, err = reader.LoadOver(ctx, time.Now(), held); err != nil {
				t.Fatal(err)
			}
			wall, cpu = time.Since(start), processCPU(t)-before
		})
		close(stop)
		<-done
		held = index
		if held.Hosts() != hosts {
			t.Fatalf("the index holds %d hosts, want %d", held.Hosts(), hosts)
		}
		resident := residentHighest()
		t.Logf("%s: %s, CPU %s, heap highest %d MiB, live %d MiB, resident %d MiB; index %d MiB; %s", load, wall.Round(time.Millisecond),
			cpu.Round(time.Millisecond), highest>>20, highestLive>>20, resident>>20, (heap()-empty)>>20, trips)
	}
	runtime.KeepAlive(held)
}
