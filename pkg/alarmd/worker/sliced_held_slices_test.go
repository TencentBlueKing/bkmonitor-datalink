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
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// heldWatch is what a Slot's dispatch did with the slices it held for the
// slices out to land: each held and judged again, in order, the most held at
// once, and the reads handed out between a slice held and judged again
// (handedHeld). A read is counted as it is handed, on the dispatch's
// goroutine, in its order with the holding: as it begins, on its own
// goroutine, a read handed before a slice was held can begin after, and
// read so would be one begun while it was held (began, said only).
type heldWatch struct {
	mu     sync.Mutex
	begun  int
	handed int
	// handedAhead is the reads ahead handed in all.
	handedAhead int
	at          map[string]int
	handedAt    map[string]int
	held        []string
	again       int
	most        int
	began       []string
	handedHeld  []string
	holding     int
	// firstHeld, when set, is closed as the first slice is held.
	firstHeld chan struct{}
}

// watchHeld watches fixture's Slot: every read begun (the provider asked),
// every slice held and judged again (worker.SetSliceHeldForTest).
func watchHeld(t *testing.T, fixture *slicedFixture) *heldWatch {
	t.Helper()
	watch := &heldWatch{at: map[string]int{}, handedAt: map[string]int{}}
	worker.SetSliceReadHandedForTest(t, func(readAhead bool) {
		watch.mu.Lock()
		watch.handed++
		if readAhead {
			watch.handedAhead++
		}
		watch.mu.Unlock()
	})
	before := fixture.source.beforeReadAs
	fixture.source.beforeReadAs = func(ctx context.Context, readAhead bool) {
		watch.mu.Lock()
		watch.begun++
		watch.mu.Unlock()
		if before != nil {
			before(ctx, readAhead)
		}
	}
	worker.SetSliceHeldForTest(t, func(slice execution.InputSlice, again bool) {
		prefix := heldPrefix(slice)
		watch.mu.Lock()
		defer watch.mu.Unlock()
		if !again {
			watch.at[prefix] = watch.begun
			watch.handedAt[prefix] = watch.handed
			watch.held = append(watch.held, prefix)
			watch.holding++
			watch.most = max(watch.most, watch.holding)
			if watch.firstHeld != nil {
				close(watch.firstHeld)
				watch.firstHeld = nil
			}
			return
		}
		watch.holding--
		watch.again++
		if n := watch.begun - watch.at[prefix]; n != 0 {
			watch.began = append(watch.began, fmt.Sprintf("%s: %d", prefix, n))
		}
		if n := watch.handed - watch.handedAt[prefix]; n != 0 {
			watch.handedHeld = append(watch.handedHeld, fmt.Sprintf("%s: %d", prefix, n))
		}
	})
	return watch
}

// heldPrefix is the prefix a slice read last is cut by: its first condition's.
func heldPrefix(slice execution.InputSlice) string {
	if len(slice.Conditions) == 0 {
		return ""
	}
	pattern := slice.Conditions[0].Pattern
	if len(pattern) > len("^(?s:.*)$") {
		return pattern[1 : len(pattern)-len("(?s:.*)$")]
	}
	return pattern
}

// heldFixture is zzFixture's Query Group holding twelve hosts of 40 KiB under
// each of prefixes - past the 384 KiB a slice may retain at two consumers,
// each let go for its size and split by its values' ends - the slices under
// "z" but those of "zz" read too slowly to fold: the tree past its leaves
// once a few are split, the slices let go after read last with no room.
func heldFixture(t *testing.T, prefixes []string, permits int) (
	*slicedFixture, execution.SlotExecutionRequest, *heldWatch) {
	t.Helper()
	worker.SetSliceConsumersForTest(t, 2)
	var hosts []string
	for _, prefix := range prefixes {
		for index := 0; index < 12; index++ {
			hosts = append(hosts, fmt.Sprintf("%s%02d", prefix, index))
		}
	}
	slot := 1
	fixture, request := zzFixture(t, hosts, 40<<10, &slot, permits, func(_ int, slice execution.InputSlice) bool {
		return cutBelow(slice, "z") && !cutBelow(slice, "zz") && !restOf(slice, "zz")
	})
	return fixture, request, watchHeld(t, fixture)
}

