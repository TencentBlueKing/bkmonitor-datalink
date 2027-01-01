// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// earlyNow is the early writer's clock: ten seconds into the fixture's
// first period, as its first point arrives.
var earlyNow = time.Unix(periodStart+10, 0)

type earlyLease struct{ deadline time.Time }

func (lease earlyLease) Deadline() time.Time { return lease.deadline }

// earlyLeases hands the group's lease and counts the work in flight on it
// until it is done, as the runtime's EnterLease does (cmd/alarmd
// runtime_phase_two_early_lease.go).
type earlyLeases struct {
	mu        sync.Mutex
	authority execution.LeaseAuthority
	held      bool
	entered   int
	done      int
}

func (leases *earlyLeases) EnterLease(queryGroup execution.QueryGroupIdentity) (execution.LeaseAuthority, func(), bool) {
	leases.mu.Lock()
	defer leases.mu.Unlock()
	if !leases.held || queryGroup != group {
		return nil, nil, false
	}
	leases.entered++
	return leases.authority, func() {
		leases.mu.Lock()
		defer leases.mu.Unlock()
		leases.done++
	}, true
}

func (leases *earlyLeases) inFlight() int {
	leases.mu.Lock()
	defer leases.mu.Unlock()
	return leases.entered - leases.done
}

// earlyJudge answers every record with verdict, or err, and keeps what it
// was asked.
type earlyJudge struct {
	mu      sync.Mutex
	verdict realtimeperiod.EarlyVerdict
	err     error
	asked   []realtimeperiod.EarlyRequest
	// batches is how many points it was asked at a time; answer, when set,
	// answers each point in verdict's place, and judging runs as a batch was
	// judged.
	batches []int
	answer  func(realtimeperiod.EarlyRequest) realtimeperiod.EarlyJudged
	judging func()
}

func (judge *earlyJudge) JudgeEarly(_ context.Context, requests []realtimeperiod.EarlyRequest) []realtimeperiod.EarlyJudged {
	judge.mu.Lock()
	defer judge.mu.Unlock()
	judge.asked = append(judge.asked, requests...)
	judge.batches = append(judge.batches, len(requests))
	answers := make([]realtimeperiod.EarlyJudged, len(requests))
	for index, request := range requests {
		answers[index] = realtimeperiod.EarlyJudged{Verdict: judge.verdict, Err: judge.err}
		if judge.answer != nil {
			answers[index] = judge.answer(request)
		}
	}
	if judge.judging != nil {
		judge.judging()
	}
	return answers
}

func (judge *earlyJudge) requests() []realtimeperiod.EarlyRequest {
	judge.mu.Lock()
	defer judge.mu.Unlock()
	return slices.Clone(judge.asked)
}

// earlySink takes the batches written, with the lease each was written
// under and the work in flight on it as it was.
type earlySink struct {
	mu       sync.Mutex
	leases   *earlyLeases
	err      error
	written  [][]contract.TriggerEventV1
	under    []execution.LeaseAuthority
	inFlight []int
}

func (sink *earlySink) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	authority, _ := execution.LeaseAuthorityFromContext(ctx)
	inFlight := sink.leases.inFlight()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.written = append(sink.written, slices.Clone(events))
	sink.under = append(sink.under, authority)
	sink.inFlight = append(sink.inFlight, inFlight)
	return sink.err
}

func (sink *earlySink) batches() int {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return len(sink.written)
}

// leaseExpiring is the sink's deferral of a batch its lease would not
// outlast (kafka.OutputDeferredError), as a caller tells it from every other
// error: by its reason.
type leaseExpiring struct{}

func (leaseExpiring) Error() string { return "the lease would not outlast the batch" }

func (leaseExpiring) OutputDeferralReason() string { return string(contract.ReasonOutputLeaseExpiring) }

