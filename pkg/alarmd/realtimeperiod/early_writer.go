// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// EarlyRequest is an early point as the writer asks it judged: the point,
// its record as its period's Slot reads it (periodRecord, by the facts the
// point was judged under), and the periods of its group before the point's
// whose State is not committed, in order.
type EarlyRequest struct {
	Point  EarlyPoint
	Record contract.CanonicalRecordV2
	Open   []int64
}

// EarlyVerdict is how a record was judged early: the ABNORMAL event its
// period's Slot writes for it as the period closes, to write now, or why
// nothing is written - one of deferred_open_period, not_abnormal,
// state_unread, activation_not_settled, plan_revised, not_admitted and
// slot_applied (observability.RealtimeEarlyPointResults).
type EarlyVerdict struct {
	// Ordered is a standard Linkd event. NoRecovery excludes a pure
	// recovery from the immediately preceding, still-open period.
	Ordered, NoRecovery bool
	Event               *contract.TriggerEventV1
	NotWritten          string
}

// EarlyJudged is how one of the points asked together was judged: its
// verdict, or why it could not be judged.
type EarlyJudged struct {
	Verdict EarlyVerdict
	Err     error
}

// EarlyJudge judges early points' records as their period's Slot evaluates
// them, on the request the Slot builds (016 B5 section 4): the worker's. The
// points are of one group's one period, and what they share is read once for
// them all. It answers each, in their order: a point that cannot be judged
// leaves the others judged.
type EarlyJudge interface {
	JudgeEarly(context.Context, []EarlyRequest) []EarlyJudged
}

const (
	// earlyBatchPoints is the most points taken from the queue at once. Every
	// one is read, judged and written on what was read for its batch, so it
	// also bounds how long a reading stands.
	earlyBatchPoints = 128
	// earlyGroupsAtOnce is how many groups' points of one batch are judged
	// and written side by side, each waiting on its own round trips.
	earlyGroupsAtOnce = 8
)

// PieceProgress reads a split's ordinary cursors together.
type PieceProgress interface {
	LoadProgressBatch(context.Context, []execution.ProgressIdentity) ([]execution.ProgressLoadResult, []error)
}

// EarlyWriterConfig is what an early writer writes by: the leases of the
// groups held, the judge, the sink the period's Slots write to, how each
// point went, and the clock.
type EarlyWriterConfig struct {
	AlertWindows execution.AlertWindowStore
	PieceGroups  func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error)
	ReadPieces   PieceProgress

	LoadProgress func(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error)
	Leases       execution.LeaseAuthorities
	Judge        EarlyJudge
	Sink         execution.EventSink
	// Observe hears each point the writer is handed, once, by how it went
	// (observability.RealtimeEarlyPointResults).
	Observe func(result string)
	// ObserveFailure hears, for each point counted judge_failed or
	// refused_no_lease, why (EarlyFailure); nil hears none.
	ObserveFailure func(EarlyFailure)
	// ObserveBatch hears each time points of one group's period that arrived
	// together were read for, judged and written together; nil hears none.
	ObserveBatch func()
	// Observe, ObserveFailure, ObserveBatch and ObserveLatency are called
	// from several goroutines at once, a batch's groups being written side by
	// side.
	//
	// ObserveLatency hears, for each event written, how long after its point's message was written to Kafka it was
	// (LatencyEarly); a point whose message's timestamp is not known is not heard.
	ObserveLatency func(path string, latency time.Duration)
	// Now is the writer's clock; zero is time.Now.
	Now func() time.Time
}

// EarlyFailure is a point the writer counted judge_failed or
// refused_no_lease, and why (016 B5 section 9.5): Cause is one of
// observability.RealtimeEarlyJudgeCauses or RealtimeEarlyRefusalCauses, Err
// what failed when an error did.
type EarlyFailure struct {
	Result      string
	Cause       string
	QueryGroup  execution.QueryGroupIdentity
	PeriodStart int64
	Err         error
}

// earlyStepError is an error of a judgement's step, naming the step.
type earlyStepError struct {
	cause string
	err   error
}

func (err *earlyStepError) Error() string { return err.err.Error() }

func (err *earlyStepError) Unwrap() error { return err.err }

