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
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// The two label names are distinct series. The native key uses the
// ordered values. Observe what was actually written under the opening.
func coreAlias(r *switchReader, at int64, value float64) {
	r.mu.Lock()
	r.offset++
	offset, handle, metric := r.offset, r.handle, r.metrics[0]
	ms := at * 1000
	r.maxEventMs = max(ms, r.maxEventMs)
	r.mu.Unlock()
	dims := "{\"node\":\"" + realtimeHostA + "\"}"
	handle(realtimeinput.Message{Partition: 0, Offset: offset, CreateTime: time.Unix(at, 0), Rows: []realtimeinput.Row{{Metric: &metric, Value: &value, EventTimeMs: &ms, Dimensions: &dims}}})
}

func TestCoreAlias(t *testing.T) {
	for _, regular := range []bool{false, true} {
		t.Run(map[bool]string{true: "same_slot", false: "adjacent"}[regular], func(t *testing.T) {
			f := openEarlyOrder(t)
			at := f.first + 60
			if regular {
				at = f.first
			}
			f.clock.Store(max(f.clock.Load(), at))
			coreAlias(f.reader.Load(), at, 95)
			reading := scriptReading{t: t, recorder: f.metrics}
			f.await("alias judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 2 })
			f.closeAt(f.first + 60)
			if !regular {
				f.closeAt(at + 60)
			}
			initial := f.eventsAt(f.first)[0]
			var alias bool
			for _, e := range f.sink.snapshot() {
				if e.RecordRef.SourceTime < f.first {
					continue
				}
				t.Logf("fp=%s series=%s kind=%s source=%d dims=%s id=%s", e.DedupeMD5, e.RecordRef.DimensionIdentityDigest, e.EventKind, e.RecordRef.SourceTime-f.first, e.RecordRef.Dimensions, e.EventID)
				if e.EventKind == contract.TriggerEventAbnormal && e.DedupeMD5 == f.key && e.RecordRef.DimensionIdentityDigest != initial.RecordRef.DimensionIdentityDigest {
					alias = true
				}
			}
			if !alias {
				t.Fatal("alias not established")
			}
			order := f.deliveries(t)
			if !regular && !slices.Equal(order, []string{"RECOVERY@0", "ABNORMAL@60"}) {
				t.Fatalf("order %v", order)
			}
			if regular && !slices.Equal(order, []string{"ABNORMAL@0"}) {
				t.Fatalf("same window: %v", order)
			}
		})
	}
}

// A recorded opening survives restart even with no usable timestamp in search.
func TestCoreCold(t *testing.T) {

	f := openEarlyOrder(t)
	ctx := context.Background()
	opening := f.eventsAt(f.first)[0]
	key := openepisodes.Key{TenantID: opening.TenantID, StrategyID: opening.PlanRef.StrategyID}
	store, err := openepisodes.NewStore(f.redis, f.cfg.Redis.StatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort).record.Flush(ctx)
	f.stop()
	before, err := store.Load(ctx, key)
	if err != nil || len(before.Entries) == 0 {
		t.Fatalf("setup %+v err %v", before, err)
	}
	f.takeOver(f.group)
	f.clock.Store(f.first + 61)
	f.awaitHeld()
	f.reportOnly(realtimeHostA)
	f.reader.Load().point(10, (f.first+35)*1000)

	f.reader.Load().point(95, (f.first+61)*1000)
	reading := scriptReading{t: t, recorder: f.metrics}
	f.await("new high judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 1 })
	f.closeAt(f.first + 60)
	f.readOpenAlerts()
	open, known := f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort).copy.Known(key.TenantID, key.StrategyID, f.key)
	t.Logf("listed=%d after sole low, recovery writes=%d after lookup open=%v known=%v", len(before.Entries), len(f.recoveriesOf(f.key)), open, known)
	f.closeAt(f.first + 120)
	if got := f.deliveries(t); !slices.Equal(got, []string{"RECOVERY@0", "ABNORMAL@60"}) {
		t.Fatalf("first writes %v", got)
	}
}

// In the older period the node series fired and its host alias is
// still quiet. Only node contributes to that alert for this period.
func TestCoreAliasContinuation(t *testing.T) {
	f := openEarlyOrder(t)
	p := f.first
	coreAlias(f.reader.Load(), p+45, 95)
	reading := scriptReading{t: t, recorder: f.metrics}
	f.await("first crossing acknowledged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 2 })
	if !slices.Equal(f.deliveries(t), []string{"ABNORMAL@0"}) {
		t.Fatal("first node did not fire")
	}
	f.clock.Store(p + 60)
	coreAlias(f.reader.Load(), p+60, 95)
	f.await("continuation judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 3 })
	f.closeAt(p + 60)
	f.closeAt(p + 120)
	if got := f.deliveries(t); !slices.Equal(got, []string{"ABNORMAL@0", "ABNORMAL@60"}) {
		t.Fatalf("first writes %v", got)
	}
}

// Refuse the early alias at the sink. Its ordinary write is evaluated
// beside the host low. The confirmed abnormal wins at ordinary delivery.
func TestCoreRegularAlias(t *testing.T) {
	f := openEarlyOrder(t)
	f.sink.mu.Lock()
	f.sink.refuse = func(events []contract.TriggerEventV1) error { return &retryablePhaseTwoEventError{err: errOutageSink} }
	f.sink.mu.Unlock()
	coreAlias(f.reader.Load(), f.first+45, 95)
	reading := scriptReading{t: t, recorder: f.metrics}
	f.await("early write rejected", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 2 })
	f.sink.mu.Lock()
	f.sink.refuse = nil
	f.sink.mu.Unlock()
	if len(f.eventsAt(f.first+60)) != 0 {
		t.Fatal("early write escaped")
	}
	f.closeAt(f.first + 60)
	writes := f.eventsAt(f.first + 60)
	if len(writes) != 1 || writes[0].DedupeMD5 != f.key || writes[0].EventKind != contract.TriggerEventAbnormal || writes[0].RecordRef.Dimensions["node"] == nil {
		t.Fatalf("expected the node high alone, got %v", f.deliveries(t))
	}
}

// No second set of labels is visible when the next high is judged.
// A late low of a distinct series then reaches the preceding bucket.
func TestCoreLateAlias(t *testing.T) {
	f := openEarlyOrder(t)
	p := f.first
	f.reportOnly(realtimeHostA)
	f.reader.Load().point(95, (p+45)*1000)
	reading := scriptReading{t: t, recorder: f.metrics}
	f.await("first host high", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 2 })
	if !slices.Equal(f.deliveries(t), []string{"ABNORMAL@0"}) {
		t.Fatal("first high not confirmed")
	}
	f.clock.Store(p + 60)
	f.reader.Load().point(95, (p+60)*1000)
	f.await("continuation judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 3 })
	t.Logf("before late row: %v", f.deliveries(t))
	f.clock.Store(p + 61)
	coreAlias(f.reader.Load(), p+59, 10)
	f.closeAt(p + 60)
	until := time.Now().Add(5 * time.Second)
	f.await("release within previous close budget", func() bool { return len(f.eventsAt(p+120)) > 0 || time.Now().After(until) })
	for _, e := range f.sink.snapshot() {
		if e.RecordRef.SourceTime >= p {
			t.Logf("fp=%s series=%s kind=%s at=%d dims=%s", e.DedupeMD5, e.RecordRef.DimensionIdentityDigest, e.EventKind, e.RecordRef.SourceTime-p, e.RecordRef.Dimensions)
		}
	}
	if got := f.deliveries(t); !slices.Equal(got, []string{"ABNORMAL@0", "ABNORMAL@60"}) {
		t.Fatalf("first writes %v", got)
	}
}

// A real opening must not slow sustained highs. With two lows required,
// the next burst starts 90 seconds after the close ACK. There has only
// been time for one negative search, never a stable miss.
func TestCoreTwoBurstsStartAndContinueImmediately(t *testing.T) {
	t.Run("one low", func(t *testing.T) { checkTwoBursts(t, 1) })
	t.Run("two lows", func(t *testing.T) { checkTwoBursts(t, 2) })
}

func checkTwoBursts(t *testing.T, lows int) {
	var strategy map[string]any
	must := func(e error) {
		if e != nil {
			t.Fatal(e)
		}
	}
	must(json.Unmarshal(realtimeStrategyDocument(t), &strategy))
	triggering(1, 1)(strategy)
	for _, detect := range strategy["detects"].([]any) {
		detect.(map[string]any)["recovery_config"].(map[string]any)["check_window"] = lows
	}
	document, e := json.Marshal(strategy)
	must(e)
	var link *restartLink
	hosts := []string{realtimeHostA}

	f := openRealtimeSwitchFullOver(t, false, document, realtimeSwitchSeries{hosts: hosts,
		configure: func(f *realtimeSwitchFull, cfg *config.Config) {
			link = startRestartLink(t, f.redis)
			link.configure(cfg)
		}})
	f.warmPolled(f.onlyGroup())
	g, first := f.toRealtime()
	f.hold(first)
	r := f.reader.Load()
	f.reportOnly(hosts...)
	r.point(10, (first-1)*1000)
	f.clock.Store(first + 45)
	f.runRealtime(g, first)
	r.point(10, (first+35)*1000)
	for i := int64(1); i < 6; i++ {
		t0 := first + i*60
		f.clock.Store(t0)
		r.point(10, t0*1000)
		f.clock.Store(t0 + 30)
		f.runRealtime(g, t0)
		f.readOpenAlerts()
	}
	base := first + 360
	t.Logf("HOLDER single group=%v strategy=101", g)
	read := scriptReading{t: t, recorder: f.metrics}
	count := func(label string) float64 {
		return read.counter("alarmd_realtime_early_points_total", map[string]string{"result": label})
	}

	for i := 0; i < 17+lows; i++ {
		at := base + int64(i)*60
		f.clock.Store(at)
		f.rounds()
		high := i%10 < 6
		if high {
			before := count("fired") + count("deferred_open_period")
			r.point(95, at*1000)
			f.await("judged", func() bool { return count("fired")+count("deferred_open_period") > before })
			got := f.eventsAt(at + 60)
			if len(got) != 1 || got[0].EventKind != contract.TriggerEventAbnormal {
				t.Fatalf("window %d: no immediate high", i+1)
			}
		} else {
			r.point(10, at*1000)
		}
		f.clock.Store(at + 30)
		f.runRealtime(g, at)
		if high && i%10 >= 2 {
			link.take(f.eventsAt(at + 60))
		}
		if i%10 == 6+lows {
			got := f.eventsAt(at)
			if len(got) != 1 || got[0].EventKind != contract.TriggerEventRecovery {
				t.Fatalf("window %d: expected recovery", i)
			}
			link.take(got)
			if lows == 2 {
				f.clock.Store(at + 35)
			}
		}
		f.readOpenAlerts()
	}
}

// The first search after a takeover can still see the old alert.
// A second real low must not generate a second close just for that hit.
func TestTakeoverRecoveryWhileTheLinkIsCatchingUp(t *testing.T) {
	f := openEarlyOrder(t)
	f.worker.workerPorts.OpenAlerts.(*openAlertCopyPort).record.Flush(context.Background())
	f.stop()
	f.takeOver(f.group)
	f.clock.Store(f.first + 61)
	f.awaitHeld()
	f.reportOnly(realtimeHostA)
	f.reader.Load().point(10, (f.first+35)*1000)
	f.reader.Load().point(10, (f.first+61)*1000)
	f.closeAt(f.first + 60)
	f.readOpenAlerts()
	f.link.take(f.eventsAt(f.first + 60))
	f.closeAt(f.first + 120)
	if got := f.deliveries(t); !slices.Equal(got, []string{"RECOVERY@0"}) {
		t.Fatalf("first writes %v", got)
	}
}
