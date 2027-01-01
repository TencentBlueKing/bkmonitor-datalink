// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/progress"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/tracing"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/viewstream"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

type productionFrozenCatalog interface {
	ReadFrozenSchedule(
		context.Context,
		execution.QueryGroupIdentity,
		execution.EvaluationTime,
	) (execution.FrozenQueryGroupSchedule, error)
	FreezeSlotContract(context.Context, execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error)
}

type productionSnapshotReader interface {
	LoadQueryGroup(context.Context, execution.SnapshotRevision, execution.QueryGroupIdentity) (controlplane.QueryGroup, error)
	LoadSegmentQueryGroup(context.Context, execution.ScheduleSegmentFact, execution.EvaluationTime, func(context.Context) (controlplane.QueryGroup, error)) (controlplane.QueryGroup, error)
}

type productionFrozenExecution struct {
	catalog    productionFrozenCatalog
	repository productionSnapshotReader
	now        func() time.Time
}

func newProductionFrozenExecution(
	catalog productionFrozenCatalog,
	repository productionSnapshotReader,
	now func() time.Time,
) (*productionFrozenExecution, error) {
	if catalog == nil || repository == nil || now == nil {
		return nil, errors.New("phase-two frozen execution dependencies are incomplete")
	}
	return &productionFrozenExecution{catalog: catalog, repository: repository, now: now}, nil
}

func (source *productionFrozenExecution) ResolveFrozenPlan(
	ctx context.Context,
	contractRef execution.FrozenExecutionContractRef,
) (access.FrozenPlan, error) {
	return source.resolveFrozenPlan(ctx, contractRef, false)
}

// resolveFrozenPlan is the Plans contractRef was frozen with, its contract sealed again as a freeze seals it, or as a
// peek does when peeked - observing no freeze.
func (source *productionFrozenExecution) resolveFrozenPlan(
	ctx context.Context,
	contractRef execution.FrozenExecutionContractRef,
	peeked bool,
) (access.FrozenPlan, error) {
	fact, segment, err := source.resolveFrozenFact(ctx, contractRef, peeked)
	if err != nil {
		return access.FrozenPlan{}, err
	}
	group, err := source.repository.LoadSegmentQueryGroup(ctx, segment, contractRef.Slot.EvaluationTime, func(ctx context.Context) (controlplane.QueryGroup, error) {
		return source.repository.LoadQueryGroup(ctx, contractRef.SnapshotRevision, contractRef.Slot.QueryGroup)
	})
	if err != nil {
		if errors.Is(err, controlplane.ErrCatalogObjectUnavailable) {
			return access.FrozenPlan{}, errors.New("phase-two frozen Query Group is absent from Snapshot")
		}
		return access.FrozenPlan{}, err
	}
	if group.QueryPlan.QueryRevision != contractRef.QueryRevision {
		return access.FrozenPlan{}, errors.New("phase-two frozen Query Group changed query revision")
	}
	queryFacts := make(map[execution.LogicalQueryRef]execution.QueryPlanFacts)
	queryRef := execution.LogicalQueryRef(group.QueryPlan.QueryRevision)
	queryFacts[queryRef] = group.QueryPlan
	duePlans := make(map[execution.PlanIdentity]struct{}, len(fact.DuePlans))
	for _, due := range fact.DuePlans {
		duePlans[due.Identity] = struct{}{}
	}
	for _, plan := range group.Plans {
		if _, due := duePlans[plan.Identity]; !due {
			continue
		}
		for ref, facts := range plan.QueryPlans {
			queryFacts[ref] = facts
		}
	}
	resolvedFacts := make(map[execution.LogicalQueryRef]execution.QueryPlanFacts)
	for _, requirement := range fact.Requirements {
		facts, exists := queryFacts[requirement.LogicalQueryRef]
		if !exists || facts.Validate() != nil ||
			execution.LogicalQueryRef(facts.QueryRevision) != requirement.LogicalQueryRef {
			return access.FrozenPlan{}, fmt.Errorf("%w: logical query %s", access.ErrFrozenQueryPlanUnavailable, requirement.LogicalQueryRef)
		}
		resolvedFacts[requirement.LogicalQueryRef] = facts
	}
	return access.FrozenPlan{
		DuePlans:     append([]execution.DuePlan(nil), fact.DuePlans...),
		Requirements: append([]execution.DataRequirement(nil), fact.Requirements...),
		QueryFacts:   resolvedFacts,
		Sourced:      fact.Sourced,
	}, nil
}

func (source *productionFrozenExecution) ResolveFinalization(
	ctx context.Context,
	request execution.SlotExecutionRequest,
) (execution.QueryFreeFinalization, error) {
	if err := request.Validate(); err != nil {
		return execution.QueryFreeFinalization{}, err
	}
	// The Runner saw this Slot refused for its Query Group's share and decided
	// no retry fits it (scheduler shareRefusalState): finalized without a
	// query, under GAP_SKIPPED like an expired replay, so the gap markers and
	// the evaluator read it as every other query-free gap, and named by its
	// cause. Past the recovery bound it falls to the expiry below, which
	// finalizes it the same way it would have.
	if request.ShareExceeded && source.now().UnixMilli() < request.RecoveryUntilUnixMilli {
		return execution.QueryFreeFinalization{
			Contract: request.Contract, Mode: execution.FinalizationGapSkipped,
			ReasonCode: execution.ReasonCode(contract.ReasonGapSkipped),
			Targets:    request.DuePlanTargets.Clone(), Cause: execution.CauseResourceShareExceeded,
		}, nil
	}
	if request.ReplayExpired && source.now().UnixMilli() < request.RecoveryUntilUnixMilli {
		return execution.QueryFreeFinalization{
			Contract: request.Contract, Mode: execution.FinalizationGapSkipped,
			ReasonCode: execution.ReasonCode(contract.ReasonGapSkipped),
			Targets:    request.DuePlanTargets.Clone(), Cause: execution.ExpiredReplayCause(request),
		}, nil
	}
	// The Coordinator has already persisted this validated request as the unfinished
	// projection. After recovery_until, that exact set no longer depends on Snapshot availability.
	if source.now().UnixMilli() >= request.RecoveryUntilUnixMilli {
		return execution.QueryFreeFinalization{
			Contract: request.Contract, Mode: execution.FinalizationSnapshotUnavailable,
			ReasonCode: execution.ReasonCode(contract.ReasonSnapshotUnavailable),
			Targets:    request.DuePlanTargets.Clone(), Cause: execution.ExpiredReplayCause(request),
		}, nil
	}
	fact, _, err := source.resolveFrozenFact(ctx, request.Contract, false)
	if err != nil {
		if errors.Is(err, controlplane.ErrSnapshotUnavailable) {
			if source.now().UnixMilli() < request.RecoveryUntilUnixMilli {
				return execution.QueryFreeFinalization{
					Contract: request.Contract, Mode: execution.FinalizationSnapshotRetry,
					ReasonCode: execution.ReasonCode(contract.ReasonSnapshotRetryPending),
				}, nil
			}
			return execution.QueryFreeFinalization{
				Contract: request.Contract, Mode: execution.FinalizationSnapshotUnavailable,
				ReasonCode: execution.ReasonCode(contract.ReasonSnapshotUnavailable),
				Targets:    request.DuePlanTargets.Clone(), Cause: execution.CauseSnapshotUnavailablePastBound,
			}, nil
		}
		var corrupt *controlplane.PersistedSnapshotCorruptError
		if errors.As(err, &corrupt) {
			return execution.QueryFreeFinalization{
				Contract: request.Contract, Mode: execution.FinalizationSnapshotUnavailable,
				ReasonCode: execution.ReasonCode(contract.ReasonSnapshotUnavailable),
				Targets:    request.DuePlanTargets.Clone(), Cause: execution.CauseSnapshotCorrupt,
			}, nil
		}
		if source.now().UnixMilli() >= request.RecoveryUntilUnixMilli {
			return execution.QueryFreeFinalization{
				Contract: request.Contract, Mode: execution.FinalizationSnapshotUnavailable,
				ReasonCode: execution.ReasonCode(contract.ReasonSnapshotUnavailable),
				Targets:    request.DuePlanTargets.Clone(), Cause: execution.CauseResolveFailedPastBound,
			}, nil
		}
		return execution.QueryFreeFinalization{
			Contract: request.Contract, Mode: execution.FinalizationSnapshotRetry,
			ReasonCode: execution.ReasonCode(contract.ReasonSnapshotRetryPending),
		}, nil
	}
	targets, deadline, err := frozenExecutionFacts(fact)
	if err != nil {
		return execution.QueryFreeFinalization{}, err
	}
	if !targets.Equal(request.DuePlanTargets) || deadline != request.EarliestQueryDeadlineUnixMilli {
		return execution.QueryFreeFinalization{}, errors.New("phase-two re-frozen execution facts differ from the request")
	}
	if source.now().UnixMilli() >= request.RecoveryUntilUnixMilli {
		return execution.QueryFreeFinalization{
			Contract:   request.Contract,
			Mode:       execution.FinalizationSnapshotUnavailable,
			ReasonCode: execution.ReasonCode(contract.ReasonSnapshotUnavailable),
			Targets:    request.DuePlanTargets.Clone(),
			Cause:      execution.ExpiredReplayCause(request),
		}, nil
	}
	if request.Operation == execution.OperationNormal {
		return execution.QueryFreeFinalization{
			Contract: request.Contract, Mode: execution.FinalizationQueryRequired,
		}, nil
	}
	return execution.QueryFreeFinalization{
		Contract: request.Contract, Mode: execution.FinalizationQueryRequired,
	}, nil
}

func frozenExecutionFacts(
	fact execution.FrozenSlotContractFact,
) (execution.FrozenDuePlanTargets, int64, error) {
	deadline := int64(0)
	for _, requirement := range fact.Requirements {
		for _, consumer := range requirement.Consumers {
			if consumer.ConsumerDeadlineUnixMilli <= 0 ||
				consumer.DownstreamExecutionReserveMilliSec <= 0 ||
				consumer.DownstreamExecutionReserveMilliSec >= consumer.ConsumerDeadlineUnixMilli {
				return execution.FrozenDuePlanTargets{}, 0, errors.New("phase-two frozen contract query deadline or reserve is invalid")
			}
			candidate := consumer.ConsumerDeadlineUnixMilli - consumer.DownstreamExecutionReserveMilliSec
			if deadline == 0 || candidate < deadline {
				deadline = candidate
			}
		}
	}
	if deadline == 0 {
		return execution.FrozenDuePlanTargets{}, 0, errors.New("phase-two frozen contract query deadline has no consumer")
	}
	targets := execution.FrozenDuePlanTargets{
		DuePlanSetDigest: fact.Contract.DuePlanSetDigest,
		Plans:            make([]execution.PlanKey, len(fact.DuePlans)),
	}
	for index := range fact.DuePlans {
		targets.Plans[index] = fact.DuePlans[index].Key()
	}
	if err := targets.Validate(fact.Contract); err != nil {
		return execution.FrozenDuePlanTargets{}, 0, err
	}
	return targets, deadline, nil
}

// resolveFrozenFact reads the persisted Segment a frozen contract was taken
// from and returns the contract fact with the Segment itself, which names
// the content the Query Group is then read by.
func (source *productionFrozenExecution) resolveFrozenFact(
	ctx context.Context,
	contractRef execution.FrozenExecutionContractRef,
	peeked bool,
) (execution.FrozenSlotContractFact, execution.ScheduleSegmentFact, error) {
	if source == nil || source.catalog == nil || source.repository == nil {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, errors.New("phase-two frozen execution is not initialized")
	}
	if err := contractRef.Validate(); err != nil {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, err
	}
	schedule, err := source.catalog.ReadFrozenSchedule(
		ctx, contractRef.Slot.QueryGroup, contractRef.Slot.EvaluationTime,
	)
	if err != nil {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, err
	}
	segment := schedule.Segment
	if segment.QueryGroup != contractRef.Slot.QueryGroup || segment.QueryRevision != contractRef.QueryRevision ||
		segment.ScheduleRevision != contractRef.ScheduleRevision || segment.Start != contractRef.ScheduleSegmentStart ||
		segment.Publication.SnapshotRevision != contractRef.SnapshotRevision || !segment.Contains(contractRef.Slot.EvaluationTime) {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, errors.New("phase-two persisted Schedule Segment differs from frozen contract")
	}
	request := execution.FreezeSlotContractRequest{
		QueryGroup: segment.QueryGroup, ScheduleRevision: segment.ScheduleRevision,
		ScheduleSegmentStart: segment.Start, EvaluationTime: contractRef.Slot.EvaluationTime,
		DuePlans:       schedule.DuePlanRefs(contractRef.Slot.EvaluationTime),
		ReadHoldMillis: contractRef.ReadHoldMillis,
	}
	freeze := source.catalog.FreezeSlotContract
	if peeked {
		peeker, seals := source.catalog.(scheduler.ContractPeeker)
		if !seals {
			return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, errors.New("phase-two catalog seals no Slot contract without observing a freeze")
		}
		freeze = peeker.PeekSlotContractFact
	}
	fact, err := freeze(ctx, request)
	if err != nil {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, err
	}
	if fact.Contract != contractRef {
		return execution.FrozenSlotContractFact{}, execution.ScheduleSegmentFact{}, errors.New("phase-two re-frozen Slot differs from execution contract")
	}
	return fact, segment, nil
}

// ResolvePeekedFrozenPlan is ResolveFrozenPlan for a contract a Slot was peeked with ahead of its Runner
// (scheduler.ProductionSlotSource.PeekSlotContract): the contract sealed again as the catalog seals a peek, observing
// no freeze (scheduler.ContractPeeker), the Plans resolved from it as a frozen Slot's are (016 B5, B6).
func (source *productionFrozenExecution) ResolvePeekedFrozenPlan(ctx context.Context, contractRef execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	return source.resolveFrozenPlan(ctx, contractRef, true)
}

var _ access.FrozenPlanSource = (*productionFrozenExecution)(nil)

var _ execution.QueryFreeFinalizationSource = (*productionFrozenExecution)(nil)

var _ peekedFrozenPlans = (*productionFrozenExecution)(nil)

// The production catalog seals a peek observing no freeze: were its method renamed, every Hold and every early point
// would be refused, the catalog sealing none.
var _ scheduler.ContractPeeker = (*controlplane.RedisCatalogRuntime)(nil)

type productionQueryPermitAcquirer struct {
	flights *scheduler.FlightCoordinator
}

func (acquirer productionQueryPermitAcquirer) AcquireQueryPermit(
	ctx context.Context,
	slot execution.SlotIdentity,
	operation execution.Operation,
	deadline time.Time,
) (access.QueryPermit, error) {
	if acquirer.flights == nil {
		return nil, errors.New("phase-two production query permits are not initialized")
	}
	return acquirer.flights.AcquireQueryPermit(ctx, slot, operation, deadline)
}

var _ access.QueryPermitAcquirer = productionQueryPermitAcquirer{}

type productionSourceReconciler interface {
	Refresh(
		context.Context,
		controlplane.StrategySource,
		controlplane.PrimaryQueryCompiler,
	) (controlplane.SourceRefreshResult, error)
	// ForgetTerm forgets the catalog memory a Leader answers strategy
	// lookups from and releases everything else it kept only to lead.
	// Called on every follower tick, on the goroutine that runs Refresh, so
	// a process that lost the lease stops answering from its old term and
	// stops carrying the Leader's working set.
	ForgetTerm()
}

type productionInitialScheduleActivator interface {
	Ensure(
		context.Context,
		controlplane.SnapshotPublicationRef,
	) (controlplane.ActivationState, error)
}

type productionCatalogRepository interface {
	LoadActivationHead(context.Context) (controlplane.ActivationState, error)
	ControlVersionTag(context.Context) (string, bool, error)
	LoadActiveQueryGroupSet(context.Context, controlplane.ActiveQueryGroupSetRef) ([]execution.QueryGroupIdentity, error)
	RenewCurrentActivationObjects(context.Context) error
	// RebuildActivationHeader writes back an activation header found missing
	// with its body present; see renewCurrentObjects.
	RebuildActivationHeader(context.Context) (controlplane.ActivationHeaderRebuildOutcome, error)
	LoadPublishedContent(context.Context, controlplane.SnapshotPublicationRef) (controlplane.PublishedContent, error)
	// MarkSourceRefreshSuccess and LoadSourceRefreshSuccess keep the time of
	// the last refresh round that succeeded as a persisted fact, so that its
	// age survives the process that wrote it.
	MarkSourceRefreshSuccess(context.Context, time.Time) error
	LoadSourceRefreshSuccess(context.Context) (time.Time, bool, error)
}

type productionScheduleProjection interface {
	ReadInitialFrozenSchedule(context.Context, execution.QueryGroupIdentity) (execution.FrozenQueryGroupSchedule, error)
	ReadFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadSuccessorFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadScheduleRetirement(context.Context, execution.QueryGroupIdentity) (execution.EvaluationTime, bool, error)
}

type productionPhaseTwoControlDependencies struct {
	Roles      roles.Set
	Source     controlplane.StrategySource
	Planner    controlplane.PrimaryQueryCompiler
	Reconciler productionSourceReconciler
	Activator  productionInitialScheduleActivator
	Repository productionCatalogRepository
	Schedules  productionScheduleProjection
	Progress   productionPhaseTwoProgressReader
	Observer   observability.Observer
	// Recorder counts the control-plane reads this runtime makes. It is
	// counted here, where the read returns, rather than from the result the
	// caller applies: a round that finds the activation missing and then
	// rebuilds it returns a healthy result, so a count taken from the result
	// would be absent in exactly the case worth seeing. Nil records nothing.
	Recorder *metric.Recorder
	Close    func() error
	// Now and MaxReplayAge bound how long an undrained draining Query Group
	// stays in the active set. Past the termination window derived from
	// MaxReplayAge nothing can execute its retired Slots, so it is retired
	// from the active set instead of being source-blocked on every tick.
	// Nil Now means the wall clock; zero MaxReplayAge never retires by age.
	Now          func() time.Time
	MaxReplayAge time.Duration
	// SaltSwitchovers is what the Leader reads of the tables' salt switchovers each round, for the fleet to name the
	// ones open past an hour and the records refused (016 section 5.7); nil reads none.
	SaltSwitchovers func(ctx context.Context, now time.Time) saltswitch.Health
	// WakeAbsentClose is told when a source round's publication took a
	// strategy out on the writer's word (removedByWriter), so the absent
	// close runs its fast path now rather than on its next tick
	// (absentCloseWake). Nil tells nothing.
	WakeAbsentClose func()

	// ControlCandidate is a process without the control role that stands as
	// a fallback Control Leader candidate: its rounds refresh and publish
	// when it holds the lease, exactly as a control process's do.
	ControlCandidate bool
}

type productionPhaseTwoControl struct {
	dependencies  productionPhaseTwoControlDependencies
	renewMu       sync.Mutex
	renewDegraded bool
	// salted is the realtime Query Groups this process's last successful publication split by salt, known once one
	// was: what the next is compared with (observeRealtimeSaltModes).
	saltMu      sync.Mutex
	salted      map[execution.QueryGroupIdentity]bool
	saltedKnown bool
}

func (runtime *productionPhaseTwoControl) recordControlFactRead(fact string) {
	runtime.dependencies.Recorder.RecordControlFactRead(fact)
}

func (runtime *productionPhaseTwoControl) recordControlFactUnavailable(fact, reason string) {
	runtime.dependencies.Recorder.RecordControlFactUnavailable(fact, reason)
}

func newProductionPhaseTwoControl(
	dependencies productionPhaseTwoControlDependencies,
) (*productionPhaseTwoControl, error) {
	selected, err := roles.Resolve(dependencies.Roles)
	if err != nil {
		return nil, err
	}
	dependencies.Roles = selected
	if dependencies.Repository == nil || dependencies.Schedules == nil ||
		dependencies.Progress == nil || dependencies.MaxReplayAge < 0 {
		return nil, errors.New("phase-two production Control dependencies are incomplete")
	}
	if (selected.Has(roles.Control) || dependencies.ControlCandidate) && (dependencies.Source == nil || dependencies.Planner == nil ||
		dependencies.Reconciler == nil || dependencies.Activator == nil) {
		return nil, errors.New("phase-two production Control publication dependencies are incomplete")
	}
	if dependencies.Observer == nil {
		dependencies.Observer = observability.NopObserver{}
	}
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	return &productionPhaseTwoControl{dependencies: dependencies}, nil
}

// InitialRefresh is the first round of a Control Leader. It is an ordinary
// round: a round that reads its source publishes and activates what it read,
// so the first one has nothing to wait for.
func (runtime *productionPhaseTwoControl) InitialRefresh(
	ctx context.Context,
) (phaseTwoControlRefreshResult, error) {
	return runtime.Refresh(ctx)
}

func (runtime *productionPhaseTwoControl) Refresh(
	ctx context.Context,
) (phaseTwoControlRefreshResult, error) {
	if runtime == nil {
		return phaseTwoControlRefreshResult{}, errors.New("phase-two production Control is not initialized")
	}
	selected, _ := roles.Resolve(runtime.dependencies.Roles)
	if !selected.Has(roles.Control) && !runtime.dependencies.ControlCandidate {
		return phaseTwoControlRefreshResult{}, errors.New("control_role_required: strategy refresh requires control role")
	}
	return completeControlResult(runtime.refresh(ctx))
}

// completeControlResult refuses the one shape this runtime must never hand
// back: a zero-valued result with no error.
//
// The caller decides what to do from the health fact in the result, and it
// only looks at the result when the error is nil. A round that returns
// neither is telling it nothing while claiming to have succeeded, which it
// reads as a fact it cannot act on -- and answering that by ending the
// process was how one unreadable activation took a Control Leader down four
// times on 2026-09-16. Every path through refresh now names its outcome; this
// is the guard that keeps the next one from forgetting to, and it turns the
// omission into a retried round rather than an exit.
func completeControlResult(
	result phaseTwoControlRefreshResult,
	err error,
) (phaseTwoControlRefreshResult, error) {
	if err != nil || result.Status != "" {
		return result, err
	}
	return phaseTwoControlRefreshResult{}, errIncompleteControlResult
}

var errIncompleteControlResult = errors.New(
	"phase-two Control round returned no health fact and no error")

func (runtime *productionPhaseTwoControl) LoadActive(
	ctx context.Context,
) (phaseTwoControlRefreshResult, error) {
	if runtime == nil {
		return phaseTwoControlRefreshResult{}, errors.New("phase-two production Control is not initialized")
	}
	// This tick runs as a follower: whatever this process published in an
	// earlier term is not its to answer from any more, nor its to hold.
	if runtime.dependencies.Reconciler != nil {
		runtime.dependencies.Reconciler.ForgetTerm()
	}
	runtime.forgetSaltModes()
	state, err := runtime.dependencies.Repository.LoadActivationHead(ctx)
	if err != nil {
		reason := "read_failed"
		if errors.Is(err, controlplane.ErrActivationUnavailable) {
			reason = "missing"
		}
		runtime.recordControlFactUnavailable("activation", reason)
		return phaseTwoControlRefreshResult{}, err
	}
	runtime.recordControlFactRead("activation")
	queryGroups, err := runtime.loadActiveQueryGroups(ctx, state)
	return phaseTwoControlRefreshResult{QueryGroups: queryGroups, Status: phaseTwoControlHealthy}, err
}

// SourceRefreshSuccessAt reads the persisted time of the last successful
// refresh round under this store, by any process. The second result is
// false when no round is known to have succeeded.
func (runtime *productionPhaseTwoControl) SourceRefreshSuccessAt(ctx context.Context) (time.Time, bool, error) {
	if runtime == nil || runtime.dependencies.Repository == nil {
		return time.Time{}, false, errors.New("phase-two production Control repository is not initialized")
	}
	return runtime.dependencies.Repository.LoadSourceRefreshSuccess(ctx)
}

