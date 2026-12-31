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
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// The guards a read of the aggregate path runs under (016 B13, N+8): it is a query of the query service and takes one
// of the process's query permits as every query does, a first read short of one waiting for the second's turn; it has
// a deadline of its own; what it holds is reserved against the Slot's retained share as a polled series is; and a read
// not answered whole is named and counted, never left as a bare PARTIAL.

// flightPermits are the process's query permits as the worker hands them to its sources (cmd/alarmd
// productionQueryPermitAcquirer): the flight coordinator's.
type flightPermits struct{ flights *scheduler.FlightCoordinator }

func (permits flightPermits) AcquireQueryPermit(ctx context.Context, slot execution.SlotIdentity, operation execution.Operation,
	deadline time.Time) (access.QueryPermit, error) {
	permit, err := permits.flights.AcquireQueryPermit(ctx, slot, operation, deadline)
	if err != nil {
		return nil, err
	}
	return permit, nil
}

// newFlights is a flight coordinator of permits query permits on now's clock, a group queued for at most one and the
// ready queue for at most two.
func newFlights(t *testing.T, now func() time.Time, permits int) *scheduler.FlightCoordinator {
	t.Helper()
	flights, err := scheduler.NewFlightCoordinatorWithRecovery(scheduler.RecoveryLimits{ProcessQueryPermits: permits,
		RecoveryQueryPermits: 0, ReadyQueueCapacity: 2, RecoveryQueueCapacity: 2, MaxQueuedItemsPerQG: 1, MaxReplaySlots: 1,
		MaxReplayAge: time.Hour, RetryMinDelay: time.Second, RetryMaxDelay: time.Minute}, now)
	if err != nil {
		t.Fatal(err)
	}
	return flights
}

// saturate holds every permit of flights for polled groups and fills the ready queue with two more waiting, as a
// worker whose polled Slots have the query budget to themselves: a query asking now is turned away at once. free lets
// all of it go.
func saturate(t *testing.T, flights *scheduler.FlightCoordinator, now func() time.Time) (free func()) {
	t.Helper()
	slot := func(name string) execution.SlotIdentity {
		return execution.SlotIdentity{QueryGroup: execution.QueryGroupIdentity(name), EvaluationTime: execution.EvaluationTime(periodStart)}
	}
	held, err := flights.AcquireQueryPermit(context.Background(), slot("polled-held"), execution.OperationNormal, now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var waiting sync.WaitGroup
	for _, name := range []string{"polled-a", "polled-b"} {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			if permit, err := flights.AcquireQueryPermit(ctx, slot(name), execution.OperationNormal, now().Add(time.Hour)); err == nil {
				permit.Release()
			}
		}()
	}
	testwait.Until(t, "two polled queries queued for a permit", func() bool {
		queued := 0
		for _, count := range flights.QueryPermitOccupancy().Waiting {
			queued += count
		}
		return queued == 2
	})
	return func() {
		cancel()
		waiting.Wait()
		held.Release()
	}
}

// guarded is the stall rig over reader with the query permits given and the reads that did not answer whole heard in
// failures, the periods concluded in stalls.
func guarded(t *testing.T, reader realtimeperiod.PeriodVMReader, flights *scheduler.FlightCoordinator) (*rig,
	*realtimeperiod.PeriodBuckets, *[]string, *[]realtimeperiod.StallFacts) {
	t.Helper()
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	failures, stalls := &[]string{}, &[]realtimeperiod.StallFacts{}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader, Permits: flightPermits{flights: flights},
		ObserveVMReadFailure: func(reason string) { *failures = append(*failures, reason) },
		ObserveStall:         func(facts realtimeperiod.StallFacts) { *stalls = append(*stalls, facts) }}, "7")
	return r, buckets, failures, stalls
}

// baseline judges the rig's first five periods on three streamed series, the first read to seed the baseline.
func baseline(t *testing.T, r *rig, buckets *realtimeperiod.PeriodBuckets) {
	t.Helper()
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		if values, completeness := judged(t, r, k); len(values) != 3 || completeness != execution.CompletenessFull {
			t.Fatalf("whole period %d: %v %s", k, values, completeness)
		}
	}
}

// readyAt is when err defers the Slot to, and whether it does.
func readyAt(err error) (int64, bool) {
	var deferred interface{ ReadinessReadyAt() time.Time }
	if errors.As(err, &deferred) {
		return deferred.ReadinessReadyAt().Unix(), true
	}
	return 0, false
}

// valuesOf is Plan 7's records a consumer was handed, by host.
func valuesOf(consumer *recordingConsumer) map[string]string {
	values := map[string]string{}
	for _, batch := range consumer.batches {
		for _, record := range batch.Dataset.Records() {
			values[string(record.Dimensions["host"])] = string(record.Values["value"])
		}
	}
	return values
}

