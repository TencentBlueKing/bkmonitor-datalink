// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package execution

import (
	"errors"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// ProgressSkipRefusal names the fact a pruned skip checked and found
// against it. The vocabulary is the observability one, so the store, the
// log line and the counter say the same word.
type ProgressSkipRefusal string

const (
	SkipRefusalProgressMissing ProgressSkipRefusal = observability.CursorRefusalProgressMissing
	SkipRefusalRangeInFlight   ProgressSkipRefusal = observability.CursorRefusalRangeInFlight
	SkipRefusalCursorMoved     ProgressSkipRefusal = observability.CursorRefusalCursorMoved
	SkipRefusalCASConflict     ProgressSkipRefusal = observability.CursorRefusalCASConflict
)

// ProgressSkipResult is what a pruned skip reports: the store's usual
// commit status, and for a conflict the one fact that refused it, so a
// conflict that keeps happening can be read instead of inferred.
type ProgressSkipResult struct {
	Status ProgressCommitStatus
	// Refusal is set only when Status is ProgressConflict.
	Refusal ProgressSkipRefusal
	// InFlightSlot is the evaluation time of the Slot found in flight, the
	// one a committed skip discarded with the pruned span. Zero when there
	// was none.
	InFlightSlot EvaluationTime
	// Missed is the missed rounds a committed skip dropped from the record:
	// their contracts went with the span. Nil when there were none.
	Missed *MissedRounds
}

// ProgressSkipPrunedRequest moves a Progress cursor that points into a part
// of the Schedule timeline that has been pruned to the earliest Slot the
// timeline still holds. The skipped span is recorded as a gap of kind
// GAP_SKIPPED with reason SCHEDULE_PRUNED, bounded by the old cursor; its
// Slot count is unknown because the segments that would have counted them
// are gone, so the gap is recorded as uncounted and carries where the cursor
// resumed instead of a number.
type ProgressSkipPrunedRequest struct {
	Identity         ProgressIdentity
	OwnerFence       OwnerFence
	ExpectedNextSlot EvaluationTime
	ResumeAt         EvaluationTime
	// Reason is the word the skip is recorded under: one of the forward-skip
	// reasons (ForwardSkipReasons), empty for SCHEDULE_PRUNED. The store
	// writes what it is given. It used to write SCHEDULE_PRUNED whatever the
	// caller had decided, so a PLAN_NOT_ACTIVE skip was persisted as retention
	// loss while the Worker that made it said otherwise.
	Reason ReasonCode
}

func (request ProgressSkipPrunedRequest) Validate() error {
	if request.Identity.QueryGroup == "" {
		return errors.New("alarmd execution: complete Progress identity is required")
	}
	if request.OwnerFence.QueryGroup != request.Identity.QueryGroup || request.OwnerFence.OwnerID == "" ||
		request.OwnerFence.OwnerEpoch == 0 || request.OwnerFence.LeaseToken == "" {
		return errors.New("alarmd execution: owner fence does not name the Progress owner")
	}
	if request.ExpectedNextSlot <= 0 || request.ResumeAt <= request.ExpectedNextSlot {
		return errors.New("alarmd execution: a pruned skip must resume after the cursor it skips from")
	}
	if request.Reason != "" && !forwardSkipReason(request.Reason) {
		return errors.New("alarmd execution: a forward skip must be recorded under a forward-skip reason")
	}
	return nil
}

// ForwardSkipReasons are the words a cursor moved forward past Slots nobody
// evaluated can be recorded under. Each sends a reader somewhere else:
// retention, the active set, a timeline that would not decode. All of them
// leave the Progress with no completion to anchor on (SkippedPrunedRange).
var ForwardSkipReasons = []ReasonCode{
	ReasonCode(contract.ReasonSchedulePruned), ReasonCode(contract.ReasonPlanNotActive),
	ReasonCode(contract.ReasonScheduleRepaired), ReasonCode(contract.ReasonScheduleReopened),
}

func forwardSkipReason(reason ReasonCode) bool {
	for _, known := range ForwardSkipReasons {
		if reason == known {
			return true
		}
	}
	return false
}

// SkipGap is the gap summary of a forward skip from cursor to resumeAt under
// reason, empty meaning SCHEDULE_PRUNED. Every forward skip has this one shape;
// only the reason differs, and it has to, because a reader asking "where did
// these rounds go" is sent to retention by SCHEDULE_PRUNED, to the active set
// by PLAN_NOT_ACTIVE, and to a timeline that would not decode by
// SCHEDULE_REPAIRED.
//
// Two things the shape has to say and one it must not. The span is real and
// known: every Slot from the old cursor up to the one the timeline still holds
// went unevaluated and will not be revisited. How many Slots that is, is not
// known and cannot become known -- for a pruned skip, the segments that would
// have counted them are the segments that were pruned.
//
// So Count is zero with Uncounted set, rather than one. Count means Slots in
// every other gap, and a 1 here was read as one Slot by everything that adds
// these up or compares them: an unknown number of object-windows that were
// never detected, reported as the smallest non-zero amount of them.
//
// resumeAt is carried as its own field rather than as LastSlot. It is not a
// Slot that was skipped -- it is the first one the timeline still holds and the
// Progress will evaluate it -- so putting it in LastSlot would both break the
// bound every other gap keeps (the last skipped Slot precedes the next one) and
// name a skipped Slot that was not skipped. Recorded separately, the extent is
// stated without the population being invented: the first skipped Slot is
// known, where the cursor landed is known, and how many lie between them is
// exactly what the pruned segments took with them.
func (request ProgressSkipPrunedRequest) SkipGap() *ProgressGapSummary {
	reason := request.Reason
	if reason == "" {
		reason = ReasonCode(contract.ReasonSchedulePruned)
	}
	return forwardSkipGap(reason, request.ExpectedNextSlot, request.ResumeAt)
}

func forwardSkipGap(reason ReasonCode, cursor, resumeAt EvaluationTime) *ProgressGapSummary {
	if resumeAt < cursor {
		resumeAt = cursor
	}
	return &ProgressGapSummary{
		Kind: CompletionGapSkipped, ReasonCode: reason,
		FirstSlot: cursor, LastSlot: cursor, ResumedAt: resumeAt, Uncounted: true,
	}
}

// SkippedPrunedRange reports whether the Progress currently sits on a forward
// skip: its last completion is the skip itself and no Slot has been completed
// since.
//
// Every forward skip counts. The question this answers is navigational - is
// there a completion to anchor the next Slot on - and a skip carries none
// whichever reason it holds. Reading only the pruned reason here would have
// the plan-not-active or the repaired skip anchor on a Slot that was never
// evaluated, and navigation would resume inside the stretch it just moved
// past - for the repaired one, inside Segments that no longer exist.
func (progress ScheduleProgress) SkippedPrunedRange() bool {
	if progress.LastCompletionKind != CompletionGapSkipped || progress.CurrentOrRecentGap == nil ||
		progress.CurrentOrRecentGap.Kind != CompletionGapSkipped {
		return false
	}
	// A completion since the skip: the skip writes no completion summary, so
	// one past its cursor is a Slot completed after it - a query-free one
	// whose Slot an earlier attempt had applied whole, which leaves the gap
	// as it was (the gap fold) and the kind GAP_SKIPPED.
	if completed := progress.lastCompletedSlot(); completed > progress.CurrentOrRecentGap.LastSlot {
		return false
	}
	return forwardSkipReason(progress.CurrentOrRecentGap.ReasonCode)
}

// ContinuityAnchor is the last Slot whose completion the Progress carries,
// from which the next continuous Slot is derived; ok is false when there is
// none and the persisted NextSlot stands on its own. A pruned skip has no
// anchor: the Slots before its cursor no longer exist on the timeline, so
// deriving a successor from them can only fail, and the cursor the skip set
// is authoritative until the first completion after it.
//
// The latest of the three facts that name a completed Slot: the last full
// one, the last one of the recent gap, and the one the last completion
// summary names. Every commit writes the summary at the Slot it completed,
// so after any commit the anchor is that Slot and its successor is the
// cursor the commit wrote. The other two move only with some completions: a
// query-free completion of a Slot an earlier attempt applied whole moves
// neither - it has no PRIMARY, and it is no gap - and with those two alone
// the anchor stayed one Slot behind the cursor, and every commit after it
// was refused as a conflict, for good.
func (progress ScheduleProgress) ContinuityAnchor() (EvaluationTime, bool) {
	if progress.SkippedPrunedRange() {
		return 0, false
	}
	completed := progress.LastFullSlot
	if progress.CurrentOrRecentGap != nil && progress.CurrentOrRecentGap.LastSlot > completed {
		completed = progress.CurrentOrRecentGap.LastSlot
	}
	if last := progress.lastCompletedSlot(); last > completed {
		completed = last
	}
	return completed, completed > 0
}

// lastCompletedSlot is the Slot the last completion summary names, zero
// when there is none or it is not before the cursor. A summary at or past
// the cursor names no Slot the cursor follows: a cursor derived from the
// other two facts alone, as builds before this one derived it, can stand at
// that Slot or before it, and the Slot is then due again. The other two
// facts are held before the cursor by Validate; the summary is not, and a
// record is not refused for it, so such a record reads as it did.
func (progress ScheduleProgress) lastCompletedSlot() EvaluationTime {
	if progress.LastCompletion == nil || progress.LastCompletion.Slot <= 0 || progress.LastCompletion.Slot >= progress.NextSlot {
		return 0
	}
	return progress.LastCompletion.Slot
}
