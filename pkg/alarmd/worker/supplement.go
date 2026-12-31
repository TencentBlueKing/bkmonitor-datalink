// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// supplementRun is what a supplement execution carries beside the stream:
// the series it may evaluate, what became of each, and the points of every
// series that reached its evaluation, by Plan, for finalization to settle.
var errAlertPiece = errors.New("alarmd: peer has not settled the alert window")

type supplementRun struct {
	waitingForAlerts bool
	// all is a scope of every series the read returned (SupplementScope
	// All), series empty.
	all bool
	// unjudged is a scope of a round that judged nothing (SupplementScope
	// Unjudged).
	unjudged  bool
	series    map[execution.SeriesIdentityDigest]struct{}
	facts     execution.SupplementFacts
	evaluated map[execution.PlanIdentity]map[execution.SeriesIdentityDigest]uint64
}

func newSupplementRun(scope execution.SupplementScope) *supplementRun {
	series := make(map[execution.SeriesIdentityDigest]struct{}, len(scope.Series))
	for _, identity := range scope.Series {
		series[identity] = struct{}{}
	}
	return &supplementRun{all: scope.All, unjudged: scope.Unjudged, series: series,
		evaluated: make(map[execution.PlanIdentity]map[execution.SeriesIdentityDigest]uint64)}
}

// scoped is whether the series is inside the supplement's scope: one it
// names, or any when it takes every series its read returned.
func (run *supplementRun) scoped(series execution.SeriesIdentityDigest) bool {
	_, named := run.series[series]
	return named || run.all
}

// executeSupplement evaluates, for the Slot the request was frozen from, the
// series of its scope that nothing has decided at that Slot yet. See
// execution.SupplementScope for what it writes and what it leaves alone.
//
// It runs the Slot's own query path and evaluation, so a series is decided
// here exactly as the Slot would have decided it had the series been in its
// read, and it differs from the Slot in three places only: it takes the
// scope's series and no other, it skips a series whose State has reached the
// Slot rather than failing on it, and it writes no marker, memory or
// Progress. The outcome of every series is counted by name on the result,
// beside it is how each of the queries it was evaluated on was answered.
func (coordinator *SlotExecutionCoordinator) executeSupplement(
	ctx context.Context,
	request execution.SlotExecutionRequest,
) (execution.SlotExecutionResult, execution.QueryExecutionCompletion, error) {
	stream := &streamedExecution{slotStream: &slotStream{coordinator: coordinator, request: request, supplement: newSupplementRun(*request.Supplement)}}
	defer stream.releaseProvisional()
	ctx = withRetainedOwner(ctx, stream)
	started := time.Now()
	completion, err := coordinator.ports.Query.Execute(ctx, execution.QueryExecutionRequest{
		Contract: request.Contract, Operation: request.Operation, AttemptNo: request.AttemptNo,
	}, stream)
	if err != nil {
		// A kept read without the Slot's query is found before any query
		// is replayed: no query ran, so there is no query line to write.
		if !errors.Is(err, execution.ErrSupplementKeptReadAbsent) {
			coordinator.observeQueryFailure(ctx, request.Operation, started, "execute", err)
		}
		return execution.SlotExecutionResult{}, completion, fmt.Errorf("alarmd worker: supplement query: %w", err)
	}
	if err := stream.complete(ctx, completion); err != nil {
		coordinator.observeQueryFailure(ctx, request.Operation, started, "stream_complete", err)
		return execution.SlotExecutionResult{}, completion, fmt.Errorf("alarmd worker: complete supplement: %w", err)
	}
	if stream.summary.planCount() > 0 {
		err = coordinator.ports.Sequencer.Sequence(ctx, sequencingScope(stream.header, stream.stateItems, stream.gapItems),
			func(sequenceCtx context.Context) error {
				return coordinator.finalizeSupplement(sequenceCtx, request, stream)
			})
		if err != nil {
			return execution.SlotExecutionResult{}, completion, fmt.Errorf("alarmd worker: finalize supplement: %w", err)
		}
	}
	facts := stream.supplement.facts
	if coordinator.ports.AlertWindows != nil && facts.Refused == 0 {
		if err := coordinator.sealAlertPieces(ctx, request, stream.header.DuePlans); err != nil {
			return execution.SlotExecutionResult{}, completion, err
		}
		if stream.supplement.waitingForAlerts {
			return execution.SlotExecutionResult{}, completion, errAlertPiece
		}
	}
	if facts.Decided() != facts.Candidates {
		return execution.SlotExecutionResult{}, completion, fmt.Errorf(
			"alarmd worker: supplement decided %d of its %d series", facts.Decided(), facts.Candidates)
	}
	return execution.SlotExecutionResult{Result: observability.ResultSuccess, ReasonCode: observability.ReasonNone,
		Supplement: &facts, Usage: stream.budgetUsage(), Timing: stream.timing()}, completion, nil
}