// completenessOf is the completion's physical query's completeness.
func completenessOf(completion execution.QueryExecutionCompletion) execution.Completeness {
	completeness := execution.Completeness("")
	for _, query := range completion.PhysicalQueries {
		completeness = query.Completeness
	}
	return completeness
}

// A read of the aggregate path takes one of the process's query permits for as long as it reads, and gives it back;
// it runs under a deadline of its own - the Slot's context has none - no longer than the time from a period's second
// read to the next period's first.
func TestAReadOfTheAggregatePathTakesAPermitAndHasADeadlineOfItsOwn(t *testing.T) {
	var r *rig
	clock := func() time.Time { return time.Unix(r.now.Load(), 0) }
	flights := newFlights(t, clock, 8)
	held := -1
	reader := &vmReader{answer: holding(threeHosts), during: func(context.Context) {
		held = flights.QueryPermitOccupancy().Inflight[execution.OperationNormal]
	}}
	r, buckets, failures, _ := guarded(t, reader, flights)
	baseline(t, r, buckets)
	sent := time.Now()
	if values, completeness := judged(t, r, 5); len(values) != 3 || completeness != execution.CompletenessFull {
		t.Fatalf("stalled period: %v %s, want the three from the aggregate path", values, completeness)
	}
	done := time.Now()
	read := reader.reads[len(reader.reads)-1]
	if held != 1 || flights.QueryPermitOccupancy().Inflight[execution.OperationNormal] != 0 {
		t.Fatalf("permits held: %d while reading, %d after; want one, then none",
			held, flights.QueryPermitOccupancy().Inflight[execution.OperationNormal])
	}
	if !read.hasDeadline || read.deadline.Before(sent.Add(10*time.Second)) || read.deadline.After(done.Add(10*time.Second)) {
		t.Fatalf("read deadline %v after the read began (set %v), want its own, ten seconds from the read",
			read.deadline.Sub(sent), read.hasDeadline)
	}
	if len(*failures) != 0 {
		t.Fatalf("failures %v, want none", *failures)
	}
}

// A first read that finds no query permit - the budget held and its queue full - is not sent: it waits for the second
// read's turn at start + 150, named and counted, and is read then, once; the period judged on it as any other.
func TestAFirstReadShortOfAPermitIsReadAtTheSecondsTurn(t *testing.T) {
	var r *rig
	clock := func() time.Time { return time.Unix(r.now.Load(), 0) }
	flights := newFlights(t, clock, 1)
	reader := &vmReader{answer: holding(threeHosts)}
	r, buckets, failures, _ := guarded(t, reader, flights)
	baseline(t, r, buckets)
	free := saturate(t, flights, clock)
	start := startOf(5)
	if _, _, err := r.read(slotOf(5), start+91); err == nil {
		t.Fatal("closed by the watermark: not deferred to its first read")
	}
	_, _, err := r.read(slotOf(5), start+100)
	if at, deferred := readyAt(err); !deferred || at != start+150 || reader.readsOf(start) != 0 {
		t.Fatalf("at start + 100 without a permit: deferred to %d (%v), %d reads; want start + 150, none sent",
			at-start, deferred, reader.readsOf(start))
	}
	if !reflect.DeepEqual(*failures, []string{realtimeperiod.VMReadFailurePermit}) {
		t.Fatalf("failures %v, want permit_unavailable once", *failures)
	}
	free()
	completion, consumer, err := r.read(slotOf(5), start+150)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40"}
	if values := valuesOf(consumer); !reflect.DeepEqual(values, want) || completenessOf(completion) != execution.CompletenessFull ||
		reader.readsOf(start) != 1 {
		t.Fatalf("at start + 150: %v %s after %d reads, want %v whole after one", values, completenessOf(completion),
			reader.readsOf(start), want)
	}
}

// A second read that finds no query permit either reads the period PARTIAL, vm_read_failed, by permit_unavailable -
// nothing sent past the process's query budget.
func TestASecondReadShortOfAPermitReadsThePeriodPartial(t *testing.T) {
	var r *rig
	clock := func() time.Time { return time.Unix(r.now.Load(), 0) }
	flights := newFlights(t, clock, 1)
	reader := &vmReader{answer: holding(threeHosts)}
	r, buckets, failures, stalls := guarded(t, reader, flights)
	baseline(t, r, buckets)
	free := saturate(t, flights, clock)
	defer free()
	start := startOf(5)
	if values, completeness := judged(t, r, 5); len(values) != 0 || completeness != execution.CompletenessPartial {
		t.Fatalf("no permit at either read: %v %s, want PARTIAL", values, completeness)
	}
	if reader.readsOf(start) != 0 || !reflect.DeepEqual(*failures, []string{realtimeperiod.VMReadFailurePermit,
		realtimeperiod.VMReadFailurePermit}) {
		t.Fatalf("%d reads sent, failures %v; want none sent, permit_unavailable twice", reader.readsOf(start), *failures)
	}
	last := (*stalls)[len(*stalls)-1]
	if last.PeriodStart != start || last.Result != realtimeperiod.VMReadFailed || last.Failure != realtimeperiod.VMReadFailurePermit {
		t.Fatalf("concluded %+v, want failed by permit_unavailable", last)
	}
}