// abnormalVerdict is a verdict to write eventID's ABNORMAL event.
func abnormalVerdict(eventID string) realtimeperiod.EarlyVerdict {
	return realtimeperiod.EarlyVerdict{Event: &contract.TriggerEventV1{EventID: eventID, EventKind: contract.TriggerEventAbnormal}}
}

// earlyRig is a worker's early writer over buckets holding plans, the
// fixture's first period the first not committed, running to the case's
// end; every point it is handed goes to results.
type earlyRig struct {
	buckets *realtimeperiod.PeriodBuckets
	leases  *earlyLeases
	judge   *earlyJudge
	sink    *earlySink
	results chan string
	// latencies is each latency the writer was heard to count, by path.
	latencies chan earlyLatency
	// failures is each point the writer was heard to count judge_failed or refused_no_lease, and why.
	failures chan realtimeperiod.EarlyFailure
}

// earlyLatency is one latency the early writer counted.
type earlyLatency struct {
	path    string
	latency time.Duration
}

func newEarlyRig(t *testing.T, plans ...realtimeperiod.HeldPlan) *earlyRig {
	t.Helper()
	return newEarlyRigFrom(t, time.Unix(periodStart, 0), plans...)
}

// newEarlyRigFrom is newEarlyRig, its group held uncommitted from
// uncommittedFrom: zero, none known committed.
func newEarlyRigFrom(t *testing.T, uncommittedFrom time.Time, plans ...realtimeperiod.HeldPlan) *earlyRig {
	t.Helper()
	return newEarlyRigAt(t, func() time.Time { return earlyNow }, uncommittedFrom, plans...)
}

