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
	// ObserveLatency hears, for each event written, how long after its point's message was written to Kafka it was
	// (LatencyEarly); a point whose message's timestamp is not known is not heard.
	ObserveLatency func(path string, latency time.Duration)
	// Now is the writer's clock; zero is time.Now.
	Now func() time.Time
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
			result := writer.write(ctx, point)
			if writer.config.Observe != nil {
				writer.config.Observe(result)
			}
		}
	}
}

// earlyNotWritten is why a judge may say nothing is written for a record.
var earlyNotWritten = []string{observability.RealtimeEarlyDeferredOpenPeriod, observability.RealtimeEarlyNotAbnormal,
	observability.RealtimeEarlyStateUnread, observability.RealtimeEarlyActivationNotSettled, observability.RealtimeEarlyPlanRevised,
	observability.RealtimeEarlyNotAdmitted, observability.RealtimeEarlySlotApplied}

// write writes point's event, or nothing, and says how it went: its record
// by the facts it was judged under, as its period's Slot reads it; the
// group's lease taken, the write in flight on it until done, refused
// without one or past its deadline before anything is read - the sink
// admits a context without a lease (016 B5 section 4); the judgement over
// the group's periods not committed; the event written under the lease and
// noted on the point's record.
func (writer *EarlyWriter) write(ctx context.Context, point EarlyPoint) string {
	now := writer.config.Now()
	record, _, ok, err := periodRecord(point.Held.Facts, point.PeriodStart, now.Unix(), point.Point)
	switch {
	case errors.Is(err, ErrDimensionsConflict):
		return observability.RealtimeEarlyDimensionsConflict
	case err != nil || !ok:
		return observability.RealtimeEarlyJudgeFailed
	}
	authority, done, held := writer.config.Leases.EnterLease(point.QueryGroup)
	if !held {
		return observability.RealtimeEarlyRefusedNoLease
	}
	defer done()
	if !now.Before(authority.Deadline()) {
		return observability.RealtimeEarlyRefusedNoLease
	}
	open, known := writer.buckets.openBefore(point.QueryGroup, point.PeriodStart)
	if !known {
		return observability.RealtimeEarlyDeferredOpenPeriod
	}
	verdict, err := writer.config.Judge.JudgeEarly(ctx, EarlyRequest{Point: point, Record: record, Open: open})
	switch {
	case err != nil:
		return observability.RealtimeEarlyJudgeFailed
	case verdict.NotWritten != "":
		if slices.Contains(earlyNotWritten, verdict.NotWritten) {
			return verdict.NotWritten
		}
		return observability.RealtimeEarlyJudgeFailed
	case verdict.Event == nil || verdict.Event.EventKind != contract.TriggerEventAbnormal:
		return observability.RealtimeEarlyJudgeFailed
	}
	if err := writer.config.Sink.WriteBatch(execution.ContextWithLeaseAuthority(ctx, authority),
		[]contract.TriggerEventV1{*verdict.Event}); err != nil {
		// The sink's own admission against the lease, its batch bound added
		// (kafka admitAgainstLease): no broker was asked.
		var deferral interface{ OutputDeferralReason() string }
		if errors.As(err, &deferral) && deferral.OutputDeferralReason() != "" {
			return observability.RealtimeEarlyRefusedNoLease
		}
		return observability.RealtimeEarlyWriteFailed
	}
	writer.buckets.NoteEarly(point.QueryGroup, point.Plan, point.PeriodStart, point.Point.Identity(),
		EarlyEvent{EventID: verdict.Event.EventID, EventTimeMs: point.Point.EventTimeMs})
	if writer.config.ObserveLatency != nil && point.Point.CreateTimeMs > 0 {
		writer.config.ObserveLatency(LatencyEarly, writer.config.Now().Sub(time.UnixMilli(point.Point.CreateTimeMs)))
	}
	return observability.RealtimeEarlyFired
}
