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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// prefixShapeOf is the shape of a tree cut by prefix on host by the fixed
// alphabet, the slice of each of prefixes split by the alphabet in turn: 41
// leaves at the root, 40 more for each.
func prefixShapeOf(t *testing.T, prefixes ...string) inputslice.Shape {
	t.Helper()
	tree, err := inputslice.NewCut([]string{"host"}, 2, inputslice.FixedCut("host"))
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range prefixes {
		pattern := "^" + regexp.QuoteMeta(prefix) + "(?s:.*)$"
		found := false
		for _, leaf := range tree.Pending() {
			if len(leaf.Slice.Conditions) == 1 && leaf.Slice.Conditions[0].Pattern == pattern {
				if _, err := tree.SplitKept(leaf.ID, nil); err != nil {
					t.Fatal(err)
				}
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no slice of %s", pattern)
		}
	}
	return tree.Shape()
}

// sizedUnderAPrefixFixture is a Query Group started in a tree cut by prefix
// on host - its root's 41 slices, and "a" and "z" each split by the
// alphabet, 121, within the 125 a Slot starts in - holding twelve hosts
// under each of three prefixes, 40 KiB each: a slice of one prefix holds
// 480 KiB, past the 384 KiB a slice may retain (slicedShare / 2 / 2), and is
// let go for its size and split by its values' ends, four ways at most. Two
// such splits fit the leaves a tree may have, 127; the third would take it
// to 130, past MaxLeaves.
func sizedUnderAPrefixFixture(t *testing.T, prefixes ...string) (*slicedFixture, execution.SlotExecutionRequest) {
	t.Helper()
	var series []slicedSeries
	for _, prefix := range prefixes {
		for index := 0; index < 12; index++ {
			series = append(series, slicedSeries{host: fmt.Sprintf("%s%02d", prefix, index), padding: 40 << 10})
		}
	}
	fixture := newSlicedFixture(t, series, sliceableFacts(), 400)
	request := windowedRequest()
	shape := prefixShapeOf(t, "a", "z")
	if shape.Leaves() != 121 {
		t.Fatalf("the shape has %d leaves, want 121", shape.Leaves())
	}
	worker.RememberSlicePrefixShapeForTest(fixture.coordinator, request.Contract.Slot.QueryGroup, request.Contract.QueryRevision,
		"host", shape, uint64(len(series))*(40<<10), uint64(len(series)))
	return fixture, request
}

// readEveryHostOnce fails t unless the reads from first on that completed
// delivered every host of the fixture exactly once.
func readEveryHostOnce(t *testing.T, fixture *slicedFixture, first int, what string) {
	t.Helper()
	hosts := landedHosts(fixture, first)
	if len(hosts) != len(fixture.source.series) {
		t.Fatalf("%s read %d hosts of %d", what, len(hosts), len(fixture.source.series))
	}
	for host, times := range hosts {
		if times != 1 {
			t.Fatalf("%s read host %s %d times, want once", what, host, times)
		}
	}
}

// A slice let go for its size in a tree cut by prefix with no room left for
// its split is split once room is made for it, as a slice split for its time
// is (015 C2 section 4.9): the slices the Slot read empty under a split it
// read whole are folded. With the hosts under "zx", "zy" and "zz", the last
// slices of "z", the slices of "a" are read before them, its rest too: the
// third let go is split once they fold, and the Slot completes in its first
// attempt, every host read once. Refused for the leaves instead, the Slot
// failed INPUT_SLICE_LEAVES_EXHAUSTED (d.com c2w4, 11-29).
func TestASliceLetGoForItsSizeIsSplitOnceRoomIsMadeForIt(t *testing.T) {
	fixture, request := sizedUnderAPrefixFixture(t, "zx", "zy", "zz")
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if reason, refused := worker.InputSliceRefusal(err); refused {
		t.Fatalf("the Slot refused %s, want its third slice let go split once room is made", reason)
	}
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed in its first attempt", result, err)
	}
	if result.Usage.InputSlicesDiscarded != 3 {
		t.Fatalf("let go %d slices, want the three prefixes'", result.Usage.InputSlicesDiscarded)
	}
	// The way it was split, said on the Slot: in place, room made, none read
	// last.
	if result.Usage.InputSliceShapeRoomMadeForSize != 1 || result.Usage.InputSliceShapeDeferredForSize != 0 {
		t.Fatalf("usage %+v, want one slice split once room was made for it, none read last", result.Usage)
	}
	readEveryHostOnce(t, fixture, first, "the Slot")
}

// With no room to make - the hosts under "a-", "a." and "a0", the first
// slices of "a", let go before any split below the root was read whole - a
// slice let go with no room for its split is read last in the same Slot, as
// a slice the provider timed out with no room is read last the Slot after,
// and the Slot reads on, its time not spent: read last, every other slice
// read, the slices it read empty fold, and it is split and read. The Slot
// completes in its first attempt, every host read once, no slice of the
// three read more than twice.
func TestASliceLetGoForItsSizeWithNoRoomIsReadLastInTheSameSlot(t *testing.T) {
	fixture, request := sizedUnderAPrefixFixture(t, "a-", "a.", "a0")
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if reason, refused := worker.InputSliceRefusal(err); refused {
		t.Fatalf("the Slot refused %s, want its slices with no room read last in it", reason)
	}
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed in its first attempt", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot")
	reads := map[string]int{}
	for _, call := range fixture.source.calls[first:] {
		if len(call.slice.Conditions) == 1 {
			reads[call.slice.Conditions[0].Pattern]++
		}
	}
	for _, prefix := range []string{"a-", "a.", "a0"} {
		pattern := "^" + regexp.QuoteMeta(prefix) + "(?s:.*)$"
		if reads[pattern] == 0 || reads[pattern] > 2 {
			t.Fatalf("slice %s read %d times, want once or, read last, twice", pattern, reads[pattern])
		}
	}
	// The way each was split, said on the Slot: two read last; room made
	// once, as for a split by prefix (inputslice.Tree.MakeRoom), is room for
	// both.
	if result.Usage.InputSliceShapeDeferredForSize != 2 || result.Usage.InputSliceShapeRoomMadeForSize != 1 {
		t.Fatalf("usage %+v, want two slices read last and room made once for them", result.Usage)
	}
	// Read last for their size, not for the provider timing them out the
	// Slot before: those alone are input_slices_deferred.
	if result.Usage.InputSlicesDeferred != 0 {
		t.Fatalf("input_slices_deferred %d, want none: no slice of it timed out the Slot before", result.Usage.InputSlicesDeferred)
	}
}
