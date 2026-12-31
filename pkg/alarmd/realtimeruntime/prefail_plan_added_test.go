// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// A strategy comes back to the realtime Query Group it shares with another at a schedule cutover. The group is held
// for the other alone; the first Slot of the new Segment freezes both. The worker wires the runtime as the period
// source's Holdings (cmd/alarmd runtime_phase_two_realtime.go): Source.Execute shows the Slot to the runtime (SlotFrozen) and goes on to Take the period. These cases build that
// pair - the real runtime and the real period source over one set of buckets - and read what each Plan's physical
// query completes as, period by period.

// rigPlans resolves a Slot's frozen Plan as the case set it (the worker's frozen Plan source).
type rigPlans struct{ r *rig }

func (plans rigPlans) ResolveFrozenPlan(_ context.Context, contractRef execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	plans.r.mu.Lock()
	at, found := plans.r.frozen[contractRef.Slot.QueryGroup]
	plans.r.mu.Unlock()
	if !found {
		return access.FrozenPlan{}, fmt.Errorf("fixture: group %s not set", contractRef.Slot.QueryGroup)
	}
	_, frozen := at(contractRef.Slot.EvaluationTime)
	return frozen, nil
}

// effective is every item's channel taken effect long ago: no Plan withholds its no-data.
type effective struct{}

func (effective) NoDataFrom(_ context.Context, _, _ string, items []contract.RealtimeItemKey) (map[contract.RealtimeItemKey]int64, error) {
	from := make(map[contract.RealtimeItemKey]int64, len(items))
	for _, key := range items {
		from[key] = 1
	}
	return from, nil
}

// periodConsumer is the Slot's consumer: it keeps the header and what it was handed.
type periodConsumer struct {
	header  execution.InternalExecutionHeader
	batches []execution.SeriesExecutionBatch
}

func (consumer *periodConsumer) Begin(_ context.Context, header execution.InternalExecutionHeader) error {
	consumer.header = header
	return nil
}

func (consumer *periodConsumer) ConsumeSeries(_ context.Context, batch execution.SeriesExecutionBatch) error {
	consumer.batches = append(consumer.batches, batch)
	return nil
}

func (consumer *periodConsumer) ResolvedTargets() execution.TargetMemberships { return nil }

func (consumer *periodConsumer) ResolvedScopeGroups() execution.ScopeGroupMemberships { return nil }

// planRead is how a Plan's physical query of a period completed.
type planRead struct {
	completeness execution.Completeness
	data         execution.DataState
	partial      bool
}

func (read planRead) String() string {
	return fmt.Sprintf("%s/%s partial=%t", read.completeness, read.data, read.partial)
}

// readByPlan is each Plan's read of the period by its strategy: a query that delivered series is the Plan its batches
// name as consumer; a query that delivered none is the one Plan of the two no batch names.
func readByPlan(t *testing.T, completion execution.QueryExecutionCompletion, consumer *periodConsumer,
	_ access.FrozenPlan) map[string]planRead {
	t.Helper()
	byQuery := map[execution.PhysicalQueryDigest]string{}
	for _, batch := range consumer.batches {
		if len(batch.Inputs) > 0 {
			byQuery[batch.PhysicalQuery] = batch.Inputs[0].Consumer.Plan.StrategyID
		}
	}
	named := map[string]bool{}
	for _, strategyID := range byQuery {
		named[strategyID] = true
	}
	reads := map[string]planRead{}
	for _, query := range completion.PhysicalQueries {
		strategyID, found := byQuery[query.PhysicalQuery]
		if !found {
			for _, candidate := range []string{cpu.strategyID, mem.strategyID} {
				if !named[candidate] {
					strategyID = candidate
				}
			}
		}
		if _, twice := reads[strategyID]; twice || strategyID == "" {
			t.Fatalf("query %s read as %q twice or as no Plan's: %+v", query.PhysicalQuery, strategyID, completion.PhysicalQueries)
		}
		reads[strategyID] = planRead{completeness: query.Completeness, data: query.DataState, partial: query.PartialEvidence != nil}
	}
	if len(reads) != 2 {
		t.Fatalf("reads %v, want one for each Plan", reads)
	}
	return reads
}

// sharedGroupRig is the runtime and period source of one worker over one set of buckets, the group held for the other's
// analogue (cpu) alone at evaluation, its reader having read past the period that Slot reads.
type sharedGroupRig struct {
	*rig
	source  *realtimeperiod.Source
	read    *reader
	heardMu sync.Mutex
	heard   []realtimeperiod.PeriodFacts
}

const sharedGroup = execution.QueryGroupIdentity("g-shared")

// firstBack is the first Slot of the Segment the Plan back (mem) comes back in, a minute before the clock: its period
// [firstBack-120, firstBack-60) has ended.
var firstBack = execution.EvaluationTime(base + 3600)

