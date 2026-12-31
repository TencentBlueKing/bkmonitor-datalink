// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

func TestSlotExecutionCoordinatorUsesOneExecutePath(t *testing.T) {
	methodType := reflect.TypeOf((*worker.SlotExecutionCoordinator)(nil))
	if methodType.NumMethod() != 1 || methodType.Method(0).Name != "Execute" {
		t.Fatalf("public methods=%v, want only Execute", publicMethodNames(methodType))
	}
	for _, operation := range []execution.Operation{execution.OperationNormal, execution.OperationRetry, execution.OperationReplay} {
		t.Run(string(operation), func(t *testing.T) {
			fixture := newFixture(t, true, "")
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(operation))
			if err != nil || !result.Completed {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			assertTrace(t, fixture.trace, fullTrace)
			assertObservedOperations(t, fixture.observations, operation)
		})
	}
}

func TestSlotExecutionCoordinatorForwardsNonIdentityAttemptFacts(t *testing.T) {
	fixture := newFixture(t, true, "")
	request := slotRequest(execution.OperationReplay)
	request.AttemptNo = 3
	if _, err := fixture.coordinator.Execute(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if fixture.ports.lastQuery.Contract != request.Contract ||
		fixture.ports.lastQuery.Operation != request.Operation ||
		fixture.ports.lastQuery.AttemptNo != request.AttemptNo {
		t.Fatalf("query request=%+v, want contract/operation/attempt from %+v", fixture.ports.lastQuery, request)
	}
}

func TestSlotExecutionCoordinatorProbeStopsUntilReady(t *testing.T) {
	fixture := newFixture(t, false, "")
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationProbe))
	if err != nil || result.Completed {
		t.Fatalf("unready probe result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{"query", "gap_load"})

	readyFixture := newFixture(t, true, "")
	result, err = readyFixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationProbe))
	if err != nil || !result.Completed {
		t.Fatalf("ready probe result=%+v error=%v", result, err)
	}
	assertTrace(t, readyFixture.trace, fullTrace)
}

func TestSlotExecutionCoordinatorDiscardsProvisionalResultsWithoutCompletion(t *testing.T) {
	fixture := newFixture(t, true, "query_after_series")
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err == nil || result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{"query"})
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 || !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatal("provisional result escaped before trustworthy completion")
	}
}

func TestSlotExecutionCoordinatorObservesReadinessDeferralWithoutFailureOrSideEffects(t *testing.T) {
	fixture := newFixture(t, true, "")
	readyAt := time.Unix(1_800_000_030, 0)
	fixture.ports.executeOverride = func(
		context.Context,
		execution.QueryExecutionRequest,
		execution.QueryExecutionConsumer,
	) (execution.QueryExecutionCompletion, error) {
		return execution.QueryExecutionCompletion{}, fmt.Errorf("wrapped readiness: %w", coordinatorReadinessDeferredError{readyAt: readyAt})
	}
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err == nil || result != (execution.SlotExecutionResult{}) {
		t.Fatalf("Execute() result=%+v error=%v, want deferred zero result and propagated error", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateLoadCalls != 0 || fixture.ports.stateApplyCalls != 0 ||
		!isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatal("readiness deferral crossed State/Event/Progress side-effect boundary")
	}
	steps := slotObservations(fixture.observations)
	if len(steps) != 1 {
		t.Fatalf("observations=%+v, want only query completion", steps)
	}
	observation := steps[0]
	if observation.Stage != observability.StageQueryCompleted || observation.Result != observability.ResultRetrying ||
		observation.Err != nil {
		t.Fatalf("readiness observation=%+v, want retrying without failure", observation)
	}
	// The reason has to name the condition. An empty one normalizes to
	// internal_unknown on a non-success result, and a deferral is neither
	// internal nor unknown - it is the contract saying "not yet".
	want := observability.ReasonCode(contract.ReasonQueryNotReady)
	if reason := observability.NormalizeReason(observation.ReasonCode, observation.Result); reason != want {
		t.Fatalf("readiness reason=%q (normalized %q), want %q", observation.ReasonCode, reason, want)
	}
	// And what it waits for, as the deferral named it.
	if facts := observation.ReadinessDeferral; facts == nil || facts.PhysicalQuery != "physical-304" ||
		facts.Requirement != "primary" || facts.ReadyAtUnixMilli != readyAt.UnixMilli() || facts.Basis != observability.ReadinessBasisSettleWait {
		t.Fatalf("readiness facts=%+v, want the deferral's query, requirement, time and basis", facts)
	}
}

type coordinatorReadinessDeferredError struct{ readyAt time.Time }

func (err coordinatorReadinessDeferredError) Error() string { return "readiness deferred" }

func (err coordinatorReadinessDeferredError) ReadinessReadyAt() time.Time { return err.readyAt }

func (err coordinatorReadinessDeferredError) ReadinessDeferral() *observability.ReadinessDeferralFacts {
	return &observability.ReadinessDeferralFacts{Requirement: "primary", PhysicalQuery: "physical-304",
		ReadyAtUnixMilli: err.readyAt.UnixMilli(), Basis: observability.ReadinessBasisSettleWait}
}

func TestSlotExecutionCoordinatorBindsAlwaysEffectiveTimeToRealSeries(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.unboundEffectiveTimeFacts = true

	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	facts := fixture.ports.lastEvaluation.Header.EffectiveTimeFacts
	if len(facts) != 1 {
		t.Fatalf("EffectiveTime facts=%d, want one fact for the selected series and Level", len(facts))
	}
	fact := facts[0]
	if fact.Consumer.Plan != planIdentity() || !fact.Consumer.HasLevel || fact.Consumer.LevelID != 5 ||
		fact.SeriesIdentity != execution.SeriesIdentityDigest(strings.Repeat("c", 64)) ||
		fact.Fact.Status() != strategy.EffectiveTimeActive {
		t.Fatalf("EffectiveTime fact=%+v, want ACTIVE fact bound to the real series and Level", fact)
	}
}

// A Slot whose own State output exceeds the per-Slot cap used to be refused
// whole: it completed UNAVAILABLE with a Plan-wide gap and nothing reached
// Events or State. The cap now bounds a window (decision-020 batch 8), so the
// same Slot is written in two windows - each one's events acknowledged
// before its State - and completes; only a series that alone exceeds a cap
// is still refused by name.
func TestSlotExecutionCoordinatorWritesASlotBeyondItsCapInWindows(t *testing.T) {
	fixture := newFixtureWithBudget(t, worker.ProvisionalBudget{
		MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 1, MaxEvents: 1, MaxGapMutations: 1, StoreMaxItems: 8192,
	})
	fixture.ports.reverseStateReceipts = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.ReasonCode == execution.ReasonCode(contract.ReasonExecutionBudgetExhausted) {
		t.Fatalf("Execute() result=%+v error=%v, want the Slot written in windows and completed", result, err)
	}
	if fixture.ports.eventCount != 2 || fixture.ports.stateApplyCalls != 2 || len(fixture.ports.eventBatches) != 2 {
		t.Fatalf("events=%d in %d batches, State writes=%d; want one window per series", fixture.ports.eventCount,
			len(fixture.ports.eventBatches), fixture.ports.stateApplyCalls)
	}
	var order []string
	for _, stage := range *fixture.trace {
		if stage == "event_ack" || stage == "state_apply" || stage == "progress_commit" {
			order = append(order, stage)
		}
	}
	if want := []string{"event_ack", "state_apply", "event_ack", "state_apply", "progress_commit"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("write order = %v, want %v", order, want)
	}
	for _, observation := range *fixture.observations {
		if observation.Stage == observability.StageResourceHard {
			t.Fatalf("a Slot cut into windows reported a capacity rejection: %+v", observation)
		}
	}
}

// A merge past the per-Slot cap while a window is being written is judged
// again once that window has landed: the window's counts are what took it
// past. Written between the merge's judgement and its look at what is in
// flight, the window had already given its counts back, and the merge was
// refused on counts no longer held - its Slot cut in windows completed
// EXECUTION_BUDGET_EXHAUSTED, the series after the first window replaced by a
// gap, twice under the gate's load (11-28). So with the Slot's first window
// held in flight until the second series' merge is refused, and let be
// written before the merge decides: the merge is judged again, and the Slot
// is written in its two windows and completes, as when the window lands late
// (TestSlotExecutionCoordinatorWritesASlotBeyondItsCapInWindows).
func TestAMergeRefusedOnAWindowWrittenBeforeItLooksIsJudgedAgain(t *testing.T) {
	fixture := newFixtureWithBudget(t, worker.ProvisionalBudget{
		MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 1, MaxEvents: 1, MaxGapMutations: 1, StoreMaxItems: 8192,
	})
	fixture.ports.reverseStateReceipts = true
	fixture.ports.firstEventWriteHeld = make(chan struct{})
	var refused, refusedInFlight atomic.Int32
	letWrite := sync.OnceFunc(func() { close(fixture.ports.firstEventWriteHeld) })
	// Let go regardless at the test's deadline: a Slot that never refuses
	// the merge is a failure of the count below, not a hang.
	ended := make(chan struct{})
	go func() {
		select {
		case <-testwait.Expired(t):
		case <-ended:
		}
		letWrite()
	}()
	t.Cleanup(func() { close(ended) })
	worker.SetCapRefusedForTest(t, func(inFlight func() bool) {
		refused.Add(1)
		if !inFlight() {
			return
		}
		refusedInFlight.Add(1)
		letWrite()
		// On the merging stream: waited for here, by a loop on the test's
		// deadline, not by testwait.Until, which fails t off its goroutine.
		deadline := testwait.Deadline(t)
		for inFlight() {
			if time.Now().After(deadline) {
				t.Errorf("the first window was not written by the test's deadline once let")
				return
			}
			runtime.Gosched()
		}
	})
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if refusedInFlight.Load() != 1 {
		t.Fatalf("merges refused %d times, %d with a window in flight; want the second series' refused once, its first window in flight",
			refused.Load(), refusedInFlight.Load())
	}
	if err != nil || !result.Completed || result.ReasonCode == execution.ReasonCode(contract.ReasonExecutionBudgetExhausted) {
		t.Fatalf("Execute() result=%+v error=%v, want the merge judged again and the Slot written in windows and completed", result, err)
	}
	if fixture.ports.eventCount != 2 || fixture.ports.stateApplyCalls != 2 || len(fixture.ports.eventBatches) != 2 {
		t.Fatalf("events=%d in %d batches, State writes=%d; want one window per series", fixture.ports.eventCount,
			len(fixture.ports.eventBatches), fixture.ports.stateApplyCalls)
	}
}

// The series budget refuses a Slot with more series than it allows, the pool's
// pause (RESOURCE_HARD_STOP); retained bytes refuse a Slot whose own series
// take it past its Query Group's share - a 1 MiB pool's share is 768 KiB and
// the series is 900 KiB - by the share's word, QG_BUDGET_SHARE_EXCEEDED. The
// pool refusing a Slot within its share is the internal
// TestEveryHolderOfASlotIsJudgedAgainstItsShareThenThePool.
func TestSlotExecutionCoordinatorBudgetsRetainedSeriesAndBytes(t *testing.T) {
	tests := []struct {
		name        string
		budget      worker.ProvisionalBudget
		seriesBytes []uint64
		wantBudget  observability.CapacityBudget
		wantReason  string
	}{
		{name: "series", budget: worker.ProvisionalBudget{
			MaxSeries: 1, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10,
		}, wantBudget: observability.CapacityBudgetSeries, wantReason: contract.ReasonResourceHardStop},
		{name: "retained bytes", budget: worker.ProvisionalBudget{
			MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10,
		}, seriesBytes: []uint64{900 << 10}, wantBudget: observability.CapacityBudgetRetainedBytes,
			wantReason: contract.ReasonQGBudgetShareExceeded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixtureWithBudget(t, test.budget)
			fixture.ports.reverseStateReceipts = true
			fixture.ports.querySeriesBytes = test.seriesBytes
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err == nil || result.Completed {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 || !isZeroProgressCommit(fixture.ports.lastProgress) {
				t.Fatal("series/byte budget rejection reached side effects")
			}
			assertCapacityRejectionReason(t, fixture.observations, test.wantBudget, test.wantReason)
		})
	}
}

func TestSlotExecutionCoordinatorRejectsCumulativeUQPayloadBeforeSideEffectsAndReleasesReservation(t *testing.T) {
	// Two MiB, so one 900 KiB batch fits the share (three quarters of the
	// pool, 1.5 MiB) and the second one's cumulative total does not.
	fixture := newFixtureWithBudget(t, worker.ProvisionalBudget{
		MaxSeries: 100, MaxRetainedBytes: 2 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10,
	})
	fixture.ports.reverseStateReceipts = true
	fixture.ports.querySeriesBytes = []uint64{900 << 10, 900 << 10}

	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err == nil || result.Completed {
		t.Fatalf("Execute() result=%+v error=%v, want cumulative retained-byte rejection", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 || !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatal("retained-byte rejection reached Event, State or Progress")
	}
	// The share, not the pool. One Query Group may hold three quarters of the
	// retained-byte budget, so a single object's cumulative payload crosses its share
	// before it can reach the pool - the pool's own retained-byte refusal needs
	// two Query Groups running at once. The property this case is about is
	// unchanged: a rejected cumulative payload reaches no side effect and
	// releases what it had taken.
	assertCapacityRejectionReason(t, fixture.observations,
		observability.CapacityBudgetRetainedBytes, contract.ReasonQGBudgetShareExceeded)

	var rejection *observability.CapacityRejectionFacts
	for _, observation := range *fixture.observations {
		if observation.CapacityBudget == observability.CapacityBudgetRetainedBytes {
			rejection = observation.CapacityRejection
		}
	}
	// A share rejection is about this object alone, so it carries its own total
	// and the share it crossed, and no shared usage: nothing another Query
	// Group did is part of why this one was refused, and reporting a pool
	// figure here would point the reader at a neighbour that is not involved.
	// Limit is three quarters of the 2 MiB budget. The reservation that
	// crosses it is the second series itself, as it streams in
	// (ConsumeSeries), so the refusal names the input phase.
	if rejection == nil || rejection.Phase != "normal_input" || rejection.OwnUsed == nil ||
		*rejection.OwnUsed < 900<<10 || rejection.SharedUsed != 0 || rejection.Limit != 3<<19 {
		t.Fatalf("missing exact failed-reservation facts: %+v", rejection)
	}
	usedAtRejection := *rejection.OwnUsed

	// A complete single-series execution fitting the same budget proves the
	// failed attempt released its accepted first-batch reservation.
	fixture.ports.reverseStateReceipts = false
	fixture.ports.querySeriesBytes = []uint64{600 << 10}
	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() after rejection result=%+v error=%v", result, err)
	}
	if *rejection.OwnUsed != usedAtRejection {
		t.Fatal("rejection snapshot changed after healthy execution completed")
	}
}

func TestSlotExecutionCoordinatorReleasesProcessReservationAfterQueryExit(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "failure", err: errors.New("query failed after series delivery")},
		{name: "cancellation", err: context.Canceled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixtureWithBudget(t, worker.ProvisionalBudget{
				MaxSeries: 1, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10,
			})
			fixture.ports.queryAfterSeriesError = test.err
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if test.err == nil {
				if err != nil || !result.Completed {
					t.Fatalf("first Execute() result=%+v error=%v, want success", result, err)
				}
			} else if !errors.Is(err, test.err) || result.Completed {
				t.Fatalf("first Execute() result=%+v error=%v, want %v", result, err, test.err)
			}

			fixture.ports.queryAfterSeriesError = nil
			result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err != nil || !result.Completed {
				t.Fatalf("Execute() after release result=%+v error=%v", result, err)
			}
		})
	}
}

func assertCapacityRejectionReason(
	t *testing.T, observations *[]observability.Observation, want observability.CapacityBudget, reason string,
) {
	t.Helper()
	for _, observation := range *observations {
		if observation.Stage == observability.StageResourceHard && observation.Result == observability.ResultPaused {
			if observation.CapacityBudget != want {
				t.Fatalf("capacity budget = %q, want %q", observation.CapacityBudget, want)
			}
			if observation.ReasonCode != observability.ReasonCode(reason) {
				t.Fatalf("capacity rejection reason = %q, want %q", observation.ReasonCode, reason)
			}
			return
		}
	}
	t.Fatalf("capacity rejection %q was not observed", want)
}