// ControlVersion serves the activation header for the due index. It reads live
// every time: a caller polling for change has to see the current value, and a
// cached one would answer "nothing has changed" for as long as the cache lasts.
func (runtime *productionPhaseTwoControl) ControlVersion(ctx context.Context) (string, bool, error) {
	if runtime == nil || runtime.dependencies.Repository == nil {
		return "", false, errors.New("phase-two production Control repository is not initialized")
	}
	return runtime.dependencies.Repository.ControlVersionTag(ctx)
}

func (runtime *productionPhaseTwoControl) Close() error {
	if runtime == nil || runtime.dependencies.Close == nil {
		return nil
	}
	return runtime.dependencies.Close()
}

func (runtime *productionPhaseTwoControl) refresh(
	ctx context.Context,
) (refreshResult phaseTwoControlRefreshResult, refreshErr error) {
	defer func() {
		// Renewal is guarded by the Activation CAS and must not replace the
		// Source/activation result. A round called off renews nothing: the
		// renewal would only fail on the same context, and the next round,
		// or the next Leader's, renews.
		if calledOff(ctx) {
			return
		}
		runtime.observeCurrentObjectRenewal(ctx, runtime.renewCurrentObjects(ctx))
	}()
	// What the Leader's read of the tables' salt switchovers says, whatever became of the round: it is the hash's,
	// not the Catalog's (016 section 5.7). A round called off reads nothing.
	if read := runtime.dependencies.SaltSwitchovers; read != nil {
		defer func() {
			if calledOff(ctx) {
				return
			}
			health := read(ctx, runtime.dependencies.Now())
			refreshResult.SaltSwitchovers = &health
		}()
	}
	result, err := runtime.dependencies.Reconciler.Refresh(
		ctx, runtime.dependencies.Source, runtime.dependencies.Planner,
	)
	if err != nil {
		sourceKind := observability.SourceKindLegacyStrategy
		if errors.Is(err, controlplane.ErrSnapshotUnavailable) {
			sourceKind = observability.SourceKindCompiledSnapshot
		}
		// Every failed round is reported, with where it stopped and what it
		// said. The transition into the degraded state is reported once by
		// the bundle, which is right for a transition and blind to an
		// episode: a source failing every round for hours was one line and
		// one increment, and the line had scrolled out of reach. The log
		// limiter bounds these lines per window; the metric counts them all.
		// A round called off is not a failed round.
		if calledOff(ctx) {
			return phaseTwoControlRefreshResult{}, err
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageSnapshotRefreshed,
			Result:     observability.ResultFailed,
			ReasonCode: observability.ReasonContractRetryable, Err: err, SourceKind: sourceKind,
			ControlSourceRound: &observability.ControlSourceRoundFacts{
				Outcome: observability.ControlSourceRoundFailed, Exit: string(controlplane.SourceRefreshExitOf(err)),
			},
		})
		result, _, fallbackErr := runtime.keepLastGood(ctx, sourceKind, err)
		return result, fallbackErr
	}
	if !knownSourceRefreshStatus(result.Status) {
		return phaseTwoControlRefreshResult{}, errors.New("phase-two source refresh returned an invalid status")
	}
	runtime.observeRealtimeSwitches(ctx, result.RealtimeSwitches)
	runtime.observeRealtimePieceSplits(ctx, result.PieceSplits)
	observeSourceDepartures(runtime.dependencies.Recorder, result)
	if removedByWriter(result.Removals) && runtime.dependencies.WakeAbsentClose != nil {
		runtime.dependencies.WakeAbsentClose()
	}
	if result.Status == controlplane.SourceRefreshPublished {
		runtime.observeRealtimeSaltModes(result.SaltModes)
	}
	// A round that returned, under any status, is a success of the source
	// refresh, and its time is persisted: the age of the last success is
	// then a difference between that fact and the clock, which survives this
	// process. A write that fails leaves the previous mark standing, so the
	// age reads too old rather than too young, and the failure is reported.
	if markErr := runtime.dependencies.Repository.MarkSourceRefreshSuccess(ctx, runtime.dependencies.Now()); markErr != nil &&
		!calledOff(ctx) {
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageSnapshotRefreshed,
			Result:     observability.ResultFailed,
			ReasonCode: observability.ReasonContractRetryable, Err: fmt.Errorf("phase-two mark source refresh success: %w", markErr),
		})
	}
	// What this round's Catalog is made of rides out on every return that
	// reports a healthy round. Stamping it once here rather than at each
	// return is what keeps the two from drifting: refresh has seven healthy
	// returns, and a reader asking which data sources are running must not
	// get an answer that depends on which one the round took.
	composition, pieceSplits := result.Composition, result.PieceSplits
	saltModes, published := result.SaltModes, result.Status == controlplane.SourceRefreshPublished
	changeSignalPresent, changeSignalAge := result.ChangeSignalPresent, result.ChangeSignalAgeSeconds
	defer func() {
		// Delivered whenever this round composed a Catalog, not only when the
		// round ended healthy.
		//
		// The gauges say what the Catalog the leader last built is made of.
		// The leader builds one on every round that reads its source; whether
		// the fleet was then activated onto it is a different fact, and
		// activation_failed and the activation standing already report that.
		// Gating the composition on a healthy round meant a process whose
		// activation never succeeded published no composition at all, ever --
		// so the one state where somebody most needs to see the partition, a
		// cutover refusing every round, is precisely the state in which it
		// disappears. It did, for five leader generations.
		//
		// A composed Catalog is told from an absent one by its maps: ComposeCatalog
		// pre-creates every partition it publishes, so a round that did not get
		// that far leaves them nil rather than empty, and nothing is delivered.
		refreshResult.Composition = publishedComposition(refreshErr, composition, refreshResult.Status)
		refreshResult.ChangeSignalPresent, refreshResult.ChangeSignalAgeSeconds = changeSignalPresent, changeSignalAge
		// The splits the publication made, whatever became of the activation
		// after it: the publication is what split them.
		refreshResult.PieceSplits = pieceSplits
		refreshResult.SaltModes, refreshResult.Published = saltModes, published
	}()
	// Which strategies are behind the counts, once per change. Written here
	// rather than at each return for the same reason the composition is: the
	// lines and the counts come from one pass over one list, and a reader who
	// sees a count move must be able to find the line that moved it whichever
	// return the round took.
	observeWithheldObjects(ctx, runtime.dependencies.Observer, result.Withheld)
	observeSuspendedNoDataObjects(ctx, runtime.dependencies.Observer, result.Suspended)
	sourceRefresh := sourceRefreshIdentity(result, result.Publication)
	defer func() {
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageSnapshotRefreshed,
			Result: observability.ResultSuccess, SourceRefresh: sourceRefresh,
			ControlSourceRound: &observability.ControlSourceRoundFacts{
				Outcome: observability.ControlSourceRoundSucceeded, Exit: string(controlplane.SourceRefreshExitNone),
			},
		})
	}()
	if result.Publication.SnapshotRevision == "" || result.Publication.PublicationEpoch == 0 {
		return phaseTwoControlRefreshResult{}, errors.New("phase-two source refresh returned an incomplete publication")
	}
	if result.Status == controlplane.SourceRefreshPublicationConflict {
		runtime.dependencies.Observer.Observe(ctx, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageSnapshotRefreshed,
			Result: observability.ResultDegraded, ReasonCode: observability.ReasonContractRetryable,
		})
	}
	// The activation before this round brings it to the publication: what the
	// counts are differenced against, and whether the store still had one.
	// One small read of the head, served from the control cache when the
	// header has not moved.
	previous, previousErr := runtime.dependencies.Repository.LoadActivationHead(ctx)
	activationMissing := errors.Is(previousErr, controlplane.ErrActivationUnavailable)
	switch {
	case activationMissing:
		runtime.recordControlFactUnavailable("activation", "missing")
	case previousErr != nil:
		runtime.recordControlFactUnavailable("activation", "read_failed")
	default:
		runtime.recordControlFactRead("activation")
	}
	state, activationResult, ok := runtime.activate(ctx, result.Publication)
	if !ok {
		return activationResult.result, activationResult.err
	}
	// No activation beside a publication that was already latest when the
	// round began is a store that lost the record - a Redis reload that came
	// back without the key, as on 2026-09-16 - and activating is what wrote it
	// back: the same idempotent call that makes a fresh deployment's first
	// activation. A fresh deployment has no earlier publication, and its first
	// activation is not a rebuild.
	if activationMissing && result.Latest != (controlplane.SnapshotPublicationRef{}) {
		sourceRefresh.ActivationRebuilt = true
		runtime.dependencies.Recorder.RecordControlFactRebuilt("activation")
	}
	queryGroups, err := runtime.loadActiveQueryGroups(ctx, state)
	if err != nil {
		return phaseTwoControlRefreshResult{QueryGroups: queryGroups, Status: phaseTwoControlHealthy}, err
	}
	currentCount := sourceRefreshCurrentCount(state, queryGroups)
	runtime.enrichSourceRefreshCounts(ctx, sourceRefresh, previous, previousErr, state, currentCount)
	return phaseTwoControlRefreshResult{
		QueryGroups: queryGroups, Status: phaseTwoControlHealthy, SourceRefreshObserved: true,
		// A round that found the source unchanged still brought the activation
		// to it (Ensure is idempotent), so it is a success of the same kind.
		Activation: &phaseTwoActivationOutcome{Published: result.Publication, Applied: state.Current},
	}, nil
}

type phaseTwoActivationFallback struct {
	result phaseTwoControlRefreshResult
	err    error
}

// activate brings the activation to publication. A failure is reported on
// the activation_failed stage with its bounded classification and answered
// with the last good activation, whichever round asked.
func (runtime *productionPhaseTwoControl) activate(
	ctx context.Context,
	publication controlplane.SnapshotPublicationRef,
) (controlplane.ActivationState, phaseTwoActivationFallback, bool) {
	state, err := runtime.dependencies.Activator.Ensure(ctx, publication)
	if err == nil {
		return state, phaseTwoActivationFallback{}, true
	}
	outcome := &phaseTwoActivationOutcome{Published: publication, Cause: err}
	if failure, ok := controlplane.ActivationFailureFromError(err); ok {
		copied := failure
		outcome.Failure = &copied
		var samples []string
		samplesTruncated := false
		if failure.Class == controlplane.ActivationFailureClassNotDrained {
			samples = make([]string, len(failure.ReappearedQueryGroupSamples))
			for index, identity := range failure.ReappearedQueryGroupSamples {
				samples[index] = string(identity)
			}
			samplesTruncated = failure.ReappearedQueryGroupSamplesTruncated
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentControlPlane,
			Stage:     observability.StageActivationFailed,
			Result:    observability.ResultDegraded,
			Operation: observability.OperationTransition,
			// The classification, as the reason: the same word the fleet
			// page groups the failure on. contract_retryable here was folded
			// to _other by the normaliser, and the field people grep said
			// nothing while the two beside it said schedule_conflict.
			ReasonCode: observability.ActivationFailureReason(
				observability.ActivationFailureStage(failure.Stage), observability.ActivationFailureClass(failure.Class)),
			ActivationFailure: &observability.ActivationFailureFacts{
				Stage:                                observability.ActivationFailureStage(failure.Stage),
				Class:                                observability.ActivationFailureClass(failure.Class),
				DrainingQueryGroups:                  failure.DrainingQueryGroups,
				CandidateQueryGroups:                 failure.CandidateQueryGroups,
				ReappearedQueryGroups:                failure.ReappearedQueryGroups,
				ReappearedQueryGroupSamples:          samples,
				ReappearedQueryGroupSamplesTruncated: samplesTruncated,
			},
			Err: err,
		})
	}
	fallback, lastGood, fallbackErr := runtime.keepLastGood(ctx, observability.SourceKindCompiledSnapshot, err)
	// The last good activation keepLastGood answered with is what the fleet
	// keeps executing; the outcome names it beside the publication it could
	// not reach, so the standing can say both. Zero when even that could not
	// be read, which the standing keeps apart from "on the last good one".
	outcome.Applied = lastGood.Current
	fallback.Activation = outcome
	return controlplane.ActivationState{}, phaseTwoActivationFallback{result: fallback, err: fallbackErr}, false
}

func (runtime *productionPhaseTwoControl) enrichSourceRefreshCounts(
	ctx context.Context,
	facts *observability.SourceRefreshFacts,
	previous controlplane.ActivationState,
	previousErr error,
	current controlplane.ActivationState,
	currentCount *int,
) {
	sameSet := previousErr == nil && previous.Current == current.Current &&
		previous.ActiveQGSetRef == current.ActiveQGSetRef
	if sameSet {
		if currentCount != nil {
			facts.CountsKnown = true
			facts.OldQueryGroups = *currentCount
			facts.NewQueryGroups = *currentCount
		}
		return
	}
	previousMissing := errors.Is(previousErr, controlplane.ErrActivationUnavailable)
	if previousMissing {
		if currentCount != nil {
			facts.CountsKnown = true
			facts.NewQueryGroups = *currentCount
			facts.AddedQueryGroups = *currentCount
		}
		return
	}
	if previousErr != nil && !previousMissing {
		return
	}

	// Exact set reads are diagnostic only and are limited to legacy references
	// or a real publication transition where added/retired overlap is unknown.
	currentGroups, err := runtime.loadCurrentActiveQueryGroups(ctx, current)
	if err != nil {
		return
	}
	previousGroups := []execution.QueryGroupIdentity{}
	if sameSet {
		previousGroups = append(previousGroups, currentGroups...)
	} else if !previousMissing {
		previousGroups, err = runtime.loadCurrentActiveQueryGroups(ctx, previous)
		if err != nil {
			return
		}
	}
	facts.CountsKnown = true
	facts.OldQueryGroups = len(previousGroups)
	facts.NewQueryGroups = len(currentGroups)
	previousSet := make(map[execution.QueryGroupIdentity]struct{}, len(previousGroups))
	for _, queryGroup := range previousGroups {
		previousSet[queryGroup] = struct{}{}
	}
	currentSet := make(map[execution.QueryGroupIdentity]struct{}, len(currentGroups))
	for _, queryGroup := range currentGroups {
		currentSet[queryGroup] = struct{}{}
		if _, existed := previousSet[queryGroup]; !existed {
			facts.AddedQueryGroups++
		}
	}
	for _, queryGroup := range previousGroups {
		if _, exists := currentSet[queryGroup]; !exists {
			facts.RetiredQueryGroups++
		}
	}
}

func knownSourceRefreshStatus(status controlplane.SourceRefreshStatus) bool {
	switch status {
	case controlplane.SourceRefreshPublished, controlplane.SourceRefreshUnchanged,
		controlplane.SourceRefreshPublicationConflict:
		return true
	default:
		return false
	}
}

func sourceRefreshIdentity(
	result controlplane.SourceRefreshResult,
	publication controlplane.SnapshotPublicationRef,
) *observability.SourceRefreshFacts {
	return &observability.SourceRefreshFacts{
		Status: observability.SourceRefreshStatus(result.Status), ObservationID: result.Observation,
		SnapshotRevision: string(publication.SnapshotRevision), PublicationEpoch: publication.PublicationEpoch,
		CompiledStrategies: result.CompiledStrategies, ReusedStrategies: result.ReusedStrategies,
		ReadMode:            observability.SourceReadMode(result.ReadMode),
		ReadReason:          observability.SourceReadReason(result.ReadReason),
		StrategiesRead:      result.StrategiesRead,
		Build:               observability.SourceRefreshBuild(result.Build),
		ChangeSignalPresent: result.ChangeSignalPresent, ChangeSignalAgeSeconds: result.ChangeSignalAgeSeconds,
		RetainedStaleRevisions:  result.RetainedStaleRevisions,
		LastGoodIdentityChanged: result.LastGoodIdentityChanged,
	}
}

func sourceRefreshCurrentCount(
	state controlplane.ActivationState,
	queryGroups []execution.QueryGroupIdentity,
) *int {
	reference := state.ActiveQGSetRef
	if reference != (controlplane.ActiveQueryGroupSetRef{}) {
		if reference.SchemaVersion != "alarmd-active-qg-set-v1" || len(reference.Digest) != 64 {
			return nil
		}
		if _, err := hex.DecodeString(reference.Digest); err != nil {
			return nil
		}
		count := int(reference.QGCount)
		if count < 0 || uint64(count) != reference.QGCount {
			return nil
		}
		return &count
	}
	if len(state.Draining) == 0 && queryGroups != nil {
		count := len(queryGroups)
		return &count
	}
	return nil
}

// renewCurrentObjects renews what the current activation names. A renewal
// that finds the activation header missing - the body there, the header not -
// has the header written back from the body and is tried once more: every
// guarded write compares against the header, so until it is back nothing the
// activation names is renewed, on any round, and the fleet stops executing
// when those objects expire. A header another cutover moved is a conflict
// and is left to the next round, as before.
func (runtime *productionPhaseTwoControl) renewCurrentObjects(ctx context.Context) error {
	err := runtime.dependencies.Repository.RenewCurrentActivationObjects(ctx)
	if !errors.Is(err, controlplane.ErrActivationHeaderMissing) {
		return err
	}
	outcome, rebuildErr := runtime.dependencies.Repository.RebuildActivationHeader(ctx)
	if rebuildErr != nil {
		return fmt.Errorf("%w; writing it back: %v", err, rebuildErr)
	}
	switch outcome {
	case controlplane.ActivationHeaderRebuilt, controlplane.ActivationHeaderRebuildNotNeeded,
		controlplane.ActivationHeaderRebuildConflict:
		// A conflict is another writer's header, or a new body, landing
		// between the read and the write: there is something to renew
		// against now, and the renewal answers for whatever it is - a header
		// that moved is a conflict it does not report, one still missing is
		// reported as missing. Returning the missing header here reported
		// the round degraded for a header that was already back.
		return runtime.dependencies.Repository.RenewCurrentActivationObjects(ctx)
	default:
		return fmt.Errorf("%w; writing it back: %s", err, outcome)
	}
}

// renewalReason names a failed renewal: a missing activation header by
// itself, anything else as the Redis failure it was.
func renewalReason(err error) observability.ReasonCode {
	if errors.Is(err, controlplane.ErrActivationHeaderMissing) {
		return observability.ReasonCode(contract.ReasonActivationMissing)
	}
	return observability.ReasonCode(contract.ReasonRedisUnavailable)
}

// observeCurrentObjectRenewal reports a renewal that failed. A conflict -
// another cutover's header - and an activation that is not there yet are the
// next round's to settle and are not reported. A missing header is: it is
// not another writer's and settles on no round by itself, and returning
// quietly on it is how the fleet ran a day without renewing anything.
func (runtime *productionPhaseTwoControl) observeCurrentObjectRenewal(ctx context.Context, err error) {
	if !errors.Is(err, controlplane.ErrActivationHeaderMissing) &&
		(errors.Is(err, controlplane.ErrActivationConflict) || errors.Is(err, controlplane.ErrActivationUnavailable)) {
		return
	}
	reason := renewalReason(err)
	runtime.renewMu.Lock()
	degraded := runtime.renewDegraded
	if err != nil {
		runtime.renewDegraded = true
	} else {
		runtime.renewDegraded = false
	}
	runtime.renewMu.Unlock()
	if err != nil && !degraded {
		runtime.dependencies.Observer.Observe(ctx, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageActiveQGSet,
			Result: observability.ResultDegraded, ReasonCode: reason,
			SourceKind: observability.SourceKindCompiledSnapshot, Err: err,
		})
	} else if err == nil && degraded {
		runtime.dependencies.Observer.Observe(ctx, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageActiveQGSet,
			Result: observability.Result(observability.ResultRecovered), ReasonCode: observability.ReasonCode(contract.ReasonRedisUnavailable),
			SourceKind: observability.SourceKindCompiledSnapshot,
		})
	}
}

// The activation it answered with travels back as the second result, so a
// caller that failed to move the activation can say which publication the
// fleet is therefore still executing.
func (runtime *productionPhaseTwoControl) keepLastGood(
	ctx context.Context,
	sourceKind observability.SourceKind,
	cause error,
) (phaseTwoControlRefreshResult, controlplane.ActivationState, error) {
	reason := observability.ReasonContractRetryable
	if errors.Is(cause, controlplane.ErrPublicationOccurrenceCollision) {
		reason = observability.ReasonContractDeterministic
	}
	state, err := runtime.dependencies.Repository.LoadActivationHead(ctx)
	if errors.Is(err, controlplane.ErrActivationUnavailable) {
		return phaseTwoControlRefreshResult{}, controlplane.ActivationState{}, cause
	}
	if err != nil {
		return phaseTwoControlRefreshResult{}, controlplane.ActivationState{}, errors.Join(cause, err)
	}
	queryGroups, err := runtime.loadActiveQueryGroups(ctx, state)
	if err != nil {
		if errors.Is(err, controlplane.ErrSnapshotUnavailable) {
			return phaseTwoControlRefreshResult{
				Status: phaseTwoControlDegradedLastGood, SourceKind: sourceKind,
				ReasonCode: reason, Cause: cause,
			}, state, nil
		}
		return phaseTwoControlRefreshResult{}, controlplane.ActivationState{}, errors.Join(cause, err)
	}
	return phaseTwoControlRefreshResult{
		QueryGroups: queryGroups, Status: phaseTwoControlDegradedLastGood, SourceKind: sourceKind,
		ReasonCode: reason, Cause: cause,
	}, state, nil
}

