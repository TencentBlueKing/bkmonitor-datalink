// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

var (
	ErrScheduleFactsInvalid = errors.New("alarmd scheduler: frozen schedule facts are invalid")
	ErrProgressOffSchedule  = errors.New("alarmd scheduler: Progress next Slot is outside the frozen schedule")
	// ErrNoPlanDueInSegment is the segment holding the cursor's time and no
	// Plan being due at it, which is not the cursor being off the schedule.
	// The two shared one error until a Plan that left the activation and came
	// back had its missed Slots recorded as pruned by retention.
	ErrNoPlanDueInSegment            = errors.New("alarmd scheduler: frozen schedule holds the Slot but no Plan is due at it")
	ErrSlotContractDrift             = errors.New("alarmd scheduler: frozen Slot contract differs from requested facts")
	ErrSlotOwnershipChanged          = errors.New("alarmd scheduler: ownership changed while freezing Slot")
	ErrSnapshotRetentionInsufficient = errors.New("alarmd scheduler: Snapshot retention cannot cover recovery contract")
)

const slotFreezeFailureMessage = "alarmd scheduler: FreezeSlotContract failed"

// These concrete error types are the bounded cause classes exposed as
// error_type by the runtime logger. Error names the class, the control-plane
// stage that rejected the freeze and, when the underlying cause is one of the
// bounded control sentinels, that cause; free-text causes (corrupt payloads,
// compiler errors) stay out of the message. Unwrap preserves
// errors.Is/errors.As. Before, every class rendered the same bare message and
// the schedule_due line could not say why a Query Group was blocked.
type slotFreezeFailure struct{ err error }

func (err slotFreezeFailure) Unwrap() error { return err.err }

func (err slotFreezeFailure) message(class string) string {
	text := slotFreezeFailureMessage + " [class=" + class
	var classified *controlplane.FreezeSlotContractError
	if errors.As(err.err, &classified) && classified.Class != "" {
		text += " stage=" + string(classified.Class)
	}
	text += "]"
	if cause := boundedSlotFreezeCause(err.err); cause != "" {
		text += ": " + cause
	}
	return text
}

// boundedSlotFreezeCause returns the text of the control sentinel the freeze
// failure wraps, or "" when the cause is not one of the bounded sentinels.
func boundedSlotFreezeCause(err error) string {
	for _, sentinel := range []error{
		controlplane.ErrSnapshotUnavailable, controlplane.ErrScheduleUnavailable, controlplane.ErrCatalogObjectUnavailable,
	} {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return ""
}

type slotFreezeSnapshotUnavailableFailure struct{ slotFreezeFailure }

func (err *slotFreezeSnapshotUnavailableFailure) Error() string {
	return err.message("snapshot_unavailable")
}

type slotFreezeSnapshotCorruptFailure struct{ slotFreezeFailure }

func (err *slotFreezeSnapshotCorruptFailure) Error() string { return err.message("snapshot_corrupt") }

type slotFreezeScheduleUnavailableFailure struct{ slotFreezeFailure }

func (err *slotFreezeScheduleUnavailableFailure) Error() string {
	return err.message("schedule_unavailable")
}

type slotFreezeScheduleCorruptFailure struct{ slotFreezeFailure }

func (err *slotFreezeScheduleCorruptFailure) Error() string { return err.message("schedule_corrupt") }

type slotFreezeCatalogObjectUnavailableFailure struct{ slotFreezeFailure }

func (err *slotFreezeCatalogObjectUnavailableFailure) Error() string {
	return err.message("catalog_object_unavailable")
}

type slotFreezeScheduleReadFailure struct{ slotFreezeFailure }

func (err *slotFreezeScheduleReadFailure) Error() string { return err.message("schedule_read") }

type slotFreezeScheduleMismatchFailure struct{ slotFreezeFailure }

func (err *slotFreezeScheduleMismatchFailure) Error() string { return err.message("schedule_mismatch") }

type slotFreezeSnapshotReadFailure struct{ slotFreezeFailure }

func (err *slotFreezeSnapshotReadFailure) Error() string { return err.message("snapshot_read") }

type slotFreezePlanMaterializeFailure struct{ slotFreezeFailure }

func (err *slotFreezePlanMaterializeFailure) Error() string { return err.message("plan_materialize") }

type slotFreezeInputClosureFailure struct{ slotFreezeFailure }

func (err *slotFreezeInputClosureFailure) Error() string { return err.message("input_closure") }

type slotFreezeContractValidationFailure struct{ slotFreezeFailure }

func (err *slotFreezeContractValidationFailure) Error() string {
	return err.message("contract_validation")
}

type slotFreezeOtherFailure struct{ slotFreezeFailure }

func (err *slotFreezeOtherFailure) Error() string { return err.message("other") }

func classifySlotFreezeFailure(err error) error {
	failure := slotFreezeFailure{err: err}
	var corrupt *controlplane.PersistedSnapshotCorruptError
	var corruptSchedule *controlplane.DeterministicScheduleError
	var classified *controlplane.FreezeSlotContractError
	switch {
	case errors.As(err, &corrupt):
		return &slotFreezeSnapshotCorruptFailure{slotFreezeFailure: failure}
	case errors.Is(err, controlplane.ErrSnapshotUnavailable):
		return &slotFreezeSnapshotUnavailableFailure{slotFreezeFailure: failure}
	case errors.Is(err, controlplane.ErrScheduleUnavailable):
		return &slotFreezeScheduleUnavailableFailure{slotFreezeFailure: failure}
	case errors.As(err, &corruptSchedule):
		return &slotFreezeScheduleCorruptFailure{slotFreezeFailure: failure}
	case errors.Is(err, controlplane.ErrCatalogObjectUnavailable):
		return &slotFreezeCatalogObjectUnavailableFailure{slotFreezeFailure: failure}
	case errors.As(err, &classified):
		switch classified.Class {
		case controlplane.FreezeSlotFailureScheduleRead:
			return &slotFreezeScheduleReadFailure{slotFreezeFailure: failure}
		case controlplane.FreezeSlotFailureScheduleMismatch:
			return &slotFreezeScheduleMismatchFailure{slotFreezeFailure: failure}
		case controlplane.FreezeSlotFailureSnapshotRead:
			return &slotFreezeSnapshotReadFailure{slotFreezeFailure: failure}
		case controlplane.FreezeSlotFailurePlanMaterialize:
			return &slotFreezePlanMaterializeFailure{slotFreezeFailure: failure}
		case controlplane.FreezeSlotFailureInputClosure:
			return &slotFreezeInputClosureFailure{slotFreezeFailure: failure}
		case controlplane.FreezeSlotFailureContractValidation:
			return &slotFreezeContractValidationFailure{slotFreezeFailure: failure}
		}
		return &slotFreezeOtherFailure{slotFreezeFailure: failure}
	default:
		return &slotFreezeOtherFailure{slotFreezeFailure: failure}
	}
}

// There was an AssignmentReader interface here, and a ProductionSlotSource
// field holding one, so the source could read the Assignment record on its own.
// Nothing needs it any more: the fence check returns that record, and the one
// caller that used the separate read now takes both facts from the one script
// run. The interface is gone rather than left unused, because a dependency that
// only ever serves the slower path is how the slower path comes back - the
// LeaseStore comment on CheckFenceWithAssignment names the same hazard and
// keeps the merged call on the interface for the same reason.

type SlotCatalogReader interface {
	ReadInitialFrozenSchedule(context.Context, execution.QueryGroupIdentity) (execution.FrozenQueryGroupSchedule, error)
	ReadFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadSuccessorFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadScheduleRetirement(context.Context, execution.QueryGroupIdentity) (execution.EvaluationTime, bool, error)
	NextSlotAfter(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.EvaluationTime, error)
	FreezeSlotContract(context.Context, execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error)
	// ReadSegmentRepair says whether the Segment starting at segmentStart was
	// opened by the Control Leader in place of a timeline it could not carry
	// on, and how and when; false for every other Segment. It is how the source
	// tells the one jump navigation makes into such a Segment from the jumps of
	// the same shape that are not losses of this deployment's making (a
	// retirement's hole, a pruned prefix). In the interface rather than behind
	// a type assertion: a catalog that quietly did not answer it would leave
	// that jump unrecorded with every test green.
	ReadSegmentRepair(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.SegmentRepair, bool, error)
}

type ScheduleProgressReader interface {
	LoadProgress(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error)
}

// OwnerProgressReader is the optional read a Progress reader may offer the
// Query Group's owner: the record as the owner last read or wrote it under
// the fence it holds, instead of the key read again each round
// (progress.Store.LoadProgressFor). A reader without it is read with
// LoadProgress every round, which is the behaviour before the owner's record
// existed.
type OwnerProgressReader interface {
	LoadProgressFor(context.Context, execution.ProgressIdentity, execution.OwnerFence) (execution.ProgressLoadResult, error)
}

// PrunedCursorAdvancer is the optional write side a Progress reader may
// offer: moving a cursor that points into a pruned part of the timeline to
// the earliest retained Slot. A reader without it leaves such a cursor
// blocked, which is the behaviour before the advance existed.
type PrunedCursorAdvancer interface {
	SkipPrunedRange(context.Context, execution.ProgressSkipPrunedRequest) (execution.ProgressSkipResult, error)
}

// ProductionSlotSource is bound to one owned Query Group. It reads current
// control facts and returns one normal due Slot; it never executes queries,
type ProductionSlotSource struct {
	queryGroup                execution.QueryGroupIdentity
	workerID                  string
	session                   OwnerSession
	catalog                   SlotCatalogReader
	progress                  ScheduleProgressReader
	now                       func() time.Time
	recovery                  *RecoveryLimits
	terminalDelay             time.Duration
	queryReserve              time.Duration
	settlingWait              time.Duration
	snapshotRetention         time.Duration
	publicationDelayAllowance time.Duration
	observer                  observability.Observer
	// takeovers is when this process took Query Groups over (TakeoverClock),
	// shared by every source the process builds; nil keeps the distance rule
	// on every Slot, as before.
	takeovers *TakeoverClock
	// readHolds answers the Query Group's current read hold, which a Slot
	// frozen for the first time carries; nil holds none.
	readHolds ReadHolds
	// retirement reads what closing a retired Query Group's read hold at its
	// release needs (WithRetirementReader); nil reads it from the catalog.
	retirement RetirementReader
	// queryLatency is the Query Group's own reading of how long its query
	// takes (WithQueryLatency), and inheritedLatency the previous owner's as
	// the group's read-hold record keeps it (WithInheritedQueryLatency),
	// asked when there is no reading of its own; nil, or no reading from
	// either, falls back to RecoveryLimits.TakeoverDivertFloor.
	queryLatency     QueryLatency
	inheritedLatency QueryLatency
	// liveReserve is the runtime's measured post-query tail, the one access
	// cuts each read at (WithLiveReserve); nil judges by the frozen reserve.
	liveReserve *execution.LiveReserve
	// readinessDiverted is the evaluation time of the last Slot sent to
	// replay for starting too late (divertShortOfTime), so that a Slot
	// classified again is reported once. Slots are classified in evaluation
	// order, so the latest is all it keeps.
	readinessDiverted atomic.Int64
}

// QueryLatency answers how long a Query Group's query has taken, and false
// when there is no reading of it. The group's own (WithQueryLatency) answers
// true also with zero: the group was measured here, and its readings have
// all aged (lookback QueryDuration).
type QueryLatency func(execution.QueryGroupIdentity) (time.Duration, bool)

// WithQueryLatency lets the source judge whether a round taken over with
// little time left can still run, by the group's own query duration.
func WithQueryLatency(latency QueryLatency) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.queryLatency = latency
		return nil
	}
}

// WithInheritedQueryLatency lets the source judge a round of a group it has
// no reading of its own for - every group just taken over - by the reading
// its previous owner left in the group's read-hold record, before the
// fallback.
func WithInheritedQueryLatency(latency QueryLatency) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.inheritedLatency = latency
		return nil
	}
}

// WithLiveReserve gives the source the runtime's measured post-query tail,
// the same one access sizes each read's deadline from, so a round is judged
// short of time against the deadline its read will actually be cut at.
func WithLiveReserve(live *execution.LiveReserve) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.liveReserve = live
		return nil
	}
}

// ReadHolds answers a Query Group's current read hold: how much later than
// its schedule says a Slot of it frozen now is read and due
// (execution.FrozenExecutionContractRef.ReadHoldMillis).
type ReadHolds interface {
	ReadHold(execution.QueryGroupIdentity) time.Duration
}

// SlotReadHolds persists the hold for a newly frozen Slot, including a
// predecessor's completion deadline during a Plan's QG transition.
type SlotReadHolds interface {
	SlotReadHold(context.Context, execution.FrozenQueryGroupSchedule, execution.EvaluationTime, execution.OwnerFence) (time.Duration, error)
	// PeekSlotReadHold is the hold a Slot would be frozen with, asked
	// without freezing it: what an expired range compares its last Slot by.
	// In the interface rather than beside it, so an implementation cannot
	// leave the range freezing a Slot it only meant to ask about.
	PeekSlotReadHold(execution.FrozenQueryGroupSchedule, execution.EvaluationTime) (time.Duration, error)
}

// ErrReadHoldDegraded marks a read hold its Query Group could not prepare
// for a reason of the hold's own -- not ownership, not its record unread.
// The source does not refuse the Slot for it: SlotReadHold freezes the Slot
// with the hold the group last read, and the hold's owner counts it.
var ErrReadHoldDegraded = errors.New("alarmd scheduler: read hold degraded")

type ProductionSlotSourceOption func(*ProductionSlotSource) error

