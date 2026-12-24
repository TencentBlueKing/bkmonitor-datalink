// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// restOf says slice is the rest of prefix's split by the alphabet: prefix's
// slice with the prefixes split off it excepted.
func restOf(slice execution.InputSlice, prefix string) bool {
	whole := "^" + regexp.QuoteMeta(prefix) + "(?s:.*)$"
	for _, condition := range slice.Conditions {
		if !condition.Negated && condition.Pattern == whole {
			return len(slice.Conditions) > 1
		}
	}
	return false
}

// cutBelow says slice is cut below prefix: its prefix is prefix's, longer.
func cutBelow(slice execution.InputSlice, prefix string) bool {
	head := "^" + regexp.QuoteMeta(prefix)
	for _, condition := range slice.Conditions {
		if !condition.Negated && strings.HasPrefix(condition.Pattern, head) && condition.Pattern != head+"(?s:.*)$" {
			return true
		}
	}
	return false
}

// sliceOfPrefix says slice is prefix's own slice, cut by prefix alone.
func sliceOfPrefix(slice execution.InputSlice, prefix string) bool {
	return len(slice.Conditions) == 1 && !slice.Conditions[0].Negated &&
		slice.Conditions[0].Pattern == "^"+regexp.QuoteMeta(prefix)+"(?s:.*)$"
}

// zzFixture is a Query Group remembered in a tree cut by prefix on host - its
// root's 41 slices, "z" and "zz" each split by the alphabet, 121 leaves -
// holding hosts, each with padding bytes. slow says which slices the read of
// slot, counting from one, reads too slowly to fold
// (inputslice.Tree.MakeRoom folds a slice read empty no slower than twice the
// fastest); permits, when not zero, is the process's query permits - sixteen
// read four slices at once, two consumers and reads ahead.
func zzFixture(t *testing.T, hosts []string, padding int, slot *int, permits int,
	slow func(slot int, slice execution.InputSlice) bool) (*slicedFixture, execution.SlotExecutionRequest) {
	t.Helper()
	series := make([]slicedSeries, len(hosts))
	for index, host := range hosts {
		series[index] = slicedSeries{host: host, padding: padding}
	}
	fixture := newSlicedFixture(t, series, sliceableFacts(), 400)
	if permits > 0 {
		fixture.queryPermits = permits
		fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
			Events: fixture.ports}, 400)
	}
	fixture.source.millisOf = func(slice execution.InputSlice, delivered int) uint64 {
		if slow(*slot, slice) {
			return 3_000
		}
		return 300 + 400*uint64(delivered)
	}
	request := windowedRequest()
	shape := prefixShapeOf(t, "z", "zz")
	if shape.Leaves() != 121 {
		t.Fatalf("the shape has %d leaves, want 121", shape.Leaves())
	}
	worker.RememberSlicePrefixShapeForTest(fixture.coordinator, request.Contract.Slot.QueryGroup, request.Contract.QueryRevision,
		"host", shape, uint64(len(series)*padding), uint64(len(series)))
	return fixture, request
}

// zzqFixture is zzFixture's with thirty hosts under "zzq", a read of thirteen
// or more out of time: zzq's split by prefix takes 40 more leaves, past the
// 128 a tree may have, unless 33 empty slices fold. The first Slot reads
// every slice under "z" too slowly to fold, so zzq is read last the Slot
// after and the first fails out of time (deferLeaf); in the ones after only
// the slices under "z" but those of "zz" are slow, and the slices under "zz"
// fold once its rest lands - the slice read just before zzq.
func zzqFixture(t *testing.T, permits int) (*slicedFixture, execution.SlotExecutionRequest) {
	t.Helper()
	hosts := make([]string, 30)
	for index := range hosts {
		hosts[index] = fmt.Sprintf("zzq%02d", index)
	}
	slot := 1
	fixture, request := zzFixture(t, hosts, 1<<10, &slot, permits, func(slot int, slice execution.InputSlice) bool {
		if slot == 1 {
			return cutBelow(slice, "z")
		}
		return cutBelow(slice, "z") && !cutBelow(slice, "zz") && !restOf(slice, "zz")
	})
	fixture.source.timeoutBySize, fixture.source.timeoutHolding = true, 13
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if reason, refused := worker.InputSliceRefusal(err); err == nil || refused {
		t.Fatalf("the first Slot: result=%+v err=%v (refused %s), want it failed out of time, zzq read last next", result, err, reason)
	}
	slot = 2
	return fixture, request
}

