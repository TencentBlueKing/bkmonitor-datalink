// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package historystore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
)

// storage is a query's storage under a clock: a value a minute, the minute's
// number; it refuses a window that ended longer ago than readable, and what
// arrives later than a window's own end is there only from then on.
type storage struct {
	mu       sync.Mutex
	now      time.Time
	readable time.Duration
	arrives  time.Duration
	// late is how much later than its minute's end a series' value is there,
	// in place of arrives, and part what there is of it until then of a
	// hundred: none is a series not there.
	late     func(at int64, index int) time.Duration
	part     int64
	series   int
	moving   bool           // another set of series every minute
	partial  bool           // part of what was asked is all it reads
	shifted  int64          // seconds its points are off the times asked
	down     bool           // it answers that it has no answer
	lost     bool           // its answer does not come
	tires    time.Duration  // from how long after a window on it has no answer for it
	together sync.WaitGroup // reads that wait for each other to begin
	waiting  int
	reads    []int64       // the ends of the windows read
	given    time.Duration // how long the last read had
}

func (storage *storage) clock() time.Time {
	storage.mu.Lock()
	defer storage.mu.Unlock()
	return storage.now
}

func (storage *storage) read(ctx context.Context, spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	storage.mu.Lock()
	now, readable, arrives, count, moving := storage.now, storage.readable, storage.arrives, storage.series, storage.moving
	storage.reads = append(storage.reads, spec.LogicalWindow.End)
	if until, bounded := ctx.Deadline(); bounded {
		storage.given = time.Until(until)
	}
	waits := storage.waiting > 0
	if waits {
		storage.waiting--
		storage.together.Done()
	}
	storage.mu.Unlock()
	if waits {
		storage.together.Wait()
	}
	completion := execution.ProviderCompletion{PhysicalQuery: spec.Digest, Completeness: execution.CompletenessFull, DataState: execution.DataStateData}
	if now.Sub(time.Unix(spec.LogicalWindow.End, 0)) > readable {
		completion.Completeness, completion.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
		completion.RouteFacts.Attempts = []execution.RouteAttemptFact{{Rejection: &execution.ProviderRejection{Class: execution.RejectionClassVMSampleLimit}}}
		return completion, nil
	}
	if storage.lost {
		return execution.ProviderCompletion{}, errors.New("no answer")
	}
	if storage.down || storage.tires != 0 && now.Sub(time.Unix(spec.LogicalWindow.End, 0)) >= storage.tires {
		completion.Completeness, completion.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
		return completion, nil
	}
	if storage.partial {
		completion.Completeness = execution.CompletenessPartial
	}
	for index := range count {
		var records []contract.CanonicalRecordV2
		for at := spec.AcceptedRange.Start; at < spec.AcceptedRange.End; at += spec.PlanFacts.StepMillis / 1000 {
			value, due := at/60, arrives
			if storage.late != nil {
				due = storage.late(at, index)
			}
			if now.Before(time.Unix(at+60, 0).Add(due)) {
				if storage.late != nil && storage.part == 0 {
					continue
				}
				value = value * max(storage.part, 1) / 100 // what had arrived so far
				if storage.late == nil {
					value = at / 60 / 2
				}
			}
			identity := int64(index) + 256
			if moving {
				identity += at
			}
			records = append(records, contract.CanonicalRecordV2{SourceTime: at + storage.shifted, BusinessID: "2",
				DimensionIdentity: contract.DimensionIdentityV2{Digest: string(series(strconv.FormatInt(identity, 16)))},
				Values:            map[string]json.RawMessage{"value": json.RawMessage(strconv.FormatInt(value, 10))}})
		}
		if len(records) == 0 {
			continue
		}
		if err := sink.ConsumeProviderSeries(ctx, execution.ProviderSeriesBatch{PhysicalQuery: spec.Digest, Dataset: execution.NewDataset(records)}); err != nil {
			return completion, err
		}
	}
	return completion, nil
}

func windowEnding(t *testing.T, end int64) Window {
	t.Helper()
	return windowOf(t, end, 1)
}

// windowOf is the window of steps minutes a Slot of as many reads.
func windowOf(t *testing.T, end, steps int64) Window {
	t.Helper()
	return windowBy(t, end, steps, time.Minute)
}