// newEarlyRigAt is newEarlyRigFrom, the writer on the clock now.
func newEarlyRigAt(t *testing.T, now func() time.Time, uncommittedFrom time.Time, plans ...realtimeperiod.HeldPlan) *earlyRig {
	t.Helper()
	r := &earlyRig{leases: &earlyLeases{authority: earlyLease{deadline: earlyNow.Add(time.Minute)}, held: true},
		judge: &earlyJudge{verdict: abnormalVerdict("early-event")}, results: make(chan string, 16), latencies: make(chan earlyLatency, 16),
		failures: make(chan realtimeperiod.EarlyFailure, 16)}
	r.sink = &earlySink{leases: r.leases}
	r.buckets = realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 16})
	if err := r.buckets.Hold(group, plans, 1<<20, uncommittedFrom); err != nil {
		t.Fatal(err)
	}
	writer, err := realtimeperiod.NewEarlyWriter(r.buckets, realtimeperiod.EarlyWriterConfig{Leases: r.leases, Judge: r.judge,
		Sink: r.sink, Now: now, Observe: func(result string) { r.results <- result },
		ObserveLatency: func(path string, latency time.Duration) { r.latencies <- earlyLatency{path, latency} },
		ObserveFailure: func(failure realtimeperiod.EarlyFailure) { r.failures <- failure }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		writer.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return r
}

// next is how the next point handed to the writer went.
func (r *earlyRig) next(t *testing.T) string {
	t.Helper()
	select {
	case result := <-r.results:
		return result
	case <-testwait.Expired(t):
		t.Fatal("no point went through the early writer")
		return ""
	}
}

// A point first to cross a Level of its series in its period is judged and
// its event written under its group's lease, in flight on it until written
// and let go of after; the event is noted on the point's record, so the
// period's Slot holds the event it writes as it closes against it (016 B5
// sections 3 and 4; section 6, cell 7).
func TestAnEarlyPointIsWrittenUnderItsGroupsLeaseAndNotedOnItsRecord(t *testing.T) {
	r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
	point := at("a", 95, periodStart, 10)
	add(t, r.buckets, planOf("7"), point)
	if result := r.next(t); result != observability.RealtimeEarlyFired {
		t.Fatalf("the point went %q, want %q", result, observability.RealtimeEarlyFired)
	}
	if len(r.sink.written) != 1 || len(r.sink.written[0]) != 1 || r.sink.written[0][0].EventID != "early-event" {
		t.Fatalf("written %+v, want the one event judged", r.sink.written)
	}
	if r.sink.under[0] != r.leases.authority || r.sink.inFlight[0] != 1 || r.leases.inFlight() != 0 {
		t.Fatalf("written under %v, %d in flight as it was and %d after: want the group's lease, the write in flight on it until written",
			r.sink.under[0], r.sink.inFlight[0], r.leases.inFlight())
	}
	record := take(t, r.buckets, periodStart).Records[planOf("7")][0]
	if record.Early == nil || *record.Early != (realtimeperiod.EarlyEvent{EventID: "early-event", EventTimeMs: point.EventTimeMs}) {
		t.Fatalf("the record notes %+v, want the event written early for its point", record.Early)
	}
}

// An event written early is counted on the early path by how long after
// its point's message was written to Kafka it was written (016 B8 section
// 4): a point of a message 1.5 s before is 1.5 s. A point whose message's
// timestamp is not known is written all the same and not counted, and a
// point written nothing for is not counted either.
func TestAnEventWrittenEarlyIsCountedByHowLongAfterItsMessage(t *testing.T) {
	r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
	point := at("a", 95, periodStart, 10)
	point.CreateTimeMs = earlyNow.Add(-1500 * time.Millisecond).UnixMilli()
	unknown := at("b", 95, periodStart, 10)
	add(t, r.buckets, planOf("7"), point, unknown)
	for range 2 {
		if result := r.next(t); result != observability.RealtimeEarlyFired {
			t.Fatalf("a point went %q, want %q", result, observability.RealtimeEarlyFired)
		}
	}
	r.leases.mu.Lock()
	r.leases.held = false
	r.leases.mu.Unlock()
	refused := at("c", 95, periodStart, 10)
	refused.CreateTimeMs = point.CreateTimeMs
	add(t, r.buckets, planOf("7"), refused)
	if result := r.next(t); result != observability.RealtimeEarlyRefusedNoLease {
		t.Fatalf("the point without a lease went %q, want %q", result, observability.RealtimeEarlyRefusedNoLease)
	}
	close(r.latencies)
	var heard []earlyLatency
	for latency := range r.latencies {
		heard = append(heard, latency)
	}
	if len(heard) != 1 || heard[0] != (earlyLatency{realtimeperiod.LatencyEarly, 1500 * time.Millisecond}) {
		t.Fatalf("latencies %+v, want the one event of a known message, 1.5 s on the early path", heard)
	}
}

// A point is judged over the periods of its group before its own whose
// State is not committed: from the one the group was held uncommitted from,
// short of any a Slot was told committed (016 B5 section 2.1).
func TestAnEarlyPointIsJudgedOverItsGroupsPeriodsNotCommitted(t *testing.T) {
	r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
	add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10))
	r.next(t)
	add(t, r.buckets, planOf("7"), at("b", 95, periodStart+60, 10))
	r.next(t)
	r.buckets.Commit(group, periodStart)
	add(t, r.buckets, planOf("7"), at("c", 95, periodStart+120, 10))
	r.next(t)
	asked := r.judge.requests()
	want := [][]int64{nil, {periodStart}, {periodStart + 60}}
	if len(asked) != len(want) {
		t.Fatalf("%d points judged, want %d", len(asked), len(want))
	}
	for index, request := range asked {
		if !slices.Equal(request.Open, want[index]) {
			t.Fatalf("the point of %d judged over %v, want %v", request.Point.PeriodStart, request.Open, want[index])
		}
	}
}

