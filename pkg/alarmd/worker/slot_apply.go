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
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/segment"
)

// slotApply is what one attempt carries across the writes of a Slot: the
// activation facts read before the first write, and what the Plans' writes
// have decided for the completion so far.
//
// The writes are the same steps whether the Slot is applied whole or window
// by window (windowed_apply.go): a Plan's open statement before its events, its
// events acknowledged before its State, its clear after its State, and the
// no-data memory, the activation recheck and Progress after every Plan. A
// Slot that fits one window runs all of them inside one Sequence
// (finalizeSummarized), Plan by Plan, as it always has; a Slot cut into
// windows runs its head, each window and its tail as Sequences of their own.
// Keeping the steps here is what keeps the two from drifting apart.
type slotApply struct {
	waitingForAlerts bool
	announced        bool
	coordinator      *SlotExecutionCoordinator
	request          execution.SlotExecutionRequest
	header           execution.InternalExecutionHeader
	loadedGaps       execution.GapLoadResult

	activationRequest  execution.PlanActivationRequest
	guardActivations   execution.PlanActivationResult
	changedPlans       map[execution.PlanKey]struct{}
	changedActivations execution.PlanActivationResult
	firstSeen          map[execution.PlanKey]execution.PlanActivationFact
	// forced is the Plans this Slot forces to warm up, as read before
	// judgeForced splits off the first-seen ones.
	forced execution.PlanActivationResult

	retryPendingReason execution.ReasonCode
	// outputAway is that a Plan's events were not written for the output's
	// sake (SlotExecutionResult.OutputAway).
	outputAway bool
	// earlyWritten is the ABNORMAL events each Plan whose output was
	// written wrote, by record id (noteWrittenAbnormal).
	earlyWritten map[execution.PlanIdentity]map[string]string
	// earlyResumed is the Plans that resumed series an earlier attempt
	// applied (noteResumed).
	earlyResumed map[execution.PlanIdentity]bool
	// deterministicTerminalReason is the first deterministic refusal that
	// ends a Plan by name: a State admission that will not take its writes,
	// or an output the sink will not write. Either finishes the Slot as
	// TERMINAL with that name; the other Plans run, and Progress advances by
	// the rule every terminal completion follows. Neither waits on anything,
	// so neither is retried.
	deterministicTerminalReason execution.ReasonCode
	// attemptCensus is this attempt's census, shared with the Slot's
	// census sink (registerSlotApply).
	*attemptCensus
	// withheldNoData is the Plans whose output did not all land this
	// attempt. Their no-data memory is not applied: the memory follows the
	// output exactly as State does (output acknowledged, then State and
	// memory, then Progress), and the round that decides them again has to
	// decide from the memory the unsent decision started from. Applied
	// anyway, a closing NORMAL that deletes a group would be gone for good -
	// the next round finds no group and says nothing, and the alert stays
	// open.
	withheldNoData map[execution.PlanIdentity]struct{}
	// gapStated is the Plans that stated a marker of their own this attempt,
	// written now or by an earlier attempt of the Slot (noteGapStated): what
	// a Plan that took up a hole from its piece's sources has to have done
	// before it has consumed them (sourcesFact).
	gapStated map[execution.PlanIdentity]struct{}
	// keys is every State key this Slot has asked the store to write or
	// renew, held for a Slot applied window by window (slotStateKeys); nil
	// for a Slot applied whole.
	keys slotStateKeys
	// shadow is this attempt's shadow of its Plans' stable segments, folded
	// once its Progress is written; nil for a supplement or a probe.
	shadow *segmentShadowRound
}

// attemptCensus is what one attempt's census is reported from, counts only:
// the Slot's census sink holds it, and nothing else of the attempt.
type attemptCensus struct {
	// frozenRenewals is one reading per Slot rather than per Plan: the
	// question is how many of this Slot's keys were read and not written,
	// and a Plan is not a population anyone reads that against.
	frozenRenewals observability.FrozenStateRenewalFacts
	// written is how many State keys this attempt's applies wrote, for the
	// census the frozen renewals are read against.
	written int
	// censused is set once this attempt's census is reported, by its
	// completion or, for an attempt that failed, by the Slot's end
	// (settleSlotCensus): one report per attempt, whichever way it ended.
	censused bool
}

// slotCensusSink is the censuses of one Slot execution's attempts, for the
// Slot's end to report any that did not complete: an attempt that fails
// returns before its completion, and its census - the series it admitted,
// and the ones of them it wrote before it failed - would otherwise go
// unreported.
//
// It is on the Slot's context, and holds the counts alone: a context kept
// past the Slot - a child of it never cancelled stays among its runner's
// children - keeps what the sink holds, and an attempt's State keys, the
// identities of every series it wrote, are a Slot's worth of memory. The
// Slot's end empties it.
type slotCensusSink struct{ attempts []*attemptCensus }

type slotCensusSinkKey struct{}

func withSlotCensusSink(ctx context.Context) (context.Context, *slotCensusSink) {
	sink := &slotCensusSink{}
	return context.WithValue(ctx, slotCensusSinkKey{}, sink), sink
}

func registerSlotApply(ctx context.Context, apply *slotApply) {
	if sink, _ := ctx.Value(slotCensusSinkKey{}).(*slotCensusSink); sink != nil {
		sink.attempts = append(sink.attempts, apply.attemptCensus)
	}
}

// settledCensus is the attempt's census as reported: where its series went
// (census), and the mutations it admitted by class with those of them it did
// not write. On an attempt that failed (failed), what the named exits leave
// is the failure's, slot_failed. On one that completed every admitted
// mutation left by a named exit, and any rest is unaccounted, with a line of
// its own: the reading then holds, and its gap is named rather than folded
// into another reason. More counted than admitted, on either, is unaccounted
// too, by the difference: the reading cannot hold then - the census itself
// counted wrong - and the line says so.
func (apply *slotApply) settledCensus(ctx context.Context, census seriesCensus, failed bool) observability.FrozenStateRenewalFacts {
	return apply.attemptCensus.settled(ctx, apply.coordinator, apply.request.Operation, census, failed)
}

