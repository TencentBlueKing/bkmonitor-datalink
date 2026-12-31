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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/evaluation"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// EarlyEvaluator judges a series' record early on the request its period's
// Slot evaluates it by (evaluation.Evaluator's JudgeEarly).
type EarlyEvaluator interface {
	JudgeEarly(ctx context.Context, request execution.EvaluationRequest, open []int64) (evaluation.EarlyJudgement, error)
}

// EarlyDelivery delivers an early point as its period's Slot is delivered
// the period (realtimeperiod.Source's DeliverEarly).
type EarlyDelivery interface {
	DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan,
		point realtimeperiod.EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error)
}

// EarlyFrozenPlans is the Slot that reads a group's period starting at
// periodStart, as its Runner would freeze it now: its evaluation time,
// contract and frozen Plan (realtimeperiod.FrozenPlanOfPeriod over the
// group's Runner). realtimeperiod.ErrPeriodSlotMoved when the Slot moved
// between the two reads of it.
type EarlyFrozenPlans func(ctx context.Context, queryGroup execution.QueryGroupIdentity, periodStart int64) (
	execution.EvaluationTime, execution.FrozenExecutionContractRef, access.FrozenPlan, error)

// EarlyJudgeConfig is what an early judge judges by: the evaluator, the
// delivery of a point, the Slot of its period, and the clock its effective
// time is decided at.
type EarlyJudgeConfig struct {
	Evaluator   EarlyEvaluator
	Delivery    EarlyDelivery
	FrozenPlans EarlyFrozenPlans
	// ObserveSlotRead hears how the Slot of each point's period was come by
	// (observability.RealtimeEarlySlotReadResults): read from the store, or
	// kept. A group's period is read about once a period, more often while
	// its Plans are frozen with revisions newer than its Slots' came with.
	// It does not tell a judge shown no contract from one shown them: a
	// group never shown one takes its first read as confirmed.
	ObserveSlotRead func(result string)
	// Now is the decision's clock; zero is time.Now.
	Now func() time.Time
}

// EarlyJudge judges a realtime point's record early on the request its
// period's Slot evaluates the series by (016 B5 4b): the point delivered as
// the Slot is delivered the period, its inputs built, its State and the
// group's markers read, its activation judged and its effective time
// decided by the code the Slot's stream builds, reads and decides by. It
// writes nothing: State and markers are read without a witness.
type EarlyJudge struct {
	coordinator *SlotExecutionCoordinator
	config      EarlyJudgeConfig

	mu sync.Mutex
	// frozen is the Slot of each group's period, read once a period: kept
	// while the period is the group's latest asked of, let go of as a later
	// one is, or as a Slot of the group is read with other revisions than it
	// (SlotContract).
	frozen map[execution.QueryGroupIdentity]earlyPeriodSlot
	// shown is the revisions of each group's latest Slot read (SlotContract),
	// and epoch how many times they changed: a period's Slot read with
	// others is kept unconfirmed, and one read as they changed not at all.
	// forgets is how many times a group was forgotten: a period's Slot read
	// as one was is not kept, whichever it was.
	shown   map[execution.QueryGroupIdentity]shownSlot
	epoch   map[execution.QueryGroupIdentity]uint64
	forgets uint64
	// consumed is which of each group's Plans consumed their pieces' sources,
	// read at most once a period, for a piece's points to be judged under
	// what its sources give it (takeUpPieceGaps). Kept past a Slot's commit
	// within the period: a Plan the Slot recorded as consumed had written its
	// own marker first, which a point reads afresh and finds newer than its
	// sources, or had no hole to carry.
	consumed map[execution.QueryGroupIdentity]earlyConsumed
}

// earlyConsumed is which of a group's Plans consumed their pieces' sources,
// as its Progress said them for the period of the Slot at at.
type earlyConsumed struct {
	at    execution.EvaluationTime
	plans map[execution.PlanKey]execution.EvaluationTime
}

// shownSlot is the revisions of a group's latest Slot read, and the Slot's
// evaluation time.
type shownSlot struct {
	revisions contractRevisions
	at        execution.EvaluationTime
}

