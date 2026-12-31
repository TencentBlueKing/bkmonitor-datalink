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
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// heldUp is data of index's below count that ends within minutes from until
// to after start and all comes at the last of them; the rest comes in one.
func heldUp(start time.Time, from, to, count int) func(int64, int) time.Duration {
	return func(at int64, index int) time.Duration {
		end := time.Unix(at+60, 0)
		if minute := int(end.Sub(start) / time.Minute); index < count && minute >= from && minute < to {
			return start.Add(time.Duration(to) * time.Minute).Sub(end)
		}
		return time.Minute
	}
}

// keptAs is, a minute from and to after start, what the store has of each of
// count series: "whole", "short" of the minute's value, "none" with nothing
// to say, "gone" where the point has it not, and "-" with no point.
func keptAs(t *testing.T, store *Store, start time.Time, from, to, count int) []string {
	t.Helper()
	var said []string
	for minute := from; minute < to; minute++ {
		at := start.Add(time.Duration(minute-1) * time.Minute).Unix()
		points, corrupt := read(t, store, testQuery, at)
		if corrupt != 0 {
			t.Fatalf("minute %d is corrupt", minute)
		}
		point, has := points[at]
		word := ""
		for index := range count {
			value, there := point[series(fmt.Sprintf("%x", 256+index))]
			switch {
			case !has:
				word += "-"
			case !there:
				word += "gone "
			case value.Null:
				word += "none "
			case value == Value{Number: float64(at / 60)}:
				word += "whole "
			default:
				word += "short "
			}
			if !has {
				break
			}
		}
		said = append(said, word)
	}
	return said
}

// Data that comes later than the first read is what is kept once the second
// has seen it, and of a hold-up longer than that none of what was read within
// it stays: not a part of a value, and not a series missing that was there.
// What is not of the hold-up stays - all of it when a single minute was late,
// and what is over two hours before when it was longer.
func TestDataHeldUpIsNotKeptAsFarAsItHadCome(t *testing.T) {
	const minutes = 420
	for _, test := range []struct {
		name           string
		from, to       int
		part           int64
		lost, lostUpTo int // the minutes with no point after it
		released       bool
	}{
		{"a minute twelve late, half of it there", 300, 312, 50, 0, 0, false},
		{"a minute twelve late, none of it there", 300, 312, 0, 0, 0, false},
		{"half an hour, most of it there", 300, 330, 80, 192, 312, true},
		{"half an hour, none of it there", 300, 330, 0, 192, 312, true},
		{"three and a half hours, half of it there", 120, 330, 50, 120, 312, true},
		{"three and a half hours, none of it there", 120, 330, 0, 120, 312, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, _ := newTestStore(t)
			start := startOfTest()
			late := heldUp(start, test.from, test.to, 4)
			if !test.released {
				late = heldUp(start, test.from, test.from+1, 4)
				one := late
				late = func(at int64, index int) time.Duration {
					if time.Unix(at+60, 0).Equal(start.Add(time.Duration(test.from) * time.Minute)) {
						return time.Duration(test.to-test.from) * time.Minute
					}
					return one(at, index)
				}
			}
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 4, late: late, part: test.part})
			held.slots(t, start, 1, minutes)
			for index, said := range keptAs(t, store, start, 1, minutes-recheckedBy, 4) {
				minute := index + 1
				want := "whole whole whole whole "
				if test.released && minute >= test.lost && minute < test.lostUpTo {
					want = "-"
				}
				if said != want {
					t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
				}
			}
			rechecked, doubted := held.Rechecks()
			if released := rechecked[RecheckReleased] == 1; released != test.released || rechecked[RecheckCorrected] == 0 && !test.released ||
				doubted[DoubtPoints] != uint64(test.lostUpTo-test.lost) || doubted[DoubtValues] != 0 {
				t.Errorf("rechecked = %v, doubted = %v", rechecked, doubted)
			}
		})
	}
}

// recheckedBy is how many minutes before the last Slot a window's second read
// is over.
const recheckedBy = int(RecheckDelay/time.Minute) + 1