func (attempt *attemptCensus) settled(ctx context.Context, coordinator *SlotExecutionCoordinator, operation execution.Operation,
	census seriesCensus, failed bool) observability.FrozenStateRenewalFacts {
	attempt.censused = true
	facts := attempt.frozenRenewals
	facts.CloneSeriesWrites()
	facts.RecordCensus(census.Due, census.Read, census.Written)
	rest := facts.Admitted() - int64(census.Written) - facts.NotWrittenTotal()
	switch {
	case rest > 0 && failed:
		facts.RecordNotWritten(observability.StateNotWrittenSlotFailed, int(rest))
	case rest != 0:
		facts.RecordNotWritten(observability.StateNotWrittenUnaccounted, int(max(rest, -rest)))
		coordinator.emitObservation(ctx, observability.Observation{
			Component: observability.ComponentState, Stage: observability.StageFrozenStateRenewed,
			Operation: observability.Operation(operation),
			Err: fmt.Errorf("alarmd worker: State census unaccounted: admitted %d, written %d, not written %d",
				facts.Admitted(), census.Written, facts.NotWrittenTotal()-max(rest, -rest)),
		})
	}
	return facts
}

// settleSlotCensus reports the census of every attempt of the Slot that did
// not reach its completion: what it wrote before it failed counts as written,
// the rest it admitted as slot_failed.
func (coordinator *SlotExecutionCoordinator) settleSlotCensus(ctx context.Context, operation execution.Operation,
	sink *slotCensusSink, census seriesCensus) {
	attempts := sink.attempts
	sink.attempts = nil
	for _, attempt := range attempts {
		if attempt.censused {
			continue
		}
		failed := census
		failed.Written += attempt.written
		coordinator.observeFrozenStateRenewal(ctx, operation, attempt.settled(ctx, coordinator, operation, failed, true))
	}
}

// seriesClassLabel and seriesKindLabel are a series' class and kind as the
// census counts them.
func seriesClassLabel(class execution.SeriesClass) observability.StateSeriesClass {
	return observability.StateSeriesClass(class.String())
}

func seriesKindLabel(noData bool) observability.StateSeriesKind {
	if noData {
		return observability.StateSeriesNoData
	}
	return observability.StateSeriesReal
}

// beginSlotApply reads the activation facts the Slot's writes are guarded by
// and judges its forced Plans with unseen, as the Slot's judging says
// (firstSeenJudgingFrom). It returns false when the facts could not be read,
// which the caller answers with an activation retry before anything is
// written.
func (coordinator *SlotExecutionCoordinator) beginSlotApply(
	ctx context.Context,
	request execution.SlotExecutionRequest,
	header execution.InternalExecutionHeader,
	loadedGaps execution.GapLoadResult,
	unseen map[execution.PlanKey]struct{},
) (*slotApply, bool) {
	apply, read := coordinator.readSlotActivations(ctx, request, header, loadedGaps)
	if !read {
		return nil, false
	}
	apply.judgeForced(unseen, firstSeenJudgingFrom(ctx))
	return apply, true
}

// readSlotActivations reads the activation facts and the Plans the Slot
// forces to warm up, leaving them unjudged: whether a forced Plan is
// first-seen waits on unseen (judgeForced), which a Slot applied window by
// window learns between the two (firstSeenPrepass).
func (coordinator *SlotExecutionCoordinator) readSlotActivations(
	ctx context.Context,
	request execution.SlotExecutionRequest,
	header execution.InternalExecutionHeader,
	loadedGaps execution.GapLoadResult,
) (*slotApply, bool) {
	activationRequest := duePlanActivationRequest(request.Contract, header.DuePlans)
	guardActivations, err := coordinator.loadActivations(ctx, activationRequest)
	if err != nil {
		return nil, false
	}
	changedPlans, changedActivations := changedDuePlanActivations(header.DuePlans, guardActivations)
	apply := &slotApply{
		coordinator: coordinator, request: request, header: header, loadedGaps: loadedGaps,
		activationRequest: activationRequest, guardActivations: guardActivations,
		changedPlans: changedPlans, changedActivations: changedActivations,
		forced:         unsatisfiedForcedWarmingActivations(guardActivations, loadedGaps, changedPlans),
		withheldNoData: make(map[execution.PlanIdentity]struct{}),
		attemptCensus:  &attemptCensus{},
		shadow:         newSegmentShadowRound(request, segmentsOf(ctx)),
	}
	registerSlotApply(ctx, apply)
	return apply, true
}

// judgeForced splits the forced Plans into the first-seen ones and the ones
// still warmed up, which join the changed Plans.
//
// A Plan forced to warm up is one Plan of this Slot, not the Slot. Its
// WARMING marker is written at this Slot's ApplyVersion, and the Gap store
// takes one write per version: evaluating under the marker would advance it
// with a second write at the same version, which the store refuses as a
// conflict on every retry until the Slot ages out. So the Plan writes nothing
// else here and warms from the next Slot, whose version is newer than the
// marker's. The other Plans write as they would: the forced one joins the
// changed Plans, skipped by every write, and its marker is written by the
// protection path after their writes, as a changed Plan's is. A retry of the
// Slot finds the marker at the Slot's own version and still skips the Plan
// (unsatisfiedForcedWarmingActivations), under the word the marker was
// written with (classifyActivationChange).
//
// A forced Plan the Slot found nothing of from before it never ran under its
// generation: it is not warmed up (first_seen.go). A Slot read in slices
// judges none first-seen: every forced Plan warms up. judging, when the Slot
// judges at all, keeps the verdict of each Plan that could be first-seen.
func (apply *slotApply) judgeForced(unseen map[execution.PlanKey]struct{}, judging *firstSeenJudging) {
	if judging != nil && judging.sliced {
		unseen = nil
	}
	forced, firstSeen := firstSeenActivations(apply.forced, apply.loadedGaps, unseen)
	if judging != nil {
		judging.verdicts = [firstSeenVerdicts]uint64{}
		for _, candidate := range firstSeenCandidates(apply.forced, apply.loadedGaps) {
			_, judged := firstSeen[candidate.Key()]
			switch {
			case judging.sliced:
				judging.verdicts[firstSeenSlicedRead]++
			case judged:
				judging.verdicts[firstSeenJudged]++
			default:
				judging.verdicts[firstSeenRanBefore]++
			}
		}
	}
	for _, fact := range forced.Facts {
		// A Plan already among the changed ones is not listed twice.
		if _, already := apply.changedPlans[fact.Key()]; already {
			continue
		}
		apply.changedPlans[fact.Key()] = struct{}{}
		apply.changedActivations.Facts = append(apply.changedActivations.Facts, fact)
	}
	apply.firstSeen = firstSeen
}

// changed reports whether the Plan writes nothing this attempt because its
// activation moved under the Slot, or the Slot forces it to warm up.
func (apply *slotApply) changed(due execution.DuePlan) bool {
	_, changed := apply.changedPlans[due.Key()]
	return changed
}

