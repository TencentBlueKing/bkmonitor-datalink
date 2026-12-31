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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// SettleDelay is how long past its end a window is read again to settle
	// its points. It has to come after the data has arrived (ArrivedBy) and
	// before the storage begins to refuse the window, which it does some
	// quarter to half an hour back.
	SettleDelay = 10 * time.Minute
	// ReadableFor is how far back a window is still read to settle: a point
	// not settled by then is not settled at all.
	ReadableFor = 20 * time.Minute
	// readTimeout is the least a settling read is given.
	readTimeout = 30 * time.Second
	// retryAfter is the longest a query is left alone after a window of it was
	// read and not answered, or answered and not written: the time between
	// its windows when that is less.
	retryAfter = time.Minute
	// readsAtOnce is how many settling reads run side by side, and
	// seriesAtOnce how many series their windows hold between them: a map of
	// a hundred thousand takes some 11 MiB. A second read holds three times
	// its own: what it found, what was kept, and a window before it.
	readsAtOnce  = 4
	seriesAtOnce = 300_000
	// windowAtLeast is how long a window settled by itself is, or as long as
	// the time between its points where that is more, and windowAtMost the
	// longest it may be. A hold-up is told by a window it ended in the
	// middle of, between its two reads: with windows further apart than the
	// reads are, one could end between two of them and be told by neither.
	windowAtLeast = time.Minute
	windowAtMost  = RecheckDelay - SettleDelay - time.Minute
	// arrivalLasts is how long a measure of how late a query's data comes is
	// gone by: a group is measured every hour or so, and one not measured
	// for a day is no longer known.
	arrivalLasts = 24 * time.Hour
	// refusedRest is how long after its last refused history a query is
	// still settled: one that is read again, or gone, is no longer.
	refusedRest = 2 * time.Hour
	// roomLasts is how long what the runtime Redis said of its room is gone
	// by, room or none. It says what is used, by every query and process, and
	// nothing of what others were told there is room for and have not written:
	// no more than this long of their writes goes past the share. Told there
	// is none a query waits as long, so that a use about the share stops and
	// begins it a few times a day and not at every window, each a hole.
	roomLasts = time.Hour
)

// Settle outcomes, closed: what became of a window due to be settled.
const (
	SettleOK         = "ok"
	SettleBackfilled = "backfilled"
	SettleHeld       = "held"
	SettleRefused    = "refused"
	SettleFailed     = "failed"     // the read had no answer, as often as it was tried
	SettlePartial    = "partial"    // or answered a part
	SettleUnreadable = "unreadable" // or with what this store has no form for
	SettleLate       = "late"
	SettleUnmeasured = "arrival_unmeasured"
	SettleMissed     = "missed"
	SettleOverBudget = "over_budget"
	// SettleStopped is over budget too, of a query points were kept of before.
	SettleStopped   = "over_budget_stopped"
	SettleNotStored = "not_stored"
)

// SettleOutcomes is every settle outcome.
var SettleOutcomes = []string{SettleOK, SettleBackfilled, SettleHeld, SettleRefused, SettleFailed, SettlePartial, SettleUnreadable, SettleLate, SettleUnmeasured,
	SettleMissed, SettleOverBudget, SettleStopped, SettleNotStored}

// Point outcomes, closed: what a refused history read found of each point
// its comparisons read.
const (
	PointServed   = "served"
	PointWarming  = "warming"
	PointMissing  = "missing"
	PointCorrupt  = "corrupt"
	PointUnreadIO = "store_failed"
	// PointNoRoom is a point held whose read the Slot has no memory for.
	PointNoRoom = "no_room"
	// PointUnused is a point held for a read that came to nothing: the round
	// it was read for was given up, or its time had run out.
	PointUnused = "unused"
	// PointSliced is a point a slice of its Query Group asked for: a slice is
	// the shape of one round's read, and the next round's may be another, so
	// the points are the whole group's and answer none.
	PointSliced = "sliced"
	// PointRecent is a point of a read that reaches up to windows not settled
	// yet at its Slot - a comparison with the last periods. No later Slot's
	// would be either, so nothing is settled for it.
	PointRecent = "recent"
	// PointCoarse is a point of a query too coarse to be settled: its points
	// are further apart than the two reads of a window may be told by
	// (windowAtMost), or its Slots than a window waits for its first.
	PointCoarse = "coarse"
)