// windowBy is the window of steps points, each step after the last.
func windowBy(t *testing.T, end, steps int64, step time.Duration) Window {
	t.Helper()
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderUQ, ProviderRouteRef: "uq-main",
		TenantID: "tenant", BusinessID: "2", SpaceScope: "bkcc__2", QueryList: []execution.QueryClause{{DataSource: "bkmonitor",
			TableID: "system.cpu", FieldName: "usage", ReferenceName: "a", Driver: "influxdb", TimeField: "time",
			Functions: []execution.QueryFunction{{Method: "sum"}}, TimeAggregation: execution.QueryFunction{Method: "sum", Window: "60s"}}},
		MetricMerge: "a", StepMillis: step.Milliseconds(), AlignmentMillis: step.Milliseconds(), Timezone: "UTC",
		Normalization: execution.DatasetNormalizationSpec{DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("a", 64),
			NormalizationDigest: strings.Repeat("b", 64), IdentityFields: []string{"host"}, SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
			SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
			SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
			ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value",
			ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: "uq-threshold-normalization-v1"}})
	if err != nil {
		t.Fatal(err)
	}
	window := execution.QueryWindow{Start: end - steps*int64(step/time.Second), End: end}
	spec, err := execution.BuildPhysicalQuerySpec(execution.PhysicalQuerySpec{PlanFacts: facts, LogicalWindow: window,
		ProviderRange: facts.RequestRange(window), AcceptedRange: facts.RequestRange(window), RequiredColumns: []string{"value"}})
	if err != nil {
		t.Fatal(err)
	}
	return Window{Query: testQuery, Spec: spec, Interval: time.Duration(steps) * step}
}

// worker is one process's keeper over storage, with what it is told of the
// group's arrival and of the Redis' room.
type worker struct {
	*Keeper
	storage  *storage
	arrived  time.Duration
	measured bool
	arriving bool // when it was measured, the data was arriving still
	room     bool
	roomAt   func(time.Time) bool // room, when it is not nil
	// asked is the room asked for last, firstAsked before any point was kept:
	// windows settled side by side ask for theirs at once.
	mu         sync.Mutex
	asked      uint64
	firstAsked uint64
	refused    string
}

func newWorkerOf(t *testing.T, store *Store, storage *storage) *worker {
	t.Helper()
	held := &worker{storage: storage, arrived: time.Minute, measured: true, room: true}
	keeper, err := NewKeeper(Options{Store: store, Now: storage.clock, Read: storage.read,
		Permit: func() (func(), <-chan struct{}, string) { return func() {}, make(chan struct{}), held.refused },
		ArrivedBy: func(execution.QueryGroupIdentity) (Arrival, bool) {
			return Arrival{Past: held.arrived, At: storage.clock(), Confirmed: !held.arriving}, held.measured
		},
		Room: func(_ context.Context, bytes uint64) (bool, error) {
			held.mu.Lock()
			defer held.mu.Unlock()
			if held.asked = bytes; held.firstAsked == 0 {
				held.firstAsked = bytes
			}
			if held.roomAt != nil {
				return held.roomAt(storage.clock()), nil
			}
			return held.room, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	held.Keeper = keeper
	return held
}

// dayBack is what a year-on-year comparison a day back reads at a Slot.
func dayBack(slot int64) Refusal {
	return Refusal{Query: testQuery, Times: []int64{slot - 60 - 86400}, Furthest: 86400*time.Second + time.Minute}
}

// slots runs the worker's Slots from and to minutes after start: each reads
// its window, has its history refused, and the windows come due.
func (held *worker) slots(t *testing.T, start time.Time, from, to int) {
	t.Helper()
	for minute := from; minute < to; minute++ {
		slot := start.Add(time.Duration(minute) * time.Minute)
		held.storage.mu.Lock()
		held.storage.now = slot
		held.storage.mu.Unlock()
		held.Refused(context.Background(), dayBack(slot.Unix()))
		held.Current(windowEnding(t, slot.Unix()))
		held.Step(context.Background())
	}
}

// missing is the minutes from and to after start whose settled point is not
// kept, or is not the minute's whole value.
func missing(t *testing.T, store *Store, start time.Time, from, to int) []int {
	t.Helper()
	var times []int64
	for minute := from; minute < to; minute++ {
		times = append(times, start.Add(time.Duration(minute-1)*time.Minute).Unix())
	}
	points, _ := read(t, store, testQuery, times...)
	var absent []int
	for index, at := range times {
		if point, held := points[at]; !held || point[series("100")] != (Value{Number: float64(at / 60)}) {
			absent = append(absent, from+index)
		}
	}
	return absent
}

func startOfTest() time.Time { return time.Now().UTC().Truncate(time.Hour) }

// From the first refusal on, every window is settled ten minutes after its end,
// as what had then arrived, and read once more eight minutes later; a query
// whose history is read is not.
func TestWindowsAreSettledFromTheFirstRefusalOn(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, arrives: 5 * time.Minute, series: 2})
	start := startOfTest()
	held.storage.now = start
	held.Current(windowEnding(t, start.Unix()))
	held.Step(context.Background())
	if len(held.storage.reads) != 0 {
		t.Fatalf("windows %v were settled before any history was refused", held.storage.reads)
	}
	held.slots(t, start, 1, 41)
	if absent := missing(t, store, start, 1, 30); len(absent) != 0 {
		t.Fatalf("minutes %v are not settled whole", absent)
	}
	seen := map[int64]int{}
	for _, end := range held.storage.reads {
		seen[end]++
	}
	for minute := 1; minute <= 30; minute++ {
		want := 1
		if minute <= 22 {
			want = 2
		}
		if end := start.Add(time.Duration(minute) * time.Minute).Unix(); seen[end] != want {
			t.Errorf("the window that ended %d minutes in was read %d times by the fortieth, want %d", minute, seen[end], want)
		}
	}
	if rechecked, doubted := held.Rechecks(); rechecked[RecheckSame] != 17+22 || doubted[DoubtPoints]+doubted[DoubtValues] != 0 {
		t.Errorf("rechecked = %v, doubted = %v; want the same found of those and of the seventeen before that were settled within eighteen minutes, and nothing taken back",
			rechecked, doubted)
	}
	// What the comparison is then answered: the day's point, by its time.
	at := start.Add(5 * time.Minute).Unix()
	answered := pointsOf(t, held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{at}, Furthest: 24 * time.Hour}))
	if point := answered[at]; len(point) != 2 || point[series("101")] != (Value{Number: float64(at / 60)}) {
		t.Fatalf("Refused() = %v, want the two series' settled values", answered)
	}
}

