// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

var mem = item{strategyID: "1002", metric: "mem_usage"}

// under is the ctx of a Slot run under lifecycle.
func under(lifecycle realtimeruntime.Lifecycle) context.Context {
	return realtimeruntime.WithLifecycle(context.Background(), lifecycle)
}

// heldOn holds group on topic for items, its reader opened, and returns the reader.
func heldOn(t *testing.T, r *rig, group execution.QueryGroupIdentity, topic string, items ...item) *reader {
	t.Helper()
	r.cmdb.learn("h1", host{})
	r.set(group, next, delay, facts(t, input(topic), nil), items...)
	r.runtime.Held(group, 1)
	r.heldOnce(group)
	return r.mustReader(topic)
}

// A Slot of a held group that freezes another Plan set holds the group again for it, there and then, from the Plan the
// Slot froze: no store is read for it. On the topic the group reads, it is held again in place - its routing replaced,
// no registering again and no catch-up, for the group has been handed every point all along - so a point of the Plan
// the Slot added is filed from then on (016 B6 section 7b).
func TestASlotFreezingAnotherPlanSetHoldsItsGroupAgainInPlace(t *testing.T) {
	r := newRig(t, 0)
	read := heldOn(t, r, "g50", "t50", cpu)
	reads := r.reads("g50")
	r.set("g50", next, delay, facts(t, input("t50"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g50")
	r.runtime.SlotFrozen(under(1), "g50", contractRef, frozen)
	testwait.Until(t, "the group held again", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 1 {
		t.Fatalf("revised counted %d times, want once", n)
	}
	if n := r.count(&r.holds, realtimeruntime.HoldHeldAgain); n != 0 {
		t.Fatalf("held again counted %d times, want none: the group was not held again without being let go of", n)
	}
	if got := r.reads("g50"); got != reads {
		t.Fatalf("frozen Plan read %d times after the Slot, want none: the Slot's own is compared", got-reads)
	}
	read.deliver(row("mem_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points of the Plan the Slot added = %v, want filed", got)
	}
	if n := read.registers.Load(); n != 0 || r.opened("t50") != 1 || len(r.catchUpsOf("t50")) != 0 {
		t.Fatalf("registered %d times, %d readers, %d catch-ups; want the group's routing replaced in place", n, r.opened("t50"),
			len(r.catchUpsOf("t50")))
	}
	if r.mustReader("t50") != read || read.closed.Load() {
		t.Fatal("the topic's reader was let go of")
	}
}

// A Slot that freezes the Plans its group is held for changes nothing: no holding, and no store read.
func TestASlotFreezingThePlansHeldChangesNothing(t *testing.T) {
	r := newRig(t, 0)
	heldOn(t, r, "g51", "t51", cpu)
	reads := r.reads("g51")
	contractRef, frozen := r.slotOf("g51")
	r.runtime.SlotFrozen(under(1), "g51", contractRef, frozen)
	// Whatever the Slot set going is done by the time the runtime has closed.
	if err := r.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if got := r.snapshot(&r.holds); !reflect.DeepEqual(got, []string{realtimeruntime.HoldHeld}) {
		t.Fatalf("holds = %v, want only the first", got)
	}
	if got := r.reads("g51"); got != reads {
		t.Fatalf("frozen Plan read %d times after the Slot, want none", got-reads)
	}
}

// A Slot whose Plan is of another revision - its conditions changed - or of another target holds the group again. The
// target is not in the bucket revision, but the point stream judges a static one, and a point of a target added would
// be turned away until the group is held for it.
func TestASlotFreezingAnotherRevisionOrTargetHoldsItsGroupAgain(t *testing.T) {
	conditioned := cpu
	conditioned.conditions = [][]contract.RealtimeConditionV2{{{Key: "module", Method: contract.RealtimeConditionEq, Values: []string{"db"}}}}
	targeted := cpu
	targeted.scope = &contract.TargetScopeV2{Groups: []contract.TargetScopeGroupV2{{Conditions: []contract.TargetScopeConditionV2{
		{Field: contract.TargetScopeTopoNode, Method: contract.TargetScopeInclude, Keys: []string{"set|1"}}}}}}
	for name, changed := range map[string]item{"conditions": conditioned, "target": targeted} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 0)
			heldOn(t, r, "g52", "t52", cpu)
			r.set("g52", next, delay, facts(t, input("t52"), nil), changed)
			contractRef, frozen := r.slotOf("g52")
			r.runtime.SlotFrozen(under(1), "g52", contractRef, frozen)
			testwait.Until(t, "the group held again", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
			if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 1 {
				t.Fatalf("revised counted %d times, want once", n)
			}
		})
	}
}

// A holding no Slot compares with - its group running none - is compared by the runtime once a minute has gone with
// none compared: it reads the Plan the group's next Slot would freeze, then and not before. A Slot's compare counts
// as one, so a group whose Slots run reads nothing more (016 B6 section 7b).
func TestAHoldingNoSlotComparesWithinAMinuteIsComparedByTheRuntime(t *testing.T) {
	r := newRig(t, 0)
	heldOn(t, r, "g53", "t53", cpu)
	reads := r.reads("g53")
	r.runtime.Recheck(context.Background())
	if got := r.reads("g53"); got != reads {
		t.Fatalf("frozen Plan read %d times just after the group was held, want none", got-reads)
	}
	r.advance(50 * time.Second)
	contractRef, frozen := r.slotOf("g53")
	r.runtime.SlotFrozen(under(1), "g53", contractRef, frozen)
	r.advance(20 * time.Second)
	r.runtime.Recheck(context.Background())
	if got := r.reads("g53"); got != reads {
		t.Fatalf("frozen Plan read %d times 20s after a Slot compared, want none", got-reads)
	}
	r.set("g53", next, delay, facts(t, input("t53"), nil), cpu, mem)
	r.advance(41 * time.Second)
	r.runtime.Recheck(context.Background())
	if got := r.reads("g53"); got != reads+1 {
		t.Fatalf("frozen Plan read %d times a minute after a Slot compared, want once", got-reads)
	}
	testwait.Until(t, "the group held again", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 1 {
		t.Fatalf("revised counted %d times, want once", n)
	}
	r.runtime.Recheck(context.Background())
	if got := r.reads("g53"); got != reads+1 {
		t.Fatalf("frozen Plan read %d times, want none more: the group was compared just now", got-reads)
	}
}

// A group whose input is on a cluster the worker is not configured with is refused at once - no reader opened, no
// retry, nothing held - and why is said: the line names the cluster, and the period source reads its Slots by the
// refusal's detail. Released lets go of the refusal.
func TestAGroupOnAClusterNotConfiguredIsRefusedAndSaysSo(t *testing.T) {
	r := newRig(t, 0)
	r.unconfigured["elsewhere"] = true
	r.set("g54", next, delay, facts(t, inputOn("elsewhere", "t54"), nil), cpu)
	r.runtime.Held("g54", 1)
	testwait.Until(t, "the holding refused", func() bool { return r.count(&r.holds, realtimeruntime.HoldRefused) == 1 })
	if detail, refused := r.runtime.Refusal("g54"); !refused || detail != realtimeperiod.RealtimeClusterUnconfiguredDetail {
		t.Fatalf("Refusal = %q %v, want %q", detail, refused, realtimeperiod.RealtimeClusterUnconfiguredDetail)
	}
	r.mu.Lock()
	lines := append([]realtimeruntime.Refused(nil), r.refused...)
	r.mu.Unlock()
	if len(lines) != 1 || lines[0].Detail != realtimeperiod.RealtimeClusterUnconfiguredDetail ||
		!errors.Is(lines[0].Err, realtimeruntime.ErrClusterUnconfigured) || !strings.Contains(lines[0].Err.Error(), "elsewhere") {
		t.Fatalf("refused lines = %+v, want one naming the cluster not configured", lines)
	}
	if r.opened("t54") != 0 || len(r.snapshot(&r.holds)) != 1 {
		t.Fatalf("readers opened %d, holds %v; want none opened and no retry", r.opened("t54"), r.snapshot(&r.holds))
	}
	reads := r.reads("g54")
	r.runtime.Recheck(context.Background())
	if got := r.reads("g54"); got != reads {
		t.Fatalf("frozen Plan read %d times just after the group was refused, want none", got-reads)
	}
	if _, held := r.buckets.Take("g54", start); held {
		t.Fatal("the group refused has its buckets held")
	}
	r.runtime.Released("g54", 1)
	if _, refused := r.runtime.Refusal("g54"); refused {
		t.Fatal("the group let go of is still refused")
	}
}

// A group whose holding was refused is held again once a Slot of it freezes other Plans than it was refused for - its
// channel moved to a cluster the worker is configured with - and a Slot freezing the same is let be.
func TestARefusedGroupIsHeldAgainForPlansItWasNotRefusedFor(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.unconfigured["elsewhere"] = true
	r.set("g55", next, delay, facts(t, inputOn("elsewhere", "t55"), nil), cpu)
	r.runtime.Held("g55", 1)
	testwait.Until(t, "the holding refused", func() bool { return r.count(&r.holds, realtimeruntime.HoldRefused) == 1 })
	contractRef, frozen := r.slotOf("g55")
	r.runtime.SlotFrozen(under(1), "g55", contractRef, frozen)
	r.set("g55", next, delay, facts(t, input("t55"), nil), cpu)
	contractRef, frozen = r.slotOf("g55")
	r.runtime.SlotFrozen(under(1), "g55", contractRef, frozen)
	r.heldOnce("g55")
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 1 {
		t.Fatalf("revised counted %d times, want once: the Slot freezing what was refused is let be", n)
	}
	if _, refused := r.runtime.Refusal("g55"); refused {
		t.Fatal("the group held is still refused")
	}
}

// A group held again whose new holding is refused lets go of what it held: its topic, its buckets and its periods, so
// its Slots read the refusal rather than a period whose points stopped being filed, handed over whole (016 B6 section
// 2, the gap of a holding again not held).
func TestAGroupHeldAgainAndRefusedLetsGoOfWhatItHeld(t *testing.T) {
	r := newRig(t, 0)
	read := heldOn(t, r, "g56", "t56", cpu)
	r.unconfigured["elsewhere"] = true
	r.set("g56", next, delay, facts(t, inputOn("elsewhere", "t56"), nil), cpu)
	contractRef, frozen := r.slotOf("g56")
	r.runtime.SlotFrozen(under(1), "g56", contractRef, frozen)
	testwait.Until(t, "the holding again refused", func() bool { return r.count(&r.holds, realtimeruntime.HoldRefused) == 1 })
	if _, held := r.buckets.Take("g56", start); held {
		t.Fatal("the buckets of the group refused are still held")
	}
	r.periods.mu.Lock()
	released := append([]execution.QueryGroupIdentity(nil), r.periods.released...)
	r.periods.mu.Unlock()
	if !reflect.DeepEqual(released, []execution.QueryGroupIdentity{"g56"}) {
		t.Fatalf("periods let go of = %v, want the group's", released)
	}
	if detail, refused := r.runtime.Refusal("g56"); !refused || detail != realtimeperiod.RealtimeClusterUnconfiguredDetail {
		t.Fatalf("Refusal = %q %v, want the cluster's", detail, refused)
	}
	testwait.Until(t, "the topic no group reads closed", read.closed.Load)
}

// A group whose catch-up is still reading is not held again in place - its catch-up routes by the Plans it was
// registered with - until the catch-up is done: the Slot after then holds it again, and the coverage gap the catch-up
// left it is still carried (016 B6 section 7b).
func TestAGroupStillCatchingUpIsHeldAgainOnceCaughtUp(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g57a", "g57b", "t57", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	r.set("g57b", next, delay, facts(t, input("t57"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g57b")
	r.runtime.SlotFrozen(under(1), "g57b", contractRef, frozen)
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 0 {
		t.Fatalf("revised counted %d times while the catch-up reads, want none", n)
	}
	gap := realtimeinput.CoverageGap{Partition: 0, From: time.Unix(start-120, 0), To: time.Unix(start-100, 0)}
	caught.reads(map[int32]realtimeinput.PartitionProgress{0: {Ready: true, Gap: &gap}})
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	r.runtime.SlotFrozen(under(1), "g57b", contractRef, frozen)
	testwait.Until(t, "the group held again", func() bool {
		return r.count(&r.holds, realtimeruntime.HoldRevised) == 1 &&
			r.count(&r.holds, realtimeruntime.HoldHeld) == 3
	})
	progress, known := r.runtime.Progress("g57b", "inner", "t57")
	if !known || !reflect.DeepEqual(progress[0].Carried, []realtimeinput.CoverageGap{gap}) {
		t.Fatalf("progress after held again = %+v %v, want the catch-up's gap still carried", progress, known)
	}
	r.deliver("t57", row("mem_usage", 10, start+55, labels("h1")))
	if got := r.count(&r.points, "accepted"); got != 1 {
		t.Fatalf("points of the Plan added = %v, want filed for the group held again", r.snapshot(&r.points))
	}
}

// Refresh refreshes each topic's shared reader once, and counts each by how it went: a reader whose cluster's metadata
// could not be read is counted failed, the others ok.
func TestRefreshRefreshesEachTopicsReaderAndCountsHowItWent(t *testing.T) {
	r := newRig(t, 0)
	good := heldOn(t, r, "g58", "t58", cpu)
	bad := heldOn(t, r, "g59", "t59", cpu)
	bad.mu.Lock()
	bad.refreshErr = errors.New("fixture: metadata unread")
	bad.mu.Unlock()
	r.runtime.Refresh()
	if good.refreshed() != 1 || bad.refreshed() != 1 {
		t.Fatalf("refreshed %d and %d times, want each once", good.refreshed(), bad.refreshed())
	}
	got := r.snapshot(&r.refreshes)
	sort.Strings(got)
	if want := []string{realtimeruntime.RefreshFailed, realtimeruntime.RefreshOK}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refreshes = %v, want %v", got, want)
	}
}