// RetireCloseCounter counts a retired Query Group's read hold closes, by
// where they were made (readhold.RetireCloseSites), and the closes that
// failed. The read holds a source is given count through it.
type RetireCloseCounter interface {
	RetireClosed(site string)
	RetireCloseFailed(err error)
}

// RetirementReader is what closing a retired, drained Query Group's read hold
// at its release reads: where it retired, and the Segment that ended there.
type RetirementReader interface {
	ReadScheduleRetirement(context.Context, execution.QueryGroupIdentity) (execution.EvaluationTime, bool, error)
	ReadFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
}

// WithRetirementReader has CloseRetiredReadHold read the retirement from
// reader rather than from the source's catalog. A catalog gated on the view a
// Slot executes from refuses every read for a Query Group the view no longer
// carries, which a drained, retired one does not by the time it is released:
// the close runs no Slot and executes nothing from the view, and reads the
// timeline its lease fences the write against.
func WithRetirementReader(reader RetirementReader) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.retirement = reader
		return nil
	}
}

// WithReadHolds lets the source freeze each new Slot with its Query Group's
// current read hold. A Slot begun before is resumed with the hold it was
// frozen with, whatever the Query Group's is now.
func WithReadHolds(holds ReadHolds) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.readHolds = holds
		return nil
	}
}

// readHoldMillis is the read hold a Slot at slot is frozen with: the one its
// unfinished projection was frozen with when it was begun before, so every
// freeze of it is the contract it began under, and the Query Group's current
// one otherwise.
func (source *ProductionSlotSource) readHoldMillis(progress *execution.ScheduleProgress, slot execution.EvaluationTime) int64 {
	if progress != nil && progress.UnfinishedSlot != nil && progress.UnfinishedSlot.Contract.Slot.EvaluationTime == slot {
		return progress.UnfinishedSlot.Contract.ReadHoldMillis
	}
	if source.readHolds == nil {
		return 0
	}
	hold := source.readHolds.ReadHold(source.queryGroup).Milliseconds()
	return min(max(hold, 0), execution.MaxReadHoldMillis)
}

func (source *ProductionSlotSource) slotReadHoldMillis(ctx context.Context, schedule execution.FrozenQueryGroupSchedule, progress *execution.ScheduleProgress, slot execution.EvaluationTime, fence execution.OwnerFence) (int64, error) {
	if progress != nil && progress.UnfinishedSlot != nil && progress.UnfinishedSlot.Contract.Slot.EvaluationTime == slot {
		return progress.UnfinishedSlot.Contract.ReadHoldMillis, nil
	}
	if holds, ok := source.readHolds.(SlotReadHolds); ok {
		hold, err := holds.SlotReadHold(ctx, schedule, slot, fence)
		if err != nil {
			return 0, err
		}
		if hold < 0 || hold.Milliseconds() > execution.MaxReadHoldMillis {
			return 0, ErrSlotContractDrift
		}
		return hold.Milliseconds(), nil
	}
	return source.readHoldMillis(progress, slot), nil
}

// peekSlotReadHoldMillis is the hold a later Slot would be frozen with,
// asked without freezing it. Freezing it to compare wrote the read hold
// record as in force from that Slot, and the Slots before it could no
// longer be written. An error refuses the question. The answer is only
// compared with a Slot's frozen hold, so a hold no Slot could be frozen
// with refuses the range by not matching it.
func (source *ProductionSlotSource) peekSlotReadHoldMillis(schedule execution.FrozenQueryGroupSchedule, slot execution.EvaluationTime) (int64, error) {
	if holds, ok := source.readHolds.(SlotReadHolds); ok {
		hold, err := holds.PeekSlotReadHold(schedule, slot)
		return hold.Milliseconds(), err
	}
	return source.readHoldMillis(nil, slot), nil
}

// PeekNextSlot is the Slot the Query Group's Runner runs next as its Progress stands, asked without running it: its
// Progress' next Slot, or - no Progress yet, a group new to the catalog - the first Slot its schedule holds, from its
// initial frozen schedule on through any segment holding none, as the Runner's first round takes it. A realtime group
// is held from it (016 B6). A schedule retired before its first Slot has none. Nothing is written.
func (source *ProductionSlotSource) PeekNextSlot(ctx context.Context) (execution.EvaluationTime, error) {
	identity := execution.ProgressIdentity{QueryGroup: source.queryGroup}
	load, err := source.progress.LoadProgress(ctx, identity)
	if err != nil {
		return 0, err
	}
	if err := load.Validate(identity); err != nil {
		return 0, err
	}
	if load.Status != execution.ProgressMissing {
		return load.Progress.NextSlot, nil
	}
	schedule, err := source.catalog.ReadInitialFrozenSchedule(ctx, source.queryGroup)
	if err != nil {
		return 0, err
	}
	_, next, retired, err := source.firstAvailableSchedule(ctx, schedule)
	if err != nil {
		return 0, err
	}
	if retired {
		return 0, ErrProgressOffSchedule
	}
	return next, nil
}

// PeekSlotContract is the contract the Slot at at would be frozen with now, asked without freezing it: the Slot's
// schedule and due Plans as its Runner reads them, its read hold peeked (peekSlotReadHoldMillis), and the contract
// the catalog seals from them - what a realtime group is held by ahead of its next Slot, and an early point judged by
// ahead of its own (016 B5, B6). Nothing is written: SlotReadHold would write the hold as in force from at, and the
// Slots before it could no longer be written. A Slot its schedule does not hold has none. A Slot already begun and
// left unfinished is peeked with the hold it began under (begunReadHoldMillis), as its Runner freezes it again.
func (source *ProductionSlotSource) PeekSlotContract(ctx context.Context, at execution.EvaluationTime) (execution.FrozenExecutionContractRef, error) {
	if source == nil || at <= 0 {
		return execution.FrozenExecutionContractRef{}, errors.New("alarmd scheduler: a peek is of one Slot of its Query Group")
	}
	schedule, err := source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, at)
	if err != nil {
		return execution.FrozenExecutionContractRef{}, err
	}
	if err := source.validateSchedule(schedule, at); err != nil {
		return execution.FrozenExecutionContractRef{}, err
	}
	duePlans := schedule.DuePlanRefs(at)
	if len(duePlans) == 0 {
		return execution.FrozenExecutionContractRef{}, ErrProgressOffSchedule
	}
	hold, begun, unread := source.begunReadHoldMillis(ctx, at)
	if !begun {
		if hold, err = source.peekSlotReadHoldMillis(schedule, at); err != nil {
			return execution.FrozenExecutionContractRef{}, errors.Join(err, unread)
		}
	}
	if hold < 0 || hold > execution.MaxReadHoldMillis {
		return execution.FrozenExecutionContractRef{}, ErrSlotContractDrift
	}
	request := execution.FreezeSlotContractRequest{
		QueryGroup: source.queryGroup, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, EvaluationTime: at, DuePlans: duePlans, ReadHoldMillis: hold,
	}
	// Sealed as a peek is, observing no freeze: a freeze reports the frozen Plan generation stage once a Slot, and
	// every realtime group's peeks would be read as Slots frozen. A catalog without that seal peeks none.
	peeker, seals := source.catalog.(ContractPeeker)
	if !seals {
		return execution.FrozenExecutionContractRef{}, errors.New("alarmd scheduler: the catalog seals no Slot contract without observing a freeze")
	}
	fact, err := peeker.PeekSlotContractFact(ctx, request)
	if err != nil {
		return execution.FrozenExecutionContractRef{}, err
	}
	if err := fact.Validate(request); err != nil {
		return execution.FrozenExecutionContractRef{}, fmt.Errorf("%w: %v", ErrSlotContractDrift, err)
	}
	if fact.Contract.SnapshotRevision != schedule.Segment.Publication.SnapshotRevision ||
		fact.Contract.QueryRevision != schedule.Segment.QueryRevision {
		return execution.FrozenExecutionContractRef{}, ErrSlotContractDrift
	}
	return fact.Contract, nil
}

// begunReadHoldMillis is the read hold the Slot at at began under, where the Query Group's Progress holds it begun and
// unfinished: the one its Runner freezes it with again (slotReadHoldMillis), asking the read holds nothing. The read
// holds of a process that took the group over in the middle of the Slot may not know the group until its next one, or
// be at another hold by then: a realtime group waiting on their answer would be held only once the Slot had ended
// unread. A Progress that cannot be read says so, and the Slot is taken as not begun.
func (source *ProductionSlotSource) begunReadHoldMillis(ctx context.Context, at execution.EvaluationTime) (int64, bool, error) {
	identity := execution.ProgressIdentity{QueryGroup: source.queryGroup}
	load, err := source.progress.LoadProgress(ctx, identity)
	if err == nil {
		err = load.Validate(identity)
	}
	if err != nil {
		return 0, false, err
	}
	if load.Progress == nil || load.Progress.UnfinishedSlot == nil || load.Progress.UnfinishedSlot.Contract.Slot.EvaluationTime != at {
		return 0, false, nil
	}
	return load.Progress.UnfinishedSlot.Contract.ReadHoldMillis, true, nil
}

// WithTakeoverClock lets the source tell a Slot due before this process took
// its Query Group over -- replayed within the replay age -- from one the
// Query Group fell behind on while held here, which the distance rule gives
// up on to keep it current. One clock per process, shared by every source:
// a Runner rebuilt here must find the moment its predecessor recorded.
func WithTakeoverClock(clock *TakeoverClock) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.takeovers = clock
		return nil
	}
}

// WithObserver lets the source report the facts it acts on itself, such
// as a cursor it advanced past a pruned range; without it those facts are
// not reported.
func WithObserver(observer observability.Observer) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		source.observer = observer
		return nil
	}
}

func WithRecoveryLimits(limits RecoveryLimits) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		if err := limits.Validate(); err != nil {
			return err
		}
		source.recovery = &limits
		source.terminalDelay = limits.RetryMaxDelay
		return nil
	}
}

func WithPostRecoveryTerminalDelay(delay time.Duration) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		if delay <= 0 {
			return ErrRecoveryLimitsInvalid
		}
		source.terminalDelay = delay
		return nil
	}
}

func WithQueryDeadlineReserve(reserve time.Duration) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		if reserve <= 0 {
			return ErrRecoveryLimitsInvalid
		}
		source.queryReserve = reserve
		return nil
	}
}

// WithSettlingWait gives the source the wait the deployment configures for
// data to land, which is access's MinReadyDelay. The source does not wait --
// it needs the number to tell a replay it could dispatch from one it could
// only dispatch and then abandon. Without it that check is not made, which is
// the behaviour before the check existed.
func WithSettlingWait(configured time.Duration) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		if configured <= 0 {
			return ErrRecoveryLimitsInvalid
		}
		source.settlingWait = configured
		return nil
	}
}

func WithSnapshotRetention(retention, publicationDelayAllowance time.Duration) ProductionSlotSourceOption {
	return func(source *ProductionSlotSource) error {
		if retention <= 0 || publicationDelayAllowance <= 0 || retention <= publicationDelayAllowance {
			return ErrSnapshotRetentionInsufficient
		}
		source.snapshotRetention = retention
		source.publicationDelayAllowance = publicationDelayAllowance
		return nil
	}
}

func NewProductionSlotSource(
	queryGroup execution.QueryGroupIdentity,
	workerID string,
	session OwnerSession,
	catalog SlotCatalogReader,
	progress ScheduleProgressReader,
	now func() time.Time,
	options ...ProductionSlotSourceOption,
) (*ProductionSlotSource, error) {
	if queryGroup == "" || workerID == "" || session == nil || catalog == nil || progress == nil || now == nil {
		return nil, errors.New("alarmd scheduler: complete production SlotSource dependencies are required")
	}
	source := &ProductionSlotSource{queryGroup: queryGroup, workerID: workerID,
		session: session, catalog: catalog, progress: progress, now: now}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("alarmd scheduler: nil production SlotSource option")
		}
		if err := option(source); err != nil {
			return nil, err
		}
	}
	// Recovery classification is not complete without the readiness number.
	// Deciding that a Slot may be replayed while unable to say whether it can
	// be read before the replay window closes is how a ten-second Slot came to
	// be dispatched, made to wait, and skipped for having waited. Required
	// here rather than defaulted, because a source built without it would
	// classify replays exactly as it did before the check existed and nothing
	// would report the omission.
	if source.recovery != nil && source.settlingWait <= 0 {
		return nil, fmt.Errorf("%w: recovery classification requires the settling wait", ErrRecoveryLimitsInvalid)
	}
	return source, nil
}

