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
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// partsSideBySide is how many parts of a query are read at once at most,
	// as many as a Slot's slices are.
	partsSideBySide = 4
	// partsNoOlderThan is how long before now a query's window may end for it
	// to be read in parts: a storage refuses points of a day ago to a tenth
	// of the series it answers current ones of, and a comparison's history
	// is answered from its settled points.
	partsNoOlderThan = time.Hour
	// partValuesListed is how many values of a dimension a cut is made by, and
	// partValuesWithin how long they are listed for.
	partValuesListed = 10_000
	partValuesWithin = 20 * time.Second
	// partsReadLater is the least a later read of a query read in parts is
	// given: as many parts as there may be, two at once.
	partsReadLater = 2 * time.Minute
	// partsKeptUnread is how long a query's cut is kept with nobody reading it.
	partsKeptUnread = 24 * time.Hour
)

// PartPermit is a permit of one more part read beside a query's first. Yield is
// closed when a query waits for it.
type PartPermit interface {
	Yield() <-chan struct{}
	Release()
}

// PartsRead is one query read in parts: how many it was to be read in and were,
// how many of them again, and the result of each request sent for one.
type PartsRead struct {
	Of, Read, Again int
	Results         []string
	// Most is set on one refused in as many parts as a query is read in.
	Most bool
}

// partsReading is what a client reads queries in parts by.
type partsReading struct {
	permit  func() (PartPermit, bool)
	observe func(PartsRead)

	mu   sync.Mutex
	cuts map[execution.QueryRevision]*partsCut
	// seen is the queries that can be read in parts, cut or not.
	seen map[execution.QueryRevision]*partsSeen
}

// partsBeside is what is under way of the queries read in parts beside their
// rounds, for the tests to wait for (AwaitPartsBesideForTest).
var partsBeside sync.WaitGroup

// partsCut is the parts one query is read in from its next read on. It is
// learnt from what the formal read of the query's own points is refused, or
// waited out in, and handed to the next owner of its Query Groups
// (HandOverParts): one that is handed none learns it again.
type partsCut struct {
	of    execution.HighestInParts
	parts []queryPart
	// most is set once a part refused is cut no smaller. That part is read
	// first then, and no other after it is refused: they would not have the
	// query answered.
	most bool
	// values is the listed values of the dimension cut on, none until they
	// are listed or where they cannot be.
	values []string
	// listing is set while they are.
	listing bool
	used    time.Time
	// trial is set until a query waited out is known to be too large.
	trial *partsTrial
	// slow is the part that alone was waited out in a round that had no time
	// for enough of the others to say why.
	slow *queryPart
	// wholeAt is when the query was last read whole and not answered so. It is
	// zero on one cut for the first time, whose storage may have been in a state
	// not to answer it in those rounds alone: it is read whole beside the first
	// round answered in parts (tryWhole).
	wholeAt time.Time
	// stands is set on a cut handed over, which the values listed since do not
	// replace: they tell a part cut later alone.
	stands bool
	// last is how the formal read of each Query Group's round last went.
	last map[execution.QueryGroupIdentity]PartsReading
}

// PartsReading is how a Query Group's query is read in parts now, and how its
// last round's was: ReadAt is zero before one, NotRead the part not answered,
// AtMost set where that one was refused and is cut no smaller.
type PartsReading struct {
	Of      int
	ReadAt  time.Time
	Took    time.Duration
	NotRead string
	AtMost  bool
}