// A hold-up of a few series takes back what they said and nothing else: the
// others' values and the points stay, and a series the points have not is not
// put there.
func TestAHoldUpOfAFewSeriesTakesBackTheirsAlone(t *testing.T) {
	for part, taken := range map[int64]string{50: "none ", 0: "gone "} {
		t.Run(fmt.Sprintf("%d%% there", part), func(t *testing.T) {
			store, _ := newTestStore(t)
			start := startOfTest()
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 5, late: heldUp(start, 200, 230, 2), part: part})
			held.slots(t, start, 1, 300)
			for index, said := range keptAs(t, store, start, 1, 300-recheckedBy, 5) {
				minute, of := index+1, "whole "
				switch {
				case minute >= 200 && minute < 212:
					of = taken
				case minute >= 92 && minute < 200:
					of = "none "
				}
				if want := of + of + "whole whole whole "; said != want {
					t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
				}
			}
			if rechecked, doubted := held.Rechecks(); rechecked[RecheckReleased] != 1 || doubted[DoubtPoints] != 0 || doubted[DoubtValues] == 0 {
				t.Errorf("rechecked = %v, doubted = %v; want one release and values alone taken back", rechecked, doubted)
			}
		})
	}
}

// Two hold-ups that end one after the other: what was read whole of the first
// and short of the second goes as well.
func TestAHoldUpThatEndsInTwoPartsLeavesNothingShort(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	first, second := heldUp(start, 200, 230, 2), heldUp(start, 200, 234, 4)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 4, late: func(at int64, index int) time.Duration {
		if index < 2 {
			return first(at, index)
		}
		return second(at, index)
	}})
	held.slots(t, start, 1, 300)
	for index, said := range keptAs(t, store, start, 1, 300-recheckedBy, 4) {
		if said != "-" && said != "whole whole whole whole " {
			t.Errorf("minute %d is kept as %q", index+1, said)
		}
	}
}

// A second read that finds nothing out leaves the first as it is, counted by
// why, and keeps no window from its first read: with a storage that stops
// answering for what is over a quarter of an hour old, or refuses it, every
// window is still settled on time.
func TestASecondReadThatFailsKeepsNoWindowFromItsFirst(t *testing.T) {
	for want, prepare := range map[string]func(*storage){
		SettleFailed:  func(storage *storage) { storage.tires = 15 * time.Minute },
		SettleRefused: func(storage *storage) { storage.readable = 15 * time.Minute },
	} {
		t.Run(want, func(t *testing.T) {
			store, _ := newTestStore(t)
			start := startOfTest()
			shared := &storage{readable: 25 * time.Minute, series: 2}
			prepare(shared)
			held := newWorkerOf(t, store, shared)
			held.slots(t, start, 1, 91)
			if absent := missing(t, store, start, 1, 80); len(absent) != 0 {
				t.Errorf("minutes %v are not settled", absent)
			}
			settled, _ := held.Stats()
			rechecked, _ := held.Rechecks()
			if rechecked[want] < 60 || settled[SettleOK] < 75 || held.Readings()[testQuery].LastOutcome != SettleOK {
				t.Errorf("settled = %v, rechecked = %v; want every window settled and its second read %s", settled, rechecked, want)
			}
			for outcome, count := range rechecked {
				if outcome != want && count != 0 {
					t.Errorf("rechecked = %v, want %s alone", rechecked, want)
				}
			}
			reads := map[int64]int{}
			for _, end := range shared.reads {
				reads[end]++
			}
			for end, times := range reads {
				if end > start.Unix() && times > 4 {
					t.Errorf("the window that ended at %d was read %d times", end, times)
				}
			}
		})
	}
}

// A hold-up is told by any of the five windows before the one it ended in: the
// two right before it have no point here.
func TestAHoldUpIsToldWithTheWindowsRightBeforeItsEndMissing(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 2, late: heldUp(start, 200, 230, 2), part: 50})
	held.slots(t, start, 1, 230)
	if taken, err := store.Withdraw(context.Background(), testQuery, minutesOf(start, 210, 212)); taken != 2 || err != nil {
		t.Fatalf("Withdraw() = %d, %v; want the two windows' points", taken, err)
	}
	held.slots(t, start, 230, 270)
	for index, said := range keptAs(t, store, start, 1, 270-recheckedBy, 2) {
		if said != "-" && said != "whole whole " {
			t.Errorf("minute %d is kept as %q", index+1, said)
		}
	}
	if rechecked, _ := held.Rechecks(); rechecked[RecheckReleased] != 1 {
		t.Errorf("rechecked = %v, want one release", rechecked)
	}
}