// EarlyStepFailed is err named as the failure of the judgement's step cause
// (observability.RealtimeEarlyJudgeCauses): the cause the writer counts a
// point judge_failed under. Nil for a nil err.
func EarlyStepFailed(cause string, err error) error {
	if err == nil {
		return nil
	}
	return &earlyStepError{cause: cause, err: err}
}

// EarlyStepOf is the step err names, other when it names none or one the
// set does not hold.
func EarlyStepOf(err error) string {
	var step *earlyStepError
	if errors.As(err, &step) && slices.Contains(observability.RealtimeEarlyJudgeCauses(), step.cause) {
		return step.cause
	}
	return observability.RealtimeEarlyCauseOther
}

// EarlyWriter writes the events of a worker's early points (016 section
// 3.4, B5 section 4): one goroutine reading the buckets' early queue, taking
// the points that arrived together as one batch. A group's points of one
// period are read for, judged and written together, so the round trips they
// wait on do not grow with how many series crossed at once.
type EarlyWriter struct {
	buckets *PeriodBuckets
	config  EarlyWriterConfig
}

// NewEarlyWriter is buckets' early writer.
func NewEarlyWriter(buckets *PeriodBuckets, config EarlyWriterConfig) (*EarlyWriter, error) {
	if buckets == nil || config.Leases == nil || config.Judge == nil || config.Sink == nil {
		return nil, errors.New("alarmd realtimeperiod: an early writer writes by its buckets, leases, judge and sink")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &EarlyWriter{buckets: buckets, config: config}, nil
}

// Run writes the early points as the buckets queue them, those queued
// together at once, until ctx is done. The points still queued then are not
// judged: the group's next holder replays their periods and writes them early
// again, with the same event ids (016 B5 section 4).
func (writer *EarlyWriter) Run(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case point := <-writer.buckets.Early():
			if ctx.Err() != nil {
				// Taken as it was stopped, the two ready at once.
				return
			}
			writer.writeArrived(ctx, writer.arrived(point))
		}
	}
}

// arrived is first and the points queued behind it, up to earlyBatchPoints:
// it waits for none, so a point alone is written at once.
func (writer *EarlyWriter) arrived(first EarlyPoint) []EarlyPoint {
	points := []EarlyPoint{first}
	for len(points) < earlyBatchPoints {
		select {
		case point := <-writer.buckets.Early():
			points = append(points, point)
		default:
			return points
		}
	}
	return points
}

// writeArrived writes points, one group's of one period together and in the
// order they came, the groups side by side, and returns once every one was
// heard. One group's periods are written one after the other.
func (writer *EarlyWriter) writeArrived(ctx context.Context, points []EarlyPoint) {
	var groups [][]EarlyPoint
	groupOf := make(map[execution.QueryGroupIdentity]int)
	for _, point := range points {
		index, seen := groupOf[point.QueryGroup]
		if !seen {
			index = len(groups)
			groupOf[point.QueryGroup] = index
			groups = append(groups, nil)
		}
		groups[index] = append(groups[index], point)
	}
	var running sync.WaitGroup
	slots := make(chan struct{}, earlyGroupsAtOnce)
	for _, group := range groups {
		slots <- struct{}{}
		running.Add(1)
		go func() {
			defer func() {
				<-slots
				running.Done()
			}()
			for len(group) > 0 {
				period := group[0].PeriodStart
				var together, later []EarlyPoint
				for _, point := range group {
					if point.PeriodStart == period {
						together = append(together, point)
					} else {
						later = append(later, point)
					}
				}
				outcomes := writer.write(ctx, together)
				if writer.config.ObserveBatch != nil {
					writer.config.ObserveBatch()
				}
				writer.hear(together, outcomes)
				group = later
			}
		}()
	}
	running.Wait()
}

// hear tells how each of points went.
func (writer *EarlyWriter) hear(points []EarlyPoint, outcomes []earlyOutcome) {
	for index, outcome := range outcomes {
		// The cause heard before the result: a reader of both has the
		// cause in hand once it has heard the point.
		if failure := outcome.failure; failure != nil && writer.config.ObserveFailure != nil {
			failure.QueryGroup, failure.PeriodStart = points[index].QueryGroup, points[index].PeriodStart
			writer.config.ObserveFailure(*failure)
		}
		if writer.config.Observe != nil {
			writer.config.Observe(outcome.result)
		}
	}
}