// planGapsBefore writes what a Plan says about its marker before any of its
// events: a first-seen Plan's judgement, and its open statement. It filters
// the Plan's two guard lists to what this attempt has still to write, in
// place, and returns what its markers live for, read only when it has any.
func (apply *slotApply) planGapsBefore(
	ctx context.Context, due execution.DuePlan, planResult *execution.PlanEvaluationResult,
) (execution.GenerationRetention, error) {
	coordinator, request := apply.coordinator, apply.request
	// Whether the Plan states a marker of its own this Slot, asked before the
	// lists are cut to what is still to write: what an earlier attempt wrote
	// was stated too. A Plan withheld below writes no clear, and consumes
	// nothing either way (sourcesFact).
	stated := len(planResult.GuardBeforeEvents)+len(planResult.GuardAfterState) > 0
	// The first statement the Plan writes carries every hole it took up from
	// its piece's sources (openTakenUpScopes): the one before its events, or
	// its clear where it has none.
	var err error
	if len(planResult.GuardBeforeEvents) > 0 {
		planResult.GuardBeforeEvents, err = apply.openTakenUpScopes(due, planResult.GuardBeforeEvents)
	} else {
		planResult.GuardAfterState, err = apply.openTakenUpScopes(due, planResult.GuardAfterState)
	}
	if err != nil {
		return execution.GenerationRetention{}, err
	}
	// A first-seen Plan's judgement is recorded before anything of it is
	// written, so a retry finds it whatever the attempt got to. A Plan
	// whose evaluation writes a marker of its own this Slot has its
	// record in that one: a second write at the same version would be a
	// conflict.
	if len(planResult.GuardBeforeEvents) == 0 && len(planResult.GuardAfterState) == 0 {
		if err := apply.firstSeenMarker(ctx, due, GapSiteBeforeEvents); err != nil {
			return execution.GenerationRetention{}, err
		}
	}
	var gapRetention execution.GenerationRetention
	if len(planResult.GuardBeforeEvents) > 0 || len(planResult.GuardAfterState) > 0 {
		var err error
		if gapRetention, err = generationRetentionOf(due); err != nil {
			return execution.GenerationRetention{}, err
		}
	}
	// Gap statements commit independently from series State. This also
	// covers retries whose query became partial or exceeded its budget,
	// which never enter the evaluator.
	planResult.GuardBeforeEvents = uncommittedGapMutations(apply.loadedGaps, planResult.GuardBeforeEvents)
	planResult.GuardAfterState = uncommittedGapMutations(apply.loadedGaps, planResult.GuardAfterState)
	// Recorded, not refused, and read here because this is the first place
	// the Slot's whole evaluation is in hand: the contract's rule that one
	// Plan carries one gap statement per Slot is checked on each series
	// batch's result, and the accumulation across batches can assemble a
	// shape no batch produced. Measuring it before changing anything on
	// its account is deliberate - the shape has to be counted before a
	// merge rule is written for it, and refusing here would turn a Slot
	// the retry recovers into one that does not run.
	coordinator.observeDuplicatedGapStatements(ctx, request, *planResult)
	if err := coordinator.applyGap(ctx, request.Operation, request.Contract, planResult.GuardBeforeEvents, gapRetention, GapSiteBeforeEvents); err != nil {
		return execution.GenerationRetention{}, err
	}
	if stated {
		apply.noteGapStated(due.Identity)
	}
	return gapRetention, nil
}

// firstSeenMarker writes, for a Plan this Slot judged first-seen, the marker
// recording that it ran (satisfiedMarker); nothing for any other Plan. The
// caller has made sure the Plan writes no other marker this Slot: a second
// write at the same version is a conflict.
func (apply *slotApply) firstSeenMarker(ctx context.Context, due execution.DuePlan, site string) error {
	fact, first := apply.firstSeen[due.Key()]
	if !first {
		return nil
	}
	marker, err := satisfiedMarker(apply.request.Contract, fact)
	if err != nil {
		return err
	}
	retention, err := generationRetentionOf(due)
	if err != nil {
		return err
	}
	// Not a statement a Plan has consumed its sources by: the marker it
	// writes carries no hole it took up (sourcesFact).
	return apply.coordinator.applyGap(ctx, apply.request.Operation, apply.request.Contract,
		[]execution.PlanGapMutation{marker}, retention, site)
}

// planGapAfter writes a Plan's clear, once its State is written.
func (apply *slotApply) planGapAfter(
	ctx context.Context, after []execution.PlanGapMutation, gapRetention execution.GenerationRetention,
) error {
	coordinator, request := apply.coordinator, apply.request
	coordinator.observeGapScheduleRestart(ctx, request.Operation, apply.loadedGaps, after)
	return coordinator.applyGap(ctx, request.Operation, request.Contract, after, gapRetention, GapSiteAfterState)
}

// planOutput is what became of a Plan's output in one apply.
type planOutput int

const (
	// planOutputLanded is every event the apply sent acknowledged, and the
	// State of the series that sent them written.
	planOutputLanded planOutput = iota
	// planOutputPartial is the sink writing the batch but for some events it
	// would not represent: those series' State stays where it was, every
	// other series moves.
	planOutputPartial
	// planOutputWithheld is the output not written - deferred, its ACK
	// unknown, or refused - and none of the Plan's State with it.
	planOutputWithheld
)