func TestSlotExecutionCoordinatorOrdersRequiredSideEffects(t *testing.T) {
	fixture := newFixture(t, true, "")
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
	assertTrace(t, fixture.trace, fullTrace)
	wantStages := []observability.Stage{
		observability.StageGapLoaded,
		// Right behind the load, because that is where the marker was read. A
		// round that goes on to fail later has still stood under the guard.
		observability.StageGapGuardProgress,
		observability.StageStatePreflight,
		observability.StageEvaluationCompleted,
		// Every Slot says how many of its Plans detect no-data, including this
		// one, which has none. That zero is the point: an outcome is only
		// reported by a Plan that reached a decision, so a Slot reporting
		// nothing here used to mean either "no such Plan" or "they were all
		// dropped before being judged", and nothing told the two apart.
		observability.StageNoDataDecided,
		observability.StageQueryCompleted,
		// A Plan's step admitted by its activation alone; the fence is
		// checked before the step's first write whose script does not run
		// it (014 ⑩ F1), the events below.
		observability.StagePlanActivationChecked,
		// One compare per mutation. The Plan's write-reuse counts are no
		// longer a compare of their own: they are reported with the series
		// classes at the attempt's census (frozen_state_renewed below).
		observability.StageMutationCompared,
		observability.StagePlanActivationChecked,
		observability.StageStateAdmission,
		observability.StageSideEffectAdmission,
		observability.StageEventACKed,
		observability.StageStateApplied,
		observability.StageGapGuardCommitted,
		// The Slot's series census, reported on every Slot that had anything
		// due rather than only when something was frozen. It writes nothing
		// and sits after the writes it is counting; a Slot that stopped
		// reporting it would be a Slot nobody could tell from one with an
		// empty candidate set.
		observability.StageFrozenStateRenewed,
		// The activation read before Progress reads no fence: the commit's
		// script runs it.
		observability.StagePlanActivationChecked,
		observability.StageProgressCommitted,
	}
	var gotStages []observability.Stage
	for _, observation := range slotObservations(fixture.observations) {
		gotStages = append(gotStages, observation.Stage)
	}
	if !reflect.DeepEqual(gotStages, wantStages) {
		t.Fatalf("observed stages=%v, want=%v", gotStages, wantStages)
	}
}

// A held guard says how far it has got every round it is read, not only on
// the rounds where the number moved. The state somebody is looking for is a
// count that is not moving -- a strategy at 0 of 5 for hours -- and that state
// is exactly the one a changed-only rule would report nothing about.
func TestSlotExecutionCoordinatorReportsGapScopeProgressEveryRound(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.gapScopes = []execution.GapScopeState{
		{
			Scope: execution.GapScope{}, Status: execution.GapStatusGapped,
			ReasonCode: execution.ReasonCode(contract.ReasonConfigDrift), RequiredFullSlots: 5,
		},
		{
			Scope: execution.GapScope{LevelID: 5, HasLevel: true}, Status: execution.GapStatusWarming,
			ReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming), RequiredFullSlots: 5, ObservedFullSlots: 3,
		},
	}
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
	// Both numbers of both scopes, read off the observations rather than off
	// the fixture: a reader needs k, N, which scope, and why it is held, and
	// an assertion that only counted the lines would pass on a report of
	// zeroes.
	var got []observability.GapProgressFacts
	for _, observation := range slotObservations(fixture.observations) {
		if observation.Stage != observability.StageGapGuardProgress {
			continue
		}
		if observation.GapProgress == nil {
			t.Fatalf("gap progress observation carried no facts: %+v", observation)
		}
		// Beside the gap load and the gap commit, which are both state. A
		// reader looking for what a guard is doing filters by component, so a
		// line under another one is a line they do not see; and an
		// unregistered component/stage pair normalises the stage to _other,
		// which takes the line out of the log budget's workflow path as well.
		if observation.Component != observability.ComponentState {
			t.Fatalf("gap progress component=%q, want=%q", observation.Component, observability.ComponentState)
		}
		if observation.Trace.StrategyID != planIdentity().StrategyID {
			t.Fatalf("gap progress strategy=%q, want=%q", observation.Trace.StrategyID, planIdentity().StrategyID)
		}
		got = append(got, *observation.GapProgress)
	}
	want := []observability.GapProgressFacts{
		{Scope: "plan", Status: string(execution.GapStatusGapped), Reason: contract.ReasonConfigDrift,
			Required: 5, Observed: 0, Progress: contract.GapScopeProgressNone},
		{Scope: "5", Status: string(execution.GapStatusWarming), Reason: contract.ReasonHistoryWarming,
			Required: 5, Observed: 3, Progress: contract.GapScopeProgressPartial},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gap progress facts=%+v, want=%+v", got, want)
	}
}

// Nothing is reported for a Plan whose marker is gone. That silence is the
// counterpart of the line above: a reader who saw a scope reported for every
// Plan could not tell a held guard from a released one.
func TestSlotExecutionCoordinatorReportsNoGapScopeProgressWithoutAMarker(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.gapMissing = true
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
	for _, observation := range slotObservations(fixture.observations) {
		if observation.Stage == observability.StageGapGuardProgress {
			t.Fatalf("cleared marker reported progress: %+v", observation.GapProgress)
		}
	}
}

func TestSlotExecutionCoordinatorRechecksActivationBeforeNormalProgress(t *testing.T) {
	fixture := newFixture(t, true, "")
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || fixture.ports.activationLoadCalls != 2 {
		t.Fatalf("Execute() result=%+v error=%v activation calls=%d", result, err, fixture.ports.activationLoadCalls)
	}
}

func TestSlotExecutionCoordinatorDoesNotCommitNormalProgressAfterActivationChange(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationChangeAt = 2
	fixture.ports.persistActivatedGaps = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, append(append([]string(nil), fullTrace[:12]...),
		"sequence", "activation_progress", "gap_load", "fence", "gap_before"))
	if !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("activation change committed Progress: %+v", fixture.ports.lastProgress)
	}
	if len(fixture.ports.gapMutations) != 2 {
		t.Fatalf("activation change gap mutations=%+v", fixture.ports.gapMutations)
	}
	mutation := fixture.ports.gapMutations[1]
	if mutation.Identity != (execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "activation-change"}) ||
		mutation.ApplyVersion.StateApplyEpoch != 2 || mutation.ScheduleRevision != "activation-change" ||
		len(mutation.Scopes) != 1 || mutation.Scopes[0].Scope != (execution.GapScope{}) ||
		mutation.Scopes[0].Kind != execution.GapStrengthen ||
		mutation.Scopes[0].ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) ||
		mutation.Scopes[0].RequiredFullSlots != 1 {
		t.Fatalf("activation change was not protected before retry: %+v", mutation)
	}
	wantScope := execution.SequencingScope{
		Slot:    frozenContract().Slot,
		GapKeys: []execution.PlanGapIdentity{{Plan: planIdentity(), StateGeneration: "activation-change"}},
	}
	if !reflect.DeepEqual(fixture.ports.lastSequenceScope, wantScope) {
		t.Fatalf("activation protection scope=%+v, want=%+v", fixture.ports.lastSequenceScope, wantScope)
	}

	firstEvents := fixture.ports.eventCount
	firstStateApplies := fixture.ports.stateApplyCalls
	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) ||
		fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
		t.Fatalf("second Execute() result=%+v error=%v Progress=%+v", result, err, fixture.ports.lastProgress)
	}
	if fixture.ports.eventCount != firstEvents || fixture.ports.stateApplyCalls != firstStateApplies {
		t.Fatalf("second execution replayed old side effects: events=%d want=%d state applies=%d want=%d",
			fixture.ports.eventCount, firstEvents, fixture.ports.stateApplyCalls, firstStateApplies)
	}
}

func TestSlotExecutionCoordinatorForceWarmingDriftProtectsThenConvergesAlreadyAppliedGuard(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationChangeAt = 1
	fixture.ports.activationForceWarming = true
	fixture.ports.persistActivatedGaps = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 {
		t.Fatalf("changed frozen Plan emitted old side effects: events=%d state applies=%d",
			fixture.ports.eventCount, fixture.ports.stateApplyCalls)
	}
	if !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("changed frozen Plan committed Progress before protection: %+v", fixture.ports.lastProgress)
	}
	if len(fixture.ports.gapMutations) != 1 {
		t.Fatalf("activation change gap mutations=%+v", fixture.ports.gapMutations)
	}
	mutation := fixture.ports.gapMutations[0]
	if mutation.Identity != (execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "activation-change"}) ||
		mutation.ApplyVersion.StateApplyEpoch != 2 ||
		mutation.Scopes[0].ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("activation change was not protected before retry: %+v", mutation)
	}

	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("second Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 {
		t.Fatalf("activation convergence emitted old side effects: events=%d state applies=%d",
			fixture.ports.eventCount, fixture.ports.stateApplyCalls)
	}
	if fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap ||
		fixture.ports.lastProgress.Completion.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("activation convergence Progress=%+v", fixture.ports.lastProgress)
	}
}

// The same Plan back in the activation under a frozen Slot - identity,
// generation and schedule revision as frozen, the epoch moved and warming
// restarted - is protected and converged exactly as a drift is, under
// PLAN_REACTIVATED throughout: the retry, the Guard's scope reason and the
// committed completion all carry the one word. A reader following the Slot
// sees a Plan that came back, not an edit to go and look for.
func TestSlotExecutionCoordinatorConvergesAReenteredPlanUnderPlanReactivated(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationChangeAt = 1
	fixture.ports.activationReentry = true
	fixture.ports.persistActivatedGaps = true
	fixture.ports.persistReentryGaps = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonPlanReactivated) {
		t.Fatalf("Execute() result=%+v error=%v, want a retrying %s", result, err, contract.ReasonPlanReactivated)
	}
	if len(fixture.ports.gapMutations) != 1 || fixture.ports.gapMutations[0].Scopes[0].ReasonCode != execution.ReasonCode(contract.ReasonPlanReactivated) {
		t.Fatalf("the Guard written for the re-entry = %+v, want its scope under %s", fixture.ports.gapMutations, contract.ReasonPlanReactivated)
	}
	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonPlanReactivated) ||
		fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap ||
		fixture.ports.lastProgress.Completion.ReasonCode != execution.ReasonCode(contract.ReasonPlanReactivated) {
		t.Fatalf("second Execute() result=%+v error=%v Progress=%+v, want the partial gap committed under %s",
			result, err, fixture.ports.lastProgress, contract.ReasonPlanReactivated)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 {
		t.Fatalf("a re-entry emitted old side effects: events=%d state applies=%d", fixture.ports.eventCount, fixture.ports.stateApplyCalls)
	}
}

func TestSlotExecutionCoordinatorSatisfiedForceWarmingDoesNotBlockNormalSideEffects(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationForceWarming = true

	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultSuccess {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.eventCount != 1 || fixture.ports.stateApplyCalls != 1 ||
		fixture.ports.lastProgress.Completion.Kind != execution.CompletionFull {
		t.Fatalf("satisfied ForceWarming side effects events=%d state=%d Progress=%+v",
			fixture.ports.eventCount, fixture.ports.stateApplyCalls, fixture.ports.lastProgress)
	}
}

func TestSlotExecutionCoordinatorConvergesCurrentActivationSelectionChange(t *testing.T) {
	t.Run("current_to_pending", func(t *testing.T) {
		fixture := newFixture(t, true, "")
		fixture.ports.activationChangeAt = 2
		fixture.ports.activationSelection = execution.ActivationPending
		fixture.ports.persistActivatedGaps = true

		result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
		if err != nil || result.Completed || result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
			t.Fatalf("first Execute() result=%+v error=%v", result, err)
		}
		firstEvents, firstStateApplies := fixture.ports.eventCount, fixture.ports.stateApplyCalls
		result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
		if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
			result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) ||
			fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
			t.Fatalf("second Execute() result=%+v error=%v Progress=%+v", result, err, fixture.ports.lastProgress)
		}
		if fixture.ports.eventCount != firstEvents || fixture.ports.stateApplyCalls != firstStateApplies {
			t.Fatalf("pending activation replayed old side effects: events=%d want=%d state applies=%d want=%d",
				fixture.ports.eventCount, firstEvents, fixture.ports.stateApplyCalls, firstStateApplies)
		}
	})

	t.Run("current_to_none", func(t *testing.T) {
		fixture := newFixture(t, true, "")
		fixture.ports.activationChangeAt = 2
		fixture.ports.activationSelection = execution.ActivationNone

		// The Plan left the activation under the Slot: the same partial gap
		// the drift produces, under the word for a Plan that is gone rather
		// than edited.
		result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
		if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
			result.ReasonCode != execution.ReasonCode(contract.ReasonPlanNotActive) ||
			fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
			t.Fatalf("Execute() result=%+v error=%v Progress=%+v", result, err, fixture.ports.lastProgress)
		}
		if len(fixture.ports.gapMutations) != 1 {
			t.Fatalf("NONE activation must not invent a selected Plan Guard: %+v", fixture.ports.gapMutations)
		}
	})
}

// A Slot frozen with a Plan the activation no longer names completes as a
// partial gap under PLAN_NOT_ACTIVE - the same shape the drift produces, the
// word for a Plan that is gone rather than edited - with no side effects and
// no invented Guard. It carried CONFIG_DRIFT until a strategy list that
// dropped entries for minutes every hour showed the two are read in opposite
// ways: drift sends a reader to the strategy, this sends them to the active
// set.
func TestSlotExecutionCoordinatorCompletesHistoricalPlanAsPlanNotActiveWhenActivationIsNone(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationChangeAt = 1
	fixture.ports.activationSelection = execution.ActivationNone

	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonPlanNotActive) ||
		fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
		t.Fatalf("Execute() result=%+v error=%v Progress=%+v", result, err, fixture.ports.lastProgress)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 || len(fixture.ports.gapMutations) != 0 {
		t.Fatalf("historical PLAN_NOT_ACTIVE emitted side effects or a new activation Guard: events=%d state=%d gaps=%+v",
			fixture.ports.eventCount, fixture.ports.stateApplyCalls, fixture.ports.gapMutations)
	}
}

func TestSlotExecutionCoordinatorReprotectsForceWarmingActivationChangedBetweenGuardAndProgress(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.activationChangeAt = 1
	fixture.ports.activationSecondChangeAt = 3
	fixture.ports.activationForceWarming = true
	fixture.ports.persistActivatedGaps = true

	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed {
		t.Fatalf("first Execute() result=%+v error=%v", result, err)
	}
	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("second Execute() result=%+v error=%v Progress=%+v", result, err, fixture.ports.lastProgress)
	}
	if _, found := fixture.ports.activatedGapMarkers[execution.PlanGapIdentity{
		Plan: planIdentity(), StateGeneration: "activation-change-2",
	}]; !found {
		t.Fatalf("activation changed after Guard was not protected: %+v", fixture.ports.activatedGapMarkers)
	}

	result, err = fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonConfigDrift) {
		t.Fatalf("third Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 ||
		fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
		t.Fatalf("unstable activation convergence side effects/events=%d state=%d Progress=%+v",
			fixture.ports.eventCount, fixture.ports.stateApplyCalls, fixture.ports.lastProgress)
	}
}

func TestSlotExecutionCoordinatorDoesNotCommitNormalProgressWhenActivationIsUnreadable(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("read_%d", failAt), func(t *testing.T) {
			fixture := newFixture(t, true, "")
			fixture.ports.activationErrorAt = failAt
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
				result.ReasonCode != execution.ReasonCode(contract.ReasonActivationReadFailed) {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			if !isZeroProgressCommit(fixture.ports.lastProgress) {
				t.Fatalf("unreadable activation committed Progress: %+v", fixture.ports.lastProgress)
			}
		})
	}
}

func TestSlotExecutionCoordinatorRequiresAdmissionBeforeNormalProgress(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.admissionRejectAt = 3
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err == nil || result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, fullTrace[:len(fullTrace)-1])
	if !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("Progress admission failure committed Progress: %+v", fixture.ports.lastProgress)
	}
}

// A PARTIAL PRIMARY no Level of the Plan can prove anything from - the
// fixture's own, its evidence of a version its Level is not registered for,
// as a polled query's is - is set aside as incomplete as it always was: no
// State read, no evaluation, the gap guard written, the trace the same.
func TestSlotExecutionCoordinatorPersistsDegradedGapBeforeEvents(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.degraded = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "sequence", "admission_initial", "fence", "gap_before", "activation_progress", "progress_commit",
	})
	if fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
		t.Fatalf("completion=%q, want=%q", fixture.ports.lastProgress.Completion.Kind, execution.CompletionPartialGap)
	}
	var queryObservation observability.Observation
	for _, observation := range *fixture.observations {
		if observation.Component == observability.ComponentAccess && observation.Stage == observability.StageQueryCompleted {
			queryObservation = observation
			break
		}
	}
	if queryObservation.Result != observability.ResultDegraded || queryObservation.ReasonCode != contract.ReasonQueryPartial {
		t.Fatalf("query observation result=%q reason=%q", queryObservation.Result, queryObservation.ReasonCode)
	}
}

