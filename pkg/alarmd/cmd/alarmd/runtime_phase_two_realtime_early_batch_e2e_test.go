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
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// roundTripProxy stands between a client and a server that answers each request, and counts the round trips: the
// first bytes a connection sends after its last answer are one, whatever they carry. Each is held for delay.
type roundTripProxy struct {
	address string
	trips   atomic.Int64
	delay   atomic.Int64
}

func startRoundTripProxy(t *testing.T, server string) *roundTripProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &roundTripProxy{address: listener.Addr().String()}
	var mu sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range open {
			_ = conn.Close()
		}
	})
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", server)
			if err != nil {
				_ = client.Close()
				continue
			}
			mu.Lock()
			open = append(open, client, upstream)
			mu.Unlock()
			answered := &atomic.Bool{}
			answered.Store(true)
			relay := func(to, from net.Conn, before func()) {
				defer func() { _, _ = to.Close(), from.Close() }()
				buffer := make([]byte, 64<<10)
				for {
					read, err := from.Read(buffer)
					if read > 0 {
						before()
						if _, err := to.Write(buffer[:read]); err != nil {
							return
						}
					}
					if err != nil {
						if err != io.EOF {
							return
						}
						return
					}
				}
			}
			go relay(upstream, client, func() {
				if answered.Swap(false) {
					proxy.trips.Add(1)
					time.Sleep(time.Duration(proxy.delay.Load())) // fixed-wait: the round trip under test
				}
			})
			go relay(client, upstream, func() { answered.Store(true) })
		}
	}()
	return proxy
}

// Every series of a group crossing at once is written early in round trips that do not grow with how many crossed:
// what the points share is read once for those that arrived together, their States in one read, and their events
// written in one batch. At 50 ms a round trip, the store's and the brokers' alike, a hundred are all written within
// 5 s; read and written one by one they take three reads and one write each, 20 s (016 B5 section 10).
func TestAHundredSeriesCrossingAtOnceAreWrittenEarlyInRoundTripsThatDoNotGrowWithThem(t *testing.T) {
	const crossing, trip = 100, 50 * time.Millisecond
	hosts := make([]string, crossing)
	for index := range hosts {
		hosts[index] = fmt.Sprintf("192.0.2.%d", index+1)
	}
	var proxy *roundTripProxy
	full := openRealtimeSwitchFullOver(t, false, switchStrategyDocument(t), realtimeSwitchSeries{hosts: hosts,
		configure: func(full *realtimeSwitchFull, cfg *config.Config) {
			proxy = startRoundTripProxy(t, cfg.Redis.Address)
			cfg.Redis.Address = proxy.address
			withCompatibilityOutput(cfg, proxy.address)
			spaceRoute := cfg.Redis.Connection()
			cfg.PlatformCache.SpaceRoute = &spaceRoute
		}})
	full.warmPolled(full.onlyGroup())
	group, slot := full.toRealtime()
	// One of the two crossings of five every series alerts on, so the next is written as it arrives.
	full.realtimeSlot(group, slot, 90)
	fired := func() float64 {
		return counterValue(t, full.metrics, "alarmd_realtime_early_points_total", map[string]string{"result": observability.RealtimeEarlyFired})
	}
	// cross has hosts cross in the period of the Slot at end, and returns the round trips and the time until each was
	// written early.
	cross := func(end int64, hosts ...string) (int64, time.Duration) {
		full.reportOnly(hosts...)
		before, trips, from := fired(), proxy.trips.Load(), time.Now()
		proxy.delay.Store(int64(trip))
		full.sink.delay.Store(int64(trip))
		defer func() { proxy.delay.Store(0); full.sink.delay.Store(0) }()
		full.reader.Load().point(90, (end-30)*1000)
		full.await(fmt.Sprintf("%d series written early", len(hosts)), func() bool { return fired() >= before+float64(len(hosts)) })
		return proxy.trips.Load() - trips, time.Since(from)
	}
	if early := fired(); early != 0 {
		full.diagnose()
		t.Fatalf("%v written early on one crossing of the two they alert on", early)
	}
	batches := func() float64 { return counterValue(t, full.metrics, "alarmd_realtime_early_batches_total", nil) }
	taken := batches()
	trips, took := cross(slot+60, hosts...)
	if taken = batches() - taken; taken < 1 || taken > crossing/10 {
		t.Errorf("%d series written early in %v batches, want them counted and few", crossing, taken)
	}
	full.realtimeSlot(group, slot+60, 90)
	alone, aloneTook := cross(slot+120, hosts[0])
	t.Logf("%d series: %d round trips, %v; one series: %d round trips, %v", crossing, trips, took, alone, aloneTook)
	if trips > 4*alone || trips > crossing/2 {
		t.Errorf("%d series written early in %d round trips, one in %d: want them not to grow with the series", crossing, trips, alone)
	}
	if took > 5*time.Second {
		t.Errorf("%d series written early in %v at %v a round trip, want within 5s", crossing, took, trip)
	}
	// Each series' event written, and once: its period's Slot holds the event written early and does not write it again.
	written := map[string]int{}
	for _, event := range full.eventsAt(slot + 60) {
		if event.EventKind == contract.TriggerEventAbnormal {
			written[event.EventID]++
		}
	}
	if len(written) != crossing {
		t.Fatalf("%d events of the period written, want one for each of the %d series", len(written), crossing)
	}
}
