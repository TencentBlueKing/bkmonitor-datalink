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
	"errors"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// next is the fixture groups' Progress: their next Slot, delay is how far behind it its period is read - the period
// [next-delay-60, next-delay) - and start is that period's start, worked out here rather than asked of the code.
const (
	next  = execution.EvaluationTime(base + 600)
	delay = 60
	start = base + 600 - delay - 60
)

var cpu = item{strategyID: "1001", metric: "cpu_usage"}

func labels(host string) map[string]string { return map[string]string{"host": host} }

// A group taken over is held from the period its Progress' next Slot reads - which begins its delay and a period
// before that Slot's evaluation time, not at it - so the replay its topic is placed for reads that period's points
// again and they are filed, while a point of a period before it, committed before the takeover, is skipped (016 B6
// section 2, cell 1). Its topic is placed the lateness before that period.
func TestATakenOverGroupIsHeldFromThePeriodItsNextSlotReads(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g1", next, delay, facts(t, input("t1"), nil), cpu)
	r.runtime.Held("g1", 1)
	line := r.heldOnce("g1")
	if want := (realtimeruntime.HeldLine{QueryGroup: "g1", Cluster: "inner", Topic: "t1", Plans: 1,
		UncommittedFrom: time.Unix(start, 0)}); line != want {
		t.Fatalf("held line = %+v, want %+v", line, want)
	}
	read := r.readerOf("t1")
	if read == nil || read.cluster != "inner" {
		t.Fatalf("reader opened = %+v, want one of the group's topic on its cluster", read)
	}
	if got, want := read.from(), time.Unix(start, 0).Add(-realtimeperiod.Lateness); !got.Equal(want) {
		t.Fatalf("topic placed from %v, want the lateness before the period, %v", got, want)
	}
	read.deliver(row("cpu_usage", 10, start+10, labels("h1")), row("cpu_usage", 10, start-50, labels("h1")))
	if got, want := r.snapshot(&r.points), []string{"accepted", "replay_skipped"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want the period's point filed and the one before it skipped, %v", got, want)
	}
	if got := r.snapshot(&r.holds); !reflect.DeepEqual(got, []string{realtimeruntime.HoldHeld}) {
		t.Fatalf("holds = %v, want one held", got)
	}
}

// Each point a group's topic hands it carries the Kafka timestamp of its message into its period (016 B8 section 4):
// of two messages written at 30 s and 20 s into it, the period says the later, and a message whose timestamp is not
// known changes nothing.
func TestAPointCarriesItsMessagesTimestampIntoItsPeriod(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.cmdb.learn("h2", host{})
	r.set("g1", next, delay, facts(t, input("t1"), nil), cpu)
	r.runtime.Held("g1", 1)
	r.heldOnce("g1")
	read := r.readerOf("t1")
	read.deliverCreated(time.Unix(start+30, 0), row("cpu_usage", 10, start+10, labels("h1")))
	read.deliverCreated(time.Unix(start+20, 0), row("cpu_usage", 10, start+15, labels("h2")))
	read.deliver(row("cpu_usage", 10, start+40, labels("h1")))
	input, held := r.buckets.Take("g1", start)
	if !held || input.LatestCreateTimeMs != (start+30)*1000 {
		t.Fatalf("the period (held %v) says %d, want the later message's timestamp, %d", held, input.LatestCreateTimeMs, (start+30)*1000)
	}
}

// A row an hour ahead of its message, which says nothing of how far its partition is read, is a point of the period its
// event time falls in all the same: filed there, for that period's Slot to judge.
func TestARowAheadOfItsMessageIsFiledInItsOwnPeriod(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g1", next, delay, facts(t, input("t1"), nil), cpu)
	r.runtime.Held("g1", 1)
	r.heldOnce("g1")
	r.readerOf("t1").deliverCreated(time.Unix(start+20, 0), row("cpu_usage", 10, start+10, labels("h1")),
		row("cpu_usage", 95, start+3600+10, labels("h1")))
	if got, want := r.snapshot(&r.points), []string{"accepted", "accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want both filed, %v", got, want)
	}
	input, held := r.buckets.Take("g1", start+3600)
	if records := input.Records[planOf("1001")]; !held || len(records) != 1 || records[0].Point.Value != 95 {
		t.Fatalf("the period an hour on (held %v) reads %+v, want the one point ahead", held, records)
	}
}