// earlyNotWritten is why a judge may say nothing is written for a record.
var earlyNotWritten = []string{observability.RealtimeEarlyDeferredOpenPeriod, observability.RealtimeEarlyNotAbnormal,
	observability.RealtimeEarlyStateUnread, observability.RealtimeEarlyActivationNotSettled, observability.RealtimeEarlyPlanRevised,
	observability.RealtimeEarlyNotAdmitted, observability.RealtimeEarlySlotApplied}

// earlyOutcome is how a point went, one of
// observability.RealtimeEarlyPointResults, and for a point counted
// judge_failed or refused_no_lease why. The zero value is a point not decided
// yet.
type earlyOutcome struct {
	result  string
	failure *EarlyFailure
}

// write writes the events of points - one group's, of one period - or
// nothing, and says how each went: its record by the facts it was judged
// under, as its period's Slot reads it; the group's lease taken once for
// them, the writes in flight on it until done, refused without one or past
// its deadline and not confirmed on before anything is read - the sink admits
// a context without a lease (016 B5 section 4); the judgement over the
// group's periods not committed; the events of the points still held as they
// were judged written under the lease in one batch, and each noted on its
// point's record. Nothing read for these points is kept for the next.
func (writer *EarlyWriter) write(ctx context.Context, points []EarlyPoint) []earlyOutcome {
	outcomes := make([]earlyOutcome, len(points))
	// undecided gives every point not decided yet one outcome.
	undecided := func(outcome func() earlyOutcome) []earlyOutcome {
		for index := range outcomes {
			if outcomes[index].result == "" {
				outcomes[index] = outcome()
			}
		}
		return outcomes
	}
	now := writer.config.Now()
	queryGroup, periodStart := points[0].QueryGroup, points[0].PeriodStart
	requests := make([]EarlyRequest, 0, len(points))
	pointOf := make([]int, 0, len(points))
	for index, point := range points {
		record, _, ok, err := periodRecord(point.Held.Facts, point.PeriodStart, now.Unix(), point.Point)
		switch {
		case errors.Is(err, ErrDimensionsConflict):
			outcomes[index].result = observability.RealtimeEarlyDimensionsConflict
		case err != nil || !ok:
			outcomes[index] = earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseRecord, err)
		default:
			requests, pointOf = append(requests, EarlyRequest{Point: point, Record: record}), append(pointOf, index)
		}
	}
	if len(requests) == 0 {
		return outcomes
	}
	authority, done, held := writer.config.Leases.EnterLease(queryGroup)
	if !held {
		return undecided(func() earlyOutcome {
			return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseNotHeld, nil)
		})
	}
	defer done()
	// A lease held under a worker session has no renewal of its own: its
	// deadline is its last fence check's horizon, and a group quiet for longer
	// than that is past it while the lease is still held. HoldLease confirms
	// it on, as the sink does before it defers a batch; a confirmation the
	// store refuses, or one whose answer caps the lease short of now, leaves
	// it refused, and the error says which (016 B5 section 9).
	if short := execution.HoldLease(ctx, authority, func() time.Time { return now }, 0); short != nil {
		return undecided(func() earlyOutcome {
			return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseConfirmRefused, short)
		})
	}
	open, known := writer.buckets.openBefore(queryGroup, periodStart)
	if !known {
		return undecided(func() earlyOutcome { return earlyOutcome{result: observability.RealtimeEarlyDeferredOpenPeriod} })
	}
	for index := range requests {
		requests[index].Open = open
	}
	judged := writer.config.Judge.JudgeEarly(ctx, requests)
	if len(judged) != len(requests) {
		return undecided(func() earlyOutcome {
			return earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseVerdict,
				fmt.Errorf("alarmd realtimeperiod: the judge answered %d of %d points", len(judged), len(requests)))
		})
	}
	var events []contract.TriggerEventV1
	var eventOf []int
	var peersChecked, peersReady bool
	var following map[int]bool
	if len(open) == 1 && writer.config.AlertWindows != nil && points[0].Held.Facts.Shard != nil {
		following = writer.followingACKs(ctx, requests, judged)
	}
	for position, answer := range judged {
		index := pointOf[position]
		event, outcome := earlyEventOf(answer)
		if event != nil {
			// Held otherwise since the point was judged, or not at all - its
			// strategy edited or disabled while the batch was read: its event
			// is not the Plan's any more.
			if answer.Verdict.Ordered {
				if reason := writer.order(ctx, points[index], answer.Verdict, following[position]); reason != "" {
					event, outcome.result = nil, reason
				} else if shard := points[index].Held.Facts.Shard; shard != nil && execution.JudgesAbsenceAcrossPieces(*shard) {
					if !peersChecked {
						peersReady = writer.piecesReady(ctx, points[index])
						peersChecked = true
					}
					if !peersReady && !following[position] {
						event, outcome.result = nil, observability.RealtimeEarlyDeferredOpenPeriod
					}
				}
			} else if current, still := writer.buckets.heldPlan(queryGroup, points[index].Plan); !still || current.Revision != points[index].Held.Revision {
				event, outcome.result = nil, observability.RealtimeEarlyPlanRevised
			}
		}
		if event == nil {
			outcomes[index] = outcome
			continue
		}
		events, eventOf = append(events, *event), append(eventOf, index)
	}
	if len(events) == 0 {
		return outcomes
	}
	if writer.config.AlertWindows != nil && points[0].Held.Facts.Shard != nil {
		var groups map[execution.AlertWindow][]int
		for i, e := range events {
			key, ok := earlyWindow(points[eventOf[i]], e)
			if !ok {
				continue
			}
			if groups == nil {
				groups = make(map[execution.AlertWindow][]int)
			}
			groups[key] = append(groups[key], i)
		}
		for key, indices := range groups {
			offered := make([]execution.AlertChoice, len(indices))
			for j, i := range indices {
				offered[j] = execution.AlertChoice{Fingerprint: events[i].DedupeMD5, HighID: events[i].EventID}
			}
			// Judging may have outlived the lease checked before the read.
			// Refuse the reservation just as we would refuse the batch.
			if short := execution.HoldLease(ctx, authority, writer.config.Now, 0); short != nil {
				return undecided(func() earlyOutcome {
					return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseConfirmRefused, short)
				})
			}
			ids, _, err := writer.config.AlertWindows.SelectAlerts(ctx, key, offered, false)
			for j, i := range indices {
				if err != nil {
					outcomes[eventOf[i]].result = observability.RealtimeEarlyStateUnread
				} else if ids[j] != events[i].EventID {
					outcomes[eventOf[i]].result = observability.RealtimeEarlySameAlert
				}
			}
		}
		keep := 0
		for i, k := range eventOf {
			if outcomes[k].result != "" {
				continue
			}
			events[keep], eventOf[keep] = events[i], k
			keep++
		}
		events, eventOf = events[:keep], eventOf[:keep]
		if keep == 0 {
			return outcomes
		}
	}
	err := writer.config.Sink.WriteBatch(execution.ContextWithLeaseAuthority(ctx, authority), events)
	notWritten := func(string) bool { return err != nil }
	if err != nil {
		// The sink's own admission against the lease, its batch bound added
		// (kafka admitAgainstLease): no broker was asked.
		var deferral interface{ OutputDeferralReason() string }
		if errors.As(err, &deferral) && deferral.OutputDeferralReason() != "" {
			return undecided(func() earlyOutcome {
				return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseSinkDeferred, err)
			})
		}
		// A batch refused in part names the events that did not go out, the
		// rest written (kafka OutputPartiallyRejectedError).
		var partial interface{ OutputNotWrittenEventIDs() []string }
		if errors.As(err, &partial) {
			refused := partial.OutputNotWrittenEventIDs()
			notWritten = func(eventID string) bool { return slices.Contains(refused, eventID) }
		}
	}
	written := writer.config.Now()
	var received map[execution.AlertWindow][]execution.AlertChoice
	for position, event := range events {
		index := eventOf[position]
		if notWritten(event.EventID) {
			outcomes[index].result = observability.RealtimeEarlyWriteFailed
			continue
		}
		point := points[index].Point
		if w, ok := earlyWindow(points[index], event); ok {
			if received == nil {
				received = make(map[execution.AlertWindow][]execution.AlertChoice)
			}
			received[w] = append(received[w], execution.AlertChoice{Fingerprint: event.DedupeMD5, HighID: event.EventID, AcknowledgeAt: event.RecordRef.SourceTime})
		}
		writer.buckets.NoteEarly(queryGroup, points[index].Plan, periodStart, point.Identity(),
			EarlyEvent{EventID: event.EventID, EventTimeMs: point.EventTimeMs, fingerprint: event.DedupeMD5, compatibility: event.PlanRef.StateCompatibilityHash})
		if writer.config.ObserveLatency != nil && point.CreateTimeMs > 0 {
			writer.config.ObserveLatency(LatencyEarly, written.Sub(time.UnixMilli(point.CreateTimeMs)))
		}
		outcomes[index].result = observability.RealtimeEarlyFired
	}
	// The regular delivery repeats the acknowledgement before its State.
	for w, ack := range received {
		_, _, _ = writer.config.AlertWindows.SelectAlerts(ctx, w, ack, false)
	}
	return outcomes
}

