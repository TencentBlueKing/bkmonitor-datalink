// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// runEarlySlot executes a Slot whose primary query hands over early, the
// events written early for its records, and is what the Slot heard of the
// ones that closed with another and the events it wrote.
func runEarlySlot(t *testing.T, early map[string]execution.EarlyEventFact) (map[string]uint64, []contract.TriggerEventV1) {
	t.Helper()
	trace := []string{}
	ports := &recordingPorts{trace: &trace, ready: true}
	ports.executeOverride = func(ctx context.Context, request execution.QueryExecutionRequest,
		consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
		override := ports.executeOverride
		ports.executeOverride = nil
		completion, err := ports.Execute(ctx, request, consumer)
		ports.executeOverride = override
		for index := range completion.PhysicalQueries {
			completion.PhysicalQueries[index].RouteFacts.EarlyEvents = early
		}
		return completion, err
	}
	heard := map[string]uint64{}
	coordinator, err := worker.NewSlotExecutionCoordinator(worker.Ports{OpenAlerts: ports,
		Finalization: ports, Activation: ports,
		Query: ports, Sequencer: ports, Evaluator: ports, Admission: ports, GapGuard: ports, NoData: worker.SharedNoDataStore, Hosts: worker.SharedHostBusiness,
		Events: ports, State: ports, Progress: ports,
		Observer:                       observability.ObserverFunc(func(context.Context, observability.Observation) {}),
		ObserveRealtimeEarlyMismatches: func(reason string, records uint64) { heard[reason] += records },
	}, worker.ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10})
	if err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	return heard, ports.lastEvents
}

// A Slot holds the events its primary query says were written early
// against the ABNORMAL events it writes as the period closes: the same
// event is heard as nothing, another as a mismatch of its reason (016 B5
// section 3).
func TestASlotHoldsItsEarlyEventsAgainstTheEventsItWrites(t *testing.T) {
	record := derivedTestRecordID()
	heard, written := runEarlySlot(t, map[string]execution.EarlyEventFact{record: {EventID: "another", SamePoint: true}})
	if want := map[string]uint64{observability.RealtimeEarlyMismatchOther: 1}; !reflect.DeepEqual(heard, want) {
		t.Fatalf("an event written early that is not the closing one: heard %v, want %v", heard, want)
	}
	closing := ""
	for _, event := range written {
		if event.RecordRef.RecordID == record && event.EventKind == contract.TriggerEventAbnormal {
			closing = event.EventID
		}
	}
	if closing == "" {
		t.Fatalf("fixture: the Slot wrote %+v, no ABNORMAL event of record %s", written, record)
	}
	if heard, _ := runEarlySlot(t, map[string]execution.EarlyEventFact{record: {EventID: closing, SamePoint: true}}); len(heard) != 0 {
		t.Fatalf("the event written early is the one written as the period closed; heard %v, want nothing", heard)
	}
}

// A retry resumes the series an earlier attempt of the Slot applied, which
// send no event this attempt: their records' events written early are not
// held against what it writes, nor heard as closing without one; its Plan
// is counted resumed. Series d, written by the first attempt's
// second window, has a record of its own in the fixture (f's digest).
func TestARetryDoesNotHoldTheEarlyEventsOfTheSeriesItResumes(t *testing.T) {
	heard, compared := map[string]uint64{}, map[string]uint64{}
	ports, state, coordinator, _ := windowedSlotWith(t, windowedSeries("a", "b", "d", "e", "f"), func(workerPorts *worker.Ports) {
		workerPorts.ObserveRealtimeEarlyMismatches = func(reason string, records uint64) { heard[reason] += records }
		workerPorts.ObserveRealtimeEarlyCompared = func(result string, records uint64) { compared[result] += records }
	})
	early := map[string]execution.EarlyEventFact{strings.Repeat("f", 64): {EventID: "early-d", SamePoint: true}}
	ports.executeOverride = func(ctx context.Context, request execution.QueryExecutionRequest,
		consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
		override := ports.executeOverride
		ports.executeOverride = nil
		completion, err := ports.Execute(ctx, request, consumer)
		ports.executeOverride = override
		for index := range completion.PhysicalQueries {
			completion.PhysicalQueries[index].RouteFacts.EarlyEvents = early
		}
		return completion, err
	}
	ports.failStateApplyAt = 3
	request := windowedRequest()
	if _, err := coordinator.Execute(context.Background(), request); err == nil {
		t.Fatal("the third window's failed State write did not fail the attempt")
	}
	if len(state.saved) != 4 || len(heard) != 0 || len(compared) != 0 {
		t.Fatalf("first attempt wrote %d series, heard %v, compared %v; want the first two windows' four and nothing held", len(state.saved), heard, compared)
	}
	ports.failStateApplyAt = 0
	result, err := coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed {
		t.Fatalf("retry result=%+v err=%v", result, err)
	}
	if want := map[string]uint64{observability.RealtimeEarlyResumed: 1}; len(heard) != 0 || !reflect.DeepEqual(compared, want) {
		t.Fatalf("the retry heard %v and compared %v, want no mismatch and %v", heard, compared, want)
	}
}