// supplementTakes decides, before any State is read, whether a prepared
// series is one this supplement evaluates. A series outside the scope was
// the Slot's own and is not counted; one inside it is counted as a candidate
// and, when it is not taken, by why.
func (stream *streamedExecution) supplementTakes(prepared preparedSeries) bool {
	run := stream.supplement
	if !run.scoped(prepared.identity) {
		return false
	}
	run.facts.Candidates++
	bindings := stream.preparedBindings(prepared)
	if len(primaryIncompleteIn(bindings)) != 0 {
		run.facts.InputIncomplete++
		return false
	}
	if stream.supplementCovered(prepared, bindings) {
		run.facts.CrossedT++
		run.facts.CoveredT++
		return false
	}
	switch stream.noDataStandingAt(prepared) {
	case noDataRecorded:
		run.facts.NoDataFact++
		return false
	case noDataUnknown:
		run.facts.Withheld++
		return false
	}
	return true
}

// supplementReached counts a series whose State has reached the Slot: at the
// Slot itself, which is a supplement of it that already ran, or past it,
// which is a later Slot that decided the series from what it had. Either
// way the Slot is not decided for it a second time.
func (stream *streamedExecution) supplementReached(view execution.RuntimeStateView) bool {
	if view.VersionComparison != execution.ApplyVersionEqual && view.VersionComparison != execution.ApplyVersionPersistedNewer {
		stream.supplement.facts.Unreached++
		return false
	}
	stream.supplement.facts.CrossedT++
	return true
}

// supplementCovered is whether the series' Plan's stable segment covers its
// read here (014 B4 H1): an open member whose mark is at or past the
// series' last point in the read, or one closed there or after. Such a
// series was in the first read of every round up to there, judged and
// compared, its write left out (014 B3): its State's own version stays at
// its last write, and the Slot was decided for it all the same - as a
// series whose State reached the Slot is. A series late for the Slot was
// not in its first read, and the round closed it before: never covered.
// Told from the segments the supplement read, before any State is.
func (stream *streamedExecution) supplementCovered(prepared preparedSeries, bindings []execution.NamedInputBinding) bool {
	if stream.segments == nil || prepared.due == nil {
		return false
	}
	coverage, member := stream.segments.Coverage(execution.StateKeyIdentity{Plan: prepared.due.Identity,
		StateGeneration: prepared.due.StateGeneration, SeriesIdentityDigest: prepared.identity})
	if !member {
		return false
	}
	last, found := lastPrimaryPoint(bindings)
	return found && coveredAt(coverage, last)
}

// lastPrimaryPoint is the latest source time of the series' primary
// inputs' records, false for none.
func lastPrimaryPoint(bindings []execution.NamedInputBinding) (int64, bool) {
	last, found := int64(0), false
	for _, binding := range bindings {
		if binding.Role != execution.InputRolePrimary || binding.Dataset == nil {
			continue
		}
		for index := 0; index < binding.Dataset.Len(); index++ {
			if record, ok := binding.Dataset.Record(index); ok && (!found || record.SourceTime() > last) {
				last, found = record.SourceTime(), true
			}
		}
	}
	return last, found
}

// noteSupplementEvaluated keeps a series that reached its evaluation for
// finalization, and takes the gap statements off its result: a supplement
// reads the markers and never moves them, so nothing it proposes for them
// is carried, counted or written.
func (stream *streamedExecution) noteSupplementEvaluated(
	due execution.DuePlan, series execution.SeriesIdentityDigest,
	inputs []execution.SeriesEvaluationInputRequest, evaluated *execution.EvaluationResult,
) {
	for index := range evaluated.Plans {
		evaluated.Plans[index].GuardBeforeEvents = nil
		evaluated.Plans[index].GuardAfterState = nil
	}
	byPlan := stream.supplement.evaluated[due.Identity]
	if byPlan == nil {
		byPlan = make(map[execution.SeriesIdentityDigest]uint64)
		stream.supplement.evaluated[due.Identity] = byPlan
	}
	byPlan[series] = primaryPoints(inputs)
}

