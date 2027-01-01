// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// partsWorld is one storage and the processes that read it, one after another,
// an hour of it as long as the test says.
type partsWorld struct {
	t     *testing.T
	store *rankingStore
	at    time.Time
	free  *partPermits
	mu    sync.Mutex
}

func newPartsWorld(t *testing.T, store *rankingStore) *partsWorld {
	return &partsWorld{t: t, store: store, at: time.Unix(earlierEvaluation+30, 0), free: permitsOf(3)}
}

func (world *partsWorld) now() time.Time {
	world.mu.Lock()
	defer world.mu.Unlock()
	return world.at
}

func (world *partsWorld) pass(some time.Duration) {
	world.mu.Lock()
	defer world.mu.Unlock()
	world.at = world.at.Add(some)
}

// process is one that has read nothing yet.
func (world *partsWorld) process() *Client {
	return world.store.serve(world.t).WithNow(world.now).WithParts(world.free.take, nil)
}

// after is one that takes the Query Group over from last, by its ledger.
func (world *partsWorld) after(last *Client) *Client {
	world.t.Helper()
	ledger, err := json.Marshal(last.HandOverParts("group"))
	if err != nil {
		world.t.Fatal(err)
	}
	var handed []PartsHandover
	if err := json.Unmarshal(ledger, &handed); err != nil {
		world.t.Fatal(err)
	}
	next := world.process()
	next.TakeOverParts("group", handed)
	return next
}

// round is the formal read of the round now is in, and how many requests it
// and what was beside it sent for parts and for the whole query.
func (world *partsWorld) round(client *Client) (answered bool, parts, whole int) {
	world.t.Helper()
	back := (earlierEvaluation + 30 - world.now().Unix()) / 60
	got, completion, asked := world.store.round(world.t, client, func(attempt *execution.QueryAttempt) { attempt.Spec = rankedSpec(world.t, back) })
	for _, body := range asked {
		if conditionsOf(world.t, body) == "" {
			whole++
		} else {
			parts++
		}
	}
	if answered = completion.Completeness == execution.CompletenessFull; answered {
		if want := answeredWhole(world.t, world.store, back); !reflect.DeepEqual(timeless(got), want) {
			world.t.Errorf("round %d:\n got %v\nwant %v", -back, got, want)
		}
	}
	return answered, parts, whole
}

// partsAsked is the parts an answered round asked for.
func (world *partsWorld) partsAsked(client *Client) (parts []string) {
	world.t.Helper()
	if answered, _, _ := world.round(client); !answered {
		world.t.Fatal("the round is not answered")
	}
	world.store.mu.Lock()
	defer world.store.mu.Unlock()
	for _, body := range world.store.bodies {
		if part := conditionsOf(world.t, body); part != "" {
			parts = append(parts, part)
		}
	}
	slices.Sort(parts)
	return parts
}

// The next owner of a Query Group reads its query in the parts the last one did
// from its first round, and says so before it. A part refused then is cut, and
// the others are as they were, for the owner after it too, whose values listed
// since change none. One handed nothing learns it again.
func TestTheNextOwnerReadsAQueryInThePartsOfTheLast(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 400, listless: true}
	world := newPartsWorld(t, store)
	first := world.process()
	for _, want := range [][3]int{{0, 0, 1}, {1, 11, 1}} {
		if answered, parts, whole := world.round(first); answered != (want[0] == 1) || parts != want[1] || whole != want[2] {
			t.Fatalf("the first process asked %d parts and %d whole, answered %t", parts, whole, answered)
		}
		world.pass(time.Minute)
	}
	other := world.after(first)
	if reading, want := other.PartsReadings()["group"], (PartsReading{Of: 11}); reading != want {
		t.Errorf("before its first round the next process says %+v, want %+v", reading, want)
	}
	before := world.partsAsked(other)
	if len(before) != 11 {
		t.Errorf("the next process asked %d parts, want its first round in the 11 of the last", len(before))
	}
	if answered, parts, whole := world.round(world.process()); answered || parts != 0 || whole != 1 {
		t.Errorf("one handed nothing asked %d parts and %d whole, answered %t", parts, whole, answered)
	}
	if handed := other.HandOverParts("another"); len(handed) != 0 {
		t.Errorf("a Query Group that does not read the query is handed over %+v", handed)
	}

	store.listless = false
	store.weigh = heavier("3", 12)
	world.pass(time.Minute)
	next := world.after(other)
	if answered, _, _ := world.round(next); answered {
		t.Fatal("a round with a part too large is answered")
	}
	world.pass(time.Minute)
	after := world.partsAsked(next)
	for _, part := range before {
		if !strings.HasPrefix(part, "req^.*[3]$") && !slices.Contains(after, part) {
			t.Errorf("%q is no more read as it was once another was cut, of %v", part, after)
		}
	}
	if len(after) <= len(before) {
		t.Errorf("%d parts are read after %d, want more", len(after), len(before))
	}
	last := world.after(next)
	for round := range 2 {
		world.pass(time.Minute)
		if asked := world.partsAsked(last); !slices.Equal(asked, after) {
			t.Errorf("round %d of the process after is read in %d parts, want the %d handed over", round, len(asked), len(after))
		}
	}
}