// What was low hours before a hold-up, with what looks whole between them, is
// what there was then and stays.
func TestWhatWasLowLongBeforeAHoldUpStays(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 2, late: heldUp(start, 200, 230, 2), part: 50})
	held.slots(t, start, 1, 100)
	putLow(t, store, start, 20, 40, 2)
	held.slots(t, start, 100, 270)
	for index, said := range keptAs(t, store, start, 1, 270-recheckedBy, 2) {
		minute, want := index+1, "whole whole "
		switch {
		case minute >= 20 && minute < 40:
			want = "short short "
		case minute >= 92 && minute < 212:
			want = "-"
		}
		if said != want {
			t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
		}
	}
}

// A window that says nothing of a hold-up has none before it taken back: one
// whose own point is gone, with lower ones before it, and one that was a late
// minute alone, with values taken back before it already.
func TestAWindowThatTellsOfNoHoldUpTakesNothingBack(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*testing.T, *Store, time.Time)
		before  string
	}{
		"its point gone": {func(t *testing.T, store *Store, start time.Time) {
			putLow(t, store, start, 25, 30, 2)
			if taken, err := store.Withdraw(context.Background(), testQuery, minutesOf(start, 30, 31)); taken != 1 || err != nil {
				t.Fatalf("Withdraw() = %d, %v", taken, err)
			}
		}, "short short "},
		"values taken back before it": {func(t *testing.T, store *Store, start time.Time) {
			all := map[execution.SeriesIdentityDigest]bool{series("100"): true, series("101"): true}
			if taken, err := store.Blank(context.Background(), testQuery, minutesOf(start, 25, 30), all); taken != 10 || err != nil {
				t.Fatalf("Blank() = %d, %v", taken, err)
			}
		}, "none none "},
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := newTestStore(t)
			start := startOfTest()
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 2, late: func(at int64, _ int) time.Duration {
				if time.Unix(at+60, 0).Equal(start.Add(30 * time.Minute)) {
					return 12 * time.Minute
				}
				return time.Minute
			}})
			held.slots(t, start, 1, 48)
			test.prepare(t, store, start)
			held.slots(t, start, 48, 70)
			for index, said := range keptAs(t, store, start, 1, 70-recheckedBy, 2) {
				minute, want := index+1, "whole whole "
				if minute >= 25 && minute < 30 {
					want = test.before
				}
				if said != want {
					t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
				}
			}
			if rechecked, doubted := held.Rechecks(); rechecked[RecheckCorrected] != 1 || doubted[DoubtPoints]+doubted[DoubtValues] != 0 {
				t.Errorf("rechecked = %v, doubted = %v; want one corrected and nothing taken back", rechecked, doubted)
			}
		})
	}
}

// minutesOf is the times of the minutes from and to after start.
func minutesOf(start time.Time, from, to int) []int64 {
	var times []int64
	for minute := from; minute < to; minute++ {
		times = append(times, start.Add(time.Duration(minute-1)*time.Minute).Unix())
	}
	return times
}

// putLow keeps, for count series at the minutes from and to after start, a
// third of the minute's value: what there was, and not a part of it.
func putLow(t *testing.T, store *Store, start time.Time, from, to, count int) {
	t.Helper()
	points := map[int64]Point{}
	for _, at := range minutesOf(start, from, to) {
		points[at] = Point{}
		for index := range count {
			points[at][series(fmt.Sprintf("%x", 256+index))] = Value{Number: float64(at / 180)}
		}
	}
	if _, err := store.Write(context.Background(), testQuery, 25*time.Hour, points); err != nil {
		t.Fatal(err)
	}
}

// Found to be more, a window the Redis has no room for is not left short.
func TestAWindowFoundShortWithNoRoomForTheRestIsTakenOut(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 40, late: func(at int64, index int) time.Duration {
		if index >= 4 && time.Unix(at+60, 0).Equal(start.Add(30*time.Minute)) {
			return 12 * time.Minute
		}
		if index >= 4 && time.Unix(at+60, 0).Before(start.Add(30*time.Minute)) {
			return 48 * time.Hour // not there at all yet
		}
		return time.Minute
	}})
	held.slots(t, start, 1, 41)
	held.room = false
	held.slots(t, start, 41, 60)
	if said := keptAs(t, store, start, 30, 31, 1); !slices.Equal(said, []string{"-"}) {
		t.Errorf("the minute is kept as %q, want no point of it", said)
	}
	if rechecked, _ := held.Rechecks(); rechecked[SettleOverBudget] != 1 {
		t.Errorf("rechecked = %v, want one over budget", rechecked)
	}
}

