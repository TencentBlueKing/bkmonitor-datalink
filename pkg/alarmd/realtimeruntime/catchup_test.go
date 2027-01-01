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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// ahead is a partition the shared reader has read to its high watermark, well past the fixture's first period.
var ahead = realtimeinput.PartitionProgress{MaxEventTimeMs: (start + 100) * 1000, CaughtUp: true, Ready: true}

// closing is how the fixture's first period closes by partitions, just past its end and L.
func closing(partitions map[int32]realtimeinput.PartitionProgress, known bool) realtimeperiod.Closing {
	return realtimeperiod.PeriodClosing(partitions, known, start, time.Unix(start+60, 0).Add(realtimeperiod.Lateness+time.Second))
}

// takenOver holds group a on topic, the shared reader read ahead as aheadOf says and standing at stops for the next to
// register, then group b, taken over on it; the catch-up opened for b.
func takenOver(t *testing.T, r *rig, a, b execution.QueryGroupIdentity, topic string, aheadOf map[int32]realtimeinput.PartitionProgress,
	stops map[int32]realtimeinput.Position) *catchUpReader {
	t.Helper()
	r.cmdb.learn("h1", host{})
	r.set(a, next, delay, facts(t, input(topic), nil), cpu)
	r.set(b, next, delay, facts(t, input(topic), nil), cpu)
	r.runtime.Held(a, 1)
	r.heldOnce(a)
	r.mustReader(topic).reads(aheadOf, stops)
	r.runtime.Held(b, 1)
	r.heldOnce(b)
	testwait.Until(t, "the catch-up of the group taken over opened", func() bool { return len(r.catchUpsOf(topic)) == 1 })
	return r.catchUpsOf(topic)[0]
}

// A group taken over while its topic's reader reads ahead of it is caught up from its start, the lateness before the
// period its next Slot reads, up to where each partition stood as it registered, by a catch-up of its own: until the
// catch-up has read a partition up to there, the group's progress of it is the catch-up's, never caught up, so its
// period does not close by the watermark of the reader ahead - it would be handed over short - while the group
// reading on closes it. The catch-up's points are the group's alone; the shared reader's, both groups'. Once the
// catch-up is done, the group reads the shared reader's progress (016 B6 section 3, cell 2).
func TestAGroupTakenOverBehindItsTopicsReaderIsCaughtUpBeforeItsPeriodsClose(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g30a", "g30b", "t30", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	if want := time.Unix(start, 0).Add(-realtimeperiod.Lateness); !caught.from.Equal(want) || !reflect.DeepEqual(caught.stops, stops) {
		t.Fatalf("catch-up from %v up to %+v, want from %v up to where it registered %+v", caught.from, caught.stops, want, stops)
	}
	caught.reads(map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: (start + 20) * 1000, Ready: true}})
	behind, known := r.runtime.Progress("g30b", "inner", "t30")
	if got := closing(behind, known); got.Closed || behind[0].CaughtUp {
		t.Fatalf("the group catching up closes %+v by %+v, want its period open", got, behind)
	}
	if got := closing(r.runtime.Progress("g30a", "inner", "t30")); !got.Closed {
		t.Fatalf("the group reading on: %+v, want its period closed", got)
	}
	caught.deliver(row("cpu_usage", 10, start+5, labels("h1")))
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points of the catch-up = %v, want filed for the group caught up alone", got)
	}
	r.deliver("t30", row("cpu_usage", 10, start+55, labels("h1")))
	if got := r.snapshot(&r.points); len(got) != 3 {
		t.Fatalf("points after one of the shared reader = %v, want it filed for both groups", got)
	}
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	if got := closing(r.runtime.Progress("g30b", "inner", "t30")); !got.Closed || got.Partial != "" {
		t.Fatalf("the group caught up: %+v, want its period closed whole", got)
	}
	if !caught.closed.Load() {
		t.Fatal("the catch-up done was not let go of")
	}
}

// What a catch-up's partition no longer held where it was placed - its start past the topic's retention - is a
// coverage gap the group carries in: once caught up it reads the shared reader's progress with the gap beside, and a
// period of it the gap overlaps reads PARTIAL; the gap is said with its group, partition and span. The group reading
// on carries none (cell 3).
func TestACoverageGapOfACatchUpIsCarriedIntoItsGroupsProgress(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g31a", "g31b", "t31", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	gap := realtimeinput.CoverageGap{Partition: 0, From: caught.from, To: time.Unix(start+10, 0)}
	caught.reads(map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: (start + 50) * 1000, Ready: true, Gap: &gap}})
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	carried, known := r.runtime.Progress("g31b", "inner", "t31")
	if !reflect.DeepEqual(carried[0].Carried, []realtimeinput.CoverageGap{gap}) {
		t.Fatalf("gaps carried = %+v, want the catch-up's %+v", carried[0].Carried, gap)
	}
	if got := closing(carried, known); !got.Closed || got.Partial != realtimeperiod.PeriodPartialCoverageGap {
		t.Fatalf("the group caught up past a gap: %+v, want its period closed PARTIAL", got)
	}
	if got := closing(r.runtime.Progress("g31a", "inner", "t31")); !got.Closed || got.Partial != "" {
		t.Fatalf("the group reading on: %+v, want its period closed whole", got)
	}
	r.mu.Lock()
	lines := append([]realtimeruntime.CoverageGapLine(nil), r.gaps...)
	r.mu.Unlock()
	if want := []realtimeruntime.CoverageGapLine{{QueryGroup: "g31b", Partition: 0, From: gap.From, To: gap.To}}; !reflect.DeepEqual(lines, want) {
		t.Fatalf("gap lines = %+v, want %+v", lines, want)
	}
}