func (runtime *productionPhaseTwoControl) loadActiveQueryGroups(
	ctx context.Context,
	state controlplane.ActivationState,
) ([]execution.QueryGroupIdentity, error) {
	if state.RecordRevision == 0 || state.Current.SnapshotRevision == "" || state.Current.PublicationEpoch == 0 {
		return nil, errors.New("phase-two activation state is incomplete")
	}
	queryGroups, err := runtime.loadCurrentActiveQueryGroups(ctx, state)
	if err != nil {
		return nil, err
	}
	active := make(map[execution.QueryGroupIdentity]struct{}, len(queryGroups)+len(state.Draining))
	for _, queryGroup := range queryGroups {
		active[queryGroup] = struct{}{}
	}
	drainingFacts := &observability.DrainingQGFacts{Total: len(state.Draining)}
	now := execution.EvaluationTime(runtime.dependencies.Now().Unix())
	terminationWindow := controlplane.DrainingTerminationWindow(runtime.dependencies.MaxReplayAge)
	addSample := func(draining controlplane.DrainingQueryGroup, load execution.ProgressLoadResult, disposition string, retention prunedCursor) {
		if retention.pruned {
			drainingFacts.CursorPruned++
		}
		if len(drainingFacts.Samples) >= observability.MaxDrainingQGLogSamples {
			drainingFacts.Truncated = true
			return
		}
		nextSlot, inFlight := int64(0), ""
		if load.Progress != nil {
			nextSlot = int64(load.Progress.NextSlot)
			switch {
			case load.Progress.UnfinishedRange != nil:
				inFlight = observability.DrainingInFlightRange
			case load.Progress.UnfinishedSlot != nil:
				inFlight = observability.DrainingInFlightSlot
			}
		}
		drainingFacts.Samples = append(drainingFacts.Samples, observability.DrainingQGSample{
			QueryGroupKey: string(draining.QueryGroup), RetiredBoundary: int64(draining.RetiredBoundary),
			NextSlot: nextSlot, ProgressStatus: string(load.Status), Disposition: disposition,
			EarliestRetainedSlot: retention.earliest, CursorPruned: retention.pruned, InFlight: inFlight,
		})
	}
	for _, draining := range state.Draining {
		if _, current := active[draining.QueryGroup]; current {
			drainingFacts.Isolated++
			runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup,
				errors.New("phase-two Query Group cannot be current and draining"))
			continue
		}
		retiredAt, retired, err := runtime.dependencies.Schedules.ReadScheduleRetirement(ctx, draining.QueryGroup)
		if err != nil {
			if runtime.isLocalDrainingError(ctx, draining.QueryGroup, err) {
				drainingFacts.Isolated++
				continue
			}
			return nil, err
		}
		if !retired || retiredAt != draining.RetiredBoundary {
			drainingFacts.Isolated++
			runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup,
				errors.New("phase-two draining projection differs from persisted Schedule retirement"))
			continue
		}
		identity := execution.ProgressIdentity{QueryGroup: draining.QueryGroup}
		load, err := runtime.dependencies.Progress.LoadProgress(ctx, identity)
		if err != nil {
			if runtime.isLocalDrainingError(ctx, draining.QueryGroup, err) {
				drainingFacts.Isolated++
				continue
			}
			return nil, err
		}
		if err := load.Validate(identity); err != nil {
			drainingFacts.Isolated++
			runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup, err)
			continue
		}
		drained := load.Status == execution.ProgressFound && load.Progress.UnfinishedRange == nil && load.Progress.NextSlot >= draining.RetiredBoundary
		if load.Status == execution.ProgressMissing {
			initial, err := runtime.dependencies.Schedules.ReadInitialFrozenSchedule(ctx, draining.QueryGroup)
			if err != nil {
				if runtime.isLocalDrainingError(ctx, draining.QueryGroup, err) {
					drainingFacts.Isolated++
					continue
				}
				return nil, err
			}
			isolated := false
			for {
				if err := initial.Validate(); err != nil || initial.Segment.QueryGroup != draining.QueryGroup {
					drainingFacts.Isolated++
					runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup,
						errors.New("phase-two draining Schedule is invalid"))
					isolated = true
					break
				}
				if _, hasSlot := initial.FirstSlot(); hasSlot {
					break
				}
				if initial.Segment.End == nil || *initial.Segment.End > draining.RetiredBoundary {
					drainingFacts.Isolated++
					runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup,
						errors.New("phase-two draining Schedule does not reach its retirement boundary"))
					isolated = true
					break
				}
				if *initial.Segment.End == draining.RetiredBoundary {
					drained = true
					break
				}
				next, err := runtime.dependencies.Schedules.ReadSuccessorFrozenSchedule(
					ctx, draining.QueryGroup, *initial.Segment.End,
				)
				if err != nil {
					if runtime.isLocalDrainingError(ctx, draining.QueryGroup, err) {
						drainingFacts.Isolated++
						isolated = true
						break
					}
					return nil, err
				}
				if next.Segment.Start < *initial.Segment.End {
					drainingFacts.Isolated++
					runtime.isolateDrainingQueryGroup(ctx, draining.QueryGroup,
						errors.New("phase-two draining Schedule Segments overlap"))
					isolated = true
					break
				}
				initial = next
			}
			if isolated {
				continue
			}
		}
		if drained {
			continue
		}
		// An undrained Query Group stays active only while it can still
		// execute. Past the termination window every retired Slot is older
		// than the replay age, so keeping it active would only source-block
		// the Query Group on every tick without ever advancing Progress.
		retention := runtime.prunedCursor(ctx, draining.QueryGroup, load)
		if controlplane.DrainingQueryGroupTerminated(draining, now, terminationWindow) {
			drainingFacts.Retired++
			addSample(draining, load, observability.DrainingQGSampleRetired, retention)
			continue
		}
		active[draining.QueryGroup] = struct{}{}
		drainingFacts.Undrained++
		addSample(draining, load, "", retention)
	}
	runtime.dependencies.Observer.Observe(ctx, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageDrainingQGReconciled,
		Result: observability.ResultSuccess, Operation: observability.OperationLoad,
		DrainingQG: drainingFacts,
	})
	queryGroups = queryGroups[:0]
	for queryGroup := range active {
		queryGroups = append(queryGroups, queryGroup)
	}
	sort.Slice(queryGroups, func(left, right int) bool { return queryGroups[left] < queryGroups[right] })
	return queryGroups, nil
}

func (runtime *productionPhaseTwoControl) loadCurrentActiveQueryGroups(
	ctx context.Context,
	state controlplane.ActivationState,
) ([]execution.QueryGroupIdentity, error) {
	queryGroups, err := runtime.dependencies.Repository.LoadActiveQueryGroupSet(ctx, state.ActiveQGSetRef)
	if err != nil {
		return nil, err
	}
	sort.Slice(queryGroups, func(left, right int) bool { return queryGroups[left] < queryGroups[right] })
	for index := 1; index < len(queryGroups); index++ {
		if queryGroups[index-1] == queryGroups[index] {
			return nil, errors.New("phase-two active Snapshot contains duplicate Query Groups")
		}
	}
	return queryGroups, nil
}

// prunedCursor is what a draining Query Group's timeline says about the
// Progress cursor: the earliest Slot the timeline still holds, and whether
// the cursor lies before it. A cursor in that position asks for a Slot no
// read can find, so the Query Group blocks on every attempt and never
// drains; a retirement that keeps returning it then holds it for as long as
// the projection lives. The claim is made only from a timeline that was
// read: a read that fails, or a Progress that carries no cursor, says
// nothing, because "could not read" must not be mistaken for "pruned".
// Nothing acts on the answer yet; it is reported so the move it would
// justify can be read against real numbers first.
type prunedCursor struct {
	earliest int64
	pruned   bool
}

func (runtime *productionPhaseTwoControl) prunedCursor(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	load execution.ProgressLoadResult,
) prunedCursor {
	if load.Status != execution.ProgressFound || load.Progress == nil {
		return prunedCursor{}
	}
	initial, err := runtime.dependencies.Schedules.ReadInitialFrozenSchedule(ctx, queryGroup)
	if err != nil || initial.Validate() != nil || initial.Segment.QueryGroup != queryGroup {
		return prunedCursor{}
	}
	earliest := initial.Segment.Start
	if first, ok := initial.FirstSlot(); ok {
		earliest = first
	}
	return prunedCursor{earliest: int64(earliest), pruned: load.Progress.NextSlot < earliest}
}

func (runtime *productionPhaseTwoControl) isLocalDrainingError(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	err error,
) bool {
	var invalidProgress *progress.DeterministicInvalidError
	var invalidSchedule *controlplane.DeterministicScheduleError
	if !errors.Is(err, controlplane.ErrScheduleUnavailable) && !errors.As(err, &invalidProgress) &&
		!errors.As(err, &invalidSchedule) {
		return false
	}
	runtime.isolateDrainingQueryGroup(ctx, queryGroup, err)
	return true
}

func (runtime *productionPhaseTwoControl) isolateDrainingQueryGroup(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	err error,
) {
	runtime.dependencies.Observer.Observe(ctx, observability.Observation{
		Component:  observability.ComponentControlPlane,
		Stage:      observability.StageSnapshotUnavailable,
		Result:     observability.ResultDegraded,
		Operation:  observability.OperationLoad,
		ReasonCode: observability.ReasonContractDeterministic,
		Trace:      observability.TraceFields{QueryGroupKey: string(queryGroup)},
		Err:        err,
	})
}

var _ phaseTwoControlRuntime = (*productionPhaseTwoControl)(nil)

type productionPhaseTwoActivationSource interface {
	LoadActivations(context.Context, execution.PlanActivationRequest) (execution.PlanActivationResult, error)
}

type productionPhaseTwoActivation struct {
	source productionPhaseTwoActivationSource
}

func (activation productionPhaseTwoActivation) IsPlanActive(
	ctx context.Context,
	contractRef execution.FrozenExecutionContractRef,
	plan execution.PlanKey,
	epoch execution.StateApplyEpoch,
) (bool, error) {
	if activation.source == nil || epoch == 0 {
		return false, errors.New("phase-two production Plan activation is invalid")
	}
	request := execution.PlanActivationRequest{Contract: contractRef, Plans: []execution.PlanKey{plan}}
	result, err := activation.source.LoadActivations(ctx, request)
	if err != nil {
		return false, err
	}
	if err := result.Validate(request); err != nil {
		return false, err
	}
	fact := result.Facts[0]
	return (fact.Selection == execution.ActivationCurrent || fact.Selection == execution.ActivationPending) &&
		fact.Selected.StateApplyEpoch == epoch, nil
}

type productionPhaseTwoOwnershipStore interface {
	scheduler.AssignmentStore
	ownership.LeaseStore
	RegisterWorker(context.Context, ownership.WorkerRegistration) error
	PublishAssignmentIndex(context.Context, ownership.PublicationAuthority, time.Time, []ownership.AssignedSetWrite) (ownership.AssignmentIndexPublication, error)
	ReadAssignmentIndex(context.Context) (ownership.AssignmentIndex, error)
	ReadAssignedSet(context.Context, string) (ownership.AssignedSet, error)
	AcquireControlLeader(context.Context, string, time.Time, time.Duration) (ownership.PublicationAuthority, error)
	RenewControlLeader(context.Context, ownership.PublicationAuthority, time.Time, time.Duration) (ownership.PublicationAuthority, error)
	SweepAssignments(context.Context, ownership.PublicationAuthority, map[execution.QueryGroupIdentity]struct{}) (ownership.AssignmentSweep, error)
	RecheckAssignments(context.Context, ownership.PublicationAuthority, map[execution.QueryGroupIdentity]struct{}, []execution.QueryGroupIdentity) (ownership.AssignmentSweep, error)
	Close() error
}

type productionPhaseTwoSlotCatalog interface {
	ReadInitialFrozenSchedule(context.Context, execution.QueryGroupIdentity) (execution.FrozenQueryGroupSchedule, error)
	ReadFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadSuccessorFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error)
	ReadScheduleRetirement(context.Context, execution.QueryGroupIdentity) (execution.EvaluationTime, bool, error)
	NextSlotAfter(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.EvaluationTime, error)
	FreezeSlotContract(context.Context, execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error)
	ReadSegmentRepair(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.SegmentRepair, bool, error)
}

type productionPhaseTwoProgressReader interface {
	LoadProgress(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error)
}

type productionPhaseTwoOwnershipDependencies struct {
	// Roles is omitted by legacy callers for the shared process. A Control
	// process has no local executor or flight coordinator.
	Roles roles.Set
	// ControlCandidate is a Worker without the control role that stands as
	// a fallback Control Leader candidate: it takes the lease and publishes
	// Assignments under it like a control process, and needs the same
	// coordination dependencies.
	ControlCandidate bool
	// SegmentSkip is the values' ask for the segment skip word
	// (phase_two.control.segment_skip): the Leader sets it on the records
	// while every ready worker declares the contract (reconcileSegmentSkip).
	SegmentSkip bool
	// ReadyWorkers records each round's ready set for the capabilities the
	// source round builds the Catalog by - items detected over several
	// inputs, realtime input (readyWorkersGate). Nil records nothing.
	ReadyWorkers *readyWorkersGate
	// RealtimePlacement is the router's capability placement, given the Query
	// Groups RealtimeGroups reads each round before the placements - the
	// realtime ones and the pieces detecting no-data (realtimePlacement). Nil
	// reads none.
	RealtimePlacement *realtimePlacement
	RealtimeGroups    func(context.Context) (placementGroups, error)
	// QueryCooldowns keeps each owned Query Group's place in the query
	// cooldown pool across restarts and owners. Nil keeps it in the Runner
	// alone, which is what every runtime did before.
	QueryCooldowns scheduler.QueryCooldownStore
	ReadHolds      *productionReadHolds
	// HandoverLedger is bound to each Query Group's session as it is opened
	// and released, and reads the ledgers of those opened (LoadOpened); nil
	// where the recovery gate answers from the link's copy, which keeps
	// nothing a process would hand over.
	HandoverLedger *productionHandoverLedger
	// LeaseShort hears each write held back because its Query Group's lease
	// was short. Optional.
	LeaseShort *leaseShortLines
	// DropRuntimeWitnesses lets go of the preflight witnesses a released
	// Query Group left in the execution store, up to the last Slot the
	// releasing session ran. Nil drops none: they leave by the cache's bounds.
	DropRuntimeWitnesses func(execution.QueryGroupIdentity, execution.EvaluationTime)
	// ForgetQueryGroup lets go of what the Slot coordinator keeps of a
	// released Query Group (worker.ForgetQueryGroup).
	// Nil forgets nothing.
	ForgetQueryGroup func(execution.QueryGroupIdentity)
	// Traces exports the spans of the Slots it samples; nil exports none.
	Traces *tracing.Exporter
	// DecisionLag hears each decided Slot's lag (the flow's evaluate
	// stage); nil hears nothing.
	DecisionLag func(time.Duration)
	Store       productionPhaseTwoOwnershipStore
	WorkerID    string
	Catalog     productionPhaseTwoSlotCatalog
	Progress    productionPhaseTwoProgressReader
	Executor    scheduler.Executor
	Now         func() time.Time
	Reconcile   *scheduler.Reconciler
	// Activations is the catalog the Control Leader's copy of the records
	// reads other processes' activations from and hears its own on. Nil
	// looks for none: an activation made elsewhere reaches the copy by the
	// backstop alone.
	Activations      leaderActivations
	ControlLeaderTTL time.Duration
	Observer         observability.Observer
	// SteppedDownAsLeader is told when this process stops being the Control
	// Leader, so the readings that belong to the role can be taken off the
	// scrape. Optional; a runtime without it keeps its last readings, which
	// is what every runtime did before.
	SteppedDownAsLeader func()
	Flights             *scheduler.FlightCoordinator
	RecoveryLimits      scheduler.RecoveryLimits
	// QueryLatency is each Query Group's own reading of how long its query
	// takes (the lookback's), which decides whether a round taken over late
	// can still run as a normal round. Optional: without it every such round
	// is judged by RecoveryLimits.TakeoverDivertFloor.
	QueryLatency scheduler.QueryLatency
	// LookbackBusy reads what the lookback has of a Query Group in flight
	// or reserved, for the slot_skipped line. Optional.
	LookbackBusy scheduler.LookbackBusy
	// InheritedQueryLatency is the previous owner's reading of a Query
	// Group's query duration, as the group's read-hold record keeps it,
	// asked when the group has no reading of its own here: what a group just
	// taken over is judged by before the fallback. Optional: without it no
	// group has an inherited reading.
	InheritedQueryLatency     scheduler.QueryLatency
	PostRecoveryTerminalDelay time.Duration
	QueryDeadlineReserve      time.Duration
	SnapshotRetention         time.Duration
	PublicationDelayAllowance time.Duration
	// SettlingWait is access's MinReadyDelay, given to the slot source so it
	// can tell a replay it could dispatch from one it could only dispatch and
	// then abandon. The two were derived in two packages that did not read each
	// other, and a wait longer than the replay window was the result.
	SettlingWait time.Duration
	// LeaseTTL and ReconcileInterval set how long the rebalance writer waits
	// after the ready set changed before it moves anything: a lease TTL for
	// the leases a departed worker still holds to lapse, plus two rounds for
	// the reconcile to have re-placed what it released. Moving during a
	// rolling update would hand Query Groups to a replica about to be
	// terminated; moving after it settles is one convergence.
	LeaseTTL          time.Duration
	ReconcileInterval time.Duration
	// ContentScopes reads the content each Query Group is currently
	// published with -- the ObjectDigest the current activation's manifest
	// names for it -- for the reconcile round to write into Assignment
	// records (decision-016). Required: a leader that cannot read them
	// cannot start the contract, and one that reads them from a fallback
	// would name content the fleet is not executing.
	ContentScopes func(context.Context) (map[execution.QueryGroupIdentity]string, error)
	// ViewStream and ViewSource are decision-016's view stream: the round
	// hands the stream the desired set it arrived at, built from what the
	// source says the fleet executes. Both nil is a runtime without the
	// stream, which every round tolerates.
	ViewStream *viewstream.Server
	ViewSource viewSource
	// Costs is the Leader's ledger of what each Worker's heartbeat reported
	// its Query Groups cost, judged for the byte constraint each round
	// (decision-020 section 5.7). Nil is a runtime that judges nothing and
	// reports every ready Worker as not judged.
	Costs *scheduler.CostLedger
	// TimelineRepairs is where the round leaves the Query Groups the ready
	// Workers name as having an unreadable Schedule timeline, for the
	// activation reconciler to read again (controlplane.TimelineRepairSource).
	// Nil is a runtime that collects nothing; a timeline is then rewritten
	// only when a cutover reads it.
	TimelineRepairs *controlplane.TimelineRepairRequests
}

type productionPhaseTwoOwnership struct {
	dependencies productionPhaseTwoOwnershipDependencies
	// pieceSources is the realtime Query Groups of the publication the
	// Leader read last, which the pieces of the next are cut from
	// (readRealtimePlacement).
	pieceSources pieceSources
	// workerSession is this process's worker session (MaintainWorkerSession).
	workerSession workerSessionHolder
	reconciler    *scheduler.Reconciler
	// records is the Control Leader's copy of the Assignment records for its
	// term, which the reconciler and every other record read and write of
	// the Leader go through (leaderRecordCache).
	records *leaderRecordCache
	flights *scheduler.FlightCoordinator
	// lookbackPlanner is the Leader's lookback planning after each view
	// publication (WithLookbackPlanner); nil plans nothing.
	lookbackPlanner *lookbackPlanner
	// viewGate decides, per Slot read, whether a Query Group is executed
	// from the installed view (decision-016 batch 4); nil reads every
	// Query Group the control plane's way.
	viewGate *viewExecutionGate
	// localView is the installed view a Runner admits its attempts from
	// without a fence check, while the Leader was heard within
	// localViewHeard; countLocalCheck counts each check (015 R1). Nil checks
	// every attempt's fence with the store.
	localView       localOwnershipView
	localViewHeard  time.Duration
	countLocalCheck func(outcome, reason string)
	// takeovers is when this process took each Query Group over, shared by
	// every Slot source it opens: a Query Group reopened here keeps the
	// moment, so only Slots due before a real takeover are replayed past the
	// distance rule (scheduler.TakeoverClock).
	takeovers *scheduler.TakeoverClock

	mu        sync.Mutex
	authority ownership.PublicationAuthority

	// indexDigests remembers, per ready worker, the content digest of the
	// assigned set this Leader last wrote, so a round only rewrites sets
	// that changed; it is forgotten when the fence epoch changes.
	indexEpoch   uint64
	indexDigests map[string][sha256.Size]byte
	indexReader  assignmentIndexReader

	// lastRebalance is the plan the latest round computed, kept for the
	// fleet snapshot this replica publishes. Nil until this process has
	// planned a round, which only a Leader does.
	lastRebalance *fleet.RebalanceFacts
	// lastRefused is the reasons the latest round's count correction
	// refused candidates for, sorted and joined: a round whose reasons
	// differ writes its rebalance line (RefusedChanged).
	lastRefused string
	// segmentSkipGate is the segment skip gate this Leader's latest round
	// found (segmentSkipGateChanged).
	segmentSkipGate segmentSkipGate
	// lastAssignmentScope is the same round's census of the content scope
	// on the records it settled, for the fleet snapshot. Nil until a round.
	lastAssignmentScope *fleet.AssignmentScopeFacts
	// lastAssignmentSweep is the latest sweep of retired records, success or
	// failure, for the fleet snapshot. Nil until a sweep has run.
	lastAssignmentSweep *fleet.AssignmentSweepFacts
	// lastLeaderRound is the latest reconcile round stage by stage, and
	// leaderRounds and leaderRoundSeconds the rounds this process has led,
	// by result, and their seconds by stage, the whole round under "total".
	// Only a round that held the authority is counted: one that could not
	// get it was not a leader's round.
	lastLeaderRound    *fleet.LeaderRoundFacts
	leaderRounds       map[string]uint64
	leaderRoundSeconds map[string]float64

	// readySet is the ready set the last round reconciled against and when
	// it last changed, remembered under the fence epoch it was observed in;
	// a new Leader starts a fresh memory and so waits out one window before
	// it moves anything.
	readyEpoch     uint64
	readySet       map[string]struct{}
	readyChangedAt time.Time

	// lastSet is the Query Group set the last round ran, under the fence
	// epoch it ran in, and sweepOwed whether the last sweep left retired
	// records behind because a lease still held them. A round sweeps when
	// it is the first of a term, when a Query Group of the last round's set
	// is gone, or when a sweep is owed: those are the moments a record can
	// be left behind or still be waiting.
	//
	// The last round's set, not the last swept set: a Query Group that
	// arrived after a sweep and left before the next one was in no swept
	// set, so measured against that it never left, and its record stayed
	// for good. And owed, because a record a lease still held is reclaimed
	// only by a later sweep, which nothing else asked for once the set was
	// remembered as swept.
	//
	// sweepOwed is a full sweep owed by one that failed; sweepHeld the
	// retired Query Groups whose records a live lease kept, which the next
	// round reads again by name (RecheckAssignments) instead of walking the
	// key space for them: one retirement with its lease still live walked
	// it eight or nine rounds in a row on a deployment (015 O2).
	sweptEpoch uint64
	lastSet    map[execution.QueryGroupIdentity]struct{}
	sweepOwed  bool
	sweepHeld  []execution.QueryGroupIdentity
}

// rebalanceStabilisation is how long the ready set must have been unchanged
// before a round publishes the moves it planned.
func (runtime *productionPhaseTwoOwnership) rebalanceStabilisation() time.Duration {
	return runtime.dependencies.LeaseTTL + 2*runtime.dependencies.ReconcileInterval
}

func newProductionPhaseTwoOwnership(
	dependencies productionPhaseTwoOwnershipDependencies,
) (*productionPhaseTwoOwnership, error) {
	selected, err := roles.Resolve(dependencies.Roles)
	if err != nil {
		return nil, err
	}
	dependencies.Roles = selected
	if dependencies.Store == nil || dependencies.WorkerID == "" || dependencies.Catalog == nil ||
		dependencies.Progress == nil || dependencies.Now == nil || dependencies.Observer == nil {
		return nil, errors.New("phase-two production ownership dependencies are incomplete")
	}
	if selected.Has(roles.Worker) {
		if dependencies.Executor == nil || dependencies.Flights == nil || dependencies.RecoveryLimits.Validate() != nil {
			return nil, errors.New("phase-two production Worker execution dependencies are incomplete")
		}
		if dependencies.PostRecoveryTerminalDelay <= 0 || dependencies.QueryDeadlineReserve <= 0 ||
			dependencies.SnapshotRetention <= 0 || dependencies.PublicationDelayAllowance <= 0 ||
			dependencies.SettlingWait <= 0 {
			return nil, errors.New("phase-two post-recovery terminal delay is required")
		}
	}
	if selected.Has(roles.Control) || dependencies.ControlCandidate {
		if dependencies.ControlLeaderTTL <= 0 || dependencies.Reconcile == nil {
			return nil, errors.New("phase-two production Control coordination dependencies are incomplete")
		}
		if dependencies.LeaseTTL <= 0 || dependencies.ReconcileInterval <= 0 {
			return nil, errors.New("phase-two rebalance stabilisation inputs are required")
		}
		if dependencies.ContentScopes == nil {
			return nil, errors.New("phase-two content scope reader is required")
		}
	}
	records := newLeaderRecordCache(dependencies.Store, dependencies.Activations)
	if dependencies.Activations != nil {
		dependencies.Activations.OnRecordTimelineRevisions(records.noteActivation)
	}
	return &productionPhaseTwoOwnership{
		dependencies: dependencies, reconciler: dependencies.Reconcile.WithStore(records), records: records,
		flights: dependencies.Flights, takeovers: scheduler.NewTakeoverClock(),
	}, nil
}

func (runtime *productionPhaseTwoOwnership) RegisterWorker(
	ctx context.Context,
	registration ownership.WorkerRegistration,
) error {
	if runtime == nil {
		return errors.New("phase-two production ownership is not initialized")
	}
	if !runtime.hasRole(roles.Worker) {
		return errors.New("worker_role_required: worker registration requires worker role")
	}
	if registration.WorkerID != runtime.dependencies.WorkerID {
		return errors.New("phase-two worker registration identity mismatch")
	}
	return runtime.dependencies.Store.RegisterWorker(ctx, registration)
}

