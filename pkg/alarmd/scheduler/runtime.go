// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

var ErrSlotInFlight = errors.New("alarmd scheduler: Query Group Slot is already in flight")

// SlotInFlightError is a round turned away from its Query Group's flight,
// and what held it (FlightHeldBy*). It is ErrSlotInFlight.
type SlotInFlightError struct{ HeldBy string }

func (err *SlotInFlightError) Error() string {
	return ErrSlotInFlight.Error() + ", held by " + err.HeldBy
}

func (err *SlotInFlightError) Is(target error) bool { return target == ErrSlotInFlight }

var errExecutionAdmissionDenied = errors.New("alarmd scheduler: execution admission denied")

type SourceRetryError struct{ Err error }

func (err *SourceRetryError) Error() string {
	return "alarmd scheduler: temporary Slot source failure: " + err.Err.Error()
}

func (err *SourceRetryError) Unwrap() error { return err.Err }

type SourceBlockedError struct{ Err error }

func (err *SourceBlockedError) Error() string {
	return "alarmd scheduler: blocked exact Slot facts: " + err.Err.Error()
}

func (err *SourceBlockedError) Unwrap() error { return err.Err }

// ReasonCode is the word a blocked round is named by: SCHEDULE_UNREADABLE
// when what blocked it is a schedule timeline that does not decode,
// SCHEDULE_MISSING when the timeline's key is not there at all, and
// BLOCKED_EXACT_SET_UNAVAILABLE for the rest. The timeline case used to read
// as the other word, which says the control plane handed nothing to run;
// told apart, a timeline whose bytes are corrupt is a reading rather than an
// inference.
func (err *SourceBlockedError) ReasonCode() execution.ReasonCode {
	var undecodable *controlplane.DeterministicScheduleError
	if err != nil && errors.As(err.Err, &undecodable) {
		return execution.ReasonCode(contract.ReasonScheduleUnreadable)
	}
	if err != nil && errors.Is(err.Err, controlplane.ErrScheduleTimelineAbsent) {
		return execution.ReasonCode(contract.ReasonScheduleMissing)
	}
	return execution.ReasonBlockedExactSetUnavailable
}

// ViewNotExecutableError is a Slot source, or the executor, refusing a
// Query Group its Worker's installed executable view does not yet allow
// (decision-016 batch 4b): the view does not carry it, or the Assignment
// record the renewal brought does not agree with the view on its content
// or timeline. Reason is the gate's own word for which. The Runner ends
// the round as view_not_executable and comes back on the same backoff a
// blocked source gets - the record's word arrives by renewal and the view's
// by delta, so the next round asks again. AwaitingView says the refusal is
// that one wait: the Worker holds the Query Group's lease and its view has
// not carried the Query Group yet -- every Query Group at a Worker's start,
// and each one that moves to it.
type ViewNotExecutableError struct {
	Reason       string
	AwaitingView bool
	// RetryWithin bounds how long the Runner waits before asking again; zero
	// leaves it on the blocked source's backoff. What a refusal waits for
	// arrives by the view's delta or the lease's renewal, and B4 §2 bounds
	// the view's lag behind the record by the renewal interval plus the
	// delta's propagation, so the gate names the renewal interval here: a
	// refused Query Group is asked again within it however often it was
	// refused, and a growing backoff past it only keeps the Query Group
	// dark after the view has come.
	RetryWithin time.Duration
}

func (err *ViewNotExecutableError) Error() string {
	return "alarmd scheduler: the executable view does not allow this Query Group: " + err.Reason
}

type FrozenSlot struct {
	ExpiredRange                   *execution.ExpiredRangeProjectionV1
	ShortPeriodCohort              string
	Contract                       execution.FrozenExecutionContractRef
	DuePlanTargets                 execution.FrozenDuePlanTargets
	EarliestQueryDeadlineUnixMilli int64
	RecoveryUntilUnixMilli         int64
	KeepUntilUnixMilli             int64
	Dispatch                       SlotDispatchContext
	ExpectedNextSlot               execution.EvaluationTime
	Recovery                       SlotRecoveryFacts
	// SourcesConsumed is which of the group's Plans consumed their pieces'
	// sources, as the Progress this Slot was navigated from said them, for
	// its request (execution.SlotExecutionRequest.SourcesConsumed).
	SourcesConsumed *execution.PlansConsumed
	// FollowingSlot is the Slot the frozen schedule has after this one, zero
	// when the Segment it was frozen from ends first. Observation only: the
	// lookback reads it to know when the Query Group reads next.
	FollowingSlot execution.EvaluationTime
	// Missed is the missed rounds of the Progress this Slot was navigated
	// from, and TriggerWindow the longest trigger window of its due Plans:
	// what its Reask is planned by (PlanReask).
	Missed        *execution.MissedRounds
	TriggerWindow uint32
}

// SlotDispatchContext contains current, replaceable execution authority. It is
// deliberately separate from FrozenExecutionContractRef and business identity.
type SlotDispatchContext struct {
	Operation            execution.Operation
	OwnerFence           execution.OwnerFence
	AssignmentGeneration uint64
	// ContentScope is the content the Slot runs under, the ObjectDigest of
	// the Segment it was frozen from; the Slot's fenced writes declare it
	// (execution.SlotExecutionRequest.ContentScope). Empty for a Segment
	// that predates content addressing.
	ContentScope string
	// SegmentSkip is the Assignment record's segment skip word as the Slot
	// read it with its fence (ownership.AssignmentRecord.SegmentSkip): the
	// epoch of the Leader that let the Slot leave its stable members'
	// writes out, zero for none (execution.SlotExecutionRequest.SegmentSkip).
	SegmentSkip uint64
	// SegmentSkipNoData is the record's word for the no-data family, read
	// with it (ownership.AssignmentRecord.SegmentSkipNoData).
	SegmentSkipNoData uint64
}

func (slot FrozenSlot) Validate(queryGroup execution.QueryGroupIdentity) error {
	if err := slot.Contract.Validate(); err != nil {
		return err
	}
	if err := slot.DuePlanTargets.Validate(slot.Contract); err != nil {
		return err
	}
	if slot.EarliestQueryDeadlineUnixMilli <= int64(slot.Contract.Slot.EvaluationTime)*1000 {
		return errors.New("alarmd scheduler: earliest query deadline must follow the frozen evaluation time")
	}
	if slot.RecoveryUntilUnixMilli <= slot.EarliestQueryDeadlineUnixMilli ||
		slot.KeepUntilUnixMilli <= slot.RecoveryUntilUnixMilli {
		return errors.New("alarmd scheduler: recovery and retention boundaries are invalid")
	}
	if err := slot.Dispatch.Operation.Validate(); err != nil || slot.Dispatch.AssignmentGeneration == 0 {
		return errors.New("alarmd scheduler: valid dispatch context is required")
	}
	if err := slot.Recovery.validate(slot.Dispatch.Operation); err != nil {
		return err
	}
	if err := slot.Dispatch.OwnerFence.Validate(slot.Contract); err != nil {
		return err
	}
	if slot.ExpiredRange != nil {
		if err := slot.ExpiredRange.Validate(); err != nil {
			return err
		}
		if slot.ExpectedNextSlot != slot.ExpiredRange.First.Contract.Slot.EvaluationTime || slot.Contract != slot.ExpiredRange.Last.Contract {
			return errors.New("alarmd scheduler: range differs from persisted head or frozen tail")
		}
	} else if slot.ExpectedNextSlot != slot.Contract.Slot.EvaluationTime {
		return errors.New("alarmd scheduler: frozen Slot does not match Query Group Progress")
	}
	if slot.Contract.Slot.QueryGroup != queryGroup {
		return errors.New("alarmd scheduler: frozen Slot does not match Query Group Progress")
	}
	return nil
}