// A point the writer writes nothing for is counted by why, and noted on no
// record: no lease, or one past its deadline, refused before anything is
// read; a group none of whose periods is known committed, so any may be
// open; a point no record says the series of; a judgement that writes
// nothing, by the judge's reason; a judgement failed, or one the writer
// cannot write; a write the sink deferred, its lease too near its deadline
// for the batch, refused as one without a lease is - not a write failed;
// a write the sink did not take (016 B5 section 5).
func TestAnEarlyPointWrittenNothingForIsCountedByWhy(t *testing.T) {
	aliased := heldPlan(t, "7", "cpu_usage")
	aliased.Facts = realtimeFactsAliasing(t, map[string]string{"ip": "host"})
	conflicting := at("a", 95, periodStart, 10)
	conflicting.Labels = append(conflicting.Labels, realtimeinput.Label{Name: "ip", Value: "198.51.100.7"})
	notWritten := func(reason string) func(*earlyRig) {
		return func(r *earlyRig) { r.judge.verdict = realtimeperiod.EarlyVerdict{NotWritten: reason} }
	}
	for _, tc := range []struct {
		name    string
		plan    *realtimeperiod.HeldPlan
		point   *realtimeinput.Point
		unknown bool
		set     func(*earlyRig)
		want    string
		judged  bool
		written bool
	}{
		{name: "no lease", set: func(r *earlyRig) { r.leases.held = false }, want: observability.RealtimeEarlyRefusedNoLease},
		{name: "a lease past its deadline", set: func(r *earlyRig) { r.leases.authority = earlyLease{deadline: earlyNow} },
			want: observability.RealtimeEarlyRefusedNoLease},
		{name: "no period known committed", unknown: true, want: observability.RealtimeEarlyDeferredOpenPeriod},
		{name: "two labels of one dimension", plan: &aliased, point: &conflicting, want: observability.RealtimeEarlyDimensionsConflict},
		{name: "deferred", set: notWritten(observability.RealtimeEarlyDeferredOpenPeriod), want: observability.RealtimeEarlyDeferredOpenPeriod, judged: true},
		{name: "not abnormal", set: notWritten(observability.RealtimeEarlyNotAbnormal), want: observability.RealtimeEarlyNotAbnormal, judged: true},
		{name: "State unread", set: notWritten(observability.RealtimeEarlyStateUnread), want: observability.RealtimeEarlyStateUnread, judged: true},
		{name: "activation not settled", set: notWritten(observability.RealtimeEarlyActivationNotSettled),
			want: observability.RealtimeEarlyActivationNotSettled, judged: true},
		{name: "Plan revised", set: notWritten(observability.RealtimeEarlyPlanRevised), want: observability.RealtimeEarlyPlanRevised, judged: true},
		{name: "not admitted", set: notWritten(observability.RealtimeEarlyNotAdmitted), want: observability.RealtimeEarlyNotAdmitted, judged: true},
		{name: "applied by its Slot", set: notWritten(observability.RealtimeEarlySlotApplied), want: observability.RealtimeEarlySlotApplied,
			judged: true},
		{name: "a reason the writer does not know", set: notWritten("misjudged"), want: observability.RealtimeEarlyJudgeFailed, judged: true},
		{name: "neither an event nor a reason", set: func(r *earlyRig) { r.judge.verdict = realtimeperiod.EarlyVerdict{} },
			want: observability.RealtimeEarlyJudgeFailed, judged: true},
		{name: "an event not ABNORMAL", set: func(r *earlyRig) {
			r.judge.verdict = realtimeperiod.EarlyVerdict{Event: &contract.TriggerEventV1{EventID: "e", EventKind: contract.TriggerEventRecovery}}
		}, want: observability.RealtimeEarlyJudgeFailed, judged: true},
		{name: "judging failed", set: func(r *earlyRig) { r.judge.err = errors.New("evaluate") }, want: observability.RealtimeEarlyJudgeFailed,
			judged: true},
		{name: "the write deferred, the lease expiring", set: func(r *earlyRig) { r.sink.err = fmt.Errorf("write: %w", leaseExpiring{}) },
			want: observability.RealtimeEarlyRefusedNoLease, judged: true, written: true},
		{name: "the write failed", set: func(r *earlyRig) { r.sink.err = errors.New("no ACK") }, want: observability.RealtimeEarlyWriteFailed,
			judged: true, written: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, point := heldPlan(t, "7", "cpu_usage"), at("a", 95, periodStart, 10)
			if tc.plan != nil {
				plan = *tc.plan
			}
			if tc.point != nil {
				point = *tc.point
			}
			from := time.Unix(periodStart, 0)
			if tc.unknown {
				from = time.Time{}
			}
			r := newEarlyRigFrom(t, from, plan)
			if tc.set != nil {
				tc.set(r)
			}
			add(t, r.buckets, planOf("7"), point)
			result := r.next(t)
			if judged, written := len(r.judge.requests()) == 1, r.sink.batches() == 1; result != tc.want || judged != tc.judged ||
				written != tc.written || r.leases.inFlight() != 0 {
				t.Fatalf("went %q, judged %v, written %v, %d in flight: want %q, judged %v, written %v, none in flight",
					result, judged, written, r.leases.inFlight(), tc.want, tc.judged, tc.written)
			}
			if record := take(t, r.buckets, periodStart).Records[planOf("7")][0]; record.Early != nil {
				t.Fatalf("the record notes %+v, want nothing written early", record.Early)
			}
		})
	}
}

