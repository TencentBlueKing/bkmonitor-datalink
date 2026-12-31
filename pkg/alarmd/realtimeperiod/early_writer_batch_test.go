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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// batchRig is an early writer started once its points are queued, so those
// queued are the ones that arrived together.
type batchRig struct {
	*earlyRig
	mu    sync.Mutex
	heard []string
	// batches is how many batches the writer was heard to take.
	batches int
	// now is the writer's clock.
	now func() time.Time
}

func newBatchRig(t *testing.T, queue int, plans ...realtimeperiod.HeldPlan) *batchRig {
	t.Helper()
	r := &batchRig{now: func() time.Time { return earlyNow }, earlyRig: &earlyRig{
		leases: &earlyLeases{authority: earlyLease{deadline: earlyNow.Add(time.Minute)}, held: true},
		judge:  &earlyJudge{answer: hostEvent}}}
	r.sink = &earlySink{leases: r.leases}
	r.buckets = realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: queue})
	if err := r.buckets.Hold(group, plans, 1<<24, time.Unix(periodStart, 0)); err != nil {
		t.Fatal(err)
	}
	return r
}

// hostOf is the series a point is of, and hostEvent its event, one id a host.
func hostOf(request realtimeperiod.EarlyRequest) string { return request.Point.Point.Labels[0].Value }

func hostEvent(request realtimeperiod.EarlyRequest) realtimeperiod.EarlyJudged {
	return realtimeperiod.EarlyJudged{Verdict: abnormalVerdict("event-" + hostOf(request))}
}

// groupLeases hands a group's lease, as the worker's bundle does.
type groupLeases interface {
	EnterLease(execution.QueryGroupIdentity) (execution.LeaseAuthority, func(), bool)
}

// run starts the writer over sink and leases and waits until want points
// were heard, in the order heard.
func (r *batchRig) run(t *testing.T, leases groupLeases, sink execution.EventSink, want int) []string {
	t.Helper()
	writer, err := realtimeperiod.NewEarlyWriter(r.buckets, realtimeperiod.EarlyWriterConfig{Leases: leases, Judge: r.judge, Sink: sink,
		Now: r.now, Observe: func(result string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.heard = append(r.heard, result)
		}, ObserveBatch: func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.batches++
		}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		writer.Run(ctx)
	}()
	testwait.Until(t, fmt.Sprintf("%d points heard", want), func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.heard) >= want
	})
	cancel()
	<-stopped
	return slices.Clone(r.heard)
}

// noted is the hosts whose record of the fixture's first period notes the
// event written early for it.
func (r *batchRig) noted(t *testing.T) map[string]string {
	t.Helper()
	noted := map[string]string{}
	for _, record := range take(t, r.buckets, periodStart).Records[planOf("7")] {
		if record.Early != nil {
			noted[record.Early.EventID] = record.Early.EventID
		}
	}
	return noted
}

func times(result string, count int) []string { return slices.Repeat([]string{result}, count) }

// The points of a group's period that arrived together are judged in one
// call and written in one batch under one entry of the lease, each noted on
// its own record (016 B5 section 10).
func TestEarlyPointsThatArrivedTogetherAreJudgedAndWrittenTogether(t *testing.T) {
	r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
	for index := range 10 {
		add(t, r.buckets, planOf("7"), at(fmt.Sprintf("h%d", index), 95, periodStart, 10))
	}
	if heard := r.run(t, r.leases, r.sink, 10); !slices.Equal(heard, times(observability.RealtimeEarlyFired, 10)) {
		t.Fatalf("heard %v, want ten fired", heard)
	}
	if !slices.Equal(r.judge.batches, []int{10}) || len(r.sink.written) != 1 || len(r.sink.written[0]) != 10 || r.leases.entered != 1 ||
		r.leases.inFlight() != 0 || r.sink.inFlight[0] != 1 || r.batches != 1 {
		t.Fatalf("judged in %v, written in %d batches, the lease entered %d times: want one of each", r.judge.batches,
			len(r.sink.written), r.leases.entered)
	}
	if noted := r.noted(t); len(noted) != 10 {
		t.Fatalf("noted %v, want each point's own event", noted)
	}
}

// Points taken together are at most a bound, and those of one group's
// several periods are written a period at a time, the earliest to come
// first: what was read for a batch is never written long after.
func TestEarlyPointsTakenTogetherAreBoundedAndWrittenAPeriodAtATime(t *testing.T) {
	r := newBatchRig(t, 512, heldPlan(t, "7", "cpu_usage"))
	for index := range 300 {
		add(t, r.buckets, planOf("7"), at(fmt.Sprintf("h%d", index), 95, periodStart, 10))
	}
	r.run(t, r.leases, r.sink, 300)
	if len(r.judge.batches) != 3 || slices.Max(r.judge.batches) != 128 || r.batches != 3 {
		t.Fatalf("300 points judged in batches of %v, want at most 128 each", r.judge.batches)
	}
	r = newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
	add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10), at("a", 95, periodStart+60, 10), at("b", 95, periodStart, 10))
	r.run(t, r.leases, r.sink, 3)
	if !slices.Equal(r.judge.batches, []int{2, 1}) || r.batches != 2 || r.judge.asked[2].Point.PeriodStart != periodStart+60 ||
		!slices.Equal(r.judge.asked[2].Open, []int64{periodStart}) {
		t.Fatalf("judged in %v, want the first period's two points, then the second's over the first", r.judge.batches)
	}
}