// PointOutcomes is every point outcome.
var PointOutcomes = []string{PointServed, PointWarming, PointMissing, PointCorrupt, PointUnreadIO, PointNoRoom, PointUnused, PointSliced, PointRecent, PointCoarse}

// Refusal is a history read the storage refused for the samples it would
// read: whose query it is, the source times its comparisons read, and how far
// behind the Slot the oldest is.
type Refusal struct {
	Query    Query
	Times    []int64
	Furthest time.Duration
	// Sliced is a read of a slice of the Query Group, not of all of it.
	Sliced bool
	// Recent is a read whose nearest point is of a window not settled yet at
	// its Slot.
	Recent bool
	// Step is the time between the query's points, and Interval that between
	// its Slots, zero when it is not known.
	Step, Interval time.Duration
	// MissingIsZero is a history some comparison of which takes a series that
	// is not there, or a null, for zero.
	MissingIsZero bool
	// Room is what the points are held against while they are handed on, the
	// Slot's own; nil holds them against nothing.
	Room execution.RetainedBytesReserver
}

// Window is a query's own window as a Slot has just read it: the read its
// points are settled by is the same one, later.
type Window struct {
	Query    Query
	Spec     execution.PhysicalQuerySpec
	Interval time.Duration // between the query's Slots
}

// Options wire a Keeper.
type Options struct {
	Store *Store
	Now   func() time.Time
	// Read is a physical query read again (uq.Client.Recheck).
	Read func(context.Context, execution.PhysicalQuerySpec, execution.ProviderSeriesSink) (execution.ProviderCompletion, error)
	// LeastForLater is the least a read of a query is given beyond the usual
	// (uq.Client.LeastForLater); nil gives every one the usual.
	LeastForLater func(execution.QueryPlanFacts) time.Duration
	// Permit grants a query permit nobody is waiting for, or refuses with why;
	// its yield is closed when a Slot's own query has to wait for one.
	Permit func() (release func(), yield <-chan struct{}, refused string)
	// ArrivedBy is how late the group's data comes as this process last
	// measured it, and false before it has (lookback.Engine.Arrival).
	ArrivedBy func(execution.QueryGroupIdentity) (Arrival, bool)
	// Room is whether the runtime Redis takes bytes more and stays under the
	// share of its memory the deployment is sized to.
	Room func(ctx context.Context, bytes uint64) (bool, error)
}

// Keeper settles the points of the queries whose history was refused, and
// answers their refused reads from them.
//
// It starts at a refusal and at nothing else. A comparison reads its history
// every Slot, so the first refusal comes with the first Slot, after a restart
// or a takeover as after a strategy is created: what this process knows of
// a query needs no record of its own to be handed over.
type Keeper struct {
	options Options

	mu      sync.Mutex
	queries map[Query]*kept
	due     []settle
	settled map[string]uint64
	points  map[string]uint64
	// rechecked is what became of the settled windows read again, and doubted
	// what was taken back of the points before them.
	rechecked map[string]uint64
	doubted   map[string]uint64
}

// churnPoints is the fewest points a day's rosters are spread over: one
// series gone at the second point of a day is not one gone at every point.
const churnPoints = 60