// A window of a query read in parts is given what those take, one read whole
// the thirty seconds a settling read has.
func TestAWindowReadInPartsIsGivenTheirTime(t *testing.T) {
	for _, test := range []struct {
		name        string
		least, want time.Duration
	}{{"whole", 0, 30 * time.Second}, {"in parts", 2 * time.Minute, 2 * time.Minute}} {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, arrives: 5 * time.Minute, series: 1})
			held.Keeper.options.LeastForLater = func(execution.QueryPlanFacts) time.Duration { return test.least }
			held.slots(t, startOfTest(), 1, 13)
			if given := held.storage.given; given > test.want || given < test.want-5*time.Second {
				t.Fatalf("a window's read was given %v, want %v", given, test.want)
			}
		})
	}
}

// A worker that stops and another that takes its place within ten minutes
// leave no point unsettled: the new one settles what the old had not. Away
// for longer than the storage reads back, what the storage no longer read
// when the new one came is missing, and nothing else is.
func TestATakeoverSettlesWhatTheWorkerBeforeHadNot(t *testing.T) {
	for _, test := range []struct {
		name                string
		away                int
		firstLost, lastLost int
	}{{"nine minutes away", 9, 0, -1}, {"an hour away", 60, 21, 70}} {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			shared := &storage{readable: 25 * time.Minute, arrives: time.Minute, series: 1}
			start := startOfTest()
			// The last Slot is the thirtieth minute's, which settles the
			// window that ended at the twentieth.
			newWorkerOf(t, store, shared).slots(t, start, 1, 31)
			back := 31 + test.away
			next := newWorkerOf(t, store, shared)
			next.slots(t, start, back, back+40)
			var want []int
			for minute := test.firstLost; minute <= test.lastLost; minute++ {
				want = append(want, minute)
			}
			if absent := missing(t, store, start, 1, back+25); !slices.Equal(absent, want) {
				t.Fatalf("minutes %v are not settled, want %v", absent, want)
			}
			if settled, _ := next.Stats(); settled[SettleBackfilled] == 0 || settled[SettleMissed] != 0 {
				t.Fatalf("settled = %v, want windows backfilled and none missed", settled)
			}
		})
	}
}

// A worker just come reads what the one before had not oldest first, as the
// oldest are the next the storage reads no longer: its first reads, as many
// as run side by side, are of the oldest windows it takes up.
func TestABacklogIsReadOldestFirst(t *testing.T) {
	store, _ := newTestStore(t)
	shared := &storage{readable: 25 * time.Minute, series: 1, waiting: readsAtOnce}
	shared.together.Add(readsAtOnce)
	held := newWorkerOf(t, store, shared)
	slot := startOfTest().Add(time.Hour)
	held.storage.now = slot
	held.Refused(context.Background(), dayBack(slot.Unix()))
	held.Current(windowEnding(t, slot.Unix()))
	held.Step(context.Background())
	var oldest []int64
	for index := range readsAtOnce {
		oldest = append(oldest, slot.Add(-ReadableFor+time.Duration(index)*time.Minute).Unix())
	}
	if len(shared.reads) <= readsAtOnce {
		t.Fatalf("%d windows were read, want more than run side by side", len(shared.reads))
	}
	if first := slices.Sorted(slices.Values(shared.reads[:readsAtOnce])); !slices.Equal(first, oldest) {
		t.Fatalf("the first reads are of the windows ending at %v, want the oldest, %v", first, oldest)
	}
}