// A worker just come rechecks what the one before settled and had not read
// again: data held up over the change is set right by it.
func TestATakeoverReadsAgainWhatTheWorkerBeforeSettled(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	shared := &storage{readable: 25 * time.Minute, series: 2, late: func(at int64, _ int) time.Duration {
		if time.Unix(at+60, 0).Equal(start.Add(30 * time.Minute)) {
			return 12 * time.Minute
		}
		return time.Minute
	}, part: 50}
	newWorkerOf(t, store, shared).slots(t, start, 1, 42)
	if said := keptAs(t, store, start, 30, 31, 2); !slices.Equal(said, []string{"short short "}) {
		t.Fatalf("setup: the minute is kept as %q by the worker before", said)
	}
	next := newWorkerOf(t, store, shared)
	next.slots(t, start, 44, 60)
	if said := keptAs(t, store, start, 30, 31, 2); !slices.Equal(said, []string{"whole whole "}) {
		t.Errorf("the minute is kept as %q, want it set right", said)
	}
	if rechecked, _ := next.Rechecks(); rechecked[RecheckCorrected] != 1 {
		t.Errorf("rechecked = %v, want one corrected", rechecked)
	}
}

// What a Redis did not take of a correction is tried again, and comes to what
// it would have been.
func TestACorrectionTheRedisDidNotTakeIsTriedAgain(t *testing.T) {
	store, client := newTestStore(t)
	refusal := &refusedWrites{}
	client.AddHook(refusal)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 2, late: heldUp(start, 60, 90, 2), part: 50})
	held.slots(t, start, 1, 90)
	refusal.on.Store(true)
	held.slots(t, start, 90, 91) // the first window the hold-up ended in
	refusal.on.Store(false)
	held.slots(t, start, 91, 130)
	for index, said := range keptAs(t, store, start, 1, 130-recheckedBy, 2) {
		if said != "-" && said != "whole whole " {
			t.Errorf("minute %d is kept as %q", index+1, said)
		}
	}
	if said := keptAs(t, store, start, 72, 73, 2); !slices.Equal(said, []string{"whole whole "}) {
		t.Errorf("the window whose correction failed is kept as %q", said)
	}
}

// firstBlankOnly takes the first of the pipelines that blank values, which are
// of writes of points alone, and fails the ones after it while it is on.
type firstBlankOnly struct {
	refusedWrites
	taken, failed atomic.Int64
}

func (hook *firstBlankOnly) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	other := func(command redis.Cmder) bool { return command.Name() != "hset" }
	if !hook.on.Load() || len(commands) < blanksAtOnce || slices.ContainsFunc(commands, other) || hook.taken.Add(1) == 1 {
		return ctx, nil
	}
	hook.failed.Add(1)
	return ctx, errors.New("the Redis writes no more")
}

// A Redis that stops amid what is taken back leaves what the hold-up is told
// by: tried again, the rest of it goes too.
func TestATakingBackBrokenOffIsGoneOnWith(t *testing.T) {
	store, client := newTestStore(t)
	broken := &firstBlankOnly{}
	client.AddHook(broken)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 5, late: heldUp(start, 200, 230, 2), part: 50})
	held.slots(t, start, 1, 230)
	broken.on.Store(true)
	held.slots(t, start, 230, 231) // the first window the hold-up ended in
	broken.on.Store(false)
	if broken.taken.Load() < 2 || broken.failed.Load() == 0 {
		t.Fatalf("setup: %d pipelines blanked values and %d of them failed, want the first alone taken", broken.taken.Load(), broken.failed.Load())
	}
	held.slots(t, start, 231, 270)
	for index, said := range keptAs(t, store, start, 1, 270-recheckedBy, 5) {
		minute, want := index+1, "whole whole whole whole whole "
		if minute >= 92 && minute < 212 {
			want = "none none whole whole whole "
		}
		if said != want {
			t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
		}
	}
}