func newSharedGroupRig(t *testing.T, primeTimeout time.Duration) *sharedGroupRig {
	t.Helper()
	r := newRig(t, primeTimeout)
	r.cmdb.learn("h1", host{})
	r.set(sharedGroup, firstBack, delay, facts(t, input("t-shared"), nil), cpu)
	r.runtime.Held(sharedGroup, 1)
	r.heldOnce(sharedGroup)
	s := &sharedGroupRig{rig: r, read: r.mustReader("t-shared")}
	source, err := realtimeperiod.NewSource(r.buckets, realtimeperiod.SourceConfig{Plans: rigPlans{r: r}, Progress: r.runtime,
		Holdings: r.runtime, Channels: effective{}, Now: r.now,
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) {
			s.heardMu.Lock()
			s.heard = append(s.heard, facts)
			s.heardMu.Unlock()
		}})
	if err != nil {
		t.Fatal(err)
	}
	s.source = source
	return s
}

// readThrough has the reader read every partition to the clock, past every period that has ended.
func (s *sharedGroupRig) readThrough() {
	s.read.reads(map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: s.now().UnixMilli(), CaughtUp: true, Ready: true}},
		nil)
}

// slot runs the Slot at evaluation as the worker's query port does: under the lifecycle the group is held under,
// shown to the runtime by the period source, and reads each Plan's period.
func (s *sharedGroupRig) slot(t *testing.T, evaluation execution.EvaluationTime) (map[string]planRead, error) {
	t.Helper()
	s.rig.mu.Lock()
	at := s.frozen[sharedGroup]
	s.rig.mu.Unlock()
	contractRef, frozen := at(evaluation)
	consumer := &periodConsumer{}
	completion, err := s.source.Execute(under(1), execution.QueryExecutionRequest{Contract: contractRef,
		Operation: execution.OperationNormal, AttemptNo: 1}, consumer)
	if err != nil {
		return nil, err
	}
	return readByPlan(t, completion, consumer, frozen), nil
}

// partialPlansHeard is the plan_added partial reads heard for the period starting at start.
func (s *sharedGroupRig) partialPlansHeard(start int64) (int, bool) {
	s.heardMu.Lock()
	defer s.heardMu.Unlock()
	for _, facts := range s.heard {
		if facts.PeriodStart == start {
			return facts.PartialPlans[realtimeperiod.PeriodPartialPlanAdded], true
		}
	}
	return 0, false
}

// comeBack freezes the group's Slots from firstBack on with both Plans - the Segment the Plan back came back in - and
// runs the Slot at firstBack, its period's points delivered before: a point of each Plan's metric.
func (s *sharedGroupRig) comeBack(t *testing.T) (map[string]planRead, error) {
	t.Helper()
	periodStart := int64(firstBack) - delay - 60
	s.read.deliver(row("cpu_usage", 10, periodStart+10, labels("h1")), row("mem_usage", 70, periodStart+20, labels("h1")))
	s.readThrough()
	s.set(sharedGroup, firstBack, delay, facts(t, input("t-shared"), nil), cpu, mem)
	return s.slot(t, firstBack)
}

// The Slot that first freezes the Plan back reads that Plan's period PARTIAL (plan_added): the buckets held nothing
// of it while the period was open. Read whole and empty, the Plan is judged on no data for a period its points went
// to no bucket - no event, not counted partial, and the period never read again.
//
// The worker's prime of the tenant's CMDB facts runs in the in-place holding before the buckets are held again
// (realtimeruntime runtime.go reviseSteps: heldPlans, prime, then Buckets.Hold); here it takes 300 ms, as a cold cache
// can, which fixes the order the worker's timing leaves open.
func TestPreFailThePlanBackInItsGroupReadsItsFirstPeriodPartialWhenThePrimeIsSlow(t *testing.T) {
	s := newSharedGroupRig(t, 300*time.Millisecond)
	s.cmdb.mu.Lock()
	s.cmdb.blocked = true
	s.cmdb.mu.Unlock()
	reads, err := s.comeBack(t)
	if err != nil {
		t.Fatalf("the first Slot back: %v", err)
	}
	periodStart := int64(firstBack) - delay - 60
	added, _ := s.partialPlansHeard(periodStart)
	t.Logf("first Slot back (period %d): %v; plan_added heard %d; holds %v", periodStart, reads, added, s.snapshot(&s.holds))
	if got := reads[mem.strategyID]; got.completeness != execution.CompletenessPartial || !got.partial {
		t.Errorf("the Plan back reads its first period %v, want PARTIAL (plan_added): its points went to no bucket", got)
	}
	if got := reads[cpu.strategyID]; got.completeness != execution.CompletenessFull || got.data != execution.DataStateData {
		t.Errorf("the Plan held all along reads %v, want whole with its point", got)
	}
	s.cmdb.mu.Lock()
	s.cmdb.blocked = false
	s.cmdb.mu.Unlock()
	testwait.Until(t, "the group held again for both Plans", func() bool {
		return s.count(&s.holds, realtimeruntime.HoldRevised) == 1 &&
			s.count(&s.holds, realtimeruntime.HoldHeld) == 2
	})
	// The periods after it, each Slot a minute on: which of them read the Plan back PARTIAL.
	partialFrom := []int64{}
	for k := int64(1); k <= 3; k++ {
		s.advance(time.Minute)
		at := firstBack + execution.EvaluationTime(60*k)
		start := int64(at) - delay - 60
		s.read.deliver(row("cpu_usage", 10, start+10, labels("h1")), row("mem_usage", 70, start+20, labels("h1")))
		s.readThrough()
		s.set(sharedGroup, at, delay, facts(t, input("t-shared"), nil), cpu, mem)
		reads, err := s.slot(t, at)
		if err != nil {
			t.Fatalf("Slot %d: %v", at, err)
		}
		heardAdded, _ := s.partialPlansHeard(start)
		t.Logf("Slot %d (period %d): %v; plan_added heard %d", at, start, reads, heardAdded)
		if reads[mem.strategyID].completeness == execution.CompletenessPartial {
			partialFrom = append(partialFrom, start)
		}
	}
	t.Logf("periods after the first read PARTIAL for the Plan back: %v", partialFrom)
	// What the worker counts (alarmd_realtime_partial_periods_total{reason="plan_added"}, from these facts): one period
	// for the Plan back, the first, it reads PARTIAL; the period after it reads whole.
	if want := []int64{periodStart + 60}; len(partialFrom) != 1 || partialFrom[0] != want[0] {
		t.Logf("periods after the first read PARTIAL %v (the first after it is %d)", partialFrom, want[0])
	}
}

