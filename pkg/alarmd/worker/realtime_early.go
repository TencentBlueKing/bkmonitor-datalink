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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// planEarly is the events written early for one Plan's records of its
// realtime period, by record id, and whether the Plan read the period
// PARTIAL (016 B5 section 3).
type planEarly struct {
	events  map[string]execution.EarlyEventFact
	partial bool
}

// noteEarlyEvents keeps the events a primary query of a Plan says were
// written early for its records, and whether it read the period PARTIAL;
// observe hands it primary queries only.
func (e *queryAvailabilityEvidence) noteEarlyEvents(binding execution.NamedInputBinding, physical execution.PhysicalQueryCompletion) {
	events := physical.RouteFacts.EarlyEvents
	if len(events) == 0 {
		return
	}
	if e.early == nil {
		e.early = make(map[execution.PlanIdentity]planEarly)
	}
	plan := e.early[binding.Consumer.Plan]
	if plan.events == nil {
		plan.events = make(map[string]execution.EarlyEventFact, len(events))
	}
	for record, fact := range events {
		plan.events[record] = fact
	}
	plan.partial = plan.partial || physical.Completeness == execution.CompletenessPartial
	e.early[binding.Consumer.Plan] = plan
}

// earlyMismatches is how many of a Plan's records an event was written
// early for closed with another event, by why: written is the ABNORMAL
// events the Plan wrote as its period closed, by record id.
func earlyMismatches(early planEarly, written map[string]string) map[string]uint64 {
	var mismatched map[string]uint64
	for record, fact := range early.events {
		closing, abnormal := written[record]
		if abnormal && closing == fact.EventID {
			continue
		}
		reason := observability.RealtimeEarlyMismatchOther
		switch {
		case !fact.SamePoint:
			reason = observability.RealtimeEarlyMismatchLatePoint
		case early.partial:
			reason = observability.RealtimeEarlyMismatchPeriodClosedPartial
		case !abnormal:
			reason = observability.RealtimeEarlyMismatchClosingNotAbnormal
		}
		if mismatched == nil {
			mismatched = make(map[string]uint64)
		}
		mismatched[reason]++
	}
	return mismatched
}

// noteWrittenAbnormal keeps the ABNORMAL events plan wrote for the series
// accepted, by record id: what its events written early are held against.
func (apply *slotApply) noteWrittenAbnormal(plan execution.PlanIdentity, accepted []execution.StateMutation,
	eventsByState map[execution.StateKeyIdentity][]contract.TriggerEventV1) {
	if apply.earlyWritten == nil {
		apply.earlyWritten = make(map[execution.PlanIdentity]map[string]string)
	}
	written := apply.earlyWritten[plan]
	if written == nil {
		written = make(map[string]string)
		apply.earlyWritten[plan] = written
	}
	for _, mutation := range accepted {
		for _, event := range eventsByState[mutation.Identity] {
			if event.EventKind == contract.TriggerEventAbnormal {
				written[event.RecordRef.RecordID] = event.EventID
			}
		}
	}
}

// reportEarlyMismatches holds each Plan whose output was written against
// the events written early for its records, and reports what did not match
// (Ports.ObserveRealtimeEarlyMismatches) and how many were held
// (Ports.ObserveRealtimeEarlyCompared). A Plan whose output was withheld
// wrote nothing to hold them against; one that resumed series is counted
// resumed, its events written early not held.
func (apply *slotApply) reportEarlyMismatches(query queryAvailabilityEvidence) {
	ports := apply.coordinator.ports
	compared := func(result string, records uint64) {
		if ports.ObserveRealtimeEarlyCompared != nil && records > 0 {
			ports.ObserveRealtimeEarlyCompared(result, records)
		}
	}
	for plan, early := range query.early {
		// Resumed first: a Plan every series of which resumed writes nothing
		// this attempt, and is counted all the same.
		if apply.earlyResumed[plan] {
			compared(observability.RealtimeEarlyResumed, uint64(len(early.events)))
			continue
		}
		written, wrote := apply.earlyWritten[plan]
		if !wrote {
			continue
		}
		mismatched := uint64(0)
		for reason, records := range earlyMismatches(early, written) {
			mismatched += records
			if ports.ObserveRealtimeEarlyMismatches != nil {
				ports.ObserveRealtimeEarlyMismatches(reason, records)
			}
		}
		compared(observability.RealtimeEarlyMismatched, mismatched)
		compared(observability.RealtimeEarlyMatched, uint64(len(early.events))-mismatched)
	}
}

// noteEarlyResumed marks plan as one that resumed series an earlier attempt of
// the Slot applied: those send no event this attempt, so its events written
// early are not held against what it writes.
func (apply *slotApply) noteEarlyResumed(plan execution.PlanIdentity) {
	if apply.earlyResumed == nil {
		apply.earlyResumed = make(map[execution.PlanIdentity]bool)
	}
	apply.earlyResumed[plan] = true
}
