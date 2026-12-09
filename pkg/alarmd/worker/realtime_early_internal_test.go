// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

func earlyRoute(events map[string]execution.EarlyEventFact) execution.ProviderRouteFacts {
	return execution.ProviderRouteFacts{EarlyEvents: events}
}

// A Plan's primary queries hand the Slot the events written early for its
// records - each query's, its completion and its streamed binding alike -
// and whether any read the period PARTIAL; a dependency's query hands
// nothing (016 B5 section 3).
func TestAPrimaryQueryHandsTheSlotItsPlansEarlyEvents(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	var evidence queryAvailabilityEvidence
	evidence.observe(noDataBinding(plan, execution.InputRoleAlgorithmDependency), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessPartial, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"x": {EventID: "dependency"}})}, false, true)
	evidence.observe(noDataBinding(plan, execution.InputRolePrimary), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessFull, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}})}, false, true)
	if got := evidence.early[plan]; got.partial || !reflect.DeepEqual(got.events, map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}}) {
		t.Fatalf("after the primary's whole query %+v, want its one event, the period read whole", got)
	}
	evidence.observe(noDataBinding(plan, execution.InputRolePrimary), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessPartial, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"b": {EventID: "early-b"}})}, true, true)
	want := map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}, "b": {EventID: "early-b"}}
	if got := evidence.early[plan]; !got.partial || !reflect.DeepEqual(got.events, want) {
		t.Fatalf("after a PARTIAL primary query %+v, want %v and the period read PARTIAL", got, want)
	}
}

// Each record an event was written early for is held against the ABNORMAL
// event its record closed with: the same event matches; otherwise the
// record's point not the one judged says why first, then the period read
// PARTIAL, then no ABNORMAL at all, and another event id is other.
func TestAnEarlyEventIsHeldAgainstTheEventItsRecordClosedWith(t *testing.T) {
	early := planEarly{events: map[string]execution.EarlyEventFact{
		"same":      {EventID: "e-same", SamePoint: true},
		"other":     {EventID: "e-other", SamePoint: true},
		"absent":    {EventID: "e-absent", SamePoint: true},
		"moved":     {EventID: "e-moved"},
		"moved-too": {EventID: "e-moved-too"},
	}}
	written := map[string]string{"same": "e-same", "other": "e-another", "moved": "e-moved", "unrelated": "e-unrelated"}
	if got, want := earlyMismatches(early, written), map[string]uint64{
		observability.RealtimeEarlyMismatchOther: 1, observability.RealtimeEarlyMismatchClosingNotAbnormal: 1,
		observability.RealtimeEarlyMismatchLatePoint: 1,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read whole: %v, want %v", got, want)
	}
	early.partial = true
	if got, want := earlyMismatches(early, written), map[string]uint64{
		observability.RealtimeEarlyMismatchPeriodClosedPartial: 2, observability.RealtimeEarlyMismatchLatePoint: 1,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read PARTIAL: %v, want %v", got, want)
	}
	if got := earlyMismatches(planEarly{events: map[string]execution.EarlyEventFact{"same": {EventID: "e-same", SamePoint: true}}}, written); len(got) != 0 {
		t.Fatalf("every event matched: %v, want none", got)
	}
}

// Only a Plan whose output was written is held against its events written
// early, by the ABNORMAL events written for the series accepted, each
// record counted matched or mismatched; a Plan whose output was withheld
// wrote nothing to hold them against and reports nothing, and one that
// resumed series an earlier attempt applied is counted resumed, not
// held.
func TestOnlyAPlanWhoseOutputWasWrittenIsHeldAgainstItsEarlyEvents(t *testing.T) {
	written := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	withheld := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "8"}
	resumed := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "9"}
	heard, compared := map[string]uint64{}, map[string]uint64{}
	apply := &slotApply{coordinator: &SlotExecutionCoordinator{ports: Ports{
		ObserveRealtimeEarlyMismatches: func(reason string, records uint64) { heard[reason] += records },
		ObserveRealtimeEarlyCompared:   func(result string, records uint64) { compared[result] += records }}}}
	state := func(series string) execution.StateKeyIdentity {
		return execution.StateKeyIdentity{Plan: written, StateGeneration: "g", SeriesIdentityDigest: execution.SeriesIdentityDigest(series)}
	}
	event := func(record, id, kind string) contract.TriggerEventV1 {
		return contract.TriggerEventV1{EventID: id, EventKind: kind, RecordRef: contract.TriggerRecordRefV1{RecordID: record}}
	}
	apply.noteWrittenAbnormal(written, []execution.StateMutation{{Identity: state("a")}, {Identity: state("b")}},
		map[execution.StateKeyIdentity][]contract.TriggerEventV1{
			state("a"): {event("ra", "e-a", contract.TriggerEventAbnormal)},
			state("b"): {event("rb", "e-b", contract.TriggerEventRecovery)},
			state("c"): {event("rc", "e-c", contract.TriggerEventAbnormal)},
		})
	// A Plan that resumed series an earlier attempt applied wrote what it
	// wrote, but not the resumed series' events.
	apply.noteWrittenAbnormal(resumed, nil, nil)
	apply.noteEarlyResumed(resumed)
	query := queryAvailabilityEvidence{early: map[execution.PlanIdentity]planEarly{
		resumed:  {events: map[string]execution.EarlyEventFact{"rr": {EventID: "e-r", SamePoint: true}}},
		written:  {events: map[string]execution.EarlyEventFact{"ra": {EventID: "e-a", SamePoint: true}, "rb": {EventID: "e-b", SamePoint: true}, "rc": {EventID: "e-c", SamePoint: true}}},
		withheld: {events: map[string]execution.EarlyEventFact{"rw": {EventID: "e-w", SamePoint: true}}},
	}}
	apply.reportEarlyMismatches(query)
	// rb closed RECOVERY, rc was not accepted: neither is an ABNORMAL written.
	if want := map[string]uint64{observability.RealtimeEarlyMismatchClosingNotAbnormal: 2}; !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %v, want %v: the written Plan's two records closed without the event, nothing of the withheld one", heard, want)
	}
	// Every record held is counted by how, the resumed Plan's as resumed.
	if want := map[string]uint64{observability.RealtimeEarlyMatched: 1, observability.RealtimeEarlyMismatched: 2,
		observability.RealtimeEarlyResumed: 1}; !reflect.DeepEqual(compared, want) {
		t.Fatalf("compared %v, want %v", compared, want)
	}
}