func (source *ProductionSlotSource) Next(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (frozen FrozenSlot, _ bool, _ SlotDueFacts, nextErr error) {
	// A timeline whose bytes do not decode blocks the source by that name
	// whichever read met it first. Navigation already said so; the
	// retirement check before it, the first Segment's read and the recovery
	// classification returned the failure raw, so for a Query Group with
	// Progress - nearly every one - the round failed unclassified and the
	// Worker never named it SCHEDULE_UNREADABLE, the word its registration
	// reports the timeline to the leader by. A timeline key that is not there
	// at all is blocked the same way, by SCHEDULE_MISSING.
	defer func() { nextErr = blockUndecodableTimeline(nextErr) }()
	if source == nil || queryGroup == "" || queryGroup != source.queryGroup {
		return FrozenSlot{}, false, SlotDueFacts{}, errors.New("alarmd scheduler: SlotSource Query Group mismatch")
	}
	if err := ctx.Err(); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	decision := "ownership"
	trace := observability.TraceFields{QueryGroupKey: string(queryGroup)}
	facts := observability.TargetFlowFacts{}
	if observability.TargetFlowEnabled(ctx) {
		defer func() { facts.Decision = decision; observability.EmitTargetFlow(ctx, "slot_selection", trace, facts) }()
	}
	at := source.now()
	if at.IsZero() {
		return FrozenSlot{}, false, SlotDueFacts{}, errors.New("alarmd scheduler: current time is required")
	}
	initialAssignment, initialFence, err := source.initialOwnership(ctx, at)
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	// The takeover is noted on the first round under a new owner epoch,
	// whatever that round finds: noted only when a Slot first came up past
	// its deadline, it would be the moment this owner first fell behind, and
	// the Slots it fell behind on itself would read as due before it.
	source.takeovers.Anchor(queryGroup, initialFence, at)
	decision = "progress_load"
	identity := execution.ProgressIdentity{QueryGroup: source.queryGroup}
	load, err := source.loadOwnedProgress(ctx, identity, initialFence)
	if err != nil {
		var deterministic interface{ DeterministicControlFact() }
		if errors.As(err, &deterministic) {
			return FrozenSlot{}, false, SlotDueFacts{}, &SourceBlockedError{Err: err}
		}
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	if err := load.Validate(identity); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	// The Slot navigated from this read carries which of the group's Plans
	// consumed their pieces' sources, as it said them, so the Slot reads no
	// Progress of its own to know (016 B9 6.1). A skip on the way keeps them
	// (progress.Store.SkipPrunedRange); a group without Progress consumed
	// none.
	consumed := &execution.PlansConsumed{Plans: []execution.PlanSourcesFrom{}}
	if load.Progress != nil {
		consumed.Plans = append(consumed.Plans, load.Progress.SourcesConsumed...)
	}
	defer func() {
		if nextErr == nil {
			frozen.SourcesConsumed = consumed
		}
	}()
	if load.Progress != nil && load.Progress.UnfinishedRange != nil {
		// A restored range is backlog by construction: its cursor is in the past,
		// so it is due now and carries no bound. This is the structural reason the
		// index cannot hold back recovery work.
		slot, due, err := source.resumeExpiredRange(ctx, *load.Progress.UnfinishedRange, initialAssignment, initialFence)
		return slot, due, SlotDueFacts{}, err
	}
	decision = "schedule_navigation"
	if load.Progress != nil {
		facts.NextSlot = int64(load.Progress.NextSlot)
		facts.LastFullSlot = int64(load.Progress.LastFullSlot)
	}
	var schedule execution.FrozenQueryGroupSchedule
	var nextSlot execution.EvaluationTime
	var missed *execution.MissedRounds
	if load.Status == execution.ProgressMissing {
		schedule, err = source.catalog.ReadInitialFrozenSchedule(ctx, source.queryGroup)
		if err == nil {
			var retired bool
			schedule, nextSlot, retired, err = source.firstAvailableSchedule(ctx, schedule)
			if retired {
				decision = "retired"
				source.prepareRetiredReadHold(ctx, initialFence, readhold.RetireCloseNext)
				return FrozenSlot{}, false, SlotDueFacts{Retired: true}, nil
			}
		}
	} else {
		retired, retirementErr := source.isRetiredBoundary(ctx, load.Progress.NextSlot)
		if retirementErr != nil {
			return FrozenSlot{}, false, SlotDueFacts{}, retirementErr
		}
		if retired {
			decision = "retired"
			source.prepareRetiredReadHold(ctx, initialFence, readhold.RetireCloseNext)
			return FrozenSlot{}, false, SlotDueFacts{Retired: true}, nil
		}
		// navigated is the Progress the Slot below was navigated from: the
		// loaded one, or the one a pruned advance left.
		navigated := *load.Progress
		schedule, nextSlot, err = source.nextSlotAfterProgress(ctx, navigated)
		if err != nil {
			resumed, advanced, advanceErr := source.advancePrunedCursor(ctx, navigated, initialFence, err)
			if advanceErr != nil {
				return FrozenSlot{}, false, SlotDueFacts{}, advanceErr
			}
			if advanced {
				retired, retirementErr := source.isRetiredBoundary(ctx, resumed.NextSlot)
				if retirementErr != nil {
					return FrozenSlot{}, false, SlotDueFacts{}, retirementErr
				}
				if retired {
					decision = "retired"
					source.prepareRetiredReadHold(ctx, initialFence, readhold.RetireCloseNext)
					return FrozenSlot{}, false, SlotDueFacts{Retired: true}, nil
				}
				navigated = resumed
				schedule, nextSlot, err = source.nextSlotAfterProgress(ctx, resumed)
			}
		}
		if err == nil {
			resumed, skipped, skipErr := source.skipIntoRepairedSegment(ctx, navigated, schedule, nextSlot, initialFence)
			if skipErr != nil {
				return FrozenSlot{}, false, SlotDueFacts{}, skipErr
			}
			if skipped {
				// What the store now holds: the Slot below is frozen against the
				// cursor the skip set, and nothing of the discarded one is
				// carried into its read hold or its range.
				load.Progress, navigated = &resumed, resumed
			}
		}
		missed = navigated.Missed
	}
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	if err := source.validateSchedule(schedule, nextSlot); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	if holds, ok := source.readHolds.(interface {
		PrepareSchedule(context.Context, execution.FrozenQueryGroupSchedule, execution.OwnerFence) error
	}); ok {
		if err := holds.PrepareSchedule(ctx, schedule, initialFence); err != nil && !errors.Is(err, ErrReadHoldDegraded) {
			return FrozenSlot{}, false, SlotDueFacts{}, &SourceRetryError{Err: err}
		}
	}
	decision = "schedule_validated"
	trace.EvaluationTime = int64(nextSlot)
	trace.SnapshotRevision = string(schedule.Segment.Publication.SnapshotRevision)
	trace.QueryRevision = string(schedule.Segment.QueryRevision)
	trace.ScheduleRevision = string(schedule.Segment.ScheduleRevision)
	trace.ScheduleSegmentStart = int64(schedule.Segment.Start)
	if observability.TargetFlowEnabled(ctx) {
		for i, plan := range schedule.Plans {
			if i >= 32 {
				break
			}
			pt := trace
			pt.StrategyID = plan.Identity.StrategyID
			observability.EmitTargetFlow(ctx, "plan_schedule_binding", pt, observability.TargetFlowFacts{BusinessID: plan.Identity.BusinessID, TenantID: plan.Identity.TenantID, PlansTruncated: len(schedule.Plans) > 32})
		}
	}
	duePlans := schedule.DuePlanRefs(nextSlot)
	if len(duePlans) == 0 {
		return FrozenSlot{}, false, SlotDueFacts{}, ErrProgressOffSchedule
	}
	// Derived here rather than at the cohort call below so the not-due return
	// below can carry it out. An empty due Plan set has already returned, so a
	// Slot that reaches this line always has an interval to report.
	dueInterval := minimumAlignedInterval(schedule, nextSlot)
	if dueAt := source.firstRoundAt(schedule, nextSlot, load.Progress); at.UnixMilli() < dueAt {
		decision = "future_slot"
		// The second before the one the round is due in, so the walk reaches
		// the Query Group ahead of it and the recovery queue starts it there.
		return FrozenSlot{}, false, SlotDueFacts{NotDueUntilUnix: dueAt/1000 - 1, DueAtUnixMilli: dueAt,
			NextSlotUnix: int64(nextSlot), IntervalSeconds: dueInterval}, nil
	}
	decision = "read_hold"
	hold, err := source.slotReadHoldMillis(ctx, schedule, load.Progress, nextSlot, initialFence)
	var awaiting *readhold.AwaitingPredecessorError
	if errors.As(err, &awaiting) {
		// Not frozen: the group waits on the Query Group a moved Plan left,
		// whose record is not closed yet, and reads it again at RetryAt.
		decision = "awaiting_predecessor"
		return FrozenSlot{}, false, SlotDueFacts{NotDueUntilUnix: (awaiting.RetryAt.UnixMilli() + 999) / 1000,
			NextSlotUnix: int64(nextSlot), IntervalSeconds: dueInterval, AwaitingPredecessor: awaiting}, nil
	}
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, &SourceRetryError{Err: err}
	}
	request := execution.FreezeSlotContractRequest{
		QueryGroup: source.queryGroup, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, EvaluationTime: nextSlot, DuePlans: duePlans,
		ReadHoldMillis: hold,
	}
	decision = "freeze"
	fact, err := source.catalog.FreezeSlotContract(ctx, request)
	if err != nil {
		if load.Progress != nil && load.Progress.UnfinishedSlot != nil {
			decision = "projection_fallback"
			// The cohort is set by slotFromProjection, from the schedule at the
			// projection's own Slot. It used to be set here instead, and only
			// when the projection still matched the current grid point -- so a
			// projection carried across a cutover, which is one of the reasons
			// a Slot is resumed at all, completed with no cohort and dropped
			// out of the counter read to decide whether that cohort completes.
			// Two derivations of one value, agreeing only in the case that
			// does not need either of them.
			slot, due, err := source.slotFromProjection(ctx, initialAssignment, initialFence, *load.Progress.UnfinishedSlot, at)
			return slot, due, SlotDueFacts{IntervalSeconds: dueInterval}, err
		}
		// The deadline the Slot would have been frozen with: its schedule's,
		// read hold later.
		deadline, deadlineErr := source.scheduleQueryDeadline(schedule, nextSlot)
		deadline += hold
		if deadlineErr != nil {
			return FrozenSlot{}, false, SlotDueFacts{}, deadlineErr
		}
		recoveryUntil, _, boundaryErr := source.recoveryBoundaries(deadline)
		if boundaryErr != nil {
			return FrozenSlot{}, false, SlotDueFacts{}, boundaryErr
		}
		var corrupt *controlplane.PersistedSnapshotCorruptError
		cause := classifySlotFreezeFailure(err)
		if at.UnixMilli() >= recoveryUntil && errors.Is(err, controlplane.ErrSnapshotUnavailable) {
			// The Slot is past its recovery window, so the worker finalizes it
			// query-free as SNAPSHOT_UNAVAILABLE without reading the Snapshot
			// (the finalization source decides on recovery_until alone). The
			// persisted Segment facts therefore identify the Slot on their own.
			// Without this a Query Group whose Progress cursor rests in a closed
			// Segment whose publication is no longer retained (Catalog TTL) could
			// never freeze that Slot, never advance and stayed blocked with
			// BLOCKED_EXACT_SET_UNAVAILABLE on every attempt.
			decision = "snapshot_unavailable_finalization"
			slot, due, finalizeErr := source.snapshotUnavailableSlot(ctx, schedule, nextSlot, duePlans, deadline, hold, recoveryUntil, initialAssignment, initialFence, at)
			return slot, due, SlotDueFacts{IntervalSeconds: dueInterval}, finalizeErr
		}
		if errors.As(err, &corrupt) || at.UnixMilli() >= recoveryUntil {
			return FrozenSlot{}, false, SlotDueFacts{}, &SourceBlockedError{Err: cause}
		}
		return FrozenSlot{}, false, SlotDueFacts{}, &SourceRetryError{Err: cause}
	}
	decision = "frozen_contract_validate"
	if err := fact.Validate(request); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, fmt.Errorf("%w: %v", ErrSlotContractDrift, err)
	}
	if fact.Contract.SnapshotRevision != schedule.Segment.Publication.SnapshotRevision ||
		fact.Contract.QueryRevision != schedule.Segment.QueryRevision {
		return FrozenSlot{}, false, SlotDueFacts{}, ErrSlotContractDrift
	}
	targets, queryDeadline, err := frozenSlotExecutionFacts(fact)
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	recoveryUntil, keepUntil, err := source.recoveryBoundaries(queryDeadline)
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	if err := source.validateSnapshotRetention(fact.Contract.Slot.EvaluationTime, queryDeadline); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	operation, recovery, err := source.classifyRecoveryOf(ctx, fact.Contract.Slot.EvaluationTime, queryDeadline, slotConsumers(fact),
		fact.Contract.ReadHoldMillis, at, initialFence)
	if err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	// The Slot is dispatched under the ownership this round opened with. Its
	// first write -- BeginSlot or BeginRange -- runs the full fence in its own
	// script, so a lease lost since then is refused there, at the write, and
	// nothing before it is a side effect (A1.2).
	currentAssignment, currentFence := initialAssignment, initialFence
	slot := FrozenSlot{
		Contract:                       fact.Contract,
		ShortPeriodCohort:              shortPeriodCohortForInterval(dueInterval),
		DuePlanTargets:                 targets.Clone(),
		EarliestQueryDeadlineUnixMilli: queryDeadline,
		RecoveryUntilUnixMilli:         recoveryUntil,
		KeepUntilUnixMilli:             keepUntil,
		Dispatch: SlotDispatchContext{Operation: operation, OwnerFence: currentFence,
			AssignmentGeneration: currentAssignment.AssignmentGeneration, ContentScope: declaredContentScope(schedule.Segment),
			SegmentSkip: currentAssignment.SegmentSkip, SegmentSkipNoData: currentAssignment.SegmentSkipNoData},
		ExpectedNextSlot: nextSlot,
		Recovery:         recovery,
		FollowingSlot:    followingSlot(schedule, nextSlot),
		Missed:           missed,
		TriggerWindow:    longestTriggerWindow(fact.DuePlans),
	}
	if queryCooldownHeld(ctx) && at.UnixMilli() < recoveryUntil {
		// While the pool holds the Query Group and before the Slot's recovery
		// bound, a Slot past its distance (or its wait) is the hold's to keep,
		// not to give up: no range is built - built here, one step a grid
		// point, the Runner let each go - and no gate refusal is reported, the
		// pool and the COOLING schedule already saying why the group is behind.
		// The Runner holds the Slot (heldPastDistance); when the cooldown ends
		// the hold is over and the range below closes the run at once. At the
		// recovery bound the range's age branch is built as before.
	} else if load.Progress != nil && load.Progress.NextSlot == nextSlot && load.Progress.UnfinishedSlot == nil &&
		ctx.Value(rangeFlightContextKey{}) == queryGroup && recovery.Disposition == ReplayExpired {
		outcome := refusedRange(observability.RangeGateApplied)
		if rangeSlot, refusal, rangeErr := source.buildExpiredRange(ctx, slot, schedule, at); rangeErr != nil {
			return FrozenSlot{}, false, SlotDueFacts{}, rangeErr
		} else if refusal.word != "" {
			outcome = refusal
		} else if !rangeFitsProgress(*load.Progress, rangeSlot.ExpiredRange) {
			// The builder sealed a proof and this round cannot store it beside
			// the Progress record. Same word the builder uses when the seal
			// itself refuses the size, because to a reader they are one
			// situation: the range that would catch this Query Group up does
			// not fit in what carries it.
			outcome = refusedRange(observability.RangeGateProofTooLarge)
		} else {
			slot = rangeSlot
		}
		source.observeRangeGate(ctx, fact.Contract.Slot.EvaluationTime, outcome, load, nextSlot)
	} else if recovery.Disposition == ReplayExpired {
		// The Slot is being given up on and the one path that could catch the
		// Query Group up was not taken. Which of the gate's conditions refused
		// it is a local of this comparison and is kept nowhere: a Query Group
		// shedding a Slot every round reports GAP_SKIPPED and nothing about
		// why it never catches up, and four Query Groups sat at a constant
		// four Slots behind for hours with no reading that could name the
		// reason.
		source.observeRangeGate(ctx, fact.Contract.Slot.EvaluationTime,
			refusedRange(rangeGateRefusal(source, load, nextSlot, ctx, queryGroup)), load, nextSlot)
	}
	if err := slot.Validate(queryGroup); err != nil {
		return FrozenSlot{}, false, SlotDueFacts{}, err
	}
	decision = "selected"
	trace.OwnerID = currentFence.OwnerID
	trace.OwnerEpoch = currentFence.OwnerEpoch
	return slot, true, SlotDueFacts{IntervalSeconds: dueInterval}, nil
}