// earlyUnconfirmedFor is how long a group's period's Slot read with other
// revisions than its Slot read last is shared by the group's points before
// it is read again, no Slot of the group having come with them: a group
// every series of which crosses as its strategy changes reads its store a
// few times a period, not once a series crossing.
const earlyUnconfirmedFor = 5 * time.Second

// contractRevisions is what of a frozen contract a group's Plans are frozen
// by beside its Slot: its snapshot, query and schedule revisions.
type contractRevisions struct {
	snapshot execution.SnapshotRevision
	query    execution.QueryRevision
	schedule execution.ScheduleRevision
}

func revisionsOf(contract execution.FrozenExecutionContractRef) contractRevisions {
	return contractRevisions{snapshot: contract.SnapshotRevision, query: contract.QueryRevision, schedule: contract.ScheduleRevision}
}

// SlotContract is shown a Slot of queryGroup's as it is read: its frozen
// contract (016 B6 section 7b). Read with other snapshot, query or schedule
// revisions than the Slot of the group's period kept, the group's Plans may
// be judged otherwise: the Slot kept is let go of, and the group's next
// point reads its period's Slot again. Until a Slot of the group is read
// with the revisions a period's Slot is read with, that read is not kept: a
// read made as the revisions changed may be of the ones before, and one of
// newer revisions than the group's Slots yet is read again each point until
// one of them is read with them. A Slot from before the latest one shown -
// a backlog taken over, an old window run again - is of revisions no newer
// than it, and of none of the period's: it changes nothing.
func (judge *EarlyJudge) SlotContract(queryGroup execution.QueryGroupIdentity, contract execution.FrozenExecutionContractRef) {
	revisions := revisionsOf(contract)
	judge.mu.Lock()
	defer judge.mu.Unlock()
	shown, read := judge.shown[queryGroup]
	if read && contract.Slot.EvaluationTime < shown.at {
		return
	}
	if !read || shown.revisions != revisions {
		judge.epoch[queryGroup]++
	}
	judge.shown[queryGroup] = shownSlot{revisions: revisions, at: contract.Slot.EvaluationTime}
	slot, kept := judge.frozen[queryGroup]
	switch {
	case !kept:
	case revisionsOf(slot.contract) != revisions:
		delete(judge.frozen, queryGroup)
	case !slot.confirmed:
		// Read with the revisions a Slot of the group has come with now.
		slot.confirmed = true
		judge.frozen[queryGroup] = slot
	}
}

// Forget lets go of what the judge keeps of queryGroup, a group let go
// of: its period's Slot and the revisions its Slots were read with, and a
// period's Slot read as it is.
func (judge *EarlyJudge) Forget(queryGroup execution.QueryGroupIdentity) {
	judge.mu.Lock()
	defer judge.mu.Unlock()
	judge.forgets++
	delete(judge.frozen, queryGroup)
	delete(judge.shown, queryGroup)
	delete(judge.epoch, queryGroup)
}

// earlyPeriodSlot is the Slot that reads one period of a group.
type earlyPeriodSlot struct {
	start    int64
	contract execution.FrozenExecutionContractRef
	plan     access.FrozenPlan
	// confirmed says it was read with the revisions the group's Slot read
	// last was, or before any was; unconfirmed, it is shared until until.
	confirmed bool
	until     time.Time
}

var _ realtimeperiod.EarlyJudge = (*EarlyJudge)(nil)