// What is not whole, or cannot be read, is not settled, and each is counted
// as what it was: data still arriving past the settling read, an arrival
// nobody has measured, a storage that refuses the settling read too, reads a
// part, does not answer or answers for other times, and a Redis with no room.
func TestAWindowThatCannotBeSettledWholeIsNotSettled(t *testing.T) {
	for outcome, prepare := range map[string]func(*worker){
		SettleLate:       func(held *worker) { held.arrived = 12 * time.Minute },
		SettleUnmeasured: func(held *worker) { held.measured = false },
		SettleRefused:    func(held *worker) { held.storage.readable = 5 * time.Minute },
		SettleOverBudget: func(held *worker) { held.room = false },
		SettlePartial:    func(held *worker) { held.storage.partial = true },
		SettleUnreadable: func(held *worker) { held.storage.shifted = 30 },
		SettleFailed:     func(held *worker) { held.storage.down = true },
	} {
		t.Run(outcome, func(t *testing.T) {
			store, client := newTestStore(t)
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 3})
			prepare(held)
			held.slots(t, startOfTest(), 1, 31)
			settled, _ := held.Stats()
			keys, err := client.Keys(context.Background(), "test:hist:*[0-9]").Result()
			others := 0
			for _, other := range SettleOutcomes {
				if other != outcome {
					others += int(settled[other])
				}
			}
			if err != nil || settled[outcome] < 15 || others != 0 || len(keys) != 0 {
				t.Fatalf("settled = %v, days %v, %v; want every window %s and none kept", settled, keys, err, outcome)
			}
		})
	}
}

// How late the data comes is measured by whoever settles it, and a worker
// just come has not: it goes by what the one before measured, for a day at
// most, and what that one found too late is too late for it as well.
func TestATakeoverGoesByTheArrivalTheWorkerBeforeMeasured(t *testing.T) {
	for name, test := range map[string]struct {
		arrived time.Duration
		away    int
		outcome string
	}{
		"in time":   {time.Minute, 5, SettleOK},
		"late":      {12 * time.Minute, 5, SettleLate},
		"long gone": {time.Minute, 25 * 60, SettleUnmeasured},
	} {
		store, _ := newTestStore(t)
		shared := &storage{readable: 25 * time.Minute, series: 1}
		start := startOfTest()
		before := newWorkerOf(t, store, shared)
		before.arrived = test.arrived
		before.slots(t, start, 1, 31)
		next := newWorkerOf(t, store, shared)
		next.measured = false
		next.slots(t, start, 31+test.away, 71+test.away)
		settled, _ := next.Stats()
		for _, outcome := range SettleOutcomes {
			if others := outcome != test.outcome && outcome != SettleHeld && outcome != SettleBackfilled; others && settled[outcome] != 0 {
				t.Errorf("%s: settled = %v, want %s alone", name, settled, test.outcome)
			}
		}
		if settled[test.outcome] < 15 {
			t.Errorf("%s: settled = %v, want every window %s", name, settled, test.outcome)
		}
	}
}

// What the worker before knew is asked for until it is read: a store that did
// not answer the first refusal costs no more than the Slots it did not answer.
func TestATakeoverAsksAgainForWhatItCouldNotRead(t *testing.T) {
	store, client := newTestStore(t)
	shared := &storage{readable: 25 * time.Minute, series: 1}
	start := startOfTest()
	newWorkerOf(t, store, shared).slots(t, start, 1, 31)
	next := newWorkerOf(t, store, shared)
	next.measured = false
	broken := &failedAbout{}
	client.AddHook(broken)
	broken.failing.Store(true)
	next.slots(t, start, 36, 38)
	if broken.failed.Load() == 0 {
		t.Fatal("setup: nothing was refused")
	}
	broken.failing.Store(false)
	next.slots(t, start, 38, 71)
	if absent := missing(t, store, start, 1, 59); len(absent) != 0 {
		settled, _ := next.Stats()
		t.Fatalf("minutes %v are not settled, want all; settled = %v", absent, settled)
	}
}

// failedAbout fails the reads of what is known of a query beside its points.
type failedAbout struct {
	failing atomic.Bool
	failed  atomic.Int64
}

func (hook *failedAbout) BeforeProcess(ctx context.Context, command redis.Cmder) (context.Context, error) {
	if args := command.Args(); hook.failing.Load() && command.Name() == "hmget" && strings.HasSuffix(fmt.Sprint(args[1]), ":about") {
		hook.failed.Add(1)
		return ctx, errors.New("no answer")
	}
	return ctx, nil
}

func (hook *failedAbout) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (hook *failedAbout) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (hook *failedAbout) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