type noDataStanding int

const (
	noDataNone noDataStanding = iota
	// noDataRecorded is a series whose no-data group was recorded absent at
	// the Slot and has not been seen since.
	noDataRecorded
	// noDataUnknown is a series whose Plan's memory could not be read, so
	// whether its group was recorded absent is not known.
	noDataUnknown
)

// noDataStandingAt is what the Plan's no-data memory says about the series'
// group at the Slot.
//
// The memory is read as it is now, and it answers for the Slot while the
// absence it holds began at or before the Slot: an absence stands only until
// the group is seen, a sighting clearing it, so one that began by the Slot
// and still stands covers the Slot, and the group has not been seen since.
// A no-data alert raised on it is left to recover as it would; the
// supplement does not write the Slot over it. A later Slot that saw this
// very series moved its State past the Slot as well, which the State read
// counts on its own.
//
// Two groups answer for a series: its own, and the whole item's. The item
// recorded absent as a whole had nothing at all at the Slot, whatever group
// a late series projects onto, and it is cleared the moment anything
// arrives.
func (stream *streamedExecution) noDataStandingAt(prepared preparedSeries) noDataStanding {
	config := prepared.due.CompiledPlan.NoData()
	if config == nil || stream.supplement.unjudged {
		return noDataNone
	}
	snapshot, found := stream.noData.Find(prepared.due.NoDataIdentity())
	if !found {
		return noDataUnknown
	}
	switch snapshot.Status {
	case execution.NoDataMemoryMissing:
		return noDataNone
	case execution.NoDataMemoryFound:
	default:
		return noDataUnknown
	}
	own, whole, found := stream.supplementNoDataGroupKeys(prepared, config.AggDimension)
	if !found {
		return noDataUnknown
	}
	absent := stream.absentByTheSlot(snapshot)
	if _, recorded := absent[own]; recorded {
		return noDataRecorded
	}
	if _, recorded := absent[whole]; recorded {
		return noDataRecorded
	}
	return noDataNone
}

// absentGroups is the keys of one memory's groups recorded absent by the
// Slot, of the first indexed groups of the array beginning at first.
type absentGroups struct {
	keys    map[string]struct{}
	first   *execution.NoDataGroupMemory
	indexed int
}

// absentByTheSlot is the keys of snapshot's groups whose absence began at or
// before the Slot and still stands. Each group is looked at once however many
// series ask: a supplement of every series its read returned asks for each of
// them, and its Plan may have a group a series. A memory whose groups are in
// another array - read afresh, or grown past the array it had - is looked at
// from its start again, which growing by a share of itself keeps in step with
// the groups.
func (stream *streamedExecution) absentByTheSlot(snapshot execution.NoDataMemorySnapshot) map[string]struct{} {
	if len(snapshot.Groups) == 0 {
		return nil
	}
	absent := stream.noDataAbsent[snapshot.Identity]
	if absent == nil {
		absent = &absentGroups{}
		if stream.noDataAbsent == nil {
			stream.noDataAbsent = map[execution.PlanNoDataIdentity]*absentGroups{}
		}
		stream.noDataAbsent[snapshot.Identity] = absent
	}
	if absent.first != &snapshot.Groups[0] || absent.indexed > len(snapshot.Groups) {
		*absent = absentGroups{keys: map[string]struct{}{}}
	}
	for _, memory := range snapshot.Groups[absent.indexed:] {
		if stream.absentSince(memory) {
			absent.keys[memory.GroupKey] = struct{}{}
		}
	}
	absent.first, absent.indexed = &snapshot.Groups[0], len(snapshot.Groups)
	return absent.keys
}

// absentSince is whether a group's absence began at or before the Slot and
// still stands.
func (stream *streamedExecution) absentSince(memory execution.NoDataGroupMemory) bool {
	return memory.FirstAbsent != 0 && memory.FirstAbsent <= int64(stream.header.Contract.Slot.EvaluationTime)
}

