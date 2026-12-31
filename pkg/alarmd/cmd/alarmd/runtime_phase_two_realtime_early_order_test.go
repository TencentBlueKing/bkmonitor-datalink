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
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

type earlyOrderFixture struct {
	*realtimeSwitchFull
	group execution.QueryGroupIdentity
	first int64 // start of the first quiet period after A opened
	key   string
	link  *restartLink
}

func openEarlyOrder(t *testing.T) *earlyOrderFixture {
	t.Helper()
	var strategy map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &strategy); err != nil {
		t.Fatal(err)
	}
	triggering(1, 1)(strategy)
	document, err := json.Marshal(strategy)
	if err != nil {
		t.Fatal(err)
	}
	var link *restartLink
	full := openRealtimeSwitchFullOver(t, false, document, realtimeSwitchSeries{
		hosts: []string{realtimeHostA, realtimeHostB},
		configure: func(full *realtimeSwitchFull, cfg *config.Config) {
			link = startRestartLink(t, full.redis)
			link.configure(cfg)
		}})
	full.warmPolled(full.onlyGroup())
	group, first := full.toRealtime()
	full.hold(first)
	reader := full.reader.Load()
	full.reportOnly(realtimeHostA)
	reader.point(90, (first-40)*1000)
	full.reportOnly(realtimeHostA, realtimeHostB)
	// The first crossing wins over the later low. The low that advances the
	// watermark puts both hosts below threshold in [first, first+60).
	full.realtimeSlot(group, first, 10)
	full.alertsPerHost(first, []string{realtimeHostA})
	opening := full.eventsAt(first)
	if opening[0].EventKind != contract.TriggerEventAbnormal || opening[0].DedupeMD5 == "" {
		t.Fatal("expected an opening anomaly with an alert fingerprint")
	}
	link.take(opening)
	full.readOpenAlerts()
	return &earlyOrderFixture{full, group, first, opening[0].DedupeMD5, link}
}

// Wait for the opening and both hosts' decisions so far, including deferrals.
// Do not advance the watermark or wait past the early delivery budget.
func (f *earlyOrderFixture) cross(at int64, round int) {
	f.t.Helper()
	f.clock.Store(max(at, f.clock.Load()))
	start := time.Now()
	f.reader.Load().point(90, at*1000)
	reading := scriptReading{t: f.t, recorder: f.metrics}
	f.await("both new crossings judged or early delivery due", func() bool {
		return reading.counter("alarmd_realtime_early_points_total", nil) >= float64(1+2*round) || time.Since(start) >= 5*time.Second
	})
	f.t.Logf("checking early writes at +%d after %v", at-f.first, time.Since(start))
}

func (f *earlyOrderFixture) wantEarly(t *testing.T, host string, at int64) {
	t.Helper()
	_, early := eventsAbout(f.eventsAt(at+60), "host", host)
	if len(early) == 0 || early[0].EventKind != contract.TriggerEventAbnormal || early[0].RecordRef.SourceTime != at {
		t.Errorf("%s did not fire at +%d by the early delivery checkpoint", host, at-f.first)
	}
}

func (f *earlyOrderFixture) closeAt(end int64) {
	f.t.Helper()
	f.closeOut(end)
	f.runRealtime(f.group, end)
}

// One empty search cannot rule out a previous alert for B. Once the
// preceding period commits, B must not wait for its own period to close.
func (f *earlyOrderFixture) firstCrossing(at int64) {
	f.t.Helper()
	f.cross(at, 1)
	reading := scriptReading{t: f.t, recorder: f.metrics}
	if reading.counter("alarmd_realtime_early_points_total", nil) < 3 {
		f.t.Fatal("expected the opening and both first crossings to be judged")
	}
	writes := func() []contract.TriggerEventV1 {
		_, events := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
		return events
	}
	before := len(writes())
	f.closeAt(at)
	start := time.Now()
	f.await("B's release after the preceding period commits", func() bool {
		return len(writes()) != 0 || time.Since(start) >= 5*time.Second
	})
	if f.completed(f.group, at+60) {
		f.t.Fatal("B's own period already closed before the release check")
	}
	f.t.Run("first crossing waits only for the preceding period", func(t *testing.T) {
		if before != 0 {
			t.Errorf("B at +%d passed the uncommitted preceding period", at-f.first)
		}
		early := writes()
		if len(early) != 1 || early[0].EventKind != contract.TriggerEventAbnormal || early[0].RecordRef.SourceTime != at {
			t.Fatalf("expected one B anomaly at +%d before its own period closed, got %d writes", at-f.first, len(early))
		}
		if n := len(f.recoveriesOf(early[0].DedupeMD5)); n != 0 {
			t.Errorf("B had no previous alert, got %d recoveries", n)
		}
	})
}