// The record an early point is judged by is the one its period's Slot
// delivers - its id, identity, time, value and dimensions - so the event
// judged early is the one the Slot writes as the period closes (016 B5
// section 1). A new holder replaying the period judges the point by the
// same record, so with the same event id (section 6, cell 9).
func TestTheRecordAnEarlyPointIsJudgedByIsTheOneItsPeriodsSlotDelivers(t *testing.T) {
	point := at("a", 95, periodStart, 10)
	point.Labels = append(point.Labels, realtimeinput.Label{Name: "region", Value: "east"})
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	var judged []contract.CanonicalRecordV2
	var delivered contract.CanonicalRecordV2
	for holder := range 2 {
		r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
		add(t, r.buckets, planOf("7"), point)
		r.next(t)
		for _, request := range r.judge.requests() {
			judged = append(judged, request.Record)
		}
		consumer := &recordingConsumer{}
		if _, err := periodSource(t, r.buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
			normalRead(contractRef), consumer); err != nil {
			t.Fatal(err)
		}
		if len(consumer.batches) != 1 || len(consumer.batches[0].Dataset.Records()) != 1 {
			t.Fatalf("holder %d: %d batches delivered", holder, len(consumer.batches))
		}
		delivered = consumer.batches[0].Dataset.Records()[0]
	}
	if len(judged) != 2 {
		t.Fatalf("%d records judged, want the point's by each holder", len(judged))
	}
	for holder, record := range judged {
		// Received when it is read, early or as the period closes: not of
		// the record's identity or event.
		record.ReceivedTime = delivered.ReceivedTime
		if !reflect.DeepEqual(record, delivered) {
			t.Fatalf("holder %d judged %+v, the period's Slot delivers %+v: want one record", holder, record, delivered)
		}
	}
}

// A point that finds the early queue full is filed all the same, and
// counted queue_full in the family the writer counts its points in: its
// period's Slot judges its record as it closes (016 B5 section 6, cell 8).
func TestAPointThatFindsTheEarlyQueueFullIsFiledAndCounted(t *testing.T) {
	var heard []string
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 1,
		ObserveEarly: func(result string) { heard = append(heard, result) }})
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage")}, 1<<20, time.Unix(periodStart, 0)); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 95, periodStart, 10))
	if !slices.Equal(heard, []string{observability.RealtimeEarlyQueueFull}) || buckets.Stats().EarlyDropped != 1 {
		t.Fatalf("heard %v, %d dropped: want the second point counted queue_full", heard, buckets.Stats().EarlyDropped)
	}
	if records := take(t, buckets, periodStart).Records[planOf("7")]; len(records) != 2 {
		t.Fatalf("the period holds %d records, want both points'", len(records))
	}
}