// A PARTIAL PRIMARY whose evidence its Plan's Level is registered to prove
// an abnormal outcome from is evaluated (016 B3b): its State read, its series
// judged, its ABNORMAL and the proof it carries sent, with the gap guard for
// the PARTIAL written before the event, and the Slot completed with its
// partial gap.
func TestSlotExecutionCoordinatorEvaluatesAProvablePartialUnderItsGuard(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.degraded, fixture.ports.degradedProvable = true, true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	position := func(step string) int {
		for index, traced := range *fixture.trace {
			if traced == step {
				return index
			}
		}
		return -1
	}
	if fixture.ports.stateLoadCalls == 0 || position("evaluate") < 0 {
		t.Fatalf("trace %v: a provable PARTIAL series was not read and evaluated", *fixture.trace)
	}
	if fixture.ports.eventCount != 1 || position("gap_before") < 0 || position("event_ack") < 0 || position("gap_before") > position("event_ack") {
		t.Fatalf("events %d, trace %v: want the ABNORMAL sent after the guard for the PARTIAL", fixture.ports.eventCount, *fixture.trace)
	}
	if len(fixture.ports.gapMutations) == 0 || len(fixture.ports.gapMutations[0].Scopes) != 1 ||
		fixture.ports.gapMutations[0].Scopes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("gap mutations %+v, want the guard held for QUERY_PARTIAL", fixture.ports.gapMutations)
	}
	if fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap {
		t.Fatalf("completion=%q, want=%q", fixture.ports.lastProgress.Completion.Kind, execution.CompletionPartialGap)
	}
}

// A provable PARTIAL PRIMARY under a Plan marker already open for another
// reason is set aside as incomplete: its proofs would need the guard held for
// the PARTIAL, which the stronger reason folds away, and the evaluation would
// refuse it.
func TestSlotExecutionCoordinatorSetsAsideAProvablePartialUnderAGuardHeldForAnotherReason(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.degraded, fixture.ports.degradedProvable = true, true
	identity := execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "state-v1"}
	fixture.ports.activatedGapMarkers = map[execution.PlanGapIdentity]execution.GapGuardSnapshot{identity: {
		Identity: identity, Status: execution.GapFound, MarkerRevision: 1, LastScheduleRevision: "plan-schedule-v1",
		PersistedMutationDigest: "previous-gap", PersistedApplyVersion: execution.ApplyVersion{
			StateApplyEpoch: 1, EvaluationTime: frozenContract().Slot.EvaluationTime - 60, SlotDigest: "previous-slot"},
		Scopes: []execution.GapScopeState{{Status: execution.GapStatusGapped,
			ReasonCode: execution.ReasonCode(contract.ReasonQueryTimeout), RequiredFullSlots: 1}},
	}}
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.stateLoadCalls != 0 || fixture.ports.eventCount != 0 {
		t.Fatalf("state loads %d, events %d: a PARTIAL under a guard held for another reason was evaluated",
			fixture.ports.stateLoadCalls, fixture.ports.eventCount)
	}
}

// wholeAnswersOnlyPlan is the fixture's Plan of a strategy that is judged on
// whole answers only.
func wholeAnswersOnlyPlan(t *testing.T) *strategy.CompiledPlan {
	t.Helper()
	return compiledPlanWithTargetShapedForTest(t, "7", nil, func(plan *contract.EvaluationPlanV2) { plan.WholeAnswersOnly = true })
}

// A Plan judged on whole answers only takes nothing of an answer in part, the
// series streamed before the completion said so included: no State read, no
// event, its gap marked for the rounds after it.
func TestSlotExecutionCoordinatorDiscardsProvisionalEffectsForPartialData(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.completionCompleteness = execution.CompletenessPartial
	fixture.ports.shapeHeader = func(header *execution.InternalExecutionHeader) {
		header.DuePlans = append([]execution.DuePlan(nil), header.DuePlans...)
		header.DuePlans[0].CompiledPlan = wholeAnswersOnlyPlan(t)
	}
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.stateLoadCalls != 0 {
		t.Fatal("authoritative PARTIAL PRIMARY loaded State before it could produce a trustworthy detection input")
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateAdmissionCalls != 0 || fixture.ports.stateApplyCalls != 0 {
		t.Fatalf("PARTIAL DATA leaked provisional effects: events=%d state_admit=%d state_apply=%d",
			fixture.ports.eventCount, fixture.ports.stateAdmissionCalls, fixture.ports.stateApplyCalls)
	}
	if len(fixture.ports.gapMutations) != 1 || len(fixture.ports.gapMutations[0].Scopes) != 1 ||
		fixture.ports.gapMutations[0].Scopes[0].ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("gap mutations=%+v", fixture.ports.gapMutations)
	}
	if fixture.ports.lastProgress.Completion.Kind != execution.CompletionPartialGap ||
		fixture.ports.lastProgress.Completion.Primary == nil ||
		fixture.ports.lastProgress.Completion.Primary.Completeness != execution.CompletenessPartial {
		t.Fatalf("Progress=%+v", fixture.ports.lastProgress)
	}
	// The completion line's lost-round facts key on this, not on the cause.
	if !result.PhysicalQueryLoss {
		t.Fatal("a PARTIAL physical query did not mark the Slot's physical loss")
	}
	whole := newFixture(t, true, "")
	if result, err := whole.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err != nil ||
		result.PhysicalQueryLoss {
		t.Fatalf("whole round: result=%+v error=%v, want no physical loss", result, err)
	}
}

// Every other Plan is judged on the series that came, though each was streamed
// as whole and the completion said only after them that some are missing: the
// evaluation is handed them as answered in part, its event is sent and its
// State written, and no gap is marked. The round is completed as one answered
// in part all the same.
func TestSlotExecutionCoordinatorJudgesWhatCameOfAnAnswerInPart(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.gapMissing = true
	fixture.ports.completionCompleteness = execution.CompletenessPartial
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || !result.PhysicalQueryLoss {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.stateLoadCalls == 0 || fixture.ports.eventCount != 1 || fixture.ports.stateApplyCalls == 0 {
		t.Fatalf("state loads %d, events %d, State writes %d; want the series that came judged",
			fixture.ports.stateLoadCalls, fixture.ports.eventCount, fixture.ports.stateApplyCalls)
	}
	if len(fixture.ports.gapMutations) != 0 {
		t.Fatalf("gap mutations=%+v, want none", fixture.ports.gapMutations)
	}
	completion := fixture.ports.lastProgress.Completion
	if completion.Kind != execution.CompletionPartialGap || completion.Primary == nil ||
		completion.Primary.Completeness != execution.CompletenessPartial {
		t.Fatalf("Progress=%+v", fixture.ports.lastProgress)
	}
}

// An attempt that finds every series that came applied by the one before it,
// whose commit failed, commits the round as answered in part: it judged nothing
// itself, and the round is of a part all the same.
func TestARoundAnsweredInPartIsCommittedByTheAttemptThatFindsItApplied(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.completionCompleteness, fixture.ports.alreadyApplied = execution.CompletenessPartial, true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationReplay))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if fixture.ports.eventCount != 0 || fixture.ports.stateApplyCalls != 0 {
		t.Fatalf("events %d, State writes %d; want what was applied left as it is", fixture.ports.eventCount, fixture.ports.stateApplyCalls)
	}
	completion := fixture.ports.lastProgress.Completion
	if completion.Kind != execution.CompletionPartialGap || completion.Result != observability.ResultDegraded ||
		completion.ReasonCode != execution.ReasonAnsweredInPart || completion.Primary == nil ||
		completion.Primary.Completeness != execution.CompletenessPartial {
		t.Fatalf("completion=%+v, want the round DEGRADED for QUERY_PARTIAL", completion)
	}
}

func TestSlotExecutionCoordinatorShortCircuitsAlreadyAppliedState(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.alreadyApplied = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationReplay))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "sequence", "admission_initial", "activation_progress", "progress_commit",
	})
	var reused int
	for _, observed := range *fixture.observations {
		if observed.Stage == observability.StageMutationCompared {
			normalized := observability.NormalizeObservation(observed)
			if normalized.ReasonCode == observability.ReasonStateAlreadyAppliedBeforeEvaluation {
				reused++
			}
		}
	}
	if reused != 1 {
		t.Fatalf("pre-evaluation reuse observations = %d, want 1", reused)
	}
}

func TestSlotExecutionCoordinatorRejectsInvalidRequestAndProviderDrift(t *testing.T) {
	fixture := newFixture(t, true, "")
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.Operation("unknown"))); err == nil {
		t.Fatal("unknown operation must fail")
	}
	assertTrace(t, fixture.trace, []string{})

	drift := newFixture(t, true, "")
	drift.ports.contractDrift = true
	if _, err := drift.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err == nil {
		t.Fatal("provider contract drift must fail")
	}
	assertTrace(t, drift.trace, []string{"query"})

	slotDrift := slotRequest(execution.OperationNormal)
	slotDrift.ExpectedNextSlot++
	if _, err := fixture.coordinator.Execute(context.Background(), slotDrift); err == nil {
		t.Fatal("expected-next-slot drift must fail before query")
	}
}

func TestSlotExecutionCoordinatorCarriesFrozenSlotIntoSequencing(t *testing.T) {
	fixture := newFixture(t, true, "")
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err != nil {
		t.Fatalf("Execute() error=%v", err)
	}
	if fixture.ports.lastSequenceScope.Slot != frozenContract().Slot {
		t.Fatalf("sequencing Slot=%+v, want=%+v", fixture.ports.lastSequenceScope.Slot, frozenContract().Slot)
	}
}

func TestSlotExecutionCoordinatorPreservesStateTerminalAsPlanCompletion(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.stateLoadStatus = execution.StateDeterministicInvalid
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial", "fence", "gap_before", "activation_progress", "progress_commit",
	})
	if fixture.ports.lastProgress.Completion.Kind != execution.CompletionTerminal {
		t.Fatalf("completion=%q", fixture.ports.lastProgress.Completion.Kind)
	}
	// Selected by stage rather than by position: an index into the
	// observation stream breaks on any unrelated line added anywhere before
	// it, and names nothing about what it is checking.
	var stateObservation observability.Observation
	for _, observed := range slotObservations(fixture.observations) {
		if observed.Stage == observability.StageStatePreflight {
			stateObservation = observed
			break
		}
	}
	if stateObservation.Result != observability.ResultTerminal || stateObservation.ReasonCode != contract.ReasonRecordInvalid ||
		stateObservation.Counts.Keys != 1 {
		t.Fatalf("state observation=%+v", stateObservation)
	}
}

// The preflight's own line carries how many bytes it read back, every round
// and on success: the one reading that says a Query Group's state has grown
// to tens of megabytes days before the read starts timing out. A line that
// only carried keys read 249 keys and 86 MB as a small object.
func TestThePreflightLineCarriesTheBytesItReadBack(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.stateLoadedBytes = 345_206
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	var stateObservation observability.Observation
	for _, observed := range slotObservations(fixture.observations) {
		if observed.Stage == observability.StageStatePreflight {
			stateObservation = observed
			break
		}
	}
	if stateObservation.Counts.Keys != 1 || stateObservation.Counts.StateBytes != 345_206 {
		t.Fatalf("preflight counts=%+v, want keys 1 and the 345206 bytes the store read back", stateObservation.Counts)
	}
}

// The preflight line says where its time went: the store's reads, or reading
// what they returned. The phase total could not tell a slow store from records
// that decode to fifty times their stored size.
func TestThePreflightLineSplitsItsTimeIntoFetchAndDecode(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.stateFetch, fixture.ports.stateDecode = 40*time.Millisecond, 1900*time.Millisecond
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	for _, observed := range slotObservations(fixture.observations) {
		if observed.Stage == observability.StageStatePreflight {
			if observed.Counts.StateFetchMillis != 40 || observed.Counts.StateDecodeMillis != 1900 {
				t.Fatalf("preflight counts=%+v, want fetch 40 ms and decode 1900 ms", observed.Counts)
			}
			return
		}
	}
	t.Fatal("no preflight observation")
}

func TestSlotExecutionCoordinatorIsolatesDeterministicStateAdmission(t *testing.T) {
	for _, rejectedLast := range []bool{false, true} {
		t.Run(fmt.Sprintf("rejected_last_%t", rejectedLast), func(t *testing.T) {
			fixture := newFixture(t, true, "")
			fixture.ports.reverseStateReceipts = true
			fixture.ports.stateAdmissionDeterministic = true
			fixture.ports.stateAdmissionDeterministicLast = rejectedLast

			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err != nil || !result.Completed || result.Result != observability.ResultTerminal ||
				result.ReasonCode != execution.ReasonCode(contract.ReasonRecordInvalid) {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			assertTrace(t, fixture.trace, []string{
				"query", "gap_load", "state_load", "evaluate", "evaluate", "sequence", "admission_initial",
				"admission_event", "state_admission", "fence", "event_ack", "state_apply", "gap_after",
				"activation_progress", "progress_commit",
			})
			if fixture.ports.eventCount != 1 || fixture.ports.lastProgress.Completion.Kind != execution.CompletionTerminal {
				t.Fatalf("events=%d completion=%+v", fixture.ports.eventCount, fixture.ports.lastProgress.Completion)
			}
			if fixture.ports.stateApplyCalls != 1 || len(fixture.ports.lastStateApply.Items) != 1 {
				t.Fatalf("state apply calls=%d request=%+v", fixture.ports.stateApplyCalls, fixture.ports.lastStateApply)
			}
			wantSeries := execution.SeriesIdentityDigest(strings.Repeat("d", 64))
			if rejectedLast {
				wantSeries = execution.SeriesIdentityDigest(strings.Repeat("c", 64))
			}
			if got := fixture.ports.lastStateApply.Items[0].Identity.SeriesIdentityDigest; got != wantSeries {
				t.Fatalf("applied series=%q, want healthy sibling %q", got, wantSeries)
			}
			if got := fixture.ports.lastEvents[0].RecordRef.DimensionIdentityDigest; got != string(wantSeries) {
				t.Fatalf("event series=%q, want healthy sibling %q", got, wantSeries)
			}
		})
	}
}

// A refused admission is refused under its Plan's strategy, with the rule and
// the store's sentence on the admission line. The object row files the
// refusal under the Plan, and the line named only the Query Group: the
// tracker had nothing to file it under. The sentence is sanitized like any
// error text on a line.
func TestAnAdmissionRefusalCarriesItsPlanItsRuleAndItsSentence(t *testing.T) {
	type seen struct {
		observation observability.Observation
		trace       observability.TraceFields
	}
	var admissions []seen
	observer := observability.ObserverFunc(func(ctx context.Context, observation observability.Observation) {
		if observation.Stage == observability.StageStateAdmission {
			admissions = append(admissions, seen{observability.NormalizeObservation(observation), observability.TraceFieldsFromContext(ctx)})
		}
	})
	fixture := newFixtureWithObserver(t, true, "", observer)
	fixture.ports.stateAdmissionDeterministic = true
	fixture.ports.stateAdmissionRule = "lifetime_past_ceiling"
	fixture.ports.stateAdmissionText = "required TTL 840h0m0s exceeds maximum 720h0m0s at http://store.example.test/key"
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed || result.Result != observability.ResultTerminal {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	if len(admissions) != 1 {
		t.Fatalf("%d admission lines, want one", len(admissions))
	}
	admission := admissions[0]
	if plan := planIdentity(); admission.trace.StrategyID != plan.StrategyID || admission.trace.BusinessID != plan.BusinessID {
		t.Fatalf("admission trace = %+v, want the Plan's strategy %s", admission.trace, plan.StrategyID)
	}
	chunk := admission.observation.StateApplyChunk
	if admission.observation.Result != observability.ResultTerminal || chunk == nil ||
		!reflect.DeepEqual(chunk.RefusalRules, []string{"lifetime_past_ceiling"}) {
		t.Fatalf("admission = %+v, want terminal under the store's rule", admission.observation)
	}
	if !strings.Contains(chunk.RefusalText, "required TTL 840h0m0s exceeds maximum 720h0m0s") || strings.Contains(chunk.RefusalText, "store.example.test") {
		t.Fatalf("refusal text = %q, want the store's sentence with its numbers and without the address", chunk.RefusalText)
	}
}

func TestSlotExecutionCoordinatorRejectsDeterministicStateApplyAsContractViolation(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.stateApplyDeterministic = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err == nil || result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial",
		"admission_event", "state_admission", "fence", "event_ack", "state_apply",
	})
	if !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("contract violation must not commit Progress: %+v", fixture.ports.lastProgress)
	}
}

func TestSlotExecutionCoordinatorObservesMixedStateApplyReceiptReasonIndependentOfOrder(t *testing.T) {
	for _, failureFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure_first_%t", failureFirst), func(t *testing.T) {
			fixture := newFixture(t, true, "")
			fixture.ports.reverseStateReceipts = true
			fixture.ports.stateApplyDeterministic = true
			fixture.ports.stateApplyDeterministicLast = failureFirst
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err == nil || result.Completed {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			var found bool
			for _, observation := range *fixture.observations {
				if observation.Stage == observability.StageStateApplied {
					found = true
					if observation.Result != observability.ResultTerminal ||
						observation.ReasonCode != execution.ReasonCode(contract.ReasonRecordInvalid) {
						t.Fatalf("mixed receipt observation=%+v", observation)
					}
				}
			}
			if !found {
				t.Fatalf("missing %s observation", observability.StageStateApplied)
			}
		})
	}
}

