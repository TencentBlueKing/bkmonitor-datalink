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
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
)

// Three distinct crossings after the previous low, with no fourth
// crossing to cover an accidentally cleared count.
func TestCoreTwenty(t *testing.T) { runCoreTwenty(t, false) }

func TestCoreHosts(t *testing.T) { runCoreTwenty(t, true) }

func runCoreTwenty(t *testing.T, hostBasic bool) {
	var document map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	triggering(1, 1)(document)
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for i := 1; i <= 20; i++ {
		hosts = append(hosts, fmt.Sprintf("192.0.2.%d", i))
	}
	var link *restartLink
	f := openRealtimeSwitchFullOver(t, false, raw, realtimeSwitchSeries{hosts: hosts, hostBasic: hostBasic, configure: func(f *realtimeSwitchFull, c *config.Config) { link = startRestartLink(t, f.redis); link.configure(c) }})
	f.warmPolled(f.onlyGroup())
	group, p := f.toRealtime()
	f.realtimeSlot(group, p, 95)
	f.alertsPerHost(p, hosts)
	link.take(f.eventsAt(p))
	f.readOpenAlerts()
	reading := scriptReading{t: t, recorder: f.metrics}
	for round := int64(1); round <= 3; round++ {
		at := p + round*60
		count := reading.counter("alarmd_realtime_early_points_total", nil)
		f.clock.Store(at)
		f.reader.Load().point(95, at*1000)
		f.await("all first crossings judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= count+20 })
		before := len(f.eventsAt(at + 60))
		f.closeOut(at)
		f.runRealtime(group, at)
		f.await("all released before own close", func() bool { return len(f.eventsAt(at+60)) >= 20 })
		t.Logf("round %d early before prior commit=%d after=%d", round, before, len(f.eventsAt(at+60)))
	}
	f.closeOut(p + 240)
	f.runRealtime(group, p+240)
	orders := map[string][]string{}
	seen := map[string]bool{}
	for _, e := range f.sink.snapshot() {
		if e.RecordRef.SourceTime < p {
			continue
		}
		t.Logf("key=%s kind=%s at=%d id=%s duplicate=%t", e.DedupeMD5, e.EventKind, e.RecordRef.SourceTime-p, e.EventID, seen[e.EventID])
		if seen[e.EventID] {
			continue
		}
		orders[e.DedupeMD5] = append(orders[e.DedupeMD5], fmt.Sprintf("%s@%d", e.EventKind, e.RecordRef.SourceTime-p))
		seen[e.EventID] = true
	}
	if len(orders) != 20 {
		t.Fatalf("got %d distinct alert keys", len(orders))
	}
	for k, order := range orders {
		if !slices.Equal(order, []string{"RECOVERY@0", "ABNORMAL@60", "ABNORMAL@120", "ABNORMAL@180"}) {
			t.Errorf("key=%s first deliveries %v", k, order)
		}
	}
}
