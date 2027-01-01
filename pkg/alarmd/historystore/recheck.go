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
	"math"
	"slices"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// How late a query's data comes is measured about once an hour. Data held up
// in between - a queue that stops for half an hour - is settled as far as it
// had come, and nothing reads it again before a comparison does. So every
// window settled is read a second time, as late as the storage still reads
// it, and what is found then is kept instead. A window whose data came between
// its two reads may be the last of a hold-up: the ones before, both of whose
// reads were within it, found the same twice and look settled. They look as
// that window first did, which is how they are told.
const (
	// RecheckDelay is how long past its end a settled window is read again.
	RecheckDelay = 18 * time.Minute
	// lookedAt is how many windows before one whose data came late are looked
	// at for a hold-up, and how many in a row that look whole end it.
	lookedAt = 5
	// doubtFor is how far before a window the points are taken back, whatever
	// they look like, once a hold-up is found to have ended in it: what had
	// come of each need not be the same part. From there on, up to doubtUpTo,
	// those are that look as that window first did.
	doubtFor  = 2 * time.Hour
	doubtUpTo = 24 * time.Hour
	// movedPart is the part of itself a series' value has to have moved
	// between the two reads for the ones before to be looked at.
	movedPart = 0.05
	// samePart is within what the order a storage adds samples up in moves a
	// sum.
	samePart = 1e-9
)

// Recheck outcomes beside the settling ones a second read shares, closed: what
// became of a settled window due to be read again.
const (
	RecheckSame      = "same"
	RecheckCorrected = "corrected"
	RecheckReleased  = "released"
)

// RecheckOutcomes is every recheck outcome.
var RecheckOutcomes = []string{RecheckSame, RecheckCorrected, RecheckReleased, SettleRefused, SettleFailed, SettlePartial, SettleUnreadable,
	SettleMissed, SettleOverBudget, SettleNotStored}

// What was taken back of the points before a window a hold-up ended in: whole
// points, or single series' values at them.
const (
	DoubtPoints = "points"
	DoubtValues = "values"
)

// Doubts is everything that is taken back.
var Doubts = []string{DoubtPoints, DoubtValues}

// recheckLater has a window just settled, or found settled, read again. One
// first read as late as that has nothing more to be read for.
func (keeper *Keeper) recheckLater(window settle, outcome string) {
	due := time.Unix(window.end(), 0).Add(RecheckDelay)
	switch outcome {
	case SettleOK, SettleBackfilled:
		if !keeper.options.Now().Before(due) {
			return
		}
	case SettleHeld:
	default:
		return
	}
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	keeper.due = append(keeper.due, settle{query: window.query, spec: window.spec, at: due, recheck: true})
}

// recheck reads a settled window again and sets right what it had not all of,
// and what is in doubt before it. A query's windows are rechecked one at a
// time, the oldest first: the first one a hold-up ended in is what says so.
func (keeper *Keeper) recheck(ctx context.Context, window settle) (outcome string, again bool) {
	if window.expired(keeper.options.Now()) {
		if window.failing != "" {
			return window.failing, false
		}
		return keeper.givenUp(window.query), false
	}
	second, outcome, again := keeper.readPoints(ctx, window)
	if second == nil {
		return outcome, again
	}
	times := timesOf(window.spec)
	first, err := keeper.pointsAt(ctx, window.query, times)
	if err != nil {
		return SettleNotStored, true
	}
	outcome = RecheckCorrected
	// A window whose points are gone has nothing to say of the ones before.
	if len(first) == len(times) {
		found := movesBetween(first, second.points)
		if found.same {
			return RecheckSame, false
		}
		released, err := keeper.takeBack(ctx, window, found)
		if err != nil {
			return SettleNotStored, true
		}
		if released {
			outcome = RecheckReleased
		}
	}
	switch kept := keeper.keep(ctx, window, second); kept {
	case SettleOK:
		return outcome, false
	case SettleOverBudget, SettleStopped:
		// What is kept of it is known not to be all.
		if _, err := keeper.options.Store.Withdraw(ctx, window.query, times); err != nil {
			return SettleNotStored, true
		}
		return SettleOverBudget, false
	default:
		return kept, kept == SettleNotStored
	}
}

