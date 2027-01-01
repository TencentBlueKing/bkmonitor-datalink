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
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// An ordinary close of the new period would also put R before H, but a
// minute late. Observe the first H with only the preceding Slot closed.
func TestRealtimeEarlyReleaseOnPriorProgress(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   int64
	}{{"open alert", 60}, {"stale search after recovery", 180}} {
		t.Run(tc.name, func(t *testing.T) {
			f := openEarlyOrder(t)
			if tc.at == 180 {
				f.closeAt(f.first + 60)
				recovered := f.recoveriesOf(f.key)
				if len(recovered) != 1 {
					t.Fatal("expected a single recovery of the old alert")
				}
				f.closeAt(f.first + 120)
				f.readOpenAlerts()
				f.link.take(recovered)
			}

			at := f.first + tc.at
			writes := func() []contract.TriggerEventV1 {
				_, events := eventsAbout(f.eventsAt(at+60), "host", realtimeHostA)
				return events
			}
			f.cross(at, 1)
			if _, b := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB); len(b) != 0 {
				t.Fatal("one unconfirmed miss admitted B past the quiet period")
			}
			if len(writes()) != 0 {
				t.Fatal("new crossing passed the preceding recovery")
			}
			began := time.Now()
			f.closeAt(at)
			f.await("release of both first crossings before their own period closes", func() bool {
				_, b := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
				return len(writes()) != 0 && len(b) != 0
			})
			f.wantEarly(t, realtimeHostB, at)
			t.Logf("A@+%ds observed after %ds on the case clock, prior close and observation took %v in process",
				tc.at, f.clock.Load()-at, time.Since(began))
			early := writes()
			if len(early) != 1 || early[0].EventKind != contract.TriggerEventAbnormal || early[0].RecordRef.SourceTime != at {
				t.Fatalf("expected one early anomaly for A at +%ds", tc.at)
			}
			f.closeAt(at + 60)
			if all := writes(); len(all) != 2 || all[1].EventID != early[0].EventID {
				t.Fatalf("expected a closing write under the early ID, got %d writes", len(all))
			}
		})
	}
}

// Two real searches separated by more than MissMinAge found B absent.
// The strategy has finished its first backfill. A still has an alert,
// but B's first high must be delivered before A's recovery is decided.
func TestRealtimeEarlyStableMissStillFires(t *testing.T) {
	f := openEarlyOrder(t)
	p := f.first
	f.closeAt(p + 60)
	f.link.take(f.recoveriesOf(f.key))
	f.closeAt(p + 120)
	f.closeAt(p + 180)
	f.readOpenAlerts()
	f.readOpenAlerts() // the first pass backfilled, the second read it
	f.reportOnly(realtimeHostA)
	f.clock.Store(max(f.clock.Load(), p+215))
	f.reader.Load().point(90, f.clock.Load()*1000)
	f.await("A fires with no pending previous period", func() bool { return len(f.eventsAt(p+240)) > 0 })
	f.reportOnly(realtimeHostA, realtimeHostB)
	f.closeAt(p + 240)
	f.link.take(f.eventsAt(p + 240))
	at := p + 300
	before := scriptReading{t: t, recorder: f.metrics}
	count := before.counter("alarmd_realtime_early_points_total", nil)
	f.cross(at, 1)
	f.await("A and B judged together", func() bool { return before.counter("alarmd_realtime_early_points_total", nil) >= count+2 })
	f.wantEarly(t, realtimeHostB, at)
	_, b := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
	if len(b) != 1 {
		t.Fatal("expected exactly one independent B high")
	}
	port := f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort)
	if open, known := port.copy.Known(b[0].TenantID, b[0].PlanRef.StrategyID, b[0].DedupeMD5); open || !known {
		t.Fatal("expected the link's judged miss for B")
	}
	if _, a := eventsAbout(f.eventsAt(at+60), "host", realtimeHostA); len(a) != 0 {
		t.Fatal("A passed its outstanding low")
	}
	open, known := port.OpenEpisodes(b[0].TenantID, b[0].PlanRef.StrategyID)
	_, recorded := open[b[0].DedupeMD5]
	if !known || recorded || f.completed(f.group, at) {
		t.Fatalf("expected an absent B after backfill, known=%t recorded=%t preceding done=%t", known, recorded, f.completed(f.group, at))
	}
	t.Logf("B fired at +%ds before A's low was judged, episodes known=%t recorded=%t", f.clock.Load()-at, known, recorded)
	f.closeAt(at)
	f.await("A released after its quiet period", func() bool { _, a := eventsAbout(f.eventsAt(at+60), "host", realtimeHostA); return len(a) != 0 })
	f.closeAt(at + 60)
	_, all := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
	if len(all) != 2 || all[1].EventID != b[0].EventID || len(f.recoveriesOf(b[0].DedupeMD5)) != 0 {
		t.Fatal("B lost its early ID or gained an old recovery")
	}
}