// A point of a batch that is not written leaves the others written, and is
// counted by its own reason: one judged to nothing, one that could not be
// judged, and one the sink refused of a batch it wrote the rest of.
func TestAnEarlyPointNotWrittenLeavesTheOthersOfItsBatchWritten(t *testing.T) {
	r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
	r.judge.answer = func(request realtimeperiod.EarlyRequest) realtimeperiod.EarlyJudged {
		switch hostOf(request) {
		case "quiet":
			return realtimeperiod.EarlyJudged{Verdict: realtimeperiod.EarlyVerdict{NotWritten: observability.RealtimeEarlyStateUnread}}
		case "failed":
			return realtimeperiod.EarlyJudged{Err: errors.New("evaluate")}
		}
		return hostEvent(request)
	}
	r.sink.err = refusedEvents{"event-refused"}
	for _, host := range []string{"a", "quiet", "failed", "refused", "b"} {
		add(t, r.buckets, planOf("7"), at(host, 95, periodStart, 10))
	}
	heard := r.run(t, r.leases, r.sink, 5)
	if want := []string{observability.RealtimeEarlyFired, observability.RealtimeEarlyStateUnread, observability.RealtimeEarlyJudgeFailed,
		observability.RealtimeEarlyWriteFailed, observability.RealtimeEarlyFired}; !slices.Equal(heard, want) {
		t.Fatalf("heard %v, want %v", heard, want)
	}
	if noted := r.noted(t); len(noted) != 2 || noted["event-a"] == "" || noted["event-b"] == "" {
		t.Fatalf("noted %v, want the two events written", noted)
	}
}

// refusedEvents is the sink's refusal of some events of a batch it wrote
// the rest of (kafka.OutputPartiallyRejectedError).
type refusedEvents []string

func (refused refusedEvents) Error() string { return "refused in part" }

func (refused refusedEvents) OutputNotWrittenEventIDs() []string { return refused }

// A batch whose write failed whole notes none of its events: its period's
// Slot writes them, under the same ids. One the sink deferred, its lease too
// near its deadline, is refused whole as without a lease.
func TestAnEarlyBatchNotWrittenIsNotedOnNoRecord(t *testing.T) {
	for want, failed := range map[string]error{observability.RealtimeEarlyWriteFailed: errors.New("no ACK"),
		observability.RealtimeEarlyRefusedNoLease: leaseExpiring{}} {
		r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
		r.sink.err = failed
		add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 95, periodStart, 10))
		if heard := r.run(t, r.leases, r.sink, 2); !slices.Equal(heard, times(want, 2)) {
			t.Fatalf("heard %v, want both %s", heard, want)
		}
		if noted := r.noted(t); len(noted) != 0 {
			t.Fatalf("%s: noted %v, want none", want, noted)
		}
	}
}

// A strategy edited, or disabled, while the batch its points are of is
// being judged writes no event of it: the Plan held as the batch comes to be
// written is not the one judged. The other strategy's points of the batch
// are written.
func TestAStrategyCutOverWhileItsBatchIsJudgedWritesNoneOfIt(t *testing.T) {
	kept := heldPlan(t, "8", "cpu_usage")
	edited := heldPlan(t, "7", "cpu_usage")
	edited.Revision = "edited"
	for name, now := range map[string][]realtimeperiod.HeldPlan{"edited": {edited, kept}, "disabled": {kept}} {
		t.Run(name, func(t *testing.T) {
			r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"), kept)
			add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 95, periodStart, 10))
			add(t, r.buckets, planOf("8"), at("c", 95, periodStart, 10))
			r.judge.judging = func() {
				if err := r.buckets.Hold(group, now, 1<<24, time.Unix(periodStart, 0)); err != nil {
					t.Error(err)
				}
			}
			heard := r.run(t, r.leases, r.sink, 3)
			if want := []string{observability.RealtimeEarlyPlanRevised, observability.RealtimeEarlyPlanRevised,
				observability.RealtimeEarlyFired}; !slices.Equal(heard, want) {
				t.Fatalf("heard %v, want %v", heard, want)
			}
			if len(r.sink.written) != 1 || len(r.sink.written[0]) != 1 || r.sink.written[0][0].EventID != "event-c" {
				t.Fatalf("written %+v, want the kept strategy's event alone", r.sink.written)
			}
		})
	}
}