func TestSlotExecutionCoordinatorObservesGapUnavailableWithoutCallingItSuccess(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.gapLoadStatus = execution.GapUnavailable
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial"})
	gapObservation := slotObservations(fixture.observations)[0]
	if gapObservation.Result != observability.ResultDegraded || gapObservation.ReasonCode != contract.ReasonRedisUnavailable ||
		gapObservation.Counts.Keys != 1 {
		t.Fatalf("gap observation=%+v", gapObservation)
	}
}

func TestSlotExecutionCoordinatorDoesNotCommitProgressForUnavailableState(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.stateLoadStatus = execution.StateRetryableIO
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial"})
	if !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("retry-pending Slot must not commit Progress: %+v", fixture.ports.lastProgress)
	}
}

func TestSlotExecutionCoordinatorCompletesSiblingSeriesButKeepsSlotRetryPending(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.reverseStateReceipts = true
	fixture.ports.stateRetryableFirstOnly = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "evaluate", "evaluate", "sequence", "admission_initial",
		"admission_event", "state_admission", "fence", "event_ack", "state_apply", "gap_after",
	})
	if fixture.ports.eventCount != 1 || !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("sibling evidence events=%d progress=%+v", fixture.ports.eventCount, fixture.ports.lastProgress)
	}
}

func TestSlotExecutionCoordinatorRejectsTriggerEventDrift(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*recordingPorts)
	}{
		{name: "series", mutate: func(ports *recordingPorts) { ports.eventSeriesDrift = true }},
		{name: "evaluation time", mutate: func(ports *recordingPorts) { ports.eventTimeDrift = true }},
		{name: "record", mutate: func(ports *recordingPorts) { ports.eventRecordDrift = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, true, "")
			test.mutate(fixture.ports)
			if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err == nil {
				t.Fatal("TriggerEvent drift must fail")
			}
			assertTrace(t, fixture.trace, []string{"query", "gap_load", "state_load", "evaluate"})
		})
	}
}

func TestSlotExecutionCoordinatorObserverPanicIsFailOpen(t *testing.T) {
	fixture := newFixtureWithObserver(t, true, "", observability.ObserverFunc(func(context.Context, observability.Observation) {
		panic("injected observer panic")
	}))
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial",
		"admission_event", "state_admission", "fence", "event_ack", "state_apply", "gap_after", "activation_progress", "progress_commit",
	})
}

func TestSlotExecutionCoordinatorRejectsMismatchedStoreReceipts(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*recordingPorts)
	}{
		{name: "gap identity", mutate: func(ports *recordingPorts) { ports.wrongGapIdentity = true }},
		{name: "state admission identity", mutate: func(ports *recordingPorts) { ports.wrongStateAdmissionIdentity = true }},
		{name: "state apply identity", mutate: func(ports *recordingPorts) { ports.wrongStateApplyIdentity = true }},
		{name: "progress conflict", mutate: func(ports *recordingPorts) { ports.progressConflict = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, true, "")
			test.mutate(fixture.ports)
			if result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err == nil || result.Completed {
				t.Fatalf("Execute() result=%+v error=%v", result, err)
			}
			last := lastBesideTheCensus(*fixture.observations)
			if last.Result != observability.ResultFailed {
				t.Fatalf("last observation=%+v, want failed", last)
			}
		})
	}
}

// lastBesideTheCensus is the last observation that is not the census: a
// failed attempt reports its census at the Slot's end, after the stage that
// failed has said so.
func lastBesideTheCensus(observations []observability.Observation) observability.Observation {
	for index := len(observations) - 1; index >= 0; index-- {
		if observations[index].Stage != observability.StageFrozenStateRenewed {
			return observations[index]
		}
	}
	return observability.Observation{}
}

func TestSlotExecutionCoordinatorAcceptsUnorderedStoreReceipts(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.reverseStateReceipts = true
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, []string{
		"query", "gap_load", "state_load", "evaluate", "evaluate", "sequence", "admission_initial",
		"admission_event", "state_admission", "fence", "event_ack", "state_apply", "gap_after", "activation_progress", "progress_commit",
	})
	if len(fixture.ports.lastSequenceScope.StateKeys) != 2 || len(fixture.ports.lastSequenceScope.GapKeys) != 1 {
		t.Fatalf("sequencing scope=%+v", fixture.ports.lastSequenceScope)
	}
}

func TestSlotExecutionCoordinatorFailsClosedBeforeLaterSideEffects(t *testing.T) {
	tests := []struct {
		stage string
		want  []string
	}{
		{stage: "query", want: []string{"query"}},
		{stage: "sequence", want: fullTrace[:5]},
		{stage: "state_load", want: fullTrace[:3]},
		{stage: "gap_load", want: fullTrace[:2]},
		{stage: "evaluate", want: fullTrace[:4]},
		{stage: "admission_initial", want: fullTrace[:6]},
		{stage: "admission_event", want: fullTrace[:7]},
		{stage: "state_admission", want: fullTrace[:8]},
		{stage: "fence", want: fullTrace[:9]},
		{stage: "state_apply", want: fullTrace[:11]},
		{stage: "gap_after", want: fullTrace[:12]},
		{stage: "activation_progress", want: fullTrace[:13]},
		{stage: "progress_commit", want: fullTrace[:14]},
	}
	for _, test := range tests {
		t.Run(test.stage, func(t *testing.T) {
			fixture := newFixture(t, true, test.stage)
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err == nil || result.Completed {
				t.Fatalf("failed result=%+v error=%v", result, err)
			}
			assertTrace(t, fixture.trace, test.want)
			if test.stage != "sequence" {
				last := lastBesideTheCensus(*fixture.observations)
				if last.Result != observability.ResultFailed || last.Operation != observability.OperationNormal {
					t.Fatalf("last observation=%+v", last)
				}
			}
		})
	}
}

func TestSlotExecutionCoordinatorKeepsEventACKUnknownRetryable(t *testing.T) {
	fixture := newFixture(t, true, "event_ack")
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonOutputACKUnknown) {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertTrace(t, fixture.trace, fullTrace[:10])
	// The ACK failure is the last thing that happened to this Plan, rather
	// than the last line of the Slot: the Slot still reports its series census
	// on the way out, which writes nothing. What the test is actually about --
	// that nothing after the failure advanced state or Progress -- is asserted
	// directly below.
	var acked *observability.Observation
	for index := range *fixture.observations {
		if observation := (*fixture.observations)[index]; observation.Stage == observability.StageEventACKed {
			acked = &(*fixture.observations)[index]
		}
	}
	if acked == nil || acked.Result != observability.ResultFailed ||
		acked.ReasonCode != execution.ReasonCode(contract.ReasonOutputACKUnknown) {
		t.Fatalf("event ACK observation=%+v", acked)
	}
	if fixture.ports.stateApplyCalls != 0 || !isZeroProgressCommit(fixture.ports.lastProgress) {
		t.Fatalf("unknown event ACK advanced state/progress: state=%d progress=%+v",
			fixture.ports.stateApplyCalls, fixture.ports.lastProgress)
	}
}

var fullTrace = []string{
	"query", "gap_load", "state_load", "evaluate", "sequence", "admission_initial",
	"admission_event", "state_admission", "fence", "event_ack", "state_apply", "gap_after", "activation_progress", "progress_commit",
}

type fixture struct {
	trace        *[]string
	observations *[]observability.Observation
	ports        *recordingPorts
	coordinator  *worker.SlotExecutionCoordinator
}

func newFixture(t *testing.T, ready bool, failStage string) fixture {
	t.Helper()
	observations := make([]observability.Observation, 0, len(fullTrace)+1)
	observer := observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
		observations = append(observations, observability.NormalizeObservation(observation))
	})
	return buildFixture(t, ready, failStage, observer, &observations)
}

func newFixtureWithObserver(t *testing.T, ready bool, failStage string, observer observability.Observer) fixture {
	t.Helper()
	observations := make([]observability.Observation, 0, len(fullTrace)+1)
	return buildFixture(t, ready, failStage, observer, &observations)
}

func newFixtureWithBudget(t *testing.T, budget worker.ProvisionalBudget) fixture {
	t.Helper()
	observations := make([]observability.Observation, 0, len(fullTrace)+1)
	observer := observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
		observations = append(observations, observability.NormalizeObservation(observation))
	})
	return buildFixtureWithBudget(t, true, "", observer, &observations, budget)
}

func buildFixture(
	t *testing.T,
	ready bool,
	failStage string,
	observer observability.Observer,
	observations *[]observability.Observation,
) fixture {
	return buildFixtureWithBudget(t, ready, failStage, observer, observations,
		worker.ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10})
}

func buildFixtureWithBudget(
	t *testing.T,
	ready bool,
	failStage string,
	observer observability.Observer,
	observations *[]observability.Observation,
	budget worker.ProvisionalBudget,
) fixture {
	t.Helper()
	trace := make([]string, 0, len(fullTrace))
	ports := &recordingPorts{trace: &trace, ready: ready, failStage: failStage}
	coordinator, err := worker.NewSlotExecutionCoordinator(worker.Ports{OpenAlerts: ports,
		Finalization: ports, Activation: ports,
		Query: ports, Sequencer: ports, Evaluator: ports, Admission: ports, GapGuard: ports, NoData: worker.SharedNoDataStore, Hosts: worker.SharedHostBusiness,
		Events: ports, State: ports, Progress: ports,
		Observer: observer, Now: ports.clock,
	}, budget)
	if err != nil {
		t.Fatalf("NewSlotExecutionCoordinator() error: %v", err)
	}
	return fixture{trace: &trace, observations: observations, ports: ports, coordinator: coordinator}
}

func (ports *recordingPorts) ResolveFinalization(
	_ context.Context,
	request execution.SlotExecutionRequest,
) (execution.QueryFreeFinalization, error) {
	if err := ports.fail("finalization"); err != nil {
		return execution.QueryFreeFinalization{}, err
	}
	// A Slot the Runner gave up for its share, as the production source
	// finalizes it (cmd/alarmd productionFrozenExecution).
	if request.ShareExceeded {
		return execution.QueryFreeFinalization{Contract: request.Contract, Mode: execution.FinalizationGapSkipped,
			ReasonCode: execution.ReasonCode(contract.ReasonGapSkipped), Targets: request.DuePlanTargets,
			Cause: execution.CauseResourceShareExceeded}, nil
	}
	mode := ports.finalizationMode
	if mode == "" {
		mode = execution.FinalizationQueryRequired
	}
	finalization := execution.QueryFreeFinalization{Contract: request.Contract, Mode: mode}
	// The two modes that ask for the attempt again carry their own words.
	switch mode {
	case execution.FinalizationSnapshotRetry:
		finalization.ReasonCode = execution.ReasonCode(contract.ReasonSnapshotRetryPending)
	case execution.FinalizationExactSetBlocked:
		finalization.ReasonCode = execution.ReasonBlockedExactSetUnavailable
	}
	if mode == execution.FinalizationGapSkipped || mode == execution.FinalizationSnapshotUnavailable {
		// A query-free finalization carries the due Plans it is finalizing:
		// that frozen set is the only thing the path has to work from.
		finalization.Targets = request.DuePlanTargets
		finalization.Cause = execution.CauseExpiredReplay
		finalization.ReasonCode = execution.ReasonCode(contract.ReasonGapSkipped)
		if mode == execution.FinalizationSnapshotUnavailable {
			finalization.ReasonCode = execution.ReasonCode(contract.ReasonSnapshotUnavailable)
		}
	}
	return finalization, nil
}

func (ports *recordingPorts) LoadActivations(
	_ context.Context,
	request execution.PlanActivationRequest,
) (execution.PlanActivationResult, error) {
	ports.activationLoadCalls++
	if ports.activationErrorAt == ports.activationLoadCalls {
		return execution.PlanActivationResult{}, errors.New("injected activation read")
	}
	facts := make([]execution.PlanActivationFact, len(request.Plans))
	for index, key := range request.Plans {
		plan := key.PlanIdentity
		facts[index] = execution.PlanActivationFact{
			Plan: plan, Selection: execution.ActivationCurrent,
			Selected: execution.ActivatedPlan{
				Identity: plan, StateGeneration: "state-v1", StateApplyEpoch: 1,
				ScheduleRevision: "plan-schedule-v1", RequiredFullSlots: 1,
				ForceWarming: ports.activationForceWarming,
			},
		}
		if ports.activationChangeAt != 0 && ports.activationLoadCalls >= ports.activationChangeAt {
			selection := ports.activationSelection
			if selection == "" {
				selection = execution.ActivationCurrent
			}
			facts[index] = execution.PlanActivationFact{
				Plan: plan, Selection: selection,
				Selected: execution.ActivatedPlan{
					Identity: plan, StateGeneration: "activation-change", StateApplyEpoch: 2,
					ScheduleRevision: "activation-change", RequiredFullSlots: 1,
					ForceWarming: ports.activationForceWarming,
				},
			}
			if ports.activationReentry {
				// The same Plan back in the activation: generation and
				// schedule revision as frozen, only the epoch moved and the
				// warming restarted.
				facts[index].Selected = execution.ActivatedPlan{
					Identity: plan, StateGeneration: "state-v1", StateApplyEpoch: 2,
					ScheduleRevision: "plan-schedule-v1", RequiredFullSlots: 1, ForceWarming: true,
				}
			}
			if selection == execution.ActivationNone {
				facts[index].Selected = execution.ActivatedPlan{}
			}
		}
		if ports.activationSecondChangeAt != 0 && ports.activationLoadCalls >= ports.activationSecondChangeAt {
			facts[index] = execution.PlanActivationFact{
				Plan: plan, Selection: execution.ActivationCurrent,
				Selected: execution.ActivatedPlan{
					Identity: plan, StateGeneration: "activation-change-2", StateApplyEpoch: 3,
					ScheduleRevision: "activation-change-2", RequiredFullSlots: 1,
					ForceWarming: ports.activationForceWarming,
				},
			}
		}
	}
	if ports.activationLoadCalls >= 2 {
		ports.progressActivationChecked = true
	}
	return execution.PlanActivationResult{Contract: request.Contract, Facts: facts}, nil
}