// Neither quiet period has run at the time the new high arrives. The
// first can ask the link, and the second can act on the answer.
func TestRealtimeEarlyTwoQuietPeriods(t *testing.T) {
	f := openEarlyOrder(t)
	f.closeAt(f.first + 60)
	recovered := f.recoveriesOf(f.key)
	if len(recovered) != 1 {
		t.Fatal("expected the old recovery to have been acknowledged")
	}
	f.reader.Load().point(10, (f.first+130)*1000)
	at := f.first + 180
	f.cross(at, 1)
	// The first search miss for B can now be refreshed. If it were
	// released, the link could already see this very high on refresh.
	_, bEarly := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
	f.link.take(bEarly)
	hits := func() float64 {
		return counterValue(t, f.metrics, "alarmd_active_copy_pass_total", map[string]string{"outcome": "hit"})
	}
	before := hits()
	f.closeAt(f.first + 120)
	f.readOpenAlerts()
	if hits() <= before {
		t.Fatal("expected a search hit after the first quiet period")
	}
	f.link.take(recovered)
	f.closeAt(at)
	f.closeAt(at + 60)
	want := []string{"RECOVERY@0", "RECOVERY@120", "ABNORMAL@180"}
	if order := f.deliveries(t); !slices.Equal(order, want) {
		t.Errorf("A's first deliveries in sink order = %v, want %v", order, want)
	}
	if len(bEarly) > 0 {
		t.Fatalf("B passed two quiet periods, the worker then wrote %d earlier recoveries for its new high",
			len(f.recoveriesOf(bEarly[0].DedupeMD5)))
	}
}

// Two periods of confirmed crossings cannot resolve the same Level.
// They may still be open while a different host waits for a recovery.
func TestRealtimeEarlyTwoConfirmedCrossings(t *testing.T) {
	f := openEarlyOrder(t)
	f.closeAt(f.first + 60)
	f.reportOnly(realtimeHostB)
	for _, seconds := range []int64{60, 120} {
		at := f.first + seconds
		f.clock.Store(max(at, f.clock.Load()))
		f.reader.Load().point(90, max(at, f.clock.Load())*1000)
		f.await("B's early crossing", func() bool {
			_, b := eventsAbout(f.eventsAt(at+60), "host", realtimeHostB)
			return len(b) != 0
		})
		f.wantEarly(t, realtimeHostB, at)
	}
	f.reportOnly(realtimeHostA)
	f.reader.Load().point(10, (f.first+130)*1000)
	f.reportOnly(realtimeHostA, realtimeHostB)
	at := f.first + 180
	f.cross(at, 2)
	f.wantEarly(t, realtimeHostB, at)
	if _, a := eventsAbout(f.eventsAt(at+60), "host", realtimeHostA); len(a) != 0 {
		t.Fatal("A passed two unresolved quiet periods")
	}
}

// A's first quiet Slot recovered it. Another quiet Slot can ask about
// A and retry the same input after B's closing ACK is unknown.
func TestRealtimeEarlyRecoveryOnSameSlotRetry(t *testing.T) {
	f := openEarlyOrder(t)
	f.closeAt(f.first + 60)
	recovered := f.recoveriesOf(f.key)
	if len(recovered) != 1 {
		t.Fatal("expected A's first recovery")
	}
	f.reportOnly(realtimeHostB)
	f.clock.Store(max(f.clock.Load(), f.first+95))
	f.reader.Load().point(90, (f.first+95)*1000)
	f.await("B high in the quiet period of A", func() bool { return len(f.eventsAt(f.first+120)) != 0 })
	f.wantEarly(t, realtimeHostB, f.first+60)
	at := f.first + 120
	f.reportOnly(realtimeHostA, realtimeHostB)
	f.cross(at, 1)
	reading := scriptReading{t: t, recorder: f.metrics}
	f.await("both crossings judged after B's earlier high", func() bool {
		return reading.counter("alarmd_realtime_early_points_total", nil) >= 4
	})
	f.wantEarly(t, realtimeHostB, at)
	var refused atomic.Int32
	f.sink.mu.Lock()
	f.sink.refuse = func(events []contract.TriggerEventV1) error {
		for _, event := range events {
			if event.EvaluationTime == at && event.EventKind == contract.TriggerEventAbnormal && event.DedupeMD5 != f.key {
				refused.Add(1)
				return &retryablePhaseTwoEventError{err: errOutageSink}
			}
		}
		return nil
	}
	f.sink.mu.Unlock()
	hits := func() float64 {
		return counterValue(t, f.metrics, "alarmd_active_copy_pass_total", map[string]string{"outcome": "hit"})
	}
	before := hits()
	f.closeOut(at)
	f.await("B's closing ACK unknown", func() bool {
		if refused.Load() == 0 {
			f.slot()
		}
		return refused.Load() != 0
	})
	if f.completed(f.group, at) {
		t.Fatal("B's unknown ACK advanced Progress")
	}
	f.readOpenAlerts()
	if hits() <= before {
		t.Fatal("A's first judgement did not produce the expected search hit")
	}
	f.link.take(recovered)
	f.sink.mu.Lock()
	f.sink.refuse = nil
	f.sink.mu.Unlock()
	f.clock.Add(15)
	f.runRealtime(f.group, at)
	f.closeAt(at + 60)
	want := []string{"RECOVERY@0", "RECOVERY@60", "ABNORMAL@120"}
	if order := f.deliveries(t); !slices.Equal(order, want) {
		t.Fatalf("after %d refused writes, first deliveries = %v, want %v", refused.Load(), order, want)
	}
}