// Run refreshes the readers and compares the holdings no Slot compared on their intervals, until its context is done.
func TestRunRefreshesAndComparesOnItsIntervals(t *testing.T) {
	r := newRig(t, 0, func(config *realtimeruntime.Config) {
		config.RefreshInterval, config.RecheckInterval = 5*time.Millisecond, 5*time.Millisecond
	})
	read := heldOn(t, r, "g60", "t60", cpu)
	reads := r.reads("g60")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.runtime.Run(ctx)
		close(done)
	}()
	testwait.Until(t, "the reader refreshed twice", func() bool { return read.refreshed() >= 2 })
	r.advance(time.Second)
	testwait.Until(t, "the holding compared", func() bool { return r.reads("g60") > reads })
	cancel()
	testwait.Until(t, "Run returned", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}

// A group being held again in place is not held again a second time, by a Slot or by the runtime, until that holding
// comes to something; let go of meanwhile, it holds nothing - on a topic another group reads on.
func TestAGroupBeingHeldAgainIsNotHeldAgainTwice(t *testing.T) {
	r := newRig(t, time.Hour)
	heldOn(t, r, "g61b", "t61", cpu)
	heldOn(t, r, "g61", "t61", cpu)
	testwait.Until(t, "the catch-up of the group after opened", func() bool { return len(r.catchUpsOf("t61")) == 1 })
	r.catchUpsOf("t61")[0].finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	r.cmdb.mu.Lock()
	r.cmdb.blocked = true
	r.cmdb.mu.Unlock()
	primes := r.cmdb.primes.Load()
	r.set("g61", next, delay, facts(t, input("t61"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g61")
	r.runtime.SlotFrozen(under(1), "g61", contractRef, frozen)
	testwait.Until(t, "the holding again priming", func() bool { return r.cmdb.primes.Load() > primes })
	r.runtime.SlotFrozen(under(1), "g61", contractRef, frozen)
	reads := r.reads("g61")
	r.advance(2 * time.Minute)
	r.runtime.Recheck(context.Background())
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 1 || r.reads("g61") != reads {
		t.Fatalf("revised counted %d times, frozen Plan read %d times more; want once, and none", n, r.reads("g61")-reads)
	}
	r.runtime.Released("g61", 1)
	testwait.Until(t, "the holding again let go of", func() bool { return r.count(&r.holds, realtimeruntime.HoldSuperseded) == 1 })
	if _, held := r.buckets.Take("g61", start); held {
		t.Fatal("the group let go of while held again has its buckets held")
	}
}

// A Slot of a Runner the group is no longer held under - one still running as its lease was lost and the replica took
// the group again - is not compared: its Plan, frozen before, would hold the group back again for it, and the Slot of
// the lifecycle after for its own, each time reading the open periods plan_changed. A Slot carrying no lifecycle is
// not compared either; one of the lifecycle the group is held under is (016 B6 section 7b).
func TestASlotOfAnotherLifecycleIsNotCompared(t *testing.T) {
	r := newRig(t, 0)
	heldOn(t, r, "g62", "t62", cpu)
	r.runtime.Released("g62", 1)
	r.runtime.Held("g62", 2)
	testwait.Until(t, "held under the lifecycle after", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	r.set("g62", next, delay, facts(t, input("t62"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g62")
	r.runtime.SlotFrozen(under(1), "g62", contractRef, frozen)
	r.runtime.SlotFrozen(context.Background(), "g62", contractRef, frozen)
	// Whatever the Slots set going is done by the time the runtime has closed.
	if err := r.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if n, held := r.count(&r.holds, realtimeruntime.HoldRevised), r.count(&r.holds, realtimeruntime.HoldHeld); n != 0 || held != 2 {
		t.Fatalf("revised counted %d times, held %d, for Slots of another lifecycle and of none; want none, and the two", n, held)
	}
}

// A Slot of the lifecycle the group is held under is compared, and holds it again.
func TestASlotOfItsOwnLifecycleIsCompared(t *testing.T) {
	r := newRig(t, 0)
	heldOn(t, r, "g63", "t63", cpu)
	r.runtime.Released("g63", 1)
	r.runtime.Held("g63", 2)
	testwait.Until(t, "held under the lifecycle after", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	r.set("g63", next, delay, facts(t, input("t63"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g63")
	r.runtime.SlotFrozen(under(2), "g63", contractRef, frozen)
	testwait.Until(t, "held again for the Slot of its lifecycle", func() bool {
		return r.count(&r.holds, realtimeruntime.HoldRevised) == 1 && r.count(&r.holds, realtimeruntime.HoldHeld) == 3
	})
}

// A Slot carrying no lifecycle is compared with no holding, whatever lifecycle its group is held under - the zero one
// too.
func TestASlotCarryingNoLifecycleIsComparedWithNone(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g64", next, delay, facts(t, input("t64"), nil), cpu)
	r.runtime.Held("g64", 0)
	r.heldOnce("g64")
	r.set("g64", next, delay, facts(t, input("t64"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g64")
	r.runtime.SlotFrozen(context.Background(), "g64", contractRef, frozen)
	if err := r.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if n := r.count(&r.holds, realtimeruntime.HoldRevised); n != 0 {
		t.Fatalf("revised counted %d times for a Slot carrying no lifecycle, want none", n)
	}
}

// The runtime's census counts its holdings as each stands (016 B8 section 5): a group held, one whose Slot reads no
// realtime input, one refused - by its detail - and one not held yet by the step it is tried again at.
func TestTheRuntimesCensusCountsItsHoldingsAsEachStands(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.unconfigured["elsewhere"] = true
	r.set("g1", next, delay, facts(t, input("t1"), nil), cpu)
	r.runtime.Held("g1", 1)
	r.heldOnce("g1")
	polled := facts(t, input("t6"), nil)
	polled.Provider, polled.Realtime = execution.ProviderUQ, nil
	r.set("g6", next, delay, polled, cpu)
	r.runtime.Held("g6", 1)
	r.set("g54", next, delay, facts(t, inputOn("elsewhere", "t54"), nil), cpu)
	r.runtime.Held("g54", 1)
	testwait.Until(t, "the two holdings settled", func() bool {
		return r.count(&r.holds, realtimeruntime.HoldNotRealtime) == 1 && r.count(&r.holds, realtimeruntime.HoldRefused) == 1
	})
	r.mu.Lock()
	r.unread["g2"], r.waitBlocked = 1, true
	r.mu.Unlock()
	r.set("g2", next, delay, facts(t, input("t2"), nil), cpu)
	r.runtime.Held("g2", 1)
	testwait.Until(t, "g2 tried again at its Progress", func() bool {
		return r.runtime.Census().Waiting[realtimeruntime.StepProgress] == 1
	})
	census := r.runtime.Census()
	want := realtimeruntime.Census{Held: 1, NotRealtime: 1, Waiting: map[string]int{realtimeruntime.StepProgress: 1},
		Refused: map[execution.QueryGroupIdentity]string{"g54": realtimeperiod.RealtimeClusterUnconfiguredDetail}}
	if !reflect.DeepEqual(census, want) {
		t.Fatalf("census %+v, want %+v", census, want)
	}
}