type kept struct {
	furthest    time.Duration
	refusedAt   time.Time
	since       time.Time // when the first point was kept, zero before one is
	arrival     Arrival
	aboutRead   bool      // whether what the store has of both was read
	windowEnd   int64     // the last window scheduled
	roomAsked   time.Time // when room was last asked for, zero before it was,
	room        bool      // whether there was,
	roomPoint   uint64    // and how many bytes a point it was asked for
	day         int64     // the day of the last point kept
	dayPoints   uint64    // that day's points this process kept,
	dayRosters  uint64    // and the bytes of the rosters they were first to have
	lastOutcome string
	lastSettled int64
	// failing is why the last window tried was left for later - no answer, or
	// one the Redis did not take - and empty once one is answered; until
	// again nothing more is read of the query, and from then a window at a
	// time: a storage that is down is asked once an interval, however many
	// windows wait for it.
	failing string
	again   time.Time
	// length is how far apart the query's windows are (windowLength), and
	// series how many the last one kept had.
	length time.Duration
	series int
	// missingIsZero is whether a comparison takes nothing said of a series
	// for zero: what is in doubt is then taken back by whole points.
	missingIsZero bool
	// releasedAt is the end of the last window a hold-up was found to have
	// ended in: what was before it is taken back.
	releasedAt int64
}

type settle struct {
	query    Query
	spec     execution.PhysicalQuerySpec
	at       time.Time
	backfill bool
	// recheck is a window settled, to be read again, and failing why it was
	// not the last time.
	recheck bool
	failing string
}

func (window settle) end() int64 { return window.spec.LogicalWindow.End }

// NewKeeper is a Keeper over options, all of them required.
func NewKeeper(options Options) (*Keeper, error) {
	if options.Store == nil || options.Now == nil || options.Read == nil || options.Permit == nil || options.ArrivedBy == nil || options.Room == nil {
		return nil, errors.New("alarmd historystore: a keeper needs its store, clock, reads, permits, arrival and room")
	}
	return &Keeper{options: options, queries: make(map[Query]*kept), settled: make(map[string]uint64), points: make(map[string]uint64),
		rechecked: make(map[string]uint64), doubted: make(map[string]uint64)}, nil
}

// Refused hears a refused history read and answers with every point it is
// for, or with nil when one of them is not held, for the caller to hand on
// and release.
func (keeper *Keeper) Refused(ctx context.Context, refusal Refusal) *Held {
	now := keeper.options.Now()
	keeper.mu.Lock()
	if outcome := refusal.notSettledFor(); outcome != "" {
		keeper.points[outcome] += uint64(len(refusal.Times))
		keeper.mu.Unlock()
		return nil
	}
	state, known := keeper.queries[refusal.Query]
	if !known {
		state = &kept{}
		keeper.queries[refusal.Query] = state
	}
	state.refusedAt, state.furthest = now, max(state.furthest, refusal.Furthest)
	state.missingIsZero = state.missingIsZero || refusal.MissingIsZero
	aboutRead := state.aboutRead
	keeper.mu.Unlock()
	if !aboutRead {
		// Not read, it is asked for again at the next refusal, and what this
		// process has found out itself in between stands.
		if about, err := keeper.options.Store.About(ctx, refusal.Query); err == nil {
			keeper.mu.Lock()
			state.aboutRead = true
			if state.since.IsZero() {
				state.since = about.Since
			}
			if about.Arrival.At.After(state.arrival.At) {
				state.arrival = about.Arrival
			}
			keeper.mu.Unlock()
		}
	}
	held, kept, corrupt, err := keeper.options.Store.Read(ctx, refusal.Query, refusal.Times, refusal.Room)
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	switch {
	case errors.Is(err, ErrNoRoom):
		keeper.points[PointNoRoom] += uint64(len(refusal.Times))
		return nil
	case err != nil:
		keeper.points[PointUnreadIO] += uint64(len(refusal.Times))
		return nil
	}
	keeper.points[PointCorrupt] += uint64(corrupt)
	for _, at := range refusal.Times {
		switch {
		case slices.Contains(kept, at):
		case state.since.IsZero(), time.Unix(at, 0).Before(state.since.Add(-ReadableFor)):
			// A point from before the query was first settled was never kept.
			keeper.points[PointWarming]++
		default:
			keeper.points[PointMissing]++
		}
	}
	if len(kept) != len(refusal.Times) || corrupt != 0 {
		// The points that are whole answer nothing without the others.
		keeper.points[PointServed] += uint64(len(kept) - corrupt)
		held.Release()
		return nil
	}
	held.count = func(outcome string) {
		keeper.mu.Lock()
		defer keeper.mu.Unlock()
		keeper.points[outcome] += uint64(len(kept))
	}
	return held
}