// NewEarlyJudge is coordinator's early judge: its ports are the ones the
// judgement reads by.
func NewEarlyJudge(coordinator *SlotExecutionCoordinator, config EarlyJudgeConfig) (*EarlyJudge, error) {
	if coordinator == nil || config.Evaluator == nil || config.Delivery == nil || config.FrozenPlans == nil {
		return nil, errors.New("alarmd worker: an early judge judges by its coordinator, evaluator, delivery and frozen Plans")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	return &EarlyJudge{coordinator: coordinator, config: config, frozen: make(map[execution.QueryGroupIdentity]earlyPeriodSlot),
		shown: make(map[execution.QueryGroupIdentity]shownSlot), epoch: make(map[execution.QueryGroupIdentity]uint64)}, nil
}

// earlyCandidate is one point of a batch on its way to its judgement: what
// its delivery gave of it, and its State once read.
type earlyCandidate struct {
	holding    uint64
	index      int
	read       *earlyRead
	due        execution.DuePlan
	inputs     []execution.SeriesEvaluationInputRequest
	bindings   []execution.NamedInputBinding
	completion execution.QueryExecutionCompletion
	item       execution.StatePreflightItem
	view       execution.RuntimeStateView
}

// JudgeEarly judges the points of requests, one group's of one period, each
// answered in its place. A Plan the period's Slot is not frozen with as the
// point was judged - another revision of its Levels' detection, not due, or
// the Slot moved - is plan_revised; an activation the Slot would write
// nothing under, or no event, activation_not_settled; a State that cannot be
// read, state_unread; a series the delivery admits no record of,
// not_admitted; one the Slot applied already, slot_applied; a result that
// turns on an open period, deferred_open_period. Anything else that cannot
// be judged is an error.
//
// What the points share is read once for them all, whatever their number: the
// period's Slot, its Plans' targets and groups, their activations, the
// group's markers and the effective time; and their States together, in the
// store's bounded batches. All of it is read afresh each call but the Slot
// (periodSlot) and what the group consumed (consumedOf): a change of an
// activation, a marker or a State is seen by the next batch.
func (judge *EarlyJudge) JudgeEarly(ctx context.Context, requests []realtimeperiod.EarlyRequest) []realtimeperiod.EarlyJudged {
	answers := make([]realtimeperiod.EarlyJudged, len(requests))
	if len(requests) == 0 {
		return answers
	}
	all := func(answer realtimeperiod.EarlyJudged) []realtimeperiod.EarlyJudged {
		for index := range answers {
			answers[index] = answer
		}
		return answers
	}
	first := requests[0].Point
	slot, err := judge.periodSlot(ctx, first.QueryGroup, first.PeriodStart)
	if errors.Is(err, realtimeperiod.ErrPeriodSlotMoved) {
		return all(earlyAnswer(observability.RealtimeEarlyPlanRevised))
	}
	if err != nil {
		return all(earlyUnjudged(observability.RealtimeEarlyCausePeriodSlot, err))
	}
	shared := &earlySharedReads{}
	var candidates []*earlyCandidate
	for index, request := range requests {
		candidate, answer := judge.deliverEarly(ctx, slot, request, shared)
		if candidate == nil {
			answers[index] = answer
			continue
		}
		candidate.index = index
		candidates = append(candidates, candidate)
	}
	candidates = judge.settledCandidates(ctx, candidates, shared, answers)
	candidates = judge.unappliedCandidates(ctx, candidates, answers)
	if len(candidates) == 0 {
		return answers
	}
	// Prepared as the Slot's stream prepares them as it begins, and judged
	// again at the decision as it judges them for each series.
	decision := judge.config.Now().Unix()
	effective, err := PrepareEffectiveTimeFacts(ctx, candidates[0].read.header, judge.coordinator.ports.EffectiveTime, decision)
	for _, candidate := range candidates {
		if err != nil {
			answers[candidate.index] = earlyUnjudged(observability.RealtimeEarlyCauseEffectiveTime,
				fmt.Errorf("alarmd worker: prepare an early point's EffectiveTime facts: %w", err))
			continue
		}
		answers[candidate.index] = judge.evaluateEarly(ctx, candidate, requests[candidate.index].Open, effective, decision, shared.gaps)
	}
	return answers
}

// earlyAnswer is a point written nothing for, for reason.
func earlyAnswer(reason string) realtimeperiod.EarlyJudged {
	return realtimeperiod.EarlyJudged{Verdict: realtimeperiod.EarlyVerdict{NotWritten: reason}}
}

// earlyUnjudged is a point the judgement's step cause failed for
// (realtimeperiod.EarlyStepFailed), which the writer counts the point under.
func earlyUnjudged(cause string, err error) realtimeperiod.EarlyJudged {
	return realtimeperiod.EarlyJudged{Err: realtimeperiod.EarlyStepFailed(cause, err)}
}

// deliverEarly delivers request's point as slot, its period's Slot, is
// delivered the period, and builds its inputs; nil, and how the point was
// answered, for one there is nothing to judge of.
func (judge *EarlyJudge) deliverEarly(ctx context.Context, slot earlyPeriodSlot, request realtimeperiod.EarlyRequest,
	shared *earlySharedReads) (*earlyCandidate, realtimeperiod.EarlyJudged) {
	point := request.Point
	read := &earlyRead{judge: judge, shared: shared, plan: point.Plan,
		series: execution.SeriesIdentityDigest(request.Record.DimensionIdentity.Digest)}
	completion, err := judge.config.Delivery.DeliverEarly(ctx, slot.contract, slot.plan, point, read)
	if err != nil {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseDelivery, err)
	}
	header := read.header
	due, found := duePlanOf(header.DuePlans, point.Plan)
	if !found {
		return nil, earlyAnswer(observability.RealtimeEarlyPlanRevised)
	}
	revision, err := realtimeperiod.HeldRevision(due.CompiledPlan)
	if err != nil {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseRevision, err)
	}
	if revision != point.Held.Revision {
		return nil, earlyAnswer(observability.RealtimeEarlyPlanRevised)
	}
	// No record of the series admitted - access leaves out a record its
	// targets or groups as resolved now do not take, and the period's Slot
	// writes nothing for it either. Its inputs would be built from the
	// completion's EMPTY templates alone, as a series absent from the
	// period's.
	if len(read.streamed) == 0 {
		return nil, earlyAnswer(observability.RealtimeEarlyNotAdmitted)
	}
	evaluationTime := header.Contract.Slot.EvaluationTime
	physical := classifiedPhysicalCompletions(completion.PhysicalQueries)
	completionBindings, err := checkedCompletionBindings(&read.prepared, evaluationTime, physical, completion.CompletionBindings, nil)
	if err != nil {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseBindings, err)
	}
	reader := seriesInputReader{prepared: &read.prepared, streamed: read.streamed, evaluation: evaluationTime, attemptNo: read.attemptNo}
	// Its streamed bindings whole against a query read short of whole are
	// not an exact set: the builder refuses them, the Slot having made them
	// PARTIAL as it settled them (complete).
	inputs, err := reader.seriesInputs(due, read.series, physical, completionBindings, completion.PhysicalQueries)
	if err != nil {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseInputs, err)
	}
	var bindings []execution.NamedInputBinding
	for _, input := range inputs {
		bindings = append(bindings, input.Inputs...)
	}
	if len(inputs) == 0 || len(primaryIncompleteIn(bindings)) != 0 {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseInputs,
			errors.New("alarmd worker: an early point's inputs are not whole"))
	}
	item, err := seriesStateItem(header.Contract, due, read.series, false)
	if err != nil {
		return nil, earlyUnjudged(observability.RealtimeEarlyCauseStateItem, err)
	}
	return &earlyCandidate{holding: point.Held.Holding, read: read, due: due, inputs: inputs, bindings: bindings, completion: completion, item: item}, realtimeperiod.EarlyJudged{}
}

