// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// Why an event written early for a realtime record is not the one its
// period's Slot wrote as the period closed (016 B5 section 3). The set is
// closed.
const (
	// RealtimeEarlyMismatchLatePoint: the record's point is not the one the
	// event was judged on - a point within the lateness changed the record.
	RealtimeEarlyMismatchLatePoint = "late_point_within_lateness"
	// RealtimeEarlyMismatchPeriodClosedPartial: the Plan read the period
	// PARTIAL, its Levels short of a provable trigger UNKNOWN, not NORMAL.
	RealtimeEarlyMismatchPeriodClosedPartial = "period_closed_partial"
	// RealtimeEarlyMismatchClosingNotAbnormal: the record closed without an
	// ABNORMAL event.
	RealtimeEarlyMismatchClosingNotAbnormal = "closing_not_abnormal"
	// RealtimeEarlyMismatchOther: ABNORMAL with another event id, the period
	// read whole and the point the same.
	RealtimeEarlyMismatchOther = "other"
)

// RealtimeEarlyMismatchReasons is the closed set above.
func RealtimeEarlyMismatchReasons() []string {
	return []string{RealtimeEarlyMismatchLatePoint, RealtimeEarlyMismatchPeriodClosedPartial,
		RealtimeEarlyMismatchClosingNotAbnormal, RealtimeEarlyMismatchOther}
}

// How a record an event was written early for was held against its
// record's closing event (016 B5 section 3). The set is closed.
const (
	// RealtimeEarlyMatched: the Slot wrote the same event as the period
	// closed.
	RealtimeEarlyMatched = "matched"
	// RealtimeEarlyMismatched: it wrote another, or none
	// (RealtimeEarlyMismatchReasons say why).
	RealtimeEarlyMismatched = "mismatched"
	// RealtimeEarlyResumed: not held - the Plan resumed series an earlier
	// attempt of the Slot applied, which send no event this attempt.
	RealtimeEarlyResumed = "resumed"
)

// RealtimeEarlyComparedResults is the closed set above.
func RealtimeEarlyComparedResults() []string {
	return []string{RealtimeEarlyMatched, RealtimeEarlyMismatched, RealtimeEarlyResumed}
}

// How a realtime point handed to the early writer went (016 B5 section 5):
// each point once. The set is closed.
const (
	// RealtimeEarlyFired: its record's ABNORMAL event was written early.
	RealtimeEarlyFired = "fired"
	// RealtimeEarlyDeferredOpenPeriod: a Level's result turns on how a
	// period before it closes, more of them are open than are judged, or
	// which are open is not known.
	RealtimeEarlyDeferredOpenPeriod = "deferred_open_period"
	// RealtimeEarlyNotAbnormal: every way the open periods may close gives
	// the record the same results, not ABNORMAL.
	RealtimeEarlyNotAbnormal = "not_abnormal"
	// RealtimeEarlyRefusedNoLease: the group's lease is not held here, is
	// past its deadline - nothing is read or written - or is too near it
	// for the write, which the sink deferred.
	RealtimeEarlyRefusedNoLease = "refused_no_lease"
	// RealtimeEarlyStateUnread: the series' State could not be read.
	RealtimeEarlyStateUnread = "state_unread"
	// RealtimeEarlyActivationNotSettled: the Plan's activation is not the
	// one its period's Slot is frozen with, or its forced warming is not
	// over: the Slot writes nothing for it, or no event.
	RealtimeEarlyActivationNotSettled = "activation_not_settled"
	// RealtimeEarlyPlanRevised: the point crossed the Levels of another
	// revision of the Plan than its period's Slot is frozen with.
	RealtimeEarlyPlanRevised = "plan_revised"
	// RealtimeEarlyDimensionsConflict: two labels of the point are one
	// dimension: no record says which series it is.
	RealtimeEarlyDimensionsConflict = "dimensions_conflict"
	// RealtimeEarlyJudgeFailed: the record could not be judged.
	RealtimeEarlyJudgeFailed = "judge_failed"
	// RealtimeEarlyWriteFailed: the sink refused the event or did not
	// acknowledge it, for anything but its lease.
	RealtimeEarlyWriteFailed = "write_failed"
	// RealtimeEarlyQueueFull: the point found the early queue full; it was
	// filed all the same, and its period's Slot judges it as it closes.
	RealtimeEarlyQueueFull = "queue_full"
)

// More ways a point handed to the early writer went (016 B5 4b).
const (
	// RealtimeEarlyNotAdmitted: the delivery of the point's period admits
	// no record of the point's series - its targets or groups as resolved
	// now leave it out - and its period's Slot writes nothing for it.
	RealtimeEarlyNotAdmitted = "not_admitted"
	// RealtimeEarlySlotApplied: the period's Slot applied the series, and
	// wrote its event, before the point was judged.
	RealtimeEarlySlotApplied = "slot_applied"
	// A previous crossing was already selected for this alert and period.
	RealtimeEarlySameAlert = "same_alert"
)