// supplementNoDataGroupKeys is the two groups that answer for a series in
// its Plan's no-data memory (noDataStandingAt): its own and the whole item's.
// A series without every agg_dimension name has no group of its own that
// no-data tracks; the whole item still answers for it, and both are the
// whole item's then. Not found when the series has no PRIMARY record to
// project.
func (stream *streamedExecution) supplementNoDataGroupKeys(prepared preparedSeries, aggDimension []string) (string, string, bool) {
	inputs, err := stream.preparedInputs(prepared)
	if err != nil {
		return "", "", false
	}
	dimensions, found := primaryDimensions(inputs)
	if !found {
		return "", "", false
	}
	whole := nodata.WholeItemGroup().Key()
	own := whole
	if group, tracked := nodata.Project(dimensions, aggDimension); tracked {
		own = group.Key()
	}
	return own, whole, true
}

// readSupplementNoDataGroups reads, for each no-data Plan whose memory was
// found, the groups the supplement's own series answer to and no others: by
// name, a segment of keys an HMGET (execution.NoDataRosterSegmentGroups), and
// never the memory whole. At 500,000 groups the whole read was one HGETALL of
// every group for a supplement of a few series, on every supplement. One of
// every series its read returned names none and reads the groups of each: its
// scope says which series it may decide, not that no absence was recorded.
//
// It decides what the whole read did: noDataStandingAt reads only a series'
// own group and the whole item's, so a memory holding just those - each one
// as the whole read decoded it, under the header's present-as-of - answers
// every series the same. A read that fails leaves the Plan's memory
// unavailable, as a whole read that failed did, and its series are withheld.
// Of the groups read only those recorded absent by the Slot are held, each
// once, on the Slot against its share.
func (stream *streamedExecution) readSupplementNoDataGroups(ctx context.Context, prepared []preparedSeries) error {
	if stream.supplement == nil || stream.supplement.unjudged || len(stream.noData.Items) == 0 {
		return nil
	}
	wanted := map[execution.PlanNoDataIdentity][]string{}
	named := map[execution.PlanNoDataIdentity]map[string]struct{}{}
	var plans []execution.PlanNoDataIdentity
	for _, series := range prepared {
		config := series.due.CompiledPlan.NoData()
		if config == nil || !stream.supplement.scoped(series.identity) {
			continue
		}
		own, whole, found := stream.supplementNoDataGroupKeys(series, config.AggDimension)
		if !found {
			continue
		}
		identity := series.due.NoDataIdentity()
		keys := named[identity]
		if keys == nil {
			keys = map[string]struct{}{}
			named[identity] = keys
			plans = append(plans, identity)
		}
		for _, key := range []string{own, whole} {
			if _, held := keys[key]; !held {
				keys[key] = struct{}{}
				wanted[identity] = append(wanted[identity], key)
			}
		}
	}
	var held uint64
	for _, identity := range plans {
		for index := range stream.noData.Items {
			snapshot := &stream.noData.Items[index]
			if snapshot.Identity != identity || snapshot.Status != execution.NoDataMemoryFound {
				continue
			}
			before := noDataMemoryBytes(*snapshot) + stream.absentGroupsBytes(*snapshot)
			stream.readSupplementGroupsOf(ctx, snapshot, wanted[identity])
			if after := noDataMemoryBytes(*snapshot) + stream.absentGroupsBytes(*snapshot); after > before {
				held += after - before
			}
		}
	}
	if held == 0 || stream.coordinator.budget.MaxRetainedBytes == 0 {
		return nil
	}
	if err := stream.reserveProvisionalAt(ctx, 0, held, stream.reservationPhase(noDataReservationPhase), retainPhaseState); err != nil {
		return err
	}
	stream.retainedCharged(retainPhaseState, held)
	return nil
}

// readSupplementGroupsOf reads keys of one found memory into its snapshot, or
// marks the memory unavailable when a read of them fails.
func (stream *streamedExecution) readSupplementGroupsOf(ctx context.Context, snapshot *execution.NoDataMemorySnapshot, keys []string) {
	segment := execution.NoDataRosterSegmentGroups
	for start := 0; start < len(keys); start += segment {
		result, err := stream.coordinator.ports.NoData.ReadNoDataGroups(ctx, execution.NoDataGroupsRequest{
			Identity: snapshot.Identity, Keys: keys[start:min(start+segment, len(keys))], PresentAsOf: snapshot.PresentAsOf,
		})
		if err == nil && result.Status != execution.NoDataMemoryFound {
			snapshot.Status, snapshot.ReasonCode, snapshot.Groups = result.Status, result.ReasonCode, nil
			return
		}
		if err != nil {
			snapshot.Status, snapshot.Groups = execution.NoDataMemoryUnavailable, nil
			snapshot.ReasonCode = execution.ReasonCode(contract.ReasonRedisUnavailable)
			return
		}
		absent := stream.absentByTheSlot(*snapshot)
		for _, group := range result.Groups {
			if _, held := absent[group.GroupKey]; !held && group.GroupKey != "" && stream.absentSince(group) {
				snapshot.Groups = append(snapshot.Groups, group)
			}
		}
	}
}