func (runtime *productionPhaseTwoOwnership) TryAcquireControlLeader(
	ctx context.Context,
	at time.Time,
	ttl time.Duration,
) (bool, error) {
	if runtime == nil || at.IsZero() || ttl != runtime.dependencies.ControlLeaderTTL {
		return false, errors.New("phase-two production Control Leader acquisition is invalid")
	}
	if !runtime.controlCapable() {
		return false, errors.New("phase-two Control Leader acquisition requires control role")
	}
	_, err := runtime.ensureControlAuthority(ctx, at)
	if errors.Is(err, ownership.ErrLeaseBusy) {
		return false, nil
	}
	return err == nil, err
}

// collectUnreadableTimelines hands the activation reconciler the Query
// Groups the ready Workers name as having an unreadable timeline, among the
// ones the round runs. It is the registrations the round has just read, so
// it costs no read of its own; the names are replaced whole each round, and
// a Query Group no Worker names any more is no longer looked at.
func (runtime *productionPhaseTwoOwnership) collectUnreadableTimelines(
	workers []ownership.WorkerRegistration,
	active []execution.QueryGroupIdentity,
) {
	if runtime.dependencies.TimelineRepairs == nil {
		return
	}
	running := make(map[execution.QueryGroupIdentity]struct{}, len(active))
	for _, queryGroup := range active {
		running[queryGroup] = struct{}{}
	}
	named := make(map[execution.QueryGroupIdentity]struct{})
	for _, worker := range workers {
		for _, name := range worker.UnreadableTimelines {
			queryGroup := execution.QueryGroupIdentity(name)
			if _, runs := running[queryGroup]; runs {
				named[queryGroup] = struct{}{}
			}
		}
	}
	list := make([]execution.QueryGroupIdentity, 0, len(named))
	for queryGroup := range named {
		list = append(list, queryGroup)
	}
	runtime.dependencies.TimelineRepairs.Replace(list)
}

// readRealtimePlacement gives the router the realtime Query Groups of the
// current publication before any placement of the round (realtimePlacement).
// A round that cannot read them keeps the set it read last and says so: a
// Redis blip does not let a realtime Query Group onto a worker that refuses
// it, and the line, counted by stage, says how often the set went unread.
func (runtime *productionPhaseTwoOwnership) readRealtimePlacement(ctx context.Context, term uint64) {
	if runtime.dependencies.RealtimePlacement == nil || runtime.dependencies.RealtimeGroups == nil {
		return
	}
	groups, err := runtime.dependencies.RealtimeGroups(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageRealtimePlacementRead,
			Result: observability.ResultDegraded, Operation: observability.OperationLoad,
			ReasonCode: observability.ReasonRealtimePlacementUnread, Err: err,
		})
		return
	}
	runtime.dependencies.RealtimePlacement.replace(groups)
	// The pieces of a re-split, read off this publication and the one read
	// before it, are counted at their sources' peaks until they have run.
	runtime.dependencies.Costs.Cut(runtime.pieceSources.next(term, groups.Plans, groups.Salt))
}

// contentScopesFor is the round's content policy. Declaring needs the
// current content in hand; a failed read is reported and the round leaves
// scopes as they are, because a round that withdrew on a read failure would
// turn a Redis blip into a fleet-wide rollback of the contract.
func (runtime *productionPhaseTwoOwnership) contentScopesFor(
	ctx context.Context,
	workers []ownership.WorkerRegistration,
) (scheduler.ContentScopes, error) {
	if !ownership.AllDeclare(workers, ownership.CapabilityContentScope) {
		return scheduler.ContentScopes{Policy: scheduler.ContentScopesWithdrawn}, nil
	}
	digests, err := runtime.dependencies.ContentScopes(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return scheduler.ContentScopes{}, err
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageAssignmentAcquired,
			Result: observability.ResultDegraded, Operation: observability.OperationTransition,
			ReasonCode: observability.ReasonInternalUnknown, Err: err,
		})
		return scheduler.ContentScopes{}, nil
	}
	return scheduler.ContentScopes{Policy: scheduler.ContentScopesDeclared, Digests: digests}, nil
}

func (runtime *productionPhaseTwoOwnership) PublishAssignments(
	ctx context.Context,
	queryGroups []execution.QueryGroupIdentity,
	at time.Time,
) (err error) {
	if runtime == nil || at.IsZero() {
		return newPhaseTwoInvariantError("phase-two production Assignment reconcile is invalid")
	}
	if !runtime.controlCapable() {
		return errors.New("phase-two Assignment publication requires control role")
	}
	round := newLeaderRoundTimer(at)
	authority, err := runtime.ensureControlAuthority(ctx, at)
	if err != nil {
		return err
	}
	round.done(fleet.LeaderRoundStageAuthority)
	defer func() { runtime.recordLeaderRound(round.finish(err)) }()
	ordered := append([]execution.QueryGroupIdentity(nil), queryGroups...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	for index, queryGroup := range ordered {
		if queryGroup == "" || (index > 0 && ordered[index-1] == queryGroup) {
			return newPhaseTwoInvariantError("phase-two production reconcile contains an invalid Query Group set")
		}
	}
	// One ready set per round: every Query Group below is settled against
	// the same workers, and a listing that fails fails the round before any
	// Query Group is touched, exactly as a failed listing did before.
	workers, registryReads, err := runtime.reconciler.ListReadyWorkers(ctx, at)
	if err != nil {
		return err
	}
	round.done(fleet.LeaderRoundStageReadyWorkers)
	runtime.dependencies.ReadyWorkers.record(workers)
	runtime.readRealtimePlacement(ctx, authority.Fence.OwnerEpoch)
	workers = runtime.dependencies.RealtimePlacement.forOutput(workers, at)
	runtime.collectUnreadableTimelines(workers, ordered)
	// The content contract's gate, decided once per round on the same ready
	// set the placements use: every ready worker declares it, and the round
	// brings each record to the content its Query Group is published with;
	// one does not, and the round withdraws every scope (decision-016
	// section 7.1.1). A leader that cannot read the current content this
	// round declares nothing and withdraws nothing -- unknown is not a
	// withdrawal -- and says so once per round.
	scopes, err := runtime.contentScopesFor(ctx, workers)
	if err != nil {
		return err
	}
	round.done(fleet.LeaderRoundStageContentScopes)
	// Every Query Group's record in one bounded batch, then the placement
	// decisions over it. Reading them one at a time cost the round a Redis
	// round trip per Query Group, all of it waiting, all of it before any
	// decision could be taken.
	// Placements are judged under the byte constraint's projection, from the
	// readings for the owners the records name before the round.
	// The term's copy of the records is brought to the activations made
	// since the last round and owes the round's share of the backstop; the
	// round then reads only the records the copy cannot say.
	if err := runtime.records.prepareRound(ctx, authority, ordered); err != nil {
		return err
	}
	// The account of the Query Groups changing holder is the term's: a new
	// term starts it over, and reads its landings from the records below.
	runtime.dependencies.Costs.Lead(authority.Fence.OwnerEpoch)
	settlement, err := runtime.reconciler.ReconcileRoundSettlingWithBytes(ctx, authority, ordered, workers, at, scopes,
		func(owners map[execution.QueryGroupIdentity]string) scheduler.ByteReadings {
			return runtime.dependencies.Costs.Readings(owners, workers)
		})
	records := settlement.Records
	runtime.observeControlReads(ctx, settlement, registryReads, len(ordered))
	if err != nil {
		if errors.Is(err, ownership.ErrStaleFence) {
			runtime.clearControlAuthority(authority)
		}
		return err
	}
	round.done(fleet.LeaderRoundStageReconcileRecords)
	runtime.dependencies.Costs.Settle(records)
	// The round's census of the content scope on the records it settled,
	// for the page: the same read, counted once, so how far the contract
	// has reached the records is not a question for a script in a Pod.
	runtime.recordAssignmentScope(at, scopes, records)
	owners := make(map[execution.QueryGroupIdentity]string, len(ordered))
	for queryGroup, record := range records {
		owners[queryGroup] = record.DesiredWorkerID
	}
	// Placement first, correction second, both under this round's ready
	// set: rendezvous only decides where a Query Group with no eligible
	// holder goes, and the holder it picks is sticky, so a replica that
	// comes back after a crash or a rollout owns nothing until this moves
	// its share to it. The index is written from the owners after the moves,
	// so a worker reads the round's final answer.
	// Feasibility before balance (decision-020 section 5.7): a Worker whose
	// Query Groups' retained-byte peaks sum past its pool's share gives its
	// largest one to the Worker with the most headroom, whatever the
	// counts say; the count correction then plans over the owners after
	// those moves and under the same readings, so it neither undoes them
	// nor fills a destination past its share.
	stable, remaining := runtime.observeReadySet(authority, workers, at)
	// The split contract's gate (decision-020 section 4.7.7), decided on
	// the same ready set: no split is published this round unless every
	// ready worker declares it, and the replicas that do not are named on
	// the round's facts. Nothing asks for a split yet; the gate and its
	// reading exist so a roll can be watched going 0 -> n -> 0 before one
	// does.
	shardGate := ownership.ShardSplitAdmission(workers)
	// The realtime input gate on the same ready set, for the page (016 B7).
	realtimeGate := ownership.RealtimeInputAdmission(workers)
	// The salt pieces gate on the same ready set, for the page (016 section 4):
	// turning salt on for a table waits until it is open.
	saltGate := ownership.SaltPiecesAdmission(workers)
	// The segment skip word, restated on the records the round settled
	// before any move: a move leaves the word as it is.
	// A record the round restates after reading it - its segment skip word -
	// is published without the record's own fields (015 R1). A move needs no
	// mark: it changes the owner the view names, which is what tells it, and
	// no round moves a Query Group away and back
	// (scheduler.TestNoRoundMovesAQueryGroupAwayAndBack).
	rewritten := make(map[execution.QueryGroupIdentity]bool)
	skip, err := runtime.reconcileSegmentSkip(ctx, authority, workers, records, rewritten, at)
	if err != nil {
		if errors.Is(err, ownership.ErrStaleFence) {
			runtime.clearControlAuthority(authority)
		}
		return err
	}
	round.done(fleet.LeaderRoundStageSegmentSkip)
	readings := runtime.dependencies.Costs.Readings(owners, workers)
	bytePlan := runtime.reconciler.PlanByteMoves(owners, workers, readings, at)
	byteMoves := make([]scheduler.RebalanceMove, 0, len(bytePlan.Moves))
	for _, move := range bytePlan.Moves {
		byteMoves = append(byteMoves, scheduler.RebalanceMove{QueryGroup: move.QueryGroup, From: move.From, To: move.To})
	}
	byteOutcome, err := runtime.publishMoves(ctx, authority, byteMoves, records, stable, remaining, at)
	for _, move := range byteOutcome.applied {
		owners[move.QueryGroup] = move.To
	}
	if err != nil {
		runtime.observeRebalance(ctx, scheduler.RebalancePlan{Owned: map[string]int{}}, rebalanceOutcome{}, bytePlan, byteOutcome, shardGate, realtimeGate, saltGate, skip, settlement, at)
		return err
	}
	round.done(fleet.LeaderRoundStageByteMoves)
	// One handover batch a round: what the round's own re-placements of
	// live, ineligible holders spent of it is not the count correction's
	// to spend again (design 02 §6.2).
	within := max(scheduler.HandoverBatch(len(ordered))-settlement.Replaced, 0)
	// Under occupancy the byte moves just published land on and leave
	// their Workers before the count correction judges them.
	plan := runtime.reconciler.PlanRebalanceWithin(owners, workers, readings.Moved(byteOutcome.applied), at, within)
	outcome, err := runtime.publishMoves(ctx, authority, plan.Moves, records, stable, remaining, at)
	for _, move := range outcome.applied {
		owners[move.QueryGroup] = move.To
	}
	runtime.observeRebalance(ctx, plan, outcome, bytePlan, byteOutcome, shardGate, realtimeGate, saltGate, skip, settlement, at)
	if err != nil {
		return err
	}
	round.done(fleet.LeaderRoundStageRebalanceMoves)
	// The ledger keeps what the round's final owners agree with; a Query
	// Group that moved has no reading until its new holder reports it.
	runtime.dependencies.Costs.Retain(owners)
	// The source round takes each realtime group's reading from the owner
	// settled here (016 B9 section 11, 3c).
	runtime.dependencies.ReadyWorkers.recordOwners(owners)
	runtime.publishAssignmentIndex(ctx, authority, owners, workers, at)
	round.done(fleet.LeaderRoundStageAssignmentIndex)
	runtime.sweepRetiredAssignments(ctx, authority, ordered)
	round.done(fleet.LeaderRoundStageAssignmentSweep)
	runtime.publishViewRewritten(ctx, authority, records, owners, rewritten, workers, true)
	round.done(fleet.LeaderRoundStageViewPublish)
	return nil
}

// leaderRoundTimer times one leader round stage by stage, on the monotonic
// clock: at is the round's own time, for the facts, and never a duration.
type leaderRoundTimer struct {
	at      time.Time
	started time.Time
	last    time.Time
	stages  []fleet.LeaderRoundStage
}

func newLeaderRoundTimer(at time.Time) *leaderRoundTimer {
	now := time.Now()
	return &leaderRoundTimer{at: at, started: now, last: now, stages: make([]fleet.LeaderRoundStage, 0, len(fleet.LeaderRoundStages))}
}

// done closes the stage that has just finished.
func (timer *leaderRoundTimer) done(stage string) {
	now := time.Now()
	timer.stages = append(timer.stages, fleet.LeaderRoundStage{Stage: stage, Seconds: now.Sub(timer.last).Seconds()})
	timer.last = now
}

// finish is the round as it ended: a failed round names the stage after
// the last one it finished, the one it failed in.
func (timer *leaderRoundTimer) finish(err error) fleet.LeaderRoundFacts {
	facts := fleet.LeaderRoundFacts{At: timer.at, Result: fleet.LeaderRoundCompleted,
		TotalSeconds: time.Since(timer.started).Seconds(), Stages: timer.stages}
	if err != nil {
		facts.Result = fleet.LeaderRoundFailed
		if len(timer.stages) < len(fleet.LeaderRoundStages) {
			facts.FailedStage = fleet.LeaderRoundStages[len(timer.stages)]
		}
	}
	return facts
}

// recordLeaderRound keeps the round for the fleet snapshot and adds it to
// the process's totals.
func (runtime *productionPhaseTwoOwnership) recordLeaderRound(facts fleet.LeaderRoundFacts) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.leaderRounds == nil {
		runtime.leaderRounds = map[string]uint64{}
		runtime.leaderRoundSeconds = map[string]float64{}
	}
	runtime.lastLeaderRound = &facts
	runtime.leaderRounds[facts.Result]++
	for _, stage := range facts.Stages {
		runtime.leaderRoundSeconds[stage.Stage] += stage.Seconds
	}
	runtime.leaderRoundSeconds[metric.LeaderRoundStageTotal] += facts.TotalSeconds
}

// LastLeaderRound is the latest reconcile round this process led, stage by
// stage, for the fleet snapshot; nil until one.
func (runtime *productionPhaseTwoOwnership) LastLeaderRound() *fleet.LeaderRoundFacts {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.lastLeaderRound == nil {
		return nil
	}
	facts := *runtime.lastLeaderRound
	facts.Stages = append([]fleet.LeaderRoundStage(nil), facts.Stages...)
	return &facts
}

// LeaderRoundStats is the rounds this process has led, for the collector.
func (runtime *productionPhaseTwoOwnership) LeaderRoundStats() metric.LeaderRoundStats {
	if runtime == nil {
		return metric.LeaderRoundStats{}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.leaderRounds == nil {
		return metric.LeaderRoundStats{}
	}
	stats := metric.LeaderRoundStats{Leading: true, Rounds: map[string]uint64{}, Seconds: map[string]float64{}}
	for result, count := range runtime.leaderRounds {
		stats.Rounds[result] = count
	}
	for stage, seconds := range runtime.leaderRoundSeconds {
		stats.Seconds[stage] = seconds
	}
	return stats
}

// sweepRetiredAssignments reclaims the Assignment records of Query Groups
// this round no longer runs, when something could have been left behind or
// still be waiting: the first round of a term, a Query Group of the last
// round's set missing from this one, or a sweep owed because the last one
// found records a lease still held. Records carry no expiry, so without
// this a retired Query Group's record and ownership hash stayed for good.
// Advisory to the round: a failed sweep is reported and the round stands.
func (runtime *productionPhaseTwoOwnership) sweepRetiredAssignments(
	ctx context.Context,
	authority ownership.PublicationAuthority,
	queryGroups []execution.QueryGroupIdentity,
) {
	keep := make(map[execution.QueryGroupIdentity]struct{}, len(queryGroups))
	for _, queryGroup := range queryGroups {
		keep[queryGroup] = struct{}{}
	}
	runtime.mu.Lock()
	// Why this round sweeps, in the order the counter names them: a term's
	// first round, a Query Group gone since the last round, or a sweep owed
	// (one that failed, or records a live lease held). Only the last of
	// these with nothing else due is a recheck of the held records by name.
	trigger := ""
	switch {
	case runtime.sweptEpoch != authority.Fence.OwnerEpoch || runtime.lastSet == nil:
		trigger = observability.AssignmentSweepTriggerTerm
	default:
		for queryGroup := range runtime.lastSet {
			if _, still := keep[queryGroup]; !still {
				trigger = observability.AssignmentSweepTriggerRetired
				break
			}
		}
		if trigger == "" && (runtime.sweepOwed || len(runtime.sweepHeld) > 0) {
			trigger = observability.AssignmentSweepTriggerOwed
		}
	}
	recheck := trigger == observability.AssignmentSweepTriggerOwed && !runtime.sweepOwed
	held := runtime.sweepHeld
	// Remembered every round, swept or not, so the next round measures
	// what left against what this round ran.
	runtime.sweptEpoch, runtime.lastSet = authority.Fence.OwnerEpoch, keep
	runtime.mu.Unlock()
	if trigger == "" {
		return
	}
	var (
		sweep ownership.AssignmentSweep
		err   error
	)
	if recheck {
		sweep, err = runtime.dependencies.Store.RecheckAssignments(ctx, authority, keep, held)
	} else {
		sweep, err = runtime.dependencies.Store.SweepAssignments(ctx, authority, keep)
	}
	// Whatever the sweep removed is out of the population; one that comes
	// back is read as it enters.
	runtime.records.retain(keep)
	facts := &observability.AssignmentSweepFacts{Scanned: sweep.Scanned, Retired: sweep.Retired,
		Reclaimed: sweep.Reclaimed, HeldByLease: sweep.HeldByLease, Changed: sweep.Changed,
		Trigger: trigger, ScanPages: sweep.ScanPages}
	// The same numbers for the fleet snapshot, success or failure: a sweep
	// that ran and reclaimed six records on a live deployment was known
	// only to the Pod's own memory.
	sweptAt := time.Now()
	if runtime.dependencies.Now != nil {
		sweptAt = runtime.dependencies.Now()
	}
	published := &fleet.AssignmentSweepFacts{At: sweptAt, Result: string(observability.ResultSuccess),
		Scanned: sweep.Scanned, Retired: sweep.Retired, Reclaimed: sweep.Reclaimed, HeldByLease: sweep.HeldByLease,
		Changed: sweep.Changed, DurationSeconds: sweep.Duration.Seconds()}
	if err != nil {
		if errors.Is(err, ownership.ErrStaleFence) {
			runtime.clearControlAuthority(authority)
		}
		reason := ownershipObservationReason(err)
		published.Result, published.Reason = string(observability.ResultFailed), string(reason)
		runtime.mu.Lock()
		// A sweep that failed reclaimed nothing; the next round owes it.
		runtime.sweepOwed = true
		runtime.lastAssignmentSweep = published
		runtime.mu.Unlock()
		if calledOff(ctx) {
			return
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageAssignmentSwept,
			Result: observability.ResultFailed, Operation: observability.OperationWrite, Duration: sweep.Duration, DurationKnown: true,
			ReasonCode: reason, Err: err, AssignmentSweep: facts,
		})
		return
	}
	runtime.mu.Lock()
	// Records a lease still held are not reclaimed until it lapses, and no
	// set change will ask for the sweep that does it: the next round
	// rechecks them by name.
	runtime.sweepOwed, runtime.sweepHeld = false, sweep.Held
	runtime.lastAssignmentSweep = published
	runtime.mu.Unlock()
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageAssignmentSwept,
		Result: observability.ResultSuccess, Operation: observability.OperationWrite, Duration: sweep.Duration, DurationKnown: true,
		AssignmentSweep: facts,
	})
}

// rebalanceOutcome is what one round did with the plan it computed.
type rebalanceOutcome struct {
	applied []scheduler.RebalanceMove
	// fromSessionHolders is how many of the applied moves took a Query Group
	// from a holder holding it under a worker session (A2), the rest from
	// one renewing its own lease or from none.
	fromSessionHolders int
	conflicts          int
	paused             bool
	pausedFor          time.Duration
}

// publishMoves publishes one round's moves - the byte-constraint moves and
// the count rebalance's alike - as Assignment decisions under this round's
// authority, unless the ready set changed within the stabilisation window,
// in which case the round only reports them.
//
// Each move names the record revision the reconcile just read, so a record
// another writer moved in between is refused by the store and skipped, not
// overwritten; the next round plans over what is actually there. A stale
// fence ends the round, as it ends the reconcile. The old holder is not
// asked: its next renewal is refused with NOT_DESIRED and its in-flight
// commit by the fence, and the new holder resumes the Query Group from its
// Progress, which is the same handover a rendezvous re-placement makes.
// Every move is written as REBALANCE: the byte-constraint word is accepted
// by readers first (ownership.PlacementByteConstraint) and written once
// every reader accepts it.
func (runtime *productionPhaseTwoOwnership) publishMoves(
	ctx context.Context,
	authority ownership.PublicationAuthority,
	moves []scheduler.RebalanceMove,
	records map[execution.QueryGroupIdentity]ownership.AssignmentRecord,
	stable bool,
	remaining time.Duration,
	at time.Time,
) (rebalanceOutcome, error) {
	outcome := rebalanceOutcome{}
	if len(moves) == 0 {
		return outcome, nil
	}
	if !stable {
		outcome.paused, outcome.pausedFor = true, remaining
		return outcome, nil
	}
	for _, move := range moves {
		record, known := records[move.QueryGroup]
		if !known || record.DesiredWorkerID != move.From {
			// The plan was computed from these records; a move over a Query
			// Group they do not hold as the planner saw it is a defect in the
			// planner, and skipping it is the safe reading.
			outcome.conflicts++
			continue
		}
		decision := ownership.AssignmentDecision{
			QueryGroup: move.QueryGroup, DesiredWorkerID: move.To, HolderWorkerID: move.From, ExpectedRecordRevision: record.RecordRevision,
			PlacementReason: ownership.PlacementRebalance, DecidedAt: at,
		}
		_, holder, err := runtime.records.PublishAssignmentReporting(ctx, authority, decision)
		switch {
		case errors.Is(err, ownership.ErrAssignmentConflict):
			outcome.conflicts++
			continue
		case errors.Is(err, ownership.ErrStaleFence):
			runtime.clearControlAuthority(authority)
			return outcome, err
		case err != nil:
			return outcome, err
		}
		outcome.applied = append(outcome.applied, move)
		if holder == ownership.HolderUnderSession {
			outcome.fromSessionHolders++
		}
	}
	return outcome, nil
}