// notSettledFor is the outcome of refusal's points when nothing is settled for
// it, empty when it is.
func (refusal Refusal) notSettledFor() string {
	switch {
	case refusal.Sliced:
		return PointSliced
	case refusal.Recent:
		return PointRecent
	case refusal.Interval > 0 && windowLength(refusal.Step, refusal.Interval) == 0:
		return PointCoarse
	}
	return ""
}

// windowLength is how far apart the windows are that a query is settled by,
// whose points are step apart and whose Slots interval: a Slot's own window,
// or parts of it of whole points each, as short as windowAtLeast lets them be.
// It is zero for a query that is not settled: one of windows further apart
// than windowAtMost, or whose Slots come later than a window's first read.
func windowLength(step, interval time.Duration) time.Duration {
	if step <= 0 || interval <= 0 || interval > SettleDelay {
		return 0
	}
	length := min(step, interval)
	for length < interval && (length < windowAtLeast || interval%length != 0) {
		length = min(length+step, interval)
	}
	if length > windowAtMost {
		return 0
	}
	return length
}

// Current hears a Slot read a query's own window, and has it settled when the
// query's history is refused: this window, and the ones before it that this
// process has not scheduled and the storage still reads - a restart's or a
// takeover's gap.
func (keeper *Keeper) Current(window Window) {
	now := keeper.options.Now()
	end := window.Spec.LogicalWindow.End
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	state, known := keeper.queries[window.Query]
	if !known {
		return
	}
	length := windowLength(time.Duration(window.Spec.PlanFacts.StepMillis)*time.Millisecond, window.Interval)
	if length == 0 || end <= state.windowEnd {
		return
	}
	step, long := int64(length/time.Second), window.Spec.LogicalWindow.End-window.Spec.LogicalWindow.Start
	if length < window.Interval {
		long = step
	}
	oldest := max(state.windowEnd+step, now.Add(-ReadableFor).Unix())
	for at := end; at >= oldest; at -= step {
		spec, err := cutTo(window.Spec, at, long)
		if err != nil {
			break
		}
		keeper.due = append(keeper.due, settle{query: window.Query, spec: spec, at: time.Unix(at, 0).Add(SettleDelay),
			backfill: at <= end-int64(window.Interval/time.Second)})
	}
	state.windowEnd, state.length = end, length
}

// cutTo is spec's query read of the window of length seconds that ends at
// end, in spec's own or before it.
func cutTo(spec execution.PhysicalQuerySpec, end, length int64) (execution.PhysicalQuerySpec, error) {
	by, shorter := end-spec.LogicalWindow.End, spec.LogicalWindow.End-spec.LogicalWindow.Start-length
	if by == 0 && shorter == 0 {
		return spec, nil
	}
	part := spec
	part.Digest = ""
	for _, window := range []*execution.QueryWindow{&part.LogicalWindow, &part.ProviderRange, &part.AcceptedRange} {
		window.Start, window.End = window.Start+by+shorter, window.End+by
	}
	return execution.BuildPhysicalQuerySpec(part)
}

// Run settles the windows as they come due, until ctx is done.
func (keeper *Keeper) Run(ctx context.Context, tick time.Duration) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			keeper.Step(ctx)
		}
	}
}