type OwnerSession interface {
	ValidateCurrent(context.Context, time.Time) (execution.OwnerFence, error)
	// Deadline is the instant, on this process's clock, after which the
	// Session no longer admits work on its lease; under a pending content
	// change it is the change's effective time. The Runner hands it to the
	// executor as the attempt's execution.LeaseAuthority, which the output
	// sink consults before starting a batch (decision-016). Required, not
	// discovered: a session without it would leave every batch admitted
	// against no lease at all, with nothing failing to say so.
	Deadline() time.Time
	// NoteContentScope tells the session the content scope of the Slot
	// about to run, so its renewals say what the holder runs (a holder
	// already on a pending change's content is not capped at the change).
	// Required, like Deadline: a session without it would have every
	// renewal capped at every content change, and the Query Group would
	// hand itself over on each one with nothing failing to say why.
	NoteContentScope(string)
	// ValidateCurrentWithAssignment is ValidateCurrent plus the Assignment
	// record naming the fence owner, from one store round trip. The Runner
	// opens every attempt with it and hands the result to the SlotSource, which
	// is what lets an idle attempt cost one round trip instead of three. It is
	// a required method rather than an optional one a type assertion discovers,
	// because a session without it would quietly restore the old cost on the
	// hottest path in the process with nothing failing to say so.
	ValidateCurrentWithAssignment(context.Context, time.Time) (execution.OwnerFence, ownership.AssignmentRecord, error)
}

// verifiedOwnership carries ownership facts the Runner has already confirmed
// with the store into the SlotSource call that runs inside the same attempt.
//
// It travels on the context rather than on the SlotSource interface because it
// is an optimization one particular pairing can make, not a fact every
// SlotSource has to accept: a source that does not know about it, or a session
// that cannot produce a record, still reads the facts itself and behaves as it
// always did.
type verifiedOwnership struct {
	queryGroup execution.QueryGroupIdentity
	assignment ownership.AssignmentRecord
	fence      execution.OwnerFence
}

type verifiedOwnershipKey struct{}

// withVerifiedOwnership publishes facts only if they are complete and internally
// consistent. Anything less is dropped rather than passed on, so a partial
// reading can never reach a Slot decision as if it had been confirmed: the
// source simply reads for itself, exactly as it did before this hand-off.
func withVerifiedOwnership(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	assignment ownership.AssignmentRecord,
	fence execution.OwnerFence,
) context.Context {
	if assignment.Validate() != nil || assignment.QueryGroup != queryGroup ||
		assignment.DesiredWorkerID != fence.OwnerID || fence.QueryGroup != queryGroup {
		return ctx
	}
	return context.WithValue(ctx, verifiedOwnershipKey{},
		verifiedOwnership{queryGroup: queryGroup, assignment: assignment, fence: fence})
}