// Eight prefixes under "zz" let go for their size, the Slot reading four
// slices at once: several read last with no room for their split are held,
// at times two at once, a read ahead out. Each held slice is the dispatch's
// alone, its consumer free for the slices out, and each is judged again once
// they land - split, or the Slot refused for its leaves - before the Slot
// ends: held on their consumers, nothing was free to take the read ahead,
// and the Slot was held to its deadline; held slices counted out to each
// other, none is judged again, and the Slot leaves them to be read again on
// its own stream. Two held at once or one is how the consumers' reads come
// back, so the Slot is read twelve times.
func TestSlicesHeldAtTwoConsumersAreJudgedAgainOnceTheSlicesOutLand(t *testing.T) {
	prefixes := []string{"zzs", "zzt", "zzu", "zzv", "zzw", "zzx", "zzy", "zzz"}
	twice := 0
	for round := 1; round <= 12; round++ {
		fixture, request, watch := heldFixture(t, prefixes, 16)
		ctx := testwait.Context(t)
		first := len(fixture.source.calls)
		result, err := fixture.coordinator.Execute(ctx, request)
		watch.mu.Lock()
		most, held, again := watch.most, slices.Clone(watch.held), watch.again
		watch.mu.Unlock()
		if most >= 2 {
			twice++
		}
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("round %d: the Slot was held to its deadline (held %v, at most %d at once): result=%+v err=%v",
				round, held, most, result, err)
		}
		if reason, refused := worker.InputSliceRefusal(err); refused {
			if reason != contract.ReasonInputSliceLeavesExhausted {
				t.Fatalf("round %d: the Slot refused %s, want split or refused for its leaves", round, reason)
			}
			continue
		}
		if err != nil || !result.Completed {
			t.Fatalf("round %d: Execute() result=%+v err=%v, want the Slot completed or refused for its leaves", round, result, err)
		}
		if again != len(held) {
			t.Fatalf("round %d: held %v, %d judged again (at most %d at once): the Slot completed with slices held unjudged",
				round, held, again, most)
		}
		readEveryHostOnce(t, fixture, first, fmt.Sprintf("round %d", round))
	}
	t.Logf("two held at once in %d rounds of 12", twice)
}

// While a slice is held for the slices out to land, no slice is handed but
// one whose read ahead is out, and none is read ahead: what it waits for is
// what was out as it was held, and no read begins until it is judged again.
// Here a slice read last is held with the next in flight and more pending
// behind it, and the Slot reads two slices at once: none of those is handed
// as the one in flight lands.
func TestASliceHeldBeginsNoReadUntilItIsJudgedAgain(t *testing.T) {
	fixture, request, watch := heldFixture(t, []string{"zzw", "zzx", "zzy", "zzz"}, 0)
	if assertHeldBeganNoRead(t, fixture, request, watch) == 0 {
		t.Fatal("fixture: no slice held")
	}
}

// The same with reads ahead, and a slice consumed coming back as one waits:
// the Slot reads four slices at once, and the read of zzv's last child - cut
// by its hosts' ends past 7, handed just before zzw is read last - is held
// until a slice is held, so it is out as zzw is judged and comes back
// consumed while zzw waits, the reads ahead of zzx and zzy out and zzz
// pending behind them: zzz is not read ahead then. Whether a read ahead had
// a place to begin in by then is how the reads come back, so the Slot is
// read until a slice was held in eight of its rounds: in a few, by the order
// the reads come back in, every slice has room for its split.
func TestASliceHeldReadsNoneAheadUntilItIsJudgedAgain(t *testing.T) {
	const want, most = 8, 24
	holding := 0
	for round := 1; holding < want; round++ {
		if round > most {
			t.Fatalf("a slice was held in %d rounds of %d, want %d", holding, most, want)
		}
		fixture, request, watch := heldFixture(t, []string{"zzv", "zzw", "zzx", "zzy", "zzz"}, 16)
		holdLastChildUntilHeld(t, fixture, watch, "zzv", "[^0-7]")
		if assertHeldBeganNoRead(t, fixture, request, watch) > 0 {
			holding++
		}
		// A case about reads ahead that saw none handed says nothing of them.
		watch.mu.Lock()
		ahead := watch.handedAhead
		watch.mu.Unlock()
		if ahead == 0 {
			t.Fatalf("round %d: no read ahead handed out; the case reads four slices at once and has to", round)
		}
	}
}