// The same with the worker's own timing - the prime answering at once - run many times: how often the Slot's Take
// comes before the in-place holding's Hold, and the Plan's first period is read whole and empty.
func TestPreFailThePlanBackInItsGroupReadsItsFirstPeriodPartialUnderTheWorkersTiming(t *testing.T) {
	const runs = 200
	whole := 0
	var sample map[string]planRead
	for run := 0; run < runs; run++ {
		s := newSharedGroupRig(t, time.Second)
		reads, err := s.comeBack(t)
		if err != nil {
			t.Fatalf("run %d, the first Slot back: %v", run, err)
		}
		if got := reads[mem.strategyID]; got.completeness != execution.CompletenessPartial {
			whole++
			sample = reads
		}
	}
	t.Logf("%d of %d runs read the Plan back's first period not PARTIAL (e.g. %v)", whole, runs, sample)
	if whole > 0 {
		t.Errorf("%d of %d runs read the Plan back's first period whole: the Slot's Take came before the in-place holding's Hold",
			whole, runs)
	}
}

// The same path for a Plan the group holds at another revision: the Slot freezes the
// Plan changed - here its condition narrowed - the group held for its revision before, and the runtime holds it again
// in place (plan_changed). The period the Slot reads was filed by the revision before, so the Plan reads it PARTIAL
// (plan_changed), whichever of the Slot's Take and the in-place holding's Hold comes first - run many times on the
// worker's own timing.
func TestPreFailThePlanChangedInItsGroupReadsItsFirstPeriodPartialUnderTheWorkersTiming(t *testing.T) {
	narrowed := cpu
	narrowed.conditions = [][]contract.RealtimeConditionV2{{{Key: "module", Method: contract.RealtimeConditionEq, Values: []string{"db"}}}}
	const runs = 200
	whole := 0
	var sample execution.QueryExecutionCompletion
	for run := 0; run < runs; run++ {
		s := newSharedGroupRig(t, time.Second)
		periodStart := int64(firstBack) - delay - 60
		s.read.deliver(row("cpu_usage", 10, periodStart+10, labels("h1")))
		s.readThrough()
		s.set(sharedGroup, firstBack, delay, facts(t, input("t-shared"), nil), narrowed)
		s.rig.mu.Lock()
		at := s.frozen[sharedGroup]
		s.rig.mu.Unlock()
		contractRef, _ := at(firstBack)
		completion, err := s.source.Execute(under(1), execution.QueryExecutionRequest{Contract: contractRef,
			Operation: execution.OperationNormal, AttemptNo: 1}, &periodConsumer{})
		if err != nil {
			t.Fatalf("run %d, the first Slot changed: %v", run, err)
		}
		if len(completion.PhysicalQueries) != 1 {
			t.Fatalf("run %d: queries %+v, want the one Plan's", run, completion.PhysicalQueries)
		}
		if query := completion.PhysicalQueries[0]; query.Completeness != execution.CompletenessPartial || query.PartialEvidence == nil {
			whole++
			sample = completion
		}
	}
	if whole > 0 {
		t.Errorf("%d of %d runs read the changed Plan's first period whole (e.g. %+v): the Slot's Take came before the in-place "+
			"holding's Hold", whole, runs, sample.PhysicalQueries)
	}
}