func verifiedOwnershipFrom(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (verifiedOwnership, bool) {
	verified, ok := ctx.Value(verifiedOwnershipKey{}).(verifiedOwnership)
	return verified, ok && verified.queryGroup == queryGroup
}

// SlotDueFacts is what one Next call learned about its Query Group's schedule,
// over and above the Slot itself. A caller that indexes Query Groups by when
// they can next become due reads it instead of paying for a second call to
// find out.
//
// It is a return value rather than something a caller discovers with a type
// assertion. A source that did not fill it in would leave every Query Group it
// serves without a bound, every idle dispatch would be paid in full again, and
// no metric would separate that from a deployment where the index is simply
// not helping.
type SlotDueFacts struct {
	// AwaitingPredecessor is a Slot not frozen because its Query Group waits
	// on the group a moved Plan left (readhold.AwaitingPredecessorError):
	// which, since and until when, for a reader to see the wait as one.
	AwaitingPredecessor *readhold.AwaitingPredecessorError
	// NextSlotUnix is the evaluation time of the Slot a not-due return waits
	// for, or of the Slot frozen and waiting for its data: the grid point,
	// as against NotDueUntilUnix, when it becomes runnable. Zero where none.
	NextSlotUnix int64
	// NotDueUntilUnix is the wall-clock second before which the facts this call
	// read say Next cannot return a due Slot. It is filled in only on a not-due
	// return; zero means the call carries no bound and the Query Group must be
	// treated as due now. Truncation to the second is toward the past, which is
	// the safe direction: an early bound costs one more call, a late one would
	// hold back a Slot that is already due. A Slot waiting for its read is
	// judged by the millisecond (DueAtUnixMilli) and carries the second before
	// the one its read falls in, so the due index offers its Query Group ahead
	// of the read rather than at the tick after it.
	NotDueUntilUnix int64
	// DueAtUnixMilli is the instant a first round waiting for its read first
	// answers due, on a not-due return of that wait; zero otherwise. The Runner
	// reports it as its readiness once it is near (NextReadyAt), and the
	// dispatcher's recovery queue starts the round at it.
	DueAtUnixMilli int64
	// IntervalSeconds is the shortest evaluation interval among the Plans due at
	// the Slot this call resolved. It is the number shortPeriodCohort already
	// derives its cohort from, so carrying it out costs no extra read, and it is
	// what tells a reader how late a wake that has not happened really is: sixty
	// seconds is nothing to an hourly Plan and six missed evaluations to a
	// ten-second one.
	IntervalSeconds int64
	// Retired reports that this Query Group has no successor Slot because its
	// schedule is retired. A retirement can be revoked by a later publication,
	// so how long to wait before asking again is the caller's decision; the
	// source only says that this, and not a future Slot, is why it is not due.
	Retired bool
}

type SlotSource interface {
	Next(context.Context, execution.QueryGroupIdentity) (FrozenSlot, bool, SlotDueFacts, error)
}

type Executor interface {
	Execute(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error)
}

// ExecutionAdmission applies process-local concurrency bounds after the
// Runner has resolved the authoritative frozen operation and before it enters
// Access or the execution coordinator.
type ExecutionAdmission func(execution.Operation) (release func(), admitted bool)

// FlightCoordinator is one process-wide gate keyed by Query Group. It keeps
// query execution single-flight without introducing a Redis business lock.
type FlightCoordinator struct {
	mu sync.Mutex
	// active is each Query Group's flight held now, by what; released is
	// told of each Query Group whose hold turned a Slot away, once the hold
	// ends (OnTurnedAwayReleased).
	active          map[execution.QueryGroupIdentity]flightHold
	released        func(execution.QueryGroupIdentity)
	recoveryEnabled bool
	limits          RecoveryLimits
	now             func() time.Time
	// holds is the last day's normal permit holds (HoldReference).
	holds HourlyDurations
	// postQueryTails is the last day's post-query tails: from a Slot's query
	// returning - for a Slot read in slices, its last slice returning - to the
	// Slot returning (PostQueryTail).
	postQueryTails HourlyDurations
	// live is the runtime's live reserve, which also keeps each Query
	// Group's own tails and the Slots that overran (SetLiveReserve); nil
	// keeps only the pooled tails.
	live *execution.LiveReserve
	// recoveryAcquires is the part of permitAcquires asked by a recovery
	// operation; normalRequests the normal ones by second.
	recoveryAcquires uint64
	normalRequests   SecondPeak
	// heldPeak is the most permits held at once, lookback included, by
	// second over the last minute.
	heldPeak               SecondMax
	normalWaiters          []*queryPermitWaiter
	recoveryWaiters        []*queryPermitWaiter
	recoveryChannelWaiters []*recoveryChannelWaiter
	lastNormalQG           execution.QueryGroupIdentity
	lastRecoveryQG         execution.QueryGroupIdentity
	queryInflight          int
	recoveryInflight       int
	nextRecovery           bool
	permitSequence         uint64
	observer               observability.Observer
	inflightByOp           map[execution.Operation]int
	// permitAcquires counts callers that asked for a query permit and
	// permitQueued those that did not get one immediately. Cumulative, because
	// the state they describe begins and ends between two reads of any gauge.
	permitAcquires uint64
	permitQueued   uint64
	// permitSecondsByOp accumulates how long permits were actually held.
	//
	// The inflight counts above are an instantaneous reading, and an
	// instantaneous reading cannot answer "how full was the budget over the last
	// five minutes" -- the question the budget is sized against. Occupancy
	// integrated over time can, and being a counter it survives being sampled at
	// an arbitrary moment, which a gauge does not.
	permitSecondsByOp map[execution.Operation]float64
	// heldPermits is what is occupied right now, with the moment it was granted.
	// It exists so occupancy can include permits that have not been released
	// yet; without it a permit that never comes back contributes nothing, which
	// is the opposite of what should happen.
	heldPermits map[uint64]heldPermit
	// lookbackInflight, lookbackHeld and lookbackSeconds are the lookback's
	// share of the query budget: counted into queryInflight, the process
	// total, and nowhere else. See lookback_permit.go.
	lookbackInflight int
	lookbackHeld     map[uint64]heldPermit
	lookbackSeconds  float64
	// missedWaiters, missedInflight, missedHeld and missedSeconds are the
	// missed reads' (missed_permit.go), counted as the lookback's are.
	missedWaiters  []*missedReadWaiter
	missedInflight int
	missedHeld     map[uint64]time.Time
	missedSeconds  float64
}

type heldPermit struct {
	operation execution.Operation
	since     time.Time
	// yield is a lookback permit's, closed when it is asked to yield; nil
	// once it has been, and on every other permit.
	yield chan struct{}
}

func NewFlightCoordinator() *FlightCoordinator {
	return &FlightCoordinator{active: make(map[execution.QueryGroupIdentity]flightHold), now: time.Now}
}

func NewFlightCoordinatorWithRecovery(
	limits RecoveryLimits,
	now func() time.Time,
	observers ...observability.Observer,
) (*FlightCoordinator, error) {
	if err := limits.Validate(); err != nil || now == nil {
		return nil, ErrRecoveryLimitsInvalid
	}
	return &FlightCoordinator{active: make(map[execution.QueryGroupIdentity]flightHold), recoveryEnabled: true,
		limits: limits, now: now, nextRecovery: true, observer: observability.Multi(observers...),
		inflightByOp:      make(map[execution.Operation]int),
		permitSecondsByOp: make(map[execution.Operation]float64),
		heldPermits:       make(map[uint64]heldPermit)}, nil
}

// QueryPermitOccupancy is how much of the query permit budget is in use.
//
// It is read at scrape time rather than pushed on permit events. A pushed
// gauge reports whatever the last event left behind, so between two events it
// says nothing about now -- and permit events are exactly the moments when the
// count is about to change, which biases the reading toward the boundary.
type QueryPermitOccupancy struct {
	// Inflight is how many permits are held right now, per operation.
	Inflight map[execution.Operation]int
	// Waiting is how many callers are queued for one, by queue.
	Waiting map[string]int
	// HeldSeconds is cumulative permit-hold time per operation. Its rate over a
	// window is the mean number of permits occupied in that window, which is
	// the number to compare against the configured budget.
	HeldSeconds map[execution.Operation]float64
	// Budget is the configured ceiling, so a reader does not have to find the
	// deployment's configuration to know what the occupancy is out of.
	Budget         int
	RecoveryBudget int
	// Acquires and Queued are cumulative: how many callers asked for a permit,
	// and how many of those did not get one immediately and had to wait.
	//
	// Neither gauge above can answer whether the budget is the constraint. The
	// budget filling and a caller queueing behind it happens and resolves inside
	// one sampling interval, so Waiting reads zero at almost every instant it is
	// read, and Inflight reads whatever phase the read lands in. A reader with
	// only those two concludes there is headroom on a deployment where most
	// queries wait -- and the conclusion is drawn from instruments that cannot
	// see the state being ruled out.
	//
	// Counted at the same point, over the same population, so Queued/Acquires is
	// a share and not a ratio between two different things.
	Acquires uint64
	Queued   uint64
	// LookbackInflight and LookbackHeldSeconds are the lookback's permits,
	// apart from every Operation: part of the process's occupancy, never of
	// normal's or recovery's.
	LookbackInflight    int
	LookbackHeldSeconds float64
	// MissedInflight and MissedHeldSeconds are the missed reads' permits, as
	// apart as the lookback's; how many wait for one is in Waiting.
	MissedInflight    int
	MissedHeldSeconds float64
	// PeakHeld is the most permits held at once in the last minute, the
	// lookback's included. Inflight is an instant and the held seconds a
	// mean; this is the one of the three that says how close the work came to
	// the budget, which is what a reader compares the budget against.
	PeakHeld int
}

// QueryPermitOccupancySource reports live occupancy.
type QueryPermitOccupancySource func() QueryPermitOccupancy

// QueryPermitOccupancy reports the current occupancy of the permit budget.
func (coordinator *FlightCoordinator) QueryPermitOccupancy() QueryPermitOccupancy {
	occupancy := QueryPermitOccupancy{
		Inflight: make(map[execution.Operation]int, 4), Waiting: make(map[string]int, 2),
		HeldSeconds: make(map[execution.Operation]float64, 4),
	}
	if coordinator == nil {
		return occupancy
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	for operation, count := range coordinator.inflightByOp {
		occupancy.Inflight[operation] = count
	}
	for operation, seconds := range coordinator.permitSecondsByOp {
		occupancy.HeldSeconds[operation] = seconds
	}
	occupancy.Acquires, occupancy.Queued = coordinator.permitAcquires, coordinator.permitQueued
	// Permits still held have not been added to the total yet, so a query that
	// ran for the whole window would otherwise contribute nothing to it -- and a
	// permanently stuck permit, the one most worth seeing, would contribute
	// nothing forever. Counting the elapsed part keeps the total continuous:
	// when the permit is finally released its full duration moves from here into
	// the accumulator, and nothing is double counted.
	at := coordinator.now()
	for _, held := range coordinator.heldPermits {
		if elapsed := at.Sub(held.since); elapsed > 0 {
			occupancy.HeldSeconds[held.operation] += elapsed.Seconds()
		}
	}
	occupancy.LookbackInflight, occupancy.LookbackHeldSeconds = coordinator.lookbackInflight, coordinator.lookbackSeconds
	// A permit taken more than a minute ago and still held is not in the
	// minute's grants, and is still part of the peak.
	occupancy.PeakHeld = max(coordinator.heldPeak.Max(at), coordinator.queryInflight)
	for _, held := range coordinator.lookbackHeld {
		if elapsed := at.Sub(held.since); elapsed > 0 {
			occupancy.LookbackHeldSeconds += elapsed.Seconds()
		}
	}
	occupancy.MissedInflight, occupancy.MissedHeldSeconds = coordinator.missedInflight, coordinator.missedSeconds
	for _, since := range coordinator.missedHeld {
		if elapsed := at.Sub(since); elapsed > 0 {
			occupancy.MissedHeldSeconds += elapsed.Seconds()
		}
	}
	occupancy.Waiting["missed"] = len(coordinator.missedWaiters)
	occupancy.Waiting["normal"] = len(coordinator.normalWaiters)
	occupancy.Waiting["recovery"] = len(coordinator.recoveryWaiters) + len(coordinator.recoveryChannelWaiters)
	occupancy.Budget = coordinator.limits.ProcessQueryPermits
	occupancy.RecoveryBudget = coordinator.limits.RecoveryQueryPermits
	return occupancy
}

// Flight holders, closed: what holds a Query Group's flight. A Slot turned
// away from a flight held by anything but a Slot is told what held it, and
// is not an unexplained failure.
const (
	FlightHeldBySlot        = "slot"
	FlightHeldBySupplement  = "supplement"
	FlightHeldByMaintenance = "maintenance"
)

// flightHold is one Query Group's flight held: by what, and whether it
// turned a Slot away.
type flightHold struct {
	holder     string
	turnedAway bool
}

// TryMaintenance shares the QG's existing flight exclusion with detection.
// It never queues: maintenance yields to an executing Slot and retries later.
func (coordinator *FlightCoordinator) TryMaintenance(queryGroup execution.QueryGroupIdentity) (func(), bool) {
	release, _, acquired := coordinator.tryAcquireAs(queryGroup, FlightHeldByMaintenance)
	return release, acquired
}

// TrySupplement is TryMaintenance for a supplement of a completed Slot.
func (coordinator *FlightCoordinator) TrySupplement(queryGroup execution.QueryGroupIdentity) (func(), bool) {
	release, _, acquired := coordinator.tryAcquireAs(queryGroup, FlightHeldBySupplement)
	return release, acquired
}

// OnTurnedAwayReleased has told be called with each Query Group whose
// flight, held by a supplement or maintenance, turned a Slot away, once
// that hold ends: the Slot can run now, and need not wait for its next turn.
// told is called outside the coordinator's lock and must not block.
func (coordinator *FlightCoordinator) OnTurnedAwayReleased(told func(execution.QueryGroupIdentity)) {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	coordinator.released = told
	coordinator.mu.Unlock()
}

// FlightHeld reports what holds the Query Group's flight now, if anything.
func (coordinator *FlightCoordinator) FlightHeld(queryGroup execution.QueryGroupIdentity) (string, bool) {
	if coordinator == nil {
		return "", false
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	hold, held := coordinator.active[queryGroup]
	return hold.holder, held
}

// tryAcquireAs takes the Query Group's flight for holder, or says what
// holds it. A Slot turned away from a hold that is not a Slot's marks it,
// and its end is told (OnTurnedAwayReleased).
func (coordinator *FlightCoordinator) tryAcquireAs(queryGroup execution.QueryGroupIdentity, holder string) (func(), string, bool) {
	if coordinator == nil {
		return nil, "", false
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if hold, exists := coordinator.active[queryGroup]; exists {
		if holder == FlightHeldBySlot && hold.holder != FlightHeldBySlot && !hold.turnedAway {
			hold.turnedAway = true
			coordinator.active[queryGroup] = hold
		}
		return nil, hold.holder, false
	}
	coordinator.active[queryGroup] = flightHold{holder: holder}
	return func() {
		coordinator.mu.Lock()
		hold, held := coordinator.active[queryGroup]
		delete(coordinator.active, queryGroup)
		told := coordinator.released
		coordinator.mu.Unlock()
		if held && hold.turnedAway && told != nil {
			told(queryGroup)
		}
	}, "", true
}

// Runner is bound to one owned Query Group. normal, retry, replay and probe use
// this same single-flight path and the same frozen Slot contract.
type Runner struct {
	// stage is the execution in flight under this Runner's flight: where it
	// has got to (the Runner enters the source and the execution, the
	// coordinator the phases inside it), the deadline it runs under, and
	// whether it has begun to commit. Cleared when the execution returns, so
	// a round still waiting for the flight, or a supplement holding it, is
	// never judged by the last execution's deadline. Read from the
	// watchdog's goroutine.
	stage      execution.StageMarker
	queryGroup execution.QueryGroupIdentity
	session    OwnerSession
	// local, when set, answers an attempt's ownership check from the lease
	// and the installed view before the store is asked (local_ownership.go);
	// countLocal counts each check.
	local      LocalOwnership
	countLocal func(outcome, reason string)
	source     SlotSource
	executor   Executor
	flights    *FlightCoordinator
	now        func() time.Time
	attempt    *recoveryAttempt
	// outputAwaySince is the first Slot whose events could not be written for
	// the output being away, zero once one completed by its query.
	outputAwaySince execution.FrozenExecutionContractRef
	// completedHere is whether a Slot completed by its query under this
	// Runner: until one did, whether the output was away before it is not
	// known here.
	completedHere bool
	// heldUntil is when the last Slot with an attempt that asks for it again
	// (recoveryAttempt.askAgain) was done with, zero for none: the Slots due
	// by then waited behind it (asksAgain). A known cross-piece wait
	// extends this only through the Slot actually held.
	heldUntil time.Time
	// shareRefusal counts the deterministic share refusals of the Slot this
	// Runner is retrying (share_refusal.go): in memory, beside attempt.
	shareRefusal   *shareRefusalState
	sourceFailures uint32
	sourceNextAt   time.Time
	// nextDueAt is the read the next Slot's first round waits for, from the
	// source's last not-due answer (SlotDueFacts.DueAtUnixMilli); zero when
	// that answer named none.
	nextDueAt time.Time
	// lastExecutionReturnedAt is when this Runner's latest execution came
	// back: until then the Runner could start nothing else of its Query Group.
	lastExecutionReturnedAt time.Time
	dueBound                RunnerDueBound
	queryCooldown           queryCooldownState
	// cooldownMemory, cooldownStore, cooldownLoaded and cooldownFence carry
	// the pool membership across Runners: what it remembers of the pool, the
	// store it is kept in, whether it has been read back, and the fence the
	// writes go under.
	cooldownMemory queryCooldownMemory
	cooldownStore  QueryCooldownStore
	cooldownLoaded bool
	cooldownFence  execution.OwnerFence
	// heldBy is what the previous round did, carried forward so the next
	// round's Slot can report what kept it from running. It is the Runner's
	// own word -- the same one run_one_return_total counts -- and is read on
	// the far side of the source call, which is why it has to survive the
	// round that produced it rather than being passed down it.
	heldBy observability.HeldByFacts
	// skipObserver and lookbackBusy report the Slots this Runner's rounds
	// finalise as skipped (WithSlotSkipReport); nil reports none.
	skipObserver observability.Observer
	lookbackBusy LookbackBusy
	// nextDeadline is the query deadline of the Slot this Runner froze and did
	// not complete -- deferred for readiness, refused admission, or failed and
	// backing off -- so a dispatcher can order it against the others by when
	// its work stops being worth doing. Zero once the Slot completes or the
	// source says nothing is due.
	nextDeadline time.Time
}

// DueVerdict is what one round was able to say about whether its Query Group
// was due.
//
// A round that never reached the schedule - it lost a single-flight race, it
// was cancelled, its ownership check failed - says nothing about dueness.
// Counting that silence as either answer would put noise into the one counter
// whose whole purpose is to falsify the index, and a falsifier that also counts
// non-violations cannot be read.
type DueVerdict uint8

const (
	DueVerdictUnknown DueVerdict = iota
	DueVerdictDue
	DueVerdictNotDue
)

// RunnerDueBound is what the Runner knows, once a round has returned, about
// when this Query Group is worth running again.
//
// It is read after the round rather than returned by it for the same reason
// NextReadyAt is: the dispatcher already reads the Runner's own view of its
// next attempt at exactly that point, and the two answers belong together.
type RunnerDueBound struct {
	// NotDueUntilUnix is the wall-clock second before which nothing this Runner
	// can do will produce a due Slot. Zero means due now, which is what every
	// round that could not establish a bound reports.
	NotDueUntilUnix int64
	// IntervalSeconds is the shortest evaluation interval among the Plans due at
	// that second, when the round got far enough to know it.
	IntervalSeconds int64
	// Deferred says the bound came from this Runner's own backoff rather than
	// from the schedule. The distinction decides two things: a publication can
	// only make a schedule bound arrive earlier, never a backoff one, and a
	// matured backoff belongs in the recovery queue, not the ready queue.
	Deferred bool
	// QueryCooldown suppresses queries, but must be revalidated on publication.
	// Unlike Deferred it must not enter the execution-retry delayed queue.
	QueryCooldown bool
	// Retired says the Query Group has no successor Slot at all. A revocation
	// can bring it back, so the caller bounds how long it waits.
	Retired bool
	// Executed says this round resolved a frozen Slot and went on to run it.
	Executed bool
	Verdict  DueVerdict
	// NextSlotUnix is the evaluation time of the Slot the bound waits for:
	// the grid point, where NotDueUntilUnix is when it becomes runnable.
	// Zero where the bound names no Slot.
	NextSlotUnix int64
	// ReadinessHold says a Deferred bound is a frozen Slot waiting for its
	// data, not a failure's backoff.
	ReadinessHold bool
	// AwaitingPredecessor is a not-due bound that is the next Slot not frozen
	// yet, waiting on a predecessor's read hold record (SlotDueFacts).
	AwaitingPredecessor *readhold.AwaitingPredecessorError
}

// DueBound reports what the last completed round concluded. A Runner that has
// not run yet reports the zero bound, which reads as due now - the same answer
// as no entry at all, which is what a caller that indexes these will see for a
// Query Group it has just taken over.
func (runner *Runner) DueBound() RunnerDueBound {
	if runner == nil {
		return RunnerDueBound{}
	}
	return runner.dueBound
}

// recordDueBound turns the decision the round reached into the bound a
// dispatcher can act on. Every return path is named here on purpose: a path
// that fell through to the default would be given "due now", which costs a
// round trip and never hides a Slot, but it should be a decision rather than an
// omission.
func (runner *Runner) recordDueBound(decision string, facts SlotDueFacts) {
	bound := RunnerDueBound{IntervalSeconds: facts.IntervalSeconds}
	switch decision {
	case "source_not_due":
		// The source read the authoritative cursor and the Slot is in the future,
		// or the schedule is retired. This is the bound worth having.
		bound.Verdict = DueVerdictNotDue
		bound.NotDueUntilUnix, bound.Retired, bound.NextSlotUnix = facts.NotDueUntilUnix, facts.Retired, facts.NextSlotUnix
		bound.AwaitingPredecessor = facts.AwaitingPredecessor
	case "source_backoff":
		// The local gate answered before any store read. The Query Group is not
		// due for a reason of its own, which is exactly what deferred means.
		bound.Verdict = DueVerdictNotDue
		bound.Deferred = true
		bound.NotDueUntilUnix = runnerBoundSecond(runner.NextReadyAt())
	case "source_retry", "source_blocked", "view_not_executable":
		// A failed read says nothing about the schedule, so there is no verdict
		// to compare against. The retry backoff is still a real bound.
		bound.Deferred = true
		bound.NotDueUntilUnix = runnerBoundSecond(runner.NextReadyAt())
	case "query_readiness_deferred":
		bound.Verdict, bound.Executed, bound.Deferred = DueVerdictDue, true, true
		bound.NotDueUntilUnix = runnerBoundSecond(runner.NextReadyAt())
		bound.NextSlotUnix, bound.ReadinessHold = facts.NextSlotUnix, true
	case "query_cooldown":
		bound.Verdict = DueVerdictDue
		bound.QueryCooldown = true
		bound.NotDueUntilUnix = runnerBoundSecond(runner.queryCooldown.wakeAt)
	case "execute", "execution_returned", "operation_not_ready", "admission_denied":
		bound.Verdict, bound.Executed = DueVerdictDue, true
		// A completed Slot leaves no backoff and therefore no bound: the cursor
		// has moved and the next call is what establishes the new one. A failed
		// one leaves an attempt backoff, and that is a deferred bound.
		if readyAt := runner.NextReadyAt(); !readyAt.IsZero() {
			bound.Deferred, bound.NotDueUntilUnix = true, runnerBoundSecond(readyAt)
		}
	default:
		// preflight, cancelled, single_flight_busy, ownership_rejected,
		// source_error: no verdict and no bound, so the Query Group is due now.
	}
	runner.dueBound = bound
}

// runnerBoundSecond floors to the second. Flooring is the safe direction: a
// bound one second early costs one extra call, a bound one second late holds
// back a Slot that is already due.
func runnerBoundSecond(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.Unix()
}

func NewRunner(
	queryGroup execution.QueryGroupIdentity,
	session OwnerSession,
	source SlotSource,
	executor Executor,
	flights *FlightCoordinator,
	now func() time.Time,
) (*Runner, error) {
	if queryGroup == "" || session == nil || source == nil || executor == nil || flights == nil || now == nil {
		return nil, errors.New("alarmd scheduler: complete Runner dependencies are required")
	}
	return &Runner{queryGroup: queryGroup, session: session, source: source, executor: executor, flights: flights, now: now}, nil
}

// NextDeadline reports when the next Slot this Runner would run stops being
// worth running: the frozen Slot's query deadline when one is held, else a
// bound derived from the schedule. Zero only when nothing is known, which a
// dispatcher orders after everything that is.
//
// The bound is the next due second plus the shortest interval due there,
// and when the next due second is not known -- the Slot just completed and
// the next one is not frozen until the next round -- the current second plus
// that interval. Both are within the query reserve of the true deadline for
// every cohort (a cohort's deadline is due time plus offset minus reserve,
// and the offset is at least the interval) and order the cohorts the same
// way. The second case is the one the minute's tide found: a ten-second
// Runner back in the ready queue right after completing a Slot carried no
// deadline, ranked behind a thousand minute Slots that did, and was held
// back at the full queue -- the one cohort the ordering exists for.
//
// It is read at the same point NextReadyAt is: a dispatcher deciding what to
// run next needs both, and a Slot that is ready first but expires last is
// exactly the case the two answers have to be read together for.
func (runner *Runner) NextDeadline() time.Time {
	if runner == nil {
		return time.Time{}
	}
	if !runner.nextDeadline.IsZero() {
		return runner.nextDeadline
	}
	bound := runner.dueBound
	if bound.IntervalSeconds <= 0 || bound.Retired {
		return time.Time{}
	}
	if bound.Verdict == DueVerdictNotDue && !bound.Deferred && bound.NotDueUntilUnix > 0 {
		// A Slot's deadline is reckoned from its grid point, whatever it is
		// waiting for.
		if bound.NextSlotUnix > 0 {
			return time.Unix(bound.NextSlotUnix+bound.IntervalSeconds, 0)
		}
		return time.Unix(bound.NotDueUntilUnix+bound.IntervalSeconds, 0)
	}
	return runner.now().Add(time.Duration(bound.IntervalSeconds) * time.Second)
}

// DeclineHung claims the execution in flight as hung when it is past its own
// deadline by more than grace and has not begun to commit
// (execution.StageMarker.Decline), and returns the stage it is stuck in and
// the deadline it overran. A claimed execution writes nothing more. An
// execution with no deadline yet - in the source, or a recovery before access
// has derived its deadline - is not judged, nor is one inside its commit
// boundary.
func (runner *Runner) DeclineHung(now time.Time, grace time.Duration) (string, time.Time, bool) {
	if runner == nil {
		return "", time.Time{}, false
	}
	return runner.stage.Decline(now, grace)
}

// ExecutionDeadline is the deadline the execution in flight runs under, as
// DeclineHung judges it, zero when none is in flight or it has none yet. It
// claims nothing.
func (runner *Runner) ExecutionDeadline() time.Time {
	if runner == nil {
		return time.Time{}
	}
	return runner.stage.Deadline()
}

// NextReadyAt reports when the Runner can make its next QG-local attempt.
// A zero value means there is no active source or execution backoff.
func (runner *Runner) NextReadyAt() time.Time {
	if runner == nil {
		return time.Time{}
	}
	nextAt := runner.sourceNextAt
	if runner.attempt != nil && runner.attempt.nextAt.After(nextAt) {
		nextAt = runner.attempt.nextAt
	}
	// The read a first round waits for, once it is near: the dispatcher then
	// queues the Query Group for that instant and its timer starts the round
	// there, rather than on the tick after the second it falls in. Further
	// off it is not a readiness - the Query Group would wait the rest of its
	// period in the recovery queue - and the due index's bound, the second
	// before the read's, brings the walk to it inside this lead.
	if !runner.nextDueAt.IsZero() && runner.nextDueAt.Sub(runner.now()) <= nextDueLead && runner.nextDueAt.After(nextAt) {
		nextAt = runner.nextDueAt
	}
	return nextAt
}

// nextDueLead is how near a first round's read must be for the Runner to
// report it as its readiness: the two seconds within which a walk on the
// dispatcher's one-second tick, offered the Query Group at the second before
// the read's, reaches it.
const nextDueLead = 2 * time.Second

func (runner *Runner) RunOne(
	ctx context.Context,
) (execution.SlotExecutionResult, bool, error) {
	return runner.runOne(ctx, nil)
}

func (runner *Runner) RunOneAdmitted(
	ctx context.Context,
	admission ExecutionAdmission,
) (execution.SlotExecutionResult, bool, bool, error) {
	if admission == nil {
		return execution.SlotExecutionResult{}, false, false, errors.New("alarmd scheduler: execution admission is required")
	}
	result, attempted, err := runner.runOne(ctx, admission)
	if errors.Is(err, errExecutionAdmissionDenied) {
		return result, attempted, true, nil
	}
	return result, attempted, false, err
}

func (runner *Runner) runOne(ctx context.Context, admission ExecutionAdmission) (result execution.SlotExecutionResult, attempted bool, err error) {
	outcome := "other_error"
	// refusal is what the Slot source or the view said when it refused the
	// round. The outcome names only which of them; the sentence travels
	// beside it, because no later observation of a round that never ran
	// carries it.
	var refusal error
	returned := false
	defer func() {
		if !returned {
			outcome = "panic"
		}
		if runner == nil || runner.flights == nil || runner.flights.observer == nil {
			return
		}
		func() {
			defer func() { _ = recover() }()
			runner.flights.observer.Observe(ctx, observability.Observation{
				Component: observability.ComponentScheduler, Stage: observability.StageRunnerReturned,
				// The outcome is why the round returned, and so its reason.
				Result: observability.ResultTerminal, RunOutcome: outcome, ReasonCode: observability.ReasonCode(outcome),
				Attempted: attempted, Err: refusal,
				// The view's one wait, kept apart from its other refusals:
				// the fleet reads it here, the line it decides a blocked
				// round on.
				AwaitingView: awaitingView(refusal),
				// Carry the object this round belongs to. Observers that only
				// merge context fields would otherwise see an anonymous round:
				// the scheduler path only injects the key into the context for
				// query groups selected for target flow.
				Trace: observability.TraceFields{QueryGroupKey: string(runner.queryGroup)},
			})
		}()
	}()
	result, attempted, err = runner.runOneTracked(ctx, admission, &outcome, &refusal)
	returned = true
	return
}

func (runner *Runner) runOneTracked(
	ctx context.Context,
	admission ExecutionAdmission,
	outcome *string,
	refusal *error,
) (flowResult execution.SlotExecutionResult, flowAttempted bool, flowErr error) {
	decision := "preflight"
	defer func() {
		switch decision {
		case "execution_returned", "query_readiness_deferred", "execute":
			*outcome = "execute_returned"
		default:
			if observability.ValidRunOutcome(decision) {
				*outcome = decision
			} else {
				*outcome = "other_error"
			}
		}
	}()
	var diagnosticReadyAt int64
	if observability.TargetFlowEnabled(ctx) {
		defer func() {
			observability.EmitTargetFlow(ctx, "runner_decision", observability.TraceFields{}, observability.TargetFlowFacts{ExecutionOutcomeKnown: true, ReadyAtMS: diagnosticReadyAt, Decision: decision, Attempted: flowAttempted, Completed: flowResult.Completed, Completion: string(flowResult.CompletionKind)})
		}()
	}
	// One invocation executes at most one frozen Slot. Replay therefore has a
	// fixed one-Slot-per-tick bound instead of a configurable batch surface.
	if runner == nil {
		return execution.SlotExecutionResult{}, false, errors.New("alarmd scheduler: initialized Runner is required")
	}
	// Every round rewrites the bound, including the rounds that establish none.
	// Rewriting on return rather than on dispatch is what lets one reading also
	// answer "was this Query Group dispatched and never seen again": a Runner
	// that hangs leaves its old bound standing and falls behind the wall clock,
	// where a scheme that cleared the entry on dispatch would show nothing at all.
	var sourceFacts SlotDueFacts
	defer func() {
		runner.recordDueBound(decision, sourceFacts)
		runner.rememberHeldBy(decision)
	}()
	// What the previous round did travels into this one, so a Slot that is
	// given up on can name it on its own line. Injected before the source is
	// called because the source is where the decision to give up is taken, and
	// again available to the executor below, which reports the completion.
	ctx = withHeldBy(ctx, runner.heldBy)
	ctx = runner.withLookbackBusy(ctx)
	if err := ctx.Err(); err != nil {
		decision = "cancelled"
		return execution.SlotExecutionResult{}, false, err
	}
	release, heldBy, acquired := runner.flights.tryAcquireAs(runner.queryGroup, FlightHeldBySlot)
	if !acquired {
		decision = "single_flight_busy"
		return execution.SlotExecutionResult{}, false, &SlotInFlightError{HeldBy: heldBy}
	}
	defer release()
	// Under the flight, which is what makes the marker this execution's
	// alone; cleared before the flight is released.
	runner.stage.Begin(execution.SlotStageSource)
	defer runner.stage.Clear()
	ctx = context.WithValue(ctx, rangeFlightContextKey{}, runner.queryGroup)

	// The local backoff decision comes first because it needs nothing from the
	// store. It is free today -- a normal Query Group has no source backoff
	// pending, so the comparison is against a zero time -- but once due Slots
	// are indexed, every Query Group the index suppresses would otherwise pay a
	// round trip to be told what this comparison already knew.
	if !runner.sourceNextAt.IsZero() && runner.now().Before(runner.sourceNextAt) {
		decision = "source_backoff"
		diagnosticReadyAt = runner.sourceNextAt.UnixMilli()
		return execution.SlotExecutionResult{}, false, nil
	}
	// A backoff this round is past is spent, the source's and a failed Slot's
	// alike: NextReadyAt reports the later of the two. Whatever the round
	// returns sets a new one or none; one left behind would be a ready time
	// already gone, and the dispatcher queues a Runner ready since then again
	// on every return, without asking the index. The failed attempt itself is
	// kept, so its failure count still grows its next backoff. The read a
	// first round waited for is spent the same way: this round asks again.
	runner.sourceNextAt, runner.nextDueAt = time.Time{}, time.Time{}
	if runner.attempt != nil && !runner.now().Before(runner.attempt.nextAt) {
		runner.attempt.nextAt = time.Time{}
	}
	// This stays the Runner's own gate rather than moving into the source. It
	// is what separates losing the Query Group from failing to read it: an
	// ownership rejection surfaced from inside Next would be counted as a Slot
	// source failure, and the run_one return mix would stop distinguishing the
	// two. The SlotSource opens with the same question, so the answer is
	// carried into it instead of being asked again.
	confirmedFence, confirmedAssignment, err := runner.validateOwnership(ctx)
	if err != nil {
		decision = "ownership_rejected"
		return execution.SlotExecutionResult{}, false, err
	}
	ctx = withVerifiedOwnership(ctx, runner.queryGroup, confirmedAssignment, confirmedFence)
	runner.restoreQueryCooldown(ctx, confirmedFence)
	decision = "source_next"
	// What the source gives up for a pooled Query Group names the pool
	// (held_by) on its expiry, whatever the round before this one did.
	var pool *observability.HeldByFacts
	if runner.queryCooldownPooled() {
		facts := runner.heldByQueryCooldown()
		pool = &facts
	}
	sourceCtx := withQueryCooldownPooled(withQueryCooldownHeld(ctx, runner.queryCooldownHolds()), pool)
	slot, due, facts, err := runner.source.Next(sourceCtx, runner.queryGroup)
	if pool != nil && err == nil && due && (slot.ExpiredRange != nil || slot.Recovery.Disposition == ReplayExpired) {
		// And so do the skip and completion lines of a Slot it gives up; a
		// probe that runs keeps what the round before it did.
		ctx = withHeldBy(ctx, *pool)
	}
	sourceFacts = facts
	if err != nil {
		// The source's own fenced write - the read hold's freeze - refused
		// by the fence is the owner's refusal, as the check above would
		// have had it: not a source failure, no backoff (014 ⑩ F1).
		if _, refused := ownership.RefusalReason(err); refused {
			// The store said what the view did not, as a refused begin's does:
			// the next attempt checks its fence with the store, whose answer
			// refreshes the lease.
			if fenceRefused(err) {
				runner.noteFenceRefused()
			}
			decision = "ownership_rejected"
			return execution.SlotExecutionResult{}, false, err
		}
		if isViewNotExecutable(err) {
			decision, *refusal = "view_not_executable", err
			return runner.refuseViewNotExecutable(err), true, nil
		}
		*refusal = err
		var retry *SourceRetryError
		var blocked *SourceBlockedError
		if errors.As(err, &retry) || errors.As(err, &blocked) {
			decision = "source_blocked"
			if retry != nil {
				decision = "source_retry"
			}
			runner.sourceFailures++
			runner.sourceNextAt = runner.now().Add(retryDelay(runner.flights.limits, runner.queryGroup, runner.sourceFailures))
			reason := blocked.ReasonCode()
			if retry != nil {
				reason = execution.ReasonCode(contract.ReasonSlotSourceRetry)
			}
			return execution.SlotExecutionResult{Result: observability.ResultRetrying, ReasonCode: reason, SourceRetry: true}, true, nil
		}
	}
	if err != nil || !due {
		decision = "source_error"
		if err == nil {
			decision = "source_not_due"
		}
		if err == nil && !due {
			runner.attempt = nil
			runner.nextDeadline = time.Time{}
			// The source answered, so the failures that grew its backoff are
			// over, as they are below for a due Slot.
			runner.sourceFailures = 0
			if facts.DueAtUnixMilli > 0 {
				runner.nextDueAt = time.UnixMilli(facts.DueAtUnixMilli)
			}
		}
		return execution.SlotExecutionResult{}, false, err
	}
	runner.sourceFailures = 0
	runner.sourceNextAt = time.Time{}
	if err := slot.Validate(runner.queryGroup); err != nil {
		return execution.SlotExecutionResult{}, false, err
	}
	// Held from here until the Slot completes: every return below that
	// leaves the Slot unfinished leaves this Runner due for the same Slot.
	runner.nextDeadline = time.UnixMilli(slot.EarliestQueryDeadlineUnixMilli)
	// The authoritative Slot supplies the maintenance deadline and configuration.
	// Do not hide this gate in NextReadyAt: publication must be able to recheck it,
	// and expired finalization must remain runnable without a query.
	if runner.deferUnavailableQuery(ctx, slot) {
		decision = "query_cooldown"
		diagnosticReadyAt = runner.queryCooldown.wakeAt.UnixMilli()
		return execution.SlotExecutionResult{}, false, nil
	}
	operation, ready := runner.operationFor(slot, runner.now())
	if !ready {
		decision = "operation_not_ready"
		return execution.SlotExecutionResult{}, false, nil
	}
	// The Slot runs under the fence it was frozen with. Its first write --
	// BeginSlot or BeginRange -- runs the full fence in its own script, and a
	// refusal there comes back as a SlotBeginRefusedError, counted below as
	// this round's ownership rejection, as a fence check here used to be
	// (A1.2).
	fence := slot.Dispatch.OwnerFence
	request := execution.SlotExecutionRequest{
		ExpiredRange:      slot.ExpiredRange,
		ShortPeriodCohort: slot.ShortPeriodCohort,
		Contract:          slot.Contract, DuePlanTargets: slot.DuePlanTargets.Clone(),
		EarliestQueryDeadlineUnixMilli: slot.EarliestQueryDeadlineUnixMilli,
		RecoveryUntilUnixMilli:         slot.RecoveryUntilUnixMilli,
		KeepUntilUnixMilli:             slot.KeepUntilUnixMilli,
		ReplayExpired:                  slot.Recovery.Disposition == ReplayExpired,
		// Decided on the Slot's refusals so far (noteShareRefusal); an
		// expired replay or range is finalized query-free by its own rule.
		ShareExceeded:     runner.shareExceeded(slot) && slot.Recovery.Disposition != ReplayExpired && slot.ExpiredRange == nil,
		QueryCooldownHeld: runner.queryCooldownHolds(), QueryCooldownProbe: runner.queryCooldownProbes(),
		AskAgain:        runner.asksAgain(slot),
		OutputMayBeAway: !runner.completedHere || runner.outputAwaySince != (execution.FrozenExecutionContractRef{}),
		Operation:       operation, AttemptNo: runner.attemptNo(slot), OwnerFence: fence, ExpectedNextSlot: slot.ExpectedNextSlot,
		ContentScope: slot.Dispatch.ContentScope, SegmentSkip: slot.Dispatch.SegmentSkip, SegmentSkipNoData: slot.Dispatch.SegmentSkipNoData,
		SourcesConsumed: slot.SourcesConsumed,
	}
	if operation == execution.OperationReplay {
		// What the worker tells a replay short of time by (ReplayShortOfTime).
		request.ReplayDistance, request.ReplayAgeMillis = slot.Recovery.Distance, max(slot.Recovery.Age.Milliseconds(), 0)
	}
	if slot.Missed != nil && request.ExpiredRange == nil && !request.ReplayExpired && !request.ShareExceeded {
		request.Reask = PlanReask(ctx, runner.source, slot)
	}
	if err := request.Validate(); err != nil {
		return execution.SlotExecutionResult{}, false, err
	}
	if admission != nil {
		releaseAdmission, admitted := admission(operation)
		if !admitted {
			decision = "admission_denied"
			return execution.SlotExecutionResult{}, false, errExecutionAdmissionDenied
		}
		if releaseAdmission == nil {
			return execution.SlotExecutionResult{}, false, errors.New("alarmd scheduler: admitted execution requires release")
		}
		defer releaseAdmission()
	}
	decision = "execute"
	runner.session.NoteContentScope(slot.Dispatch.ContentScope)
	runner.stage.Enter(execution.SlotStageExecute)
	if operation == execution.OperationNormal {
		// A normal execution runs under its frozen Slot's query deadline.
		// A replay, retry or probe does not - its budget starts at its
		// arrival - and has no deadline until access derives that one.
		runner.stage.Extend(time.UnixMilli(slot.EarliestQueryDeadlineUnixMilli), runner.now())
	}
	executeCtx := execution.WithFollowingSlot(execution.ContextWithLeaseAuthority(ctx, runner.session), slot.FollowingSlot)
	executeCtx = execution.WithStageMarker(executeCtx, &runner.stage)
	if decision := slot.Recovery.Decision; decision != nil {
		executeCtx = observability.ContextWithDivertDecision(executeCtx, *decision)
	} else if operation != execution.OperationNormal {
		// A replay, retry or probe is not judged by the divert, and its line
		// still says when it was taken up and from which frozen deadline, so
		// a lost one shows the time between there and its send. Its remaining
		// time is against the recovery deadline access derives, filled in on
		// the completion line.
		executeCtx = observability.ContextWithDivertDecision(executeCtx, observability.DivertDecisionFacts{
			ClassifiedAtUnixMilli: runner.now().UnixMilli(), FrozenDeadlineUnixMilli: slot.EarliestQueryDeadlineUnixMilli,
			BoundSource: observability.DivertBoundNone})
	}
	executeCtx = execution.WithBackendFailing(executeCtx, runner.queryCooldown.failures > 0)
	if runner.flights.recoveryEnabled {
		executeCtx = WithFailureRetried(executeCtx)
	}
	busyUntil := runner.lastExecutionReturnedAt
	result, err := runner.executor.Execute(executeCtx, request)
	runner.lastExecutionReturnedAt = runner.now()
	if err == nil && result.Completed && result.QueryFreeCause != "" {
		runner.observeSlotSkipped(ctx, slot, operation, fence, result)
	}
	// The live reserve sizes the deadline a normal round's query runs under,
	// so only a normal round's tail sizes it: a replay rewrites the group
	// whole, its tail far past a normal round's, and judged under the replay
	// deadline it would move the next normal round's live deadline earlier,
	// toward another divert.
	if queried := runner.stage.QueryReturnedAt(); err == nil && !queried.IsZero() && operation == execution.OperationNormal {
		runner.flights.RecordPostQueryTail(runner.lastExecutionReturnedAt, runner.queryGroup, runner.lastExecutionReturnedAt.Sub(queried))
	}
	if due := runner.stage.CompletionDeadline(); !due.IsZero() && runner.lastExecutionReturnedAt.After(due) {
		runner.flights.CountOverrun()
	}
	decidesPool, poolResult := runner.queryCooldownDecision(operation, result, busyUntil)
	if err != nil {
		// A write of the attempt the fence refused - its BeginSlot, or a
		// write after it - is the store saying what the view did not: the
		// next attempt checks its fence with it, and that answer ends
		// admission as before (015 R1).
		if fenceRefused(err) {
			runner.noteFenceRefused()
		}
		// The fence refused the attempt at its first write, so nothing of the
		// Slot was written: this is the round's ownership rejection, counted
		// and retried as one rather than as an execution that failed. It is
		// the answer the Runner's own check before dispatch used to give, by
		// the same fence, read at the moment of the write.
		var notBegun *execution.SlotBeginRefusedError
		if errors.As(err, &notBegun) {
			// A moved content scope is the lease holding and this view
			// behind the record: the view gate's answer, retried on its delay
			// rather than at once, or a view that stays behind would spin a
			// round per tick on the refusal.
			if errors.Is(err, ownership.ErrContentScopeMoved) {
				decision, *refusal = "view_not_executable", err
				return runner.refuseViewNotExecutable(err), true, nil
			}
			decision = "ownership_rejected"
			return execution.SlotExecutionResult{}, false, err
		}
		// The gate is asked again at execution, and a lease that moved
		// between the source's reads and here is refused by the same name:
		// not an attempt of this Slot that failed, the round did not run.
		// The Slot stays due, with its deadline held, for when the view and
		// the records agree again.
		if isViewNotExecutable(err) {
			decision, *refusal = "view_not_executable", err
			return runner.refuseViewNotExecutable(err), true, nil
		}
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) {
			// If this Slot expires while another piece can still recover,
			// carry the delayed Slot even when our own prior read succeeded.
			// Do not turn a readiness wait into a failed attempt.
			if piece, ok := deferred.(interface{ WaitingOnPiece() bool }); ok && piece.WaitingOnPiece() {
				if due := time.Unix(int64(slot.Contract.Slot.EvaluationTime), 0); due.After(runner.heldUntil) {
					runner.heldUntil = due
				}
			}
			decision = "query_readiness_deferred"
			sourceFacts.NextSlotUnix = int64(slot.Contract.Slot.EvaluationTime)
			readyAt := deferred.ReadinessReadyAt()
			if readyAt.After(runner.now()) {
				runner.sourceNextAt = readyAt
				return execution.SlotExecutionResult{}, true, nil
			}
		} else if executionErrorBacksOff(ctx, err) {
			// A Slot refused for its share the same way again is not backed
			// off: the next round finalizes it without a query, and waiting
			// for that would only hold the Query Group's next Slot back.
			if !runner.noteShareRefusal(slot, err) {
				runner.recordExecutionFailure(slot, err, runner.now())
			}
		}
	}
	if err == nil {
		runner.nextDeadline = time.Time{}
		runner.recordResult(slot, result, runner.now())
		runner.recordQueryAvailability(ctx, slot, operation, poolResult, sourceFacts.IntervalSeconds, decidesPool)
		if result.Completed {
			runner.shareSlotCompleted(slot, result)
		}
	}
	decision = "execution_returned"
	return result, true, err
}

func isViewNotExecutable(err error) bool {
	var notExecutable *ViewNotExecutableError
	return errors.As(err, &notExecutable)
}

// awaitingView reports a refusal that is the view's one wait
// (ViewNotExecutableError.AwaitingView).
func awaitingView(err error) bool {
	var notExecutable *ViewNotExecutableError
	return errors.As(err, &notExecutable) && notExecutable.AwaitingView
}

// refuseViewNotExecutable ends a round the executable view did not allow,
// from the source or from the executor alike: retrying by name, on the
// backoff a blocked source gets, counted against neither the Slot's attempts
// nor its execution backoff - the record's word arrives by renewal and the
// view's by delta, and the next round asks again.
func (runner *Runner) refuseViewNotExecutable(err error) execution.SlotExecutionResult {
	runner.sourceFailures++
	delay := retryDelay(runner.flights.limits, runner.queryGroup, runner.sourceFailures)
	var refusal *ViewNotExecutableError
	if errors.As(err, &refusal) && refusal.RetryWithin > 0 && delay > refusal.RetryWithin {
		delay = refusal.RetryWithin
	}
	runner.sourceNextAt = runner.now().Add(delay)
	return execution.SlotExecutionResult{Result: observability.ResultRetrying,
		ReasonCode: execution.ReasonCode(contract.ReasonViewNotExecutable), SourceRetry: true}
}

// executionErrorBacksOff reports whether a Go error returned by Execute counts
// as a failed attempt of the frozen Slot. Cancellation is not a Slot failure,
// and ownership errors already stop the Runner through the dispatcher, so
// neither may schedule a retry of this Slot.
func executionErrorBacksOff(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}
	return !errors.Is(err, ownership.ErrStaleFence) && !errors.Is(err, ownership.ErrNotDesired) &&
		!errors.Is(err, ErrSlotOwnershipChanged)
}

func (runner *Runner) attemptNo(slot FrozenSlot) uint32 {
	if runner.attempt == nil || runner.attempt.contract != slot.Contract {
		return 1
	}
	return runner.attempt.failures + 1
}