// holdLastChildUntilHeld holds the read of prefix's child cut by its values'
// ends past ends until a slice is held for the slices out to land (watch's),
// or the Slot stands still for a second, no read handed and none begun: with
// none to hold, its other consumer waits for this read, and nothing else is
// to come.
func holdLastChildUntilHeld(t *testing.T, fixture *slicedFixture, watch *heldWatch, prefix, ends string) {
	t.Helper()
	watch.mu.Lock()
	watch.firstHeld = make(chan struct{})
	held := watch.firstHeld
	watch.mu.Unlock()
	fixture.source.hold = func(ctx context.Context, slice execution.InputSlice) {
		if len(slice.Conditions) != 2 || slice.Conditions[0].Pattern != "^"+prefix+"(?s:.*)$" ||
			slice.Conditions[1].Negated || slice.Conditions[1].Pattern != "^(?s:.*)"+ends+"$" {
			return
		}
		reads := func() int {
			watch.mu.Lock()
			defer watch.mu.Unlock()
			return watch.handed + watch.begun
		}
		for before := reads(); ; {
			select {
			case <-held:
				return
			case <-ctx.Done():
				return
			case <-time.After(time.Second): // fixed-wait: how long a Slot that reads nothing more is given; let go early, the round holds none and another is read
			}
			now := reads()
			if now == before {
				return
			}
			before = now
		}
	}
}

// assertHeldBeganNoRead reads the Slot, and returns how many slices it held.
func assertHeldBeganNoRead(t *testing.T, fixture *slicedFixture, request execution.SlotExecutionRequest, watch *heldWatch) int {
	t.Helper()
	ctx := testwait.Context(t)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(ctx, request)
	watch.mu.Lock()
	held, began, handed := slices.Clone(watch.held), slices.Clone(watch.began), slices.Clone(watch.handedHeld)
	watch.mu.Unlock()
	if len(handed) > 0 {
		t.Fatalf("reads handed out while a slice was held, by the slice held: %v (held %v; begun meanwhile %v)", handed, held, began)
	}
	if len(began) > 0 {
		t.Logf("reads handed before a slice was held began while it was held, by the slice held: %v (held %v)", began, held)
	}
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed", result, err)
	}
	readEveryHostOnce(t, fixture, first, "the Slot")
	return len(held)
}

// A slice held for its size is split, judged again, as its read sampled it:
// by its values' ends, as a sibling not held, split as it was read in the
// same Slot, is - the hosts under each prefix the same twelve ends. Its read
// let go as it was first judged, the sample is the one it was held with.
// Which of the three is held is how the consumers' reads come back: each
// held is compared with one that was not.
func TestASliceHeldForItsSizeIsSplitAsItsReadSampledIt(t *testing.T) {
	prefixes := []string{"zzx", "zzy", "zzz"}
	fixture, request, watch := heldFixture(t, prefixes, 0)
	ctx := testwait.Context(t)
	first := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(ctx, request)
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed", result, err)
	}
	watch.mu.Lock()
	held := slices.Clone(watch.held)
	watch.mu.Unlock()
	cuts := func(prefix string) []string {
		var out []string
		for _, call := range fixture.source.calls[first:] {
			if len(call.slice.Conditions) == 2 && call.slice.Conditions[0].Pattern == "^"+prefix+"(?s:.*)$" {
				condition := call.slice.Conditions[1]
				out = append(out, fmt.Sprintf("%v %s", condition.Negated, condition.Pattern))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	var sibling string
	for _, prefix := range prefixes {
		if !slices.Contains(held, prefix) && len(cuts(prefix)) > 0 {
			sibling = prefix
			break
		}
	}
	if len(held) == 0 || sibling == "" {
		t.Fatalf("fixture: held %v, want a slice held and a sibling split as it was read", held)
	}
	want := cuts(sibling)
	for _, prefix := range held {
		if got := cuts(prefix); !slices.Equal(got, want) {
			t.Fatalf("%s held, split into %v; %s, not held, into %v: want the cut its read sampled", prefix, got, sibling, want)
		}
	}
}