// applyPlanState writes one Plan's State results and their events against
// the views they were evaluated from: compared against the views, the
// frozen series renewed, admitted, the events written and acknowledged, and
// the State applied. For a Slot applied whole the results are the Plan's
// all; for a window, the ones the window holds.
func (apply *slotApply) applyPlanState(
	ctx context.Context,
	due execution.DuePlan,
	results []execution.StateEvaluation,
	loadedState execution.StatePreflightResult,
	stateIndex map[execution.StateKeyIdentity]int,
) (planOutput, error) {
	coordinator, request := apply.coordinator, apply.request
	plan := due.Identity
	output := planOutputLanded
	mutations := make([]execution.StateMutation, 0, len(results))
	eventsByState := make(map[execution.StateKeyIdentity][]contract.TriggerEventV1, len(results))
	withoutMessageByState := make(map[execution.StateKeyIdentity][]execution.EventWithoutMessage)
	stateResults := append([]execution.StateEvaluation(nil), results...)
	sort.Slice(stateResults, func(left, right int) bool {
		return lessStateIdentity(stateResults[left].Mutation.Identity, stateResults[right].Mutation.Identity)
	})
	// How much of what each admitted write carries is already stored. This
	// changes nothing: every mutation below is written exactly as before.
	// It is here rather than beside the write because this is where the
	// witnessed view and the mutation are both in hand, and the question
	// only has meaning for mutations that are actually about to be written.
	var writeReuse observability.StateWriteReuseFacts
	var alreadyApplied observability.StateAlreadyAppliedFacts
	var admittedClasses []observability.StateSeriesClassKey
	shadowedByState := make(map[execution.StateKeyIdentity]shadowed, len(stateResults))
	for _, stateResult := range stateResults {
		statePosition, found := stateIndex[stateResult.Mutation.Identity]
		if !found {
			return 0, errors.New("alarmd worker: evaluation returned state without preflight view")
		}
		view := loadedState.Items[statePosition]
		started := time.Now()
		classified := execution.ClassifyStateMutationDetail(view, stateResult.Mutation)
		switch classified.Disposition {
		case execution.StateProceed:
			writeReuse.Record(
				observability.StateWriteReuseClass(execution.ClassifyStateWriteReuse(view, stateResult.Mutation, stateResult.Class)),
				storedStateLabel(view.Status),
			)
			// Counted where write_reuse counts it, once per mutation
			// classified for writing - before the round's segments leave
			// any out and before admission - and both added to the
			// census below: the census
			// settles each against how it left, and reports the two on
			// one observation.
			admittedClasses = append(admittedClasses, observability.StateSeriesClassKey{
				Class: seriesClassLabel(stateResult.Class), Series: seriesKindLabel(stateResult.NoData)})
			coordinator.observe(ctx, observability.ComponentState, observability.StageMutationCompared, request.Operation, started, observability.ResultSuccess, observability.ReasonNone, nil)
			mutations = append(mutations, stateResult.Mutation)
			shadowedByState[stateResult.Mutation.Identity] = shadowed{view: view, class: stateResult.Class,
				eventsSent: len(stateResult.Events) > 0, noData: stateResult.NoData}
			eventsByState[stateResult.Mutation.Identity] = append([]contract.TriggerEventV1(nil), stateResult.Events...)
			if len(stateResult.WithoutMessage) != 0 {
				withoutMessageByState[stateResult.Mutation.Identity] = stateResult.WithoutMessage
			}
		case execution.StateAlreadyApplied:
			alreadyApplied.Record(observability.StateAlreadyAppliedAtPreflight, observability.StateAlreadyAppliedKind(classified.AlreadyApplied),
				string(stateResult.Mutation.Identity.SeriesIdentityDigest), stateResult.Mutation.ExpectedBlobRevision, view.BlobRevision)
			coordinator.observe(ctx, observability.ComponentState, observability.StageMutationCompared, request.Operation, started, observability.ResultSuccess, observability.ReasonNone, nil)
			continue
		case execution.StateStaleVersion, execution.StateVersionConflict:
			// The refusal names itself and the line carries the name:
			// the reason from the error, and for a conflict the kind
			// with the two revisions compared, so the line does not read
			// internal_unknown beside an error_type that already knew.
			refusal := &StateConflictError{Stage: "state mutation preflight", Status: string(classified.Disposition)}
			var conflicts *observability.StateVersionConflictFacts
			if classified.Disposition == execution.StateVersionConflict {
				refusal.Kind, refusal.ExpectedRevision, refusal.StoredRevision, refusal.VersionComparison =
					classified.VersionConflict, stateResult.Mutation.ExpectedBlobRevision, view.BlobRevision, view.VersionComparison
				conflicts = &observability.StateVersionConflictFacts{}
				conflicts.Record(observability.StateAlreadyAppliedAtPreflight, observability.StateVersionConflictKind(classified.VersionConflict),
					string(stateResult.Mutation.Identity.SeriesIdentityDigest), stateResult.Mutation.ExpectedBlobRevision, view.BlobRevision,
					string(view.VersionComparison), false)
			}
			var err error = refusal
			reason, _ := StateConflictReason(err)
			coordinator.emitObservation(ctx, observability.Observation{
				Component: observability.ComponentState, Stage: observability.StageMutationCompared,
				Operation:  observability.Operation(request.Operation),
				ReasonCode: observability.ReasonCode(reason), Duration: time.Since(started), DurationKnown: true, Err: err,
				StateVersionConflict: conflicts,
			})
			return 0, fmt.Errorf("alarmd worker: %w", err)
		default:
			err := errors.New("unknown state mutation preflight result")
			coordinator.observe(ctx, observability.ComponentState, observability.StageMutationCompared, request.Operation, started, "", "", err)
			return 0, fmt.Errorf("alarmd worker: %w", err)
		}
	}

	for _, admittedClass := range admittedClasses {
		apply.frozenRenewals.RecordSeriesClass(admittedClass.Class, admittedClass.Series)
	}
	apply.frozenRenewals.WriteReuse.Add(writeReuse)
	if !alreadyApplied.Empty() {
		coordinator.emitAlreadyApplied(ctx, request.Operation, alreadyApplied)
	}

	// The retention need travels with the Plan's mutations so the store
	// sizes their TTL against the Plan frozen with this Slot. The frozen
	// series below need it for the same reason and must get the same
	// answer: a renewal computed from a different retention would give a
	// key a different life from the one its write gave it.
	frozen := frozenSeriesOf(plan, loadedState, results)
	// Before any of it is sent: a key this Slot already wrote or renewed in
	// an earlier window, asked for again, is the repeat the store refuses
	// as another statement at the same version, and refusing it here names
	// the window cut that produced it rather than the store's conflict.
	if apply.keys != nil {
		if err := apply.keys.claim(frozen, mutations); err != nil {
			return 0, err
		}
	}
	var retention []execution.StateRetentionRequirement
	if len(mutations) > 0 || len(frozen) > 0 {
		var err error
		retention, err = execution.DeriveStateRetentionRequirement(due.CompiledPlan)
		if err != nil {
			return 0, fmt.Errorf("alarmd worker: %w", err)
		}
	}
	horizon := coordinator.stateHorizon(due)
	// Before the writes, not after. A renewal is about the keys this Plan
	// is not writing, so nothing below can change what it decides -- but
	// an apply that fails returns from this function, and the keys that
	// were about to expire would then go one more Slot without anyone
	// asking about them, on the Slot that already went wrong.
	coordinator.renewFrozenState(ctx, request, retention, horizon, frozen, &apply.frozenRenewals)

	if len(mutations) == 0 {
		return output, nil
	}
	if err := coordinator.admit(ctx, request, due); err != nil {
		return 0, err
	}
	// Under the Plan's strategy, so the refusal is filed under the
	// Plan it refused rather than the Query Group alone.
	planCtx := observability.ContextWithTraceFields(ctx, observability.TraceFields{
		StrategyID: plan.StrategyID, BusinessID: plan.BusinessID})
	// The members the round leaves unwritten (014 B3 3.3 step 2) are decided
	// before admission (014 n8 (i)): they are written by no one this round,
	// so they are neither encoded nor reserved nor admitted. A member left
	// sends no events (an event keeps it written), so the Plan's events are
	// what they were; its old record was admitted when it was written.
	decided, writing, leaving := apply.decideLeaving(due, mutations, shadowedByState)
	rejected, encodedBytes, held, err := coordinator.admitState(planCtx, request.Operation, request.Contract, retention, horizon, writing)
	if err != nil {
		return 0, err
	}
	// The frames admission kept wait for the write under the reservation
	// admission took for them, released when this Plan's write is over or
	// it stops short of one; deferred as well, for the exits that return.
	defer held.release()
	accepted := make([]execution.StateMutation, 0, len(writing)-len(rejected))
	acceptedBytes := make([]admittedState, 0, len(writing)-len(rejected))
	for index, mutation := range writing {
		if reason, terminal := rejected[mutation.Identity]; terminal {
			if apply.deterministicTerminalReason == "" {
				apply.deterministicTerminalReason = reason
			}
			// Its series' events are not sent either.
			apply.withheldNoData[plan] = struct{}{}
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenAdmissionRejected, 1)
			continue
		}
		accepted = append(accepted, mutation)
		acceptedBytes = append(acceptedBytes, encodedBytes[index])
	}
	held.settle(acceptedBytes)
	// What lands with the Plan's output: the series admitted, the members
	// left among them in the order they were evaluated, as before admission
	// left them out.
	landing := landingOf(mutations, rejected)
	// A user may have closed one of these absences after the round
	// read its memory; its alert must not go out (decision-024). The
	// series' events are taken out where they are kept, so what is
	// counted as sent below is what went to the sink.
	eventsByState = coordinator.withoutManuallyClosed(planCtx, request.Operation, plan, landing, eventsByState)
	coordinator.oneCrossing(request.Contract.Slot, due, landing, eventsByState)
	if w, ok := alertWindow(request.Contract.Slot, due); ok && coordinator.ports.AlertWindows != nil && len(eventsByState) > 0 {
		wait, err := coordinator.selectPieceAlerts(ctx, request.Contract.Slot, w, landing, eventsByState)
		if err != nil {
			return 0, err
		}
		if len(wait) > 0 {
			apply.waitingForAlerts = true
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenOutputWithheld, len(wait))
			apply.withheldNoData[plan] = struct{}{}
			k := 0
			for i, m := range accepted {
				if wait[m.Identity] {
					continue
				}
				accepted[k], acceptedBytes[k] = m, acceptedBytes[i]
				k++
			}
			accepted, acceptedBytes = accepted[:k], acceptedBytes[:k]
		}
	}
	events, withoutMessage := outputsOf(landing, eventsByState, withoutMessageByState)
	prepareTriggerEvents(due, events)
	if err := coordinator.writeEvents(ctx, request.Operation, due, events, withoutMessage); err != nil {
		if notWritten, partial := outputNotWritten(err); partial {
			// The sink wrote the batch but for some events it would
			// not represent, and withheld the other events of their
			// series. Those series did not send what they decided,
			// so their State stays where it was: the next round
			// decides them again from it, and nothing records an
			// alert the consumer never received or a recovery
			// behind one. Every other series moves as it would
			// have, and the Slot completes by the rejection's name.
			kept, keptBytes, keepErr := withoutSeriesNotWritten(accepted, acceptedBytes, eventsByState, notWritten)
			if keepErr != nil {
				return 0, keepErr
			}
			if reason, rejected := outputRejectionReason(err); rejected && apply.deterministicTerminalReason == "" {
				apply.deterministicTerminalReason = reason
			}
			apply.withheldNoData[plan] = struct{}{}
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenOutputPartial, len(accepted)-len(kept))
			accepted, acceptedBytes = kept, keptBytes
			held.settle(acceptedBytes)
			output = planOutputPartial
		} else if reason, deferred := outputDeferralReason(err); deferred {
			// The sink did not start the batch: the lease has less
			// life left than one batch needs to land. Nothing is
			// unknown and nothing is wrong with the content; the
			// Plan waits, by that name, for the next renewal.
			if apply.retryPendingReason == "" {
				apply.retryPendingReason = reason
			}
			apply.outputAway = true
			apply.withheldNoData[plan] = struct{}{}
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenOutputWithheld, len(accepted)+len(leaving))
			held.release()
			return planOutputWithheld, nil
		} else if reason, rejected := outputRejectionReason(err); rejected {
			// Decided in this process, from this Plan's own decisions
			// or this deployment's own client: the same events meet
			// the same refusal on every retry. This Plan's State is
			// not applied, because its output was not written and
			// State follows the ACK; the Slot completes by the name,
			// the sibling Plans go on, and Progress moves past it.
			// Retrying instead would report a Kafka that is up as
			// down, every round, and commit nothing.
			if apply.deterministicTerminalReason == "" {
				apply.deterministicTerminalReason = reason
			}
			apply.withheldNoData[plan] = struct{}{}
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenOutputWithheld, len(accepted)+len(leaving))
			held.release()
			return planOutputWithheld, nil
		} else {
			if outputCutShort(err) {
				coordinator.observeOutputUnapplied(planCtx, request.Operation, accepted, eventsByState, withoutMessageByState, err)
			}
			if !isRetryableOutputDependency(err) {
				return 0, err
			}
			if apply.retryPendingReason == "" {
				apply.retryPendingReason = execution.ReasonCode(contract.ReasonOutputACKUnknown)
			}
			apply.outputAway = apply.outputAway || outputAway(err)
			// Event acknowledgement is Plan-local. Keep the Slot retryable and
			// continue healthy sibling Plans, but do not apply this Plan's State
			// or advance Progress until the stable event identity is replayed.
			apply.withheldNoData[plan] = struct{}{}
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenOutputWithheld, len(accepted)+len(leaving))
			held.release()
			return planOutputWithheld, nil
		}
	}
	// The members the round leaves unwritten - after the events, which they
	// have none of - keep their State as it was, read through the segment;
	// the census counts them not written.
	if err := coordinator.confirmPieceAlerts(ctx, request.Contract.Slot, due, accepted, eventsByState); err != nil {
		return 0, err
	}
	// What this Plan wrote, against the events written early for it.
	apply.noteWrittenAbnormal(plan, accepted, eventsByState)
	apply.noteLeftMembers(due, landing, accepted, leaving, decided)
	if len(accepted) > 0 {
		rejectedApply, err := coordinator.applyState(ctx, request.Operation, request.Contract, request.OwnerFence, request.ContentScope, retention, horizon, accepted, acceptedBytes)
		if err != nil {
			apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenApplyFailed, len(accepted))
			coordinator.observeOutputUnapplied(planCtx, request.Operation, accepted, eventsByState, withoutMessageByState, err)
			return 0, err
		}
		// Counted after the write, not from the mutations built: a
		// key whose write was refused is a key that did not have its
		// life refreshed, and it belongs on the other side of the
		// census.
		apply.written += len(accepted) - len(rejectedApply)
		apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenApplyFailed, len(rejectedApply))
		for _, mutation := range accepted {
			reason, terminal := rejectedApply[mutation.Identity]
			if !terminal {
				// A no-data series is compared in the no-data family's
				// book, a real one in the real family's (014 next9 ⑥).
				written := shadowedByState[mutation.Identity]
				apply.shadow.observe(due, seriesFamily(written.noData), written.view, mutation, written.class, written.eventsSent)
				continue
			}
			return 0, fmt.Errorf(
				"alarmd worker: deterministic State apply violates its successful admission contract: %s", reason,
			)
		}
	}
	// The write is over, or a partial output left no series to write;
	// the frames go either way. An apply that failed returned above,
	// and the deferred release has them.
	held.release()
	return output, nil
}