// What a query waited out is known to be goes to the next owner: that this
// may have been its storage, and nothing at all while it is not known to be too
// large.
func TestWhatIsKnownOfAQueryWaitedOutIsHandedOver(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 1 << 30}
	world := newPartsWorld(t, store)
	world.free = permitsOf(0)
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if conditions == "" {
			return http.StatusGatewayTimeout, "", 0
		}
		return 0, "", 0
	}
	first := world.process()
	for range 2 {
		world.round(first)
		world.pass(time.Minute)
	}
	if handed := first.HandOverParts("group"); len(handed) != 0 {
		t.Fatalf("a query on trial is handed over: %+v", handed)
	}
	world.round(first)
	world.pass(time.Minute)
	world.free = permitsOf(3)
	next := world.after(first)
	if answered, parts, whole := world.round(next); !answered || parts != 11 || whole != 1 {
		t.Errorf("the next process asked %d parts and %d whole, answered %t; want it read whole beside its first round", parts, whole, answered)
	}
	world.pass(time.Minute)
	if _, _, whole := world.round(world.after(next)); whole != 0 {
		t.Errorf("once it was not answered whole beside a round it is asked so %d times by a process after, want in a day", whole)
	}
}

// A query too large in some hours of the day is tried whole at one of them: a
// day after it was last not answered so, whichever process reads it then, and
// beside the first round it is answered in. Answered then, it is read whole.
func TestAQueryIsReadWholeAgainOnceItIsAnsweredADayLater(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 400}
	world := newPartsWorld(t, store)
	process := world.process()
	world.round(process)
	var tries []int
	for hour := 1; hour <= 80; hour++ {
		world.pass(time.Hour)
		// Too large from the hour it was cut in for three, on the first days.
		if store.samples = 1 << 30; hour < 50 && hour%24 <= 3 {
			store.samples = 400
		}
		if hour == 30 {
			process = world.after(process)
		}
		answered, parts, whole := world.round(process)
		if !answered {
			t.Fatalf("hour %d is not answered", hour)
		}
		if parts == 0 {
			if want := []int{1, 25, 49, 73}; !slices.Equal(tries, want) || hour != 74 {
				t.Errorf("read whole at hours %v and by the rounds from hour %d, want %v and 74", tries, hour, want)
			}
			return
		}
		if whole > 0 {
			tries = append(tries, hour)
		}
	}
	t.Fatalf("still read in parts after eighty hours, whole at %v", tries)
}

// A query waited out while its storage was slow for two rounds is read whole
// again as soon as it is seen to be answered so, and its parts are not handed over; and
// so is one refused while its storage was in a state to refuse it. The second
// time it stays in parts: it is of the size the storage answers now and then.
func TestAQueryItsStorageDidNotAnswerForAWhileIsNotReadInPartsForLong(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		rounds int
	}{
		"waited out": {status: http.StatusGatewayTimeout, rounds: 2},
		"refused":    {status: http.StatusBadRequest, body: samplesRefused, rounds: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 1 << 30}
			world := newPartsWorld(t, store)
			process := world.process()
			unwell := func() {
				t.Helper()
				store.refuse = func(string) (int, string, time.Duration) { return test.status, test.body, 0 }
				for range test.rounds {
					world.round(process)
					world.pass(time.Minute)
				}
				store.refuse = nil
			}
			unwell()
			if answered, parts, whole := world.round(process); !answered || parts != 11 || whole != 1 {
				t.Fatalf("the round after asked %d parts and %d whole, answered %t", parts, whole, answered)
			}
			world.pass(time.Minute)
			if answered, parts, whole := world.round(process); !answered || parts != 0 || whole != 1 || len(process.HandOverParts("group")) != 0 {
				t.Errorf("the next asked %d parts and %d whole, answered %t with %d handed over; want it whole", parts, whole, answered, len(process.HandOverParts("group")))
			}
			world.pass(time.Minute)
			unwell()
			for round := range 3 {
				if answered, parts, whole := world.round(process); !answered || parts != 11 || whole != 0 {
					t.Errorf("cut again, round %d asked %d parts and %d whole, answered %t; want it in parts", round, parts, whole, answered)
				}
				world.pass(time.Minute)
			}
		})
	}
}

// The read of the whole query gives its permit back to a query that waits, and
// is made again then: it is no answer and no refusal.
func TestAReadOfTheWholeQueryGivesWayToOneThatWaits(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 400}
	world := newPartsWorld(t, store)
	process := world.process()
	world.round(process)
	store.samples = 1 << 30
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if conditions == "" {
			close(world.free.yields)
			return 0, "", time.Minute
		}
		return 0, "", 0
	}
	world.pass(24 * time.Hour)
	began := time.Now()
	if answered, _, whole := world.round(process); !answered || whole != 1 || time.Since(began) > partsWholeWithin/2 {
		t.Fatalf("the round asked the whole query %d times in %s, answered %t", whole, time.Since(began), answered)
	}
	if free := len(world.free.free); free != 3 {
		t.Errorf("%d permits are back, want three", free)
	}
	store.refuse, world.free.yields = nil, make(chan struct{})
	world.pass(time.Minute)
	if _, _, whole := world.round(process); whole != 1 {
		t.Errorf("the next round asked the whole query %d times, want once", whole)
	}
}