// scheduleQueryDeadline and recoveryBoundaries are the scheduler's half of
// one shared decision: the Control Leader prunes a closed Schedule Segment
// only when the same functions say no Slot in it is read anymore, so the
// arithmetic lives in execution and is called from both sides rather than
// written twice.
func (source *ProductionSlotSource) scheduleQueryDeadline(schedule execution.FrozenQueryGroupSchedule, slot execution.EvaluationTime) (int64, error) {
	deadline, err := execution.SlotQueryDeadlineUnixMilli(schedule, slot, source.queryReserve)
	switch {
	case errors.Is(err, execution.ErrSlotRetentionInvalid):
		return 0, ErrRecoveryLimitsInvalid
	case errors.Is(err, execution.ErrSlotDeadlineDrift):
		return 0, ErrSlotContractDrift
	case err != nil:
		return 0, err
	}
	return deadline, nil
}

// minimumAlignedInterval is the shortest evaluation interval among the Plans
// due at this Slot. The cohort is one reading of it and the due index is
// another, so it is derived once rather than twice from the same Plan walk.
func minimumAlignedInterval(schedule execution.FrozenQueryGroupSchedule, slot execution.EvaluationTime) int64 {
	minimum := int64(0)
	for _, plan := range schedule.Plans {
		if plan.Spec.IsAligned(slot) && (minimum == 0 || plan.Spec.EvaluationIntervalSeconds < minimum) {
			minimum = plan.Spec.EvaluationIntervalSeconds
		}
	}
	return minimum
}

// One QG Slot receives at most one cohort, including mixed-cadence due sets.
func shortPeriodCohort(schedule execution.FrozenQueryGroupSchedule, slot execution.EvaluationTime) string {
	return shortPeriodCohortForInterval(minimumAlignedInterval(schedule, slot))
}

// cohortForSlot is the short-period cohort of a Slot the source did not build
// from a schedule it was already holding.
//
// A Slot resumed from an unfinished projection is the same Slot it was before
// the process restarted or the owner changed, and it belongs to the same
// cohort. It used to carry none, so its completion never reached
// short_period_completion_total -- and what that counter is read for is
// exactly whether the short-period cohorts are completing, which makes the
// resumed rounds the ones most worth counting.
//
// Best effort on purpose. The cohort is a label on an observation and decides
// nothing; a Slot must not fail to resume because the schedule under it could
// not be read, which is a state a resumed Slot is more likely to be in than
// any other.
// declaredContentScope is the content a Slot frozen from the Segment
// declares to its fenced writes (decision-016): the Segment's ObjectDigest
// while the Segment is the open one, nothing once it is closed.
//
// The content scope guards one thing: a worker whose view of the timeline
// is behind, executing a Slot under a Segment it still believes open when
// the leader has since cut a new one. Such a Slot declares the old content
// and the record, which by then names the new, refuses it. A Slot under a
// Segment the worker itself knows to be closed is not that: it is a replay
// of a time the closed Segment covered, executed under the content that
// governed that time, which is what the timeline is for -- a recovery walks
// old Segments for hours after a publication. Declaring the old content
// there would have the record refuse every replay once the change took
// effect, and the Query Group would never catch up. Replays run under the
// lease alone, as they always have.
func declaredContentScope(segment execution.ScheduleSegmentFact) string {
	return segment.DeclaredContentScope()
}

// projectionContentScope is declaredContentScope for a Slot rebuilt from
// its persisted projection: the content the first attempt froze under, if
// the live timeline still has that Segment open with that content; nothing
// otherwise, including when the timeline cannot be read -- a retry that
// cannot tell is a replay under the lease alone, never a declared write on
// content it cannot vouch for.
func (source *ProductionSlotSource) projectionContentScope(ctx context.Context, projection execution.UnfinishedSlotProjection) string {
	if projection.ContentScope == "" {
		return ""
	}
	schedule, err := source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, projection.Contract.Slot.EvaluationTime)
	if err != nil || schedule.Segment.End != nil || string(schedule.Segment.ObjectDigest) != projection.ContentScope {
		return ""
	}
	return projection.ContentScope
}

func (source *ProductionSlotSource) cohortForSlot(ctx context.Context, slot execution.EvaluationTime) string {
	schedule, err := source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, slot)
	if err != nil {
		return ""
	}
	// No separate validity check on the schedule: a Plan whose spec does not
	// validate contributes no interval, because IsAligned validates it, so a
	// malformed schedule already yields no cohort. A second guard in front of
	// that one would be a branch nothing can reach and no test could tell from
	// its absence.
	return shortPeriodCohort(schedule, slot)
}

// followingSlot is the Slot schedule has after at, zero when its Segment
// ends first.
func followingSlot(schedule execution.FrozenQueryGroupSchedule, at execution.EvaluationTime) execution.EvaluationTime {
	if next, ok := schedule.NextSlotAfter(at); ok {
		return next
	}
	return 0
}

// ShortPeriodCohortForInterval names the cohort of an evaluation interval as
// the dispatcher labels its queue decisions: the three short cohorts by
// name, "60s" for one minute, "other" for any other interval, "unknown" for
// none. One minute has a cohort of its own because the single-strategy
// limit is judged on it, and folded into other it could not be read apart
// from the longer periods.
func ShortPeriodCohortForInterval(interval int64) string {
	if interval <= 0 {
		return "unknown"
	}
	if cohort := shortPeriodCohortForInterval(interval); cohort != "" {
		return cohort
	}
	if interval == 60 {
		return "60s"
	}
	return "other"
}

func shortPeriodCohortForInterval(minimum int64) string {
	// 30 belongs here for the same reason 10 and 15 do: its completion deadline
	// is thirty seconds. It reaches that by the offset defaulting to the
	// interval, which makes its deadline exactly one interval wide - less
	// headroom than either of the others, not more.
	switch minimum {
	case 10:
		return "10s"
	case 15:
		return "15s"
	case 30:
		return "30s"
	default:
		return ""
	}
}

func (source *ProductionSlotSource) slotFromProjection(
	ctx context.Context,
	initialAssignment ownership.AssignmentRecord,
	initialFence execution.OwnerFence,
	projection execution.UnfinishedSlotProjection,
	at time.Time,
) (FrozenSlot, bool, error) {
	if err := projection.Validate(); err != nil || projection.Contract.Slot.QueryGroup != source.queryGroup {
		if err == nil {
			err = ErrSlotContractDrift
		}
		return FrozenSlot{}, false, &SourceBlockedError{Err: err}
	}
	recoveryUntil, _, err := source.recoveryBoundaries(projection.EarliestQueryDeadlineUnixMilli)
	if err != nil || projection.KeepUntilUnixMilli <= recoveryUntil {
		return FrozenSlot{}, false, &SourceBlockedError{Err: ErrSlotContractDrift}
	}
	operation, recovery, err := source.classifyRecovery(ctx, projection.Contract.Slot.EvaluationTime, projection.EarliestQueryDeadlineUnixMilli,
		projection.Contract.ReadHoldMillis, at, initialFence)
	if err != nil {
		return FrozenSlot{}, false, err
	}
	// The Slot is dispatched under the ownership this round opened with. Its
	// first write -- BeginSlot or BeginRange -- runs the full fence in its own
	// script, so a lease lost since then is refused there, at the write, and
	// nothing before it is a side effect (A1.2).
	currentAssignment, currentFence := initialAssignment, initialFence
	slot := FrozenSlot{
		Contract: projection.Contract, DuePlanTargets: projection.DuePlanTargets.Clone(),
		EarliestQueryDeadlineUnixMilli: projection.EarliestQueryDeadlineUnixMilli,
		RecoveryUntilUnixMilli:         recoveryUntil, KeepUntilUnixMilli: projection.KeepUntilUnixMilli,
		// The content the first attempt froze under, from the projection it
		// wrote down, declared only while that Segment is still the open one:
		// a retry of a Slot the timeline has since moved past is a replay,
		// and replays declare nothing (declaredContentScope).
		Dispatch: SlotDispatchContext{Operation: operation, OwnerFence: currentFence,
			AssignmentGeneration: currentAssignment.AssignmentGeneration,
			ContentScope:         source.projectionContentScope(ctx, projection), SegmentSkip: currentAssignment.SegmentSkip,
			SegmentSkipNoData: currentAssignment.SegmentSkipNoData},
		ExpectedNextSlot: projection.Contract.Slot.EvaluationTime, Recovery: recovery,
		ShortPeriodCohort: source.cohortForSlot(ctx, projection.Contract.Slot.EvaluationTime),
	}
	if err := slot.Validate(source.queryGroup); err != nil {
		return FrozenSlot{}, false, &SourceBlockedError{Err: err}
	}
	return slot, true, nil
}

// snapshotUnavailableSlot builds the Slot of a due grid point whose Segment
// Snapshot publication can no longer be read and whose recovery window has
// passed. The contract carries the persisted Segment facts and a due Plan set
// digest derived from the Segment and the due Plan schedule references, so the
// same Slot always yields the same contract. The worker finalizes it
// query-free as SNAPSHOT_UNAVAILABLE and advances Progress.
func (source *ProductionSlotSource) snapshotUnavailableSlot(
	ctx context.Context,
	schedule execution.FrozenQueryGroupSchedule,
	nextSlot execution.EvaluationTime,
	duePlans []execution.FrozenPlanScheduleRef,
	deadline int64,
	hold int64,
	recoveryUntil int64,
	initialAssignment ownership.AssignmentRecord,
	initialFence execution.OwnerFence,
	at time.Time,
) (FrozenSlot, bool, error) {
	_, keepUntil, err := source.recoveryBoundaries(deadline)
	if err != nil {
		return FrozenSlot{}, false, err
	}
	digest, err := execution.DeriveSnapshotUnavailableDuePlanSetDigest(schedule.Segment, nextSlot, duePlans)
	if err != nil {
		return FrozenSlot{}, false, &SourceBlockedError{Err: err}
	}
	targets := execution.FrozenDuePlanTargets{DuePlanSetDigest: digest, Plans: make([]execution.PlanKey, len(duePlans))}
	for index, due := range duePlans {
		targets.Plans[index] = due.Key()
	}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: source.queryGroup, EvaluationTime: nextSlot},
		SnapshotRevision: schedule.Segment.Publication.SnapshotRevision, QueryRevision: schedule.Segment.QueryRevision,
		ScheduleRevision: schedule.Segment.ScheduleRevision, ScheduleSegmentStart: schedule.Segment.Start,
		DuePlanSetDigest: digest, ReadHoldMillis: hold,
	}
	if err := source.validateSnapshotRetention(nextSlot, deadline); err != nil {
		return FrozenSlot{}, false, err
	}
	operation, recovery, err := source.classifyRecovery(ctx, nextSlot, deadline, hold, at, initialFence)
	if err != nil {
		return FrozenSlot{}, false, err
	}
	// The Slot is dispatched under the ownership this round opened with. Its
	// first write -- BeginSlot or BeginRange -- runs the full fence in its own
	// script, so a lease lost since then is refused there, at the write, and
	// nothing before it is a side effect (A1.2).
	currentAssignment, currentFence := initialAssignment, initialFence
	slot := FrozenSlot{
		Contract:                       contractRef,
		ShortPeriodCohort:              shortPeriodCohort(schedule, nextSlot),
		DuePlanTargets:                 targets,
		EarliestQueryDeadlineUnixMilli: deadline,
		RecoveryUntilUnixMilli:         recoveryUntil,
		KeepUntilUnixMilli:             keepUntil,
		Dispatch: SlotDispatchContext{Operation: operation, OwnerFence: currentFence,
			AssignmentGeneration: currentAssignment.AssignmentGeneration, ContentScope: declaredContentScope(schedule.Segment),
			SegmentSkip: currentAssignment.SegmentSkip, SegmentSkipNoData: currentAssignment.SegmentSkipNoData},
		ExpectedNextSlot: nextSlot,
		Recovery:         recovery,
		FollowingSlot:    followingSlot(schedule, nextSlot),
	}
	if err := slot.Validate(source.queryGroup); err != nil {
		return FrozenSlot{}, false, &SourceBlockedError{Err: err}
	}
	return slot, true, nil
}