// Why a point the early writer counted judge_failed or refused_no_lease went so
// (alarmd_realtime_early_failures_total, 016 B5 section 9.5): which step of
// the judgement failed, as the judge names it, or how the lease refused the
// write. The sets are closed; an error that names no step is other.
const (
	// RealtimeEarlyCausePeriodSlot: the Slot of the point's period - its
	// frozen Plan - could not be read.
	RealtimeEarlyCausePeriodSlot = "period_slot"
	// RealtimeEarlyCauseDelivery: the point's record could not be delivered
	// as its period's Slot delivers it.
	RealtimeEarlyCauseDelivery = "delivery"
	// RealtimeEarlyCauseRevision: the Plan's revision could not be read
	// from its compiled Plan.
	RealtimeEarlyCauseRevision = "revision"
	// RealtimeEarlyCauseBindings: the delivery's bindings were not whole
	// for the Plan's queries.
	RealtimeEarlyCauseBindings = "bindings"
	// RealtimeEarlyCauseInputs: the record's inputs could not be built, or
	// were not whole.
	RealtimeEarlyCauseInputs = "inputs"
	// RealtimeEarlyCauseActivation: the Plan's activation could not be read.
	RealtimeEarlyCauseActivation = "activation"
	// RealtimeEarlyCauseStateItem: the series' State item could not be
	// formed.
	RealtimeEarlyCauseStateItem = "state_item"
	// RealtimeEarlyCauseEffectiveTime: the Plan's effective time facts could
	// not be prepared.
	RealtimeEarlyCauseEffectiveTime = "effective_time"
	// RealtimeEarlyCauseEvaluation: the evaluation could not be asked, or
	// came to no result the writer knows.
	RealtimeEarlyCauseEvaluation = "evaluation"
	// RealtimeEarlyCauseEvent: the ABNORMAL event could not be taken from
	// the evaluation.
	RealtimeEarlyCauseEvent = "event"
	// RealtimeEarlyCauseRecord: the point's record could not be formed by
	// its facts.
	RealtimeEarlyCauseRecord = "record"
	// RealtimeEarlyCauseVerdict: the judge answered a reason the writer does
	// not know, or neither an event nor a reason.
	RealtimeEarlyCauseVerdict = "verdict"
	// RealtimeEarlyCauseOther: an error that names none of the above.
	RealtimeEarlyCauseOther = "other"
	// RealtimeEarlyCauseNotHeld: the group's lease is not held here.
	RealtimeEarlyCauseNotHeld = "not_held"
	// RealtimeEarlyCauseConfirmRefused: the lease was past its deadline and
	// a confirmation did not move it on: the store refused it, capped it
	// short of now, or the lease cannot be confirmed.
	RealtimeEarlyCauseConfirmRefused = "confirm_refused"
	// RealtimeEarlyCauseSinkDeferred: the sink deferred the write, the lease
	// too near its deadline for the batch.
	RealtimeEarlyCauseSinkDeferred = "sink_deferred"
)

// RealtimeEarlyJudgeCauses is the closed set of why a point counted
// judge_failed went so.
func RealtimeEarlyJudgeCauses() []string {
	return []string{RealtimeEarlyCausePeriodSlot, RealtimeEarlyCauseDelivery, RealtimeEarlyCauseRevision, RealtimeEarlyCauseBindings,
		RealtimeEarlyCauseInputs, RealtimeEarlyCauseActivation, RealtimeEarlyCauseStateItem, RealtimeEarlyCauseEffectiveTime,
		RealtimeEarlyCauseEvaluation, RealtimeEarlyCauseEvent, RealtimeEarlyCauseRecord, RealtimeEarlyCauseVerdict,
		RealtimeEarlyCauseOther}
}

// RealtimeEarlyRefusalCauses is the closed set of why a point counted
// refused_no_lease went so.
func RealtimeEarlyRefusalCauses() []string {
	return []string{RealtimeEarlyCauseNotHeld, RealtimeEarlyCauseConfirmRefused, RealtimeEarlyCauseSinkDeferred}
}

// RealtimeEarlyFailureCells is every (result, cause) a point the early
// writer counted judge_failed or refused_no_lease is counted under.
func RealtimeEarlyFailureCells() [][2]string {
	cells := make([][2]string, 0, len(RealtimeEarlyJudgeCauses())+len(RealtimeEarlyRefusalCauses()))
	for _, cause := range RealtimeEarlyJudgeCauses() {
		cells = append(cells, [2]string{RealtimeEarlyJudgeFailed, cause})
	}
	for _, cause := range RealtimeEarlyRefusalCauses() {
		cells = append(cells, [2]string{RealtimeEarlyRefusedNoLease, cause})
	}
	return cells
}

// How an early judge came by the Slot of a point's period (016 B8 section 4a): read it from the store, or kept it
// from a point of the period before.
const (
	RealtimeEarlySlotRead = "read"
	RealtimeEarlySlotKept = "kept"
)

// RealtimeEarlySlotReadResults is the closed set above.
func RealtimeEarlySlotReadResults() []string {
	return []string{RealtimeEarlySlotRead, RealtimeEarlySlotKept}
}

// RealtimeEarlyPointResults is the closed set above.
func RealtimeEarlyPointResults() []string {
	return []string{RealtimeEarlyFired, RealtimeEarlyDeferredOpenPeriod, RealtimeEarlyNotAbnormal, RealtimeEarlyRefusedNoLease,
		RealtimeEarlyStateUnread, RealtimeEarlyActivationNotSettled, RealtimeEarlyPlanRevised, RealtimeEarlyDimensionsConflict,
		RealtimeEarlyJudgeFailed, RealtimeEarlyWriteFailed, RealtimeEarlyQueueFull, RealtimeEarlyNotAdmitted, RealtimeEarlySlotApplied, RealtimeEarlySameAlert}
}
