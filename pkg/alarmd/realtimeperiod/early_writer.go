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
	Event      *contract.TriggerEventV1
	NotWritten string
}

// EarlyJudge judges an early point's record as its period's Slot evaluates
// it, on the request the Slot builds (016 B5 section 4): the worker's.
type EarlyJudge interface {
	JudgeEarly(context.Context, EarlyRequest) (EarlyVerdict, error)
}

// EarlyWriterConfig is what an early writer writes by: the leases of the
// groups held, the judge, the sink the period's Slots write to, how each
// point went, and the clock.
type EarlyWriterConfig struct {
	Leases execution.LeaseAuthorities
	Judge  EarlyJudge
	Sink   execution.EventSink
	// Observe hears each point the writer is handed, once, by how it went
	// (observability.RealtimeEarlyPointResults).
	Observe func(result string)
	// ObserveFailure hears, for each point counted judge_failed or
	// refused_no_lease, why (EarlyFailure); nil hears none.
	ObserveFailure func(EarlyFailure)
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
// 3.4, B5 section 4): one goroutine, reading the buckets' early queue.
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

// Run writes the early points as the buckets queue them, one at a time,
// until ctx is done. The points still queued then are not judged: the
// group's next holder replays their periods and writes them early again,
// with the same event ids (016 B5 section 4).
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
			result, failure := writer.write(ctx, point)
			// The cause heard before the result: a reader of both has the
			// cause in hand once it has heard the point.
			if failure != nil && writer.config.ObserveFailure != nil {
				failure.QueryGroup, failure.PeriodStart = point.QueryGroup, point.PeriodStart
				writer.config.ObserveFailure(*failure)
			}
			if writer.config.Observe != nil {
				writer.config.Observe(result)
			}
		}
	}
}

// confirmed is whether a lease past its deadline is confirmed on at now. A
// lease held under a worker session has no renewal of its own: its deadline
// is its last fence check's horizon, and a group quiet for longer than that
// is past it while the lease is still held. A fence check moves it on, as
// the sink asks for one before it defers a batch (kafka admitAgainstLease);
// a check the store refuses, or one whose answer caps the lease short of
// now - the group moved away and its grace over - leaves it refused (016 B5
// section 9).
func confirmed(ctx context.Context, authority execution.LeaseAuthority, now time.Time) bool {
	confirmer, ok := authority.(execution.LeaseConfirmer)
	return ok && confirmer.Confirm(ctx, now) == nil && now.Before(authority.Deadline())
}

// earlyNotWritten is why a judge may say nothing is written for a record.
var earlyNotWritten = []string{observability.RealtimeEarlyDeferredOpenPeriod, observability.RealtimeEarlyNotAbnormal,
	observability.RealtimeEarlyStateUnread, observability.RealtimeEarlyActivationNotSettled, observability.RealtimeEarlyPlanRevised,
	observability.RealtimeEarlyNotAdmitted, observability.RealtimeEarlySlotApplied}

// write writes point's event, or nothing, and says how it went, and for a
// point counted judge_failed or refused_no_lease why (EarlyFailure): its
// record by the facts it was judged under, as its period's Slot reads it;
// the group's lease taken, the write in flight on it until done, refused
// without one or past its deadline and not confirmed on before anything is
// read - the sink admits a context without a lease (016 B5 section 4); the
// judgement over the group's periods not committed; the event written under
// the lease and noted on the point's record.
func (writer *EarlyWriter) write(ctx context.Context, point EarlyPoint) (string, *EarlyFailure) {
	now := writer.config.Now()
	record, _, ok, err := periodRecord(point.Held.Facts, point.PeriodStart, now.Unix(), point.Point)
	switch {
	case errors.Is(err, ErrDimensionsConflict):
		return observability.RealtimeEarlyDimensionsConflict, nil
	case err != nil || !ok:
		return earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseRecord, err)
	}
	authority, done, held := writer.config.Leases.EnterLease(point.QueryGroup)
	if !held {
		return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseNotHeld, nil)
	}
	defer done()
	if !now.Before(authority.Deadline()) && !confirmed(ctx, authority, now) {
		return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseConfirmRefused, nil)
	}
	open, known := writer.buckets.openBefore(point.QueryGroup, point.PeriodStart)
	if !known {
		return observability.RealtimeEarlyDeferredOpenPeriod, nil
	}
	verdict, err := writer.config.Judge.JudgeEarly(ctx, EarlyRequest{Point: point, Record: record, Open: open})
	switch {
	case err != nil:
		return earlyFailed(observability.RealtimeEarlyJudgeFailed, EarlyStepOf(err), err)
	case verdict.NotWritten != "":
		if slices.Contains(earlyNotWritten, verdict.NotWritten) {
			return verdict.NotWritten, nil
		}
		return earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseVerdict,
			fmt.Errorf("alarmd realtimeperiod: the judge answered %q", verdict.NotWritten))
	case verdict.Event == nil || verdict.Event.EventKind != contract.TriggerEventAbnormal:
		return earlyFailed(observability.RealtimeEarlyJudgeFailed, observability.RealtimeEarlyCauseVerdict,
			errors.New("alarmd realtimeperiod: the judge answered no ABNORMAL event"))
	}
	if err := writer.config.Sink.WriteBatch(execution.ContextWithLeaseAuthority(ctx, authority),
		[]contract.TriggerEventV1{*verdict.Event}); err != nil {
		// The sink's own admission against the lease, its batch bound added
		// (kafka admitAgainstLease): no broker was asked.
		var deferral interface{ OutputDeferralReason() string }
		if errors.As(err, &deferral) && deferral.OutputDeferralReason() != "" {
			return earlyFailed(observability.RealtimeEarlyRefusedNoLease, observability.RealtimeEarlyCauseSinkDeferred, err)
		}
		return observability.RealtimeEarlyWriteFailed, nil
	}
	writer.buckets.NoteEarly(point.QueryGroup, point.Plan, point.PeriodStart, point.Point.Identity(),
		EarlyEvent{EventID: verdict.Event.EventID, EventTimeMs: point.Point.EventTimeMs})
	if writer.config.ObserveLatency != nil && point.Point.CreateTimeMs > 0 {
		writer.config.ObserveLatency(LatencyEarly, writer.config.Now().Sub(time.UnixMilli(point.Point.CreateTimeMs)))
	}
	return observability.RealtimeEarlyFired, nil
}

// earlyFailed is a point counted result for cause, err what failed.
func earlyFailed(result, cause string, err error) (string, *EarlyFailure) {
	return result, &EarlyFailure{Result: result, Cause: cause, Err: err}
}