// A Slot whose every series resumed - its first attempt applied its State,
// wrote and held its event and failed after - writes nothing on its retry:
// its Plan is counted resumed, its events written early not held
// again.
func TestARetryResumingEverySeriesCountsItsEarlyEventsResumed(t *testing.T) {
	heard, compared := map[string]uint64{}, map[string]uint64{}
	ports, state, coordinator, _ := windowedSlotWith(t, nil, func(workerPorts *worker.Ports) {
		workerPorts.ObserveRealtimeEarlyMismatches = func(reason string, records uint64) { heard[reason] += records }
		workerPorts.ObserveRealtimeEarlyCompared = func(result string, records uint64) { compared[result] += records }
	})
	early := map[string]execution.EarlyEventFact{derivedTestRecordID(): {EventID: "early", SamePoint: true}}
	ports.executeOverride = func(ctx context.Context, request execution.QueryExecutionRequest,
		consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
		override := ports.executeOverride
		ports.executeOverride = nil
		completion, err := ports.Execute(ctx, request, consumer)
		ports.executeOverride = override
		for index := range completion.PhysicalQueries {
			completion.PhysicalQueries[index].RouteFacts.EarlyEvents = early
		}
		return completion, err
	}
	ports.failStage = "progress_commit"
	request := windowedRequest()
	if _, err := coordinator.Execute(context.Background(), request); err == nil || len(state.saved) == 0 {
		t.Fatalf("first attempt err=%v with %d series stored, want its State applied and its Progress failed", err, len(state.saved))
	}
	// The first attempt wrote its event, another than the one written early,
	// and held it before its Progress failed: once, by its own write.
	if want := map[string]uint64{observability.RealtimeEarlyMismatched: 1}; !reflect.DeepEqual(compared, want) ||
		heard[observability.RealtimeEarlyMismatchOther] != 1 {
		t.Fatalf("first attempt compared %v and heard %v, want %v and one other", compared, heard, want)
	}
	clear(heard)
	clear(compared)
	ports.failStage = ""
	result, err := coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed {
		t.Fatalf("retry result=%+v err=%v", result, err)
	}
	if want := map[string]uint64{observability.RealtimeEarlyResumed: 1}; len(heard) != 0 || !reflect.DeepEqual(compared, want) {
		t.Fatalf("the retry heard %v and compared %v, want no mismatch and %v", heard, compared, want)
	}
}

// A retry applied window by window resumes the first window's series and
// writes the others in windows of their own: its Plan, which resumed
// series, is counted resumed, its events written early not held against
// the windows it writes. The record is the one the fixture
// gives every series but d, the first window's among them.
func TestARetryInWindowsCountsTheEarlyEventsOfItsResumedPlanResumed(t *testing.T) {
	heard, compared := map[string]uint64{}, map[string]uint64{}
	ports, state, coordinator, _ := windowedSlotWith(t, windowedSeries("a", "b", "d", "e", "f"), func(workerPorts *worker.Ports) {
		workerPorts.ObserveRealtimeEarlyMismatches = func(reason string, records uint64) { heard[reason] += records }
		workerPorts.ObserveRealtimeEarlyCompared = func(result string, records uint64) { compared[result] += records }
	})
	early := map[string]execution.EarlyEventFact{derivedTestRecordID(): {EventID: "early", SamePoint: true}}
	ports.executeOverride = func(ctx context.Context, request execution.QueryExecutionRequest,
		consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
		override := ports.executeOverride
		ports.executeOverride = nil
		completion, err := ports.Execute(ctx, request, consumer)
		ports.executeOverride = override
		for index := range completion.PhysicalQueries {
			completion.PhysicalQueries[index].RouteFacts.EarlyEvents = early
		}
		return completion, err
	}
	ports.failStateApplyAt = 2
	request := windowedRequest()
	if _, err := coordinator.Execute(context.Background(), request); err == nil || len(state.saved) != 2 {
		t.Fatalf("first attempt err=%v with %d series stored, want the first window's two and the second's State failed", err, len(state.saved))
	}
	if len(heard) != 0 || len(compared) != 0 {
		t.Fatalf("first attempt heard %v and compared %v, want nothing: it did not complete", heard, compared)
	}
	ports.failStateApplyAt = 0
	batches := len(ports.eventBatches)
	result, err := coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed {
		t.Fatalf("retry result=%+v err=%v", result, err)
	}
	if written := len(ports.eventBatches) - batches; written < 2 {
		t.Fatalf("fixture: the retry wrote %d event batches, want the four series left in windows", written)
	}
	if want := map[string]uint64{observability.RealtimeEarlyResumed: 1}; len(heard) != 0 || !reflect.DeepEqual(compared, want) {
		t.Fatalf("the retry heard %v and compared %v, want no mismatch and %v", heard, compared, want)
	}
}