// settledCandidates is the candidates whose Plan's activation lets its Slot
// write its events, the group's markers they were judged against left in
// shared; the others answered.
func (judge *EarlyJudge) settledCandidates(ctx context.Context, candidates []*earlyCandidate, shared *earlySharedReads,
	answers []realtimeperiod.EarlyJudged) []*earlyCandidate {
	if len(candidates) == 0 {
		return nil
	}
	var plans []execution.DuePlan
	asked := make(map[execution.PlanKey]bool)
	for _, candidate := range candidates {
		if key := candidate.due.Key(); !asked[key] {
			asked[key] = true
			plans = append(plans, candidate.due)
		}
	}
	settlement, err := judge.activationSettled(ctx, candidates[0].read.header, plans)
	shared.gaps = settlement.gaps
	var settled []*earlyCandidate
	for _, candidate := range candidates {
		switch {
		case err != nil:
			answers[candidate.index] = earlyUnjudged(observability.RealtimeEarlyCauseActivation, err)
		case !settlement.settled[candidate.due.Key()]:
			answers[candidate.index] = earlyAnswer(observability.RealtimeEarlyActivationNotSettled)
		default:
			settled = append(settled, candidate)
		}
	}
	return settled
}

// unappliedCandidates is the candidates whose State was read and their
// period's Slot has not applied, their State on them; the others answered.
func (judge *EarlyJudge) unappliedCandidates(ctx context.Context, candidates []*earlyCandidate,
	answers []realtimeperiod.EarlyJudged) []*earlyCandidate {
	if len(candidates) == 0 {
		return nil
	}
	request := execution.StatePreflightRequest{Contract: candidates[0].read.header.Contract, Unwitnessed: true}
	itemOf := make(map[execution.StateKeyIdentity]int, len(candidates))
	for _, candidate := range candidates {
		// Two points of one series and Plan - its group let go of and held
		// again between them - read one State.
		if _, asked := itemOf[candidate.item.Identity]; !asked {
			itemOf[candidate.item.Identity] = len(request.Items)
			request.Items = append(request.Items, candidate.item)
		}
	}
	loaded, err := judge.coordinator.ports.State.LoadRuntime(ctx, request)
	if err == nil {
		loaded, err = execution.ClassifyStatePreflight(request, loaded)
	}
	var unapplied []*earlyCandidate
	for _, candidate := range candidates {
		if err != nil {
			answers[candidate.index] = earlyAnswer(observability.RealtimeEarlyStateUnread)
			continue
		}
		view := loaded.Items[itemOf[candidate.item.Identity]]
		if view.Status == execution.StateRetryableIO || view.Status == execution.StateDeterministicInvalid {
			answers[candidate.index] = earlyAnswer(observability.RealtimeEarlyStateUnread)
			continue
		}
		candidate.view, _ = carryHistory(candidate.due, view)
		if execution.SupersededBy(candidate.view.PersistedApplyVersion, candidate.item.ApplyVersion) ||
			candidate.view.VersionComparison == execution.ApplyVersionEqual {
			// The period's Slot applied the series already, and wrote its event.
			answers[candidate.index] = earlyAnswer(observability.RealtimeEarlySlotApplied)
			continue
		}
		unapplied = append(unapplied, candidate)
	}
	return unapplied
}