// A read that does not answer whole is counted by why, and the period concluded by it says why; a read that fails
// without saying is counted unavailable, never left unnamed.
func TestAReadNotAnsweredWholeIsCountedByWhy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer realtimeperiod.VMRead
		want   string
	}{
		{"timed out", realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailureTimeout}, realtimeperiod.VMReadFailureTimeout},
		{"over the response limits", realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailureLimit}, realtimeperiod.VMReadFailureLimit},
		{"not saying why", realtimeperiod.VMRead{}, realtimeperiod.VMReadFailureUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r *rig
			reader := &vmReader{answer: holding(threeHosts)}
			r, buckets, failures, stalls := guarded(t, reader, newFlights(t, func() time.Time { return time.Unix(r.now.Load(), 0) }, 8))
			baseline(t, r, buckets)
			reader.answer = func(int, int64) (realtimeperiod.VMRead, error) { return tc.answer, errors.New("not whole") }
			if _, completeness := judged(t, r, 5); completeness != execution.CompletenessPartial {
				t.Fatalf("completeness %s, want PARTIAL", completeness)
			}
			last := (*stalls)[len(*stalls)-1]
			if !reflect.DeepEqual(*failures, []string{tc.want}) || last.Result != realtimeperiod.VMReadFailed || last.Failure != tc.want {
				t.Fatalf("failures %v, concluded %+v; want %s", *failures, last, tc.want)
			}
		})
	}
}

// The Slot's own context ending while the period is read - its deadline, or the worker letting go of the Slot - is not
// the aggregate path's failure: nothing concluded, nothing counted, and the period is read again when its Slot is.
func TestTheSlotsContextEndingLeavesThePeriodToBeReadAgain(t *testing.T) {
	var r *rig
	reader := &vmReader{answer: holding(threeHosts)}
	r, buckets, failures, stalls := guarded(t, reader, newFlights(t, func() time.Time { return time.Unix(r.now.Load(), 0) }, 8))
	baseline(t, r, buckets)
	start := startOf(5)
	if _, _, err := r.read(slotOf(5), start+91); err == nil {
		t.Fatal("not deferred to its first read")
	}
	ctx, cancel := context.WithCancel(context.Background())
	reader.during = func(context.Context) { cancel() }
	heard := len(*stalls)
	if _, err := r.readInto(ctx, slotOf(5), start+100, &recordingConsumer{}); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("the Slot's context ended: %v, want its error", err)
	}
	if len(*failures) != 0 || len(*stalls) != heard {
		t.Fatalf("failures %v, %d concluded; want none", *failures, len(*stalls)-heard)
	}
	reader.during = nil
	completion, consumer, err := r.read(slotOf(5), start+100)
	if err != nil || len(valuesOf(consumer)) != 3 || completenessOf(completion) != execution.CompletenessFull || reader.readsOf(start) != 2 {
		t.Fatalf("read again: %v %s err %v after %d reads, want the three whole after two", valuesOf(consumer),
			completenessOf(completion), err, reader.readsOf(start))
	}
}

// readInto reads the Slot evaluated at evaluation, at now, under ctx, into consumer.
func (r *rig) readInto(ctx context.Context, evaluation execution.EvaluationTime, now int64,
	consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	r.t.Helper()
	if _, found := r.contracts[evaluation]; !found {
		r.contracts[evaluation], r.plans[evaluation] = realtimeSlot(r.t, evaluation, r.strategies...)
	}
	r.now.Store(now)
	return r.source.Execute(ctx, normalRead(r.contracts[evaluation]), consumer)
}

// retainedShare is a Slot's retained share as its consumer reserves against it (the worker's streamed execution): room
// bytes, a reservation past them refused at once; held is what is reserved now, most the most ever held.
type retainedShare struct {
	room, held, most uint64
	refused          int
}

func (share *retainedShare) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if share.held+bytes > share.room {
		share.refused++
		return errors.New("retained share exhausted")
	}
	share.held += bytes
	share.most = max(share.most, share.held)
	return nil
}

func (share *retainedShare) ReleaseRetainedBytes(bytes uint64) { share.held -= bytes }