// observeReadySet remembers the ready set this round reconciled against and
// reports whether it has been unchanged for the stabilisation window, and
// if not, for how much longer the writer waits. The memory belongs to the
// fence epoch: a new Leader starts from this round.
func (runtime *productionPhaseTwoOwnership) observeReadySet(
	authority ownership.PublicationAuthority,
	workers []ownership.WorkerRegistration,
	at time.Time,
) (bool, time.Duration) {
	ready := make(map[string]struct{}, len(workers))
	for _, worker := range workers {
		if worker.Validate() != nil || worker.AssignmentReadiness != ownership.WorkerReady || !worker.ExpiresAt.After(at) {
			continue
		}
		ready[worker.WorkerID] = struct{}{}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	changed := runtime.readySet == nil || runtime.readyEpoch != authority.Fence.OwnerEpoch || len(ready) != len(runtime.readySet)
	if !changed {
		for workerID := range ready {
			if _, known := runtime.readySet[workerID]; !known {
				changed = true
				break
			}
		}
	}
	if changed {
		runtime.readyEpoch, runtime.readySet, runtime.readyChangedAt = authority.Fence.OwnerEpoch, ready, at
	}
	elapsed := at.Sub(runtime.readyChangedAt)
	if window := runtime.rebalanceStabilisation(); elapsed < window {
		return false, window - elapsed
	}
	return true, 0
}

// observeRebalance reports one rebalance round: the plan, moves named one by
// one so the plan can be checked against the Assignments by hand, and what
// the round did with it -- published, paused for the ready set to settle,
// or refused by the store for some of them.
// observeControlReads reports what this round spent on the two control-plane
// reads, whether or not the round went on to succeed.
//
// It is called before the error is handled on purpose. A round that failed
// still spent its round trips, and the reading that matters most -- a round
// that took far longer than the others -- is most likely to be one that then
// failed. Reporting only on success would leave those out of the very
// distribution somebody is looking at them in.
func (runtime *productionPhaseTwoOwnership) observeControlReads(
	ctx context.Context,
	settlement scheduler.RoundSettlement,
	registry ownership.ControlReadStats,
	queryGroups int,
) {
	assignments := settlement.Stats
	reads, mismatches, sample := runtime.records.takeRoundFacts()
	facts := &observability.ControlReadFacts{
		QueryGroups:            queryGroups,
		AssignmentKeys:         assignments.Keys,
		AssignmentRoundTrips:   assignments.RoundTrips,
		AssignmentMilliseconds: float64(assignments.Duration.Nanoseconds()) / float64(time.Millisecond),
		RegistryKeys:           registry.Keys,
		RegistryRoundTrips:     registry.RoundTrips,
		RegistryMilliseconds:   float64(registry.Duration.Nanoseconds()) / float64(time.Millisecond),
		RecordReads:            reads, RecordMismatches: mismatches, RecordMismatchSample: sample,
		RecordConflicts: settlement.Conflicts, RecordConflictsAgain: settlement.ConflictsAgain,
	}
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageControlReadsSpent,
		Result: observability.ResultSuccess, Operation: observability.OperationLoad, ControlReads: facts,
	})
}

func (runtime *productionPhaseTwoOwnership) observeRebalance(
	ctx context.Context,
	plan scheduler.RebalancePlan,
	outcome rebalanceOutcome,
	bytePlan scheduler.BytePlan,
	byteOutcome rebalanceOutcome,
	shardGate ownership.ShardSplitGate,
	realtimeGate ownership.CapabilityGate,
	saltGate ownership.CapabilityGate,
	skip observability.SegmentSkipFacts,
	settlement scheduler.RoundSettlement,
	at time.Time,
) {
	facts := &observability.RebalanceFacts{
		ReadyWorkers: plan.ReadyWorkers, Assigned: plan.Assigned, Target: plan.Target,
		MostOwned: plan.MostOwned, LeastOwned: plan.LeastOwned, Batch: plan.Batch, PlannedMoves: len(plan.Moves),
		PublishedMoves: len(outcome.applied), PublishedFromSessionHolders: outcome.fromSessionHolders, Conflicts: outcome.conflicts,
		Paused: outcome.paused, PausedForSeconds: outcome.pausedFor.Seconds(),
		Replaced: settlement.Replaced, Deferred: settlement.Deferred, Unplaceable: settlement.Unplaceable,
		Placed: settlement.Placed, PlacedFromSessionHolders: settlement.PlacedFromSessionHolders,
		ReplacedFromSessionHolders: settlement.ReplacedFromSessionHolders, Unfit: settlement.Unfit,
		DeclinedEverywhere: settlement.DeclinedEverywhere, DeclinedEverywhereSample: declinedEverywhereSamples(settlement),
		CapabilityHeld: settlement.CapabilityHeld, CapabilityHeldSample: capabilityHeldSamples(settlement),
		Refused:    plan.Refused,
		Bytes:      byteConstraintFacts(bytePlan, byteOutcome),
		ShardAware: &observability.ShardAwareFacts{Ready: shardGate.Ready, Unaware: shardGate.Unaware},
	}
	// The word's facts only when they say something: asked for, a round
	// that took words back or failed to, or a gate that moved - the ask
	// going away among them. Without the ask every worker is one that does
	// not declare it, which is not news.
	if skip.Asked || skip.Withdrawn > 0 || skip.Failed > 0 || skip.Changed {
		facts.SegmentSkip = &skip
	}
	facts.RefusedChanged = runtime.refusedChanged(plan.Refused)
	workerIDs := make([]string, 0, len(plan.Owned))
	for workerID := range plan.Owned {
		workerIDs = append(workerIDs, workerID)
	}
	sort.Strings(workerIDs)
	for _, workerID := range workerIDs {
		facts.Owned = append(facts.Owned, observability.RebalanceOwnedSample{WorkerID: workerID, Owned: plan.Owned[workerID]})
	}
	for _, move := range plan.Moves {
		facts.Moves = append(facts.Moves, observability.RebalanceMoveSample{QueryGroup: string(move.QueryGroup), From: move.From, To: move.To})
	}
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageRebalancePlanned,
		Result: observability.ResultSuccess, Operation: observability.OperationLoad, Rebalance: facts,
	})
	// The same round for the fleet snapshot. Shadow is false here because
	// this is the round that publishes the moves; what it did with them is
	// beside the plan, so the page can say "moving" or "waiting for the
	// ready set to settle" rather than "would move".
	published := &fleet.RebalanceFacts{
		PlannedAt: at, ReadyWorkers: plan.ReadyWorkers, Assigned: plan.Assigned, Target: plan.Target,
		MostOwned: plan.MostOwned, LeastOwned: plan.LeastOwned, Batch: plan.Batch, PlannedMoves: len(plan.Moves),
		StopSpreadPercent: scheduler.RebalanceStopSpreadPercent,
		PublishedMoves:    len(outcome.applied), Conflicts: outcome.conflicts,
		Paused: outcome.paused, PausedForSeconds: outcome.pausedFor.Seconds(),
		Replaced: settlement.Replaced, Deferred: settlement.Deferred, Unplaceable: settlement.Unplaceable,
		DeclinedEverywhere: settlement.DeclinedEverywhere, DeclinedEverywhereSample: declinedEverywhereSamples(settlement),
		CapabilityHeld: settlement.CapabilityHeld, CapabilityHeldSample: capabilityHeldSamples(settlement),
		Refused: plan.Refused,
	}
	if len(plan.Moves) > 0 {
		// The pair the round chose, from the round's own first move rather
		// than a second walk over the counts with its own tie rule.
		published.MostOwnedBy, published.LeastOwnedBy = plan.Moves[0].From, plan.Moves[0].To
	}
	published.Bytes = fleetByteConstraintFacts(bytePlan, byteOutcome)
	published.ShardAware = &fleet.ShardAwareFacts{Ready: shardGate.Ready, Unaware: shardGate.Unaware}
	published.RealtimeInput = &fleet.RealtimeInputFacts{Admitted: realtimeGate.Admitted, Ready: realtimeGate.Ready,
		Unaware: append([]string(nil), realtimeGate.Unaware...), DecodeFailing: runtime.dependencies.ReadyWorkers.decodeFailingFacts()}
	published.SaltPieces = &fleet.SaltPiecesFacts{Admitted: saltGate.Admitted, Ready: saltGate.Ready,
		Unaware: append([]string(nil), saltGate.Unaware...)}
	published.SegmentSkip = facts.SegmentSkip
	runtime.mu.Lock()
	runtime.lastRebalance = published
	runtime.mu.Unlock()
}

// refusedChanged records the reasons this round refused candidates for and
// says whether they differ from the previous round's.
func (runtime *productionPhaseTwoOwnership) refusedChanged(refused map[string]int) bool {
	reasons := refusedReasons(refused)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	changed := reasons != runtime.lastRefused
	runtime.lastRefused = reasons
	return changed
}

// refusedReasons is the reasons a round refused candidates for, sorted and
// joined: what RefusedChanged compares round to round. The counts are left
// out on purpose - they move with every round's moves - so a refusal that
// goes on for the same reason is one line when it starts and one when it
// ends.
func refusedReasons(refused map[string]int) string {
	reasons := make([]string, 0, len(refused))
	for reason, count := range refused {
		if count > 0 {
			reasons = append(reasons, reason)
		}
	}
	sort.Strings(reasons)
	return strings.Join(reasons, ",")
}

// byteConstraintFacts is one round's byte-constraint planning for the log
// line: what was judged, what was not, who was over, what moved.
func byteConstraintFacts(plan scheduler.BytePlan, outcome rebalanceOutcome) *observability.ByteConstraintFacts {
	facts := &observability.ByteConstraintFacts{
		SharePercent: scheduler.ByteConstraintPercent, Judged: plan.Judged, PoolUnknown: plan.PoolUnknown, Unread: plan.Unread, Unsettled: plan.Unsettled, UnreadEstimate: plan.UnreadEstimate,
		Overloaded: plan.Overloaded, Unplaceable: plan.Unplaceable, PlannedMoves: len(plan.Moves),
		PublishedMoves: len(outcome.applied), Conflicts: outcome.conflicts, Paused: outcome.paused,
		PublishedFromSessionHolders: outcome.fromSessionHolders, MostLoadedShare: plan.MostLoadedShare,
		Judgement: plan.Judgement, NotReporting: plan.NotReporting, AllOver: plan.AllOver, Held: plan.Held, OverShare: len(plan.OverShare),
		CutUnread: plan.CutUnread,
	}
	for _, queryGroup := range plan.CutUnreadSample {
		facts.CutUnreadSample = append(facts.CutUnreadSample, string(queryGroup))
	}
	for _, move := range plan.Moves {
		facts.Moves = append(facts.Moves, observability.ByteMoveSample{QueryGroup: string(move.QueryGroup), From: move.From, To: move.To, Bytes: move.Bytes})
	}
	return facts
}

// fleetByteConstraintFacts is the same round for the fleet snapshot.
func fleetByteConstraintFacts(plan scheduler.BytePlan, outcome rebalanceOutcome) *fleet.ByteConstraintFacts {
	facts := &fleet.ByteConstraintFacts{
		SharePercent: scheduler.ByteConstraintPercent, Judged: plan.Judged, PoolUnknown: plan.PoolUnknown, Unread: plan.Unread, Unsettled: plan.Unsettled, UnreadEstimate: plan.UnreadEstimate,
		Overloaded: plan.Overloaded, Unplaceable: plan.Unplaceable, PlannedMoves: len(plan.Moves),
		PublishedMoves: len(outcome.applied), Conflicts: outcome.conflicts, Paused: outcome.paused,
		Judgement: plan.Judgement, NotReporting: plan.NotReporting, AllOver: plan.AllOver, Held: plan.Held,
		TermAgeSeconds: int64(plan.TermAge / time.Second), CutUnread: plan.CutUnread,
	}
	for _, queryGroup := range plan.OverShare {
		facts.OverShare = append(facts.OverShare, string(queryGroup))
	}
	for _, queryGroup := range plan.CutUnreadSample {
		facts.CutUnreadSample = append(facts.CutUnreadSample, string(queryGroup))
	}
	workerIDs := make([]string, 0, len(plan.Sum))
	for workerID := range plan.Sum {
		workerIDs = append(workerIDs, workerID)
	}
	sort.Strings(workerIDs)
	for _, workerID := range workerIDs {
		// Under the sum of peaks Sum is the sum; under occupancy it is the
		// occupancy, and the sum is kept beside it for the comparison.
		sample := fleet.ByteSumSample{WorkerID: workerID, PeakSumBytes: plan.Sum[workerID], Unread: plan.UnreadBy[workerID]}
		if part, judged := plan.Parts[workerID]; judged && plan.Judgement == scheduler.ByteJudgementOccupancy {
			sample.PeakSumBytes = plan.PeakSum[workerID]
			sample.Occupancy = &fleet.ByteOccupancy{Bytes: plan.Sum[workerID], HighBytes: part.HighBytes, WindowSeconds: part.WindowSeconds,
				LongPeriodBytes: part.LongPeriodBytes, ArrivingBytes: part.ArrivingBytes, Arriving: part.Arriving, Waiting: part.Waiting,
				LeavingBytes: part.LeavingBytes, Leaving: part.Leaving}
			for _, queryGroup := range part.WaitingSample {
				sample.Occupancy.WaitingSample = append(sample.Occupancy.WaitingSample, string(queryGroup))
			}
		}
		for _, queryGroup := range plan.UnreadSample[workerID] {
			sample.UnreadSample = append(sample.UnreadSample, string(queryGroup))
		}
		facts.Sums = append(facts.Sums, sample)
	}
	if peaks := plan.ReadPeaks; peaks.Count > 0 {
		facts.ReadPeaks = &fleet.BytePeakDistribution{Count: peaks.Count, P50: peaks.P50, P90: peaks.P90, P99: peaks.P99, Max: peaks.Max}
	}
	for _, move := range plan.Moves {
		facts.Moves = append(facts.Moves, fleet.ByteMoveSample{QueryGroup: string(move.QueryGroup), From: move.From, To: move.To, Bytes: move.Bytes})
	}
	return facts
}

// LastRebalance is the plan the latest round on this process computed, for
// the fleet snapshot; nil on a process that has never been the Leader.
func (runtime *productionPhaseTwoOwnership) LastRebalance() *fleet.RebalanceFacts {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.lastRebalance == nil {
		return nil
	}
	facts := *runtime.lastRebalance
	return &facts
}

// recordAssignmentScope keeps the round's content-scope census for the
// fleet snapshot, with the policy spelled in the fleet's words.
func (runtime *productionPhaseTwoOwnership) recordAssignmentScope(
	at time.Time,
	scopes scheduler.ContentScopes,
	records map[execution.QueryGroupIdentity]ownership.AssignmentRecord,
) {
	facts := fleet.AssignmentScopeOf(at, assignmentScopePolicyWord(scopes.Policy), scopes.Digests, records)
	runtime.mu.Lock()
	runtime.lastAssignmentScope = facts
	runtime.mu.Unlock()
}

// assignmentScopePolicyWord is the fleet's word for the round's policy.
// Every policy has one; a new policy without a word here is the untouched
// word, which is the one that reads as "the round changed nothing".
func assignmentScopePolicyWord(policy scheduler.ContentScopePolicy) string {
	switch policy {
	case scheduler.ContentScopesDeclared:
		return fleet.AssignmentScopePolicyDeclared
	case scheduler.ContentScopesWithdrawn:
		return fleet.AssignmentScopePolicyWithdrawn
	default:
		return fleet.AssignmentScopePolicyUntouched
	}
}

// LastAssignmentScope is the latest round's content-scope census on this
// process, for the fleet snapshot; nil on a process that has never been the
// Leader.
func (runtime *productionPhaseTwoOwnership) LastAssignmentScope() *fleet.AssignmentScopeFacts {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.lastAssignmentScope == nil {
		return nil
	}
	facts := *runtime.lastAssignmentScope
	return &facts
}

// LastAssignmentSweep is the latest sweep of retired Assignment records on
// this process, success or failure, for the fleet snapshot; nil until one
// has run.
func (runtime *productionPhaseTwoOwnership) LastAssignmentSweep() *fleet.AssignmentSweepFacts {
	if runtime == nil {
		return nil
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.lastAssignmentSweep == nil {
		return nil
	}
	facts := *runtime.lastAssignmentSweep
	return &facts
}

// publishAssignmentIndex writes the per-worker Assignment index for the
// round just reconciled: every ready worker gets the Query Groups whose
// desired owner it is, rewritten only when the set's digest changed since
// this Leader last wrote it. Digests are forgotten when the fence epoch
// changes, so a new Leader rewrites everything once. Sets the store reports
// missing are rewritten in one follow-up round. A failed write is reported
// and does not fail the reconcile: the index is an accelerator, readers
// fall back to the records.
func (runtime *productionPhaseTwoOwnership) publishAssignmentIndex(
	ctx context.Context,
	authority ownership.PublicationAuthority,
	owners map[execution.QueryGroupIdentity]string,
	workers []ownership.WorkerRegistration,
	at time.Time,
) {
	byWorker := make(map[string][]execution.QueryGroupIdentity, len(workers))
	for _, worker := range workers {
		if _, seen := byWorker[worker.WorkerID]; !seen {
			byWorker[worker.WorkerID] = nil
		}
	}
	for queryGroup, owner := range owners {
		if _, ready := byWorker[owner]; ready {
			byWorker[owner] = append(byWorker[owner], queryGroup)
		}
	}
	workerIDs := make([]string, 0, len(byWorker))
	for workerID := range byWorker {
		workerIDs = append(workerIDs, workerID)
	}
	sort.Strings(workerIDs)
	digests := make(map[string][sha256.Size]byte, len(workerIDs))
	writes := make([]ownership.AssignedSetWrite, 0, len(workerIDs))
	runtime.mu.Lock()
	if runtime.indexDigests == nil || runtime.indexEpoch != authority.Fence.OwnerEpoch {
		runtime.indexEpoch = authority.Fence.OwnerEpoch
		runtime.indexDigests = map[string][sha256.Size]byte{}
	}
	for _, workerID := range workerIDs {
		// Ordered before it is written: the digest sorts for itself, but the
		// set is persisted as given, and a set gathered from a map is in a
		// different order on every round.
		set := byWorker[workerID]
		sort.Slice(set, func(left, right int) bool { return set[left] < set[right] })
		digest := ownership.AssignedSetDigest(set)
		digests[workerID] = digest
		previous, known := runtime.indexDigests[workerID]
		writes = append(writes, ownership.AssignedSetWrite{
			WorkerID: workerID, QueryGroups: byWorker[workerID], Rewrite: !known || previous != digest,
		})
	}
	runtime.mu.Unlock()
	facts := &observability.AssignmentIndexFacts{ControlEpoch: authority.Fence.OwnerEpoch, Workers: len(writes)}
	publication, err := runtime.dependencies.Store.PublishAssignmentIndex(ctx, authority, at, writes)
	if err == nil && len(publication.Missing) > 0 {
		missing := make(map[string]struct{}, len(publication.Missing))
		for _, workerID := range publication.Missing {
			missing[workerID] = struct{}{}
		}
		for index := range writes {
			if _, absent := missing[writes[index].WorkerID]; absent {
				writes[index].Rewrite = true
			}
		}
		facts.Missing = len(publication.Missing)
		publication, err = runtime.dependencies.Store.PublishAssignmentIndex(ctx, authority, at, writes)
	}
	for _, write := range writes {
		if write.Rewrite {
			facts.Rewritten++
		}
	}
	if err != nil {
		if errors.Is(err, ownership.ErrStaleFence) {
			runtime.clearControlAuthority(authority)
		}
		if calledOff(ctx) {
			return
		}
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageAssignmentIndexWritten,
			Result: observability.ResultFailed, Operation: observability.OperationWrite, Err: err, AssignmentIndex: facts,
			ReasonCode: ownershipObservationReason(err),
		})
		return
	}
	runtime.mu.Lock()
	if runtime.indexEpoch == authority.Fence.OwnerEpoch {
		for workerID := range runtime.indexDigests {
			if _, present := digests[workerID]; !present {
				delete(runtime.indexDigests, workerID)
			}
		}
		for workerID, digest := range digests {
			runtime.indexDigests[workerID] = digest
		}
	}
	runtime.mu.Unlock()
	facts.Round = publication.Round
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageAssignmentIndexWritten,
		Result: observability.ResultSuccess, Operation: observability.OperationWrite, AssignmentIndex: facts,
	})
}

// assignmentIndexReader is a worker's memory of the Assignment index: the
// last round it saw and for how many consecutive rounds that number stayed
// put, its own candidate set with the round it was read at, and the set of
// Query Groups it holds as confirmed against the records. It exists so an
// unchanged round costs one small read and none of the population.
type assignmentIndexReader struct {
	mu          sync.Mutex
	lastRound   uint64
	staleRounds int
	haveSet     bool
	setRound    uint64
	candidates  map[execution.QueryGroupIdentity]struct{}
	owned       map[execution.QueryGroupIdentity]struct{}
}

// readAssignmentIndex reads the index once and this worker's set only when
// the index says the set changed, reporting the read in facts. It returns
// whether the candidate set is usable this round; when it is not, the
// result in facts says why, and the error, if any, is the store failure
// behind an invalid read.
func (runtime *productionPhaseTwoOwnership) readAssignmentIndex(
	ctx context.Context,
	reader *assignmentIndexReader,
	facts *observability.AssignmentIndexFacts,
) (bool, error) {
	index, err := runtime.dependencies.Store.ReadAssignmentIndex(ctx)
	switch {
	case errors.Is(err, ownership.ErrAssignmentIndexAbsent):
		facts.Result, facts.StaleRounds = observability.AssignmentIndexMissing, reader.staleRounds
		return false, nil
	case err != nil:
		facts.Result, facts.StaleRounds = observability.AssignmentIndexInvalid, reader.staleRounds
		return false, err
	}
	facts.Round, facts.ControlEpoch = index.Round, index.ControlEpoch
	if index.Round == reader.lastRound {
		reader.staleRounds++
		facts.Result = observability.AssignmentIndexStale
	} else {
		reader.lastRound, reader.staleRounds = index.Round, 0
		facts.Result = observability.AssignmentIndexFresh
	}
	facts.StaleRounds = reader.staleRounds
	setRound, named := index.SetRounds[runtime.dependencies.WorkerID]
	switch {
	case !named:
		reader.candidates, reader.setRound, reader.haveSet = map[execution.QueryGroupIdentity]struct{}{}, 0, true
	case !reader.haveSet || setRound != reader.setRound:
		facts.SetRead = true
		set, setErr := runtime.dependencies.Store.ReadAssignedSet(ctx, runtime.dependencies.WorkerID)
		switch {
		case errors.Is(setErr, ownership.ErrAssignedSetAbsent):
			reader.haveSet, facts.Result = false, observability.AssignmentIndexMissing
			return false, nil
		case setErr != nil:
			reader.haveSet, facts.Result = false, observability.AssignmentIndexInvalid
			return false, setErr
		case set.Round < setRound:
			reader.haveSet, facts.Result = false, observability.AssignmentIndexInvalid
			return false, nil
		default:
			candidates := make(map[execution.QueryGroupIdentity]struct{}, len(set.QueryGroups))
			for _, queryGroup := range set.QueryGroups {
				candidates[queryGroup] = struct{}{}
			}
			reader.candidates, reader.setRound, reader.haveSet = candidates, set.Round, true
		}
	}
	return true, nil
}

// readAllAssignments is the path from before the index existed: one record
// per Query Group of the population. It stays the fallback for a round
// without a usable index.
func (runtime *productionPhaseTwoOwnership) readAllAssignments(
	ctx context.Context,
	ordered []execution.QueryGroupIdentity,
) ([]execution.QueryGroupIdentity, error) {
	assigned := make([]execution.QueryGroupIdentity, 0, len(ordered))
	for _, queryGroup := range ordered {
		record, err := runtime.dependencies.Store.ReadAssignment(ctx, queryGroup)
		if errors.Is(err, ownership.ErrAssignmentAbsent) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if record.QueryGroup != queryGroup {
			return nil, newPhaseTwoInvariantError("phase-two production Assignment identity mismatch")
		}
		if record.DesiredWorkerID == runtime.dependencies.WorkerID {
			assigned = append(assigned, queryGroup)
		}
	}
	return assigned, nil
}