// A group whose Progress, or then the Plan its next Slot would freeze, cannot be read is not held yet: each try counted
// by the step it waits at, a line saying where it is stuck at the first, second, fourth and eighth try of a step, each
// from when that step was first tried; it is held once both are read (cell 9).
func TestAGroupNotHeldYetSaysWhereItWaits(t *testing.T) {
	r := newRig(t, 0)
	r.unread["g2"], r.unfrozen["g2"] = 8, 2
	r.set("g2", next, delay, facts(t, input("t2"), nil), cpu)
	r.runtime.Held("g2", 1)
	r.heldOnce("g2")
	want := []string{}
	for range 8 {
		want = append(want, realtimeruntime.HoldProgressUnread)
	}
	want = append(want, realtimeruntime.HoldPlansUnread, realtimeruntime.HoldPlansUnread, realtimeruntime.HoldHeld)
	if got := r.snapshot(&r.holds); !reflect.DeepEqual(got, want) {
		t.Fatalf("holds = %v, want %v", got, want)
	}
	// Each line with what refused its try, as the fixture's reads fail.
	progress, plans := errors.New("fixture: Progress unread"), errors.New("fixture: Plans unread")
	wantWaiting := []realtimeruntime.Waiting{
		{QueryGroup: "g2", Step: realtimeruntime.StepProgress, Attempts: 1, Since: now, Err: progress},
		{QueryGroup: "g2", Step: realtimeruntime.StepProgress, Attempts: 2, Since: now, Err: progress},
		{QueryGroup: "g2", Step: realtimeruntime.StepProgress, Attempts: 4, Since: now, Err: progress},
		{QueryGroup: "g2", Step: realtimeruntime.StepProgress, Attempts: 8, Since: now, Err: progress},
		{QueryGroup: "g2", Step: realtimeruntime.StepPlans, Attempts: 1, Since: now, Err: plans},
		{QueryGroup: "g2", Step: realtimeruntime.StepPlans, Attempts: 2, Since: now, Err: plans},
	}
	r.mu.Lock()
	waiting, attempts := append([]realtimeruntime.Waiting(nil), r.waiting...), append([]int(nil), r.attempts...)
	r.mu.Unlock()
	if !reflect.DeepEqual(waiting, wantWaiting) {
		t.Fatalf("waiting lines = %+v, want %+v", waiting, wantWaiting)
	}
	if want := []int{1, 2, 3, 4, 5, 6, 7, 8, 1, 2}; !reflect.DeepEqual(attempts, want) {
		t.Fatalf("waits by attempt = %v, want each step counted from one, %v", attempts, want)
	}
}

// A group let go of while it waits is not held when what it waited for can be read after: its retry is cancelled, it
// is counted superseded beside released, no reader is opened for it, its buckets hold nothing, and its periods are let
// go of (cell 10).
func TestAGroupLetGoOfBeforeItIsHeldHoldsNothing(t *testing.T) {
	r := newRig(t, 0)
	r.unread["g3"], r.waitBlocked = 1, true
	r.set("g3", next, delay, facts(t, input("t3"), nil), cpu)
	r.runtime.Held("g3", 1)
	testwait.Until(t, "the group's Progress tried", func() bool { return r.count(&r.holds, realtimeruntime.HoldProgressUnread) == 1 })
	r.runtime.Released("g3", 1)
	testwait.Until(t, "the holding superseded", func() bool { return r.count(&r.holds, realtimeruntime.HoldSuperseded) == 1 })
	got := r.snapshot(&r.holds)
	sort.Strings(got)
	if want := []string{realtimeruntime.HoldProgressUnread, realtimeruntime.HoldReleased, realtimeruntime.HoldSuperseded}; !reflect.DeepEqual(got, want) {
		t.Fatalf("holds = %v, want %v", got, want)
	}
	if r.opened("t3") != 0 {
		t.Fatal("a reader was opened for a group let go of before it was held")
	}
	if result := r.buckets.Add("g3", []execution.PlanIdentity{planOf("1001")}, point("cpu_usage", 10, start+10, labels("h1"))); result != realtimeperiod.AddNotHeld {
		t.Fatalf("a point of the group let go of = %s, want not_held", result)
	}
	r.periods.mu.Lock()
	released := append([]execution.QueryGroupIdentity(nil), r.periods.released...)
	r.periods.mu.Unlock()
	if !reflect.DeepEqual(released, []execution.QueryGroupIdentity{"g3"}) {
		t.Fatalf("periods let go of = %v, want the group's", released)
	}
}