// shadowed is what the segment shadow compares a written series by: the
// view it was decided from, its class and whether it sent events.
type shadowed struct {
	view       execution.RuntimeStateView
	class      execution.SeriesClass
	eventsSent bool
	noData     bool
}

// decideLeaving is the round's shadow's decision on each of a Plan's
// mutations (segmentShadowRound.decideLeave), by identity, and the
// mutations it writes and those it leaves, each in the order given; nil
// decisions when the round leaves none. A no-data series is decided in its
// Plan's no-data family (014 next9 ⑥), by the same rules a real one is in
// its own: steady and normal at its no-data Level's FULL window, on the
// grid, its made read the write - which a steady synthetic series is, its
// write decided decision_stable once its window is full (014 next9 ⑥ R1).
// The Plan's round is peeked once for all its mutations of each family
// (peekedPlanRounds).
func (apply *slotApply) decideLeaving(due execution.DuePlan, mutations []execution.StateMutation,
	shadowed map[execution.StateKeyIdentity]shadowed) (map[execution.StateKeyIdentity]leaveDecision, []execution.StateMutation, []execution.StateMutation) {
	if apply.shadow == nil || !apply.shadow.skip {
		return nil, mutations, nil
	}
	decided := make(map[execution.StateKeyIdentity]leaveDecision, len(mutations))
	writing := make([]execution.StateMutation, 0, len(mutations))
	var leaving []execution.StateMutation
	peeked := peekedPlanRounds{}
	for _, mutation := range mutations {
		written := shadowed[mutation.Identity]
		decision := apply.shadow.decideLeave(peeked, due, seriesFamily(written.noData), written.view, mutation, written.class, written.eventsSent)
		decided[mutation.Identity] = decision
		if decision.leave {
			leaving = append(leaving, mutation)
			continue
		}
		writing = append(writing, mutation)
	}
	return decided, writing, leaving
}