type recordingPorts struct {
	// traceMu guards the trace, and callMu the evaluator and the State read:
	// a Slot evaluates a batch's series side by side and reads the next
	// batch's State beside them.
	traceMu, callMu sync.Mutex
	// openAlertsMu guards what the open alert copy was told.
	openAlertsMu sync.Mutex
	// sequencesNow is the Sequences running now, and sequencesMost the most
	// that ever ran at once: a Slot holds one at a time.
	sequencesNow, sequencesMost atomic.Int64
	// refuseGapStage refuses one of the Slot's two gap applies ("gap_before"
	// or "gap_after"), so a case can tell which of them a refusal came from;
	// refuseGapStatus is the status it answers with, CONFLICT when empty.
	refuseGapStage  string
	refuseGapStatus execution.GapGuardApplyStatus
	// storedVersion, with alreadyApplied, is the ApplyVersion the found
	// State was written at, under another statement's digest: a State some
	// other Slot wrote.
	storedVersion *execution.ApplyVersion
	// finalizationMode lets a test put the Slot on the query-free path, which
	// is where the evidence is read. Empty means the ordinary query path.
	finalizationMode execution.FinalizationMode
	evidence         *memoryEvidenceStore
	openAlerts       map[string]bool
	trackedPlans     []execution.TrackedPlan
	acknowledged     []contract.TriggerEventV1
	openAlertCalls   []string
	trace            *[]string
	ready            bool
	failStage        string
	// failErr, when set, is what the failing stage wraps, so a test can hand
	// the coordinator the store's own typed refusal rather than an anonymous
	// error.
	failErr error
	// eventRejection, when set with failStage event_ack, makes the event
	// write fail as the sink's own refusal rather than a retryable dependency.
	eventRejection *eventRejectionShape
	// eventFailureKind is the kind a failed write's dependency error says,
	// as the sink's errors do; empty says none.
	eventFailureKind string
	// eventAckPlain makes a failed event_ack a plain error: neither a
	// retryable dependency nor the sink's rejection.
	eventAckPlain bool
	// firstEventWriteHeld, when set, holds the first event write until it
	// is closed: the Slot's first window stays in flight until a case lets
	// it be written.
	firstEventWriteHeld chan struct{}
	// outputWrite, when set, is the count the fake sink reports for every
	// batch, the way the real sink counts what a batch became.
	outputWrite *observability.OutputWriteFacts
	beginErr    error
	// beginStatus, when set, is the status BeginSlot answers with.
	beginStatus    execution.ProgressCommitStatus
	lastBegin      execution.ProgressBeginRequest
	admissionCalls int
	// fenceChecks is the owner fence checks before unfenced writes.
	fenceChecks    int
	contractDrift  bool
	alreadyApplied bool
	// stateApplyAlreadyApplied makes every state write report that an earlier
	// attempt had already written it, which is what a retry of a Slot whose
	// first attempt got that far actually sees.
	stateApplyAlreadyApplied bool
	degraded                 bool
	// hostOverlays, when set, is every series batch's host overlays by Plan,
	// as access admits a host CMDB places by id with another address.
	hostOverlays map[execution.PlanIdentity]map[string]json.RawMessage
	// degradedProvable makes the degraded input's PARTIAL evidence the
	// version the fixture Plan's Level is registered for (016 B3b), so the
	// worker evaluates it. Otherwise it is a version no Level is registered
	// for - valid evidence no Level can prove anything from, as a polled
	// query's is - and the input is set aside as incomplete.
	degradedProvable            bool
	completionCompleteness      execution.Completeness
	wrongGapIdentity            bool
	wrongStateAdmissionIdentity bool
	wrongStateApplyIdentity     bool
	progressConflict            bool
	reverseStateReceipts        bool
	unboundEffectiveTimeFacts   bool
	// withheld, when set, makes the primary answer FULL and EMPTY with these
	// two counts: the series the query returned that every Plan refused,
	// and those it refused as outside the target.
	withheld *[2]uint64
	// shapeRequirements, when set, rewrites the round's requirements before
	// the header is begun: the observation-only words a requirement carries,
	// or a requirement added beside the primary.
	shapeRequirements func([]execution.DataRequirement) []execution.DataRequirement
	// shapeHeader, when set, shapes the header the stub query begins with.
	shapeHeader func(*execution.InternalExecutionHeader)
	// progressLoads counts the Progress reads made outside a commit;
	// groupProgress is the Progress a read of a group finds, MISSING for one
	// not listed.
	progressLoads   int
	progressLoadsOf map[execution.QueryGroupIdentity]int
	groupProgress   map[execution.QueryGroupIdentity]execution.ProgressLoadResult
	// now, when set, is the coordinator's clock.
	now func() time.Time
	// witness, with withheld, streams one series for every requirement other
	// than the primary - an unfiltered witness - each on its own physical
	// query, before the primary's empty completion.
	witness                         bool
	stateAdmissionDeterministic     bool
	stateApplyDeterministic         bool
	stateAdmissionDeterministicLast bool
	stateApplyDeterministicLast     bool
	stateAdmissionCalls             int
	stateApplyCalls                 int
	activationLoadCalls             int
	activationErrorAt               int
	activationChangeAt              int
	activationSecondChangeAt        int
	activationForceWarming          bool
	// activationReentry makes the activation change at activationChangeAt a
	// re-entry of the same Plan rather than an edit; persistReentryGaps lets
	// the Guard written for it - under the frozen generation, which the fake
	// otherwise answers statically - be found by the next load.
	activationReentry         bool
	persistReentryGaps        bool
	activationSelection       execution.ActivationSelection
	persistActivatedGaps      bool
	activatedGapMarkers       map[execution.PlanGapIdentity]execution.GapGuardSnapshot
	progressActivationChecked bool
	admissionRejectAt         int
	frozenRenewalRequests     []execution.FrozenStateRenewalRequest
	frozenRenewalOutcome      execution.FrozenRenewalOutcome
	frozenRenewalErr          error
	stateLoadStatus           execution.StateLoadStatus
	// stateLoadedBytes is what the fake store says a preflight read back.
	stateLoadedBytes int64
	// stateCacheDiverged is the State cache's first defect of its compact
	// form the fake store hands every preflight.
	stateCacheDiverged *execution.StateCacheMismatch
	// stateFetch and stateDecode are what the fake store adds to the
	// preflight timing its caller asked for.
	stateFetch, stateDecode time.Duration
	stateRetryableFirstOnly bool
	stateLoadCalls          int
	gapLoadStatus           execution.GapLoadStatus
	gapMissing              bool
	gapScopes               []execution.GapScopeState
	eventSeriesDrift        bool
	eventTimeDrift          bool
	eventRecordDrift        bool
	lastSequenceScope       execution.SequencingScope
	lastStateApply          execution.StateApplyRequest
	lastProgress            execution.ProgressCommitRequest
	lastEvents              []contract.TriggerEventV1
	lastEvaluation          execution.EvaluationRequest
	lastQuery               execution.QueryExecutionRequest
	eventCount              int
	gapMutations            []execution.PlanGapMutation
	executeOverride         func(context.Context, execution.QueryExecutionRequest, execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error)
	// queryTakes is how long the default query answer takes once it has
	// begun, so a Slot measured in whole milliseconds measures more than
	// zero; the in-memory answer is otherwise often done within one.
	queryTakes            time.Duration
	queryAfterSeriesError error
	querySeriesBytes      []uint64

	// stateAdmissionRule and stateAdmissionText go on the refused admission
	// item, as the store names its rule and says its sentence.
	stateAdmissionRule, stateAdmissionText string

	// extraSeries streams one more series per digest beside the fixture's
	// own, each with its bound EffectiveTime fact, so a Slot can hold more
	// series than one window takes.
	extraSeries []string
	// failEventAckAt and failStateApplyAt fail only that call of the event
	// write or of the State apply, counted from one: one window of a Slot
	// written window by window.
	failEventAckAt, failStateApplyAt int
	eventAckCalls                    int
	// stateApplyEntered, when set, hears each State apply as it begins,
	// which then waits for stateApplyReleased to close: a Slot held past its
	// admission and before its census, as one still running when its
	// process stops.
	stateApplyEntered  chan struct{}
	stateApplyReleased chan struct{}
	// eventBatches is the series of every event batch the sink took, and
	// appliedKeys every State key a write sent, in the order they came.
	eventBatches [][]string
	appliedKeys  []execution.StateKeyIdentity
}

func (ports *recordingPorts) Execute(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	ports.record("query")
	ports.lastQuery = request
	if ports.executeOverride != nil {
		return ports.executeOverride(ctx, request, consumer)
	}
	input := validInternalExecution()
	input.Contract = request.Contract
	if ports.shapeRequirements != nil {
		input.Requirements = ports.shapeRequirements(input.Requirements)
	}
	if ports.unboundEffectiveTimeFacts {
		for index := range input.EffectiveTimeFacts {
			input.EffectiveTimeFacts[index].SeriesIdentity = ""
		}
	}
	if ports.reverseStateReceipts {
		input.Inputs[0].Dataset = execution.NewDataset([]contract.CanonicalRecordV2{
			{
				RecordID: derivedTestRecordID(), SourceTime: 1_788_000_000, BusinessID: "2",
				DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
				Values:            map[string]json.RawMessage{"value": json.RawMessage(`50.1`)}, Dimensions: map[string]json.RawMessage{},
				ReceivedTime: 1_788_000_000,
			},
			{
				RecordID: strings.Repeat("f", 64), SourceTime: 1_788_000_000, BusinessID: "2",
				DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("d", 64)},
				Values:            map[string]json.RawMessage{"value": json.RawMessage(`49.9`)}, Dimensions: map[string]json.RawMessage{},
				ReceivedTime: 1_788_000_000,
			},
		})
		input.Inputs[0].View, _ = execution.NewDatasetView(input.Inputs[0].Dataset, []uint32{0, 1})
		second := execution.StatePreflightItem{
			Identity: execution.StateKeyIdentity{
				Plan: planIdentity(), StateGeneration: "state-v1",
				SeriesIdentityDigest: execution.SeriesIdentityDigest(strings.Repeat("d", 64)),
			},
			ApplyVersion: frozenApplyVersion(),
		}
		input.StatePreflight = append(input.StatePreflight, second)
		input.EffectiveTimeFacts = append(input.EffectiveTimeFacts, execution.BoundEffectiveTimeFact{
			Consumer:       execution.ConsumerRef{Plan: planIdentity(), LevelID: 5, HasLevel: true},
			SeriesIdentity: second.Identity.SeriesIdentityDigest, Fact: effectiveTimeFactForTest(input.DuePlans[0].CompiledPlan),
		})
	}
	if len(ports.extraSeries) > 0 {
		records := input.Inputs[0].Dataset.Records()
		for _, digest := range ports.extraSeries {
			// The record the fake evaluator anchors the series' outcome and
			// event to (Evaluate).
			recordID := derivedTestRecordID()
			if digest == strings.Repeat("d", 64) {
				recordID = strings.Repeat("f", 64)
			}
			records = append(records, contract.CanonicalRecordV2{
				RecordID: recordID, SourceTime: 1_788_000_000, BusinessID: "2",
				DimensionIdentity: contract.DimensionIdentityV2{Digest: digest},
				Values:            map[string]json.RawMessage{"value": json.RawMessage(`50.1`)}, Dimensions: map[string]json.RawMessage{},
				ReceivedTime: 1_788_000_000,
			})
			input.EffectiveTimeFacts = append(input.EffectiveTimeFacts, execution.BoundEffectiveTimeFact{
				Consumer:       execution.ConsumerRef{Plan: planIdentity(), LevelID: 5, HasLevel: true},
				SeriesIdentity: execution.SeriesIdentityDigest(digest), Fact: effectiveTimeFactForTest(input.DuePlans[0].CompiledPlan),
			})
		}
		indexes := make([]uint32, len(records))
		for index := range indexes {
			indexes[index] = uint32(index)
		}
		input.Inputs[0].Dataset = execution.NewDataset(records)
		input.Inputs[0].View, _ = execution.NewDatasetView(input.Inputs[0].Dataset, indexes)
	}
	if ports.contractDrift {
		input.Contract.QueryRevision = "query-v2"
	}
	if ports.degraded {
		input.Inputs[0].Completeness = execution.CompletenessPartial
		input.Inputs[0].Disposition = execution.AccessDegraded
		input.Inputs[0].ReasonCode = execution.ReasonCode(contract.ReasonQueryPartial)
		input.Inputs[0].PartialEvidence = &execution.PartialEvidence{
			Kind: execution.PartialEvidenceOmissionStable, Version: unregisteredEvidenceVersion, EvidenceDigest: strings.Repeat("d", 64),
			OmissionOnly: true, ReturnedRecordsStable: true,
		}
		if ports.degradedProvable {
			input.Inputs[0].PartialEvidence.Version = 1
		}
	}
	degradedEvidence := input.Inputs[0].PartialEvidence
	if ports.degraded {
		input.Inputs[0].Completeness = execution.CompletenessFull
		input.Inputs[0].Disposition = execution.AccessAvailable
		input.Inputs[0].ReasonCode = ""
		input.Inputs[0].PartialEvidence = nil
	}
	queryRevision := execution.QueryRevision(input.Requirements[0].LogicalQueryRef)
	header := execution.InternalExecutionHeader{
		ExecutionID: "execution-1", Contract: input.Contract, DuePlans: input.DuePlans,
		Requirements: input.Requirements, EffectiveTimeFacts: input.EffectiveTimeFacts,
		RequiredPhysicalQueries: []execution.PlannedPhysicalQueryRef{{
			Digest: "physical-query-1", QueryRevision: queryRevision,
		}}, DeadlineUnixMilli: 1_788_000_030_000,
	}
	if ports.witness {
		for _, requirement := range input.Requirements[1:] {
			header.RequiredPhysicalQueries = append(header.RequiredPhysicalQueries, execution.PlannedPhysicalQueryRef{
				Digest: execution.PhysicalQueryDigest("physical-" + string(requirement.RequirementID)), QueryRevision: execution.QueryRevision(requirement.LogicalQueryRef),
			})
		}
	}
	if ports.shapeHeader != nil {
		ports.shapeHeader(&header)
	}
	if err := consumer.Begin(ctx, header); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if ports.queryTakes > 0 {
		time.Sleep(ports.queryTakes) // fixed-wait: the stub query's duration, which the case sets
	}
	if err := ports.fail("query"); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if ports.withheld != nil {
		binding := input.Inputs[0]
		binding.Dataset = execution.NewDataset(nil)
		binding.View, _ = execution.NewDatasetView(binding.Dataset, []uint32{})
		binding.Completeness, binding.DataState, binding.Disposition = execution.CompletenessFull, execution.DataStateEmpty, execution.AccessAvailable
		completion := execution.QueryExecutionCompletion{AllRequiredCompleted: true, CompletionBindings: []execution.NamedInputBinding{binding},
			PhysicalQueries: []execution.PhysicalQueryCompletion{{
				Ref: "provider-result-1", PhysicalQuery: "physical-query-1", QueryRevision: queryRevision,
				Completeness: execution.CompletenessFull, DataState: execution.DataStateEmpty,
				Withheld: ports.withheld[0], WithheldOutsideTarget: ports.withheld[1],
			}}}
		if ports.witness {
			for _, requirement := range input.Requirements[1:] {
				physical := execution.PhysicalQueryDigest("physical-" + string(requirement.RequirementID))
				ref := execution.ProviderResultRef("provider-" + string(requirement.RequirementID))
				revision := execution.QueryRevision(requirement.LogicalQueryRef)
				dataset := input.Inputs[0].Dataset
				view, _ := execution.NewDatasetView(dataset, []uint32{0})
				witness := input.Inputs[0]
				witness.RequirementID, witness.DatasetName, witness.Role = requirement.RequirementID, requirement.DatasetName, requirement.Role
				witness.ProviderResult, witness.Provenance = ref, execution.InputProvenance{PhysicalQuery: physical, AttemptNo: 1}
				witness.Dataset, witness.View = dataset, view
				delivery := execution.SeriesDelivery{PhysicalQuery: physical, QueryRevision: revision, Series: 1, Records: 1, Digest: "delivery-" + string(requirement.RequirementID)}
				if err := consumer.ConsumeSeries(ctx, execution.SeriesExecutionBatch{
					PhysicalQuery: physical, QueryRevision: revision, CompletionRef: ref, Dataset: dataset,
					Inputs: []execution.NamedInputBinding{witness}, Delivery: delivery,
				}); err != nil {
					return execution.QueryExecutionCompletion{}, err
				}
				// The completion's share for the witness, as the production
				// source projects it (access completionBindings): never records,
				// EMPTY for a FULL query that delivered its series streamed.
				completed := witness
				completed.Dataset = execution.NewDataset(nil)
				completed.View, _ = execution.NewDatasetView(completed.Dataset, []uint32{})
				completed.DataState = execution.DataStateEmpty
				completion.CompletionBindings = append(completion.CompletionBindings, completed)
				completion.PhysicalQueries = append(completion.PhysicalQueries, execution.PhysicalQueryCompletion{
					Ref: ref, PhysicalQuery: physical, QueryRevision: revision,
					Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: delivery,
				})
			}
		}
		return completion, nil
	}
	if !ports.ready {
		binding := input.Inputs[0]
		binding.Dataset, binding.View = nil, nil
		binding.Completeness, binding.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
		binding.Disposition, binding.ReasonCode = execution.AccessUnavailable, execution.ReasonCode(contract.ReasonQueryUnavailable)
		return execution.QueryExecutionCompletion{AllRequiredCompleted: true, CompletionBindings: []execution.NamedInputBinding{binding},
			PhysicalQueries: []execution.PhysicalQueryCompletion{{
				Ref: "provider-result-1", PhysicalQuery: "physical-query-1", QueryRevision: queryRevision,
				Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown,
			}}}, nil
	}
	dataset := input.Inputs[0].Dataset
	var delivery execution.SeriesDelivery
	for index := 0; index < dataset.Len(); index++ {
		record, _ := dataset.Record(index)
		canonical := contract.CanonicalRecordV2{
			RecordID: record.RecordID(), SourceTime: record.SourceTime(), BusinessID: record.BusinessID(),
			DimensionIdentity: record.DimensionIdentity(), Values: record.Values(), Dimensions: record.Dimensions(),
			ReceivedTime: record.ReceivedTime(),
		}
		if index < len(ports.querySeriesBytes) {
			// The series holds that many bytes more in a dimension of its
			// own, outside its identity: its Dataset's retained size counts
			// it, and nothing reads it.
			dimensions := make(map[string]json.RawMessage, len(canonical.Dimensions)+1)
			for name, value := range canonical.Dimensions {
				dimensions[name] = value
			}
			dimensions["padding"] = json.RawMessage(`"` + strings.Repeat("p", int(ports.querySeriesBytes[index])) + `"`)
			canonical.Dimensions = dimensions
		}
		seriesDataset := execution.NewDataset([]contract.CanonicalRecordV2{canonical})
		view, _ := execution.NewDatasetView(seriesDataset, []uint32{0})
		binding := input.Inputs[0]
		binding.Dataset, binding.View = seriesDataset, view
		batchDelivery := execution.SeriesDelivery{
			PhysicalQuery: "physical-query-1", QueryRevision: queryRevision,
			Series: 1, Records: 1, Digest: fmt.Sprintf("delivery-%d", index+1),
		}
		accumulated, accumulateErr := execution.AccumulateSeriesDelivery(delivery, batchDelivery)
		if accumulateErr != nil {
			return execution.QueryExecutionCompletion{}, accumulateErr
		}
		delivery = accumulated
		if err := consumer.ConsumeSeries(ctx, execution.SeriesExecutionBatch{
			PhysicalQuery: "physical-query-1", QueryRevision: queryRevision,
			CompletionRef: "provider-result-1", Dataset: seriesDataset, Inputs: []execution.NamedInputBinding{binding},
			Delivery: batchDelivery, HostOverlays: ports.hostOverlays,
		}); err != nil {
			return execution.QueryExecutionCompletion{}, err
		}
	}
	if err := ports.fail("query_after_series"); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if ports.queryAfterSeriesError != nil {
		return execution.QueryExecutionCompletion{}, ports.queryAfterSeriesError
	}
	completeness := input.Inputs[0].Completeness
	if ports.degraded {
		completeness = execution.CompletenessPartial
	} else if ports.completionCompleteness != "" {
		completeness = ports.completionCompleteness
	}
	return execution.QueryExecutionCompletion{AllRequiredCompleted: true, PhysicalQueries: []execution.PhysicalQueryCompletion{{
		Ref: "provider-result-1", PhysicalQuery: "physical-query-1", QueryRevision: queryRevision,
		Completeness: completeness, DataState: input.Inputs[0].DataState, Delivery: delivery, PartialEvidence: degradedEvidence,
	}}}, nil
}