// evaluateEarly evaluates candidate for every way the periods in open may
// close, on the request its period's Slot evaluates the series by.
func (judge *EarlyJudge) evaluateEarly(ctx context.Context, candidate *earlyCandidate, open []int64,
	effective map[execution.ConsumerRef]strategy.EffectiveTimeFact, decision int64, gaps execution.GapLoadResult) realtimeperiod.EarlyJudged {
	evaluationHeader, _, err := seriesEvaluationHeader(ctx, candidate.read.header, judge.coordinator.ports.EffectiveTime, effective, decision,
		[]execution.StatePreflightItem{candidate.item}, candidate.inputs[0].Kind)
	if err != nil {
		return earlyUnjudged(observability.RealtimeEarlyCauseEvaluation, err)
	}
	for _, binding := range candidate.bindings {
		if binding.Dataset != nil {
			if _, err := binding.Dataset.MaterializeRecordIDs(); err != nil {
				return earlyUnjudged(observability.RealtimeEarlyCauseEvaluation,
					fmt.Errorf("alarmd worker: derive an early point's record ids: %w", err))
			}
		}
	}
	evaluated := seriesRequest(evaluationHeader, candidate.inputs,
		execution.StatePreflightResult{Items: []execution.RuntimeStateView{candidate.view}}, gaps, candidate.read.hostOverlay,
		primaryNamedOutputs(completionNamedOutputs(candidate.completion), candidate.inputs))
	judged, err := judge.config.Evaluator.JudgeEarly(ctx, evaluated, openNotCommitted(open, candidate.view))
	if err != nil {
		return earlyUnjudged(observability.RealtimeEarlyCauseEvaluation, err)
	}
	switch judged.Result {
	case evaluation.EarlyAbnormal:
		event, err := earlyAbnormalEvent(judged.Plan)
		if err != nil {
			return earlyUnjudged(observability.RealtimeEarlyCauseEvent, err)
		}
		verdict := realtimeperiod.EarlyVerdict{Event: &event, Ordered: event.DedupeMD5 != "" && planWireFormat(candidate.due) == contract.WireFormatStandardRawEvent}
		// Equality of the new results doesn't prove that an earlier low
		// cannot reset this fingerprint. A mixed event bypasses the pure
		// recovery gate, so a negative lookup cannot exclude it.
		// A cold holder can now confirm a prior high against a fresh
		// search, even if the process had cached a stable negative.
		if verdict.Ordered && len(open) == 1 && candidate.due.CompiledPlan.Levels().Len() == 1 && !priorHigh(candidate.view) {
			if gate, ok := judge.coordinator.ports.OpenAlerts.(interface {
				RecoveryExcluded(uint64, string, string, string, time.Time) bool
			}); ok {
				spec := candidate.due.ScheduleSpec
				prior := int64(evaluationHeader.Contract.Slot.EvaluationTime) - spec.EvaluationIntervalSeconds
				verdict.NoRecovery = gate.RecoveryExcluded(candidate.holding, event.TenantID, event.PlanRef.StrategyID, event.DedupeMD5, time.Unix(prior+spec.CompletionOffsetSeconds(), 0))
			}
		}
		return realtimeperiod.EarlyJudged{Verdict: verdict}
	case evaluation.EarlyDeferredOpenPeriod:
		return earlyAnswer(observability.RealtimeEarlyDeferredOpenPeriod)
	case evaluation.EarlyNotAbnormal:
		return earlyAnswer(observability.RealtimeEarlyNotAbnormal)
	default:
		return earlyUnjudged(observability.RealtimeEarlyCauseEvaluation,
			fmt.Errorf("alarmd worker: an early judgement came to %q", judged.Result))
	}
}