// A lease lost between two batches refuses the second before anything is
// read for it: none is taken over from the batch before.
func TestALeaseLostBetweenEarlyBatchesRefusesTheNext(t *testing.T) {
	r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
	add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10), at("a", 95, periodStart+60, 10), at("b", 95, periodStart+60, 10))
	r.judge.judging = func() {
		r.leases.mu.Lock()
		defer r.leases.mu.Unlock()
		r.leases.held = false
	}
	heard := r.run(t, r.leases, r.sink, 3)
	if want := append([]string{observability.RealtimeEarlyFired}, times(observability.RealtimeEarlyRefusedNoLease, 2)...); !slices.Equal(heard, want) {
		t.Fatalf("heard %v, want %v", heard, want)
	}
	if !slices.Equal(r.judge.batches, []int{1}) || r.batches != 2 {
		t.Fatalf("judged in %v of %d batches, want the batch after the lease was lost not judged", r.judge.batches, r.batches)
	}
}

// admittingSink admits a batch as the output does (kafka admitAgainstLease):
// by what is left of the lease it is written under, confirmed once when that
// is short, and any batch under none.
type admittingSink struct {
	*earlySink
	now func() time.Time
}

func (sink admittingSink) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	if authority, ok := execution.LeaseAuthorityFromContext(ctx); ok &&
		execution.HoldLease(ctx, authority, sink.now, 500*time.Millisecond) != nil {
		return leaseExpiring{}
	}
	return sink.earlySink.WriteBatch(ctx, events)
}

// A batch takes longer to judge than a point, and what its group's lease
// was as it was entered may not be what it is as the batch comes to be
// written. The batch is written under the lease and the sink asks it again:
// quiet past its horizon meanwhile, the group still the worker's, the whole
// batch is written; the group moved to another worker, which holds it by
// now, none of it is written, none is noted on its record, and every point
// is counted refused (016 B5 section 10).
func TestABatchJudgedPastItsLeasesHorizonIsWrittenOnlyIfItsGroupIsStillTheWorkers(t *testing.T) {
	hosts := []string{"a", "b", "c"}
	for _, tc := range []struct {
		name    string
		judging func(lease heldLease, ahead func(time.Duration))
		want    string
	}{
		{"still the worker's", func(_ heldLease, ahead func(time.Duration)) { ahead(5 * time.Second) }, observability.RealtimeEarlyFired},
		{"moved to another worker", func(lease heldLease, _ func(time.Duration)) { lease.moved() }, observability.RealtimeEarlyRefusedNoLease},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lease := newHeldLease(t)
			var ahead atomic.Int64
			r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
			r.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
			r.leases.authority = lease.session
			for _, host := range hosts {
				add(t, r.buckets, planOf("7"), at(host, 95, periodStart, 10))
			}
			r.judge.judging = func() { tc.judging(lease, func(by time.Duration) { ahead.Store(int64(by)) }) }
			heard := r.run(t, r.leases, admittingSink{earlySink: r.sink, now: r.now}, len(hosts))
			if !slices.Equal(heard, times(tc.want, len(hosts))) || !slices.Equal(r.judge.batches, []int{len(hosts)}) || r.leases.inFlight() != 0 {
				t.Fatalf("heard %v, judged in %v, %d in flight; want every point %s of one batch judged", heard, r.judge.batches,
					r.leases.inFlight(), tc.want)
			}
			written, noted := 0, 0
			if tc.want == observability.RealtimeEarlyFired {
				written, noted = 1, len(hosts)
			}
			if got := r.noted(t); r.sink.batches() != written || len(got) != noted {
				t.Fatalf("%d batches written, noted %v; want %d written and %d noted", r.sink.batches(), got, written, noted)
			}
		})
	}
}

// eachLease holds every group under one authority.
type eachLease struct{ execution.LeaseAuthority }

func (lease eachLease) EnterLease(execution.QueryGroupIdentity) (execution.LeaseAuthority, func(), bool) {
	return lease.LeaseAuthority, func() {}, true
}

// meetingSink writes a batch only once several are being written at once.
type meetingSink struct {
	arrived sync.WaitGroup
}

func (sink *meetingSink) WriteBatch(context.Context, []contract.TriggerEventV1) error {
	sink.arrived.Done()
	sink.arrived.Wait()
	return nil
}

// Several groups' points that arrived together are written side by side: a
// group waiting on its round trips does not hold the others back.
func TestSeveralGroupsEarlyPointsAreWrittenSideBySide(t *testing.T) {
	r := newBatchRig(t, 16, heldPlan(t, "7", "cpu_usage"))
	groups := []execution.QueryGroupIdentity{group, "group-2", "group-3", "group-4"}
	for _, held := range groups {
		if err := r.buckets.Hold(held, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage")}, 1<<24, time.Unix(periodStart, 0)); err != nil {
			t.Fatal(err)
		}
		if got := r.buckets.Add(held, []execution.PlanIdentity{planOf("7")}, at("a", 95, periodStart, 10)); got != realtimeperiod.AddAccepted {
			t.Fatalf("%s: %q", held, got)
		}
	}
	sink := &meetingSink{}
	sink.arrived.Add(len(groups))
	heard := r.run(t, eachLease{earlyLease{deadline: earlyNow.Add(time.Minute)}}, sink, len(groups))
	if !slices.Equal(heard, times(observability.RealtimeEarlyFired, len(groups))) {
		t.Fatalf("heard %v, want every group's point written", heard)
	}
}