// absentGroupsBytes is what the lookup of snapshot's absent groups holds
// beside their keys, which are the snapshot's own.
func (stream *streamedExecution) absentGroupsBytes(snapshot execution.NoDataMemorySnapshot) uint64 {
	keys := uint64(len(stream.absentByTheSlot(snapshot)))
	if keys == 0 {
		return 0
	}
	return noDataCloseMapHeaderBytes + max((keys+noDataCloseMapGroupFill-1)/noDataCloseMapGroupFill, 1)*noDataCloseMapGroupBytes
}

// guardsAsOfSlot is the gap markers a supplement of the Slot evaluates
// under: the ones loaded, and a marker cleared at the Slot or after it read
// as open. A clearing at the Slot's version or later means the marker stood
// when the Slot was evaluated, and the Slot's NORMAL was withheld under it;
// deciding the Slot again without it would reach a NORMAL the Slot itself
// could not have. A marker opened after the Slot is loaded as it stands and
// withholds too, which is the side a supplement may err on: it may withhold
// a NORMAL the Slot would have reached, and never reach one the Slot would
// have withheld.
func guardsAsOfSlot(header execution.InternalExecutionHeader, loaded execution.GapLoadResult) (execution.GapLoadResult, error) {
	guards := execution.GapLoadResult{Items: append([]execution.GapGuardSnapshot(nil), loaded.Items...)}
	for index, marker := range guards.Items {
		if marker.Status != execution.GapClearedTombstone {
			continue
		}
		due, found := duePlan(header.DuePlans, marker.Identity.Plan)
		if !found {
			continue
		}
		version, err := execution.BuildApplyVersion(header.Contract, due.StateApplyEpoch)
		if err != nil {
			return execution.GapLoadResult{}, err
		}
		if execution.CompareApplyVersion(marker.PersistedApplyVersion, version) == execution.ApplyVersionPersistedOlder {
			continue
		}
		marker.Status = execution.GapFound
		marker.Scopes = []execution.GapScopeState{{Status: execution.GapStatusGapped,
			ReasonCode: execution.ReasonCode(contract.ReasonHistoryGapped), RequiredFullSlots: 1}}
		guards.Items[index] = marker
	}
	return guards, nil
}

// finalizeSupplement writes, Plan by Plan, what the supplement decided: the
// events first and the State after them, as a Slot writes them, and between
// them the no-data end index (keepSupplementedEnds). What it does
// not write is by name: a Plan whose activation moved since the Slot, or whose
// side effects are no longer admitted, is config_drift; a series whose State
// write would not be the next one is crossed_t; a series that ended with
// nothing to write, or whose output or State was refused, is withheld.
//
// A refusal that is the store or the sink being unavailable returns, as it
// does for a Slot, and nothing after it is written; what was written before
// it stays, and a supplement run again finds those series at the Slot.
func (coordinator *SlotExecutionCoordinator) finalizeSupplement(
	ctx context.Context,
	request execution.SlotExecutionRequest,
	stream *streamedExecution,
) error {
	run := stream.supplement
	activations, err := coordinator.loadActivations(ctx, duePlanActivationRequest(request.Contract, stream.header.DuePlans))
	if err != nil {
		return fmt.Errorf("alarmd worker: supplement activation read: %w", err)
	}
	drifted, _ := changedDuePlanActivations(stream.header.DuePlans, activations)
	// A Plan being made to warm again is one the control plane has restarted;
	// its marker is the Slot path's to write, and until then it is not the
	// Plan the Slot was frozen with.
	for _, fact := range unsatisfiedForcedWarmingActivations(activations, stream.gaps, drifted).Facts {
		drifted[fact.Key()] = struct{}{}
	}
	plans := stream.withWindow().Plans
	sort.Slice(plans, func(left, right int) bool { return lessPlanIdentity(plans[left].Plan, plans[right].Plan) })
	stateIndex := indexStatePreflight(stream.state)
	for _, planResult := range plans {
		due, ok := duePlan(stream.header.DuePlans, planResult.Plan)
		if !ok {
			return errors.New("alarmd worker: supplemented plan is not due")
		}
		evaluated := run.evaluated[planResult.Plan]
		if _, moved := drifted[due.Key()]; moved {
			run.facts.ConfigDrift += len(evaluated)
			continue
		}
		admitted, err := coordinator.supplementAdmitted(ctx, request, due)
		if err != nil {
			return err
		}
		if !admitted {
			run.facts.ConfigDrift += len(evaluated)
			continue
		}
		before := run.facts.Admitted
		if err := coordinator.writeSupplementedPlan(ctx, request, stream, due, planResult, stateIndex, evaluated); err != nil {
			return err
		}
		if coordinator.generations.moved(request.Contract.Slot.QueryGroup, due) {
			run.facts.GenerationMoved += run.facts.Admitted - before
		}
	}
	return nil
}