// takeBack takes back what is in doubt before window, whose two reads found
// found different, and is whether anything was: the points, when half the
// query's series or more were held up or a series nothing is said of counts as
// zero, and otherwise the values of those that were.
func (keeper *Keeper) takeBack(ctx context.Context, window settle, found moves) (bool, error) {
	keeper.mu.Lock()
	state, known := keeper.queries[window.query]
	if !known {
		keeper.mu.Unlock()
		return false, nil
	}
	since, step, releasedAt, missingIsZero := state.since, int64(state.length/time.Second), state.releasedAt, state.missingIsZero
	keeper.mu.Unlock()
	if step <= 0 || len(found.series) == 0 {
		return false, nil
	}
	times := timesOf(window.spec)
	earlier := func(by int64) []int64 {
		moved := make([]int64, len(times))
		for index, at := range times {
			moved[index] = at - by
		}
		return moved
	}
	// No point is from a window that ended longer before the first was kept.
	upTo := min(int64(doubtUpTo/time.Second), window.end()-since.Add(-ReadableFor).Unix())
	heldUp := make(map[execution.SeriesIdentityDigest]bool)
	for by := step; by <= min(lookedAt*step, upTo) && window.end()-by >= releasedAt; by += step {
		points, err := keeper.pointsAt(ctx, window.query, earlier(by))
		if err != nil {
			return false, err
		}
		for series := range found.series {
			if found.unmoved(series, points, by) {
				heldUp[series] = true
			}
		}
	}
	if len(heldUp) == 0 {
		return false, nil
	}
	by := step
	var doubted []int64
	for ; by <= min(int64(doubtFor/time.Second), upTo); by += step {
		doubted = append(doubted, earlier(by)...)
	}
	for whole := 0; by <= upTo && whole < lookedAt; by += step {
		points, err := keeper.pointsAt(ctx, window.query, earlier(by))
		if err != nil {
			return false, err
		}
		if len(points) == 0 {
			continue
		}
		short := 0
		for series := range heldUp {
			if found.unmoved(series, points, by) {
				short++
			}
		}
		if 2*short < len(heldUp) {
			whole++
			continue
		}
		whole = 0
		doubted = append(doubted, earlier(by)...)
	}
	// Values alone cannot be taken back where a series nothing is said of
	// counts as zero.
	if missingIsZero || 2*len(heldUp) >= found.of {
		heldUp = nil
	}
	// The furthest first: what this is told by is there until all of it is
	// done, for the try after one the Redis failed.
	slices.Reverse(doubted)
	if err := keeper.doubt(ctx, window.query, doubted, heldUp); err != nil {
		return false, err
	}
	keeper.mu.Lock()
	state.releasedAt = window.end()
	keeper.mu.Unlock()
	return true, nil
}

// doubt takes back the points kept at times: series' values at them, or with
// none given the points.
func (keeper *Keeper) doubt(ctx context.Context, query Query, times []int64, series map[execution.SeriesIdentityDigest]bool) error {
	what := DoubtPoints
	var taken int
	var err error
	if len(series) == 0 {
		taken, err = keeper.options.Store.Withdraw(ctx, query, times)
	} else {
		what = DoubtValues
		taken, err = keeper.options.Store.Blank(ctx, query, times, series)
	}
	keeper.mu.Lock()
	keeper.doubted[what] += uint64(taken)
	keeper.mu.Unlock()
	return err
}

// pointsAt is the points kept at times, by time, and none of them unless every
// time has one that is whole.
func (keeper *Keeper) pointsAt(ctx context.Context, query Query, times []int64) (map[int64]Point, error) {
	held, _, _, err := keeper.options.Store.Read(ctx, query, times, nil)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	if held.Points() != len(times) {
		return nil, nil
	}
	points := make(map[int64]Point, len(times))
	for _, at := range times {
		points[at] = Point{}
	}
	err = held.Each(func(series execution.SeriesIdentityDigest, values []SeriesPoint) error {
		for _, value := range values {
			points[value.At][series] = value.Value
		}
		return nil
	})
	return points, err
}

// moves is what two reads of a window's times found different.
type moves struct {
	first, second map[int64]Point
	same          bool
	// series are those a value of which moved by more than movedPart, and of
	// how many series there are.
	series map[execution.SeriesIdentityDigest]bool
	of     int
}

func movesBetween(first, second map[int64]Point) moves {
	found := moves{first: first, second: second, same: true, series: make(map[execution.SeriesIdentityDigest]bool)}
	all := make(map[execution.SeriesIdentityDigest]bool)
	for at, point := range second {
		for _, each := range []Point{first[at], point} {
			for digest := range each {
				all[digest] = true
				was, had := first[at][digest]
				is, has := point[digest]
				by := 1.0
				if had && has {
					by = movedBy(was, is)
				}
				found.same = found.same && by <= samePart
				if by > movedPart {
					found.series[digest] = true
				}
			}
		}
	}
	found.of = len(all)
	return found
}

// movedBy is the part of the larger of two values they are apart.
func movedBy(was, is Value) float64 {
	switch {
	case was == is:
		return 0
	case was.Null || is.Null:
		return 1
	}
	return math.Abs(was.Number-is.Number) / max(math.Abs(was.Number), math.Abs(is.Number))
}

// unmoved is whether series is, at points kept by seconds before the window,
// nearer to what it first was in it than to what it came to be. A series not
// there is one of nothing, and one that was taken back says nothing.
func (found moves) unmoved(series execution.SeriesIdentityDigest, points map[int64]Point, by int64) bool {
	fromFirst, fromSecond := 0.0, 0.0
	for at, second := range found.second {
		point, kept := points[at-by]
		if value := point[series]; kept && !value.Null {
			fromFirst += math.Abs(value.Number - found.first[at][series].Number)
			fromSecond += math.Abs(value.Number - second[series].Number)
		}
	}
	return fromFirst < fromSecond
}