// A partition the catch-up failed - its placing failed, or the client closed it - is a coverage gap of the group
// from the latest event time the catch-up handed over of it, from its start when none, to the latest the shared
// reader had handed over as the group registered and L, a row of the messages not read being dated past them at most
// that: the group's periods there read PARTIAL, not whole (cell 12).
func TestAPartitionACatchUpFailedIsACoverageGapOfItsGroup(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000},
		1: {Next: 5, MaxEventTimeMs: (start + 40) * 1000}}
	caught := takenOver(t, r, "g32a", "g32b", "t32", map[int32]realtimeinput.PartitionProgress{0: ahead, 1: ahead}, stops)
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {ReachedMs: (start + 15) * 1000}, 1: {}})
	testwait.Until(t, "the catch-up failed", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpFailed) == 1 })
	carried, known := r.runtime.Progress("g32b", "inner", "t32")
	if want := []realtimeinput.CoverageGap{{Partition: 0, From: time.Unix(start+15, 0), To: time.Unix(start+80, 0)}}; !reflect.DeepEqual(carried[0].Carried, want) {
		t.Fatalf("partition 0 carries %+v, want from where it reached to where the group registered %+v", carried[0].Carried, want)
	}
	if want := []realtimeinput.CoverageGap{{Partition: 1, From: caught.from, To: time.Unix(start+70, 0)}}; !reflect.DeepEqual(carried[1].Carried, want) {
		t.Fatalf("partition 1 carries %+v, want from the catch-up's start %+v", carried[1].Carried, want)
	}
	if got := closing(carried, known); !got.Closed || got.Partial != realtimeperiod.PeriodPartialCoverageGap {
		t.Fatalf("the group whose catch-up failed: %+v, want its period closed PARTIAL", got)
	}
	r.mu.Lock()
	n := len(r.gaps)
	r.mu.Unlock()
	if n != 2 {
		t.Fatalf("gap lines %d, want one each partition", n)
	}
}

// A topic runs two catch-ups at once; a third waits its turn - not placed meanwhile, so its group's period does not
// close by the reader ahead - and runs once one of the two is done.
func TestATopicRunsTwoCatchUpsAtOnceAndTheNextWaitsItsTurn(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	for _, group := range []execution.QueryGroupIdentity{"g33a", "g33b", "g33c", "g33d"} {
		r.set(group, next, delay, facts(t, input("t33"), nil), cpu)
	}
	r.runtime.Held("g33a", 1)
	r.heldOnce("g33a")
	r.mustReader("t33").reads(map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	for _, group := range []execution.QueryGroupIdentity{"g33b", "g33c", "g33d"} {
		r.runtime.Held(group, 1)
		r.heldOnce(group)
	}
	testwait.Until(t, "two catch-ups opened", func() bool { return len(r.catchUpsOf("t33")) == 2 })
	waiting, known := r.runtime.Progress("g33d", "inner", "t33")
	if waiting[0].Ready || closing(waiting, known).Closed {
		t.Fatalf("the group waiting its turn reads %+v, want its partition not placed and its period open", waiting)
	}
	r.catchUpsOf("t33")[0].finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the third catch-up opened", func() bool { return len(r.catchUpsOf("t33")) == 3 })
}

// A group let go of while it is caught up lets go of its catch-up: closed, counted released.
func TestAGroupLetGoOfWhileCaughtUpLetsGoOfItsCatchUp(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g34a", "g34b", "t34", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	r.runtime.Released("g34b", 1)
	testwait.Until(t, "the catch-up let go of", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpReleased) == 1 })
	if !caught.closed.Load() {
		t.Fatal("the catch-up of a group let go of was not closed")
	}
}

// A catch-up's partition is the group's never caught up while the catch-up reads it, whatever the catch-up says of its
// high watermark: the group is caught up where the shared reader stood as it registered, not at the topic's end.
func TestACatchUpsPartitionIsNeverReadCaughtUp(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g35a", "g35b", "t35", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	caught.reads(map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: (start + 20) * 1000, Ready: true, CaughtUp: true}})
	behind, known := r.runtime.Progress("g35b", "inner", "t35")
	if behind[0].CaughtUp || closing(behind, known).Closed {
		t.Fatalf("the group catching up reads %+v, want not caught up and its period open", behind)
	}
}