// writeSupplementedPlan writes one Plan's supplemented series.
func (coordinator *SlotExecutionCoordinator) writeSupplementedPlan(
	ctx context.Context,
	request execution.SlotExecutionRequest,
	stream *streamedExecution,
	due execution.DuePlan,
	planResult execution.PlanEvaluationResult,
	stateIndex map[execution.StateKeyIdentity]int,
	evaluated map[execution.SeriesIdentityDigest]uint64,
) error {
	run := stream.supplement
	stateResults := append([]execution.StateEvaluation(nil), planResult.StateResults...)
	sort.Slice(stateResults, func(left, right int) bool {
		return lessStateIdentity(stateResults[left].Mutation.Identity, stateResults[right].Mutation.Identity)
	})
	mutations := make([]execution.StateMutation, 0, len(stateResults))
	eventsByState := make(map[execution.StateKeyIdentity][]contract.TriggerEventV1, len(stateResults))
	withoutMessageByState := make(map[execution.StateKeyIdentity][]execution.EventWithoutMessage)
	decided := make(map[execution.SeriesIdentityDigest]struct{}, len(stateResults))
	for _, stateResult := range stateResults {
		identity := stateResult.Mutation.Identity
		position, found := stateIndex[identity]
		if !found {
			return errors.New("alarmd worker: supplement evaluation returned state without preflight view")
		}
		decided[identity.SeriesIdentityDigest] = struct{}{}
		classified := execution.ClassifyStateMutationDetail(stream.state.Items[position], stateResult.Mutation)
		switch classified.Disposition {
		case execution.StateProceed:
			mutations = append(mutations, stateResult.Mutation)
			eventsByState[identity] = append([]contract.TriggerEventV1(nil), stateResult.Events...)
			if len(stateResult.WithoutMessage) != 0 {
				withoutMessageByState[identity] = stateResult.WithoutMessage
			}
		case execution.StateAlreadyApplied:
			run.facts.CrossedT++
		default:
			// The view was read in this execution and compared older than the
			// Slot; a mutation that is not the next write against it is a
			// defect of the evaluation, as it is on the Slot path.
			return fmt.Errorf("alarmd worker: supplement state mutation preflight: %s", classified.Disposition)
		}
	}
	for series := range evaluated {
		if _, found := decided[series]; !found {
			run.facts.Withheld++
		}
	}
	if len(mutations) == 0 {
		return nil
	}
	retention, err := execution.DeriveStateRetentionRequirement(due.CompiledPlan)
	if err != nil {
		return fmt.Errorf("alarmd worker: %w", err)
	}
	horizon := coordinator.stateHorizon(due)
	planCtx := observability.ContextWithTraceFields(ctx, observability.TraceFields{
		StrategyID: due.Identity.StrategyID, BusinessID: due.Identity.BusinessID})
	rejected, encodedBytes, held, err := coordinator.admitState(planCtx, request.Operation, request.Contract, retention, horizon, mutations)
	if err != nil {
		return err
	}
	defer held.release()
	accepted := make([]execution.StateMutation, 0, len(mutations)-len(rejected))
	acceptedBytes := make([]admittedState, 0, len(mutations)-len(rejected))
	for index, mutation := range mutations {
		if _, refused := rejected[mutation.Identity]; refused {
			run.facts.Withheld++
			run.facts.Refused++
			continue
		}
		accepted = append(accepted, mutation)
		acceptedBytes = append(acceptedBytes, encodedBytes[index])
	}
	held.settle(acceptedBytes)
	coordinator.oneCrossing(request.Contract.Slot, due, accepted, eventsByState)
	if w, ok := alertWindow(request.Contract.Slot, due); ok && coordinator.ports.AlertWindows != nil && len(eventsByState) > 0 {
		wait, err := coordinator.selectPieceAlerts(ctx, request.Contract.Slot, w, accepted, eventsByState)
		if err != nil {
			return err
		}
		if len(wait) > 0 {
			run.waitingForAlerts = true
			k := 0
			for i, m := range accepted {
				if wait[m.Identity] {
					run.facts.Withheld++
					continue
				}
				accepted[k], acceptedBytes[k] = m, acceptedBytes[i]
				k++
			}
			accepted, acceptedBytes = accepted[:k], acceptedBytes[:k]
		}
	}
	events, withoutMessage := outputsOf(accepted, eventsByState, withoutMessageByState)
	prepareTriggerEvents(due, events)
	if err := coordinator.writeEvents(ctx, request.Operation, due, events, withoutMessage); err != nil {
		if notWritten, partial := outputNotWritten(err); partial {
			// The series whose events the sink would not represent keep the
			// State they had, as on the Slot path; the rest go on.
			kept, keptBytes, keepErr := withoutSeriesNotWritten(accepted, acceptedBytes, eventsByState, notWritten)
			if keepErr != nil {
				return keepErr
			}
			run.facts.Withheld += len(accepted) - len(kept)
			run.facts.Refused += len(accepted) - len(kept)
			accepted, acceptedBytes = kept, keptBytes
			held.settle(acceptedBytes)
		} else {
			if outputCutShort(err) {
				coordinator.observeOutputUnapplied(planCtx, request.Operation, accepted, eventsByState, withoutMessageByState, err)
			}
			_, deferred := outputDeferralReason(err)
			_, refused := outputRejectionReason(err)
			if !deferred && !refused && !isRetryableOutputDependency(err) {
				return err
			}
			// Written or not, the Plan's State stays where it was: State
			// follows the acknowledgement. A supplement is not retried here;
			// the series are counted, and left to the Slots after or to the
			// round it is of a missed one for (missedRounds.supplement).
			run.facts.Withheld += len(accepted)
			run.facts.Refused += len(accepted)
			if !refused && outputAway(err) {
				run.facts.Unsent += len(accepted)
			}
			return nil
		}
	}
	if len(accepted) == 0 {
		return nil
	}
	if err := coordinator.confirmPieceAlerts(ctx, request.Contract.Slot, due, accepted, eventsByState); err != nil {
		return err
	}
	if err := coordinator.keepSupplementedEnds(planCtx, request, stream, due, planResult.NoDataEnds, accepted); err != nil {
		return err
	}
	rejectedApply, err := coordinator.applyState(ctx, request.Operation, request.Contract, request.OwnerFence,
		request.ContentScope, retention, horizon, accepted, acceptedBytes)
	if err != nil {
		coordinator.observeOutputUnapplied(planCtx, request.Operation, accepted, eventsByState, withoutMessageByState, err)
		return err
	}
	for _, mutation := range accepted {
		if reason, terminal := rejectedApply[mutation.Identity]; terminal {
			return fmt.Errorf("alarmd worker: deterministic State apply violates its successful admission contract: %s", reason)
		}
		run.facts.Admitted++
		run.facts.Points += evaluated[mutation.Identity.SeriesIdentityDigest]
	}
	return nil
}