// Step settles the windows due now, the oldest first - the one the storage
// stops reading soonest - and returns once they are. Of a query whose last
// one had no answer it is the latest alone that is tried.
func (keeper *Keeper) Step(ctx context.Context) {
	now := keeper.options.Now()
	keeper.mu.Lock()
	for query, state := range keeper.queries {
		// Read again, gone, or another worker's now.
		if now.Sub(state.refusedAt) > refusedRest {
			delete(keeper.queries, query)
		}
	}
	var ready, later []settle
	for _, window := range keeper.due {
		if _, kept := keeper.queries[window.query]; !kept {
			continue
		}
		if window.at.After(now) {
			later = append(later, window)
			continue
		}
		ready = append(ready, window)
	}
	slices.SortStableFunc(ready, func(left, right settle) int { return cmp.Compare(left.end(), right.end()) })
	// A query failing is tried by its latest window not read yet, the one the
	// storage is the likeliest to read: one that has no answer for windows a
	// little older would keep every other from its first read.
	latest := make(map[Query]int64)
	for _, window := range ready {
		if !window.recheck && !window.expired(now) {
			latest[window.query] = window.end()
		}
	}
	ready = slices.DeleteFunc(ready, func(window settle) bool {
		state := keeper.queries[window.query]
		if state.failing == "" || window.expired(now) {
			return false
		}
		waits := now.Before(state.again) || window.end() != latest[window.query]
		if waits {
			if window.recheck {
				window.failing = state.failing
			}
			later = append(later, window)
		}
		return waits
	})
	keeper.due = later
	keeper.mu.Unlock()
	var running sync.WaitGroup
	reads := newSideBySide()
	for _, windows := range sideBySide(ready) {
		series := keeper.seriesOf(windows[0])
		reads.begin(series)
		running.Add(1)
		go func() {
			defer func() {
				reads.end(series)
				running.Done()
			}()
			for _, window := range windows {
				attempt := keeper.settle
				if window.recheck {
					attempt = keeper.recheck
				}
				outcome, again := attempt(ctx, window)
				if again {
					keeper.putBack(window, outcome)
					continue
				}
				keeper.note(window, outcome)
				if !window.recheck {
					keeper.recheckLater(window, outcome)
				}
			}
		}()
	}
	running.Wait()
}

// sideBySideReads are the reads that run at once: readsAtOnce of them at most,
// and of as many series between them as seriesAtOnce, or a single one.
type sideBySideReads struct {
	mu            sync.Mutex
	ended         *sync.Cond
	reads, series int
}

func newSideBySide() *sideBySideReads {
	reads := &sideBySideReads{}
	reads.ended = sync.NewCond(&reads.mu)
	return reads
}

func (reads *sideBySideReads) begin(series int) {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	for !reads.fits(series) {
		reads.ended.Wait()
	}
	reads.reads, reads.series = reads.reads+1, reads.series+series
}

// fits is whether one more read, of series, may begin. Under mu.
func (reads *sideBySideReads) fits(series int) bool {
	return reads.reads == 0 || reads.reads < readsAtOnce && reads.series+series <= seriesAtOnce
}

func (reads *sideBySideReads) end(series int) {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	reads.reads, reads.series = reads.reads-1, reads.series-series
	reads.ended.Signal()
}

// seriesOf is how many series a read of window holds, by how many its query's
// last one had.
func (keeper *Keeper) seriesOf(window settle) int {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	state, known := keeper.queries[window.query]
	switch {
	case !known:
		return 0
	case window.recheck:
		return 3 * state.series
	}
	return state.series
}

// sideBySide is ready in what may be read side by side: each window by itself,
// and a query's windows to be rechecked one after the other.
func sideBySide(ready []settle) [][]settle {
	var groups [][]settle
	rechecked := make(map[Query]int)
	for _, window := range ready {
		if index, has := rechecked[window.query]; window.recheck && has {
			groups[index] = append(groups[index], window)
			continue
		}
		if window.recheck {
			rechecked[window.query] = len(groups)
		}
		groups = append(groups, []settle{window})
	}
	return groups
}

// expired is whether the storage is no longer read for window.
func (window settle) expired(now time.Time) bool {
	return now.Sub(time.Unix(window.end(), 0)) > ReadableFor
}

// putBack leaves window for later: for a permit or a measure when failing is
// empty, and otherwise, with the rest of its query's, for an interval.
func (keeper *Keeper) putBack(window settle, failing string) {
	now := keeper.options.Now()
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	state, known := keeper.queries[window.query]
	if window.recheck && known && failing != "" {
		// It waits by itself: a second read that fails keeps no window from
		// its first.
		window.failing, window.at = failing, now.Add(min(state.length, retryAfter))
		keeper.due = append(keeper.due, window)
		return
	}
	keeper.due = append(keeper.due, window)
	if known && failing != "" {
		state.failing, state.again = failing, now.Add(min(state.length, retryAfter))
	}
}

