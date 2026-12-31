// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// slotDiversions reads alarmd_slot_diversions_total for reason.
func slotDiversions(t *testing.T, fixture *cutoverStallFixture, reason string) float64 {
	t.Helper()
	families, err := fixture.bundle.dependencies.Recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "alarmd_slot_diversions_total" {
			continue
		}
		for _, series := range family.GetMetric() {
			for _, label := range series.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					return series.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// Through the production runtime, a round is judged short of time against the
// deadline its read is cut at under the runtime's measured post-query tail.
// The tail here is measured at about thirty seconds, well past the frozen
// reserve: two seconds before the deadline it puts the read at, the round is
// short of the five a read is given and goes to replay as readiness_late,
// though by its frozen deadline it had well over five.
func TestTheProductionRuntimeDivertsByTheMeasuredTail(t *testing.T) {
	fixture := startCutoverFixture(t, nil)
	// The tail is measured, as a deployment measures it, so the shaper that
	// republishes the reserve on its own ticks publishes this one too.
	flights := fixture.production.dependencies.Flights
	for range scheduler.PostQueryTailMinSamples {
		flights.RecordPostQueryTail(fixture.now(), fixture.queryGroup, 30*time.Second)
	}
	tail := flights.PostQueryTail()
	if tail < 30*time.Second || tail > 40*time.Second {
		t.Fatalf("measured tail %v, want about 30s", tail)
	}
	flights.LiveReserve().Set(tail)
	before := slotDiversions(t, fixture, "readiness_late")
	// The round's consumer deadline is a period after it; its read is cut the
	// tail before that. Two seconds before that cut is well over five before
	// its frozen deadline.
	consumerDeadline := (fixture.base + 120) * 1000
	fixture.clock.Store(consumerDeadline - tail.Milliseconds() - 2_000)
	if _, _, err := fixture.runner.RunOne(context.Background()); err != nil {
		t.Fatalf("RunOne() = %v", err)
	}
	if after := slotDiversions(t, fixture, "readiness_late"); after != before+1 {
		t.Fatalf("readiness_late diversions %v -> %v, want one more", before, after)
	}
}

// slotsDiverting reads alarmd_slot_diverting_query_groups as the replica exports it.
func slotsDiverting(t *testing.T, bundle *phaseTwoWorkerBundle) float64 {
	t.Helper()
	families, err := bundle.dependencies.Recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "alarmd_slot_diverting_query_groups" {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("alarmd_slot_diverting_query_groups is not exported")
	return 0
}

// A Query Group whose post-query tail leaves its rounds no time is one that keeps being diverted, in the gauge its
// replica exports, from its third diverted round on. What comes between them is no break in the run. Its Slots are held
// for their data, as the production wait holds them, so each is turned away once before it is diverted; one is past its
// deadline when the scheduler is back to it, and is replayed as backlog without being diverted; and one is read in its
// own round and loses the read. The next read there ends the run.
func TestAQueryGroupThatKeepsBeingDivertedIsCountedThroughItsOtherRounds(t *testing.T) {
	run := newFirstRoundRun(t, execution.MinimumSettlingWait+4*time.Second, firstRoundThreshold)
	flights := run.bundle.dependencies.Ownership.(*productionPhaseTwoOwnership).dependencies.Flights
	const tail = 20 * time.Second
	for range scheduler.PostQueryTailMinSamples {
		flights.RecordPostQueryTail(time.Unix(run.clock.Load(), 0), run.bundle.queryGroups[0], tail)
	}
	flights.LiveReserve().Set(flights.PostQueryTail())
	lines := func(stage observability.Stage, slot int64) (found []observability.Observation) {
		run.mu.Lock()
		defer run.mu.Unlock()
		for _, line := range run.slotLines {
			if line.Stage == stage && line.Trace.EvaluationTime == slot {
				found = append(found, line)
			}
		}
		return found
	}
	diverted := func(slot int64, diverting float64) {
		t.Helper()
		// Inside the last five seconds, what a read is given, before the read is cut for the tail; its frozen deadline is
		// a long way off yet.
		late := slot + 60 - int64(flights.PostQueryTail()/time.Second) + 1
		for second := slot; second < late && len(lines(observability.StageSlotCompleted, slot)) == 0; second++ {
			run.at(t, second)
		}
		if waited := lines(observability.StageSlotCompleted, slot); len(waited) != 1 || waited[0].Result != observability.ResultRetrying ||
			waited[0].ReasonCode != observability.ReasonCode(contract.ReasonQueryNotReady) {
			t.Fatalf("Slot %+d before its data: %+v, want it turned away once", slot-run.base, waited)
		}
		run.at(t, late)
		if len(lines(observability.StageSlotDiverted, slot)) != 1 {
			t.Fatalf("Slot %+d at %+d was not diverted", slot-run.base, late-run.base)
		}
		if got := slotsDiverting(t, run.bundle); got != diverting {
			t.Fatalf("%v Query Groups diverting after Slot %+d, want %v", got, slot-run.base, diverting)
		}
	}
	diverted(run.base, 0)
	diverted(run.base+60, 0)
	run.at(t, run.base+180)
	completed := lines(observability.StageSlotCompleted, run.base+120)
	if len(completed) == 0 || completed[0].Operation != observability.OperationReplay || completed[0].Result != observability.ResultSuccess ||
		len(lines(observability.StageSlotDiverted, run.base+120)) != 0 {
		t.Fatalf("the Slot past its deadline: %+v, want it replayed and not diverted", completed)
	}
	diverted(run.base+180, 1)
	inItsRound := func(slot int64, kind execution.CompletionKind, diverting float64) {
		t.Helper()
		for second := slot; second < slot+60-int64(flights.PostQueryTail()/time.Second)-5; second++ {
			run.at(t, second)
			ended := lines(observability.StageSlotCompleted, slot)
			if len(ended) == 0 || ended[len(ended)-1].SlotCompletionKind == "" {
				continue
			}
			if last := ended[len(ended)-1]; last.Operation != observability.OperationNormal || last.SlotCompletionKind != string(kind) {
				t.Fatalf("Slot %+d ended %+v, want its own round's %s", slot-run.base, last, kind)
			}
			if got := slotsDiverting(t, run.bundle); got != diverting {
				t.Fatalf("%v Query Groups diverting after Slot %+d ended %s, want %v", got, slot-run.base, kind, diverting)
			}
			return
		}
		t.Fatalf("Slot %+d did not end in its own round: %+v", slot-run.base, lines(observability.StageSlotCompleted, slot))
	}
	run.loses.Store(true)
	inItsRound(run.base+240, execution.CompletionUnavailable, 1)
	run.loses.Store(false)
	inItsRound(run.base+300, execution.CompletionFull, 0)
}