// earlyEventOf is the event answer says to write, or how its point went when
// there is none.
func earlyEventOf(answer EarlyJudged) (*contract.TriggerEventV1, earlyOutcome) {
	verdict := answer.Verdict
	switch {
	case answer.Err != nil:
		return nil, earlyFailed(observability.RealtimeEarlyJudgeFailed, EarlyStepOf(answer.Err), answer.Err)
	case verdict.NotWritten != "":
		if slices.Contains(earlyNotWritten, verdict.NotWritten) {
			return nil, earlyOutcome{result: verdict.NotWritten}
		}
		return nil, earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseVerdict,
			fmt.Errorf("alarmd realtimeperiod: the judge answered %q", verdict.NotWritten))
	case verdict.Event == nil || verdict.Event.EventKind != contract.TriggerEventAbnormal:
		return nil, earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseVerdict,
			errors.New("alarmd realtimeperiod: the judge answered no ABNORMAL event"))
	}
	return verdict.Event, earlyOutcome{}
}

// earlyFailed is a point counted result for cause, err what failed.
func earlyFailed(result, cause string, err error) earlyOutcome {
	return earlyOutcome{result: result, failure: &EarlyFailure{Result: result, Cause: cause, Err: err}}
}

func earlyWindow(pt EarlyPoint, e contract.TriggerEventV1) (execution.AlertWindow, bool) {
	sh := pt.Held.Facts.Shard
	if sh == nil || pt.Held.Levels != 1 || !execution.JudgesAbsenceAcrossPieces(*sh) || e.WireFormat != contract.WireFormatStandardRawEvent || e.DedupeMD5 == "" {
		return execution.AlertWindow{}, false
	}
	return execution.AlertWindow{Plan: pt.Plan, Shard: *sh, At: execution.EvaluationTime(e.EvaluationTime), Compatibility: e.PlanRef.StateCompatibilityHash}, true
}