// landingOf is the mutations admission did not refuse, in their order: the
// series a Plan's output lands for, the members left unadmitted among them.
func landingOf(mutations []execution.StateMutation, rejected map[execution.StateKeyIdentity]execution.ReasonCode) []execution.StateMutation {
	if len(rejected) == 0 {
		return mutations
	}
	landing := make([]execution.StateMutation, 0, len(mutations)-len(rejected))
	for _, mutation := range mutations {
		if _, refused := rejected[mutation.Identity]; !refused {
			landing = append(landing, mutation)
		}
	}
	return landing
}

// noteLeftMembers notes on the round's shadow what it decided of a Plan's
// series once its output has landed (segmentShadowRound.noteLeft), in the
// order they landed: each member left, counted not written as
// segment_member_skipped, and each fallback member still written - one a
// partial output took out is not. Nothing when the round decided none.
func (apply *slotApply) noteLeftMembers(due execution.DuePlan, landing, accepted, leaving []execution.StateMutation,
	decided map[execution.StateKeyIdentity]leaveDecision) {
	if decided == nil {
		return
	}
	written := make(map[execution.StateKeyIdentity]struct{}, len(accepted))
	for _, mutation := range accepted {
		written[mutation.Identity] = struct{}{}
	}
	for _, mutation := range landing {
		decision := decided[mutation.Identity]
		if _, kept := written[mutation.Identity]; decision.leave || decision.fallback && kept {
			apply.shadow.noteLeft(due, decision.family, mutation, decision)
		}
	}
	apply.frozenRenewals.RecordNotWritten(observability.StateNotWrittenSegmentMemberSkipped, len(leaving))
	// The same members by the family they were left in (015 O1).
	for _, mutation := range leaving {
		apply.frozenRenewals.RecordMembersLeft(seriesKindLabel(decided[mutation.Identity].family == segment.FamilyNoData), 1)
	}
}

// noteRetryPending keeps the first Plan reason a retry is pending on.
func (apply *slotApply) noteRetryPending(planResult execution.PlanEvaluationResult) {
	if planResult.Disposition == execution.PlanRetryPending && apply.retryPendingReason == "" {
		apply.retryPendingReason = planResult.ReasonCode
	}
}