// A Slot of several minutes is settled a minute at a time: whichever minute a
// hold-up ends in, a window is between its two reads then and says so.
func TestAHoldUpOfALongPeriodLeavesNothingShort(t *testing.T) {
	for _, period := range []int{5, 10} {
		for to := 230; to < 230+period; to++ {
			store, _ := newTestStore(t)
			start := startOfTest()
			held := newWorkerOf(t, store, &storage{readable: 20 * time.Minute, series: 2, late: heldUp(start, 190, to, 2), part: 50})
			for minute := 1; minute < 320; minute++ {
				slot := start.Add(time.Duration(minute) * time.Minute)
				held.storage.mu.Lock()
				held.storage.now = slot
				held.storage.mu.Unlock()
				if minute%period == 0 {
					held.Refused(context.Background(), dayBack(slot.Unix()))
					held.Current(windowOf(t, slot.Unix(), int64(period)))
				}
				held.Step(context.Background())
			}
			for index, said := range keptAs(t, store, start, 1, 290, 2) {
				minute := index + 1
				if gone := minute >= to-18-120 && minute < to-18; said == "short short " || said == "-" && !gone {
					t.Errorf("a period of %d, held up to minute %d: minute %d is kept as %q", period, to, minute, said)
				}
			}
			// Those of a Slot's own minutes are no backfill.
			if settled, _ := held.Stats(); settled[SettleBackfilled] > 20 {
				t.Errorf("a period of %d: settled = %v, want the twenty minutes before the first refusal backfilled at most", period, settled)
			}
			if rechecked, _ := held.Rechecks(); rechecked[RecheckReleased] != 1 {
				t.Errorf("a period of %d, held up to minute %d: rechecked = %v, want one release", period, to, rechecked)
			}
		}
	}
}

// A query is settled by windows no further apart than a minute where its
// points and its Slots let them be, and not at all where a hold-up could end
// between the reads of two.
func TestHowFarApartAQuerysWindowsAre(t *testing.T) {
	for _, test := range []struct{ step, interval, want time.Duration }{
		{time.Minute, time.Minute, time.Minute},
		{time.Minute, 5 * time.Minute, time.Minute},
		{time.Minute, 10 * time.Minute, time.Minute},
		{10 * time.Second, 10 * time.Second, 10 * time.Second}, // a Slot's own, shorter than a minute
		{10 * time.Second, time.Minute, time.Minute},
		{45 * time.Second, 90 * time.Second, 90 * time.Second}, // whole points, and as many a window
		{40 * time.Second, 2 * time.Minute, 2 * time.Minute},
		{2 * time.Minute, 10 * time.Minute, 2 * time.Minute},
		{5 * time.Minute, 5 * time.Minute, 5 * time.Minute},
		{5 * time.Minute, 10 * time.Minute, 5 * time.Minute},
		{10 * time.Minute, time.Minute, time.Minute}, // each Slot's window over the last one's
		{7 * time.Minute, 7 * time.Minute, 7 * time.Minute},
		{8 * time.Minute, 8 * time.Minute, 0},
		{10 * time.Minute, 10 * time.Minute, 0},
		{4 * time.Minute, 10 * time.Minute, 0},
		{time.Minute, 11 * time.Minute, 0},
		{time.Hour, time.Hour, 0},
		{0, time.Minute, 0},
		{time.Minute, 0, 0},
	} {
		if got := windowLength(test.step, test.interval); got != test.want {
			t.Errorf("points %v and Slots %v apart: windows %v apart, want %v", test.step, test.interval, got, test.want)
		}
	}
}

// Points of several minutes read every minute, each over most of the one
// before, are settled each by the whole of its own window.
func TestWindowsOverOneAnotherAreSettledWhole(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
	const every = 5 * time.Minute
	for minute := 1; minute < 40; minute++ {
		slot := start.Add(time.Duration(minute) * time.Minute)
		held.storage.mu.Lock()
		held.storage.now = slot
		held.storage.mu.Unlock()
		held.Refused(context.Background(), Refusal{Query: testQuery, Times: []int64{slot.Unix() - 300 - 86400}, Furthest: 25 * time.Hour, Step: every, Interval: time.Minute})
		window := windowBy(t, slot.Unix(), 1, every)
		window.Interval = time.Minute
		held.Current(window)
		held.Step(context.Background())
	}
	if settled, _ := held.Stats(); settled[SettleOK] < 25 || settled[SettleUnreadable]+settled[SettleMissed]+settled[SettleFailed] != 0 {
		t.Fatalf("settled = %v, want each minute's window", settled)
	}
	for minute := 1; minute <= 20; minute++ {
		at := start.Add(time.Duration(minute)*time.Minute - every).Unix()
		if points, _ := read(t, store, testQuery, at); len(points[at]) != 1 {
			t.Errorf("the point of the five minutes to %d is not settled: %v", minute, points)
		}
	}
	// Nor is a point settled of five minutes not over ten minutes ago.
	for minute := 25; minute < 40; minute++ {
		at := start.Add(time.Duration(minute) * time.Minute).Unix()
		if points, _ := read(t, store, testQuery, at); len(points) != 0 {
			t.Errorf("the point of the five minutes from %d is settled by minute 39: %v", minute, points)
		}
	}
}