func (ports *recordingPorts) Sequence(
	ctx context.Context,
	scope execution.SequencingScope,
	run func(context.Context) error,
) error {
	ports.record("sequence")
	ports.lastSequenceScope = scope
	if err := ports.fail("sequence"); err != nil {
		return err
	}
	now := ports.sequencesNow.Add(1)
	defer ports.sequencesNow.Add(-1)
	for most := ports.sequencesMost.Load(); now > most && !ports.sequencesMost.CompareAndSwap(most, now); most = ports.sequencesMost.Load() {
	}
	return run(ctx)
}

func (ports *recordingPorts) Evaluate(_ context.Context, request execution.EvaluationRequest) (execution.EvaluationResult, error) {
	ports.callMu.Lock()
	defer ports.callMu.Unlock()
	ports.record("evaluate")
	ports.lastEvaluation = request
	seriesDigest := string(request.State.Items[0].Identity.SeriesIdentityDigest)
	recordID := derivedTestRecordID()
	if seriesDigest == strings.Repeat("d", 64) {
		recordID = strings.Repeat("f", 64)
	}
	mutation := stateMutationForTest(seriesDigest, recordID, execution.LevelFactAnomalous)
	mutation.ExpectedBlobRevision = request.State.Items[0].BlobRevision
	disposition := execution.PlanDecided
	reason := observability.ReasonNone
	result := observability.Result(observability.ResultSuccess)
	var guardBefore []execution.PlanGapMutation
	var guardAfter []execution.PlanGapMutation
	if ports.stateLoadStatus == execution.StateDeterministicInvalid || ports.gapLoadStatus == execution.GapTerminal {
		reason = execution.ReasonCode(contract.ReasonRecordInvalid)
		result = observability.ResultTerminal
		guardBefore = []execution.PlanGapMutation{mustPlanGapMutation(execution.PlanGapMutation{
			Identity:               execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "state-v1"},
			ExpectedMarkerRevision: request.Gaps.Items[0].MarkerRevision,
			ApplyVersion:           mutation.ApplyVersion, ScheduleRevision: "plan-schedule-v1",
			Scopes: []execution.GapScopeMutation{{Kind: execution.GapOpen, ReasonCode: reason, RequiredFullSlots: 1}},
		})}
		return execution.EvaluationResult{
			Contract: request.Header.Contract,
			Plans: []execution.PlanEvaluationResult{{
				Plan: planIdentity(), Disposition: execution.PlanTerminal, ReasonCode: reason,
				LevelOutcomes:     []execution.LevelOutcome{validLevelOutcome(execution.LevelOutcomeTerminal, reason, false)},
				GuardBeforeEvents: guardBefore,
			}},
			Result: result, ReasonCode: reason,
		}, ports.fail("evaluate")
	}
	var retryReason execution.ReasonCode
	gapUnavailable := false
	for _, state := range request.State.Items {
		if state.Status == execution.StateRetryableIO {
			retryReason = state.ReasonCode
			break
		}
	}
	if retryReason == "" {
		for _, gap := range request.Gaps.Items {
			if gap.Status == execution.GapUnavailable {
				retryReason = gap.ReasonCode
				gapUnavailable = true
				break
			}
		}
	}
	if retryReason != "" {
		outcomes := make([]execution.LevelOutcome, 0, len(request.State.Items))
		stateResults := make([]execution.StateEvaluation, 0, len(request.State.Items))
		for _, state := range request.State.Items {
			recordID := derivedTestRecordID()
			if state.Identity.SeriesIdentityDigest == execution.SeriesIdentityDigest(strings.Repeat("d", 64)) {
				recordID = strings.Repeat("f", 64)
			}
			if gapUnavailable || state.Status == execution.StateRetryableIO {
				outcomes = append(outcomes, execution.LevelOutcome{
					Plan: planIdentity(), LevelID: 5, SeriesIdentityDigest: state.Identity.SeriesIdentityDigest,
					Record:  execution.RecordAnchor{RecordID: recordID, SourceTime: 1_788_000_000},
					Outcome: execution.LevelOutcomeUnknown, ReasonCode: retryReason,
				})
				continue
			}
			mutation := stateMutationForTest(string(state.Identity.SeriesIdentityDigest), recordID, execution.LevelFactAnomalous)
			mutation.ExpectedBlobRevision = state.BlobRevision
			stateResults = append(stateResults, execution.StateEvaluation{
				Mutation: mutation, Events: []contract.TriggerEventV1{validTriggerEventFor(recordID, string(state.Identity.SeriesIdentityDigest))},
			})
			outcomes = append(outcomes, execution.LevelOutcome{
				Plan: planIdentity(), LevelID: 5, SeriesIdentityDigest: state.Identity.SeriesIdentityDigest,
				Record:  execution.RecordAnchor{RecordID: recordID, SourceTime: 1_788_000_000},
				Outcome: execution.LevelOutcomeAbnormal,
			})
		}
		return execution.EvaluationResult{
			Contract: request.Header.Contract,
			Plans: []execution.PlanEvaluationResult{{
				Plan: planIdentity(), Disposition: execution.PlanRetryPending, ReasonCode: retryReason,
				LevelOutcomes: outcomes, StateResults: stateResults,
			}},
			Result: observability.ResultRetrying, ReasonCode: retryReason,
		}, ports.fail("evaluate")
	}
	if ports.degraded {
		disposition = execution.PlanDecidedDegraded
		reason = execution.ReasonCode(contract.ReasonQueryPartial)
		result = observability.ResultDegraded
		mutation = partialStateMutationForTest()
		guardBefore = []execution.PlanGapMutation{mustPlanGapMutation(execution.PlanGapMutation{
			Identity:     execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "state-v1"},
			ApplyVersion: mutation.ApplyVersion, ScheduleRevision: "plan-schedule-v1",
			Scopes: []execution.GapScopeMutation{{Kind: execution.GapOpen, ReasonCode: reason, RequiredFullSlots: 1}},
		})}
	} else if !ports.gapMissing {
		// Only when the load found a marker. A Plan with no marker has nothing
		// to clear, and a GapClear naming marker revision 1 against a missing
		// one is refused before it reaches the store.
		guardAfter = []execution.PlanGapMutation{mustPlanGapMutation(execution.PlanGapMutation{
			Identity:               execution.PlanGapIdentity{Plan: planIdentity(), StateGeneration: "state-v1"},
			ExpectedMarkerRevision: 1, ApplyVersion: mutation.ApplyVersion, ScheduleRevision: "plan-schedule-v1",
			Scopes: []execution.GapScopeMutation{{Kind: execution.GapClear}},
		})}
	}
	if request.Inputs[0].Inputs[0].AnsweredInPart {
		// As the evaluator answers one: decided, and degraded for the part.
		disposition, reason, result = execution.PlanDecidedDegraded, execution.ReasonAnsweredInPart, observability.ResultDegraded
	}
	event := validTriggerEventFor(recordID, seriesDigest)
	if ports.eventSeriesDrift {
		event.RecordRef.DimensionIdentityDigest = strings.Repeat("d", 64)
	}
	if ports.eventTimeDrift {
		event.EvaluationTime++
	}
	if ports.eventRecordDrift {
		event.RecordRef.RecordID = strings.Repeat("a", 64)
	}
	stateResults := []execution.StateEvaluation{{Mutation: mutation, Events: []contract.TriggerEventV1{event}}}
	levelOutcome := validLevelOutcome(execution.LevelOutcomeAbnormal, observability.ReasonNone, ports.degraded)
	levelOutcome.SeriesIdentityDigest = execution.SeriesIdentityDigest(seriesDigest)
	levelOutcome.Record = execution.RecordAnchor{RecordID: recordID, SourceTime: 1_788_000_000}
	levelOutcomes := []execution.LevelOutcome{levelOutcome}
	return execution.EvaluationResult{
		Contract: request.Header.Contract,
		Plans: []execution.PlanEvaluationResult{{
			Plan: planIdentity(), Disposition: disposition, ReasonCode: reason,
			LevelOutcomes:     levelOutcomes,
			GuardBeforeEvents: guardBefore,
			StateResults:      stateResults,
			GuardAfterState:   guardAfter,
		}},
		Result: result, ReasonCode: reason,
	}, ports.fail("evaluate")
}

func (ports *recordingPorts) LoadRuntime(ctx context.Context, request execution.StatePreflightRequest) (execution.StatePreflightResult, error) {
	ports.callMu.Lock()
	defer ports.callMu.Unlock()
	ports.record("state_load")
	ports.stateLoadCalls++
	items := make([]execution.RuntimeStateView, len(request.Items))
	for index, item := range request.Items {
		items[index] = execution.RuntimeStateView{Identity: item.Identity, Status: execution.StateMissingWarming}
		if ports.stateLoadStatus == execution.StateRetryableIO || (ports.stateRetryableFirstOnly && ports.stateLoadCalls == 1 && index == 0) {
			items[index].Status = execution.StateRetryableIO
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRedisUnavailable)
		}
		if ports.stateLoadStatus == execution.StateDeterministicInvalid {
			items[index].Status = execution.StateDeterministicInvalid
			items[index].BlobRevision = 1
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRecordInvalid)
		}
		if ports.alreadyApplied {
			mutation := validStateMutation()
			refs, err := execution.DeriveRuntimeLevelContractRefs(compiledPlanForTest(nil))
			if err != nil {
				panic(err)
			}
			items[index].Status = execution.StateFoundReady
			items[index].BlobRevision = 1
			items[index].PersistedApplyVersion = mutation.ApplyVersion
			items[index].PersistedMutationDigest = mutation.MutationDigest
			items[index].Levels = []execution.RuntimeLevelStateView{{
				LevelID: 5, LevelStateCompatibility: refs[0].LevelStateCompatibility, HistoryCompleteness: execution.HistoryFull,
				WarmupRequirementRef: refs[0].WarmupRequirementRef,
			}}
			if ports.storedVersion != nil {
				items[index].PersistedApplyVersion = *ports.storedVersion
				items[index].PersistedMutationDigest = "another-slot-statement"
			}
		}
	}
	if timing := execution.PreflightTimingFrom(ctx); timing != nil {
		timing.Fetch += ports.stateFetch
		timing.Decode += ports.stateDecode
	}
	return execution.StatePreflightResult{Items: items, LoadedBytes: ports.stateLoadedBytes, CacheDiverged: ports.stateCacheDiverged},
		ports.fail("state_load")
}

func (ports *recordingPorts) LoadGapsInto(ctx context.Context, request execution.GapLoadRequest, accept func(execution.GapGuardSnapshot) error) error {
	result, err := ports.LoadGaps(ctx, request)
	if err != nil {
		return err
	}
	for _, item := range result.Items {
		if err := accept(item); err != nil {
			return err
		}
	}
	return nil
}

func (ports *recordingPorts) LoadGaps(_ context.Context, request execution.GapLoadRequest) (execution.GapLoadResult, error) {
	ports.record("gap_load")
	items := make([]execution.GapGuardSnapshot, len(request.Items))
	for index, item := range request.Items {
		if marker, found := ports.activatedGapMarkers[item.Identity]; found {
			items[index] = marker
			continue
		}
		items[index] = execution.GapGuardSnapshot{Identity: item.Identity, Status: execution.GapMissing}
		if ports.gapMissing {
			continue
		}
		if ports.gapLoadStatus == execution.GapUnavailable {
			items[index].Status = execution.GapUnavailable
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRedisUnavailable)
			continue
		}
		if ports.gapLoadStatus == execution.GapTerminal {
			items[index].Status = execution.GapTerminal
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRecordInvalid)
			continue
		}
		if !ports.degraded {
			items[index].Status = execution.GapFound
			items[index].MarkerRevision = 1
			items[index].LastScheduleRevision = "plan-schedule-v1"
			items[index].PersistedMutationDigest = "previous-gap"
			items[index].PersistedApplyVersion = execution.ApplyVersion{
				StateApplyEpoch: 1, EvaluationTime: frozenContract().Slot.EvaluationTime - 60, SlotDigest: "previous-slot",
			}
			items[index].Scopes = []execution.GapScopeState{{
				Status: execution.GapStatusWarming, ReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming), RequiredFullSlots: 1,
			}}
			if ports.gapScopes != nil {
				items[index].Scopes = append([]execution.GapScopeState(nil), ports.gapScopes...)
			}
		}
	}
	return execution.GapLoadResult{Items: items}, ports.fail("gap_load")
}

func (ports *recordingPorts) Check(context.Context, execution.SideEffectAdmissionRequest) (execution.SideEffectAdmissionResult, error) {
	ports.admissionCalls++
	stage := "admission_initial"
	if ports.admissionCalls > 1 {
		stage = "admission_event"
	}
	if ports.progressActivationChecked {
		stage = "admission_progress"
	}
	ports.record(stage)
	if ports.admissionRejectAt == ports.admissionCalls {
		return execution.SideEffectAdmissionResult{
			Admitted: false, ReasonCode: execution.ReasonCode(contract.ReasonConfigDrift),
		}, nil
	}
	return execution.SideEffectAdmissionResult{Admitted: true}, ports.fail(stage)
}

// CheckActivation is an admission without the fence (014 ⑩ F1): a Plan's
// step, named as Check names its admissions, and the admission before
// Progress, once the activation has been read again for it.
func (ports *recordingPorts) CheckActivation(context.Context, execution.SideEffectAdmissionRequest) (execution.SideEffectAdmissionResult, error) {
	ports.admissionCalls++
	stage := "admission_initial"
	if ports.admissionCalls > 1 {
		stage = "admission_event"
	}
	if ports.progressActivationChecked {
		stage = "activation_progress"
	}
	ports.record(stage)
	if ports.admissionRejectAt == ports.admissionCalls {
		return execution.SideEffectAdmissionResult{
			Admitted: false, ReasonCode: execution.ReasonCode(contract.ReasonConfigDrift),
		}, nil
	}
	return execution.SideEffectAdmissionResult{Admitted: true}, ports.fail(stage)
}

// CheckOwnerFence is the fence checked before a write whose script does not
// run it (014 ⑩ F1).
func (ports *recordingPorts) CheckOwnerFence(context.Context, execution.FrozenExecutionContractRef, execution.OwnerFence) error {
	ports.fenceChecks++
	ports.record("fence")
	return ports.fail("fence")
}