// A group let go of while the Plan of its next Slot is read is not held when the read comes back: its Hold finds it
// let go of, so its buckets hold nothing and no reader is opened for it - what would otherwise hold a group the
// worker no longer owns, its buckets filling and its reader never closed.
func TestAGroupLetGoOfWhileItsPlanIsReadIsNotHeld(t *testing.T) {
	r := newRig(t, 0)
	gate, opened := make(chan struct{}), sync.Once{}
	open := func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(open)
	r.gates["g14"] = gate
	r.set("g14", next, delay, facts(t, input("t14"), nil), cpu)
	r.runtime.Held("g14", 1)
	testwait.Until(t, "the group's Plan being read", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reading["g14"] })
	r.runtime.Released("g14", 1)
	open()
	testwait.Until(t, "the holding superseded", func() bool { return r.count(&r.holds, realtimeruntime.HoldSuperseded) == 1 })
	if n := r.count(&r.holds, realtimeruntime.HoldHeld); n != 0 || r.opened("t14") != 0 {
		t.Fatalf("held %d times, readers opened %d, want neither", n, r.opened("t14"))
	}
	if result := r.buckets.Add("g14", []execution.PlanIdentity{planOf("1001")}, point("cpu_usage", 10, start+10, labels("h1"))); result != realtimeperiod.AddNotHeld {
		t.Fatalf("a point of the group let go of = %s, want not_held", result)
	}
}

// A group held again without being let go of keeps being handed its topic's points by the holding before until the
// holding after is held - reading its Plan, priming, registering take seconds, and a point dropped then is a series
// short in a period handed over whole - and the one after then takes its place, each message filed once. That the group
// was held again at all is counted, for the worker lets go of a group before holding it again (016 B6).
func TestAGroupHeldAgainKeepsItsPointsUntilTheHoldingAfterIsHeld(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g17", next, delay, facts(t, input("t17"), nil), cpu)
	r.runtime.Held("g17", 1)
	r.heldOnce("g17")
	gate, opened := make(chan struct{}), sync.Once{}
	open := func() { opened.Do(func() { close(gate) }) }
	// Before the runtime's Close: a case that fails holding the gate shut would leave the holding after waiting on it.
	t.Cleanup(open)
	r.mu.Lock()
	r.gates["g17"], r.reading["g17"] = gate, false
	r.mu.Unlock()
	r.runtime.Held("g17", 2)
	testwait.Until(t, "the holding after reading its Plan", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reading["g17"] })
	r.deliver("t17", row("cpu_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points while the holding after is not held = %v, want the point filed by the holding before", got)
	}
	open()
	testwait.Until(t, "the holding after held", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	r.deliver("t17", row("cpu_usage", 10, start+20, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted"}) {
		t.Fatalf("points = %v, want each message filed once", got)
	}
	if n := r.count(&r.holds, realtimeruntime.HoldHeldAgain); n != 1 {
		t.Fatalf("held again counted %d times, want once", n)
	}
}

// A group held again and again before a holding is held keeps its place on its topic down the line: a holding in the
// middle, let go of as the one after it came, leaves the place to that one rather than take it away, so the group's
// points are filed until the last is held.
func TestAGroupHeldAgainAndAgainKeepsItsPlaceDownTheLine(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g21", next, delay, facts(t, input("t21"), nil), cpu)
	r.runtime.Held("g21", 1)
	r.heldOnce("g21")
	gate, opened := make(chan struct{}), sync.Once{}
	open := func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(open)
	r.mu.Lock()
	r.gates["g21"], r.reading["g21"] = gate, false
	r.mu.Unlock()
	r.runtime.Held("g21", 2)
	testwait.Until(t, "the holding in the middle reading its Plan", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reading["g21"] })
	r.runtime.Held("g21", 3)
	testwait.Until(t, "the holding in the middle let go of", func() bool { return r.count(&r.holds, realtimeruntime.HoldSuperseded) == 1 })
	r.deliver("t21", row("cpu_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points while the last holding is not held = %v, want the point filed", got)
	}
	open()
	testwait.Until(t, "the last holding held", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	r.deliver("t21", row("cpu_usage", 10, start+20, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted"}) {
		t.Fatalf("points = %v, want each message filed once", got)
	}
}

// A group held again on a topic another group reads too keeps being handed its points meanwhile: the reader is not
// closed - the other group reads on - so the holding after, registering with it, is handed messages only from where
// each partition stands, and a point dropped before that is a series short in a period handed over whole, read as
// no data (016 B6).
func TestAGroupHeldAgainOnATopicAnotherReadsKeepsItsPointsMeanwhile(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g18a", next, delay, facts(t, input("t18"), nil), cpu)
	r.set("g18b", next, delay, facts(t, input("t18"), nil), cpu)
	r.runtime.Held("g18a", 1)
	r.heldOnce("g18a")
	r.runtime.Held("g18b", 1)
	r.heldOnce("g18b")
	gate, opened := make(chan struct{}), sync.Once{}
	open := func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(open)
	r.mu.Lock()
	r.gates["g18b"], r.reading["g18b"] = gate, false
	r.mu.Unlock()
	r.runtime.Held("g18b", 2)
	testwait.Until(t, "the holding after reading its Plan", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reading["g18b"] })
	r.deliver("t18", row("cpu_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted"}) {
		t.Fatalf("points while the holding after is not held = %v, want the point filed for both groups", got)
	}
	open()
	testwait.Until(t, "the holding after held", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 3 })
	if n := r.opened("t18"); n != 1 {
		t.Fatalf("readers opened %d, want the one the other group reads", n)
	}
}