// AssignedQueryGroups answers which of the given Query Groups this worker
// is the desired owner of. It reads the Assignment index once per round and
// its own set only when the index says the set changed; the index only
// names candidates. A candidate this worker does not yet hold is confirmed
// against its Assignment record before it is returned, and a held Query
// Group the index no longer names is confirmed released against its record
// before it is dropped; a record that disagrees with the index wins. So the
// index decides how many records are read, never what is returned, and an
// unchanged round reads none. Without a usable index every record is read,
// as before the index existed, and the held set is rebuilt from that read.
func (runtime *productionPhaseTwoOwnership) AssignedQueryGroups(
	ctx context.Context,
	queryGroups []execution.QueryGroupIdentity,
) (assigned []execution.QueryGroupIdentity, resultErr error) {
	defer func() {
		// The groups held here whose hold a failed read or a write conflict
		// left unloaded; a new group is read by the round that opens it.
		if resultErr == nil && runtime != nil && runtime.dependencies.ReadHolds != nil {
			holds := runtime.dependencies.ReadHolds
			holds.report("restore_failed", "", holds.restore(ctx, assigned))
		}
	}()
	if runtime == nil {
		return nil, errors.New("phase-two production Assignment reader is not initialized")
	}
	ordered := append([]execution.QueryGroupIdentity(nil), queryGroups...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	for index, queryGroup := range ordered {
		if queryGroup == "" || (index > 0 && ordered[index-1] == queryGroup) {
			return nil, newPhaseTwoInvariantError("phase-two production Assignment read contains an invalid Query Group set")
		}
	}
	reader := &runtime.indexReader
	reader.mu.Lock()
	defer reader.mu.Unlock()
	facts := &observability.AssignmentIndexFacts{}
	usable, readErr := runtime.readAssignmentIndex(ctx, reader, facts)
	var result observability.Result = observability.ResultSuccess
	if readErr != nil {
		result = observability.ResultFailed
	}
	if readErr != nil && calledOff(ctx) {
		return nil, readErr
	}
	if !usable {
		assigned, err := runtime.readAllAssignments(ctx, ordered)
		if err != nil {
			return nil, err
		}
		owned := make(map[execution.QueryGroupIdentity]struct{}, len(assigned))
		for _, queryGroup := range assigned {
			owned[queryGroup] = struct{}{}
		}
		reader.owned = owned
		facts.Assigned, facts.Reads, facts.FullRead = len(assigned), len(ordered), true
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageAssignmentIndexRead,
			Result: result, Operation: observability.OperationLoad, Err: readErr, AssignmentIndex: facts,
		})
		return assigned, nil
	}
	population := make(map[execution.QueryGroupIdentity]struct{}, len(ordered))
	for _, queryGroup := range ordered {
		population[queryGroup] = struct{}{}
	}
	next := make(map[execution.QueryGroupIdentity]struct{}, len(reader.candidates))
	confirm := func(queryGroup execution.QueryGroupIdentity) (bool, error) {
		facts.Reads++
		record, err := runtime.dependencies.Store.ReadAssignment(ctx, queryGroup)
		switch {
		case errors.Is(err, ownership.ErrAssignmentAbsent):
			return false, nil
		case err != nil:
			return false, err
		case record.QueryGroup != queryGroup:
			return false, newPhaseTwoInvariantError("phase-two production Assignment identity mismatch")
		}
		return record.DesiredWorkerID == runtime.dependencies.WorkerID, nil
	}
	for queryGroup := range reader.candidates {
		if _, inPopulation := population[queryGroup]; !inPopulation {
			continue
		}
		facts.Candidates++
		if _, held := reader.owned[queryGroup]; held {
			next[queryGroup] = struct{}{}
			continue
		}
		mine, err := confirm(queryGroup)
		if err != nil {
			return nil, err
		}
		if mine {
			next[queryGroup] = struct{}{}
			facts.Opened++
		} else {
			facts.Rejected++
		}
	}
	for queryGroup := range reader.owned {
		if _, kept := next[queryGroup]; kept {
			continue
		}
		if _, inPopulation := population[queryGroup]; !inPopulation {
			facts.Released++
			continue
		}
		mine, err := confirm(queryGroup)
		if err != nil {
			return nil, err
		}
		if mine {
			next[queryGroup] = struct{}{}
			facts.Retained++
		} else {
			facts.Released++
		}
	}
	reader.owned = next
	assigned = make([]execution.QueryGroupIdentity, 0, len(next))
	for queryGroup := range next {
		assigned = append(assigned, queryGroup)
	}
	sort.Slice(assigned, func(left, right int) bool { return assigned[left] < assigned[right] })
	facts.Assigned = len(assigned)
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageAssignmentIndexRead,
		Result: result, Operation: observability.OperationLoad, AssignmentIndex: facts,
	})
	return assigned, nil
}

func (runtime *productionPhaseTwoOwnership) MaintainControlLeader(
	ctx context.Context,
	interval time.Duration,
	ttl time.Duration,
) error {
	if runtime == nil || interval <= 0 || ttl <= interval {
		return errors.New("phase-two production control leader cadence is invalid")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		runtime.mu.Lock()
		authority := runtime.authority
		runtime.mu.Unlock()
		if authority.Fence.QueryGroup == "" {
			return ownership.ErrStaleFence
		}
		// Every line of this renewal names the lease it is about.
		leaseCtx := observability.ContextWithTraceFields(ctx, leaseTrace(authority.Fence))
		var renewed ownership.PublicationAuthority
		err := renewPhaseTwoWithinInterval(ctx, interval, func(attemptCtx context.Context) error {
			var renewErr error
			renewed, renewErr = runtime.dependencies.Store.RenewControlLeader(
				attemptCtx, authority, runtime.dependencies.Now(), ttl,
			)
			return renewErr
		}, func(err error) {
			observeProductionRenewalFailure(leaseCtx, runtime.dependencies.Observer, observability.StageLeaseRenewed, err)
		}, func() bool {
			return authority.Deadline.After(runtime.dependencies.Now())
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// As the Query Group's lease does: a decision or an invariant error
			// never reached onFailure. A deadline that has passed has: its last
			// attempt was reported there, and reporting it again would count it
			// twice.
			if isPhaseTwoInvariantError(err) || ownership.IsLeaseDecision(err) {
				observeProductionOwnership(leaseCtx, runtime.dependencies.Observer, observability.StageLeaseRenewed, err)
				runtime.clearControlAuthority(authority)
				return err
			}
			if !authority.Deadline.After(runtime.dependencies.Now()) {
				runtime.clearControlAuthority(authority)
				return err
			}
			continue
		}
		observeProductionOwnership(leaseCtx, runtime.dependencies.Observer, observability.StageLeaseRenewed, nil)
		runtime.mu.Lock()
		if runtime.authority.Fence == authority.Fence {
			runtime.authority = renewed
		}
		runtime.mu.Unlock()
	}
}

// ControlFence is the Control Leader lease this process holds now, for a
// write that must land only while it does (ownership.FencedHashUpdate). False
// when it holds none, or its deadline has passed by this process's clock;
// the write's own script judges the lease again on Redis's.
func (runtime *productionPhaseTwoOwnership) ControlFence() (execution.OwnerFence, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.authority.Fence.QueryGroup == "" || !runtime.authority.Deadline.After(runtime.dependencies.Now()) {
		return execution.OwnerFence{}, false
	}
	return runtime.authority.Fence, true
}

func (runtime *productionPhaseTwoOwnership) clearControlAuthority(authority ownership.PublicationAuthority) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.authority.Fence == authority.Fence {
		runtime.authority = ownership.PublicationAuthority{}
		runtime.viewStepDown()
		runtime.records.stepDown()
		// The leader-round readings go with the role. They are aggregated
		// across replicas with max, so a replica that stopped leading and
		// kept its last reading outranks the Leader that has one.
		if steppedDown := runtime.dependencies.SteppedDownAsLeader; steppedDown != nil {
			steppedDown()
		}
	}
}

func (runtime *productionPhaseTwoOwnership) ForgetTakeover(queryGroup execution.QueryGroupIdentity) {
	runtime.takeovers.Forget(queryGroup)
}

func (runtime *productionPhaseTwoOwnership) LoadOpened(ctx context.Context, queryGroups []execution.QueryGroupIdentity) {
	if runtime.dependencies.ReadHolds != nil {
		runtime.dependencies.ReadHolds.load(ctx, queryGroups)
	}
	// After the read holds, as the handover design reads them.
	runtime.dependencies.HandoverLedger.load(ctx, queryGroups)
}

func (runtime *productionPhaseTwoOwnership) OpenQueryGroup(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	at time.Time,
	ttl time.Duration,
) (phaseTwoQueryGroupRuntime, error) {
	if runtime == nil {
		return nil, errors.New("phase-two production ownership is not initialized")
	}
	if !runtime.hasRole(roles.Worker) {
		return nil, errors.New("phase-two Query Group execution requires worker role")
	}
	// Under the worker session once this process maintains one (A2), from
	// startup on; a runtime that never started its session -- a store
	// without sessions -- takes a lease it renews itself.
	var session *ownership.Session
	var err error
	if runtime.workerSession.running() {
		session, err = ownership.OpenSessionUnder(ctx, runtime.dependencies.Store, queryGroup, runtime.workerSession.current, at, ttl)
	} else {
		session, err = ownership.OpenSession(ctx, runtime.dependencies.Store, queryGroup, runtime.dependencies.WorkerID, at, ttl)
	}
	if err != nil {
		return nil, err
	}
	var catalog productionPhaseTwoSlotCatalog = runtime.dependencies.Catalog
	// Read past the view gate: closing a retired Query Group's read hold at
	// its release reads the retirement of a Query Group the view no longer
	// carries (scheduler.WithRetirementReader).
	retirement := runtime.dependencies.Catalog
	var executor scheduler.Executor = runtime.dependencies.Executor
	var ran *sessionSlots
	if runtime.dependencies.DropRuntimeWitnesses != nil {
		ran = &sessionSlots{next: executor}
		executor = ran
	}
	release := func() {}
	if holds := runtime.dependencies.ReadHolds; holds != nil {
		holds.bind(queryGroup, session)
		release = func() { holds.forget(queryGroup, session) }
	}
	if lines := runtime.dependencies.LeaseShort; lines != nil {
		session.ObserveLeaseShort(func(short *execution.LeaseShortError) { lines.observe(queryGroup, short) })
		previousRelease := release
		release = func() { previousRelease(); lines.forget(queryGroup) }
	}
	if ledger := runtime.dependencies.HandoverLedger; ledger != nil {
		ledger.bind(queryGroup, session)
		previousRelease := release
		release = func() { previousRelease(); ledger.unbind(queryGroup, session) }
	}
	if runtime.viewGate != nil {
		// The early renewal the gate makes when the view is ahead of the
		// lease: the same renewal the session's maintenance makes on its
		// interval, at this moment instead.
		renew := func(ctx context.Context) error { return session.Renew(ctx, runtime.dependencies.Now(), ttl) }
		catalog = &viewGatedCatalog{next: catalog, gate: runtime.viewGate, queryGroup: queryGroup, session: session, renew: renew}
		// Inside the observed executor, so a refusal at execution is a
		// slot_completed line with the gate's word like any other outcome.
		executor = &viewGatedExecutor{next: executor, gate: runtime.viewGate, queryGroup: queryGroup, session: session, renew: renew}
		previousRelease := release
		release = func() { previousRelease(); runtime.viewGate.forget(queryGroup, session) }
	}
	if ran != nil {
		// Here rather than with the State cache's drop, which comes before the
		// Slot drain: Release runs after it on every path but one, so no Slot
		// of this session is still between its load and its apply. The one is
		// a decline (declineQueryGroup), which releases after ShutdownTimeout
		// whether the hung Slot returned or not. That Slot is safe to drop
		// under: once claimed it cannot enter its commit again
		// (execution.EnterCommit), so nothing of it reaches the store with
		// or without a witness, and a Slot inside a window - in its commit -
		// is never claimed. The upTo bound plays no part in that case.
		drop := runtime.dependencies.DropRuntimeWitnesses
		previousRelease := release
		release = func() { previousRelease(); drop(queryGroup, ran.last()) }
	}
	if forget := runtime.dependencies.ForgetQueryGroup; forget != nil {
		previousRelease := release
		release = func() { previousRelease(); forget(queryGroup) }
	}
	executor = &observedProductionSlotExecutor{next: executor, observer: runtime.dependencies.Observer, readHolds: runtime.dependencies.ReadHolds,
		decisionLag: runtime.dependencies.DecisionLag, traces: runtime.dependencies.Traces}
	var readHolds scheduler.ReadHolds
	if runtime.dependencies.ReadHolds != nil {
		readHolds = runtime.dependencies.ReadHolds
	}
	source, err := scheduler.NewProductionSlotSource(
		queryGroup, runtime.dependencies.WorkerID, session,
		catalog, runtime.dependencies.Progress, runtime.dependencies.Now,
		scheduler.WithRecoveryLimits(runtime.dependencies.RecoveryLimits),
		scheduler.WithPostRecoveryTerminalDelay(runtime.dependencies.PostRecoveryTerminalDelay),
		scheduler.WithQueryDeadlineReserve(runtime.dependencies.QueryDeadlineReserve),
		scheduler.WithSettlingWait(runtime.dependencies.SettlingWait),
		scheduler.WithSnapshotRetention(runtime.dependencies.SnapshotRetention, runtime.dependencies.PublicationDelayAllowance),
		scheduler.WithObserver(runtime.dependencies.Observer),
		scheduler.WithTakeoverClock(runtime.takeovers),
		scheduler.WithReadHolds(readHolds),
		scheduler.WithRetirementReader(retirement),
		scheduler.WithQueryLatency(runtime.dependencies.QueryLatency),
		scheduler.WithInheritedQueryLatency(runtime.dependencies.InheritedQueryLatency),
		scheduler.WithLiveReserve(slotSourceLiveReserve(runtime.dependencies.Flights)),
	)
	if err != nil {
		release()
		// The lease taken for nothing is let go, and a release that fails
		// says so with the error that stopped the open: dropped, the lease
		// stayed held to its TTL with nothing on the line to say why.
		return nil, errors.Join(err, session.Release(ctx))
	}
	observedSource := &observedProductionSlotSource{next: source, observer: runtime.dependencies.Observer}
	runner, err := scheduler.NewRunner(
		queryGroup, session, observedSource, executor, runtime.flights, runtime.dependencies.Now,
	)
	if err != nil {
		release()
		return nil, errors.Join(err, session.Release(ctx))
	}
	if runtime.dependencies.QueryCooldowns != nil {
		runner.WithQueryCooldownStore(runtime.dependencies.QueryCooldowns)
	}
	if runtime.localView != nil {
		runner.WithLocalOwnership(productionLocalOwnership{
			session: session, queryGroup: queryGroup, view: runtime.localView, heardWithin: runtime.localViewHeard,
		}, runtime.countLocalCheck)
	}
	runner.WithSlotSkipReport(runtime.dependencies.Observer, runtime.dependencies.LookbackBusy)
	return &productionPhaseTwoQueryGroup{
		session: session, runner: runner, observer: runtime.dependencies.Observer, now: runtime.dependencies.Now,
		release: release, flights: runtime.flights, queryGroup: queryGroup, viewGate: runtime.viewGate, source: source,
		progress: runtime.dependencies.Progress,
	}, nil
}

// WithLocalOwnership makes every Runner opened from now on admit its
// attempts from view while the Leader was heard within heard, counting each
// check with count (015 R1).
func (runtime *productionPhaseTwoOwnership) WithLocalOwnership(view localOwnershipView, heard time.Duration, count func(outcome, reason string)) {
	if runtime != nil && view != nil {
		runtime.localView, runtime.localViewHeard, runtime.countLocalCheck = view, heard, count
	}
}

// WithViewExecutionGate makes every Query Group opened from now on read the
// control plane through the gate.
func (runtime *productionPhaseTwoOwnership) WithViewExecutionGate(gate *viewExecutionGate) {
	if runtime != nil {
		runtime.viewGate = gate
	}
}

func (runtime *productionPhaseTwoOwnership) Close() error {
	if runtime == nil || runtime.dependencies.Store == nil {
		return nil
	}
	return runtime.dependencies.Store.Close()
}

func (runtime *productionPhaseTwoOwnership) hasRole(role roles.Role) bool {
	selected, _ := roles.Resolve(runtime.dependencies.Roles)
	return selected.Has(role)
}

// controlCapable says this process may hold the Control Leader lease: it
// has the control role, or it is a fallback candidate.
func (runtime *productionPhaseTwoOwnership) controlCapable() bool {
	return runtime.hasRole(roles.Control) || runtime.dependencies.ControlCandidate
}

// productionControlCandidateStore is what contending for the lease by class
// reads beyond acquiring it: whether a live lease is held, judged on the
// store's clock, and which preferred candidates are registered.
type productionControlCandidateStore interface {
	ReadActiveControlLeader(context.Context) (ownership.QueryGroupOwner, bool, error)
	ListPreferredControlCandidates(context.Context, time.Time) ([]ownership.InstanceRegistration, error)
	ListFallbackControlCandidates(context.Context, time.Time) ([]ownership.InstanceRegistration, error)
}

// ReadActiveControlLeader passes the store's live lease read through. A
// store that cannot answer it says so as an error, never as "nobody leads".
func (runtime *productionPhaseTwoOwnership) ReadActiveControlLeader(ctx context.Context) (ownership.QueryGroupOwner, bool, error) {
	store, ok := runtime.dependencies.Store.(productionControlCandidateStore)
	if !ok {
		return ownership.QueryGroupOwner{}, false, errors.New("phase-two ownership store cannot read the control lease")
	}
	return store.ReadActiveControlLeader(ctx)
}

// ListPreferredControlCandidates passes the store's candidate listing
// through, under the same rule.
func (runtime *productionPhaseTwoOwnership) ListPreferredControlCandidates(ctx context.Context, at time.Time) ([]ownership.InstanceRegistration, error) {
	store, ok := runtime.dependencies.Store.(productionControlCandidateStore)
	if !ok {
		return nil, errors.New("phase-two ownership store cannot list control candidates")
	}
	return store.ListPreferredControlCandidates(ctx, at)
}

// ListFallbackControlCandidates passes the store's fallback listing through,
// under the same rule.
func (runtime *productionPhaseTwoOwnership) ListFallbackControlCandidates(ctx context.Context, at time.Time) ([]ownership.InstanceRegistration, error) {
	store, ok := runtime.dependencies.Store.(productionControlCandidateStore)
	if !ok {
		return nil, errors.New("phase-two ownership store cannot list control candidates")
	}
	return store.ListFallbackControlCandidates(ctx, at)
}

func (runtime *productionPhaseTwoOwnership) ensureControlAuthority(
	ctx context.Context,
	at time.Time,
) (ownership.PublicationAuthority, error) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.authority.Fence.QueryGroup != "" && runtime.authority.Deadline.After(at) {
		return runtime.authority, nil
	}
	authority, err := runtime.dependencies.Store.AcquireControlLeader(
		ctx, runtime.dependencies.WorkerID, at, runtime.dependencies.ControlLeaderTTL,
	)
	if err != nil {
		return ownership.PublicationAuthority{}, err
	}
	runtime.authority = authority
	runtime.viewLead(authority.Fence.OwnerEpoch)
	runtime.records.lead(authority.Fence.OwnerEpoch)
	if runtime.dependencies.Activations != nil {
		runtime.dependencies.Activations.BeginLeaderTerm(authority.Fence.OwnerEpoch)
	}
	return authority, nil
}

type productionPhaseTwoQueryGroup struct {
	flights    *scheduler.FlightCoordinator
	queryGroup execution.QueryGroupIdentity
	viewGate   *viewExecutionGate
	session    *ownership.Session
	runner     *scheduler.Runner
	observer   observability.Observer
	now        func() time.Time
	// release is what letting the Query Group go must also do: the view gate
	// forgets it, so it counts neither as executed from the view nor as
	// short of it.
	release func()
	// source closes a retired and drained Query Group's read hold before the
	// lease goes (CloseRetiredReadHold).
	source *scheduler.ProductionSlotSource
	// progress is the Progress store the Query Group's Slots read and write;
	// one that keeps the owner's record (progressOwnerRecords) forgets the
	// Query Group's at release.
	progress productionPhaseTwoProgressReader
}

// progressOwnerRecords is a Progress store that keeps each owned Query
// Group's record in memory (progress.Store.Forget).
type progressOwnerRecords interface {
	Forget(execution.QueryGroupIdentity)
}

type observedProductionSlotSource struct {
	next     scheduler.SlotSource
	observer observability.Observer
}

// FreezeSupplement is the wrapped source's, for a supplement of a completed
// Slot.
func (source observedProductionSlotSource) FreezeSupplement(ctx context.Context, at execution.EvaluationTime, readHoldMillis int64) (scheduler.FrozenSlot, error) {
	next, ok := source.next.(scheduler.SupplementSlotSource)
	if !ok {
		return scheduler.FrozenSlot{}, scheduler.ErrSupplementUnsupported
	}
	return next.FreezeSupplement(ctx, at, readHoldMillis)
}

// PlanReask is the wrapped source's plan of a Slot's missed rounds.
func (source observedProductionSlotSource) PlanReask(ctx context.Context, slot scheduler.FrozenSlot) *execution.Reask {
	return scheduler.PlanReask(ctx, source.next, slot)
}

// Supplement runs a supplement of one of this Query Group's completed Slots
// on its Runner; see scheduler.Runner.Supplement.
func (runtime *productionPhaseTwoQueryGroup) SupplementContract(ctx context.Context, at execution.EvaluationTime,
	readHoldMillis int64) (execution.FrozenExecutionContractRef, execution.OwnerFence, error) {
	return runtime.runner.SupplementContract(ctx, at, readHoldMillis)
}

func (runtime *productionPhaseTwoQueryGroup) Supplement(
	ctx context.Context,
	at execution.EvaluationTime,
	readHoldMillis int64,
	scope execution.SupplementScope,
) (execution.SupplementFacts, error) {
	return runtime.runner.Supplement(ctx, at, readHoldMillis, scope)
}

func (source observedProductionSlotSource) Next(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
	defer startSlotTiming(ctx, source.observer, observability.StageSlotSourceCompleted, time.Now)()
	// One Slot decision reads the activation header several times over. Scoping
	// it to this call reads it live once and reuses it, so a publication is
	// still observed on the next call while every read inside this one observes
	// the same control version.
	ctx = controlplane.WithControlVersionScope(ctx)
	slot, due, facts, err := source.next.Next(ctx, queryGroup)
	var retry *scheduler.SourceRetryError
	var blocked *scheduler.SourceBlockedError
	var notExecutable *scheduler.ViewNotExecutableError
	if errors.As(err, &notExecutable) {
		// The view did not allow the round (decision-016 batch 4b). The
		// line carries the gate's own word for which of its checks failed;
		// the fleet reads the reason code, and a Query Group refused on
		// every round is a blocked run under it.
		observeRuntime(ctx, source.observer, observability.Observation{
			Component: observability.ComponentScheduler, Stage: observability.StageScheduleDue,
			Result: observability.Result(observability.ResultRetrying), ReasonCode: observability.ReasonCode(contract.ReasonViewNotExecutable),
			AwaitingView: notExecutable.AwaitingView,
			Trace:        observability.TraceFields{QueryGroupKey: string(queryGroup)}, Err: notExecutable,
		})
	} else if errors.As(err, &retry) || errors.As(err, &blocked) {
		var reason observability.ReasonCode
		if blocked != nil {
			reason = observability.ReasonCode(blocked.ReasonCode())
		}
		var cause error
		if retry != nil {
			reason = observability.ReasonCode(contract.ReasonSlotSourceRetry)
			cause = retry.Err
		} else {
			cause = blocked.Err
		}
		observeRuntime(ctx, source.observer, observability.Observation{
			Component: observability.ComponentScheduler, Stage: observability.StageScheduleDue,
			Result: observability.Result(observability.ResultRetrying), ReasonCode: reason,
			Trace: observability.TraceFields{QueryGroupKey: string(queryGroup)}, Err: cause,
		})
	}
	if err == nil && due {
		observeRuntime(ctx, source.observer, observability.Observation{
			Component: observability.ComponentScheduler, Stage: observability.StageScheduleDue,
			Result: observability.ResultSuccess,
			Trace:  frozenSlotTrace(slot.Contract, slot.Dispatch.OwnerFence),
		})
	}
	return slot, due, facts, err
}