// reservingConsumer is a Slot's consumer that reserves retained bytes against its share, as the worker's does.
type reservingConsumer struct {
	*recordingConsumer
	*retainedShare
}

// hostsRead answers a period read of cpu_usage as the query service does, a series a host of hosts(read) - the read's
// order among the period's reads - one point each at start + 30.
type hostsRead struct {
	reads map[int64]int
	hosts func(read int) []string
}

func (h *hostsRead) ReadPeriod(ctx context.Context, read accessuq.PeriodRead,
	sink func(context.Context, accessuq.PeriodSeries) error) accessuq.PeriodAnswer {
	h.reads[read.Start]++
	for _, host := range h.hosts(h.reads[read.Start]) {
		series := accessuq.PeriodSeries{Labels: map[string]string{"host": host},
			Points: []accessuq.PeriodPoint{{TimeMs: (read.Start + 30) * 1000, Value: 40}}}
		if err := sink(ctx, series); err != nil {
			return accessuq.PeriodAnswer{Failure: accessuq.PeriodReadRefused, Err: err}
		}
	}
	return accessuq.PeriodAnswer{Complete: true}
}

// What a read of the aggregate path holds is reserved against the Slot's retained share as it is read, as a polled
// series is, and given back once the period is judged; a read short of the baseline is let go of as it is deferred, not
// held unreserved until start + 150. A share with no room for it reads the period PARTIAL by retained_refused.
func TestTheAggregatePathsPointsAreHeldUnderTheSlotsRetainedShare(t *testing.T) {
	for _, tc := range []struct {
		name string
		room uint64
		want string
	}{
		{"room for them", 1 << 20, ""},
		{"no room", 64, realtimeperiod.VMReadFailureRetained},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r *rig
			reads := &hostsRead{reads: map[int64]int{}, hosts: func(read int) []string {
				if read == 1 {
					return []string{"a"}
				}
				return []string{"a", "b", "c"}
			}}
			r, buckets, failures, _ := guarded(t, realtimecrosscheck.NewVMReader(reads, nil),
				newFlights(t, func() time.Time { return time.Unix(r.now.Load(), 0) }, 8))
			baseline(t, r, buckets)
			share := &retainedShare{room: tc.room}
			start := startOf(5)
			now := start + 91
			var completion execution.QueryExecutionCompletion
			var consumer *recordingConsumer
			for attempt := 0; ; attempt++ {
				if attempt == 4 {
					t.Fatal("deferred more than three times")
				}
				consumer = &recordingConsumer{}
				var err error
				completion, err = r.readInto(context.Background(), slotOf(5), now,
					reservingConsumer{recordingConsumer: consumer, retainedShare: share})
				if at, deferred := readyAt(err); deferred {
					if share.held != 0 {
						t.Fatalf("deferred to %d holding %d bytes reserved, want what was read let go of", at-start, share.held)
					}
					now = at
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				break
			}
			if share.held != 0 {
				t.Fatalf("%d bytes still reserved once the period was judged", share.held)
			}
			if tc.want == "" {
				if values := valuesOf(consumer); len(values) != 3 || completenessOf(completion) != execution.CompletenessFull ||
					share.most == 0 || len(*failures) != 0 {
					t.Fatalf("%v %s, most held %d, failures %v; want the three whole, read under the share", values,
						completenessOf(completion), share.most, *failures)
				}
				return
			}
			if completenessOf(completion) != execution.CompletenessPartial || share.refused == 0 ||
				!reflect.DeepEqual(*failures, []string{tc.want}) {
				t.Fatalf("%s, %d refused, failures %v; want PARTIAL by %s", completenessOf(completion), share.refused, *failures, tc.want)
			}
		})
	}
}

// A source that reads the aggregate path is not built without the process's query permits: it would send its reads
// past the budget every other query waits its turn under.
func TestAPeriodSourceReadingTheAggregatePathNeedsTheQueryPermits(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	config := realtimeperiod.SourceConfig{Plans: frozenPlans{}, Progress: progress, Channels: everEffective(),
		VMReader: &vmReader{answer: holding(threeHosts)}}
	if _, err := realtimeperiod.NewSource(buckets, config); err == nil {
		t.Fatal("built without query permits")
	}
	config.Permits = flightPermits{flights: newFlights(t, time.Now, 1)}
	if _, err := realtimeperiod.NewSource(buckets, config); err != nil {
		t.Fatal(err)
	}
	config.VMReader, config.Permits = nil, nil
	if _, err := realtimeperiod.NewSource(buckets, config); err != nil {
		t.Fatal(fmt.Errorf("reading nothing from the aggregate path, needing no permits: %w", err))
	}
}