// A group held again whose input moved to another topic takes its place on the topic it reads now and lets go of the
// one before: the topic no group reads any more is closed, and no point of it is filed for the group.
func TestAGroupHeldAgainOnAnotherTopicLetsGoOfTheOneBefore(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g19", next, delay, facts(t, input("t19a"), nil), cpu)
	r.runtime.Held("g19", 1)
	r.heldOnce("g19")
	before := r.mustReader("t19a")
	r.set("g19", next, delay, facts(t, input("t19b"), nil), cpu)
	r.runtime.Held("g19", 2)
	testwait.Until(t, "the holding after held", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	testwait.Until(t, "the topic before closed", before.closed.Load)
	before.deliver(row("cpu_usage", 10, start+10, labels("h1")))
	r.deliver("t19b", row("cpu_usage", 10, start+20, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points = %v, want only the topic it reads now filed", got)
	}
}

// A group held again without being let go of is no longer handed its topic's points by the holding before: held
// again as a group whose Slot reads no realtime input, nothing of it is filed, and the reader no group reads is
// closed.
func TestAGroupHeldAgainIsNoLongerHandedPointsByTheHoldingBefore(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g15", next, delay, facts(t, input("t15"), nil), cpu)
	r.runtime.Held("g15", 1)
	r.heldOnce("g15")
	read := r.mustReader("t15")
	polled := facts(t, input("t15"), nil)
	polled.Provider, polled.Realtime = execution.ProviderUQ, nil
	r.set("g15", next, delay, polled, cpu)
	r.runtime.Held("g15", 2)
	testwait.Until(t, "the holding after come to an end", func() bool { return r.count(&r.holds, realtimeruntime.HoldNotRealtime) == 1 })
	read.deliver(row("cpu_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); len(got) != 0 {
		t.Fatalf("points after the group was held again = %v, want none", got)
	}
	testwait.Until(t, "the reader no group reads closed", read.closed.Load)
}

// A Released of a lifecycle the group was held under before lets go of nothing of the holding after it: its buckets
// still file the group's points, its periods are not let go of, and only the Released of its own lifecycle lets go.
func TestAReleasedOfAnEarlierLifecycleLetsGoOfNothingAfterIt(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g4", next, delay, facts(t, input("t4"), nil), cpu)
	r.runtime.Held("g4", 1)
	r.heldOnce("g4")
	r.runtime.Held("g4", 2)
	testwait.Until(t, "the group held again", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	r.runtime.Released("g4", 1)
	r.deliver("t4", row("cpu_usage", 10, start+10, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points after an earlier lifecycle's Released = %v, want the point filed", got)
	}
	if n := r.count(&r.holds, realtimeruntime.HoldReleased); n != 0 {
		t.Fatalf("released %d times by an earlier lifecycle's Released, want none", n)
	}
	r.runtime.Released("g4", 2)
	if result := r.buckets.Add("g4", []execution.PlanIdentity{planOf("1001")}, point("cpu_usage", 10, start+20, labels("h1"))); result != realtimeperiod.AddNotHeld {
		t.Fatalf("a point after its own Released = %s, want not_held", result)
	}
	if n := r.count(&r.holds, realtimeruntime.HoldReleased); n != 1 {
		t.Fatalf("released %d times, want once, by its own lifecycle", n)
	}
}

// A group whose tenant's CMDB facts are not in hand within the prime's bound is held all the same, counted and said
// so; a point of a host the cache does not hold is filed (cell 11).
func TestAColdCacheIsWaitedForWithinItsBoundAndTheGroupHeldAllTheSame(t *testing.T) {
	r := newRig(t, 20*time.Millisecond)
	r.cmdb.blocked = true
	r.set("g5", next, delay, facts(t, input("t5"), nil), cpu)
	r.runtime.Held("g5", 1)
	r.heldOnce("g5")
	if got, want := r.snapshot(&r.holds), []string{realtimeruntime.HoldPrimeTimedOut, realtimeruntime.HoldHeld}; !reflect.DeepEqual(got, want) {
		t.Fatalf("holds = %v, want %v", got, want)
	}
	r.mu.Lock()
	waiting := append([]realtimeruntime.Waiting(nil), r.waiting...)
	r.mu.Unlock()
	if want := []realtimeruntime.Waiting{{QueryGroup: "g5", Step: realtimeruntime.StepPrime, Attempts: 1, Since: now}}; !reflect.DeepEqual(waiting, want) {
		t.Fatalf("waiting lines = %+v, want %+v", waiting, want)
	}
	r.deliver("t5", row("cpu_usage", 10, start+10, labels("h-cold")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points = %v, want the cold cache's point filed", got)
	}
}

// A group whose Slot reads no realtime input is not the point stream's: nothing is held for it and no reader opened.
func TestAGroupWhoseSlotReadsNoRealtimeInputHoldsNothing(t *testing.T) {
	r := newRig(t, 0)
	polled := facts(t, input("t6"), nil)
	polled.Provider, polled.Realtime = execution.ProviderUQ, nil
	r.set("g6", next, delay, polled, cpu)
	r.runtime.Held("g6", 1)
	testwait.Until(t, "the holding come to an end", func() bool { return len(r.snapshot(&r.holds)) > 0 })
	if got := r.snapshot(&r.holds); !reflect.DeepEqual(got, []string{realtimeruntime.HoldNotRealtime}) {
		t.Fatalf("holds = %v, want not_realtime", got)
	}
	if r.opened("t6") != 0 {
		t.Fatal("a reader was opened for a queried group")
	}
}

// A point is filed for the Plans of its group that read its metric and admit its series; otherwise it is counted by
// why not (cell 4): no Plan reads its metric; its series passes none of the item's condition groups - judged on the
// point's labels as they are, a label the Plan's dimensions do not keep included; or a host the cache holds as
// monitoring disabled. A Plan without conditions files the same host's point of its own metric.
func TestAPointIsFiledForThePlansThatReadItsMetricAndAdmitItsSeries(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h-ok", host{})
	r.cmdb.learn("h-off", host{state: "disabled"})
	db := item{strategyID: "1001", metric: "cpu_usage",
		conditions: [][]contract.RealtimeConditionV2{{{Key: "module", Method: contract.RealtimeConditionEq, Values: []string{"db"}}}}}
	mem := item{strategyID: "1002", metric: "mem_usage"}
	r.set("g7", next, delay, facts(t, input("t7"), nil), db, mem)
	r.runtime.Held("g7", 1)
	r.heldOnce("g7")
	r.deliver("t7",
		row("disk_usage", 10, start+1, labels("h-ok")),
		row("cpu_usage", 10, start+2, map[string]string{"host": "h-ok", "module": "web"}),
		row("cpu_usage", 10, start+3, map[string]string{"host": "h-off", "module": "db"}),
		row("cpu_usage", 10, start+4, map[string]string{"host": "h-ok", "module": "db"}),
		row("mem_usage", 10, start+5, labels("h-ok")),
	)
	want := []string{realtimeruntime.PointNotReferenced, realtimeruntime.PointConditionRejected, realtimeruntime.PointTargetRejected,
		"accepted", "accepted"}
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want %v", got, want)
	}
	period, taken := r.buckets.Take("g7", start)
	if !taken {
		t.Fatal("the group's period not handed over")
	}
	for _, strategyID := range []string{"1001", "1002"} {
		records := period.Records[planOf(strategyID)]
		if len(records) != 1 || labelOf(records[0].Point, "host") != "h-ok" {
			t.Fatalf("Plan %s's records = %+v, want h-ok's one", strategyID, records)
		}
	}
}

// A point of a host the CMDB cache does not hold yet is filed, and its target left to the Slot: the host may be in the
// cache by the time its period closes - an agent's host is often reporting before it is in the CMDB - and a point turned
// away here is a series missing from its period, read as no data. Once the cache holds the host its points are filed
// as before, and the period holds the series (016 B6).
func TestAPointOfAHostTheCacheDoesNotHoldYetIsLeftToTheSlot(t *testing.T) {
	r := newRig(t, 0)
	r.set("g8", next, delay, facts(t, input("t8"), nil), cpu)
	r.runtime.Held("g8", 1)
	r.heldOnce("g8")
	read := r.mustReader("t8")
	read.deliver(row("cpu_usage", 10, start+5, labels("h-new")))
	r.cmdb.learn("h-new", host{})
	read.deliver(row("cpu_usage", 20, start+15, labels("h-new")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted"}) {
		t.Fatalf("points = %v, want both filed", got)
	}
	period, taken := r.buckets.Take("g8", start)
	if !taken || len(period.Records[planOf("1001")]) != 1 || labelOf(period.Records[planOf("1001")][0].Point, "host") != "h-new" {
		t.Fatalf("period = %+v (taken %v), want h-new's series in it", period, taken)
	}
}

// A row of a metric no group on its topic reads is counted once for each group, not_referenced, and goes no further:
// it is not projected - most of a topic's values are of metrics no Plan reads, and projecting them is what a point
// costs most - so a flat plugin row that would project to a point a host is counted once, and a row whose projection
// would refuse it is no bad point (016 B6 section 4).
func TestARowOfAMetricNoGroupReadsIsCountedOnceAndNotProjected(t *testing.T) {
	r := newRig(t, 0)
	r.set("g22", next, delay, facts(t, inputOf("t22", contract.RealtimeSourcePluginFlat), nil), cpu)
	r.runtime.Held("g22", 1)
	r.heldOnce("g22")
	r.deliver("t22", pluginRow("disk_usage", 10, start+5, 3), malformedRow("disk_usage", start+6))
	if got, want := r.snapshot(&r.points), []string{realtimeruntime.PointNotReferenced, realtimeruntime.PointNotReferenced}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want each row counted once, %v", got, want)
	}
	if n := r.badPoints(); n != 0 {
		t.Fatalf("bad points = %d, want none: a row no group reads is not projected", n)
	}
}

// A row of a metric a group reads is projected and filed as before, beside rows of the same message no group reads,
// each of those counted not_referenced and none projected.
func TestARowAGroupReadsIsProjectedBesideRowsNoneReads(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g23", next, delay, facts(t, input("t23"), nil), cpu)
	r.runtime.Held("g23", 1)
	r.heldOnce("g23")
	r.deliver("t23", row("cpu_usage", 10, start+5, labels("h1")), malformedRow("disk_usage", start+6),
		row("mem_usage", 10, start+7, labels("h1")))
	want := []string{"accepted", realtimeruntime.PointNotReferenced, realtimeruntime.PointNotReferenced}
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want %v", got, want)
	}
	if n := r.badPoints(); n != 0 {
		t.Fatalf("bad points = %d, want none", n)
	}
}

// The metrics a topic's rows are projected for are every one a group reading the topic reads: a row of one group's
// metric is filed for it and counted not_referenced for the other, and once a group is let go of, a row of its metric
// alone is not projected any more.
func TestTheMetricsATopicProjectsAreThoseItsGroupsRead(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g24a", next, delay, facts(t, input("t24"), nil), cpu)
	r.set("g24b", next, delay, facts(t, input("t24"), nil), item{strategyID: "1002", metric: "mem_usage"})
	r.runtime.Held("g24a", 1)
	r.heldOnce("g24a")
	r.runtime.Held("g24b", 1)
	r.heldOnce("g24b")
	r.deliver("t24", row("cpu_usage", 10, start+5, labels("h1")), row("mem_usage", 10, start+6, labels("h1")))
	got := r.snapshot(&r.points)
	sort.Strings(got)
	if want := []string{"accepted", "accepted", realtimeruntime.PointNotReferenced, realtimeruntime.PointNotReferenced}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want each row filed for the group reading it and not_referenced for the other, %v", got, want)
	}
	r.runtime.Released("g24b", 1)
	before := len(r.snapshot(&r.points))
	r.deliver("t24", malformedRow("mem_usage", start+7))
	if got := r.snapshot(&r.points)[before:]; !reflect.DeepEqual(got, []string{realtimeruntime.PointNotReferenced}) || r.badPoints() != 0 {
		t.Fatalf("a row of the metric only the group let go of read = %v, bad points %d; want not_referenced once, not projected", got, r.badPoints())
	}
}

// A monitoring target is judged on the point stream only where it is decided by what the point and the cache say: a
// scope of static conditions is, and turns away a host outside it; a scope naming a dynamic group matches the
// members its Slot reads, and is not judged here - its series reaches the Slot, which judges it as it delivers the
// period.
func TestATargetOnlyTheSlotResolvesIsNotJudgedOnThePointStream(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h-ok", host{})
	static := item{strategyID: "1003", metric: "cpu_usage", scope: &contract.TargetScopeV2{Groups: []contract.TargetScopeGroupV2{
		{Conditions: []contract.TargetScopeConditionV2{{Field: contract.TargetScopeTopoNode, Method: contract.TargetScopeInclude, Keys: []string{"set|1"}}}}}}}
	dynamic := item{strategyID: "1004", metric: "cpu_usage", scope: &contract.TargetScopeV2{Groups: []contract.TargetScopeGroupV2{
		{Conditions: []contract.TargetScopeConditionV2{{Field: contract.TargetScopeDynamicGroup, Method: contract.TargetScopeInclude, Keys: []string{"group-1"}}}}}}}
	r.set("g9", next, delay, facts(t, input("t9"), nil), static, dynamic)
	r.runtime.Held("g9", 1)
	r.heldOnce("g9")
	r.deliver("t9", row("cpu_usage", 10, start+5, labels("h-ok")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points = %v, want the point filed for the Plan whose target the Slot resolves", got)
	}
	judged, asked := r.chain.context("1003")
	if !asked || judged.TargetScope == nil || judged.TargetPlan != nil || judged.RealtimeConditions != nil {
		t.Fatalf("static target's context = %+v (asked %v), want its scope judged", judged, asked)
	}
	unjudged, asked := r.chain.context("1004")
	if !asked || unjudged.TargetScope != nil || unjudged.TargetPlan != nil {
		t.Fatalf("dynamic group's context = %+v (asked %v), want no scope judged on the point stream", unjudged, asked)
	}
	period, _ := r.buckets.Take("g9", start)
	if len(period.Records[planOf("1003")]) != 0 || len(period.Records[planOf("1004")]) != 1 {
		t.Fatalf("records = %+v, want only the dynamic group's Plan's", period.Records)
	}
}

// Two labels of a point named one dimension of the Plan are counted as such, and the point is not filed.
func TestTwoLabelsOfAPointThatAreOneDimensionAreCounted(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h-ok", host{})
	r.set("g10", next, delay, facts(t, input("t10"), map[string]string{"hostname": "host"}), cpu)
	r.runtime.Held("g10", 1)
	r.heldOnce("g10")
	r.deliver("t10", row("cpu_usage", 10, start+5, map[string]string{"host": "h-ok", "hostname": "h-ok"}))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{realtimeruntime.PointDimensionsConflict}) {
		t.Fatalf("points = %v, want dimensions_conflict", got)
	}
}

// A group taken over on a topic a reader already reads for another group is registered with that reader, not given
// one of its own, while the reader keeps handing messages over - the registering waits between two of them and
// neither side waits on the other for ever (cell 13) - and from then on each message is filed for both groups.
func TestAGroupIsRegisteredWithTheReaderOfItsTopicWhileItHandsMessagesOver(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h-ok", host{})
	r.set("g11a", next, delay, facts(t, input("t11"), nil), cpu)
	r.set("g11b", next, delay, facts(t, input("t11"), nil), cpu)
	r.runtime.Held("g11a", 1)
	r.heldOnce("g11a")
	read := r.mustReader("t11")
	stop, pumped := make(chan struct{}), sync.WaitGroup{}
	pumped.Add(1)
	go func() {
		defer pumped.Done()
		for {
			select {
			case <-stop:
				return
			default:
				read.deliver(row("cpu_usage", 10, start+1, labels("h-ok")))
			}
		}
	}()
	r.runtime.Held("g11b", 1)
	r.heldOnce("g11b")
	close(stop)
	pumped.Wait()
	if n := r.opened("t11"); n != 1 || read.registers.Load() != 1 {
		t.Fatalf("readers opened %d, registered with %d times, want the one reader registered with once", n, read.registers.Load())
	}
	before := len(r.snapshot(&r.points))
	read.deliver(row("cpu_usage", 10, start+2, labels("h-ok")))
	if got := r.snapshot(&r.points)[before:]; len(got) != 2 {
		t.Fatalf("outcomes of one message after the registering = %v, want one for each group", got)
	}
}

// A group registering with its topic's reader while the topic's last group is let go of - a message being handed over,
// so the registering waits - finds the topic let go of under it, and reads it anew: a reader opened for it, the one
// before closed, and the group held, not taken for let go of.
func TestAGroupWhoseTopicIsLetGoOfAsItRegistersReadsTheTopicAnew(t *testing.T) {
	r := newRig(t, 0)
	r.set("g16a", next, delay, facts(t, input("t16"), nil), cpu)
	r.set("g16b", next, delay, facts(t, input("t16"), nil), cpu)
	r.runtime.Held("g16a", 1)
	r.heldOnce("g16a")
	before := r.mustReader("t16")
	before.dispatch.RLock()
	r.runtime.Held("g16b", 1)
	testwait.Until(t, "the group registering", func() bool { return before.registers.Load() == 1 })
	r.runtime.Released("g16a", 1)
	before.dispatch.RUnlock()
	r.heldOnce("g16b")
	if n := r.opened("t16"); n != 2 {
		t.Fatalf("readers opened %d, want the topic read anew", n)
	}
	testwait.Until(t, "the reader before closed", before.closed.Load)
	if n := r.count(&r.holds, realtimeruntime.HoldSuperseded); n != 0 {
		t.Fatalf("superseded %d times, want the group held", n)
	}
}

// A group let go of is no longer handed its topic's points, and its buckets and periods are let go of; the topic's
// reader keeps reading for the group still reading it - a group taken over on the topic after registers with it, not
// with a reader of its own - and is closed once no group does.
func TestReleasedLetsGoOfTheGroupAndTheReaderNoGroupReads(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h-ok", host{})
	r.set("g12a", next, delay, facts(t, input("t12"), nil), cpu)
	r.set("g12b", next, delay, facts(t, input("t12"), nil), cpu)
	r.set("g12c", next, delay, facts(t, input("t12"), nil), cpu)
	r.runtime.Held("g12a", 1)
	r.heldOnce("g12a")
	r.runtime.Held("g12b", 1)
	r.heldOnce("g12b")
	read := r.mustReader("t12")
	r.runtime.Released("g12a", 1)
	read.deliver(row("cpu_usage", 10, start+1, labels("h-ok")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points after one group let go of = %v, want the other's only", got)
	}
	if read.closed.Load() {
		t.Fatal("the reader closed while a group still reads its topic")
	}
	if result := r.buckets.Add("g12a", []execution.PlanIdentity{planOf("1001")}, point("cpu_usage", 10, start+2, labels("h-ok"))); result != realtimeperiod.AddNotHeld {
		t.Fatalf("a point of the group let go of = %s, want not_held", result)
	}
	r.runtime.Held("g12c", 1)
	r.heldOnce("g12c")
	if n := r.opened("t12"); n != 1 || read.registers.Load() != 2 || read.closed.Load() {
		t.Fatalf("readers opened %d, registered with %d times, closed %v: want the one reader, read on, registered with "+
			"by both groups taken over after it opened", n, read.registers.Load(), read.closed.Load())
	}
	r.runtime.Released("g12b", 1)
	r.runtime.Released("g12c", 1)
	testwait.Until(t, "the reader no group reads closed", read.closed.Load)
	r.periods.mu.Lock()
	released := append([]execution.QueryGroupIdentity(nil), r.periods.released...)
	r.periods.mu.Unlock()
	if !reflect.DeepEqual(released, []execution.QueryGroupIdentity{"g12a", "g12b", "g12c"}) {
		t.Fatalf("periods let go of = %v, want the three groups'", released)
	}
}

func labelOf(point realtimeinput.Point, name string) string {
	for _, label := range point.Labels {
		if label.Name == name {
			return label.Value
		}
	}
	return ""
}