// givenUp is what became of a window nobody read in time: what its query was
// left for later for, or that no permit was free.
func (keeper *Keeper) givenUp(query Query) string {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	if state, known := keeper.queries[query]; known && state.failing != "" {
		return state.failing
	}
	return SettleMissed
}

func (keeper *Keeper) note(window settle, outcome string) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	if window.recheck {
		keeper.rechecked[outcome]++
		return
	}
	keeper.settled[outcome]++
	if state, known := keeper.queries[window.query]; known {
		state.lastOutcome = outcome
		switch outcome {
		case SettleOK, SettleBackfilled, SettleRefused, SettlePartial, SettleUnreadable, SettleOverBudget, SettleStopped:
			// The storage answered, and the Redis when it was asked.
			state.failing, state.again = "", time.Time{}
		}
		if outcome == SettleOK || outcome == SettleBackfilled || outcome == SettleHeld {
			state.lastSettled = max(state.lastSettled, window.end())
		}
	}
}

// arrival is how late query's data comes: the latest measure of it, this
// process's or - before it has one - that of whoever settled it last, and
// false when there is none of the last day.
func (keeper *Keeper) arrival(ctx context.Context, query Query) (Arrival, bool) {
	own, measured := keeper.options.ArrivedBy(query.QueryGroup)
	keeper.mu.Lock()
	state, known := keeper.queries[query]
	if !known {
		keeper.mu.Unlock()
		return Arrival{}, false
	}
	news := measured && own.At.After(state.arrival.At)
	if news {
		state.arrival = own
	}
	latest, furthest := state.arrival, state.furthest
	keeper.mu.Unlock()
	if news {
		// Not kept, the next measure is: a worker that takes over in between
		// goes by the one before, or measures its own.
		_ = keeper.options.Store.KeepArrival(ctx, query, own, furthest)
	}
	return latest, !latest.At.IsZero() && keeper.options.Now().Sub(latest.At) <= arrivalLasts
}

// settle reads window and keeps its points, and is what became of it - or,
// with again, why it is to be tried again: empty while it waits, for a permit
// or for a measure of how late its data comes. A read without an answer and a
// write that failed are tried again for as long as the storage reads the
// window, since an outage of minutes would otherwise be a gap every later
// comparison finds; an answer that is refused, partial or unreadable is what
// the storage has to say of it.
func (keeper *Keeper) settle(ctx context.Context, window settle) (outcome string, again bool) {
	arrival, measured := keeper.arrival(ctx, window.query)
	expired := window.expired(keeper.options.Now())
	switch {
	case measured && arrival.Past > SettleDelay:
		return SettleLate, false
	case measured && arrival.Confirmed && expired:
		return keeper.givenUp(window.query), false
	case measured && arrival.Confirmed:
	case expired:
		return SettleUnmeasured, false
	default:
		return "", true
	}
	times := timesOf(window.spec)
	if len(times) == 0 {
		return SettleUnreadable, false
	}
	if window.backfill {
		held, kept, corrupt, err := keeper.options.Store.Read(ctx, window.query, times, nil)
		if held.Release(); err == nil && len(kept) == len(times) && corrupt == 0 {
			return SettleHeld, false
		}
	}
	sink, outcome, again := keeper.readPoints(ctx, window)
	if sink == nil {
		return outcome, again
	}
	outcome = keeper.keep(ctx, window, sink)
	return outcome, outcome == SettleNotStored
}