func (source *ProductionSlotSource) recoveryBoundaries(deadline int64) (int64, int64, error) {
	if source.recovery == nil {
		return 0, 0, ErrRecoveryLimitsInvalid
	}
	recoveryUntil, keepUntil, err := execution.SlotRecoveryBoundaries(deadline, source.recovery.MaxReplayAge, source.terminalDelay)
	if err != nil {
		return 0, 0, ErrRecoveryLimitsInvalid
	}
	return recoveryUntil, keepUntil, nil
}

func (source *ProductionSlotSource) validateSnapshotRetention(
	evaluationTime execution.EvaluationTime,
	queryDeadline int64,
) error {
	if source.snapshotRetention == 0 {
		return nil
	}
	deadlineOffset := time.Duration(queryDeadline-int64(evaluationTime)*1000) * time.Millisecond
	required := source.publicationDelayAllowance + deadlineOffset + source.recovery.MaxReplayAge + source.terminalDelay
	if deadlineOffset <= 0 || required <= 0 || source.snapshotRetention < required {
		return ErrSnapshotRetentionInsufficient
	}
	return nil
}

// classifyRecovery decides whether a Slot past its deadline is replayed or
// given up on. Past the replay age every Slot is given up on. Inside it, a
// Slot evaluated before this process took the Query Group over
// (TakeoverClock, under the owner fence this round holds) is replayed: nobody
// here could have run it, and a rollout's handover made every short-period
// Query Group of a restarted replica miss one or more. It is the evaluation
// time that is compared, not when the Slot became ready, so one evaluated
// just before the takeover and ready after it is replayed too if it falls
// behind: lenient, and bounded by the replay age. The distance rule is for the
// Slots a Query Group fell behind on while held here, and gives the old
// ones up so it stays current.
func (source *ProductionSlotSource) classifyRecovery(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	deadline int64,
	hold int64,
	at time.Time,
	fence execution.OwnerFence,
) (execution.Operation, SlotRecoveryFacts, error) {
	return source.classifyRecoveryOf(ctx, evaluationTime, deadline, nil, hold, at, fence)
}

// classifyRecoveryOf is classifyRecovery for a Slot whose consumers are
// known. The Slot's recovery - whether it is live, replayed or given up on -
// stays on the frozen deadline: that is the contract the Slot was frozen
// under, and what its replay age and retention are counted from. Only the
// decision to send a live round to replay before it starts is judged against
// the deadline its read will be cut at (divertDeadline), which the measured
// post-query tail can bring earlier than the frozen one.
func (source *ProductionSlotSource) classifyRecoveryOf(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	deadline int64,
	consumers []execution.DataRequirementConsumer,
	hold int64,
	at time.Time,
	fence execution.OwnerFence,
) (execution.Operation, SlotRecoveryFacts, error) {
	if source.recovery == nil {
		return execution.OperationNormal, SlotRecoveryFacts{}, nil
	}
	if deadline <= 0 {
		return "", SlotRecoveryFacts{}, ErrSlotContractDrift
	}
	takenOver := source.takeovers.Anchor(source.queryGroup, fence, at)
	// Not for a Query Group the degraded pool holds (withQueryCooldownHeld):
	// its replay could not run, and the pool gives its Slots up for distance
	// as it always did.
	beforeTakeover := !takenOver.IsZero() && time.Unix(int64(evaluationTime), 0).Before(takenOver) && !queryCooldownHeld(ctx)
	if at.UnixMilli() < deadline {
		live := source.divertDeadline(deadline, consumers, at)
		held := queryCooldownHeld(ctx)
		if !held {
			if diverted, facts := source.divertShortOfTime(ctx, evaluationTime, live, at, takenOver, beforeTakeover); diverted {
				return execution.OperationReplay, facts, nil
			}
		}
		decision := source.divertDecision(evaluationTime, deadline, live, at, held)
		return execution.OperationNormal, SlotRecoveryFacts{Disposition: ReplayLive, RecheckAtUnixMilli: deadline, Decision: &decision}, nil
	}
	age := at.Sub(time.UnixMilli(deadline))
	if age >= source.recovery.MaxReplayAge {
		aged := SlotRecoveryFacts{
			Disposition: ReplayExpired,
			Reason:      ReplayExpiredByAge,
			Distance:    1,
			Age:         age,
		}
		aged = pooledExpiry(ctx, source.expiryDecided(aged, evaluationTime, at))
		source.observeReplayExpiry(ctx, evaluationTime, aged)
		if beforeTakeover {
			source.observeReplayTakeover(ctx, evaluationTime, observability.ReplayTakeoverAgeExceeded, age, at.Sub(takenOver))
		}
		return execution.OperationNormal, aged, nil
	}
	distance, recheckAt, err := source.replayDistance(ctx, evaluationTime, hold, at)
	if err != nil {
		return "", SlotRecoveryFacts{}, err
	}
	facts := SlotRecoveryFacts{Disposition: ReplayEligible, Distance: distance, Age: age, RecheckAtUnixMilli: recheckAt}
	if beforeTakeover {
		source.observeReplayTakeover(ctx, evaluationTime, observability.ReplayTakeoverReplayed, age, at.Sub(takenOver))
		return execution.OperationReplay, facts, nil
	}
	// The contradiction is decided before the distance, and the order is the
	// meaning. Both can be true of the same Slot, and they are not two ways of
	// saying one thing: distance says the Query Group fell behind and the gap
	// is accepted, the contradiction says two rules were derived from settings
	// that disagree and somebody can fix it. Deciding distance first hides the
	// second inside the first exactly when it is permanent -- a Query Group
	// held past its own window on every Slot is always also too far by the
	// time anyone looks, so it reports the accepted gap forever and the
	// fixable defect is never once named.
	expired, err := source.replayWaitOutlastsDistance(ctx, evaluationTime, deadline, hold, &facts)
	if err != nil {
		return "", SlotRecoveryFacts{}, err
	}
	// An expiry the pool's hold keeps is decided and not reported: the Runner
	// holds the Slot rather than giving it up, and it is reported once, when
	// it is (heldPastDistance). Reported every time it was decided, a held
	// Slot counted an expiry a grid point.
	if expired {
		facts = pooledExpiry(ctx, source.expiryDecided(facts, evaluationTime, at))
		if !queryCooldownHeld(ctx) {
			source.observeReplayExpiry(ctx, evaluationTime, facts)
		}
		return execution.OperationNormal, facts, nil
	}
	if distance > source.recovery.MaxReplaySlots {
		facts.Disposition = ReplayExpired
		facts.Reason = ReplayExpiredByDistance
		facts = pooledExpiry(ctx, source.expiryDecided(facts, evaluationTime, at))
		if !queryCooldownHeld(ctx) {
			source.observeReplayExpiry(ctx, evaluationTime, facts)
		}
		return execution.OperationNormal, facts, nil
	}
	return execution.OperationReplay, facts, nil
}

// expiryDecided records, on an expiry, the values it was decided against:
// the decision instant less the Slot's evaluation time, on the clock the age
// and distance rules read, and the two limits they were compared with. Taken
// here, at the decision, so the slot_skipped line of the Slot reports what
// was compared rather than a later recomputation.
func (source *ProductionSlotSource) expiryDecided(facts SlotRecoveryFacts, evaluationTime execution.EvaluationTime, at time.Time) SlotRecoveryFacts {
	facts.SlotAgeMillis = at.UnixMilli() - int64(evaluationTime)*1000
	facts.AgeLimit, facts.DistanceLimit = source.recovery.MaxReplayAge, source.recovery.MaxReplaySlots
	return facts
}

// observeReplayExpiry reports one Slot given up on, with the reason and the
// values behind it.
//
// Emitted here, where the decision is taken, rather than where the Slot is
// later completed. By then it is a gap like any other gap, and the population
// of gaps is exactly what a reader cannot divide without this.
func (source *ProductionSlotSource) observeReplayExpiry(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	facts SlotRecoveryFacts,
) {
	if source.observer == nil {
		return
	}
	// Observability is a fail-open side channel, as everywhere else.
	defer func() { _ = recover() }()
	// The reason is the line's reason_code as well as a fact: left empty, a
	// degraded result read as reason_not_reported on a line that had named
	// its reason one level down.
	source.observer.Observe(ctx, observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageReplayExpired,
		Result: observability.ResultDegraded, ReasonCode: observability.ReasonCode(facts.Reason),
		Trace: observability.TraceFields{QueryGroupKey: string(source.queryGroup), EvaluationTime: int64(evaluationTime)},
		ReplayExpiry: &observability.ReplayExpiryFacts{
			Reason: string(facts.Reason), Distance: facts.Distance, AgeSeconds: facts.Age.Seconds(),
			ReadyAtUnixMilli: facts.ReadyAtUnixMilli, DistanceBoundaryUnixMilli: facts.DistanceBoundaryUnixMilli,
			// What the round before this one did with the Query Group. A Slot
			// given up on for distance says nothing about how it got that far
			// behind, and the four Query Groups that did this for hours were
			// being held every round by something this line never named.
			HeldBy: expiryHeldBy(ctx),
		},
	})
}

// divertShortOfTime decides whether a round not yet at its query deadline
// goes to replay now, because a normal read started now could not finish
// before that deadline (execution.StartsTooLate).
//
// It meets two kinds of round. A takeover can land late in a round: a
// rebalance after a leader change handed a worker hundreds of Query Groups a
// second or two before their current round's frozen deadline. Each was started
// as a normal round, queued for a permit with all the others, and at the
// deadline the waiting ones gave up and the running ones timed out - the
// timed-out rounds completed with no data and were never run again. And a
// round of a group held here all along can reach its read at the edge of its
// deadline: the runner waits for the Slot's readiness - its settling wait and
// its read hold - and asks the source again when it comes (Runner, the
// readiness deferral), so the time it is classified at is when its read
// would start; a hold that lands a fraction of a second before the deadline
// left the read that fraction and the round was lost with it. Replay is the
// path that already runs such a round late but whole, under a deadline of its
// own counted from when it starts (access deriveRecoveryQueryDeadline) and on
// the recovery permits, so a round that cannot finish where it is goes there
// before it starts rather than after it fails.
//
// What "cannot finish" means is the group's own query duration where this
// process has read it; where it has not - every group just taken over - the
// previous owner's reading, as the group's read-hold record keeps it; and
// TakeoverDivertFloor otherwise. A group none of whose first reads completes
// whole within a normal round's budget - its normal rounds cut at their
// deadline, and any replay short of time slower than that budget timing
// nothing (lookback timedRead) - never gets a reading, and stays on the
// fallback, as does a group whose record keeps no reading (a group never
// measured keeps no record). A round with more
// budget left than that runs as a normal round, as any round does. A round
// due before the takeover is reported as a takeover diverted
// (ReplayTakeoverFacts), any other as readiness_late (SlotDiversionFacts):
// each once.
func (source *ProductionSlotSource) divertShortOfTime(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	deadline int64,
	at time.Time,
	takenOver time.Time,
	beforeTakeover bool,
) (bool, SlotRecoveryFacts) {
	bound, boundSource := source.divertBound(evaluationTime, deadline)
	if !execution.StartsTooLate(at.UnixMilli(), deadline, bound) {
		return false, SlotRecoveryFacts{}
	}
	remaining := time.UnixMilli(deadline).Sub(at)
	if beforeTakeover {
		if source.observer != nil && source.takeovers.FirstClassification(source.queryGroup, evaluationTime, observability.ReplayTakeoverDiverted) {
			source.observe(ctx, observability.Observation{
				Component: observability.ComponentScheduler, Stage: observability.StageReplayTakeover,
				Result: observability.ResultSuccess,
				Trace:  observability.TraceFields{QueryGroupKey: string(source.queryGroup), EvaluationTime: int64(evaluationTime)},
				ReplayTakeover: &observability.ReplayTakeoverFacts{
					Outcome: observability.ReplayTakeoverDiverted, TakeoverOffsetSeconds: at.Sub(takenOver).Seconds(),
					RemainingSeconds: remaining.Seconds(), FloorSeconds: bound.Seconds(), FloorSource: boundSource,
				},
			})
		}
	} else if previous := source.readinessDiverted.Swap(int64(evaluationTime)); previous != int64(evaluationTime) && source.observer != nil {
		source.observe(ctx, observability.Observation{
			Component: observability.ComponentScheduler, Stage: observability.StageSlotDiverted,
			Result: observability.ResultSuccess,
			Trace:  observability.TraceFields{QueryGroupKey: string(source.queryGroup), EvaluationTime: int64(evaluationTime)},
			SlotDiversion: &observability.SlotDiversionFacts{
				Reason: observability.SlotDiversionReadinessLate, RemainingSeconds: remaining.Seconds(),
				BoundSeconds: bound.Seconds(), BoundSource: boundSource,
			},
		})
	}
	// Eligible at distance one and age zero: it is not behind, only short of
	// time. RecheckAt is its deadline, where the ordinary rules take it over.
	return true, SlotRecoveryFacts{Disposition: ReplayEligible, Distance: 1, RecheckAtUnixMilli: deadline}
}