// periodSlot is the Slot that reads the group's period starting at start:
// read once a period, the group's latest asked of kept.
func (judge *EarlyJudge) periodSlot(ctx context.Context, queryGroup execution.QueryGroupIdentity, start int64) (earlyPeriodSlot, error) {
	now := judge.config.Now()
	judge.mu.Lock()
	slot, kept := judge.frozen[queryGroup]
	epoch, forgets := judge.epoch[queryGroup], judge.forgets
	judge.mu.Unlock()
	if kept && slot.start == start && (slot.confirmed || now.Before(slot.until)) {
		judge.observeSlotRead(observability.RealtimeEarlySlotKept)
		return slot, nil
	}
	judge.observeSlotRead(observability.RealtimeEarlySlotRead)
	_, contractRef, frozen, err := judge.config.FrozenPlans(ctx, queryGroup, start)
	if err != nil {
		return earlyPeriodSlot{}, err
	}
	slot = earlyPeriodSlot{start: start, contract: contractRef, plan: frozen}
	judge.mu.Lock()
	defer judge.mu.Unlock()
	// Read as a Slot of the group came with other revisions: perhaps of the
	// ones before, and not kept.
	if judge.epoch[queryGroup] != epoch || judge.forgets != forgets {
		return slot, nil
	}
	shown, read := judge.shown[queryGroup]
	slot.confirmed = !read || shown.revisions == revisionsOf(contractRef)
	if !slot.confirmed {
		slot.until = now.Add(earlyUnconfirmedFor)
	}
	if kept := judge.frozen[queryGroup]; kept.start <= start {
		judge.frozen[queryGroup] = slot
	}
	return slot, nil
}

func (judge *EarlyJudge) observeSlotRead(result string) {
	if judge.config.ObserveSlotRead != nil {
		judge.config.ObserveSlotRead(result)
	}
}

// earlySettlement is the Plans whose activation lets their Slot write them
// and their events, with the group's markers they were judged against.
type earlySettlement struct {
	settled map[execution.PlanKey]bool
	gaps    execution.GapLoadResult
}