// readPoints reads window whole, or says why it did not: with again it is to
// be tried again, empty while it waits for a permit.
func (keeper *Keeper) readPoints(ctx context.Context, window settle) (points *pointSink, outcome string, again bool) {
	release, yield, refused := keeper.options.Permit()
	if refused != "" {
		return nil, "", true
	}
	given := readTimeout
	if keeper.options.LeastForLater != nil {
		given = max(given, keeper.options.LeastForLater(window.spec.PlanFacts))
	}
	readCtx, cancel := context.WithTimeout(ctx, given)
	defer cancel()
	go func() {
		select {
		case <-yield:
			cancel()
		case <-readCtx.Done():
		}
	}()
	times := timesOf(window.spec)
	sink := &pointSink{points: make(map[int64]Point, len(times)), field: window.spec.PlanFacts.Normalization.CanonicalValueField}
	for _, at := range times {
		sink.points[at] = Point{}
	}
	completion, err := keeper.options.Read(readCtx, window.spec, sink)
	yielded := err != nil && readCtx.Err() != nil && ctx.Err() == nil && isClosed(yield)
	release()
	switch {
	case yielded:
		return nil, "", true
	case err != nil:
		return nil, SettleFailed, true
	case completion.Completeness == execution.CompletenessUnavailable && sampleLimited(completion):
		return nil, SettleRefused, false
	case completion.Completeness == execution.CompletenessUnavailable:
		return nil, SettleFailed, true
	case completion.Completeness != execution.CompletenessFull || completion.RouteFacts.Truncation != nil:
		return nil, SettlePartial, false
	case sink.unreadable:
		return nil, SettleUnreadable, false
	}
	return sink, "", false
}

// keep writes the points a settling read collected, while there is room for
// what the query will come to hold: asked for every roomLasts, and once there
// was some again when a point has come to take a quarter more than it was asked
// for, by its series or by how they come and go.
func (keeper *Keeper) keep(ctx context.Context, window settle, sink *pointSink) string {
	keeper.mu.Lock()
	state, known := keeper.queries[window.query]
	if !known {
		keeper.mu.Unlock()
		return SettleMissed
	}
	day := window.end() / 86400
	// A series' coming or going has a part of the roster written again. What
	// that takes a point is what the day's points took past one roster - the
	// day before's, at the first of a day - and a day's one roster is asked
	// for beside the points.
	perPoint := uint64(sink.series) * pointBytes
	if once := uint64(sink.series) * seriesBytes; state.dayRosters > once {
		perPoint += (state.dayRosters - once) / max(state.dayPoints, churnPoints)
	}
	now, noRoom := keeper.options.Now(), SettleOverBudget
	furthest, room, held := state.furthest, state.room, time.Duration(0)
	if !state.since.IsZero() {
		held, noRoom = now.Sub(state.since), SettleStopped
	}
	ask := state.roomAsked.IsZero() || now.Sub(state.roomAsked) >= roomLasts || room && 4*perPoint > 5*state.roomPoint
	keeper.mu.Unlock()
	if ask {
		// The days held already are in what the Redis uses; what is not yet
		// is a day at the least, the one being written.
		var err error
		if room, err = keeper.options.Room(ctx, bytesFor(window.spec, perPoint, uint64(sink.series)*seriesBytes, max(furthest+expiryMargin-held, 24*time.Hour))); err != nil {
			return SettleNotStored
		}
		var since time.Time
		if room {
			// Read again each time: it is kept as long as the points are read.
			if since, err = keeper.options.Store.Since(ctx, window.query, now, furthest); err != nil {
				return SettleNotStored
			}
		}
		keeper.mu.Lock()
		if state.roomAsked, state.room, state.roomPoint = now, room, perPoint; room {
			state.since = since
		}
		keeper.mu.Unlock()
	}
	if !room {
		return noRoom
	}
	rosterBytes, err := keeper.options.Store.Write(ctx, window.query, furthest, sink.points)
	if err != nil {
		return SettleNotStored
	}
	keeper.mu.Lock()
	if state.day != day {
		state.day, state.dayPoints, state.dayRosters = day, 0, 0
	}
	if !window.recheck {
		state.dayPoints += uint64(len(sink.points))
	}
	state.dayRosters += rosterBytes
	state.series = sink.series
	keeper.mu.Unlock()
	if window.backfill {
		return SettleBackfilled
	}
	return SettleOK
}