// Data found still arriving is not known to be whole at any moment yet: its
// windows wait for the sample that says, and are settled then. A query's
// first point is when its store begins, not its first refusal.
func TestWindowsWaitWhileTheDataIsFoundStillArriving(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.arriving = true
	held.slots(t, start, 1, 15) // the first four windows are due
	settled, _ := held.Stats()
	if reading := held.Readings()[testQuery]; !reading.Since.IsZero() || !reading.ServesFrom.IsZero() || settled[SettleOK]+settled[SettleBackfilled] != 0 {
		t.Fatalf("settled = %v and the store is at %+v, want nothing kept and no beginning", settled, reading)
	}
	held.arriving = false
	held.slots(t, start, 15, 41)
	if absent := missing(t, store, start, 1, 30); len(absent) != 0 {
		t.Fatalf("minutes %v are not settled, want all", absent)
	}
	if reading, want := held.Readings()[testQuery], start.Add(15*time.Minute); !reading.Since.Equal(want) || !reading.ServesFrom.Equal(want.Add(24*time.Hour+time.Minute)) {
		t.Fatalf("the store is at %+v, want it begun at %v, with its first point", reading, want)
	}
}

// Room is asked for all a query will come to hold before the first point is
// kept - three series a minute for the day it compares with and the two its
// points outlive it - and for the day being written once it holds the rest;
// and again when its points come to more series than room was found for, which
// a Redis with none for them then keeps none of.
func TestRoomIsAskedForWhatAQueryWillComeToHold(t *testing.T) {
	near := func(asked uint64, series, days int) bool {
		least := uint64(series * days * 1440 * 8)
		return asked >= least && asked <= least*3/2
	}
	store, _ := newTestStore(t)
	shared := &storage{readable: 25 * time.Minute, series: 3}
	held := newWorkerOf(t, store, shared)
	start := startOfTest()
	held.slots(t, start, 1, 21)
	if !near(held.asked, 3, 3) {
		t.Fatalf("room was asked for %d bytes at first, want three series for three days", held.asked)
	}

	held.room, held.asked = false, 0
	held.slots(t, start, 21, 31)
	if held.asked != 0 {
		t.Fatalf("room was asked for %d bytes again the same day, for the same series", held.asked)
	}
	shared.series = 30
	held.slots(t, start, 31, 41)
	if !near(held.asked, 30, 3) {
		t.Fatalf("with ten times the series, room was asked for %d bytes, want thirty for three days", held.asked)
	}
	settled, _ := held.Stats()
	if settled[SettleStopped] < 5 || settled[SettleOverBudget] != 0 {
		t.Fatalf("settled = %v, want the windows of thirty series kept out, of a query that had room", settled)
	}

	held.room = true
	shared.series = 3
	held.slots(t, start, 10*24*60+1, 10*24*60+21)
	if !near(held.asked, 3, 1) {
		t.Fatalf("holding all it compares with, room was asked for %d bytes, want the day being written", held.asked)
	}
}

// The Redis is used by every process, and says what is used when it is asked:
// a query asks each hour, whether it was told there is room or none, and at no
// window between. So with a use about the share, its answer another each time,
// points begin and stop being kept no more than once an hour, and what is not
// kept is counted apart from a query that never had room.
func TestRoomIsAskedForEveryHour(t *testing.T) {
	const day = 24 * 60
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 3})
	start := startOfTest()
	var asks []time.Time
	held.roomAt = func(at time.Time) bool {
		asks = append(asks, at)
		return len(asks)%2 == 0
	}
	kept, changes, before, neverHad := false, 0, uint64(0), uint64(0)
	for minute := 1; minute <= day; minute++ {
		held.slots(t, start, minute, minute+1)
		settled, _ := held.Stats()
		if len(asks) < 2 {
			neverHad = settled[SettleOverBudget]
		}
		if minute < 60 && settled[SettleOK]+settled[SettleBackfilled]+settled[SettleStopped] != 0 {
			t.Fatalf("minute %d: %v, want nothing kept, nor counted stopped, before there was room", minute, settled)
		}
		if now := settled[SettleOK]; minute > 12 && (now != before) != kept {
			kept, changes = !kept, changes+1
		} else if minute > 12 && minute%60 == 45 && settled[SettleOK]+settled[SettleOverBudget]+settled[SettleStopped] == 0 {
			t.Fatalf("minute %d: no window is settled at all", minute)
		}
		before = settled[SettleOK]
	}
	if len(asks) < 20 || len(asks) > 24 {
		t.Errorf("room was asked for %d times in a day, want once an hour", len(asks))
	}
	for index := range asks[1:] {
		if waited := asks[index+1].Sub(asks[index]); waited < time.Hour {
			t.Errorf("room was asked for again %v later, want an hour", waited)
		}
	}
	if changes < 20 || changes > 24 {
		t.Errorf("the points stopped or began to be kept %d times in a day, want once an hour: the case tests nothing, or it is not bounded", changes)
	}
	settled, _ := held.Stats()
	if neverHad < 50 || settled[SettleOverBudget] != neverHad || settled[SettleStopped] < 600 {
		t.Errorf("settled = %v, want over budget the %d windows before there first was room, and stopped the hours after one of room", settled, neverHad)
	}
}