// activationSettled judges the activations of plans as the Slot does before
// it writes (readSlotActivations, judgeForced): an activation moved from the
// one frozen writes nothing; one forcing the Plan to warm up, short of its
// marker, writes no event. No forced Plan is judged first-seen: that reads
// the State of every series of the Plan (firstSeenPrepass), which one point
// cannot; a Plan the Slot would judge first-seen only goes without its
// early event, and none is written wrongly. The markers are the group's,
// read without a witness, as the Slot's stream reads them (loadGaps). Each
// Plan is settled or not of its own.
func (judge *EarlyJudge) activationSettled(ctx context.Context, header execution.InternalExecutionHeader,
	plans []execution.DuePlan) (earlySettlement, error) {
	activations, err := judge.coordinator.loadActivations(ctx, duePlanActivationRequest(header.Contract, plans))
	if err != nil {
		return earlySettlement{}, err
	}
	changed, _ := changedDuePlanActivations(plans, activations)
	var standing []execution.DuePlan
	for _, due := range plans {
		if _, moved := changed[due.Key()]; !moved {
			standing = append(standing, due)
		}
	}
	if len(standing) == 0 {
		return earlySettlement{}, nil
	}
	items, err := gapPreflightForHeader(header)
	if err != nil {
		return earlySettlement{}, err
	}
	gapRequest := execution.GapLoadRequest{Contract: header.Contract, Items: items}
	gaps, err := judge.coordinator.ports.GapGuard.LoadGaps(ctx, gapRequest)
	if err == nil {
		err = execution.ValidateGapLoad(gapRequest, gaps)
	}
	if err != nil {
		return earlySettlement{}, err
	}
	// A piece's point stands under what its sources give it, as the Slot's
	// stream has it (loadGaps); the judgment reads, and records nothing.
	// Its reads are the Slot's to count, not the judgment's: each batch
	// reads them again.
	if gaps, err = takeUpPieceGaps(ctx, header.Contract, standing, items, gaps, pieceSourceReads{
		consumed: judge.consumedOf(header.Contract.Slot), load: judge.coordinator.ports.GapGuard.LoadGaps,
		progress: judge.sourceProgress, now: judge.config.Now}); err != nil {
		return earlySettlement{}, err
	}
	forced := unsatisfiedForcedWarmingActivations(activations, gaps, changed)
	still, _ := firstSeenActivations(forced, gaps, nil)
	settlement := earlySettlement{settled: make(map[execution.PlanKey]bool, len(standing)), gaps: gaps}
	for _, due := range standing {
		// A piece waiting for its sources to settle writes no early event: the
		// point is its Slot's to judge once they do.
		if marker, found := gaps.Find(due.GapIdentity()); found && marker.Status == execution.GapUnavailable &&
			marker.ReasonCode == execution.ReasonCode(contract.ReasonPieceSourceUnsettled) {
			continue
		}
		if _, warming := still.Find(due.Key()); !warming {
			settlement.settled[due.Key()] = true
		}
	}
	return settlement, nil
}

// duePlanOf is the due Plan of identity among plans.
func duePlanOf(plans []execution.DuePlan, identity execution.PlanIdentity) (execution.DuePlan, bool) {
	for _, due := range plans {
		if due.Identity == identity {
			return due, true
		}
	}
	return execution.DuePlan{}, false
}

// completionNamedOutputs is a completion's named-output tables by query, as
// the Slot keeps them (complete).
func completionNamedOutputs(completion execution.QueryExecutionCompletion) map[execution.PhysicalQueryDigest]*execution.NamedOutputRecords {
	var tables map[execution.PhysicalQueryDigest]*execution.NamedOutputRecords
	for _, query := range completion.PhysicalQueries {
		if query.NamedOutputs != nil {
			if tables == nil {
				tables = make(map[execution.PhysicalQueryDigest]*execution.NamedOutputRecords)
			}
			tables[query.PhysicalQuery] = query.NamedOutputs
		}
	}
	return tables
}

// openNotCommitted is open less the periods the series' State holds a
// point of: committed since the writer asked.
func openNotCommitted(open []int64, view execution.RuntimeStateView) []int64 {
	var still []int64
	for _, start := range open {
		committed := false
		for _, point := range view.History {
			committed = committed || point.SourceTime == start
		}
		if !committed {
			still = append(still, start)
		}
	}
	return still
}

// earlyAbnormalEvent is the one ABNORMAL event an early judgement wrote.
func earlyAbnormalEvent(plan execution.PlanEvaluationResult) (contract.TriggerEventV1, error) {
	var found []contract.TriggerEventV1
	for _, state := range plan.StateResults {
		for _, event := range state.Events {
			if event.EventKind == contract.TriggerEventAbnormal {
				found = append(found, event)
			}
		}
	}
	if len(found) != 1 {
		return contract.TriggerEventV1{}, fmt.Errorf("alarmd worker: an early judgement wrote %d ABNORMAL events", len(found))
	}
	return found[0], nil
}

// earlySharedReads is what a batch's points read once between them: their
// Plans' targets and groups as resolved for the first delivered, and the
// group's markers.
type earlySharedReads struct {
	resolved    bool
	targets     execution.TargetMemberships
	scopeGroups execution.ScopeGroupMemberships
	gaps        execution.GapLoadResult
}