func (ports *recordingPorts) ApplyGap(_ context.Context, request execution.GapGuardApplyRequest) (execution.GapGuardApplyResult, error) {
	stage := "gap_before"
	if len(request.Items) > 0 && len(request.Items[0].Scopes) > 0 && request.Items[0].Scopes[0].Kind == execution.GapClear {
		stage = "gap_after"
	}
	ports.record(stage)
	ports.gapMutations = append(ports.gapMutations, request.Items...)
	items := make([]execution.GapGuardApplyItemResult, len(request.Items))
	for index, item := range request.Items {
		items[index] = execution.GapGuardApplyItemResult{Identity: item.Identity, Status: execution.GapGuardApplied}
		if ports.refuseGapStage != "" && ports.refuseGapStage == stage {
			items[index].Status = execution.GapGuardConflict
			if ports.refuseGapStatus != "" {
				items[index].Status = ports.refuseGapStatus
			}
		}
		if ports.persistActivatedGaps && (item.Identity.StateGeneration != "state-v1" || ports.persistReentryGaps) {
			if ports.activatedGapMarkers == nil {
				ports.activatedGapMarkers = make(map[execution.PlanGapIdentity]execution.GapGuardSnapshot)
			}
			if marker, found := ports.activatedGapMarkers[item.Identity]; found &&
				marker.PersistedApplyVersion == item.ApplyVersion && marker.PersistedMutationDigest == item.MutationDigest {
				items[index].Status = execution.GapGuardAlreadyApplied
			} else {
				scopes := make([]execution.GapScopeState, len(item.Scopes))
				for scopeIndex, scope := range item.Scopes {
					scopes[scopeIndex] = execution.GapScopeState{
						Scope: scope.Scope, Status: execution.GapStatusGapped, ReasonCode: scope.ReasonCode,
						RequiredFullSlots: scope.RequiredFullSlots,
					}
				}
				ports.activatedGapMarkers[item.Identity] = execution.GapGuardSnapshot{
					Identity: item.Identity, MarkerRevision: 1, Status: execution.GapFound,
					PersistedApplyVersion: item.ApplyVersion, PersistedMutationDigest: item.MutationDigest,
					LastScheduleRevision: item.ScheduleRevision, Scopes: scopes,
				}
			}
		}
		if ports.wrongGapIdentity {
			items[index].Identity.Plan.StrategyID = "another"
		}
	}
	return execution.GapGuardApplyResult{Items: items}, ports.fail(stage)
}

// The recording ports double as the open alert copy: membership from a
// fixed set, and every call kept on its own list, so a test can see what
// the worker told the copy and after which store call. They stay out of
// the side-effect trace: that trace pins the order of the stores, and the
// copy is told about a store call, it is not one.
func (ports *recordingPorts) Contains(tenantID, strategyID, fingerprint string) bool {
	return ports.openAlerts[tenantID+"/"+strategyID+"/"+fingerprint]
}

// The copy is told of a Slot's Plans as its series are evaluated and of what
// was acknowledged as its windows are written, which a Slot cut into windows
// does on two goroutines (014 next9 4): the production copy locks, and so do
// these.
func (ports *recordingPorts) TrackPlans(_ context.Context, _ execution.QueryGroupIdentity, plans []execution.TrackedPlan) {
	last := ports.lastTrace()
	ports.openAlertsMu.Lock()
	defer ports.openAlertsMu.Unlock()
	ports.trackedPlans = append(ports.trackedPlans, plans...)
	ports.openAlertCalls = append(ports.openAlertCalls, "track after "+last)
}

func (ports *recordingPorts) Acknowledged(events []contract.TriggerEventV1) {
	last := ports.lastTrace()
	ports.openAlertsMu.Lock()
	defer ports.openAlertsMu.Unlock()
	ports.acknowledged = append(ports.acknowledged, events...)
	ports.openAlertCalls = append(ports.openAlertCalls, "ack after "+last)
}

func (ports *recordingPorts) lastTrace() string {
	ports.traceMu.Lock()
	defer ports.traceMu.Unlock()
	if ports.trace == nil || len(*ports.trace) == 0 {
		return ""
	}
	return (*ports.trace)[len(*ports.trace)-1]
}

func (ports *recordingPorts) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	if ports.firstEventWriteHeld != nil && ports.eventAckCalls == 0 {
		<-ports.firstEventWriteHeld
	}
	ports.record("event_ack")
	ports.eventAckCalls++
	ports.eventCount += len(events)
	ports.lastEvents = append([]contract.TriggerEventV1(nil), events...)
	batch := make([]string, 0, len(events))
	for _, event := range events {
		batch = append(batch, event.RecordRef.DimensionIdentityDigest)
	}
	ports.eventBatches = append(ports.eventBatches, batch)
	if ports.failEventAckAt != 0 && ports.eventAckCalls == ports.failEventAckAt {
		return &retryableOutputTestError{err: errors.New("injected event_ack"), kind: ports.eventFailureKind}
	}
	if ports.outputWrite != nil {
		observability.ReportOutputWrite(ctx, int(ports.outputWrite.Published), int(ports.outputWrite.WithoutMessage), ports.outputWrite.WithoutMessageBy)
	}
	if err := ports.fail("event_ack"); err != nil {
		if ports.eventAckPlain {
			return err
		}
		if ports.eventRejection != nil {
			// The sink refusing to write, as the sink states it: not a
			// retryable dependency, and named by reason word and sentence.
			if ports.eventRejection.kindless {
				return &outputRejectedKindlessTestError{err: err, reason: ports.eventRejection.reason, detail: ports.eventRejection.detail}
			}
			return &outputRejectedTestError{err: err, reason: ports.eventRejection.reason, detail: ports.eventRejection.detail}
		}
		return &retryableOutputTestError{err: err, kind: ports.eventFailureKind}
	}
	return nil
}

// outputRejectedTestError is the sink's refusal in the shape the sink's own
// error has: an Error() that wraps the sentence with identity, and the two
// methods the coordinator reads the reason word and the bare sentence from.
type outputRejectedTestError struct {
	err            error
	reason, detail string
}

func (err *outputRejectedTestError) Error() string {
	return err.reason + ": " + err.detail + " (event evt-1, strategy 1001, business 2, format standard_raw_event)"
}

func (err *outputRejectedTestError) Unwrap() error { return err.err }

func (err *outputRejectedTestError) OutputRejectionReason() string { return err.reason }

func (err *outputRejectedTestError) OutputFailureKind() string {
	return observability.OutputFailureClientRejected
}

func (err *outputRejectedTestError) OutputRejectionDetail() string { return err.detail }

// eventRejectionShape is the refusal the test sink states; kindless leaves
// out the kind a refusal's error carries.
type eventRejectionShape struct {
	reason, detail string
	kindless       bool
}

// outputRejectedKindlessTestError is a refusal whose error names its reason
// word and sentence and states no kind.
type outputRejectedKindlessTestError struct {
	err            error
	reason, detail string
}

func (err *outputRejectedKindlessTestError) Error() string { return err.reason + ": " + err.detail }

func (err *outputRejectedKindlessTestError) Unwrap() error { return err.err }

func (err *outputRejectedKindlessTestError) OutputRejectionReason() string { return err.reason }

func (err *outputRejectedKindlessTestError) OutputRejectionDetail() string { return err.detail }

type retryableOutputTestError struct {
	err  error
	kind string
}

func (err *retryableOutputTestError) Error() string { return err.err.Error() }

func (err *retryableOutputTestError) Unwrap() error { return err.err }

func (err *retryableOutputTestError) RetryableOutputDependency() {}

func (err *retryableOutputTestError) OutputFailureKind() string { return err.kind }

func (ports *recordingPorts) AdmitRuntime(_ context.Context, request execution.StateApplyRequest) (execution.StateAdmissionResult, error) {
	ports.record("state_admission")
	ports.stateAdmissionCalls++
	items := make([]execution.StateAdmissionItemResult, len(request.Items))
	deterministicIndex := 0
	if ports.stateAdmissionDeterministicLast {
		deterministicIndex = len(request.Items) - 1
	}
	for index, item := range request.Items {
		items[index] = execution.StateAdmissionItemResult{Identity: item.Identity, Status: execution.StateAdmissionAccepted}
		if ports.wrongStateAdmissionIdentity {
			items[index].Identity.SeriesIdentityDigest = "another"
		}
		if ports.stateAdmissionDeterministic && ports.stateAdmissionCalls == 1 && index == deterministicIndex {
			items[index].Status = execution.StateAdmissionDeterministicInvalid
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRecordInvalid)
			items[index].RefusalRule, items[index].RefusalText = ports.stateAdmissionRule, ports.stateAdmissionText
		}
	}
	if ports.reverseStateReceipts && len(items) > 1 {
		items[0], items[len(items)-1] = items[len(items)-1], items[0]
	}
	return execution.StateAdmissionResult{Items: items}, ports.fail("state_admission")
}

func (ports *recordingPorts) ApplyRuntime(_ context.Context, request execution.StateApplyRequest) (execution.StateApplyResult, error) {
	if ports.stateApplyEntered != nil {
		select {
		case ports.stateApplyEntered <- struct{}{}:
		default:
		}
		<-ports.stateApplyReleased
	}
	ports.record("state_apply")
	ports.stateApplyCalls++
	ports.lastStateApply = request
	if ports.failStateApplyAt != 0 && ports.stateApplyCalls == ports.failStateApplyAt {
		return execution.StateApplyResult{}, errors.New("injected state_apply")
	}
	for _, item := range request.Items {
		ports.appliedKeys = append(ports.appliedKeys, item.Identity)
	}
	items := make([]execution.StateApplyItemResult, len(request.Items))
	deterministicIndex := 0
	if ports.stateApplyDeterministicLast {
		deterministicIndex = len(request.Items) - 1
	}
	for index, item := range request.Items {
		items[index] = execution.StateApplyItemResult{Identity: item.Identity, Status: execution.StateApplied}
		if ports.stateApplyAlreadyApplied {
			items[index].Status = execution.StateApplyAlreadyApplied
			items[index].AlreadyApplied = execution.StateAlreadyAppliedStable
			items[index].StoredBlobRevision = 1
		}
		if ports.wrongStateApplyIdentity {
			items[index].Identity.SeriesIdentityDigest = "another"
		}
		if ports.stateApplyDeterministic && ports.stateApplyCalls == 1 && index == deterministicIndex {
			items[index].Status = execution.StateApplyDeterministicInvalid
			items[index].ReasonCode = execution.ReasonCode(contract.ReasonRecordInvalid)
		}
	}
	if ports.reverseStateReceipts && len(items) > 1 {
		items[0], items[len(items)-1] = items[len(items)-1], items[0]
	}
	return execution.StateApplyResult{Items: items}, ports.fail("state_apply")
}

func (ports *recordingPorts) CommitProgress(_ context.Context, request execution.ProgressCommitRequest) (execution.ProgressCommitResult, error) {
	ports.record("progress_commit")
	ports.lastProgress = request
	if ports.progressConflict {
		return execution.ProgressCommitResult{Status: execution.ProgressConflict}, nil
	}
	return execution.ProgressCommitResult{Status: execution.ProgressCommitted}, ports.fail("progress_commit")
}

func (ports *recordingPorts) BeginSlot(_ context.Context, request execution.ProgressBeginRequest) (execution.ProgressBeginResult, error) {
	ports.lastBegin = request
	if ports.beginErr != nil {
		return execution.ProgressBeginResult{}, ports.beginErr
	}
	if ports.beginStatus != "" {
		return execution.ProgressBeginResult{Status: ports.beginStatus}, nil
	}
	return execution.ProgressBeginResult{Status: execution.ProgressCommitted}, nil
}

func (ports *recordingPorts) LoadProgress(_ context.Context, identity execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	ports.progressLoads++
	if ports.progressLoadsOf == nil {
		ports.progressLoadsOf = make(map[execution.QueryGroupIdentity]int)
	}
	ports.progressLoadsOf[identity.QueryGroup]++
	if load, listed := ports.groupProgress[identity.QueryGroup]; listed {
		return load, nil
	}
	return execution.ProgressLoadResult{Status: execution.ProgressMissing}, nil
}

// clock is the coordinator's clock: now where a case sets it.
func (ports *recordingPorts) clock() time.Time {
	if ports.now != nil {
		return ports.now()
	}
	return time.Now()
}

func (ports *recordingPorts) record(stage string) {
	ports.traceMu.Lock()
	defer ports.traceMu.Unlock()
	*ports.trace = append(*ports.trace, stage)
}

func isZeroProgressCommit(request execution.ProgressCommitRequest) bool {
	return request.Identity == (execution.ProgressIdentity{}) && request.OwnerFence == (execution.OwnerFence{}) &&
		request.ExpectedNextSlot == 0 && reflect.DeepEqual(request.Completion, execution.SlotCompletion{}) && request.Projection.IsZero()
}

func (ports *recordingPorts) fail(stage string) error {
	if ports.failStage == stage {
		if ports.failErr != nil {
			return fmt.Errorf("injected %s: %w", stage, ports.failErr)
		}
		return errors.New("injected " + stage)
	}
	return nil
}

func slotRequest(operation execution.Operation) execution.SlotExecutionRequest {
	contract := frozenContract()
	return execution.SlotExecutionRequest{
		Contract: contract,
		DuePlanTargets: execution.FrozenDuePlanTargets{
			DuePlanSetDigest: contract.DuePlanSetDigest,
			Plans:            []execution.PlanKey{{PlanIdentity: planIdentity()}},
		},
		EarliestQueryDeadlineUnixMilli: int64(contract.Slot.EvaluationTime)*1000 + 1_000,
		RecoveryUntilUnixMilli:         int64(contract.Slot.EvaluationTime)*1000 + 601_000,
		KeepUntilUnixMilli:             int64(contract.Slot.EvaluationTime)*1000 + 677_000,
		Operation:                      operation, AttemptNo: 1,
		OwnerFence:       execution.OwnerFence{QueryGroup: "query-group", OwnerID: "worker-1", OwnerEpoch: 1, LeaseToken: "lease-1"},
		ExpectedNextSlot: frozenContract().Slot.EvaluationTime,
	}
}

// frozenContract is the fixtures' contract. Deriving it compiles their Plan,
// and a sliced read asks for it once a series, so it is derived once.
var frozenContract = sync.OnceValue(func() execution.FrozenExecutionContractRef {
	plans, requirements := baseDuePlanAndRequirements()
	digest, err := execution.DeriveDuePlanSetDigest(plans, requirements)
	if err != nil {
		panic(err)
	}
	return execution.FrozenExecutionContractRef{
		Slot:                 execution.SlotIdentity{QueryGroup: "query-group", EvaluationTime: 1_788_000_000},
		SnapshotRevision:     "snapshot-v1",
		QueryRevision:        "query-v1",
		ScheduleRevision:     "schedule-v1",
		ScheduleSegmentStart: 1_787_999_940,
		DuePlanSetDigest:     digest,
	}
})

func planIdentity() execution.PlanIdentity {
	return execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
}

// derivedTestRecordID is the record id the fixtures' series (digest c*64) and
// source time derive. The store frames every record it writes and refuses a
// point whose id is not the one its series and source time derive, so a
// fixture cannot carry an arbitrary 64-character id any more.
func derivedTestRecordID() string {
	id, err := contract.DeriveRecordIDV2(strings.Repeat("c", 64), 1_788_000_000)
	if err != nil {
		panic(err)
	}
	return id
}

func validInternalExecution() execution.InternalExecution {
	plan := planIdentity()
	plans, requirements := baseDuePlanAndRequirements()
	due := plans[0]
	compiled := due.CompiledPlan
	identity := execution.StateKeyIdentity{Plan: plan, StateGeneration: "state-v1", SeriesIdentityDigest: execution.SeriesIdentityDigest(strings.Repeat("c", 64))}
	applyVersion := frozenApplyVersion()
	consumer := requirements[0].Consumers[0].Consumer
	dataset := execution.NewDataset([]contract.CanonicalRecordV2{{
		RecordID: derivedTestRecordID(), SourceTime: 1_788_000_000, BusinessID: "2",
		DimensionIdentity: contract.DimensionIdentityV2{Digest: strings.Repeat("c", 64)},
		Values:            map[string]json.RawMessage{"value": json.RawMessage(`50.1`)}, Dimensions: map[string]json.RawMessage{},
		ReceivedTime: 1_788_000_000,
	}})
	view, err := execution.NewDatasetView(dataset, []uint32{0})
	if err != nil {
		panic(err)
	}
	return execution.InternalExecution{
		Contract: frozenContract(), DuePlans: plans, Requirements: requirements,
		Inputs: []execution.NamedInputBinding{{
			Consumer: consumer, RequirementID: "main", DatasetName: "main",
			Role: execution.InputRolePrimary, ProviderResult: "provider-result-1",
			Provenance:  execution.InputProvenance{PhysicalQuery: "physical-query-1", AttemptNo: 1},
			QueryWindow: execution.QueryWindow{Start: 1_787_999_940, End: 1_788_000_001}, ImpactScope: execution.ImpactPlan,
			Dataset: dataset, View: view,
			Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Disposition: execution.AccessAvailable,
		}},
		StatePreflight: []execution.StatePreflightItem{{
			Identity:     identity,
			ApplyVersion: applyVersion,
		}},
		EffectiveTimeFacts: []execution.BoundEffectiveTimeFact{{
			Consumer:       execution.ConsumerRef{Plan: plan, LevelID: 5, HasLevel: true},
			SeriesIdentity: identity.SeriesIdentityDigest, Fact: effectiveTimeFactForTest(compiled),
		}},
		GapPreflight: []execution.PlanGapLoadItem{{
			Identity: execution.PlanGapIdentity{Plan: plan, StateGeneration: "state-v1"}, ApplyVersion: applyVersion,
			ScheduleRevision: "plan-schedule-v1",
		}},
	}
}