// keepSupplementedEnds puts in the Plan's no-data end index what the
// supplement says of the alerts of the series it writes: an alert it opened
// whose series does not come again has no later round to put it there, and
// would never end. It only puts entries and moves them on; which leave the
// index is for the rounds after to decide.
//
// The events are out and the State is not written yet, so a write that fails
// is an error as the State's is: a series whose State is not at the Slot is
// decided again, one whose State is there never is.
func (coordinator *SlotExecutionCoordinator) keepSupplementedEnds(ctx context.Context, request execution.SlotExecutionRequest,
	stream *streamedExecution, due execution.DuePlan, said []execution.NoDataEndUpdate, written []execution.StateMutation) error {
	loaded, read := stream.noDataEnds[due.Identity]
	if !read || loaded.Unavailable {
		return nil
	}
	series := make(map[execution.SeriesIdentityDigest]struct{}, len(written))
	for _, mutation := range written {
		series[mutation.Identity.SeriesIdentityDigest] = struct{}{}
	}
	var updates []execution.NoDataEndUpdate
	for _, update := range said {
		if _, found := series[update.Entry.Series]; found {
			updates = append(updates, update)
		}
	}
	decision := decideNoDataEnds(due, noDataEndPlan{loaded: loaded}, updates, nil, 0, MaxNoDataEndEntriesPerPlan)
	if decision.overflow > 0 {
		coordinator.observeNoDataEnds(ctx, request, due.Identity, observability.NoDataEndOverflow, decision.overflow)
	}
	if len(decision.write.Puts) == 0 {
		return nil
	}
	if piecesNoDataEnds(due) && len(loaded.Entries) == 0 {
		// A Plan takes up its sources' entries while its own index holds
		// none (carryPieceNoDataEnds): until it has, one put here would lose
		// it all of theirs.
		consumed, err := stream.consumedOnce(ctx)
		if err != nil {
			return fmt.Errorf("alarmd worker: supplement no-data end index: %w", err)
		}
		if at, done := consumed[due.Key()]; !done || at < due.ShardSources.From {
			return nil
		}
	}
	write := execution.NoDataEndWrite{Key: loaded.Key, Puts: decision.write.Puts, TTL: noDataEndTTL(due)}
	carry, carried := stream.noDataEndCarries[due.Identity]
	if carried {
		write = withCarriedEnds(write, carry)
	}
	cleared, err := coordinator.beforeWrite(ctx, true)
	if err != nil {
		return err
	}
	if err := execution.EnterCommit(cleared, execution.SlotStageState); err != nil {
		return err
	}
	if err := coordinator.ports.NoDataEnds.ApplyNoDataEnds(cleared, write); err != nil {
		return fmt.Errorf("alarmd worker: supplement no-data end index: %w", err)
	}
	if carried && !carry.shared {
		if err := coordinator.ports.NoDataEnds.ApplyNoDataEnds(cleared, clearCarriedEnds(carry, write)); err != nil {
			coordinator.observeNoDataCarry(ctx, request.Operation, NoDataCarryEndsPreviousNotCleared, 1)
		}
	}
	return nil
}