// A query whose series come and go takes more than its values, and room is
// asked for what its points are found to take: here a roster at every one.
func TestRoomIsAskedForTheRostersAQueryIsFoundToTake(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 3, moving: true})
	start := startOfTest()
	held.slots(t, start, 1, 121)
	values := uint64(3 * 3 * 1440 * pointBytes)
	if held.firstAsked < values || held.firstAsked > values*5/4 {
		t.Fatalf("room was asked for %d bytes before any point was kept, want the values' %d", held.firstAsked, values)
	}
	if whole := uint64(3 * 3 * 1440 * (pointBytes + seriesBytes)); held.asked < whole*3/4 || held.asked > whole*5/4 {
		t.Fatalf("with a roster a point, room was asked for %d bytes, want near %d", held.asked, whole)
	}
}

// Two strategies ask one query a day back and a week back. Each is answered
// from the one set of points, whichever is heard first.
func TestTwoComparisonsOfOneQueryReadTheSamePoints(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.slots(t, start, 1, 21)
	at := start.Add(5 * time.Minute).Unix()
	for _, back := range []time.Duration{24 * time.Hour, week, 24 * time.Hour} {
		held.storage.now = time.Unix(at+60, 0).Add(back)
		answered := pointsOf(t, held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{at}, Furthest: back + time.Minute}))
		if point := answered[at]; point[series("100")] != (Value{Number: float64(at / 60)}) {
			t.Fatalf("%v back: Refused() = %v, want the settled point", back, answered)
		}
	}
	if state := held.queries[testQuery]; state.furthest != week+time.Minute {
		t.Fatalf("kept for %v, want for the week", state.furthest)
	}
}

// A Slot every five minutes over points a minute apart: each of its window's
// points is kept at its own time, and a comparison reads the ones it asks.
func TestAWindowOfSeveralPointsKeepsEachAtItsOwnTime(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	for minute := int64(5); minute <= 60; minute += 5 {
		slot := start.Unix() + minute*60
		held.storage.now = time.Unix(slot, 0)
		held.Refused(context.Background(), dayBack(slot))
		held.Current(windowOf(t, slot, 5))
		held.Step(context.Background())
	}
	var times []int64
	for minute := range int64(45) {
		times = append(times, start.Unix()+minute*60)
	}
	points, corrupt := read(t, store, testQuery, times...)
	for _, at := range times {
		if points[at][series("100")] != (Value{Number: float64(at / 60)}) {
			t.Errorf("the point %d minutes in is %v, want its own value", (at-start.Unix())/60, points[at])
		}
	}
	if len(points) != len(times) || corrupt != 0 {
		t.Fatalf("%d points held, %d corrupt, want %d", len(points), corrupt, len(times))
	}
}

// An outage of five minutes, of the storage, of the way to it or of the Redis,
// leaves no point unsettled: a window whose read was not answered or whose
// points were not written is tried again while the storage still reads it.
// While it lasts the query is read once a minute, not once for each window that
// waits nor each time the process looks; the second read of a window that was
// due as it began is one more.
func TestAnOutageOfMinutesLeavesNoPointUnsettled(t *testing.T) {
	for name, outage := range map[string]func(held *worker, refusal *refusedWrites, down bool){
		"the storage":            func(held *worker, _ *refusedWrites, down bool) { held.storage.down = down },
		"the way to the storage": func(held *worker, _ *refusedWrites, down bool) { held.storage.lost = down },
		"the Redis":              func(_ *worker, refusal *refusedWrites, down bool) { refusal.on.Store(down) },
	} {
		t.Run(name, func(t *testing.T) {
			store, client := newTestStore(t)
			refusal := &refusedWrites{}
			client.AddHook(refusal)
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 2})
			start := startOfTest()
			held.slots(t, start, 1, 25)
			before := len(held.storage.reads)
			outage(held, refusal, true)
			for minute := 25; minute < 30; minute++ {
				held.slots(t, start, minute, minute+1)
				// The process looks for windows due many times a minute.
				held.storage.now = held.storage.now.Add(30 * time.Second)
				held.Step(context.Background())
			}
			if during := len(held.storage.reads) - before; during != 5+1 {
				t.Errorf("the query was read %d times in an outage of five minutes, want once a minute and the second read due as it began", during)
			}
			outage(held, refusal, false)
			held.slots(t, start, 30, 45)
			if absent := missing(t, store, start, 1, 35); len(absent) != 0 {
				t.Errorf("minutes %v are not settled after the outage", absent)
			}
			settled, _ := held.Stats()
			if lost := settled[SettleFailed] + settled[SettleNotStored] + settled[SettleMissed]; lost != 0 {
				t.Errorf("settled = %v, want no window given up", settled)
			}
		})
	}
}