// A series nothing is said of counts as zero to a comparison of logs or
// events: of a hold-up of a few series the points go, and none is left that
// has them not.
func TestAHoldUpTakesWholePointsBackWhereMissingIsZero(t *testing.T) {
	for _, part := range []int64{0, 50} {
		t.Run(fmt.Sprintf("%d%% there", part), func(t *testing.T) {
			store, _ := newTestStore(t)
			start := startOfTest()
			held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 5, late: heldUp(start, 200, 230, 2), part: part})
			held.storage.now = start.Add(time.Minute)
			refusal := dayBack(held.storage.now.Unix())
			refusal.MissingIsZero = true
			held.Refused(context.Background(), refusal)
			// Another item's comparison of the same query says nothing of it.
			held.slots(t, start, 1, 300)
			for index, said := range keptAs(t, store, start, 1, 300-recheckedBy, 5) {
				minute, want := index+1, "whole whole whole whole whole "
				if minute >= 92 && minute < 212 {
					want = "-"
				}
				if said != want {
					t.Errorf("minute %d is kept as %q, want %q", minute, said, want)
				}
			}
			if _, doubted := held.Rechecks(); doubted[DoubtPoints] != 120 || doubted[DoubtValues] != 0 {
				t.Errorf("doubted = %v, want a hundred and twenty points", doubted)
			}
		})
	}
}

// A query failing is tried by its latest window: a storage up again that has
// no answer for windows of a quarter of an hour keeps none from its first read
// but those that old.
func TestAQueryUpAgainIsTriedByItsLatestWindow(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1, down: true})
	held.slots(t, start, 1, 14)
	if reading := held.Readings()[testQuery]; reading.LastSettled != 0 {
		t.Fatalf("setup: %+v while the storage was down", reading)
	}
	held.storage.down, held.storage.tires = false, 13*time.Minute
	held.slots(t, start, 14, 60)
	if absent := missing(t, store, start, 4, 49); len(absent) != 0 {
		t.Errorf("minutes %v are not settled, want all from the fourth on", absent)
	}
}

// A window whose second read waited for its query to be answered again, and
// was too old by then, is given up for what the query failed of: one tried
// itself, and one due while its query was failing, which was not.
func TestASecondReadThatWaitedTooLongIsGivenUpForWhatFailed(t *testing.T) {
	// The window that ended thirty minutes in is due again at 48 and too old
	// at 51, the one before it a minute sooner. Down from 47, the query is
	// already failing at 48.
	for _, test := range []struct {
		down, up int
		failed   float64
	}{{48, 50, 1}, {47, 50, 2}} {
		store, _ := newTestStore(t)
		start := startOfTest()
		held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
		held.slots(t, start, 1, test.down)
		before, _ := held.Rechecks()
		held.storage.down = true
		held.slots(t, start, test.down, test.up)
		held.storage.down = false
		held.slots(t, start, test.up, 60)
		rechecked, _ := held.Rechecks()
		if before[SettleFailed]+before[SettleMissed] != 0 || float64(rechecked[SettleFailed]) != test.failed || rechecked[SettleMissed] != 0 {
			t.Errorf("down from %d to %d: rechecked = %v and then %v, want %v given up as failed", test.down, test.up, before, rechecked, test.failed)
		}
	}
}