// supplementAdmitted asks the side-effect admission about one Plan, as a
// Slot asks it before writing: a refusal - the Plan no longer admitted at
// the Slot's epoch, or a fence the store turns away - is an answer, and only
// a failure to ask is an error.
func (coordinator *SlotExecutionCoordinator) supplementAdmitted(
	ctx context.Context,
	request execution.SlotExecutionRequest,
	due execution.DuePlan,
) (bool, error) {
	started := time.Now()
	result, err := coordinator.ports.Admission.Check(ctx, execution.SideEffectAdmissionRequest{
		Contract: request.Contract, Plan: due.Key(), StateApplyEpoch: due.StateApplyEpoch, OwnerFence: request.OwnerFence,
	})
	if err == nil {
		err = result.Validate()
	}
	reason := result.ReasonCode
	named, fenced := ownership.RefusalReason(err)
	if fenced && reason == "" {
		reason = execution.ReasonCode(named)
	}
	coordinator.observe(ctx, observability.ComponentState, observability.StageSideEffectAdmission, request.Operation, started, "", reason, err)
	switch {
	case fenced:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("alarmd worker: supplement side-effect admission: %w", err)
	default:
		return result.Admitted, nil
	}
}

// primaryDimensions is the dimensions of a series' first primary record, as
// no-data groups read them.
func primaryDimensions(inputs []execution.SeriesEvaluationInputRequest) (map[string]string, bool) {
	for _, input := range inputs {
		for _, binding := range input.Inputs {
			if binding.Role != execution.InputRolePrimary || binding.View == nil {
				continue
			}
			if record, ok := binding.View.Record(0); ok {
				return dimensionText(record.Dimensions()), true
			}
		}
	}
	return nil, false
}

// primaryPoints is how many points of the read a series was evaluated on:
// its primary input's records. Every Level reads the same primary rows, so
// the first primary binding answers for all of them.
func primaryPoints(inputs []execution.SeriesEvaluationInputRequest) uint64 {
	for _, input := range inputs {
		for _, binding := range input.Inputs {
			if binding.Role == execution.InputRolePrimary && binding.View != nil {
				return uint64(binding.View.Len())
			}
		}
	}
	return 0
}