// holdRestUntil holds the read of the rest of prefix until the dispatch has
// taken back the nth read of last - the one that reads it last - which it
// judges as it takes it, before any read after: the rest in flight as last
// is judged. Released, with no such read, at the test's deadline; with nth
// zero, never, but as its read's context ends.
func holdRestUntil(t *testing.T, fixture *slicedFixture, prefix, last string, nth int) {
	t.Helper()
	taken := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	reads := 0
	worker.SetSliceReadTakenForTest(t, func(slice execution.InputSlice) {
		if !sliceOfPrefix(slice, last) {
			return
		}
		mu.Lock()
		reads++
		read := reads
		mu.Unlock()
		if read == nth {
			once.Do(func() { close(taken) })
		}
	})
	fixture.source.hold = func(ctx context.Context, slice execution.InputSlice) {
		if !restOf(slice, prefix) {
			return
		}
		if nth == 0 {
			<-ctx.Done()
			return
		}
		select {
		case <-taken:
		case <-testwait.Expired(t):
		case <-ctx.Done():
		}
	}
}

// Two consumers, and a slice the provider timed out the Slot before with no
// room for its split, read last: room is made by the slices the Slot read
// empty under a split whose rest it read (inputslice.Tree.MakeRoom). Here the
// slices to fold are those under "zz", and the other consumer has the rest
// of "zz" in flight as zzq comes back out of time again - the slice handed
// just before it: a consumer completes no slice before those below it
// (waitBelow), so what is in flight as a slice read last is judged is what
// was handed just before it. Judged so, no room was made and the Slot was
// refused INPUT_SLICE_LEAVES_EXHAUSTED; room there is, once the rest lands
// (015 C2 section 4.8, a condition on k = 2 by default). zzq waits
// for the slices in flight to land, room is made, it is split, and the Slot
// completes, every host read once, the split for its time counted once. The
// Slot has a deadline, the window its split is judged against
// (splitsOnTimeout), the test's: the children of the split made once the
// rest landed are read in what is left of it.
func TestASliceReadLastForItsTimeAtTwoConsumersWaitsForTheSlicesInFlightToLand(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 2)
	fixture, request := zzqFixture(t, 0)
	holdRestUntil(t, fixture, "zz", "zzq", 1)
	ctx := testwait.Context(t)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(ctx, request)
	if ctx.Err() != nil {
		t.Fatalf("the Slot reading zzq last ran past its deadline: result=%+v err=%v, want zzq's children read in what was left", result, err)
	}
	if reason, refused := worker.InputSliceRefusal(err); refused {
		t.Fatalf("the Slot reading zzq last refused %s with the rest of \"zz\" in flight: room is made once it lands", reason)
	}
	if err != nil || !result.Completed {
		t.Fatalf("the Slot reading zzq last: result=%+v err=%v, want it completed, zzq split once room is made", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot reading zzq last")
	if result.Usage.InputSliceTimeouts != 1 {
		t.Fatalf("input_slice_timeouts %d, want zzq's split for its time counted once", result.Usage.InputSliceTimeouts)
	}
}

// The same Slot with the rest of "zz" never landing: zzq waits for it until
// the Slot's deadline and fails out of time there, as a Slot whose slice is
// out of time does - not INPUT_SLICE_LEAVES_EXHAUSTED, which is for a slice
// with no room once every slice read has landed.
func TestASliceReadLastWaitingForASliceThatNeverLandsFailsAtItsDeadline(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 2)
	fixture, request := zzqFixture(t, 0)
	holdRestUntil(t, fixture, "zz", "zzq", 0)
	// Long enough that zzq timed out has the window left to read its children
	// in even under the race detector, so it is split - and waits.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second) // fixed-wait: the Slot's deadline is what it waits to and fails at; 45 s leaves its split's window open (splitsOnTimeout), as a Slot's does
	defer cancel()
	result, err := fixture.coordinator.Execute(ctx, request)
	if reason, refused := worker.InputSliceRefusal(err); refused && reason == contract.ReasonInputSliceLeavesExhausted {
		t.Fatalf("the Slot refused %s with the rest of \"zz\" never landed: it fails at its deadline", reason)
	}
	if err == nil || result.Completed || ctx.Err() == nil {
		t.Fatalf("result=%+v err=%v (deadline passed: %v), want the Slot failed at its deadline", result, err, ctx.Err() != nil)
	}
}