// timesOf is the source times spec's query answers in the window it accepts.
func timesOf(spec execution.PhysicalQuerySpec) []int64 {
	step := spec.PlanFacts.StepMillis / 1000
	if step <= 0 {
		return nil
	}
	var times []int64
	for at := spec.AcceptedRange.Start; at < spec.AcceptedRange.End; at += step {
		times = append(times, at)
	}
	return times
}

func isClosed(yield <-chan struct{}) bool {
	select {
	case <-yield:
		return true
	default:
		return false
	}
}

func sampleLimited(completion execution.ProviderCompletion) bool {
	return slices.ContainsFunc(completion.RouteFacts.Attempts, func(attempt execution.RouteAttemptFact) bool {
		return attempt.Rejection != nil && attempt.Rejection.Class == execution.RejectionClassVMSampleLimit
	})
}

// pointSink collects a read's series by their source time.
type pointSink struct {
	points map[int64]Point
	field  string
	series int
	// unreadable is a record this store has no form for: a time outside the
	// window, or a value that is neither a number nor null.
	unreadable bool
}

func (sink *pointSink) ConsumeProviderSeries(_ context.Context, batch execution.ProviderSeriesBatch) error {
	sink.series++
	for index := range batch.Dataset.Len() {
		record, _ := batch.Dataset.Record(index)
		point, expected := sink.points[record.SourceTime()]
		raw, has := record.Value(sink.field)
		value, readable := valueOf(raw)
		if !expected || !has || !readable {
			sink.unreadable = true
			return nil
		}
		point[execution.SeriesIdentityDigest(record.DimensionIdentityDigest())] = value
	}
	return nil
}

func valueOf(raw json.RawMessage) (Value, bool) {
	text := strings.TrimSpace(string(raw))
	if text == "null" {
		return Value{Null: true}, true
	}
	number, err := strconv.ParseFloat(text, 64)
	return Value{Number: number}, err == nil
}

// bytesFor is what span of a query's points takes, at perPoint each and a
// roster a day.
func bytesFor(spec execution.PhysicalQuerySpec, perPoint, roster uint64, span time.Duration) uint64 {
	steps := uint64(span/time.Second)/uint64(spec.PlanFacts.StepMillis/1000) + 1
	days := uint64(span/(24*time.Hour)) + 1
	return steps*perPoint + days*roster
}

// Reading is what a query's store is at. Since is zero before a point is
// kept, and ServesFrom with it.
type Reading struct {
	Since       time.Time
	ServesFrom  time.Time
	LastOutcome string
	LastSettled int64
}

// Readings is where each query's store is, of those whose history this
// process has seen refused.
func (keeper *Keeper) Readings() map[Query]Reading {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	readings := make(map[Query]Reading, len(keeper.queries))
	for query, state := range keeper.queries {
		reading := Reading{Since: state.since, LastOutcome: state.lastOutcome, LastSettled: state.lastSettled}
		if !state.since.IsZero() {
			reading.ServesFrom = state.since.Add(state.furthest)
		}
		readings[query] = reading
	}
	return readings
}

// Queries is how many queries' history this process has seen refused and
// settles.
func (keeper *Keeper) Queries() int {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	return len(keeper.queries)
}

// Rechecks is how many settled windows were read again, by outcome, and how
// much was taken back of the points before them, by what.
func (keeper *Keeper) Rechecks() (rechecked, doubted map[string]uint64) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	rechecked, doubted = make(map[string]uint64, len(RecheckOutcomes)), make(map[string]uint64, len(Doubts))
	for _, outcome := range RecheckOutcomes {
		rechecked[outcome] = keeper.rechecked[outcome]
	}
	for _, what := range Doubts {
		doubted[what] = keeper.doubted[what]
	}
	return rechecked, doubted
}

// Stats is how many windows were settled and points answered, by outcome.
func (keeper *Keeper) Stats() (settled, points map[string]uint64) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	settled, points = make(map[string]uint64, len(SettleOutcomes)), make(map[string]uint64, len(PointOutcomes))
	for _, outcome := range SettleOutcomes {
		settled[outcome] = keeper.settled[outcome]
	}
	for _, outcome := range PointOutcomes {
		points[outcome] = keeper.points[outcome]
	}
	return settled, points
}