// followingACKs asks per plan, outside the bucket lock. Keep the cursor
// check for everything older than the immediately preceding window.
// A mixed split with no preceding declarations keeps the ordinary wait.
func (writer *EarlyWriter) followingACKs(ctx context.Context, requests []EarlyRequest, judged []EarlyJudged) map[int]bool {
	var groups map[execution.AlertWindow][]int
	for i, j := range judged {
		if j.Err != nil || j.Verdict.Event == nil || !j.Verdict.Ordered {
			continue
		}
		key, ok := earlyWindow(requests[i].Point, *j.Verdict.Event)
		if !ok {
			continue
		}
		if groups == nil {
			pt := requests[i].Point
			pt.PeriodStart -= execution.RealtimePeriodSeconds
			if !writer.piecesReady(ctx, pt) {
				return nil
			}
			groups = make(map[execution.AlertWindow][]int)
		}
		key.At -= execution.RealtimePeriodSeconds
		groups[key] = append(groups[key], i)
	}
	var result map[int]bool
	for w, indices := range groups {
		before := w
		before.At -= execution.RealtimePeriodSeconds
		if _, ok, err := writer.config.AlertWindows.SelectAlerts(ctx, before, nil, false); err != nil || !ok {
			continue
		}
		lookups := make([]execution.AlertChoice, len(indices))
		for j, i := range indices {
			lookups[j] = execution.AlertChoice{Fingerprint: judged[i].Verdict.Event.DedupeMD5, ReadACK: true}
		}
		times, _, err := writer.config.AlertWindows.SelectAlerts(ctx, w, lookups, false)
		if err != nil {
			continue
		}
		for j, i := range indices {
			if times[j] == "" {
				continue
			}
			if result == nil {
				result = map[int]bool{}
			}
			result[i] = true
		}
	}
	return result
}