func (f *earlyOrderFixture) deliveries(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	var order []string
	for _, event := range f.sink.snapshot() {
		if event.DedupeMD5 != f.key || event.RecordRef.SourceTime < f.first {
			continue
		}
		step := fmt.Sprintf("%s@%d", event.EventKind, event.RecordRef.SourceTime-f.first)
		t.Logf("A wrote %s, repeated ID = %t", step, seen[event.EventID])
		if !seen[event.EventID] {
			order = append(order, step)
			seen[event.EventID] = true
		}
	}
	return order
}

// A and B cross together while the preceding quiet period can still recover A.
// A consumer applying the first delivery of each event in arrival order must
// see that recovery before A's new crossing. B has no alert to recover.
func TestRealtimeEarlyFireDoesNotOvertakeAPreviousRecovery(t *testing.T) {
	f := openEarlyOrder(t)
	next := f.first + 60
	f.firstCrossing(next)
	f.closeAt(next + 60)
	t.Run("recovery precedes the next anomaly", func(t *testing.T) {
		if order, want := f.deliveries(t), []string{"RECOVERY@0", "ABNORMAL@60"}; !slices.Equal(order, want) {
			t.Fatalf("A's first deliveries in sink order = %v, want %v", order, want)
		}
	})
}

// The link's active search still lists A after the first recovery ACK. A
// recovery of that old alert between the next three crossings would erase
// the first one from a consumer's count. There is no fourth crossing.
func TestRealtimeStaleActiveSearchDoesNotSplitThreeCrossings(t *testing.T) {
	f := openEarlyOrder(t)
	f.closeAt(f.first + 60)
	recovered := f.recoveriesOf(f.key)
	if len(recovered) != 1 || recovered[0].RecordRef.SourceTime != f.first {
		t.Fatal("the first quiet period must send A's recovery")
	}
	hits := func() float64 {
		return counterValue(t, f.metrics, "alarmd_active_copy_pass_total", map[string]string{"outcome": "hit"})
	}
	// Another quiet period asks about A. Let the search see the old alert
	// once, then let the link catch up before the next crossing.
	before := hits()
	f.closeAt(f.first + 120)
	f.readOpenAlerts()
	t.Logf("active search hits after the recovery ACK = %v", hits()-before)
	f.link.take(recovered)

	f.firstCrossing(f.first + 180)
	for round := 2; round <= 3; round++ {
		at := f.first + 120 + int64(round)*60
		f.cross(at, round)
		// An already open fingerprint can be recovered by a late
		// sibling. Preserve all three writes before their own close.
		t.Logf("before prior commit at +%d: %d", at-f.first, len(f.eventsAt(at+60)))
		f.closeAt(at)
		f.await("both alarms before own close", func() bool { return len(f.eventsAt(at+60)) == 2 })
		f.wantEarly(t, realtimeHostB, at)
		f.wantEarly(t, realtimeHostA, at)
	}
	f.closeAt(f.first + 360)
	f.closeAt(f.first + 420)
	order := f.deliveries(t)
	want := []string{"ABNORMAL@180", "ABNORMAL@240", "ABNORMAL@300", "RECOVERY@360"}
	// A previous recovery may precede the run. None may split it.
	start := slices.IndexFunc(order, func(step string) bool { return strings.HasPrefix(step, "ABNORMAL@") })
	if start < 1 || !slices.Equal(order[start:], want) {
		t.Fatalf("A's first deliveries in sink order = %v, want the run to end with %v", order, want)
	}
}