// complete writes what follows every Plan's State and gap: the no-data
// memory and ends of the Plans whose output landed, the completion, the
// activation recheck and Progress.
func (apply *slotApply) complete(
	ctx context.Context,
	bindings []execution.NamedInputBinding,
	summary *slotEvaluationSummary,
	noDataMemory []execution.PlanNoDataMutation,
	evaluatedResult observability.Result,
	evaluatedReason execution.ReasonCode,
	query queryAvailabilityEvidence,
	census seriesCensus,
	targets []execution.TargetResolutionSummary,
) (execution.SlotExecutionResult, error) {
	coordinator, request, header := apply.coordinator, apply.request, apply.header
	loadedGaps := apply.loadedGaps
	coordinator.observeFrozenStateRenewal(ctx, request.Operation, apply.settledCensus(ctx, census, false))
	// After every Plan's state and gap, inside the same sequenced scope, and
	// only for the Plans whose output landed. The memory decides which groups
	// the next round expects and what it says about them, so it follows the
	// writes that carry this round's decisions rather than racing them.
	//
	// A piece of a split Plan writes its hashes' changes before its memory and
	// its record of the period after it, before Progress (016 B9 6.2, item 2):
	// a retry after the hashes landed reads the memory before them and writes
	// the same changes again, and a committed period always has its record.
	crossPieces := apply.crossPieceWrites(crossPiecesFrom(ctx))
	if err := coordinator.applyCrossPieceGroups(ctx, crossPieces); err != nil {
		return execution.SlotExecutionResult{}, err
	}
	landedMemory := withoutWithheldNoData(noDataMemory, apply.withheldNoData)
	stored, err := coordinator.storeNoDataMemory(ctx, request, header.DuePlans, landedMemory)
	if err != nil {
		return execution.SlotExecutionResult{}, err
	}
	notKeptCrossPieces(crossPieces, landedMemory, stored)
	if err := coordinator.applyNoDataEnds(ctx, request, header, summary, apply.withheldNoData); err != nil {
		return execution.SlotExecutionResult{}, err
	}
	if err := coordinator.writeCrossPieceRecords(ctx, crossPieces, request.OwnerFence); err != nil {
		return execution.SlotExecutionResult{}, err
	}
	if err := coordinator.writeCrossPieceJudgings(ctx, crossPieces, request.OwnerFence); err != nil {
		return execution.SlotExecutionResult{}, err
	}
	coordinator.observeCrossPieceWatermarks(ctx, request, crossPieces)
	coordinator.observeSourceHeldUnindexed(ctx, request, header)
	if apply.retryPendingReason != "" {
		return execution.SlotExecutionResult{
			Completed: false, Result: observability.ResultRetrying, ReasonCode: apply.retryPendingReason, OutputAway: apply.outputAway,
		}, nil
	}
	if !apply.announced && coordinator.ports.AlertWindows != nil && !query.short && !query.inPart && !query.unanswered && apply.deterministicTerminalReason == "" {
		if err := coordinator.sealAlertPieces(ctx, request, header.DuePlans); err != nil {
			return execution.SlotExecutionResult{}, err
		}
	}
	if apply.waitingForAlerts && (query.short || query.inPart || query.unanswered) {
		if coordinator.ports.KeepShort != nil {
			coordinator.ports.KeepShort(request.Contract.Slot)
		}
	} else if apply.waitingForAlerts {
		return execution.SlotExecutionResult{Result: observability.ResultRetrying, ReasonCode: execution.ReasonCode(contract.ReasonQueryNotReady)}, nil
	}
	apply.reportEarlyMismatches(query)
	noteRoundFailure(ctx, query)
	primary, err := execution.DeriveStreamingPrimaryInputFact(header, bindings)
	if err != nil {
		return execution.SlotExecutionResult{}, fmt.Errorf("alarmd worker: derive PRIMARY input fact: %w", err)
	}
	primary.EmptiedByTarget = query.emptiedByTarget(primary)
	primary.Identity = query.identityEvidence(primary)
	primary.QuietWhenEmpty = query.quietWhenEmpty(primary, header.Requirements)
	primary.UnfilledWhenEmpty = query.unfilledWhenEmpty(primary, header.Requirements)
	query.labelFiltered(&primary, header.Requirements, bindings)
	completion := execution.SlotCompletion{Contract: request.Contract, Primary: &primary, TargetResolutions: targets}
	// Observation only. The cause is deliberately not put on
	// completion.ReasonCode, which is persisted and decides how consecutive gaps
	// fold into a Progress gap summary; changing that is a separate decision
	// about a durable structure.
	var attribution execution.CompletionAttribution
	attribution.Coverage = summary.coverage()
	if len(apply.changedPlans) > 0 {
		var drift execution.CompletionAttribution
		completion, drift = activationChangeCompletion(request.Contract, &primary,
			classifyActivationChange(header.DuePlans, apply.guardActivations, loadedGaps, unseenPlansFrom(ctx)), bindings, targets)
		attribution.Cause, attribution.Reason, attribution.Scope = drift.Cause, drift.Reason, drift.Scope
	} else {
		var derived execution.CompletionAttribution
		completion.Kind, derived, err = execution.DeriveStreamingFoldedCompletionAttribution(header, bindings, summary.completion)
		attribution.Cause, attribution.Reason, attribution.Scope = derived.Cause, derived.Reason, derived.Scope
		attribution.ReasonCarried, attribution.ReasonOrigin = derived.ReasonCarried, derived.ReasonOrigin
		if err != nil {
			return execution.SlotExecutionResult{}, fmt.Errorf("alarmd worker: derive completion: %w", err)
		}
		completion.Result = evaluatedResult
		completion.ReasonCode = evaluatedReason
		if completion.Kind == execution.CompletionPartialGap && evaluatedResult == observability.ResultSuccess {
			// What came of an answer in part was judged as a whole one is.
			completion.Result, completion.ReasonCode = observability.ResultDegraded, execution.ReasonAnsweredInPart
		}
	}
	// What the Slot says of its Plans' sources goes with whichever completion
	// commits: the Plans that consumed theirs did whatever became of the
	// others (016 B9 6.1).
	sources := apply.sourcesFact(ctx, crossPiecesFrom(ctx), stored)
	completion.Sources = sources
	if apply.deterministicTerminalReason != "" {
		completion.Kind = execution.CompletionTerminal
		completion.Result = observability.ResultTerminal
		completion.ReasonCode = apply.deterministicTerminalReason
		// A terminal Slot is no longer an unavailable one, so whatever the
		// traversal was about to say is now about a completion that did not
		// happen. deriveCompletion reports no cause for TERMINAL for the same
		// reason; the override has to follow it or the two disagree here.
		//
		// The coverage goes with it. The windows really were summarised and
		// the counts are not wrong, but they would arrive as the evidence for
		// a reason no longer being reported, and evidence with no claim beside
		// it gets read as whatever the reader came expecting.
		attribution = execution.CompletionAttribution{}
	}
	if len(apply.changedPlans) > 0 {
		return execution.SlotExecutionResult{}, &activationProtectionRequiredError{
			activationRequest: apply.activationRequest,
			currentFacts:      apply.guardActivations,
			activations:       apply.changedActivations,
			completion:        completion,
			completionCause:   attribution,
			guardReason:       guardReasonFor(header.DuePlans, apply.changedActivations, loadedGaps, unseenPlansFrom(ctx)),
		}
	}
	progressActivations, err := coordinator.loadActivations(ctx, apply.activationRequest)
	if err != nil {
		return activationRetry(execution.ReasonCode(contract.ReasonActivationReadFailed)), nil
	}
	if !apply.guardActivations.SameSelections(progressActivations) {
		driftCompletion, driftAttribution := activationChangeCompletion(request.Contract, &primary,
			classifyActivationChange(header.DuePlans, progressActivations, loadedGaps, unseenPlansFrom(ctx)), bindings, targets)
		driftCompletion.Sources = sources
		changedSelected := changedSelectedActivations(apply.guardActivations, progressActivations)
		return execution.SlotExecutionResult{}, &activationProtectionRequiredError{
			activationRequest: apply.activationRequest,
			currentFacts:      progressActivations,
			activations:       changedSelected,
			completion:        driftCompletion,
			completionCause:   driftAttribution,
			guardReason:       guardReasonFor(header.DuePlans, changedSelected, loadedGaps, unseenPlansFrom(ctx)),
		}
	}
	// The Plans' segments are written before Progress, the round's last
	// write beside its State (014 B3 3.3): an attempt whose Progress does not
	// land is retried, and the retry finds its series applied and starts
	// their Plans over.
	// A round that left members unwritten waits for its segments: their
	// write not landing fails the Slot, retryable, and the next attempt
	// writes every member whole (014 B3 §9.4).
	// A write the fence refused is the owner's refusal, not a failed write
	// (014 ⑩ F1): owner_refused, no backoff.
	failed, refused := coordinator.foldSegmentShadow(ctx, request, apply.shadow, header.DuePlans, apply.withheldNoData)
	if refused != nil {
		return execution.SlotExecutionResult{}, refused
	}
	if failed {
		return execution.SlotExecutionResult{Completed: false, Result: observability.ResultRetrying,
			ReasonCode: execution.ReasonCode(contract.ReasonSegmentWriteFailed)}, nil
	}
	// The activation facts are read again before Progress; the owner fence is
	// not, because the commit's script runs it at the moment of the write
	// (02 §7.5), and nothing between here and there is a side effect.
	if err := coordinator.admitDuePlanActivations(ctx, request, header.DuePlans); err != nil {
		return execution.SlotExecutionResult{}, err
	}

	coordinator.markOutOfHours(ctx, header, &attribution.Coverage)
	result, err := coordinator.commitProgress(ctx, request, completion, attribution)
	if err == nil && result.Completed {
		if done := coordinator.ports.RealtimeCommitted; done != nil && len(header.Requirements) > 0 && request.Operation != execution.OperationSupplement && completion.Kind != execution.CompletionTerminal {
			first := header.Requirements[0]
			if header.QueryFacts[first.LogicalQueryRef].Provider == execution.ProviderRealtime {
				slot := request.Contract.Slot
				var previous *execution.MissedRounds
				if r := request.Reask; r != nil {
					previous = &execution.MissedRounds{From: r.First, Rounds: r.Total, PartJudged: r.PartJudged}
				}
				missed := execution.MovedMissedRounds(previous, slot.EvaluationTime, completion.Primary, missedRoundsMove(ctx, request, completion))
				done(ctx, slot.QueryGroup, first.AbsoluteWindow(slot.EvaluationTime).Start, missed != nil)
			}
		}
		result.QueryAvailability, result.QueryUnavailableReason = query.availability(), query.unavailableReason()
		result.QueryUnavailableTargets = query.unavailableTargets()
		result.QueryUnknownReason = query.unknownReason()
		result.PrimaryQueryClock = query.clock
	}
	return result, err
}

