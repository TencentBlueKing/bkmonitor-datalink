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
	"context"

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

// oneCrossing reduces admitted single-level events of one Plan and Slot.
// An early choice fixes the ID, even across output windows. A regular-only
// crossing outranks a low in the same batch. Each series keeps its State.
func (c *SlotExecutionCoordinator) oneCrossing(slot execution.SlotIdentity, due execution.DuePlan, accepted []execution.StateMutation, byState map[execution.StateKeyIdentity][]contract.TriggerEventV1) {
	if len(byState) == 0 || due.RealtimeItem == nil || due.CompiledPlan == nil || due.CompiledPlan.Levels().Len() != 1 || planWireFormat(due) != contract.WireFormatStandardRawEvent {
		return
	}
	var early, regular map[string]string
	if c.ports.RealtimeSelected != nil {
		early = c.ports.RealtimeSelected(slot, due.Identity, due.CompiledPlan.PlanRef().StateCompatibilityHash)
	}
	for _, m := range accepted {
		for i := range byState[m.Identity] {
			e := &byState[m.Identity][i]
			if e.EventKind != contract.TriggerEventAbnormal || e.DedupeMD5 == "" || e.EvaluationTime != int64(slot.EvaluationTime) || len(e.LevelResults) != 1 || early[e.DedupeMD5] != "" {
				continue
			}
			if regular == nil {
				regular = make(map[string]string)
			}
			if regular[e.DedupeMD5] == "" {
				regular[e.DedupeMD5] = e.EventID
			}
		}
	}
	if len(early) == 0 && len(regular) == 0 {
		return
	}
	for _, m := range accepted {
		events := byState[m.Identity]
		for i := len(events) - 1; i >= 0; i-- {
			e := &events[i]
			if e.EvaluationTime != int64(slot.EvaluationTime) || len(e.LevelResults) != 1 {
				continue
			}
			id := early[e.DedupeMD5]
			if id == "" {
				id = regular[e.DedupeMD5]
			}
			if id != "" && id != e.EventID {
				events = append(events[:i], events[i+1:]...)
			}
		}
		if len(events) != len(byState[m.Identity]) {
			byState[m.Identity] = events
		}
	}
}

func alertWindow(slot execution.SlotIdentity, due execution.DuePlan) (execution.AlertWindow, bool) {
	if due.RealtimeItem == nil || !execution.JudgesAbsenceAcrossPieces(due.Shard) || due.CompiledPlan == nil || due.CompiledPlan.Levels().Len() != 1 || planWireFormat(due) != contract.WireFormatStandardRawEvent {
		return execution.AlertWindow{}, false
	}
	return execution.AlertWindow{Plan: due.Identity, Shard: due.Shard, At: slot.EvaluationTime, Compatibility: due.CompiledPlan.PlanRef().StateCompatibilityHash}, true
}

func (c *SlotExecutionCoordinator) selectPieceAlerts(ctx context.Context, slot execution.SlotIdentity, w execution.AlertWindow, landing []execution.StateMutation, events map[execution.StateKeyIdentity][]contract.TriggerEventV1) (map[execution.StateKeyIdentity]bool, error) {
	var offers []execution.AlertChoice
	var owners []execution.StateKeyIdentity
	var choose bool
	for _, m := range landing {
		batch := events[m.Identity]
		if len(batch) != 1 || batch[0].DedupeMD5 == "" || batch[0].EvaluationTime != int64(w.At) {
			continue
		}
		offer := execution.AlertChoice{Fingerprint: batch[0].DedupeMD5}
		if batch[0].EventKind == contract.TriggerEventAbnormal {
			offer.HighID = batch[0].EventID
			choose = true
		}
		owners = append(owners, m.Identity)
		offers = append(offers, offer)
	}
	if len(offers) == 0 {
		return nil, nil
	}
	// A high reserves the winner before the sink. This is the first
	// unfenced write of the admitted Plan, even if another ID wins.
	// Recoveries only read. A supplement entered under a full admission.
	if choose {
		cleared, err := c.beforeWrite(ctx, true)
		if err != nil {
			return nil, err
		}
		if err := execution.EnterCommit(cleared, execution.SlotStageOutput); err != nil {
			return nil, err
		}
		ctx = cleared
	}
	ids, complete, err := c.ports.AlertWindows.SelectAlerts(ctx, w, offers, false)
	if err != nil {
		return nil, err
	}
	if !complete && c.ports.PassedPieces != nil {
		for _, o := range offers {
			if o.HighID != "" {
				continue
			}
			if w.Passed = c.ports.PassedPieces(ctx, slot, w.Plan); w.Passed != "" {
				ids, complete, err = c.ports.AlertWindows.SelectAlerts(ctx, w, offers, false)
				if err != nil {
					return nil, err
				}
			}
			break
		}
	}
	var wait map[execution.StateKeyIdentity]bool
	for i, offer := range offers {
		if offer.HighID != "" {
			if ids[i] != offer.HighID {
				delete(events, owners[i])
			}
			continue
		}
		if !complete {
			if wait == nil {
				wait = map[execution.StateKeyIdentity]bool{}
			}
			wait[owners[i]] = true
		}
		if !complete || ids[i] != "" {
			delete(events, owners[i])
		}
	}
	return wait, nil
}

// Confirmation follows the sink and precedes State. A second piece can
// clear a pending debounce count even when no active alert exists yet.
func (c *SlotExecutionCoordinator) confirmPieceAlerts(ctx context.Context, slot execution.SlotIdentity, due execution.DuePlan, accepted []execution.StateMutation, byState map[execution.StateKeyIdentity][]contract.TriggerEventV1) error {
	w, ok := alertWindow(slot, due)
	if !ok || c.ports.AlertWindows == nil {
		return nil
	}
	var ack []execution.AlertChoice
	for _, m := range accepted {
		for _, e := range byState[m.Identity] {
			if e.EventKind == contract.TriggerEventAbnormal && e.DedupeMD5 != "" && e.EvaluationTime == int64(w.At) {
				ack = append(ack, execution.AlertChoice{Fingerprint: e.DedupeMD5, HighID: e.EventID, AcknowledgeAt: e.RecordRef.SourceTime})
			}
		}
	}
	if len(ack) == 0 {
		return nil
	}
	cleared, err := c.beforeWrite(ctx, true)
	if err != nil {
		return err
	}
	_, _, err = c.ports.AlertWindows.SelectAlerts(cleared, w, ack, false)
	return err
}

// Seals are a write step of their own, including for an empty piece.
// A supplement has no Slot ledger and might have admitted no series.
func (c *SlotExecutionCoordinator) sealAlertPieces(ctx context.Context, req execution.SlotExecutionRequest, plans []execution.DuePlan) error {
	var cleared context.Context
	for _, due := range plans {
		w, ok := alertWindow(req.Contract.Slot, due)
		if !ok {
			continue
		}
		if cleared == nil {
			if slotWritesFrom(ctx) == nil {
				if err := c.ports.Admission.CheckOwnerFence(ctx, req.Contract, req.OwnerFence); err != nil {
					return err
				}
			}
			var err error
			cleared, err = c.beforeCrossPieceWrite(ctx)
			if err != nil {
				return err
			}
		}
		if _, _, err := c.ports.AlertWindows.SelectAlerts(cleared, w, nil, true); err != nil {
			return err
		}
	}
	return nil
}