// A writer stopped judges none of the points still queued: the group's
// next holder replays their periods and writes them early again (016 B5
// section 4).
func TestAStoppedEarlyWriterJudgesNoneOfThePointsStillQueued(t *testing.T) {
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage")}, 1<<20, time.Unix(periodStart, 0)); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	leases := &earlyLeases{authority: earlyLease{deadline: earlyNow.Add(time.Minute)}, held: true}
	judge := &earlyJudge{verdict: abnormalVerdict("early-event")}
	var heard []string
	writer, err := realtimeperiod.NewEarlyWriter(buckets, realtimeperiod.EarlyWriterConfig{Leases: leases, Judge: judge,
		Sink: &earlySink{leases: leases}, Now: func() time.Time { return earlyNow }, Observe: func(result string) { heard = append(heard, result) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writer.Run(ctx)
	if len(judge.requests()) != 0 || len(heard) != 0 || len(buckets.Early()) != 1 {
		t.Fatalf("judged %d, heard %v, %d queued: want the point left queued", len(judge.requests()), heard, len(buckets.Early()))
	}
}

// The stock fixture checks two levels. Inject one confirmed crossing
// and let the real bucket and writer handle the lease and notification.
type earlySingleLevel struct{}

func (earlySingleLevel) Crossed(context.Context, float64) ([]bool, error) { return []bool{true}, nil }

type earlyWindowCounter struct{ calls int }

func (s *earlyWindowCounter) SelectAlerts(_ context.Context, _ execution.AlertWindow, offers []execution.AlertChoice, seal bool) ([]string, bool, error) {
	s.calls++
	ids := make([]string, len(offers))
	for i, o := range offers {
		ids[i] = o.HighID
	}
	return ids, false, nil
}

func TestEarlyAlertWindowLosesLeaseDuringJudgment(t *testing.T) {
	for _, expired := range []bool{true, false} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			plan := heldPlan(t, "7", "cpu_usage")
			plan.Facts = pieceFacts(t, execution.SeriesHashShard(0, 2))
			plan.Levels, plan.Judge = 1, earlySingleLevel{}
			buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 16})
			if err := buckets.Hold(group, []realtimeperiod.HeldPlan{plan}, 1<<20, time.Unix(periodStart, 0)); err != nil {
				t.Fatal(err)
			}
			now := earlyNow
			lease := &earlyLeases{authority: earlyLease{deadline: earlyNow.Add(time.Second)}, held: true}
			sink := &earlySink{leases: lease}
			store := &earlyWindowCounter{}
			judge := &earlyJudge{verdict: abnormalVerdict("high")}
			judge.verdict.Event.DedupeMD5 = "alert"
			judge.verdict.Event.WireFormat = contract.WireFormatStandardRawEvent
			judge.judging = func() {
				if expired {
					now = now.Add(2 * time.Second)
				}
			}
			results := make(chan string, 1)
			writer, err := realtimeperiod.NewEarlyWriter(buckets, realtimeperiod.EarlyWriterConfig{Leases: lease, Judge: judge, Sink: sink, AlertWindows: store, Now: func() time.Time { return now }, Observe: func(result string) { results <- result }})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); writer.Run(ctx) }()
			defer func() { cancel(); <-done }()
			add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
			select {
			case got := <-results:
				t.Logf("expired=%t result=%s store=%d writes=%d", expired, got, store.calls, sink.batches())
				if expired {
					if got != observability.RealtimeEarlyRefusedNoLease || store.calls != 0 || sink.batches() != 0 {
						t.Fatal("lost lease reserved or wrote")
					}
				} else if got != observability.RealtimeEarlyFired || store.calls != 2 || sink.batches() != 1 {
					t.Fatal("valid lease did not choose and acknowledge")
				}
			case <-testwait.Expired(t):
				t.Fatal("no judgment")
			}
		})
	}
}