// sortedPlanResults is the Slot's Plan results in Plan order, the order every
// Plan's writes go in.
func sortedPlanResults(evaluated execution.EvaluationResult) []execution.PlanEvaluationResult {
	planResults := append([]execution.PlanEvaluationResult(nil), evaluated.Plans...)
	sort.Slice(planResults, func(left, right int) bool {
		return lessPlanIdentity(planResults[left].Plan, planResults[right].Plan)
	})
	return planResults
}

// Declare a fully evaluated piece with no highs BEFORE entering the
// sequencer. Pieces on the same Worker may share Plan gap keys. Waiting
// under those keys would prevent another piece from declaring its result.
// No state, event or cursor is applied here. All offers are checked again
// in the normal write path, including after an incomplete or stale probe.
func (c *SlotExecutionCoordinator) declareQuietPiece(ctx context.Context, req execution.SlotExecutionRequest, due []execution.DuePlan, result execution.EvaluationResult, q queryAvailabilityEvidence, began time.Time) (bool, error) {
	slot := req.Contract.Slot
	if c.ports.AlertWindows == nil || q.short || q.unanswered || q.inPart || q.sliced || began.IsZero() || req.Operation != execution.OperationNormal || req.Reask != nil || len(result.Plans) == 0 || len(result.Plans) != len(due) {
		return false, nil
	}
	for _, d := range due {
		if _, ok := alertWindow(slot, d); !ok {
			return false, nil
		}
	}
	var first execution.PlanIdentity
	for i := range result.Plans {
		plan := &result.Plans[i]
		if plan.Disposition != execution.PlanDecided {
			return false, nil
		}
		for j := range plan.StateResults {
			r := &plan.StateResults[j]
			for k := range r.Events {
				if r.NoData || r.Events[k].EventKind != contract.TriggerEventRecovery {
					return false, nil
				}
				if first == (execution.PlanIdentity{}) {
					first = plan.Plan
				}
			}
		}
	}
	if first == (execution.PlanIdentity{}) {
		return false, nil
	}
	for _, d := range due {
		if err := c.admit(ctx, req, d); err != nil {
			// A layout change can deactivate a Plan here. Let normal
			// activation handling classify it under the sequencer.
			return false, nil
		}
	}
	checked, err := c.beforeCrossPieceWrite(ctx)
	if err != nil {
		return false, err
	}
	var probe execution.AlertWindow
	for _, d := range due {
		w, _ := alertWindow(slot, d)
		_, complete, err := c.ports.AlertWindows.SelectAlerts(checked, w, nil, true)
		if err != nil {
			return false, err
		}
		if !complete && d.Identity == first {
			probe = w
		}
	}
	if probe.Plan != first {
		return true, nil
	}
	// Spend at most a quarter of this attempt's elapsed time on
	// readiness probes, never over one second. Leave the part reserved
	// for other groups available: don't wait when it is already in use.
	budget := min(time.Second, time.Since(began)/4)
	if budget < 20*time.Millisecond {
		return true, nil
	}
	wait, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for pause := 20 * time.Millisecond; budget >= pause; pause = min(240*time.Millisecond, pause*2) {
		c.reservations.mu.Lock()
		busy := c.reservations.retainedBytes >= c.qgShareBytes()
		c.reservations.mu.Unlock()
		if busy {
			break
		}
		budget -= pause
		select {
		case <-wait.Done():
			return true, ctx.Err()
		case <-time.After(pause):
		}
		// A failed probe proves nothing. The actual offer still has to
		// read the piece count and winner in one call before delivery.
		if _, ready, err := c.ports.AlertWindows.SelectAlerts(wait, probe, nil, false); err != nil || ready {
			return true, ctx.Err()
		}
	}
	return true, nil
}