// One consumer: no slice is in flight beside the one judged, every slice
// before it read and landed in turn, so zzq read last finds the rest of "zz"
// landed and room made at once, the Slot completing - nothing to wait for.
func TestASliceReadLastAtOneConsumerFindsEverySliceBeforeItLanded(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 1)
	fixture, request := zzqFixture(t, 0)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed {
		t.Fatalf("the Slot reading zzq last: result=%+v err=%v, want it completed, zzq split once room is made", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot reading zzq last")
}

// Two consumers, and a slice let go for its size read last in the same
// Slot with no room for its split: the hosts under "zzx", "zzy" and "zzz",
// twelve each of 40 KiB, past the 384 KiB a slice may retain, each split by
// its values' ends - four ways, three leaves more. Two fit the 128 leaves a
// tree may have, from 121; the third needs two slices folded, and the slices
// to fold are those under "zz", the slices under "z" but those read too
// slowly. zzz is read last, the rest of "zz" handed just before it and in
// flight as it is judged. Judged so, it was refused
// INPUT_SLICE_LEAVES_EXHAUSTED (015 C2 section 4.9); it waits for the rest to
// land, room is made, and the Slot completes in its first attempt, every host
// read once.
func TestASliceReadLastForItsSizeAtTwoConsumersWaitsForTheSlicesInFlightToLand(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 2)
	var hosts []string
	for _, prefix := range []string{"zzx", "zzy", "zzz"} {
		for index := 0; index < 12; index++ {
			hosts = append(hosts, fmt.Sprintf("%s%02d", prefix, index))
		}
	}
	slot := 1
	fixture, request := zzFixture(t, hosts, 40<<10, &slot, 0, func(_ int, slice execution.InputSlice) bool {
		return cutBelow(slice, "z") && !cutBelow(slice, "zz") && !restOf(slice, "zz")
	})
	holdRestUntil(t, fixture, "zz", "zzz", 2)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if reason, refused := worker.InputSliceRefusal(err); refused {
		t.Fatalf("the Slot refused %s with the rest of \"zz\" in flight: room is made once it lands", reason)
	}
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed in its first attempt", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot")
	if result.Usage.InputSliceShapeRoomMadeForSize != 1 {
		t.Fatalf("room_made_for_size %d, want zzz split once room was made for it, counted once", result.Usage.InputSliceShapeRoomMadeForSize)
	}
}

// The same Slot read four slices at once, two consumers and reads ahead: the
// rest of "zz" is read ahead, out and not taken as zzq comes back out of
// time - not in flight on a consumer, and not landed. zzq waits for it too:
// a slice read ahead is handed to a consumer as it waits, no other, so it
// lands, and room is made by it.
func TestASliceReadLastAtTwoConsumersWaitsForASliceReadAheadToLand(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 2)
	fixture, request := zzqFixture(t, 16)
	holdRestUntil(t, fixture, "zz", "zzq", 1)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	readAhead := false
	for _, call := range fixture.source.calls[first:] {
		readAhead = readAhead || restOf(call.slice, "zz") && call.readAhead
	}
	if !readAhead {
		t.Fatalf("fixture: the rest of \"zz\" was not read ahead (result=%+v err=%v)", result, err)
	}
	if reason, refused := worker.InputSliceRefusal(err); refused {
		t.Fatalf("the Slot reading zzq last refused %s with the rest of \"zz\" read ahead: room is made once it lands", reason)
	}
	if err != nil || !result.Completed {
		t.Fatalf("the Slot reading zzq last: result=%+v err=%v, want it completed, zzq split once room is made", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot reading zzq last")
}