// earlyRead is the delivery of an early point, as the Slot's stream takes
// its period's (Begin, ConsumeSeries): the header and its named-input
// index, its Plans' targets and groups resolved, and the bindings of the
// point's series streamed.
type earlyRead struct {
	judge       *EarlyJudge
	shared      *earlySharedReads
	plan        execution.PlanIdentity
	series      execution.SeriesIdentityDigest
	began       bool
	header      execution.InternalExecutionHeader
	prepared    preparedNamedInputIndex
	streamed    map[streamedInputKey]streamedInput
	attemptNo   uint32
	hostOverlay map[string]json.RawMessage
}

func (read *earlyRead) Begin(ctx context.Context, header execution.InternalExecutionHeader) error {
	if read.began {
		return errors.New("alarmd worker: an early point's delivery began more than once")
	}
	prepared, err := namedInputIndexOf(header)
	if err != nil {
		return err
	}
	read.began, read.header, read.prepared = true, header, prepared
	if shared := read.shared; !shared.resolved {
		ports := read.judge.coordinator.ports
		shared.targets = targetMemberships(resolvedTargetPlans(ctx, ports.Targets, header, nil))
		shared.scopeGroups = resolvedScopeGroups(ctx, ports.ScopeGroups, header, nil)
		shared.resolved = true
	}
	read.streamed = make(map[streamedInputKey]streamedInput)
	return nil
}

func (read *earlyRead) ConsumeSeries(_ context.Context, batch execution.SeriesExecutionBatch) error {
	if !read.began {
		return errors.New("alarmd worker: an early point's series came before its delivery began")
	}
	series, err := validSeriesBatch(&read.prepared, read.header.Contract.Slot.EvaluationTime, batch)
	if err != nil {
		return fmt.Errorf("alarmd worker: invalid series batch: %w", err)
	}
	if series != read.series {
		return nil
	}
	for _, binding := range batch.Inputs {
		key := streamedInputKey{consumer: binding.Consumer, series: series, requirement: binding.RequirementID}
		if _, duplicate := read.streamed[key]; duplicate {
			return errors.New("alarmd worker: an early point's series repeats a named input")
		}
		shared := binding
		read.streamed[key] = streamedInput{shared: &shared, dataset: binding.Dataset, view: binding.View}
		read.attemptNo = binding.Provenance.AttemptNo
		if binding.Consumer.Plan == read.plan &&
			(binding.Role == execution.InputRolePrimary || binding.Role == execution.InputRoleMultiDetectInput) {
			if overlay := batch.HostOverlays[read.plan]; overlay != nil {
				read.hostOverlay = overlay
			}
		}
	}
	return nil
}

func (read *earlyRead) ResolvedTargets() execution.TargetMemberships { return read.shared.targets }

func (read *earlyRead) ResolvedScopeGroups() execution.ScopeGroupMemberships {
	return read.shared.scopeGroups
}

// consumedOf reads which of slot's group's Plans consumed their pieces'
// sources, from its Progress, once for slot's period.
func (judge *EarlyJudge) consumedOf(slot execution.SlotIdentity) consumedReader {
	return func(ctx context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
		judge.mu.Lock()
		cached, read := judge.consumed[slot.QueryGroup]
		judge.mu.Unlock()
		if read && cached.at == slot.EvaluationTime {
			return cached.plans, nil
		}
		load, err := judge.coordinator.ports.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: slot.QueryGroup})
		if err != nil {
			return nil, err
		}
		plans := make(map[execution.PlanKey]execution.EvaluationTime)
		if load.Progress != nil {
			for _, plan := range load.Progress.SourcesConsumed {
				plans[plan.Plan] = plan.From
			}
		}
		judge.mu.Lock()
		if judge.consumed == nil {
			judge.consumed = make(map[execution.QueryGroupIdentity]earlyConsumed)
		}
		judge.consumed[slot.QueryGroup] = earlyConsumed{at: slot.EvaluationTime, plans: plans}
		judge.mu.Unlock()
		return plans, nil
	}
}

// sourceProgress reads a source group's Progress, for a piece's point to know
// whether its sources settled.
func (judge *EarlyJudge) sourceProgress(ctx context.Context, group execution.QueryGroupIdentity) (execution.ProgressLoadResult, error) {
	return judge.coordinator.ports.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: group})
}