// A group registering with its topic's reader reads nothing of the shared reader's progress as its own between being
// published and knowing where each partition stood: its periods do not close by a watermark it has not caught up to.
func TestAGroupRegisteringReadsNothingOfTheSharedReaderYet(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g36a", next, delay, facts(t, input("t36"), nil), cpu)
	r.set("g36b", next, delay, facts(t, input("t36"), nil), cpu)
	r.runtime.Held("g36a", 1)
	r.heldOnce("g36a")
	read := r.mustReader("t36")
	read.reads(map[int32]realtimeinput.PartitionProgress{0: ahead}, map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}})
	var registering map[int32]realtimeinput.PartitionProgress
	read.mu.Lock()
	read.registered = func() { registering, _ = r.runtime.Progress("g36b", "inner", "t36") }
	read.mu.Unlock()
	r.runtime.Held("g36b", 1)
	r.heldOnce("g36b")
	if registering[0].Ready || registering[0].CaughtUp {
		t.Fatalf("the group registering read %+v, want nothing of the shared reader's yet", registering)
	}
}

// The message a failed catch-up did not read was written at the end of a period, two seconds before the next, and its one
// row is dated ten seconds past it, in the next: the shared reader stands at the message, and the period of the row the
// group never got reads PARTIAL, not whole.
func TestARowAheadThatAFailedCatchUpDidNotReadLeavesItsPeriodPartial(t *testing.T) {
	r := newRig(t, 0)
	caught := takenOver(t, r, "g38a", "g38b", "t38", map[int32]realtimeinput.PartitionProgress{0: ahead},
		map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 58) * 1000}})
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {ReachedMs: (start + 15) * 1000}})
	testwait.Until(t, "the catch-up failed", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpFailed) == 1 })
	carried, known := r.runtime.Progress("g38b", "inner", "t38")
	for _, period := range []struct {
		from int64
		want string
	}{{start, realtimeperiod.PeriodPartialCoverageGap}, {start + 60, realtimeperiod.PeriodPartialCoverageGap}, {start + 120, ""}} {
		now := time.Unix(period.from+60, 0).Add(realtimeperiod.Lateness + time.Second)
		if got := realtimeperiod.PeriodClosing(carried, known, period.from, now); !got.Closed || got.Partial != period.want {
			t.Errorf("the period from start+%d: %+v, want it closed, partial %q", period.from-start, got, period.want)
		}
	}
}

// A catch-up that does not open reads nothing: each partition is a coverage gap of its group from the catch-up's start
// to where the shared reader stood as the group registered and L, and the catch-up is counted failed.
func TestACatchUpNotOpenedIsACoverageGapFromItsStart(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g37a", next, delay, facts(t, input("t37"), nil), cpu)
	r.set("g37b", next, delay, facts(t, input("t37"), nil), cpu)
	r.runtime.Held("g37a", 1)
	r.heldOnce("g37a")
	r.mustReader("t37").reads(map[int32]realtimeinput.PartitionProgress{0: ahead},
		map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}})
	r.mu.Lock()
	r.catchUpErr = errors.New("fixture: the catch-up's client did not open")
	r.mu.Unlock()
	r.runtime.Held("g37b", 1)
	r.heldOnce("g37b")
	testwait.Until(t, "the catch-up failed", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpFailed) == 1 })
	carried, known := r.runtime.Progress("g37b", "inner", "t37")
	from := time.Unix(start, 0).Add(-realtimeperiod.Lateness)
	if want := []realtimeinput.CoverageGap{{Partition: 0, From: from, To: time.Unix(start+80, 0)}}; !reflect.DeepEqual(carried[0].Carried, want) {
		t.Fatalf("carried %+v, want from the catch-up's start %+v", carried[0].Carried, want)
	}
	if got := closing(carried, known); !got.Closed || got.Partial != realtimeperiod.PeriodPartialCoverageGap {
		t.Fatalf("the group whose catch-up did not open: %+v, want its period closed PARTIAL", got)
	}
}

// A group not on its topic yet - held, still reading its Plan or priming its tenant, its buckets perhaps held already -
// reads no progress of the topic: its period closes by the clock as PARTIAL, never by the watermark of another group
// reading the topic ahead, whole and with none of its points.
func TestAGroupNotOnItsTopicYetReadsNoProgress(t *testing.T) {
	r := newRig(t, time.Minute)
	r.cmdb.learn("h1", host{})
	r.set("g38a", next, delay, facts(t, input("t38"), nil), cpu)
	r.set("g38b", next, delay, facts(t, input("t38"), nil), cpu)
	r.runtime.Held("g38a", 1)
	r.heldOnce("g38a")
	r.mustReader("t38").reads(map[int32]realtimeinput.PartitionProgress{0: ahead},
		map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}})
	r.cmdb.mu.Lock()
	r.cmdb.blocked = true
	r.cmdb.mu.Unlock()
	r.runtime.Held("g38b", 1)
	testwait.Until(t, "the group priming its tenant", func() bool { return r.cmdb.primes.Load() == 2 })
	partitions, known := r.runtime.Progress("g38b", "inner", "t38")
	if got := closing(partitions, known); known || got.Closed {
		t.Fatalf("a group not on its topic yet reads %+v (known %v), its period %+v; want no progress and its period open", partitions, known, got)
	}
}