// divertBound is the time a round's read is taken to need, and where that
// came from. The fallback is a guess for a query not timed here. A group
// whose every round is given less than it - a short period, whose whole
// budget from evaluation time to deadline is below the floor - has queries
// that do finish in less, so the guess says nothing about it, and applied it
// would divert every round of the group that is not started at once. Such a
// group is judged only by a reading. A reading is evidence and applies to any
// group: the group's own first, then the previous owner's its read-hold
// record keeps (InheritedQueryDuration), a measurement of the same query and
// so a reading too. A group none of whose first reads completes whole within
// a normal round's budget - a normal round's cut at its deadline, a replay
// short of time's slower than that budget (lookback timedRead) - never gets a
// reading, and stays on the fallback, as does a group whose record keeps no
// reading (a group never measured keeps no record). The inherited reading
// stands in only until the group is measured here: once it is, a group whose
// own readings have all aged - every round of it diverted and none of its
// replays timed, or cut - is on the fallback too, not on a reading older
// than its own, which would divert it again.
//
// The inherited reading is asked only when there is no own one, and outside
// every lock of the source's: the read-hold controller takes the group's own
// lock to answer it.
func (source *ProductionSlotSource) divertBound(evaluationTime execution.EvaluationTime, deadline int64) (time.Duration, string) {
	bound, boundSource := source.recovery.TakeoverDivertFloor, observability.TakeoverFloorFallback
	if bound >= time.UnixMilli(deadline).Sub(time.Unix(int64(evaluationTime), 0)) {
		bound = 0
	}
	if reading, readingSource, ok := source.queryReading(); ok {
		bound, boundSource = reading, readingSource
	}
	return bound, boundSource
}

// queryReading is how long the group's query takes by the first reading
// there is - its own here, then its previous owner's while it has none here
// - and which it was. A group measured here whose readings have aged has
// none.
func (source *ProductionSlotSource) queryReading() (time.Duration, string, bool) {
	if source.queryLatency != nil {
		if observed, measured := source.queryLatency(source.queryGroup); measured {
			return observed, observability.TakeoverFloorObserved, observed > 0
		}
	}
	if source.inheritedLatency != nil {
		if inherited, ok := source.inheritedLatency(source.queryGroup); ok {
			return inherited, observability.TakeoverFloorInherited, true
		}
	}
	return 0, "", false
}

// divertDecision is what a live round that runs as a normal one was judged
// on: the deadline it was judged against (live) beside the frozen one, the
// bound and its source, and what was left. A round the degraded pool holds
// is not judged, and says so with no bound.
func (source *ProductionSlotSource) divertDecision(
	evaluationTime execution.EvaluationTime,
	frozen, live int64,
	at time.Time,
	held bool,
) observability.DivertDecisionFacts {
	decision := observability.DivertDecisionFacts{ClassifiedAtUnixMilli: at.UnixMilli(), FrozenDeadlineUnixMilli: frozen,
		LiveDeadlineUnixMilli: live, RemainingMillis: live - at.UnixMilli(), BoundSource: observability.DivertBoundNone}
	if held {
		return decision
	}
	bound, boundSource := source.divertBound(evaluationTime, live)
	if bound <= 0 {
		return decision
	}
	decision.BoundMillis = bound.Milliseconds()
	switch boundSource {
	case observability.TakeoverFloorObserved:
		decision.BoundSource = observability.DivertBoundQueryDuration
	case observability.TakeoverFloorInherited:
		decision.BoundSource = observability.DivertBoundInherited
	default:
		decision.BoundSource = observability.DivertBoundFallback
	}
	return decision
}

// observe reports one observation, a panicking observer contained.
func (source *ProductionSlotSource) observe(ctx context.Context, observation observability.Observation) {
	defer func() { _ = recover() }()
	source.observer.Observe(ctx, observation)
}

// observeReplayTakeover reports one Slot due before this process took its
// Query Group over, and what became of it: once per Slot and outcome
// (TakeoverClock.FirstClassification), however many times it is classified.
func (source *ProductionSlotSource) observeReplayTakeover(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	outcome string,
	age, sinceTakeover time.Duration,
) {
	if source.observer == nil || !source.takeovers.FirstClassification(source.queryGroup, evaluationTime, outcome) {
		return
	}
	defer func() { _ = recover() }()
	source.observer.Observe(ctx, observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageReplayTakeover,
		Result: observability.ResultSuccess,
		Trace:  observability.TraceFields{QueryGroupKey: string(source.queryGroup), EvaluationTime: int64(evaluationTime)},
		ReplayTakeover: &observability.ReplayTakeoverFacts{
			Outcome: outcome, AgeSeconds: age.Seconds(), TakeoverOffsetSeconds: sinceTakeover.Seconds(),
		},
	})
}

// replayWaitOutlastsDistance reports whether this replay would be told to wait
// past the point at which it is too far behind to run, and fills in the two
// instants it compared.
//
// The readiness rule and the replay window are two halves of one inequality,
// and they are derived in two packages. When they disagree the Slot is
// dispatched as a replay, told by access to wait, and then -- because it
// waited -- classified expired on the next round and skipped. Nothing fails:
// each half did what it was configured to do. This is the place where the two
// halves meet, so it is the place that can say so.
//
// It holds the readiness rule to the schedule's own ruler,
// execution.SettlingWaitWithinQueryBudget, the same call access makes. The
// estimate is the read of the Slot's primary query, with or without a source
// delay, which access adds back to the window it judges. A query over an
// earlier window, a dependency a day back, is ready before it, but the Slot
// still waits for the primary.
// Refusing a replay that would have worked is a detection loss; letting one through that
// will not is the behaviour already in production.
func (source *ProductionSlotSource) replayWaitOutlastsDistance(
	ctx context.Context,
	evaluationTime execution.EvaluationTime,
	deadline int64,
	hold int64,
	facts *SlotRecoveryFacts,
) (bool, error) {
	if source.settlingWait <= 0 {
		return false, nil
	}
	readyAt := source.slotReadAtUnixMilli(evaluationTime, deadline, hold)
	// The boundary is never earlier than the next grid point while the distance
	// is still inside the limit, so a read that lands before that point cannot
	// outlast the boundary and the walk below is not worth its reads. This is
	// the ordinary case -- it is what a healthy deployment does on every
	// replay -- and the walk happens only when the arithmetic cannot rule the
	// contradiction out.
	//
	// The shortcut applies only inside the limit. Past it the recheck instant
	// is zero because the distance walk stopped at the limit rather than
	// because the schedule retires, and reading zero as "no boundary to
	// outlast" is what made this guard silent on exactly the Query Groups it
	// was written for: one permanently held past its window is also past the
	// limit by the time anyone looks, so the shortcut fired on every round and
	// the contradiction was never computed once. Past the limit the Slot is
	// being given up on anyway, so the walk it costs is affordable.
	if facts.Distance <= source.recovery.MaxReplaySlots &&
		(facts.RecheckAtUnixMilli == 0 || readyAt < facts.RecheckAtUnixMilli) {
		return false, nil
	}
	boundary, bounded, err := source.replayDistanceBoundary(ctx, evaluationTime)
	if err != nil || !bounded {
		return false, err
	}
	// replayDistance counts on the clock the read hold shifts: the distance
	// passes the limit when the boundary's grid point is a hold behind.
	boundaryMilli := int64(boundary)*1000 + hold
	if readyAt < boundaryMilli {
		return false, nil
	}
	facts.Disposition = ReplayExpired
	facts.Reason = ReplayExpiredByWait
	facts.ReadyAtUnixMilli = readyAt
	facts.DistanceBoundaryUnixMilli = boundaryMilli
	return true, nil
}

// slotReadAtUnixMilli is when access will read the Slot: the group's read
// wait (execution.ReadWaitWithinQueryBudget, the call access makes) within
// the query budget the deadline leaves, then the hold. The Slot's read hold is
// in its deadline and is not budget for the wait: access chooses the wait
// within the schedule's own budget and reads that much later, and so does
// this estimate.
func (source *ProductionSlotSource) slotReadAtUnixMilli(evaluationTime execution.EvaluationTime, deadline, hold int64) int64 {
	queryBudget := time.Duration(deadline-int64(evaluationTime)*1000-hold) * time.Millisecond
	return time.Unix(int64(evaluationTime), 0).
		Add(execution.ReadWaitWithinQueryBudget(source.queryGroup, queryBudget, source.settlingWait)).UnixMilli() + hold
}

// firstRoundAt is the instant, in Unix milliseconds, before which a round of this
// Slot has nothing to do: its read, whatever its period. The grid point used to be
// that instant, and a Slot
// run there froze, fenced and wrote its projection, all to be told by access to
// come back when its data had landed, and then did it again: six round trips and
// some forty commands, for most of the Slots of a deployment. Now the first round
// is the read.
//
// It leaves the read hold out. A held Slot's first round is still turned away by
// access, by name: the hold is frozen in that round, and the few it would save do
// not pay for asking the hold here.
//
// A query over an earlier window, a dependency a day back, would have been read at
// the grid point. It now reads with the primary, and the wait in place it used to
// spend inside its execution goes away.
//
// A period under a minute kept its grid point while a round waiting for its read
// started on the tick after the whole second the read fell in, up to two seconds
// late, which a short window could not spare. Its grid-point round was turned
// away by access and let in again at the read by the recovery queue's timer: a
// freeze and a turn-away every round, for the periods that run most often. With
// the round started at the instant it is due at, it waits for its read as a
// minute's does. A ten-second period reads at most sixteen seconds past its grid
// point, ten to settle and up to six of its phase, against a query deadline at
// twenty-five, and keeps nine seconds after its read.
//
// The grid point stands for a Slot already begun, whose round is a recovery; for
// a schedule whose deadline cannot be derived, which the round goes on to name;
// and for a read at or past its query deadline - a period too short for the
// settling wait and the reserve - whose round at the grid point is bound
// unavailable, as it was. A source that was not told the settling wait reads at
// the grid point by the same sum. Either way the instant is named, and the round
// is started at it the same way.
//
// The instant is not rounded: the round is judged by the millisecond it is due
// at. The bound the due index is given is the second before the one that instant
// falls in, earlier than the instant, so the index never holds back a Query Group
// the source would answer due, and a dispatch it predicts due is not read as an
// overshoot.
func (source *ProductionSlotSource) firstRoundAt(
	schedule execution.FrozenQueryGroupSchedule,
	slot execution.EvaluationTime,
	progress *execution.ScheduleProgress,
) int64 {
	first := int64(slot) * 1000
	if progress != nil && progress.UnfinishedSlot != nil && progress.UnfinishedSlot.Contract.Slot.EvaluationTime == slot {
		return first
	}
	deadline, err := source.scheduleQueryDeadline(schedule, slot)
	if err != nil {
		return first
	}
	if read := source.slotReadAtUnixMilli(slot, deadline, 0); read < deadline {
		return read
	}
	return first
}

// replayDistanceBoundary is the grid point at which this Slot's replay
// distance passes MaxReplaySlots: the MaxReplaySlots-th Slot after it on the
// same schedule, which is the instant replayDistance starts returning a
// distance over the limit.
//
// It walks the schedule rather than adding MaxReplaySlots intervals, because
// the grid is what replayDistance itself walks and a Segment boundary can
// change the cadence inside the walk. A Query Group that retires before the
// boundary has no such instant: its distance can never pass the limit, so
// there is nothing for the wait to outlast.
func (source *ProductionSlotSource) replayDistanceBoundary(
	ctx context.Context,
	first execution.EvaluationTime,
) (execution.EvaluationTime, bool, error) {
	retiredAt, retired, err := source.catalog.ReadScheduleRetirement(ctx, source.queryGroup)
	if err != nil {
		return 0, false, err
	}
	cursor := first
	for step := uint32(0); step < source.recovery.MaxReplaySlots; step++ {
		next, err := source.catalog.NextSlotAfter(ctx, source.queryGroup, cursor)
		if err != nil {
			return 0, false, err
		}
		if next <= cursor {
			return 0, false, ErrScheduleFactsInvalid
		}
		if retired && next == retiredAt {
			return 0, false, nil
		}
		cursor = next
	}
	return cursor, true, nil
}

func frozenSlotExecutionFacts(
	fact execution.FrozenSlotContractFact,
) (execution.FrozenDuePlanTargets, int64, error) {
	deadline := int64(0)
	for _, requirement := range fact.Requirements {
		for _, consumer := range requirement.Consumers {
			if consumer.ConsumerDeadlineUnixMilli <= 0 || consumer.DownstreamExecutionReserveMilliSec <= 0 ||
				consumer.DownstreamExecutionReserveMilliSec >= consumer.ConsumerDeadlineUnixMilli {
				return execution.FrozenDuePlanTargets{}, 0, ErrSlotContractDrift
			}
			candidate := consumer.ConsumerDeadlineUnixMilli - consumer.DownstreamExecutionReserveMilliSec
			if deadline == 0 || candidate < deadline {
				deadline = candidate
			}
		}
	}
	targets := execution.FrozenDuePlanTargets{
		DuePlanSetDigest: fact.Contract.DuePlanSetDigest,
		Plans:            make([]execution.PlanKey, len(fact.DuePlans)),
	}
	for index := range fact.DuePlans {
		targets.Plans[index] = fact.DuePlans[index].Key()
	}
	if deadline <= int64(fact.Contract.Slot.EvaluationTime)*1000 || targets.Validate(fact.Contract) != nil {
		return execution.FrozenDuePlanTargets{}, 0, ErrSlotContractDrift
	}
	return targets, deadline, nil
}

// slotConsumers is every consumer of a frozen Slot's data requirements.
func slotConsumers(fact execution.FrozenSlotContractFact) []execution.DataRequirementConsumer {
	var consumers []execution.DataRequirementConsumer
	for _, requirement := range fact.Requirements {
		consumers = append(consumers, requirement.Consumers...)
	}
	return consumers
}