// Past what the storage reads back a window is given up as what kept it from
// being settled, and the query is still read once a minute.
func TestAnOutageLongerThanTheStorageReadsBackIsCountedAsWhatItWas(t *testing.T) {
	for want, outage := range map[string]func(held *worker, refusal *refusedWrites){
		SettleFailed:    func(held *worker, _ *refusedWrites) { held.storage.down = true },
		SettleNotStored: func(_ *worker, refusal *refusedWrites) { refusal.on.Store(true) },
	} {
		t.Run(want, func(t *testing.T) {
			store, client := newTestStore(t)
			refusal := &refusedWrites{}
			client.AddHook(refusal)
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
			start := startOfTest()
			held.slots(t, start, 1, 25)
			before, reads := func() uint64 { settled, _ := held.Stats(); return settled[SettleOK] }(), len(held.storage.reads)
			outage(held, refusal)
			held.slots(t, start, 25, 55)
			settled, _ := held.Stats()
			if settled[want] < 15 || settled[SettleMissed] != 0 || settled[SettleOK] != before {
				t.Errorf("settled = %v, want the windows past reading %s and none settled", settled, want)
			}
			if during := len(held.storage.reads) - reads; during != 30+1 {
				t.Errorf("the query was read %d times in thirty minutes, want once a minute and the second read due as it began", during)
			}
			if reading := held.Readings()[testQuery]; reading.LastOutcome != want {
				t.Errorf("the query's last outcome is %s, want %s", reading.LastOutcome, want)
			}
		})
	}
}

// refusedWrites fails the pipelines that write a point while it is on.
type refusedWrites struct{ on atomic.Bool }

func (hook *refusedWrites) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (hook *refusedWrites) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (hook *refusedWrites) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	if hook.on.Load() && slices.ContainsFunc(commands, func(command redis.Cmder) bool { return command.Name() == "hset" }) {
		return ctx, errors.New("the Redis does not write")
	}
	return ctx, nil
}

func (hook *refusedWrites) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

// A window waits for a permit and is settled once one is free, and is given
// up only when the storage would no longer read it.
func TestAWindowWaitsForAPermitUntilItCannotBeRead(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.refused = "budget"
	held.slots(t, start, 1, 16)
	if settled, _ := held.Stats(); settled[SettleOK]+settled[SettleBackfilled] != 0 || settled[SettleMissed] == 0 || len(held.storage.reads) != 0 {
		t.Fatalf("settled = %v and read %v while no permit was free, want nothing read and the windows past reading given up", settled, held.storage.reads)
	}
	held.refused = ""
	held.slots(t, start, 16, 36)
	if absent := missing(t, store, start, 1, 20); len(absent) != 0 {
		t.Fatalf("minutes %v are not settled after the wait", absent)
	}
}

// A point from before the query was first settled is warming, one after it
// that is not kept is missing, whichever worker answers. A history with
// either is answered nothing, not the points it has: a series would read as
// absent at the others.
func TestAPointNeverSettledIsWarmingAndALostOneMissing(t *testing.T) {
	store, _ := newTestStore(t)
	shared := &storage{readable: 25 * time.Minute, series: 1}
	start := startOfTest()
	newWorkerOf(t, store, shared).slots(t, start, 1, 31)
	next := newWorkerOf(t, store, shared)
	if point := next.Refused(context.Background(), Refusal{Query: testQuery, Furthest: 24 * time.Hour,
		Times: []int64{start.Add(-3 * time.Hour).Unix(), start.Add(10 * time.Minute).Unix(), start.Add(28 * time.Minute).Unix()}}); point != nil {
		t.Fatalf("a history with a point of three was answered %v", point)
	}
	if _, points := next.Stats(); points[PointWarming] != 1 || points[PointServed] != 1 || points[PointMissing] != 1 {
		t.Fatalf("points = %v, want one warming, one served and one missing", points)
	}
}

// A history with a point that does not read back whole is answered nothing.
func TestAHistoryWithADamagedPointIsAnsweredNothing(t *testing.T) {
	store, client := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.slots(t, start, 1, 21)
	whole, damaged := start.Add(5*time.Minute).Unix(), start.Add(6*time.Minute).Unix()
	if err := client.HSet(context.Background(), store.dayKey(testQuery, damaged), strconv.FormatInt(damaged, 10), "no block").Err(); err != nil {
		t.Fatal(err)
	}
	if point := held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{whole, damaged}, Furthest: 24 * time.Hour}); point != nil {
		t.Fatalf("a history with a damaged point was answered %v", point)
	}
	if _, points := held.Stats(); points[PointServed] != 1 || points[PointCorrupt] != 1 {
		t.Fatalf("points = %v, want one served and one corrupt", points)
	}
}

// A history the Slot has no room for is answered nothing, and is said so: the
// storage was read, and has the points.
func TestAHistoryTheSlotHasNoRoomForIsAnsweredNothing(t *testing.T) {
	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.slots(t, start, 1, 21)
	at, full := start.Add(5*time.Minute).Unix(), &room{left: 1}
	if point := held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{at}, Furthest: 24 * time.Hour, Room: full}); point != nil || full.held != 0 {
		t.Fatalf("a history there is no room for was answered %v, %d bytes held", point, full.held)
	}
	if _, points := held.Stats(); points[PointNoRoom] != 1 || points[PointUnreadIO] != 0 || points[PointServed] != 0 {
		t.Fatalf("points = %v, want one without room", points)
	}
}