// Each read holds what its query's last point had, a second one three times
// that; more than four reads never run side by side, nor any beside one that
// leaves no room for it.
func TestReadsSideBySideHoldSoManySeries(t *testing.T) {
	reads := newSideBySide()
	for index, test := range []struct {
		series int
		fits   bool
	}{{400_000, true}, {1, false}} {
		if got := reads.fits(test.series); got != test.fits {
			t.Errorf("read %d of %d series fits %t, want %t", index, test.series, got, test.fits)
		}
		if test.fits {
			reads.begin(test.series)
		}
	}
	reads.end(400_000)
	for range 3 {
		reads.begin(100_000)
	}
	if reads.fits(1) || !reads.fits(0) {
		t.Errorf("beside three hundred thousand series one more fits %t and none %t", reads.fits(1), reads.fits(0))
	}
	reads.begin(0)
	if reads.fits(0) {
		t.Error("a fifth read fits")
	}

	store, _ := newTestStore(t)
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 7})
	held.slots(t, startOfTest(), 1, 12)
	window := settle{query: testQuery}
	if got := held.seriesOf(window); got != 7 {
		t.Errorf("a first read holds %d series, want seven", got)
	}
	if window.recheck = true; held.seriesOf(window) != 21 {
		t.Errorf("a second read holds %d series, want twenty-one", held.seriesOf(window))
	}
}

// A window corrected is no point more of its day: what the rosters take a
// point is not spread thinner for it.
func TestAPointCorrectedIsCountedOnce(t *testing.T) {
	store, _ := newTestStore(t)
	start := startOfTest()
	held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1, part: 50,
		late: func(int64, int) time.Duration { return 12 * time.Minute }})
	held.slots(t, start, 1, 40)
	settled, _ := held.Stats()
	rechecked, _ := held.Rechecks()
	if rechecked[RecheckCorrected] < 10 {
		t.Fatalf("setup: rechecked = %v, want windows corrected", rechecked)
	}
	if state := held.queries[testQuery]; state.dayPoints != settled[SettleOK]+settled[SettleBackfilled] {
		t.Errorf("%d points of the day, want the %v settled", state.dayPoints, settled)
	}
}

// What a comparison reaches up to the present with is settled for nobody, and
// neither is a query too coarse for a hold-up to be told.
func TestAHistoryThatCannotBeSettledHasNothingBegun(t *testing.T) {
	for want, refusal := range map[string]Refusal{
		PointRecent: {Recent: true, Step: time.Minute, Interval: time.Minute},
		PointCoarse: {Step: 10 * time.Minute, Interval: 10 * time.Minute},
		PointSliced: {Sliced: true, Step: time.Minute, Interval: time.Minute},
	} {
		store, client := newTestStore(t)
		held := newWorkerOf(t, store, &storage{readable: 25 * time.Minute, series: 1})
		at := startOfTest().Unix()
		refusal.Query, refusal.Times = testQuery, []int64{at - 60, at}
		if answered := held.Refused(context.Background(), refusal); answered != nil {
			t.Fatalf("%s: Refused() = %v", want, answered)
		}
		keys, err := client.Keys(context.Background(), "test:hist*").Result()
		if _, points := held.Stats(); err != nil || points[want] != 2 || held.Queries() != 0 || len(keys) != 0 {
			t.Errorf("points = %v, %d queries, keys %v, %v; want two %s and nothing begun", points, held.Queries(), keys, err, want)
		}
	}
}

// Values the order of a sum moves are the same; a null, a zero and a series
// not there are three things.
func TestWhatTwoReadsFindDifferent(t *testing.T) {
	number := func(value float64) *Value { return &Value{Number: value} }
	null := &Value{Null: true}
	for _, test := range []struct {
		first, second *Value
		same, moved   bool
	}{
		{number(3e9), number(3e9 + 1e-3), true, false},
		{number(100), number(104), false, false},
		{number(100), number(106), false, true},
		{number(-100), number(100), false, true},
		{number(0), number(0), true, false},
		{number(0), number(1), false, true},
		{number(0), null, false, true},
		{null, null, true, false},
		{nil, number(0), false, true},
		{number(5), nil, false, true},
	} {
		first, second := Point{}, Point{}
		if test.first != nil {
			first["a"] = *test.first
		}
		if test.second != nil {
			second["a"] = *test.second
		}
		found := movesBetween(map[int64]Point{60: first}, map[int64]Point{60: second})
		if moved := found.series[execution.SeriesIdentityDigest("a")]; found.same != test.same || moved != test.moved || found.of != 1 {
			t.Errorf("from %v to %v: %+v, want same %v and moved %v", test.first, test.second, found, test.same, test.moved)
		}
	}
}