// divertDeadline is the deadline a live round's read will be cut at: the
// earliest of its consumers' query deadlines under the runtime's measured
// post-query tail (LiveReserve.QueryDeadlineUnixMilli), as access derives it
// for the read, with at as the earliest the read can start. Without a
// measured tail, or without the Slot's consumers, it is the frozen deadline.
func (source *ProductionSlotSource) divertDeadline(frozen int64, consumers []execution.DataRequirementConsumer, at time.Time) int64 {
	if source.liveReserve == nil || len(consumers) == 0 {
		return frozen
	}
	deadline := int64(0)
	for _, consumer := range consumers {
		candidate, _ := source.liveReserve.QueryDeadlineUnixMilli(consumer, source.queryGroup, at.UnixMilli())
		if deadline == 0 || candidate < deadline {
			deadline = candidate
		}
	}
	if deadline <= 0 {
		return frozen
	}
	return deadline
}

// replayDistance counts the grid points after first that at has passed, on
// the clock the Slot's read hold shifts: a Slot read hold later than its
// schedule is that much later behind, and its grid points are passed that
// much later. replayDistanceBoundary and an expired range's DistanceHead
// count the same way. The recheck instant is when the next one is passed.
func (source *ProductionSlotSource) replayDistance(
	ctx context.Context,
	first execution.EvaluationTime,
	hold int64,
	at time.Time,
) (uint32, int64, error) {
	shifted := at.Add(-time.Duration(hold) * time.Millisecond)
	retiredAt, retired, err := source.catalog.ReadScheduleRetirement(ctx, source.queryGroup)
	if err != nil {
		return 0, 0, err
	}
	distance := uint32(1)
	cursor := first
	for distance <= source.recovery.MaxReplaySlots {
		next, err := source.catalog.NextSlotAfter(ctx, source.queryGroup, cursor)
		if err != nil {
			return 0, 0, err
		}
		if next <= cursor {
			return 0, 0, ErrScheduleFactsInvalid
		}
		if retired && next == retiredAt {
			return distance, 0, nil
		}
		if int64(next) > shifted.Unix() {
			return distance, int64(next)*1000 + hold, nil
		}
		distance++
		cursor = next
	}
	return distance, 0, nil
}

// prepareRetiredReadHold closes a retired group's read hold at its last
// boundary. It never holds the retirement up: answering retry until it could
// close kept a group whose closing could not succeed unretired for good, and
// its successor waiting on it. A group that cannot close retires all the
// same, counted, and a successor reads its unclosed record as the hold bound.
func (source *ProductionSlotSource) prepareRetiredReadHold(ctx context.Context, fence execution.OwnerFence, site string) {
	source.prepareRetiredReadHoldFrom(ctx, source.catalog, fence, site)
}

func (source *ProductionSlotSource) prepareRetiredReadHoldFrom(ctx context.Context, reader RetirementReader, fence execution.OwnerFence, site string) {
	holds, ok := source.readHolds.(interface {
		PrepareSchedule(context.Context, execution.FrozenQueryGroupSchedule, execution.OwnerFence) error
	})
	if !ok {
		return
	}
	err := func() error {
		boundary, retired, err := reader.ReadScheduleRetirement(ctx, source.queryGroup)
		if err != nil || !retired {
			return err
		}
		schedule, err := reader.ReadFrozenSchedule(ctx, source.queryGroup, boundary-1)
		if err != nil {
			return err
		}
		return holds.PrepareSchedule(ctx, schedule, fence)
	}()
	if counter, counts := source.readHolds.(RetireCloseCounter); counts && err != nil {
		counter.RetireCloseFailed(err)
	} else if counts {
		counter.RetireClosed(site)
	}
}

// CloseRetiredReadHold closes the read hold of a Query Group that has retired
// and drained, before its lease is released: the cursor at or past the
// retirement and nothing unfinished, as Next judges it. Next closes it only
// when its round comes back to the Query Group, and a drained Query Group is
// released without one: its record stayed open, and its successor read it
// as the hold bound - ten minutes of a moved Plan's Slots held for a
// predecessor that had nothing left to run. A Query Group that has not
// drained is not closed here: whoever takes it over closes it at the
// retirement. It answers whether it closed; a failure is counted as Next's
// is, and the release goes on.
//
// The lease is all it asks for, not this Worker's assignment: a drained
// Query Group is released because the leader has already taken it off this
// Worker, and asking for the assignment refused every one of these closes.
// The lease fences the write as it fences every other: until it is
// released, no other owner holds it. Every way the close fails is counted
// with the closes that fail: a successor reading the record unclosed is the
// cost of each.
func (source *ProductionSlotSource) CloseRetiredReadHold(ctx context.Context) (bool, error) {
	if source == nil {
		return false, nil
	}
	closed, err := source.closeRetiredReadHold(ctx)
	if counter, counts := source.readHolds.(RetireCloseCounter); err != nil && counts {
		counter.RetireCloseFailed(err)
	}
	return closed, err
}

// loadOwnedProgress is the round's read of the Query Group's Progress, under
// the fence the round holds: from the owner's record when the reader keeps
// one (OwnerProgressReader), from the key otherwise. Only the stored record
// is kept there; the Slot the round runs is still navigated from it and the
// timeline as it is now, so a timeline the Leader rewrote is run the next
// round either way.
func (source *ProductionSlotSource) loadOwnedProgress(ctx context.Context, identity execution.ProgressIdentity,
	fence execution.OwnerFence) (execution.ProgressLoadResult, error) {
	if owner, ok := source.progress.(OwnerProgressReader); ok {
		return owner.LoadProgressFor(ctx, identity, fence)
	}
	return source.progress.LoadProgress(ctx, identity)
}

func (source *ProductionSlotSource) closeRetiredReadHold(ctx context.Context) (bool, error) {
	fence, err := source.session.ValidateCurrent(ctx, source.now())
	if err == nil {
		err = source.acceptFence(fence)
	}
	if err != nil {
		return false, err
	}
	identity := execution.ProgressIdentity{QueryGroup: source.queryGroup}
	load, err := source.progress.LoadProgress(ctx, identity)
	if err != nil {
		return false, err
	}
	if err := load.Validate(identity); err != nil {
		return false, err
	}
	if load.Status != execution.ProgressFound || load.Progress == nil ||
		load.Progress.UnfinishedSlot != nil || load.Progress.UnfinishedRange != nil {
		return false, nil
	}
	reader := RetirementReader(source.catalog)
	if source.retirement != nil {
		reader = source.retirement
	}
	retired, err := source.isRetiredBoundaryFrom(ctx, reader, load.Progress.NextSlot)
	if err != nil || !retired {
		return false, err
	}
	source.prepareRetiredReadHoldFrom(ctx, reader, fence, readhold.RetireCloseRelease)
	return true, nil
}

func (source *ProductionSlotSource) isRetiredBoundary(
	ctx context.Context,
	boundary execution.EvaluationTime,
) (bool, error) {
	return source.isRetiredBoundaryFrom(ctx, source.catalog, boundary)
}

func (source *ProductionSlotSource) isRetiredBoundaryFrom(
	ctx context.Context,
	reader RetirementReader,
	boundary execution.EvaluationTime,
) (bool, error) {
	retiredAt, retired, err := reader.ReadScheduleRetirement(ctx, source.queryGroup)
	if err != nil || !retired {
		return false, err
	}
	// At or past it: a cursor that completed the last Slot moves to the next
	// grid point, which lies past a retirement off the grid, and judged by
	// equality alone that Query Group never took the retired path - its read
	// hold stayed open. The control plane judges a drained Query Group the
	// same way (NextSlot >= RetiredBoundary). Walking Segments, the End
	// reached is never past the retirement (the timeline's own invariant), so
	// there the two read alike.
	return boundary >= retiredAt, nil
}

func (source *ProductionSlotSource) nextSlotAfterProgress(
	ctx context.Context,
	progress execution.ScheduleProgress,
) (execution.FrozenQueryGroupSchedule, execution.EvaluationTime, error) {
	schedule, err := source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, progress.NextSlot)
	if err == nil {
		if validationErr := source.validateSchedule(schedule, progress.NextSlot); validationErr != nil {
			return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(validationErr)
		}
		if len(schedule.DuePlanRefs(progress.NextSlot)) > 0 {
			return schedule, progress.NextSlot, nil
		}
	} else if !errors.Is(err, controlplane.ErrScheduleUnavailable) && !errors.Is(err, ErrProgressOffSchedule) {
		return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
	}

	completed, anchored := progress.ContinuityAnchor()
	if !anchored {
		schedule, err = source.catalog.ReadSuccessorFrozenSchedule(ctx, source.queryGroup, progress.NextSlot)
		if err != nil {
			return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
		}
		schedule, next, retired, err := source.firstAvailableSchedule(ctx, schedule)
		if retired && err == nil {
			return execution.FrozenQueryGroupSchedule{}, 0, &SourceBlockedError{Err: ErrScheduleFactsInvalid}
		}
		if err != nil {
			return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
		}
		return schedule, next, nil
	}
	next, err := source.catalog.NextSlotAfter(ctx, source.queryGroup, completed)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
	}
	if next <= completed {
		return execution.FrozenQueryGroupSchedule{}, 0, &SourceBlockedError{Err: ErrScheduleFactsInvalid}
	}
	schedule, err = source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, next)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
	}
	if err := source.validateSchedule(schedule, next); err != nil {
		return execution.FrozenQueryGroupSchedule{}, 0, failClosedScheduleNavigation(err)
	}
	if len(schedule.DuePlanRefs(next)) == 0 {
		// The segment holds this time and validated; what it does not hold is a
		// Plan due at it. That is a different fact from the cursor being off
		// the schedule, and it used to arrive as the same error - which sent it
		// down the pruned-cursor path and recorded the stretch as retention
		// loss.
		return execution.FrozenQueryGroupSchedule{}, 0, &SourceBlockedError{Err: ErrNoPlanDueInSegment}
	}
	return schedule, next, nil
}

// advancePrunedCursor acts on one positive fact: navigation from the cursor
// failed because no segment holds it, and the first Slot the timeline still
// holds lies after it. Then the Slots between the cursor and that Slot were
// pruned before they could be evaluated, no read will ever find them, and
// the cursor is moved to that Slot with the span recorded as a gap. Any other failure, a timeline that cannot be
// read, or a reader without the write side leaves the original error in
// place. The advance is reported whatever its outcome; a conflict or a
// stale owner leaves the cursor for the next attempt.
//
// In production this is reached by a cursor with no completion behind it: a
// cursor anchored on a completion is continued by the catalog at the first
// Segment after the anchor (NextSlotAfter) and never fails here for a
// missing Segment.
func (source *ProductionSlotSource) advancePrunedCursor(
	ctx context.Context,
	progress execution.ScheduleProgress,
	fence execution.OwnerFence,
	cause error,
) (execution.ScheduleProgress, bool, error) {
	var blocked *SourceBlockedError
	if !errors.As(cause, &blocked) ||
		(!errors.Is(cause, controlplane.ErrScheduleUnavailable) && !errors.Is(cause, ErrProgressOffSchedule) &&
			!errors.Is(cause, ErrNoPlanDueInSegment)) {
		return progress, false, nil
	}
	// Both causes move the cursor the same way, and only the recorded reason
	// differs. Advancing is right for either: the Slots behind the cursor were
	// never evaluated and no later read makes them evaluable - pruned because
	// the timeline dropped them, plan-not-active because replaying them would
	// alert for a strategy that was not there while they passed.
	reason := execution.ReasonCode(contract.ReasonSchedulePruned)
	if errors.Is(cause, ErrNoPlanDueInSegment) {
		reason = execution.ReasonCode(contract.ReasonPlanNotActive)
	}
	advancer, ok := source.progress.(PrunedCursorAdvancer)
	if !ok {
		return progress, false, nil
	}
	initial, err := source.catalog.ReadInitialFrozenSchedule(ctx, source.queryGroup)
	if err != nil || initial.Validate() != nil || initial.Segment.QueryGroup != source.queryGroup {
		return progress, false, nil
	}
	// The resume point is the first Slot the retained timeline would hand a
	// cold start, walking successors the same way, so the cursor lands on a
	// Slot navigation can begin at rather than on a segment start that may
	// hold no due Slot. A retired boundary reached on the way is a valid
	// resume point too: the caller sees the retirement at the new cursor.
	landing, earliest, _, err := source.firstAvailableSchedule(ctx, initial)
	if err != nil || earliest <= progress.NextSlot {
		return progress, false, nil
	}
	// The cursor's Segments were not pruned when the Segment it lands in was
	// opened by a rewrite of the whole timeline: they went with the timeline
	// the rewrite replaced, and the skip says so rather than blaming retention.
	var repairedAt int64
	if reason != execution.ReasonCode(contract.ReasonPlanNotActive) {
		if repaired, at, marked, markErr := source.repairedLanding(ctx, progress, landing); markErr == nil && marked {
			reason, repairedAt = repaired, at
		}
	}
	request := execution.ProgressSkipPrunedRequest{
		Identity: execution.ProgressIdentity{QueryGroup: source.queryGroup}, OwnerFence: fence,
		ExpectedNextSlot: progress.NextSlot, ResumeAt: earliest, Reason: reason,
	}
	result, err := advancer.SkipPrunedRange(ctx, request)
	if source.observeCursorAdvance(ctx, request, result, err, repairedAt) != observability.CursorAdvanceApplied {
		return progress, false, nil
	}
	return skippedProgress(progress, request), true, nil
}