// refusedReads fails every pipeline that reads, while it is on.
type refusedReads struct{ refusedWrites }

func (hook *refusedReads) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	if hook.on.Load() && !slices.ContainsFunc(commands, func(command redis.Cmder) bool { return command.Name() == "hset" }) {
		return ctx, errors.New("the Redis does not read")
	}
	return ctx, nil
}

// A Redis that fails the read of a history, or does not answer it while the
// Slot waits, answers nothing and is no point lost: the Slot goes on in its
// time, it is counted as the Redis', and the points are there for the next.
func TestAHistoryTheRedisDoesNotReadIsAnsweredNothingInTime(t *testing.T) {
	const wait, stopped = 200 * time.Millisecond, 1500 * time.Millisecond
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("silent %t", silent), func(t *testing.T) {
			store, client := newTestStore(t)
			failed := &refusedReads{}
			client.AddHook(failed)
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
			start := startOfTest()
			held.slots(t, start, 1, 21)
			_, before := held.Stats()
			if silent {
				if err := client.Do(context.Background(), "CLIENT", "PAUSE", stopped.Milliseconds()).Err(); err != nil {
					t.Fatal(err)
				}
			}
			failed.on.Store(!silent)
			refusal := Refusal{Query: testQuery, Times: []int64{start.Add(5 * time.Minute).Unix(), start.Add(6 * time.Minute).Unix()}, Furthest: 24 * time.Hour}
			ctx, cancel := context.WithTimeout(context.Background(), wait) // fixed-wait: how long the Slot has for the Redis, which is what is measured
			defer cancel()
			began := time.Now()
			if point := held.Refused(ctx, refusal); point != nil {
				t.Fatalf("a history the Redis did not read was answered %v", point)
			}
			if took := time.Since(began); took > stopped/2 {
				t.Errorf("the Slot waited %s for the Redis, want no longer than its %s", took, wait)
			}
			_, points := held.Stats()
			for _, outcome := range PointOutcomes {
				want := before[outcome]
				if outcome == PointUnreadIO {
					want += 2
				}
				if points[outcome] != want {
					t.Errorf("%s points are %d, want %d", outcome, points[outcome], want)
				}
			}
			failed.on.Store(false)
			testwait.Until(t, "the Redis to answer again", func() bool { return client.Ping(context.Background()).Err() == nil })
			point := held.Refused(context.Background(), refusal)
			if point == nil {
				t.Fatal("the points are not answered once the Redis is back")
			}
			point.Release()
		})
	}
}

// A slice of a query group is answered nothing and has nothing settled: the
// next round's slices may be others. It is counted as what it is.
func TestASliceOfAQueryGroupIsAnsweredNothing(t *testing.T) {
	store, client := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	start := startOfTest()
	held.slots(t, start, 1, 21)
	at := start.Add(5 * time.Minute).Unix()
	if point := held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{at}, Sliced: true}); point != nil {
		t.Fatalf("a slice was answered %v", point)
	}
	if _, points := held.Stats(); points[PointSliced] != 1 {
		t.Fatalf("points = %v, want one sliced", points)
	}
	other := Query{QueryGroup: "sliced", Revision: testQuery.Revision}
	held.Refused(context.Background(), Refusal{Query: other, Times: []int64{at}, Sliced: true})
	if keys, err := client.Keys(context.Background(), "test:hist:sliced*").Result(); err != nil || len(keys) != 0 || held.Queries() != 1 {
		t.Fatalf("keys %v, %v and %d queries, want a sliced refusal to start nothing", keys, err, held.Queries())
	}
}

// A query read again for two hours is settled no longer.
func TestAQueryReadAgainIsSettledNoLonger(t *testing.T) {
	store, _ := newTestStore(t)
	shared := &storage{readable: 25 * time.Minute, series: 1}
	held := newWorkerOf(t, store, shared)
	start := startOfTest()
	held.slots(t, start, 1, 21)
	for minute := 21; minute < 21+150; minute++ {
		slot := start.Add(time.Duration(minute) * time.Minute)
		shared.now = slot
		held.Current(windowEnding(t, slot.Unix()))
		held.Step(context.Background())
	}
	if held.Queries() != 0 {
		t.Fatal("a query whose history was last refused over two hours ago is still settled")
	}
	last := shared.reads[len(shared.reads)-1]
	if after := time.Unix(last, 0).Sub(start); after > 21*time.Minute+refusedRest {
		t.Fatalf("a window ending %v in was settled, want none past two hours of its last refusal", after)
	}
}