// PartsReadings is every Query Group whose query this process reads in parts.
func (client *Client) PartsReadings() map[execution.QueryGroupIdentity]PartsReading {
	readings := map[execution.QueryGroupIdentity]PartsReading{}
	if client == nil || client.parts == nil {
		return readings
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	for _, cut := range client.parts.cuts {
		for queryGroup, reading := range cut.last {
			reading.Of = len(cut.parts)
			readings[queryGroup] = reading
		}
	}
	return readings
}

// note keeps how attempt's read in parts went.
func (reading *partsReading) note(attempt queryIdentity, fact execution.QueryPartsFact, now time.Time, took time.Duration) {
	if !attempt.Primary {
		return
	}
	reading.mu.Lock()
	defer reading.mu.Unlock()
	if cut := reading.cuts[attempt.Spec.PlanFacts.QueryRevision]; cut != nil {
		cut.last[attempt.QueryGroup] = PartsReading{ReadAt: now, Took: took, NotRead: fact.Failed, AtMost: fact.Most}
	}
}

// WithParts has a query a storage refuses for its samples, or does not answer
// in the time it has, read in parts from the next time on, where its answer can
// be made of them (HighestInPartsOf).
// permit is one more query permit when one is free and nobody waits for it,
// nil for never; observe hears each query read in parts.
func (client *Client) WithParts(permit func() (PartPermit, bool), observe func(PartsRead)) *Client {
	if client != nil {
		client.parts = &partsReading{permit: permit, observe: observe, cuts: map[execution.QueryRevision]*partsCut{},
			seen: map[execution.QueryRevision]*partsSeen{}}
	}
	return client
}

// InParts is how many parts the query of facts is read in now, zero for one
// read whole.
func (client *Client) InParts(facts execution.QueryPlanFacts) int {
	if client == nil || client.parts == nil {
		return 0
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	if cut := client.parts.cuts[facts.QueryRevision]; cut != nil && cut.trial == nil {
		return len(cut.parts)
	}
	return 0
}

// LeastForLater is the least time a later read of facts' query needs, zero for
// one read whole. A round's own read has its deadline, a later one what its
// reader gives it.
func (client *Client) LeastForLater(facts execution.QueryPlanFacts) time.Duration {
	if client.InParts(facts) == 0 {
		return 0
	}
	return partsReadLater
}

// partsOfWindow is whether attempt's window is one a query is read in parts for
// (partsNoOlderThan).
func (client *Client) partsOfWindow(attempt queryIdentity) bool {
	return client.now().Unix()-attempt.Spec.LogicalWindow.End <= int64(partsNoOlderThan/time.Second)
}

// cutOf is what attempt is read in parts by; false reads it whole.
func (client *Client) cutOf(attempt queryIdentity) (partsCut, bool) {
	if client.parts == nil || !attempt.Slice.IsZero() || !client.partsOfWindow(attempt) {
		return partsCut{}, false
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	cut := client.parts.cuts[attempt.Spec.PlanFacts.QueryRevision]
	if cut == nil || cut.trial != nil && (!attempt.Primary || attempt.Spec.LogicalWindow.End <= cut.trial.after) {
		return partsCut{}, false
	}
	if len(cut.of.Dimensions) == 0 {
		// Handed over, and read here for the first time.
		of, can := execution.HighestInPartsOf(attempt.Spec.PlanFacts)
		if !can {
			return partsCut{}, false
		}
		cut.of = of
		client.listValues(attempt.Spec, cut)
	}
	cut.used = client.now()
	return partsCut{of: cut.of, parts: slices.Clone(cut.parts), most: cut.most, trial: cut.trial}, true
}

// refusedForSamples is whether completion is of a read a storage refused for
// the samples it takes.
func refusedForSamples(completion execution.ProviderCompletion) bool {
	return completion.Completeness == execution.CompletenessUnavailable && slices.ContainsFunc(completion.RouteFacts.Attempts, func(attempt execution.RouteAttemptFact) bool {
		return attempt.Rejection != nil && attempt.Rejection.Class == execution.RejectionClassVMSampleLimit
	})
}

// learn has the query of attempt, refused whole, read in parts from now on, and
// says whether it will be. The parts are by digit until the values are listed.
func (client *Client) learn(attempt queryIdentity) bool {
	of, can := client.partsOf(attempt)
	if !can {
		return false
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	revision := attempt.Spec.PlanFacts.QueryRevision
	client.parts.see(revision, client.now()).waited = 0
	if cut := client.parts.cuts[revision]; cut != nil {
		if cut.trial != nil {
			cut.trial = nil
		}
		if _, known := cut.last[attempt.QueryGroup]; !known {
			cut.last[attempt.QueryGroup] = PartsReading{}
		}
		return true
	}
	client.cutAnew(attempt, of)
	return true
}

// cutAnew cuts attempt's query, and lets go of those nobody reads any more. The
// reading's lock is held.
func (client *Client) cutAnew(attempt queryIdentity, of execution.HighestInParts) *partsCut {
	reading, now := client.parts, client.now()
	for revision, cut := range reading.cuts {
		if now.Sub(cut.used) > partsKeptUnread {
			delete(reading.cuts, revision)
		}
	}
	revision := attempt.Spec.PlanFacts.QueryRevision
	cut := &partsCut{of: of, parts: queryPart{dimension: of.Dimensions[0]}.cut(nil, partsMost), used: now,
		last: map[execution.QueryGroupIdentity]PartsReading{attempt.QueryGroup: {}}}
	if reading.see(revision, now).merged {
		cut.wholeAt = now
	}
	reading.cuts[revision] = cut
	client.listValues(attempt.Spec, cut)
	return cut
}

// beside has read run beside the rounds for within at most, on a permit that is
// free now, and says whether there is one. A query that waits is given it back:
// ctx ends, and gaveWay says so.
func (reading *partsReading) beside(within time.Duration, read func(ctx context.Context, gaveWay func() bool)) bool {
	if reading.permit == nil {
		return false
	}
	permit, free := reading.permit()
	if !free {
		return false
	}
	partsBeside.Add(1)
	go func() {
		defer partsBeside.Done()
		defer permit.Release()
		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()
		var gaveWay atomic.Bool
		go func() {
			select {
			case <-permit.Yield():
				gaveWay.Store(true)
				cancel()
			case <-ctx.Done():
			}
		}()
		read(ctx, gaveWay.Load)
	}()
	return true
}

// listValues lists the values cut is made by, beside the rounds, and has the
// query cut by them once they are there: whatever it was cut into without them
// was a guess. With no permit free they are listed when a part is next too
// large (cutLarge). The reading's lock is held.
func (client *Client) listValues(spec execution.PhysicalQuerySpec, cut *partsCut) {
	if cut.values != nil || cut.listing {
		return
	}
	reading := client.parts
	cut.listing = reading.beside(partValuesWithin, func(ctx context.Context, _ func() bool) {
		values, err := client.DimensionValues(ctx, spec, cut.of.Dimensions, partValuesListed, 0)
		dimension := partDimension(cut.of.Dimensions, values)
		reading.mu.Lock()
		defer reading.mu.Unlock()
		cut.listing = false
		if cut.stands {
			dimension = cut.parts[0].dimension
		}
		if err != nil || len(values[dimension]) == 0 {
			return
		}
		if cut.values = values[dimension]; !cut.stands {
			cut.parts, cut.most = queryPart{dimension: dimension}.cut(values[dimension], partsMost), false
		}
	})
}

// cutAgain has the parts a round was refused by themselves, and those it was
// waited out in while the storage answered the others, read in parts of their
// own from now on, and says whether any will be, and whether one was too large:
// a query is read in partsMost at most, and they share alike what is left of
// that, the first of them where there are not two for each. Where the values
// could not be listed they are asked for once more. The parts it had no time for
// are read first.
func (client *Client) cutAgain(run *partsRun) (again, large bool) {
	if !run.attempt.Primary {
		return false, false
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	cut := client.parts.cuts[run.attempt.Spec.PlanFacts.QueryRevision]
	if cut == nil {
		return false, false
	}
	unread := slices.Concat(run.unread, run.cut.parts[run.next:])
	parts := cut.tooLarge(run, unread)
	if len(parts) == 0 {
		cut.readFirst(unread)
		return false, false
	}
	return client.cutLarge(run.attempt.Spec, cut, parts, len(run.refused) > 0, unread), true
}

// cutLarge is cutAgain of large, of which the first is refused or waited out.
// The reading's lock is held.
func (client *Client) cutLarge(spec execution.PhysicalQuerySpec, cut *partsCut, large []queryPart, refused bool, unread []queryPart) bool {
	listing := cut.listing
	client.listValues(spec, cut)
	large = slices.DeleteFunc(large, func(part queryPart) bool { return !slices.ContainsFunc(cut.parts, part.same) })
	if len(large) == 0 {
		// Cut otherwise since: listed, or by another read of the query.
		return true
	}
	left := partsMost - len(cut.parts)
	large = large[:min(len(large), max(1, left/2))]
	var parts []queryPart
	for _, part := range cut.parts {
		if slices.ContainsFunc(large, part.same) {
			parts = append(parts, part.cut(cut.values, 1+left/len(large))...)
		} else {
			parts = append(parts, part)
		}
	}
	if len(parts) == len(cut.parts) {
		if refused {
			cut.most = true
			cut.parts = slices.Insert(slices.DeleteFunc(cut.parts, large[0].same), 0, large[0])
		} else {
			cut.readFirst(unread)
		}
		return listing
	}
	cut.parts, cut.most = parts, false
	cut.readFirst(unread)
	return true
}

func (part queryPart) same(other queryPart) bool {
	return part.dimension == other.dimension && slices.Equal(part.ends, other.ends) && slices.EqualFunc(part.but, other.but, slices.Equal)
}

var errPartsUnread = errors.New("alarmd access uq: a query's parts were not all read")

// String names part as an operator may look for it: channel ends in [3], or
// has none of the others' ends.
func (part queryPart) String() string {
	slice := part.slice()
	said := part.dimension
	for index, condition := range slice.Conditions {
		if index > 0 {
			said += " and"
		}
		if condition.Negated {
			said += " not"
		}
		said += " " + condition.Pattern
	}
	return said
}

// discardedSeries is the sink of a part's request, whose series are gathered
// (partRequest) and not handed on.
type discardedSeries struct{}

func (discardedSeries) ConsumeProviderSeries(context.Context, execution.ProviderSeriesBatch) error {
	return errPartsUnread
}

// partRequest is a query's request for one of its parts: the ranked series
// alone, before the metric merge, gathered as the storage answers them rather
// than handed on.
type partRequest struct {
	slice   execution.InputSlice
	merge   string
	queries []execution.QueryClause
	started time.Time
	hold    func(context.Context, uint64) error

	series     []partSeries
	held       uint64
	status     *responseStatus
	partial    *bool
	tables     []string
	receivedAt int64
}

func (part *partRequest) take(ctx context.Context, series responseSeries, encodedBytes uint64) error {
	read, err := readPartSeries(series, encodedBytes, part.queries)
	if err != nil {
		return err
	}
	if err := part.hold(ctx, encodedBytes); err != nil {
		return err
	}
	part.held += encodedBytes
	part.series = append(part.series, read)
	return nil
}

// partsRun is one read of a query in parts.
type partsRun struct {
	client  *Client
	caller  context.Context
	attempt queryIdentity
	cut     partsCut
	merge   *highestMerge
	hold    func(context.Context, uint64) error
	release func(uint64)
	started time.Time
	stop    context.CancelFunc

	mu      sync.Mutex
	next    int
	reading int
	slowest time.Duration
	answers []*partRequest
	stats   execution.ProviderStats
	fact    execution.QueryPartsFact
	results []string
	// failed is the part the query is not answered for, the first one, and
	// ended set once none is read after it. refused are the parts refused for
	// their samples and waited those waited out, which end no other's read: all
	// there are, are cut for the next round. unread are those begun with too
	// little of the round left.
	// found is how many were answered with series.
	failed          *partFailure
	ended           bool
	found           int
	refused, waited []queryPart
	unread          []queryPart
	held            uint64
	running         sync.WaitGroup
}

// partFailure is what became of the part a query was not answered for.
type partFailure struct {
	part       queryPart
	completion execution.ProviderCompletion
	err        error
}

// executeInParts reads attempt a part at a time, some side by side, and hands
// on the one answer they make. A part that is not answered leaves the query
// without one: the highest of the others are not the highest of all. One not
// answered for a reason of the moment is read once more, while there is time.
// Those after one refused for its samples or timed out are read all the same, to
// know which of them are too, as long as a refused one can be cut.
func (client *Client) executeInParts(callerCtx, ctx context.Context, attempt queryIdentity, cut partsCut, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	partsCtx, stop := context.WithCancel(ctx)
	defer stop()
	run := &partsRun{client: client, caller: callerCtx, attempt: attempt, cut: cut, started: client.now(), stop: stop,
		merge: newHighestMerge(cut.of, attempt.Spec.PlanFacts.QueryList), fact: execution.QueryPartsFact{Of: len(cut.parts)}}
	run.hold, run.release = func(context.Context, uint64) error { return nil }, func(uint64) {}
	if reserver, reserves := sink.(execution.RetainedBytesReserver); reserves {
		run.hold, run.release = reserver.ReserveRetainedBytes, reserver.ReleaseRetainedBytes
	}
	run.reading = 1
	run.lane(partsCtx, nil)
	run.running.Wait()
	defer func() { run.release(run.held) }()
	completion, err := run.answer(ctx, sink)
	client.settleTrial(run)
	client.afterParts(run)
	client.parts.note(attempt, run.fact, client.now(), client.now().Sub(run.started))
	if client.parts.observe != nil {
		client.parts.observe(PartsRead{Of: run.fact.Of, Read: run.fact.Read, Again: run.fact.Again, Results: run.results, Most: run.fact.Most})
	}
	return completion, err
}

// lane reads one part after another, until none is left or one is not
// answered, or with a permit of its own until a query waits for it.
func (run *partsRun) lane(ctx context.Context, permit PartPermit) {
	for {
		if permit != nil {
			select {
			case <-permit.Yield():
				run.end()
				return
			default:
			}
		} else {
			run.widen(ctx)
		}
		index, some := run.take(ctx)
		if !some {
			run.end()
			return
		}
		run.read(ctx, index)
	}
}

// widen has more parts read beside this one, on the permits free now.
func (run *partsRun) widen(ctx context.Context) {
	for run.client.parts.permit != nil {
		run.mu.Lock()
		more := !run.ended && run.reading < min(partsSideBySide, len(run.cut.parts)-run.next)
		run.mu.Unlock()
		if !more {
			return
		}
		permit, free := run.client.parts.permit()
		if !free {
			return
		}
		run.mu.Lock()
		run.reading++
		run.fact.SideBySide = max(run.fact.SideBySide, run.reading)
		run.mu.Unlock()
		run.running.Add(1)
		go func() {
			defer run.running.Done()
			defer permit.Release()
			run.lane(ctx, permit)
		}()
	}
}

func (run *partsRun) take(ctx context.Context) (int, bool) {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.ended || run.next == len(run.cut.parts) || ctx.Err() != nil {
		return 0, false
	}
	run.next++
	return run.next - 1, true
}

func (run *partsRun) end() {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.reading--
}

func (run *partsRun) read(ctx context.Context, index int) {
	part, waited := run.cut.parts[index], false
	for again := false; ; again = true {
		started := run.client.now()
		request := &partRequest{slice: part.slice(), merge: run.cut.of.Reference, queries: run.attempt.Spec.PlanFacts.QueryList, started: run.started, hold: run.hold}
		attempt := run.attempt
		attempt.Part = request
		completion, err := run.client.executeRequest(run.caller, ctx, attempt, discardedSeries{}, nil)
		took := run.client.now().Sub(started)
		if err == nil && completion.Completeness != execution.CompletenessUnavailable {
			run.answered(request, completion, took)
			return
		}
		run.release(request.held)
		waited = waited || waitedOut(completion, err, run.attempt.Budget, started, started.Add(took))
		if run.notAnswered(ctx, part, completion, err, again, waited) {
			return
		}
	}
}

func (run *partsRun) answered(request *partRequest, completion execution.ProviderCompletion, took time.Duration) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.answers, run.held = append(run.answers, request), run.held+request.held
	run.fact.Read++
	if len(request.series) > 0 {
		run.found++
	}
	run.results = append(run.results, PartAnswered)
	run.slowest = max(run.slowest, took)
	run.stats.Bytes += completion.Stats.Bytes
	run.stats.DecodeMillis += completion.Stats.DecodeMillis
	run.stats.BodyMillis += completion.Stats.BodyMillis
	run.stats.BodyMicros += completion.Stats.BodyMicros
}

// notAnswered is whether that is what the part comes to, and the query with it;
// false has the part read again. It ends the reads of the other parts, unless
// the part is timed out, or refused for its samples in a round that can cut it.
// waited is whether a request for it was waited out.
func (run *partsRun) notAnswered(ctx context.Context, part queryPart, completion execution.ProviderCompletion, err error, again, waited bool) bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.ended {
		// By the part not answered before it.
		return true
	}
	result, transient := partResult(completion, err)
	run.results = append(run.results, result)
	left := time.Duration(1)
	if deadline, bounded := ctx.Deadline(); bounded {
		left = time.Until(deadline)
	}
	if transient && !again && ctx.Err() == nil && left > run.slowest {
		run.fact.Again++
		return false
	}
	if run.failed == nil {
		run.failed = &partFailure{part: part, completion: completion, err: err}
		run.fact.Failed = part.String()
	}
	switch {
	case result == PartRefused:
		run.refused = append(run.refused, part)
		if run.attempt.Primary && !run.cut.most {
			return true
		}
	case waited:
		run.waited = append(run.waited, part)
		return true
	case partTimedOut(completion, err):
		run.unread = append(run.unread, part)
		return true
	}
	run.ended = true
	run.stop()
	return true
}

// Results of one request for a part.
const (
	PartAnswered  = "answered"
	PartTransient = "transient"
	PartRefused   = "sample_limit"
	PartFailed    = "failed"
)

// PartResults is every one of them.
var PartResults = []string{PartAnswered, PartTransient, PartRefused, PartFailed}

func partResult(completion execution.ProviderCompletion, err error) (result string, transient bool) {
	switch {
	case err != nil:
		transient = execution.TransientFailure(err)
	case refusedForSamples(completion):
		return PartRefused, false
	default:
		transient = slices.ContainsFunc(completion.RouteFacts.Attempts, execution.TransientAttempt)
	}
	if transient {
		return PartTransient, true
	}
	return PartFailed, false
}

// partTimedOut is whether a request ran into the round's deadline.
func partTimedOut(completion execution.ProviderCompletion, err error) bool {
	if err != nil {
		var broken *bodyFailureError
		return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &broken) && broken.code == contract.ReasonQueryTimeout
	}
	return slices.ContainsFunc(completion.RouteFacts.Attempts, func(attempt execution.RouteAttemptFact) bool {
		return attempt.ReasonCode == execution.ReasonCode(contract.ReasonQueryTimeout)
	})
}

// answer is what the query comes to, once no part is being read.
func (run *partsRun) answer(ctx context.Context, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	client, attempt := run.client, run.attempt
	if failed := run.failed; failed != nil {
		completion := failed.completion
		cut, large := client.cutAgain(run)
		run.fact.Most = large && !cut
		if failed.err != nil {
			return completion, fmt.Errorf("part %s: %w", failed.part, failed.err)
		}
		if refusedForSamples(completion) {
			completion.RouteFacts.Attempts[0].AskedOtherwise = cut
		}
		completion.RouteFacts.Parts = &run.fact
		completion.Stats.QueryMillis = uint64(client.now().Sub(run.started).Milliseconds())
		return completion, nil
	}
	if run.fact.Read < len(run.cut.parts) {
		// No part failed and one was not read: the read was ended.
		return execution.ProviderCompletion{}, errors.Join(ctx.Err(), run.caller.Err(), errPartsUnread)
	}
	session := client.newSeriesDecoder(attempt, sink, nil)
	session.framed = true
	var status *responseStatus
	var partial *bool
	var tables []string
	for _, part := range run.answers {
		run.merge.add(part.series)
		session.receivedAt = max(session.receivedAt, part.receivedAt)
		if part.status != nil && (status == nil || status.Code == "") {
			status = part.status
		}
		if part.partial != nil && (partial == nil || *part.partial) {
			partial = part.partial
		}
		for _, table := range part.tables {
			if !slices.Contains(tables, table) {
				tables = append(tables, table)
			}
		}
	}
	// What is handed on is charged by the sink as its own.
	run.release(run.held)
	run.held = 0
	var completion execution.ProviderCompletion
	err := run.merge.whole(func(series responseSeries, bytes uint64) error { return session.accept(ctx, series, bytes) })
	if err == nil {
		completion, err = session.finish(ctx, status, partial, tables)
	}
	session.limitCompletion(&completion, &err)
	if errors.Is(err, errPartsInfinite) {
		completion, err = client.unavailableCompletion(attempt, execution.ReasonCode(contract.ReasonQueryUnavailable), execution.ResponseRouteDetail(execution.ResponseFailureInfiniteValue)), nil
	}
	if err != nil {
		return execution.ProviderCompletion{}, err
	}
	completion.RouteFacts.Parts = &run.fact
	completion.Stats.Bytes, completion.Stats.Answered = run.stats.Bytes, true
	completion.Stats.DecodeMillis += run.stats.DecodeMillis
	completion.Stats.BodyMillis, completion.Stats.BodyMicros = run.stats.BodyMillis, run.stats.BodyMicros
	completion.Stats.QueryMillis = uint64(client.now().Sub(run.started).Milliseconds())
	completion.Stats.WaitMillis = completion.Stats.QueryMillis - min(completion.Stats.QueryMillis, completion.Stats.DecodeMillis)
	return completion, nil
}

// beganAt is when what attempt is a request of began: a part's query was
// started before the part was.
func (attempt queryIdentity) beganAt(started time.Time) time.Time {
	if attempt.Part != nil {
		return attempt.Part.started
	}
	return started
}