// skipIntoRepairedSegment records the one jump navigation makes without a
// record of its own: from a cursor inside Segments a rewritten timeline no
// longer holds, to the first Slot of the Segment the rewrite opened.
//
// The catalog continues an anchored cursor at the first Segment after the
// anchor when no Segment holds it (NextSlotAfter), which is right for the two
// other ways a timeline comes to lack the cursor's time - the hole a
// retirement leaves and a pruned prefix - and those keep that behaviour. A
// rewrite is not either: the Slots between the cursor and the new Segment
// were on the timeline and were lost with it, and continuing silently there
// left the stretch on no record at all. So when the Slot navigation chose
// lies in a Segment that starts after the cursor and carries the rewrite's
// mark, the cursor is first moved there under the owner's fence with the
// span recorded under the mark's word, the same uncounted shape a pruned skip
// has. Once per rewrite: after it the cursor stands inside the new Segment.
//
// A skip the store does not apply is retried on the next round rather than
// passed over, because passing over it is the silent jump this exists to
// end. A reader without the write side keeps the old behaviour.
func (source *ProductionSlotSource) skipIntoRepairedSegment(
	ctx context.Context,
	progress execution.ScheduleProgress,
	schedule execution.FrozenQueryGroupSchedule,
	next execution.EvaluationTime,
	fence execution.OwnerFence,
) (execution.ScheduleProgress, bool, error) {
	if next <= progress.NextSlot {
		return progress, false, nil
	}
	reason, repairedAt, marked, err := source.repairedLanding(ctx, progress, schedule)
	if err != nil {
		return progress, false, failClosedScheduleNavigation(err)
	}
	if !marked {
		return progress, false, nil
	}
	advancer, ok := source.progress.(PrunedCursorAdvancer)
	if !ok {
		return progress, false, nil
	}
	request := execution.ProgressSkipPrunedRequest{
		Identity: execution.ProgressIdentity{QueryGroup: source.queryGroup}, OwnerFence: fence,
		ExpectedNextSlot: progress.NextSlot, ResumeAt: next, Reason: reason,
	}
	result, err := advancer.SkipPrunedRange(ctx, request)
	if source.observeCursorAdvance(ctx, request, result, err, repairedAt) != observability.CursorAdvanceApplied {
		if err == nil {
			err = ErrRepairSkipUnrecorded
		}
		return progress, false, &SourceRetryError{Err: err}
	}
	return skippedProgress(progress, request), true, nil
}

// ErrRepairSkipUnrecorded is a skip into a rewritten timeline's Segment the
// store did not apply - the cursor moved, the compare-and-set lost, the
// owner changed. The round is retried; the Slot is not run past the skip.
var ErrRepairSkipUnrecorded = errors.New("alarmd scheduler: the skip into a rewritten timeline was not recorded")

// repairedLanding says whether landing is a Segment a rewrite of the whole
// timeline opened after the cursor, and under which word and since when the
// skip into it is recorded. A mark of a kind this build does not know reads
// as no mark.
func (source *ProductionSlotSource) repairedLanding(
	ctx context.Context,
	progress execution.ScheduleProgress,
	landing execution.FrozenQueryGroupSchedule,
) (execution.ReasonCode, int64, bool, error) {
	if landing.Segment.Start <= progress.NextSlot {
		return "", 0, false, nil
	}
	repair, marked, err := source.catalog.ReadSegmentRepair(ctx, source.queryGroup, landing.Segment.Start)
	if err != nil || !marked {
		return "", 0, false, err
	}
	reason, known := repair.ReasonCode()
	if !known {
		return "", 0, false, nil
	}
	return reason, repair.AtUnixMilli, true, nil
}

// skippedProgress is what the store wrote for an applied skip: a skip keeps
// both facts about records and how the last missed rounds ended, and drops
// every continuity anchor and the missed rounds.
func skippedProgress(progress execution.ScheduleProgress, request execution.ProgressSkipPrunedRequest) execution.ScheduleProgress {
	return execution.ScheduleProgress{
		Identity: request.Identity, NextSlot: request.ResumeAt, LastCompletionKind: execution.CompletionGapSkipped,
		CurrentOrRecentGap: request.SkipGap(),
		LastDataSlot:       progress.LastDataSlot, EmptyRunSinceSlot: progress.EmptyRunSinceSlot,
		LastReask: progress.LastReask,
	}
}

// observeCursorAdvance reports one skip attempt whatever its outcome and
// returns the outcome's word.
func (source *ProductionSlotSource) observeCursorAdvance(
	ctx context.Context,
	request execution.ProgressSkipPrunedRequest,
	result execution.ProgressSkipResult,
	err error,
	repairedAt int64,
) string {
	facts := &observability.CursorAdvanceFacts{From: int64(request.ExpectedNextSlot), To: int64(request.ResumeAt),
		Refusal: string(result.Refusal), InFlightSlot: int64(result.InFlightSlot),
		Reason: string(request.SkipGap().ReasonCode), RepairedAtUnixMilli: repairedAt}
	observed := observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageScheduleCursorAdvanced,
		Operation: observability.OperationWrite,
		Trace:     observability.TraceFields{QueryGroupKey: string(source.queryGroup)}, CursorAdvance: facts,
	}
	// Each outcome names its reason: the refusal the store checked and found
	// against the skip, the owner's fence moved, the store not answering.
	// A store error the store did not classify says so.
	switch {
	case err != nil:
		facts.Status = observability.CursorAdvanceFailed
		observed.Result, observed.Err = observability.ResultFailed, err
		observed.ReasonCode = observability.ReasonInternalUnknown
	case result.Status == execution.ProgressCommitted:
		facts.Status = observability.CursorAdvanceApplied
		if result.Missed != nil {
			facts.MissedRounds = result.Missed.Rounds
		}
		observed.Result, observed.ReasonCode = observability.ResultSuccess, observability.ReasonNone
	case result.Status == execution.ProgressConflict:
		facts.Status = observability.CursorAdvanceConflict
		observed.Result, observed.ReasonCode = observability.ResultRetrying, observability.ReasonCode(result.Refusal)
	case result.Status == execution.ProgressStaleOwner:
		facts.Status = observability.CursorAdvanceStaleOwner
		observed.Result, observed.ReasonCode = observability.ResultRetrying, observability.ReasonCode(contract.ReasonOwnershipStaleFence)
	default:
		facts.Status = observability.CursorAdvanceRetryable
		observed.Result, observed.ReasonCode = observability.ResultRetrying, observability.ReasonCode(contract.ReasonRedisUnavailable)
	}
	if source.observer != nil {
		source.observer.Observe(ctx, observed)
	}
	if facts.Status == observability.CursorAdvanceApplied {
		// The span is uncounted: the Slots it held are gone from the
		// timeline, so the line names the cursor it left, as the recorded
		// gap does.
		gap := request.SkipGap()
		observability.ObserveSlotSkipped(ctx, source.observer, observability.TraceFields{
			QueryGroupKey: string(source.queryGroup), EvaluationTime: int64(request.ExpectedNextSlot),
			OwnerID: request.OwnerFence.OwnerID, OwnerEpoch: request.OwnerFence.OwnerEpoch,
		}, observability.OperationWrite, observability.SlotSkippedFacts{
			Path: observability.SlotSkippedCursorSkip, FirstSlot: int64(gap.FirstSlot), LastSlot: int64(gap.LastSlot),
			Reason: string(gap.ReasonCode), GapGuard: observability.SkipGapProgressOnly, InFlightSlot: facts.InFlightSlot,
		})
	}
	return facts.Status
}

// blockUndecodableTimeline is a source error that is a timeline which does
// not decode, or a timeline key that is not there at all, as a blocked
// source; every other error as it is. A refusal the source already
// classified keeps its classification.
func blockUndecodableTimeline(err error) error {
	var undecodable *controlplane.DeterministicScheduleError
	var blocked *SourceBlockedError
	var retry *SourceRetryError
	timeline := errors.As(err, &undecodable) || errors.Is(err, controlplane.ErrScheduleTimelineAbsent)
	if err == nil || !timeline || errors.As(err, &blocked) || errors.As(err, &retry) {
		return err
	}
	return &SourceBlockedError{Err: err}
}

func failClosedScheduleNavigation(err error) error {
	var deterministic *controlplane.DeterministicScheduleError
	if errors.Is(err, controlplane.ErrScheduleUnavailable) || errors.Is(err, ErrScheduleFactsInvalid) ||
		errors.Is(err, ErrProgressOffSchedule) || errors.As(err, &deterministic) {
		return &SourceBlockedError{Err: err}
	}
	return err
}

func (source *ProductionSlotSource) validateSchedule(
	schedule execution.FrozenQueryGroupSchedule,
	nextSlot execution.EvaluationTime,
) error {
	if err := schedule.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrScheduleFactsInvalid, err)
	}
	if schedule.Segment.QueryGroup != source.queryGroup || !schedule.Segment.Contains(nextSlot) {
		return ErrProgressOffSchedule
	}
	return nil
}

func (source *ProductionSlotSource) firstAvailableSchedule(
	ctx context.Context,
	schedule execution.FrozenQueryGroupSchedule,
) (execution.FrozenQueryGroupSchedule, execution.EvaluationTime, bool, error) {
	for {
		if err := schedule.Validate(); err != nil || schedule.Segment.QueryGroup != source.queryGroup {
			return execution.FrozenQueryGroupSchedule{}, 0, false, ErrScheduleFactsInvalid
		}
		if next, ok := schedule.FirstSlot(); ok {
			return schedule, next, false, nil
		}
		if schedule.Segment.End == nil {
			return execution.FrozenQueryGroupSchedule{}, 0, false, ErrScheduleFactsInvalid
		}
		boundary := *schedule.Segment.End
		retired, err := source.isRetiredBoundary(ctx, boundary)
		if err != nil {
			return execution.FrozenQueryGroupSchedule{}, 0, false, err
		}
		if retired {
			return schedule, boundary, true, nil
		}
		successor, err := source.catalog.ReadSuccessorFrozenSchedule(ctx, source.queryGroup, boundary)
		if err != nil {
			return execution.FrozenQueryGroupSchedule{}, 0, false, err
		}
		if successor.Segment.Start < boundary {
			return execution.FrozenQueryGroupSchedule{}, 0, false, ErrScheduleFactsInvalid
		}
		schedule = successor
	}
}

// initialOwnership resolves the ownership facts a Slot decision opens with.
//
// The Runner confirms the same two facts immediately before calling Next, with
// nothing but a local time comparison in between, so that reading is inherited
// rather than asked again. It is also the reading the Slot is dispatched under:
// the source used to read ownership again after each piece of real elapsed
// work -- a Progress load, a retirement decision, a Snapshot read -- but none of
// that work writes, and the first write the Slot makes is a fenced script that
// reads the fence at the moment it writes. A lease lost in between is refused
// there, by the same fence (A1.2).
func (source *ProductionSlotSource) initialOwnership(
	ctx context.Context,
	at time.Time,
) (ownership.AssignmentRecord, execution.OwnerFence, error) {
	if verified, ok := verifiedOwnershipFrom(ctx, source.queryGroup); ok &&
		source.acceptAssignment(verified.assignment) == nil && source.acceptFence(verified.fence) == nil {
		return verified.assignment, verified.fence, nil
	}
	return source.currentOwnership(ctx, at)
}

// currentOwnership takes one fresh reading of the two facts a Slot decision
// acts on. It is one store round trip, not two, because the fence check has to
// read the Assignment's desired worker to answer at all - so the record comes
// back with the verdict for the cost of one HMGET instead of one HGET.
//
// This is not a cache and does not weaken the rule above it. Every call here
// still goes to the store and still describes the instant it was made; what
// changed is that the two facts now describe the SAME instant, which two round
// trips cannot promise - the Control Leader can publish a new Assignment
// between them, and the old order would then judge a new Assignment against a
// fence checked before it existed.
//
// The order it replaces read the Assignment first, so that a Query Group this
// worker no longer owns cost one round trip to discover rather than two. That
// traded the common case for the rare one, and production says how rare: over
// one 283-second window a Worker sent 87,523 Assignment HGETALLs against
// 93,291 fence scripts, so essentially no call stopped after the first read and
// the saving was never taken. The merged call costs one round trip in both
// cases, so the trade is gone rather than reversed.
func (source *ProductionSlotSource) currentOwnership(
	ctx context.Context,
	at time.Time,
) (ownership.AssignmentRecord, execution.OwnerFence, error) {
	fence, assignment, err := source.session.ValidateCurrentWithAssignment(ctx, at)
	if err != nil {
		return ownership.AssignmentRecord{}, execution.OwnerFence{}, err
	}
	if err := source.acceptAssignment(assignment); err != nil {
		return ownership.AssignmentRecord{}, execution.OwnerFence{}, err
	}
	if err := source.acceptFence(fence); err != nil {
		return ownership.AssignmentRecord{}, execution.OwnerFence{}, err
	}
	return assignment, fence, nil
}

// acceptAssignment and acceptFence hold the rules for what this worker may act
// on. They are named so an inherited reading is judged by the same rules as a
// freshly read one; if the two ever drifted, the inherited path would be
// trusting facts the read path would have refused.
func (source *ProductionSlotSource) acceptAssignment(assignment ownership.AssignmentRecord) error {
	if err := assignment.Validate(); err != nil {
		return err
	}
	if assignment.QueryGroup != source.queryGroup || assignment.DesiredWorkerID != source.workerID {
		return ownership.ErrNotDesired
	}
	return nil
}

func (source *ProductionSlotSource) acceptFence(fence execution.OwnerFence) error {
	if fence.QueryGroup != source.queryGroup || fence.OwnerID != source.workerID ||
		fence.OwnerEpoch == 0 || fence.LeaseToken == "" {
		return ownership.ErrStaleFence
	}
	return nil
}

func sameAssignment(left, right ownership.AssignmentRecord) bool {
	return left.QueryGroup == right.QueryGroup && left.DesiredWorkerID == right.DesiredWorkerID &&
		left.AssignmentGeneration == right.AssignmentGeneration
}

var _ SlotSource = (*ProductionSlotSource)(nil)