// sessionSlots remembers the latest Slot one session of a Query Group took to
// execution, which is how far its release may drop the store's witnesses. The
// Runner keeps no such figure, and the session's start Slot is not it: the
// session runs on past it. Taken at entry rather than completion, because a
// Slot that failed after its load left witnesses all the same.
type sessionSlots struct {
	next   scheduler.Executor
	latest atomic.Int64
}

func (slots *sessionSlots) Execute(ctx context.Context, request execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
	at := int64(request.Contract.Slot.EvaluationTime)
	for {
		seen := slots.latest.Load()
		if at <= seen || slots.latest.CompareAndSwap(seen, at) {
			break
		}
	}
	return slots.next.Execute(ctx, request)
}

func (slots *sessionSlots) last() execution.EvaluationTime {
	return execution.EvaluationTime(slots.latest.Load())
}

type observedProductionSlotExecutor struct {
	next      scheduler.Executor
	observer  observability.Observer
	readHolds *productionReadHolds
	// decisionLag hears each decided Slot's lag from readable data to its
	// completion; nil hears nothing.
	decisionLag func(time.Duration)
	// traces decides whether the Slot is exported and holds its span; nil
	// exports nothing.
	traces *tracing.Exporter
	// now is the clock the attempt's execution is timed by; nil is
	// time.Now.
	now func() time.Time
}

func (executor observedProductionSlotExecutor) clock() time.Time {
	if executor.now != nil {
		return executor.now()
	}
	return time.Now()
}

func (executor observedProductionSlotExecutor) Execute(
	ctx context.Context,
	request execution.SlotExecutionRequest,
) (execution.SlotExecutionResult, error) {
	trace := frozenSlotTrace(request.Contract, request.OwnerFence)
	// What the dispatch that started this Slot waited for an execution slot,
	// counted on its start where the operation is known, and said again on
	// its slow line when it has one.
	slotWait := takeDispatchSlotWait(ctx)
	// The operation rides on the start as it does on the completion, so a
	// reader that leaves supplements out can leave out both ends.
	observeRuntime(ctx, executor.observer, observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageSlotStarted,
		Operation: observability.Operation(request.Operation),
		Result:    observability.ResultStarted, Trace: trace,
		ExecutionSlotWait: slotWait,
	})
	started := executor.clock()
	// The Slot's span, when the export samples it; its queries and their
	// retries read the decision from ctx.
	ctx, slotSpan := executor.traces.StartSlot(ctx, string(request.Contract.Slot.QueryGroup), int64(request.Contract.Slot.EvaluationTime))
	// The attempt's query budget, recorded by access for whichever plan binds
	// the round, rendered on the completion only when the round ends degraded.
	ctx, budget := observability.ContextWithBudgetCapture(ctx)
	// This attempt's own store calls that ran out their time, for a failure
	// whose error no longer says so (slotStoreCall).
	ctx, storeWitness := redisfailure.WithWitness(ctx, fleet.StoreOwnCaller)
	attemptStarted := time.Now()
	result, err := executor.next.Execute(ctx, request)
	attempt := time.Since(attemptStarted)
	if executor.readHolds != nil {
		// Overtaken by newer state: refused for it, as a State write that met
		// a later one still is, or -- the shape the preflight refusal used to
		// take -- having skipped series a later Slot had already written.
		// Read from the refusal alone, the reading went silent the day the
		// preflight stopped refusing.
		if reason, known := worker.StateConflictReason(err); (known && reason == execution.ReasonCode(contract.ReasonStateStaleVersion)) ||
			result.Superseded.Count > 0 {
			executor.readHolds.observeOvertaken(request.Contract)
		}
	}
	var shortCompletion *observability.ShortPeriodCompletionFacts
	readAtLimit := false
	if err == nil && result.Completed && result.CompletionKind != "" {
		// Lag from when the Slot was to be read: its evaluation time, read
		// hold later. A read hold is not lag; it is the wait the Slot chose.
		due := time.Unix(int64(request.Contract.Slot.EvaluationTime), 0).Add(time.Duration(request.Contract.ReadHoldMillis) * time.Millisecond)
		lag := time.Since(due)
		// Every period's decision in a normal round, for the overview's
		// evaluate stage. A Slot booked without a decision lags by its
		// booking, not its detection; a replay, a probe and a supplement are
		// late by what they are and would read as the rounds running late. A
		// replay short of time is the normal round in its place, sent before
		// its deadline (014 next9 2): its lag is the period's, and a group
		// diverted round after round would show no decision without it.
		decided := result.CompletionKind != execution.CompletionGapSkipped && result.CompletionKind != execution.CompletionSnapshotUnavailable &&
			(request.Operation == execution.OperationNormal || request.Operation == execution.OperationRetry || request.ReplayShortOfTime())
		if executor.decisionLag != nil && decided {
			executor.decisionLag(lag)
		}
		// A decided round read at its group's hold limit says so on its own
		// completion, every round, and is counted: the hold stops at the
		// limit, the data does not, and nothing else marks the round.
		readAtLimit = decided && executor.readHolds != nil && executor.readHolds.roundReadAtLimit(request.Contract)
		if observability.IsShortPeriodCohort(request.ShortPeriodCohort) {
			shortCompletion = &observability.ShortPeriodCompletionFacts{Cohort: request.ShortPeriodCohort, CompletionKind: string(result.CompletionKind),
				LagSeconds: lag.Seconds(), AttemptNo: request.AttemptNo}
		}
	}
	// What held the round before this one, on the completions where that is
	// the question. Any cohort: it used to ride inside the short-period
	// bundle, and the Query Groups on sixty seconds and slower -- the bulk of
	// the ones whose Slots are being skipped -- have no such bundle, so their
	// completion lines named the outcome and never the cause.
	var heldBy *observability.HeldByFacts
	var gapApplySite string
	var storeCall *redisfailure.CallError
	if result.CompletionKind == execution.CompletionGapSkipped || request.ReplayExpired ||
		result.ReasonCode == execution.ReasonCode(contract.ReasonGapSkipped) {
		// The reason is asked as well as the kind, because the line reports the
		// reason and the two do not have to agree.
		//
		// A Slot that ran - queried, evaluated, wrote its state - and whose
		// Level outcomes are all UNKNOWN completes COMPLETED_WITH_UNAVAILABLE
		// and copies GAP_SKIPPED up from the Level into the reason, while its
		// completion kind is whatever the run produced (read on a deployment:
		// a warming Query Group, 249 Levels UNKNOWN, every round shaped so).
		// Gating only on the kind left exactly that population without a
		// cause field: a Query Group skipping every round showed GAP_SKIPPED
		// and nothing about why, which is the reading this field was added
		// to provide. A cause that is absent precisely in the state it exists
		// to explain is worse than no field, because its absence cannot be
		// told from a build that does not report it.
		heldBy = scheduler.HeldByFromContext(ctx)
	}
	observedResult := result.Result
	reason := result.ReasonCode
	observedErr := err
	retryingAfterFailure := false
	// What a Slot turned away as not ready waits for, on its line.
	var readiness *observability.ReadinessDeferralFacts
	var notExecutable *scheduler.ViewNotExecutableError
	var notBegun *execution.SlotBeginRefusedError
	if err != nil {
		if errors.As(err, &notBegun) {
			// The fence refused the Slot's first write, so nothing of it was
			// written: the round's ownership answer, by the fence's own word,
			// not a Slot that ran and failed (A1.2).
			observedResult = observability.ResultRetrying
			if refusal, refused := ownership.RefusalReason(err); refused {
				reason = observability.ReasonCode(refusal)
			}
		} else if errors.As(err, &notExecutable) {
			// The view did not allow the round at execution (decision-016
			// batch 4b): retrying by name, with the gate's word, not a
			// failure of this deployment.
			observedResult = observability.ResultRetrying
			reason = observability.ReasonCode(contract.ReasonViewNotExecutable)
		} else if errors.Is(err, execution.ErrSupplementKeptReadAbsent) {
			// A supplement whose kept read does not hold the Slot's query
			// ran nothing and wrote nothing: skipped, by name, at WARN. The
			// Slot stands as it completed.
			observedResult = observability.ResultSkipped
			reason = observability.ReasonCode(contract.ReasonSupplementKeptReadAbsent)
		} else if _, deferred := access.ReadinessDeferredAt(err); deferred {
			// The Slot's data is not in yet: the normal pacing of every Slot,
			// and the single highest-volume completion line alarmd writes. The
			// query stage already names it QUERY_NOT_READY; this line said
			// nothing, and an empty reason on a retrying result normalizes to
			// reason_not_reported -- the word reserved for a site that failed
			// to report -- so the most common line in the log, and the
			// slot_completed reason label with it, read as a defect at this
			// site on every round of every Query Group.
			observedResult = observability.ResultRetrying
			reason = observability.ReasonCode(contract.ReasonQueryNotReady)
			observedErr = nil
			readiness = access.ReadinessDeferralOf(err)
		} else {
			observedResult = observability.ResultFailed
			// Measured on the clock the store calls are timed on, not the
			// executor's, so the call's wait and the attempt's compare.
			var storeFailed bool
			storeCall, storeFailed = slotStoreCall(err, storeWitness, attempt)
			namedCall := storeCall
			if !storeFailed {
				namedCall = nil
			}
			reason, gapApplySite = slotFailureReason(err, namedCall)
			// A Slot stopped by its own context's cancellation -- the process
			// stopping or its Query Group leaving -- names that.
			if reason == observability.ReasonInternalUnknown && observability.CancelledFromAbove(ctx, err) {
				reason = observability.ReasonSlotCancelled
			}
			// An attempt its Runner backs off and retries is one attempt, not
			// the Slot's end: retrying, with the failure's reason and error,
			// at WARN. Only a Slot that really finishes short stays failed.
			if scheduler.FailureRetried(ctx, err) {
				observedResult, retryingAfterFailure = observability.ResultRetrying, true
			}
		}
	} else if observedResult == "" {
		observedResult = observability.ResultSuccess
	}
	slotSpan.End(string(observedResult), string(reason), observedResult == observability.ResultFailed)
	elapsed := executor.clock().Sub(started)
	observeRuntime(ctx, executor.observer, observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageSlotCompleted,
		Operation: observability.Operation(request.Operation), ShortPeriodCompletion: shortCompletion,
		AwaitingView: notExecutable != nil && notExecutable.AwaitingView, RetryingAfterFailure: retryingAfterFailure,
		ReadAtLimit: readAtLimit, HeldBy: heldBy, GapApplySite: gapApplySite, StoreCall: storeCallFacts(storeCall),
		DivertDecision: lostRoundDecision(ctx, queryLossResult(observedResult, result), retryingAfterFailure, budget),
		QueryBudget:    lostRoundBudget(queryLossResult(observedResult, result), retryingAfterFailure, budget),
		// The completion the Slot reached, beside the reason it reports. They
		// are separate fields and disagree in the case this line is hardest to
		// read: a Slot whose Level outcomes are UNKNOWN completes
		// COMPLETED_WITH_UNAVAILABLE and copies GAP_SKIPPED up from the Level,
		// which is indistinguishable on the reason alone from a Slot that was
		// given up on before it ran.
		SlotCompletionKind: string(result.CompletionKind),
		// And which of the conditions folded into that kind happened, with
		// its reason: the attribution the progress line reports. Without it
		// this line said UNAVAILABLE and QUERY_TIMEOUT for a Slot whose
		// queries all answered and whose Level only waited on a guard an
		// earlier timeout raised (GAP_GUARD_WARMING).
		SlotCompletionCause:  string(result.CompletionCause.Cause),
		SlotCompletionReason: string(result.CompletionCause.Reason),
		CarriedReason:        result.CompletionCause.CarriedReason(),
		ReadinessDeferral:    readiness,
		ExecuteOutcome:       executeReturnOutcome(result, err),
		// Where an error stopped the attempt: the step of Execute, and a
		// Progress commit the store refused by the fact that refused it.
		SlotStep: worker.SlotStepOf(err), ProgressRefusal: progressRefusalOf(result, err),
		Result: observedResult, ReasonCode: reason,
		Duration: elapsed, DurationKnown: true, Trace: trace, Err: observedErr,
		SlotBudgetUsage: slotBudgetUsageFacts(result.Usage),
		// A failed attempt read in slices: what it read, flat, where a
		// completed Slot's usage is (worker.SliceAttemptOf).
		SliceAttempt:  worker.SliceAttemptOf(err),
		SlotTiming:    slotTimingFacts(result.Timing),
		InPlaceWait:   inPlaceWaitFacts(result.InPlaceWait),
		FollowingSlot: int64(execution.FollowingSlotOf(ctx)),
		// The series this attempt left to the later Slot that had written
		// them, and one of them with both versions.
		SlotSuperseded: result.Superseded.Facts(),
		// Whose the Slot is: its strategies and businesses.
		PlanScope: request.DuePlanTargets.PlanScope(),
		// What its primary query had asked for, when it came back
		// unavailable; a Slot whose queries answered carries none.
		RequestTargets: result.QueryUnavailableTargets,
	})
	observability.EmitTargetFlow(ctx, "execution_outcome", trace, observability.TargetFlowFacts{ExecutionOutcomeKnown: true, Attempted: true, Completed: result.Completed, Completion: string(result.CompletionKind)})
	// An attempt that executed past half its period, beside its completion,
	// which it leaves as it is: every operation's, a retry's and a replay's
	// as a normal round's.
	observability.ObserveSlotExecution(ctx, executor.observer, observability.Operation(request.Operation), trace, elapsed,
		slotExecuteSlowFacts(dispatchPeriod(ctx), result, slotWait, budget))
	return result, err
}

// slotExecuteSlowFacts is where an attempt's time went, for its slow line:
// its period, its phases, its queries' waits and bodies, its input slices
// and their seams, its dispatch's wait for an execution slot and its
// queries' waits for permits.
func slotExecuteSlowFacts(period int64, result execution.SlotExecutionResult,
	slotWait *observability.ExecutionSlotWaitFacts, budget *observability.BudgetCapture) observability.SlotExecuteSlowFacts {
	usage := result.Usage
	facts := observability.SlotExecuteSlowFacts{PeriodSeconds: period,
		QueryWaitMillis: usage.QueryWaitMillis, QueryBodyMillis: usage.QueryBodyMillis,
		QueryWaitMillisMax: usage.QueryWaitMillisMax, QueryBodyMillisMax: usage.QueryBodyMillisMax,
		QueryBodyMicros: usage.QueryBodyMicros, QueryBodyMicrosMax: usage.QueryBodyMicrosMax,
		InputSlices: usage.InputSlices, InputSliceTailMillis: usage.InputSliceTailMillis,
		InputSliceTailMillisMax: usage.InputSliceTailMillisMax, Usage: slotBudgetUsageFacts(usage)}
	if timing := slotTimingFacts(result.Timing); timing != nil {
		facts.Timing = *timing
	}
	if slotWait != nil {
		facts.ExecutionSlotWaitMillis = slotWait.WaitMillis
	}
	total, longest := budget.PermitWaits()
	facts.QueryPermitWaitMillis, facts.QueryPermitWaitMillisMax = total.Milliseconds(), longest.Milliseconds()
	return facts
}

// lostRound says a round's completion is one that lost it or failed it: it
// ended degraded or failed, or its attempt failed and is being retried. A
// round that succeeded, or that is only waiting for its data, is none.
// queryLossResult is the result the lost-round facts are keyed on: the
// Slot's own, except for a completion whose cause's reason was carried from
// a stored guard while none of its physical queries answered short. That
// Slot's queries answered; it is degraded only because a guard an earlier
// round raised still holds a Level, and it lost no query for a decision or
// a budget to explain - the rule the query line follows (worker
// observeQueryCompleted). The physical loss is asked of the round, not of
// the cause: the attribution ranks a carried Level outcome above a primary
// input that came back PARTIAL, and a Query Group whose one Plan was held by
// a guard while another Plan's query was short lost that query all the
// same. The Slot's result and reason on the line are unchanged.
//
// The same holds for a Slot whose reason is alarmd's own judgement
// (contract.ReasonJudgedV2) - a round outside its configured hours, a
// history still warming - while none of its queries answered short: its
// queries answered, and it is degraded by a decision, not a loss.
func queryLossResult(observed observability.Result, result execution.SlotExecutionResult) observability.Result {
	if result.PhysicalQueryLoss {
		return observed
	}
	if result.CompletionCause.Cause != "" && result.CompletionCause.ReasonCarried {
		return observability.ResultSuccess
	}
	reason := result.CompletionCause.Reason
	if reason == "" {
		reason = result.ReasonCode
	}
	if contract.ReasonJudgedV2(string(reason)) {
		return observability.ResultSuccess
	}
	return observed
}

func lostRound(result observability.Result, retryingAfterFailure bool) bool {
	return result == observability.ResultDegraded || result == observability.ResultFailed ||
		(result == observability.ResultRetrying && retryingAfterFailure)
}

// lostRoundBudget is the binding query budget access resolved for a round,
// on the completion of a round lost or failed for any reason; nil on every
// other completion.
func lostRoundBudget(result observability.Result, retryingAfterFailure bool, budget *observability.BudgetCapture) *observability.QueryBudgetFacts {
	if !lostRound(result, retryingAfterFailure) {
		return nil
	}
	return budget.Facts()
}

// lostRoundDecision is the decision that let a round run as a normal one, on
// the completion of a round that then was lost or failed for any reason; nil
// on every other completion, so normal lines stay as they were.
//
// A round not judged by the divert (a replay, retry or probe) has its
// remaining time measured against the deadline access derived for it.
func lostRoundDecision(ctx context.Context, result observability.Result, retryingAfterFailure bool, budget *observability.BudgetCapture) *observability.DivertDecisionFacts {
	if !lostRound(result, retryingAfterFailure) {
		return nil
	}
	return observability.DivertDecisionWithBudget(ctx, budget)
}

func frozenSlotTrace(
	contractRef execution.FrozenExecutionContractRef,
	fence execution.OwnerFence,
) observability.TraceFields {
	return observability.TraceFields{
		QueryGroupKey: string(contractRef.Slot.QueryGroup), EvaluationTime: int64(contractRef.Slot.EvaluationTime),
		SnapshotRevision: string(contractRef.SnapshotRevision), QueryRevision: string(contractRef.QueryRevision),
		ScheduleRevision: string(contractRef.ScheduleRevision), ScheduleSegmentStart: int64(contractRef.ScheduleSegmentStart),
		DuePlanSetDigest: string(contractRef.DuePlanSetDigest), OwnerID: fence.OwnerID, OwnerEpoch: fence.OwnerEpoch,
	}
}

func (runtime *productionPhaseTwoQueryGroup) RunOne(
	ctx context.Context,
) (execution.SlotExecutionResult, bool, error) {
	return runtime.runner.RunOne(ctx)
}

func (runtime *productionPhaseTwoQueryGroup) RunOneAdmitted(
	ctx context.Context,
	admission scheduler.ExecutionAdmission,
) (execution.SlotExecutionResult, bool, bool, error) {
	return runtime.runner.RunOneAdmitted(ctx, admission)
}

func (runtime *productionPhaseTwoQueryGroup) NextReadyAt() time.Time {
	if runtime == nil || runtime.runner == nil {
		return time.Time{}
	}
	return runtime.runner.NextReadyAt()
}

func (runtime *productionPhaseTwoQueryGroup) DueBound() scheduler.RunnerDueBound {
	if runtime == nil || runtime.runner == nil {
		return scheduler.RunnerDueBound{}
	}
	return runtime.runner.DueBound()
}

// DeclineHung is the Runner's: it judges the execution in flight by the
// execution's own deadline.
func (runtime *productionPhaseTwoQueryGroup) DeclineHung(now time.Time, grace time.Duration) (string, time.Time, bool) {
	if runtime == nil || runtime.runner == nil {
		return "", time.Time{}, false
	}
	return runtime.runner.DeclineHung(now, grace)
}

// ExecutionDeadline is the Runner's: the deadline its execution in flight
// runs under.
func (runtime *productionPhaseTwoQueryGroup) ExecutionDeadline() time.Time {
	if runtime == nil || runtime.runner == nil {
		return time.Time{}
	}
	return runtime.runner.ExecutionDeadline()
}

func (runtime *productionPhaseTwoQueryGroup) HeldEpochs() (ownerEpoch, sessionEpoch uint64) {
	if runtime == nil || runtime.session == nil {
		return 0, 0
	}
	lease, _ := runtime.session.Current()
	return lease.Fence.OwnerEpoch, lease.SessionEpoch
}

func (runtime *productionPhaseTwoQueryGroup) NextDeadline() time.Time {
	if runtime == nil || runtime.runner == nil {
		return time.Time{}
	}
	return runtime.runner.NextDeadline()
}