// unregisteredEvidenceVersion is a PARTIAL evidence version no Level of the
// fixture Plan is registered to prove from: the fixtures' PARTIAL inputs
// carry it unless a case is about a provable PARTIAL (016 B3b), as a polled
// query's evidence is one no polled Plan is registered for (its Levels
// REQUIRES_FULL, controlplane levelPartialCapabilities).
const unregisteredEvidenceVersion = 2

func baseDuePlanAndRequirements() ([]execution.DuePlan, []execution.DataRequirement) {
	plan := planIdentity()
	due := execution.DuePlan{
		Identity: plan, CompiledPlan: compiledPlanForTest(nil),
		StateGeneration: "state-v1", StateApplyEpoch: 1, ScheduleRevision: "plan-schedule-v1",
		CompletionDeadlineUnixMilli: 1_788_000_060_000,
		PartialCapabilities: []execution.LevelPartialCapability{{
			LevelID: 5, Policy: execution.PartialProvableAbnormalOnly,
			Proof: &execution.PartialProofRef{
				EvidenceKind: execution.PartialEvidenceOmissionStable, EvidenceVersion: 1,
				RuleID: "threshold-gte", RuleVersion: 1, ProofDigest: strings.Repeat("e", 64),
			},
		}},
	}
	consumer := execution.ConsumerRef{Plan: plan, LevelID: 5, HasLevel: true}
	requirement := execution.DataRequirement{
		RequirementID: "main", DatasetName: "main", Role: execution.InputRolePrimary, LogicalQueryRef: "query-main",
		RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -60, EndOffsetSeconds: 1, HalfOpen: true},
		StepMillis:     60_000, AlignmentMillis: 60_000, ResultWindowPolicy: execution.ResultWindowExactHalfOpen,
		ReadinessClass: execution.ReadinessEager, RequiredColumns: []string{"value"},
		Consumers: []execution.DataRequirementConsumer{{
			Consumer: consumer, ConsumerDeadlineUnixMilli: due.CompletionDeadlineUnixMilli,
			DownstreamExecutionReserveMilliSec: 5_000,
		}},
	}
	return []execution.DuePlan{due}, []execution.DataRequirement{requirement}
}

func effectiveTimeFactForTest(plan *strategy.CompiledPlan) strategy.EffectiveTimeFact {
	level := plan.Levels().At(0)
	provider := strategy.NewStaticScheduleProvider(nil)
	facts, err := provider.Resolve(context.Background(), []strategy.EffectiveTimeRequest{{
		TenantID: "tenant", BusinessID: "2", EvaluationTime: int64(frozenContract().Slot.EvaluationTime),
		Requirement: level.EffectiveTimeRequirement(),
	}})
	if err != nil || len(facts) != 1 {
		panic(fmt.Sprintf("resolve EffectiveTime fact: %v", err))
	}
	return facts[0]
}

func validStateMutation() execution.StateMutation {
	return stateMutationForTest(strings.Repeat("c", 64), derivedTestRecordID(), execution.LevelFactAnomalous)
}

func partialStateMutationForTest() execution.StateMutation {
	mutation := stateMutationForTest(strings.Repeat("c", 64), derivedTestRecordID(), execution.LevelFactAnomalous)
	seriesWarmup, err := execution.DeriveRuntimeSeriesWarmupRequirementRef(compiledPlanForTest(nil))
	if err != nil {
		panic(err)
	}
	mutation.MutationDigest = ""
	mutation.Levels[0].HistoryCompleteness = execution.HistoryWarming
	mutation.Levels[0].GapReasonCode = execution.ReasonCode(contract.ReasonQueryPartial)
	mutation.SeriesGuard = &execution.StateGuardFact{
		Status: execution.HistoryWarming, ReasonCode: execution.ReasonCode(contract.ReasonQueryPartial),
		WarmupRequirementRef: seriesWarmup,
	}
	built, err := execution.BuildStateMutation(mutation)
	if err != nil {
		panic(err)
	}
	return built
}

func stateMutationForTest(seriesDigest, recordID string, factResult execution.LevelFactResult) execution.StateMutation {
	refs, err := execution.DeriveRuntimeLevelContractRefs(compiledPlanForTest(nil))
	if err != nil {
		panic(err)
	}
	mutation, err := execution.BuildStateMutation(execution.StateMutation{
		Identity: execution.StateKeyIdentity{
			Plan: planIdentity(), StateGeneration: "state-v1", SeriesIdentityDigest: execution.SeriesIdentityDigest(seriesDigest),
		},
		ExpectedBlobRevision: 0,
		ApplyVersion:         frozenApplyVersion(),
		AffectedRecords:      []execution.RecordAnchor{{RecordID: recordID, SourceTime: 1_788_000_000}},
		Levels: []execution.RuntimeLevelStateMutation{{
			LevelID: 5, LevelStateCompatibility: refs[0].LevelStateCompatibility, HistoryCompleteness: execution.HistoryFull,
			WarmupRequirementRef: refs[0].WarmupRequirementRef, LastProcessedEventTime: 1_788_000_000,
		}},
		Points: []execution.StateHistoryPoint{{
			RecordID: recordID, SourceTime: 1_788_000_000,
			Levels: []execution.StateLevelFact{{LevelID: 5, DetectFingerprint: refs[0].DetectFingerprint, Result: factResult}},
		}},
		RetentionPoints: testPlanRetentionPoints,
	})
	if err != nil {
		panic(err)
	}
	return mutation
}

// testPlanRetentionPoints is what compiledPlanForTest asks to retain. The
// result contract derives the same number from the compiled Plan and compares,
// so a fixture that guessed it would be refused rather than quietly accepted.
const testPlanRetentionPoints = 1

func validLevelOutcome(kind execution.LevelOutcomeKind, reason execution.ReasonCode, partial bool) execution.LevelOutcome {
	outcome := execution.LevelOutcome{
		Plan: planIdentity(), LevelID: 5, SeriesIdentityDigest: execution.SeriesIdentityDigest(strings.Repeat("c", 64)),
		Record:  execution.RecordAnchor{RecordID: derivedTestRecordID(), SourceTime: 1_788_000_000},
		Outcome: kind, ReasonCode: reason,
	}
	if partial {
		outcome.PartialProofs = []execution.PartialDecisionProof{{
			RequirementID: "main", DatasetName: "main", EvidenceDigest: strings.Repeat("d", 64),
			Proof: execution.PartialProofRef{
				EvidenceKind: execution.PartialEvidenceOmissionStable, EvidenceVersion: 1,
				RuleID: "threshold-gte", RuleVersion: 1, ProofDigest: strings.Repeat("e", 64),
			},
			Result: execution.PartialProofProvenAbnormal,
		}}
	}
	return outcome
}

func validTriggerEventFor(recordID, seriesDigest string) contract.TriggerEventV1 {
	compiled := compiledPlanForTest(nil)
	fingerprints := compiled.Fingerprints()
	event, err := contract.BuildTriggerEventV1(contract.TriggerEventBuildInputV1{
		EventKind: contract.TriggerEventAbnormal, TenantID: "tenant", BusinessID: "2",
		PlanRef: compiled.PlanRef(),
		RecordRef: contract.TriggerRecordRefV1{
			RecordID: recordID, SourceTime: 1_788_000_000,
			DimensionIdentityDigest: seriesDigest, Dimensions: map[string]json.RawMessage{},
		},
		Observed: contract.TriggerObservedV1{Values: map[string]json.RawMessage{"value": json.RawMessage(`50.1`)}},
		LevelResults: []contract.LevelResultV1{{
			LevelID: 5, Priority: 1, Result: contract.LevelResultAbnormal,
			LevelTriggerFingerprint: strings.Repeat("e", 64),
			DecisionWindow: contract.DecisionWindowV1{
				Type: "N_OF_M_WITH_CONTINUOUS_MISS", Version: 1, SourceTime: 1_788_000_000,
				Trigger: contract.TriggerWindowEvidenceV1{
					WindowStart: 1_788_000_000, WindowEnd: 1_788_000_000, WindowSize: 1,
					RequiredAnomalies: 1, ObservedAnomalies: 1,
				},
				Recovery: contract.RecoveryWindowEvidenceV1{
					Enabled: true, RequiredConsecutiveWindows: 1, OldestWindowStart: 1_788_000_000,
				},
				HistoryCompleteness: "FULL",
				WindowEvidence:      contract.WindowEvidenceV1{AnomalyTimestampsDigest: strings.Repeat("9", 64)},
			},
			DetectEvidence: &contract.DetectEvidenceV1{
				DetectionResult: "ANOMALOUS", PredicateDigest: strings.Repeat("8", 64),
				NormalizedValue: json.RawMessage(`50.1`), EffectiveTimeStatus: "ACTIVE",
			},
		}},
		EvaluationTime: 1_788_000_000, DetectPlanFingerprint: fingerprints.Detect,
		TriggerStateFingerprint: fingerprints.Trigger, ExecutionID: "execution-1", MaxEvidenceBytes: 4096,
	})
	if err != nil {
		panic(err)
	}
	return *event
}

func compiledPlanForTest(t testing.TB) *strategy.CompiledPlan {
	return compiledPlanForStrategyTest(t, "7")
}

func compiledPlanForStrategyTest(t testing.TB, strategyID string) *strategy.CompiledPlan {
	return compiledPlanWithTargetForTest(t, strategyID, nil)
}

// compiledPlanWithTargetForTest is the test Plan carrying a target plan.
func compiledPlanWithTargetForTest(t testing.TB, strategyID string, target *contract.TargetPlanV1) *strategy.CompiledPlan {
	return compiledPlanWithTargetShapedForTest(t, strategyID, target, nil)
}

func compiledPlanWithTargetShapedForTest(t testing.TB, strategyID string, target *contract.TargetPlanV1, shape func(*contract.EvaluationPlanV2)) *strategy.CompiledPlan {
	if t != nil {
		t.Helper()
	}
	compiler, err := strategy.NewCompiler(strategy.NewDefaultAlgorithmCompilerRegistry(), strategy.Limits{
		MaxPlanBytes: 64 << 10, MaxLevelsPerPlan: 16, MaxAlgorithmsPerLevel: 8, MaxGroupsPerAlgorithm: 16,
		MaxConditionsPerAlgorithm: 64, MaxASTNodesPerLevel: 256, MaxTriggerWindowSize: 4096,
		MaxRecoveryConsecutiveWindows: 4096, MaxRequiredHistoryPoints: 4096, MaxTriggerComputeCost: 1 << 20,
		MaxCompiledPlanBytes: 64 << 10, MaxCacheEntries: 64, MaxCacheBytes: 4 << 20,
		NegativeCacheTTL: time.Minute, BudgetRevision: "worker-test-v1",
	})
	if err != nil {
		panic(err)
	}
	ref := contract.StrategyRefV2{TenantID: "tenant", StrategyID: strategyID, Revision: "strategy-v1"}
	projection := contract.InputProjectionV2{
		ValueFields: []string{"value"}, DimensionFields: []string{"host"}, BusinessIdentityField: "bk_biz_id",
		MultiValueAlignment: "SINGLE_VALUE", DataUnit: "percent", MissingValuePolicy: contract.MissingValuePolicyRequired,
	}
	plan := contract.EvaluationPlanV2{
		PlanID: strategyID, StrategyRef: ref, InputProjection: projection, TargetPlan: target,
		StrategyIR: contract.StrategyIRV2{
			Schema: contract.Schema{Name: contract.StrategyIRSchemaV2, Major: 2}, StrategyRef: ref,
			InputProjection: projection,
			ExecutionSemantics: contract.ExecutionSemanticsV2{
				EvaluationScope: contract.EvaluationScopeSeries, QueryWindow: 300,
				AggregationInterval: 60, EvaluationInterval: 60, LatenessTolerance: 120,
			},
			Levels: []contract.LevelIRV2{{
				Definition: contract.LevelDefinitionV2{LevelID: 5, Priority: 1}, Connector: contract.LevelConnectorAND,
				DetectPlan: contract.DetectPlanV2{Algorithms: []contract.AlgorithmIRV2{{
					Type: "Threshold", Version: 1,
					Config: json.RawMessage(`{"value_field":"value","data_unit":"percent","threshold_unit_prefix":"","precision":{"decimal_places":6,"rounding":"HALF_EVEN"},"groups":[{"conditions":[{"operator":"GTE","threshold_decimal":"50"}]}]}`),
				}}},
				TriggerPlan:  contract.TypedPlanV1{Type: "N_OF_M", Version: 1, Config: json.RawMessage(`{"window_size":1,"required_anomalies":1,"step_seconds":60}`)},
				RecoveryPlan: contract.TypedPlanV1{Type: "CONTINUOUS_TRIGGER_MISS", Version: 1, Config: json.RawMessage(`{"enabled":true,"consecutive_windows":1}`)},
			}},
		},
	}
	if shape != nil {
		shape(&plan)
	}
	result, err := compiler.Compile(context.Background(), strategy.CompileRequest{
		Plan: plan,
		DatasetContract: contract.DatasetContractV2{
			SchemaDigest: strings.Repeat("1", 64), NormalizationDigest: strings.Repeat("2", 64),
			IdentityFields: []string{"host"}, SourceTimeField: "time", ReceivedTimeField: "received_time",
		},
		StateSemantics: strategy.StateSemantics{
			StateSchemaVersion: "window-state-v1", CodecSemanticsVersion: "window-state-codec-v1",
			IdentitySchemaDigest: strings.Repeat("3", 64), SourceTimeSemanticsVersion: "source-time-seconds-v1",
			HistoryCellSemanticsVersion: "detect-history-cell-v1",
		},
	})
	if err != nil {
		panic(err)
	}
	compiled, ok := result.Plan()
	if !ok {
		panic("test plan did not compile")
	}
	return compiled
}

func frozenApplyVersion() execution.ApplyVersion {
	version, err := execution.BuildApplyVersion(frozenContract(), 1)
	if err != nil {
		panic(err)
	}
	return version
}

func mustPlanGapMutation(mutation execution.PlanGapMutation) execution.PlanGapMutation {
	built, err := execution.BuildPlanGapMutation(mutation)
	if err != nil {
		panic(err)
	}
	return built
}

// slotObservations drops the timing records a Slot attempt makes about itself.
//
// Those are measurements of the attempt rather than steps of it, and the
// assertions below are about the steps: which ones happened, in what order,
// and what the one that mattered said. Reading them by position through the
// raw list would mean every future measurement edits an assertion about
// something else -- and an ordering assertion edited without reading what it
// pins is an ordering assertion that no longer pins it.
func slotObservations(observations *[]observability.Observation) []observability.Observation {
	var kept []observability.Observation
	for _, observation := range *observations {
		if observation.Stage == observability.StageSlotWait {
			continue
		}
		kept = append(kept, observation)
	}
	return kept
}

func assertObservedOperations(t *testing.T, observations *[]observability.Observation, operation execution.Operation) {
	t.Helper()
	for _, observation := range *observations {
		if observation.Operation != observability.Operation(operation) {
			t.Fatalf("observation operation=%q, want=%q", observation.Operation, operation)
		}
	}
}

func assertTrace(t *testing.T, got *[]string, want []string) {
	t.Helper()
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("trace=%v, want=%v", *got, want)
	}
}

func publicMethodNames(value reflect.Type) []string {
	methods := make([]string, value.NumMethod())
	for index := 0; index < value.NumMethod(); index++ {
		methods[index] = value.Method(index).Name
	}
	return methods
}

// ReleaseSlotWitnesses keeps no witnesses to let go of.
func (*recordingPorts) ReleaseSlotWitnesses(execution.SlotIdentity) {}

// ReleaseRuntimeWitnesses holds nothing to let go of: a test double, in no production wiring.
func (*recordingPorts) ReleaseRuntimeWitnesses(execution.SlotIdentity, []execution.StateKeyIdentity) {
}

// RenewFrozenRuntime records what the Slot asked about and answers with what
// the test set, so a test can put a renewal failure or a vanished key in front
// of a whole Slot and read what the Slot then did.
func (ports *recordingPorts) RenewFrozenRuntime(
	_ context.Context, request execution.FrozenStateRenewalRequest,
) (execution.FrozenStateRenewalResult, error) {
	ports.record("frozen_state_renewal")
	ports.frozenRenewalRequests = append(ports.frozenRenewalRequests, request)
	if ports.frozenRenewalErr != nil {
		return execution.FrozenStateRenewalResult{}, ports.frozenRenewalErr
	}
	outcome := ports.frozenRenewalOutcome
	if outcome == "" {
		outcome = execution.FrozenRenewalRenewed
	}
	result := execution.FrozenStateRenewalResult{Items: make([]execution.FrozenStateRenewalItem, len(request.Items))}
	for index, item := range request.Items {
		result.Items[index] = execution.FrozenStateRenewalItem{Identity: item.Identity, Outcome: outcome}
	}
	return result, nil
}