// MaintainLease renews the Query Group lease every interval. A failure to
// reach the Ownership Store is retried inside the interval and again on the
// following ticks for as long as the lease is still inside its TTL; the
// Session keeps validating every side effect against the store meanwhile.
// The error is returned, and the Query Group reported lost by the caller,
// only when the store answers that the fence is stale, when the TTL has run
// out, on an invariant error or on cancellation.
func (runtime *productionPhaseTwoQueryGroup) MaintainLease(
	ctx context.Context,
	interval time.Duration,
	ttl time.Duration,
) error {
	if runtime == nil || runtime.session == nil || interval <= 0 || ttl <= interval {
		return errors.New("phase-two production lease cadence is invalid")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// A lease held under the worker session has no renewal of its own (A2):
	// it ends when the session it was taken under does, and that is the loss
	// this loop reports, through the path a lost renewal takes. The session's
	// own loop decides when it is lost; a deadline that passed on this clock
	// before that loop renewed is not a loss here.
	if runtime.session.HeldUnderSession() {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
			if runtime.session.SessionEnded() {
				return ownership.ErrStaleFence
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		// Every line of this renewal names the Query Group, and the fence it
		// renews when the session holds one.
		trace := observability.TraceFields{QueryGroupKey: string(runtime.queryGroup)}
		if lease, held := runtime.session.Current(); held {
			trace = leaseTrace(lease.Fence)
		}
		leaseCtx := observability.ContextWithTraceFields(ctx, trace)
		err := renewPhaseTwoWithinInterval(ctx, interval, func(attemptCtx context.Context) error {
			return runtime.session.Renew(attemptCtx, runtime.clock(), ttl)
		}, func(err error) {
			observeProductionRenewalFailure(leaseCtx, runtime.observer, observability.StageLeaseRenewed, err)
		}, func() bool {
			return runtime.session.Deadline().After(runtime.clock())
		})
		if err == nil {
			observeProductionOwnership(leaseCtx, runtime.observer, observability.StageLeaseRenewed, nil)
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isPhaseTwoInvariantError(err) || ownership.IsLeaseDecision(err) {
			observeProductionOwnership(leaseCtx, runtime.observer, observability.StageLeaseRenewed, err)
			return err
		}
		if !runtime.session.Deadline().After(runtime.clock()) {
			return err
		}
	}
}

func (runtime *productionPhaseTwoQueryGroup) clock() time.Time {
	if runtime.now == nil {
		return time.Now()
	}
	return runtime.now()
}

func (runtime *productionPhaseTwoQueryGroup) Release(ctx context.Context) error {
	// While the lease is still held, and before release forgets the Query
	// Group's read hold: a retired Query Group that drained is let go without
	// a round coming back to it, and only a round closed its read hold. Its
	// failure is the slot source's to count, whatever it is; the release
	// goes on.
	if runtime.source != nil {
		_, _ = runtime.source.CloseRetiredReadHold(ctx)
	}
	if runtime.release != nil {
		runtime.release()
	}
	// After the read hold's close, the last read of the Query Group under
	// this lease: the owner's record of its Progress goes with the lease,
	// and whoever owns it next reads the key.
	if records, ok := runtime.progress.(progressOwnerRecords); ok {
		records.Forget(runtime.queryGroup)
	}
	return runtime.session.Release(ctx)
}

// observeProductionRenewalFailure reports one failed renewal attempt that is
// going to be retried. It carries the shared retryable dependency reason so
// the bounded log policy folds repeats into one limited bucket.
// leaseTrace is the coordinates a lease line is named by: the Query Group,
// or the control leader's key, and the owner and epoch holding it.
func leaseTrace(fence execution.OwnerFence) observability.TraceFields {
	return observability.TraceFields{QueryGroupKey: string(fence.QueryGroup), OwnerID: fence.OwnerID, OwnerEpoch: fence.OwnerEpoch}
}

// calledOff reports that the caller called the work off: the process is
// stopping, or the round that ran it was abandoned. A call that failed under
// such a context did not fail - nothing it depends on is down - and is not
// written as a failure, so a stop does not read as an incident. A context
// whose deadline passed is not this: a read that ran out of time is a real
// failure, and checking for cancellation by name keeps a deadline added
// later from being swallowed by it.
func calledOff(ctx context.Context) bool {
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

func observeProductionRenewalFailure(
	ctx context.Context,
	observer observability.Observer,
	stage observability.Stage,
	err error,
) {
	if calledOff(ctx) {
		return
	}
	observeRuntime(ctx, observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: stage, Result: observability.ResultFailed,
		ReasonCode: phaseTwoControlDependencyReason, Err: err,
		Trace: observability.TraceFieldsFromContext(ctx),
	})
}

var _ phaseTwoOwnershipRuntime = (*productionPhaseTwoOwnership)(nil)

var _ phaseTwoQueryGroupRuntime = (*productionPhaseTwoQueryGroup)(nil)

func observeProductionOwnership(
	ctx context.Context,
	observer observability.Observer,
	stage observability.Stage,
	err error,
) {
	result := observability.Result(observability.ResultSuccess)
	if err != nil {
		if calledOff(ctx) {
			return
		}
		result = observability.ResultFailed
	}
	observeRuntime(ctx, observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: stage, Result: result,
		ReasonCode: ownershipObservationReason(err), Err: err,
		Trace: observability.TraceFieldsFromContext(ctx),
	})
}

// progressRefusalOf is the word of a Progress write the store refused: a
// commit's, on its error (worker.ProgressRefusalOf), or a BeginSlot's, on
// the retry it returned; empty for anything else.
func progressRefusalOf(result execution.SlotExecutionResult, err error) string {
	if word, refused := worker.ProgressRefusalOf(err); refused {
		return word
	}
	return result.ProgressRefusal
}

func executeReturnOutcome(result execution.SlotExecutionResult, err error) string {
	if err != nil {
		if _, ok := access.ReadinessDeferredAt(err); ok {
			return "readiness_deferred"
		}
		var notExecutable *scheduler.ViewNotExecutableError
		if errors.As(err, &notExecutable) {
			return "view_not_executable"
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "cancelled"
		}
		return "error"
	}
	if result.Completed {
		return "completed"
	}
	if result.Result == observability.ResultRetrying {
		return "retrying"
	}
	return "incomplete"
}

func (acquirer productionQueryPermitAcquirer) AcquireRecoveryChannels(ctx context.Context, slot execution.SlotIdentity, operation execution.Operation, deadline time.Time, maximum int, beforeWait func()) (access.RecoveryChannels, error) {
	channels, err := acquirer.flights.AcquireRecoveryChannels(ctx, slot, operation, deadline, maximum, beforeWait)
	if err != nil {
		return nil, err
	}
	return productionRecoveryChannels{channels}, nil
}

type productionRecoveryChannels struct{ channels *scheduler.RecoveryChannels }

func (channels productionRecoveryChannels) Release() { channels.channels.Release() }

func (channels productionRecoveryChannels) AcquireQueryPermit(ctx context.Context, slot execution.SlotIdentity, operation execution.Operation, deadline time.Time) (access.QueryPermit, error) {
	return channels.channels.AcquireQueryPermit(ctx, slot, operation, deadline)
}

// The log budget for failures: one line per (reason, stage, Query Group) per
// minute, with what was merged into it on the next line; every other result
// that is not a success keeps one an hour (observability.RoutineLogSample),
// and a workflow stage's routine success is counted and not written.
// MaxScopes bounds the live buckets: an hourly bucket lives an hour, so this
// is the distinct (reason, stage, Query Group) seen in one, about 1,500 a
// replica on the development deployment, with room for the largest.
const (
	phaseTwoLogFailureWindow    = time.Minute
	phaseTwoLogFailureMaxEvents = 1
	phaseTwoLogMaxScopes        = 65536
)

// newPhaseTwoRuntimeObserver mirrors newPhaseOneRuntimeObserver but uses the
// scoped limiter so one noisy Query Group cannot hide every other Query
// Group's diagnostics behind a per-reason budget.
func newPhaseTwoRuntimeObserver(recorder *metric.Recorder, logger *observability.Logger) (observability.Observer, error) {
	if recorder == nil || logger == nil {
		return nil, errors.New("alarmd runtime: recorder and logger are required")
	}
	limiter, err := observability.NewScopedLogLimiter(observability.ScopedLogLimiterConfig{
		Window: phaseTwoLogFailureWindow, MaxEvents: phaseTwoLogFailureMaxEvents, MaxScopes: phaseTwoLogMaxScopes,
	})
	if err != nil {
		return nil, err
	}
	policy, err := observability.NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		return nil, err
	}
	logging := observability.NewLoggingObserver(logger, policy)
	recorder.SetLogLineSource(logging.LineCounts)
	return observability.Multi(observability.Named(observability.ObserverRecorder, recorder),
		observability.Named(observability.ObserverLogging, logging)), nil
}

// observeRealtimeSwitches counts the REAL_TIME items a successful
// publication switched between their two reads, and writes a term's first -
// which has nothing to compare with and counts nothing - as the baseline
// line (controlplane.RealtimeRouteSwitches). A round that lost the
// publication or failed carries none.
func (runtime *productionPhaseTwoControl) observeRealtimeSwitches(ctx context.Context, switches controlplane.RealtimeRouteSwitches) {
	runtime.dependencies.Recorder.ObserveRealtimeRouteSwitches(switches.ToRealtime, switches.ToPolled)
	if !switches.Baseline {
		return
	}
	observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageRealtimeRouteBaseline,
		Result: observability.ResultSuccess, Operation: observability.OperationTransition,
		RealtimeRoutes: &observability.RealtimeRouteFacts{Realtime: switches.Realtime, Polled: switches.Polled},
	})
}

// observeRealtimeSaltModes sets, from a successful publication, how many realtime Query Groups it splits by salt and
// how many it holds by why, and counts each group split by salt that the publication before was not, and each no
// longer split by salt that was, by why (016 section 4). The first publication of a term only sets them: what was
// split before this process took the Leader's place is not known (forgetSaltModes).
func (runtime *productionPhaseTwoControl) observeRealtimeSaltModes(modes []controlplane.RealtimeSaltMode) {
	recorder := runtime.dependencies.Recorder
	salted := map[execution.QueryGroupIdentity]bool{}
	held := map[string]int{}
	reasons := map[execution.QueryGroupIdentity]string{}
	for _, mode := range modes {
		if mode.Partitions > 0 {
			salted[mode.QueryGroup] = true
		}
		if mode.Reason != "" {
			held[mode.Reason]++
		}
		reasons[mode.QueryGroup] = mode.Reason
	}
	recorder.SetRealtimeSaltModes(len(salted), held)
	runtime.saltMu.Lock()
	defer runtime.saltMu.Unlock()
	if runtime.saltedKnown {
		for group := range salted {
			if !runtime.salted[group] {
				recorder.ObserveRealtimeSaltEntered()
			}
		}
		for group := range runtime.salted {
			if reason, present := reasons[group]; present && !salted[group] {
				recorder.ObserveRealtimeSaltLeft(reason)
			}
		}
	}
	runtime.salted, runtime.saltedKnown = salted, true
}

// forgetSaltModes forgets the groups this process's last publication split by salt: it runs as a follower, and the
// first publication of its next term, if any, only sets the gauges - what was split between its terms another Leader
// published.
func (runtime *productionPhaseTwoControl) forgetSaltModes() {
	runtime.saltMu.Lock()
	defer runtime.saltMu.Unlock()
	runtime.salted, runtime.saltedKnown = nil, false
}

// observeRealtimePieceSplits counts each realtime Query Group a successful publication split into more pieces, and
// writes it as a line of its own naming the group, the pieces it had and has, and why
// (controlplane.RealtimePieceSplit): a split is not joined back, and the line is what says later why a group has the
// pieces it has. The line is under the group's own Query Group, each group a line of its own.
func (runtime *productionPhaseTwoControl) observeRealtimePieceSplits(ctx context.Context, splits []controlplane.RealtimePieceSplit) {
	for _, split := range splits {
		runtime.dependencies.Recorder.ObserveRealtimePieceSplit(split.Reason)
		observeRuntime(ctx, runtime.dependencies.Observer, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageRealtimePieceSplit,
			Result: observability.ResultSuccess, Operation: observability.OperationTransition,
			Trace: observability.TraceFields{QueryGroupKey: string(split.QueryGroup)},
			RealtimePieceSplit: &observability.RealtimePieceSplitFacts{QueryGroup: string(split.QueryGroup), From: split.From,
				To: split.To, Reason: split.Reason},
		})
	}
}

// publishedComposition is what a round hands the catalog gauges.
//
// A composed Catalog is told from an absent one by its maps: ComposeCatalog
// pre-creates every partition it publishes, so a round that did not get that
// far leaves them nil rather than empty. That matters because an absent
// composition and one full of zeros read the same on a scrape.
func publishedComposition(
	refreshErr error,
	composition controlplane.CatalogComposition,
	_ phaseTwoControlRefreshStatus,
) *controlplane.CatalogComposition {
	if refreshErr != nil || composition.Objects == nil {
		return nil
	}
	return &composition
}

// slotBudgetUsageFacts pairs what a Slot used with the budgets it was admitted
// against. Both halves arrive from the execution that produced them, so the
// row is readable against the numbers that were in force when it was written
// rather than against a configuration a reader looks up later.
//
// A Slot that ended without a finished result has no usage (the coordinator
// fills it at the one exit that has both), and the line carries none rather
// than a row of zeros: retained_bytes 0 beside a refusal read as a Slot that
// held nothing when the share refused it.
func slotBudgetUsageFacts(usage execution.SlotBudgetUsage) *observability.SlotBudgetUsageFacts {
	if usage == (execution.SlotBudgetUsage{}) {
		return nil
	}
	return &observability.SlotBudgetUsageFacts{
		StateMutations: usage.StateMutations, GapMutations: usage.GapMutations, Events: usage.Events,
		EventsWithoutMessage: usage.EventsWithoutMessage,
		RetainedBytes:        usage.RetainedBytes, Series: usage.Series,
		DependencySeriesDiscarded: usage.DependencySeriesDiscarded,
		PointsDropped:             usage.PointsDropped,
		QueryWaitMillis:           usage.QueryWaitMillis, QueryBodyMillis: usage.QueryBodyMillis,
		QueryWaitMillisMax: usage.QueryWaitMillisMax, QueryBodyMillisMax: usage.QueryBodyMillisMax,
		QueryBodyMicros: usage.QueryBodyMicros, QueryBodyMicrosMax: usage.QueryBodyMicrosMax,
		InputSlices: usage.InputSlices, InputSlicesDiscarded: usage.InputSlicesDiscarded, InputSlicesShort: usage.InputSlicesShort,
		FirstSeenJudged: usage.FirstSeenJudged, FirstSeenRanBefore: usage.FirstSeenRanBefore, FirstSeenSlicedRead: usage.FirstSeenSlicedRead,
		InputSlicesReadAhead: usage.InputSlicesReadAhead, InputSlicesReadAheadOtherLeaf: usage.InputSlicesReadAheadOtherLeaf,
		InputSlicesReadAheadYielded: usage.InputSlicesReadAheadYielded, InputSlicesReadAheadFailed: usage.InputSlicesReadAheadFailed,
		InputSlicesReadAheadContextEnded: usage.InputSlicesReadAheadContextEnded, SeriesNotEvaluated: usage.SeriesNotEvaluated,
		ReadAheadYieldsNormalInput: usage.ReadAheadYieldsNormalInput, ReadAheadYieldsNormalOutput: usage.ReadAheadYieldsNormalOutput, ReadAheadYieldsNormalGap: usage.ReadAheadYieldsNormalGap, ReadAheadYieldsNormalNoData: usage.ReadAheadYieldsNormalNoData, ReadAheadYieldsSlotOutput: usage.ReadAheadYieldsSlotOutput, ReadAheadYieldsFrames: usage.ReadAheadYieldsFrames, ReadAheadYieldsWindowBound: usage.ReadAheadYieldsWindowBound, ReadAheadYieldsQueryFree: usage.ReadAheadYieldsQueryFree, ReadAheadYieldsOther: usage.ReadAheadYieldsOther,
		ReadAheadYieldedBytes: usage.ReadAheadYieldedBytes, ReadAheadYieldDistanceMax: usage.ReadAheadYieldDistanceMax,
		ReadAheadWaitMillisMax: usage.ReadAheadWaitMillisMax,
		InputSliceTailMillis:   usage.InputSliceTailMillis, InputSliceTailMillisMax: usage.InputSliceTailMillisMax,
		InputSliceChangeMillis: usage.InputSliceChangeMillis, InputSliceChangeMillisMax: usage.InputSliceChangeMillisMax,
		InputSliceHandoffMillis: usage.InputSliceHandoffMillis, InputSliceHandoffMillisMax: usage.InputSliceHandoffMillisMax,
		InputSliceReadsInFlight:       usage.InputSliceReadsInFlight,
		SharedFrameWaitConsumerMillis: usage.SharedFrameWaitConsumerMillis, SharedFrameWaitReaderMillis: usage.SharedFrameWaitReaderMillis,
		InputSliceTimeouts:                  usage.InputSliceTimeouts,
		InputSliceTimeoutDeepening:          usage.InputSliceTimeoutDeepening,
		InputSliceShapeStarted:              usage.InputSliceShapeStarted,
		InputSliceShapeKept:                 usage.InputSliceShapeKept,
		InputSliceShapeMerged:               usage.InputSliceShapeMerged,
		InputSliceShapeVoidedRevision:       usage.InputSliceShapeVoidedRevision,
		InputSliceShapeVoidedDimensions:     usage.InputSliceShapeVoidedDimensions,
		InputSliceShapeVoidedMaxLeaves:      usage.InputSliceShapeVoidedMaxLeaves,
		InputSliceShapeRefusedNotALeaf:      usage.InputSliceShapeRefusedNotALeaf,
		InputSliceShapeRefusedNotAPartition: usage.InputSliceShapeRefusedNotAPartition,
		InputSliceShapeRefusedMaxLeaves:     usage.InputSliceShapeRefusedMaxLeaves,
		InputSliceShapeEvictedIdle:          usage.InputSliceShapeEvictedIdle,
		InputSliceShapeRefusedCondition:     usage.InputSliceShapeRefusedCondition,
		InputSliceShapeRefusedSingleValue:   usage.InputSliceShapeRefusedSingleValue,
		InputSliceShapeRefusedSplitError:    usage.InputSliceShapeRefusedSplitError,
		InputSliceShapeMergeRefused:         usage.InputSliceShapeMergeRefused,
		InputSliceShapeSizedKept:            usage.InputSliceShapeSizedKept,
		InputSliceShapeSplitTime:            usage.InputSliceShapeSplitTime,
		InputSliceShapeSplitHeldUniform:     usage.InputSliceShapeSplitHeldUniform,
		InputSliceShapeSplitUnhelpful:       usage.InputSliceShapeSplitUnhelpful,
		InputSliceShapeSplitHeldMark:        usage.InputSliceShapeSplitHeldMark,
		InputSliceShapeFolded:               usage.InputSliceShapeFolded,
		InputSliceShapeLeafCapReached:       usage.InputSliceShapeLeafCapReached,
		InputSliceShapeSwitchedToSuffix:     usage.InputSliceShapeSwitchedToSuffix,
		InputSliceShapeKeptAfterRefusal:     usage.InputSliceShapeKeptAfterRefusal,
		InputSliceShapeRoomMadeForSize:      usage.InputSliceShapeRoomMadeForSize,
		InputSliceShapeDeferredForSize:      usage.InputSliceShapeDeferredForSize,
		InputSliceShapePresplitForSize:      usage.InputSliceShapePresplitForSize,
		InputSliceCutOn:                     usage.InputSliceCutOn,
		InputSliceDimension:                 usage.InputSliceDimension,
		InputSlicesDeferred:                 usage.InputSlicesDeferred,
		InputSliceStartDiscarded:            usage.InputSliceStartDiscarded,
		InputSliceConsumers:                 usage.InputSliceConsumers,
		InputSliceConsumersFrom:             usage.InputSliceConsumersFrom,
		InputSliceRoomLimitBytes:            usage.InputSliceRoomLimitBytes,
		InputSliceFloorBytes:                usage.InputSliceFloorBytes,
		NoDataStagesAheadCarried:            usage.NoDataStagesAheadCarried, NoDataStagesAheadDiffers: usage.NoDataStagesAheadDiffers,
		NoDataStagesAheadDiscarded: usage.NoDataStagesAheadDiscarded, NoDataStagesAheadStopped: usage.NoDataStagesAheadStopped,
		NoDataStageAheadDiffersKeptOtherwise: usage.NoDataStageAheadDiffersKeptOtherwise,
		NoDataStageAheadDiffersCountMismatch: usage.NoDataStageAheadDiffersCountMismatch,
		NoDataStageAheadDiffersPresentAsOf:   usage.NoDataStageAheadDiffersPresentAsOf,
		NoDataGroupsStagedAhead:              usage.NoDataGroupsStagedAhead,
		RetainedInputBytes:                   usage.RetainedInputBytes, RetainedGapBytes: usage.RetainedGapBytes,
		RetainedOutputBytes:    usage.RetainedOutputBytes,
		RetainedStateBytes:     usage.RetainedStateBytes,
		RetainedInputPeakBytes: usage.RetainedInputPeakBytes, RetainedStatePeakBytes: usage.RetainedStatePeakBytes,
		StateMutationsLimit: usage.StateMutationsLimit, GapMutationsLimit: usage.GapMutationsLimit,
		EventsLimit: usage.EventsLimit, RetainedBytesLimit: usage.RetainedBytesLimit, SeriesLimit: usage.SeriesLimit,
		RetainedShareBytes: usage.RetainedShareBytes,
		Windows:            usage.Windows, WindowCeilingWindows: usage.WindowCeilingWindows,
		WindowCeilingRaisedWindows: usage.WindowCeilingRaisedWindows,
		WindowZeroBoundCutsInput:   usage.WindowZeroBoundCutsInput, WindowZeroBoundCutsGap: usage.WindowZeroBoundCutsGap,
		WindowZeroBoundCutsOutput: usage.WindowZeroBoundCutsOutput, WindowZeroBoundCutsState: usage.WindowZeroBoundCutsState,
		WindowOutsideClamped: usage.WindowOutsideClamped, SliceOthersClamped: usage.SliceOthersClamped,
	}
}

// slotTimingFacts is where the Slot's clock went, for its completion row.
func slotTimingFacts(timing execution.SlotTiming) *observability.SlotTimingFacts {
	return &observability.SlotTimingFacts{
		Slot: timing.Slot, Input: timing.Input, Preflight: timing.Preflight, Evaluate: timing.Evaluate,
		Apply: timing.Apply, ApplyWait: timing.ApplyWait, Land: timing.Land, ApplyOverlap: timing.ApplyOverlap,
		RecordIDs: timing.RecordIDs, Cut: timing.Cut, Merge: timing.Merge, Series: timing.Series,
		NoDataRead: timing.NoDataRead, NoDataWrite: timing.NoDataWrite, Unattributed: timing.Unattributed,
	}
}

// ReleaseControlLeader gives up the Control Leader lease this process holds,
// so the next leader is elected now rather than when the lease expires. It is
// called at shutdown only once every leader task has stopped; see Shutdown.
// Not holding the lease, or finding it no longer this process's, is not an
// error: there is nothing to give up.
func (runtime *productionPhaseTwoOwnership) ReleaseControlLeader(ctx context.Context) error {
	_, err := runtime.ReleaseHeldControlLeader(ctx)
	return err
}

// ReleaseHeldControlLeader is ReleaseControlLeader that also says whether
// this call is what gave the lease up, which is what a count of lease moves
// has to be taken from: a process that had already lost it moved nothing.
func (runtime *productionPhaseTwoOwnership) ReleaseHeldControlLeader(ctx context.Context) (bool, error) {
	if runtime == nil || runtime.dependencies.Store == nil {
		return false, nil
	}
	runtime.mu.Lock()
	authority := runtime.authority
	runtime.mu.Unlock()
	if authority.Fence.QueryGroup == "" {
		return false, nil
	}
	err := runtime.dependencies.Store.Release(ctx, authority.Fence)
	runtime.clearControlAuthority(authority)
	if errors.Is(err, ownership.ErrStaleFence) {
		return false, nil
	}
	return err == nil, err
}

// declinedEverywhereSamples is the round's declined-everywhere sample in the
// shape the round's line and the fleet snapshot carry: each decliner as
// worker:stage.
// capabilityHeldSamples is the round's capability-held Query Groups as the line and the page name them.
func capabilityHeldSamples(settlement scheduler.RoundSettlement) []observability.CapabilityHeldSample {
	if len(settlement.CapabilityHeldSample) == 0 {
		return nil
	}
	samples := make([]observability.CapabilityHeldSample, 0, len(settlement.CapabilityHeldSample))
	for _, held := range settlement.CapabilityHeldSample {
		samples = append(samples, observability.CapabilityHeldSample{QueryGroup: held.QueryGroup,
			Missing: append([]string(nil), held.Missing...)})
	}
	return samples
}

func declinedEverywhereSamples(settlement scheduler.RoundSettlement) []observability.DeclinedEverywhereSample {
	if len(settlement.DeclinedEverywhereSample) == 0 {
		return nil
	}
	samples := make([]observability.DeclinedEverywhereSample, 0, len(settlement.DeclinedEverywhereSample))
	for _, declined := range settlement.DeclinedEverywhereSample {
		sample := observability.DeclinedEverywhereSample{QueryGroup: declined.QueryGroup, Hops: declined.Hops}
		for _, stage := range declined.Stages {
			sample.Stages = append(sample.Stages, stage.Worker+":"+stage.Stage)
		}
		samples = append(samples, sample)
	}
	return samples
}

// inPlaceWaitFacts is the Slot's in-place readiness wait for its line; nil
// when it did not wait.
func inPlaceWaitFacts(wait *execution.InPlaceWaitFacts) *observability.InPlaceWaitFacts {
	if wait == nil {
		return nil
	}
	return &observability.InPlaceWaitFacts{Waits: wait.Waits, TotalMillis: wait.TotalMillis, LongestMillis: wait.LongestMillis,
		SentBeforeFirstWait: wait.SentBeforeFirstWait, BeforeAnySentMillis: wait.BeforeAnySentMillis,
		HeldInputBytes: wait.HeldInputBytes, HeldPreparedBytes: wait.HeldPreparedBytes}
}
