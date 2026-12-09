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
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// gapLoader reads gap markers: a Slot's own reads, budgeted as its markers are,
// or an early judgment's.
type gapLoader func(context.Context, execution.GapLoadRequest) (execution.GapLoadResult, error)

// consumedReader reads which of the group's Plans consumed their pieces'
// sources (execution.ScheduleProgress.SourcesConsumed), each by the cutover
// it consumed.
type consumedReader func(context.Context) (map[execution.PlanKey]execution.EvaluationTime, error)

// pieceSourceReads is how takeUpPieceGaps reads a round's pieces' sources and
// what it tells of them.
type pieceSourceReads struct {
	consumed consumedReader
	load     gapLoader
	// progress reads a source group's Progress, for whether it settled past
	// the cutover (016 B9 6.1); now is the round's clock against the wait's
	// deadline.
	progress func(context.Context, execution.QueryGroupIdentity) (execution.ProgressLoadResult, error)
	now      func() time.Time
	// observe, where set, hears how each Plan that read its sources took
	// them up (observability.PieceInheritedResults); unsettled, where set,
	// hears each source group a Plan took up past the wait's deadline
	// unsettled, where its Progress stood.
	observe   func(result string)
	unsettled func(ctx context.Context, due execution.DuePlan, source execution.QueryGroupIdentity, nextSlot execution.EvaluationTime)
	// progressOf, where set, is the source groups' Progress the round has read, shared with the no-data memories'
	// take-up; otherwise the take-up keeps its own.
	progressOf map[execution.QueryGroupIdentity]progressRead
}

// takeUpPieceGaps has the marker of each due Plan whose activation names its
// piece's sources stand, in gaps, for what those sources give it - where its
// own marker was not written since they were named and it has not consumed
// them (016 B9 6.1). In that order, and reading no further than it must: a
// Plan whose own marker is newer than its sources reads nothing; what the
// group consumed is read once, for the first Plan whose own marker leaves the
// question open; a Plan that consumed its sources at their cutover never
// reads them again.
//
// What stands for a Plan's marker is found, its sources' scopes and their
// state (mergeSourceScopes) under the Plan's own schedule - a source's would
// start its counts over (execution.PlanGapRecoveryMutation) - and its own
// marker's revision, version and digest, none where it has none: its write is
// checked against its own marker, never a source's. It is marked taken from
// the sources at their cutover, held where it holds a scope; a Plan whose
// sources hold nothing to carry, or whose own marker is newer, is marked
// taken and not held.
//
// Sources that cannot be read, or what the group consumed that cannot be,
// leave the Plan under its own marker this round, unmarked; the round goes
// on. Where the round then writes the Plan's own marker, the Plan has started
// from nothing - its next round finds its own marker newer than its sources
// and reads them no more; otherwise its next round asks again.
//
// reads.observe hears how each Plan that read its sources took them up; a
// Plan that read none is not heard.
func takeUpPieceGaps(ctx context.Context, contractRef execution.FrozenExecutionContractRef, duePlans []execution.DuePlan,
	items []execution.PlanGapLoadItem, gaps execution.GapLoadResult, reads pieceSourceReads) (execution.GapLoadResult, error) {
	consumed, load, observe := reads.consumed, reads.load, reads.observe
	var groupConsumed map[execution.PlanKey]execution.EvaluationTime
	consumedRead, consumedUnread := false, false
	// Each source group's Progress, read once for every Plan cut from it.
	progressOf := reads.progressOf
	if progressOf == nil {
		progressOf = make(map[execution.QueryGroupIdentity]progressRead)
	}
	heard := func(result string) {
		if observe != nil {
			observe(result)
		}
	}
	taken := gaps
	for _, due := range duePlans {
		sources := due.ShardSources
		if sources == nil {
			continue
		}
		position, item := pieceGapPosition(taken, items, due.GapIdentity())
		if position < 0 {
			continue
		}
		own := taken.Items[position]
		switch own.Status {
		case execution.GapFound, execution.GapClearedTombstone:
			if own.PersistedApplyVersion.StateApplyEpoch >= sources.Since {
				taken = withPieceGap(taken, position, own, &execution.PieceSourcesTaken{From: sources.From})
				continue
			}
		case execution.GapMissing:
		default:
			// Its own marker unreadable: the round meets it as it would.
			continue
		}
		if !consumedRead {
			var err error
			groupConsumed, err = consumed(ctx)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return execution.GapLoadResult{}, ctxErr
				}
				consumedUnread = true
			}
			consumedRead = true
		}
		if consumedUnread {
			heard(observability.PieceInheritedConsumedUnread)
			continue
		}
		if at, done := groupConsumed[due.Key()]; done && at >= sources.From {
			continue
		}
		unsettled, settledRead, err := unsettledSources(ctx, due, reads.progress, progressOf)
		if err != nil {
			return execution.GapLoadResult{}, err
		}
		if !settledRead {
			heard(observability.PieceInheritedSourceUnread)
			continue
		}
		pastDeadline := len(unsettled) != 0 && reads.now != nil &&
			reads.now().UnixMilli() > sourcesSettleDeadline(due, contractRef.ReadHoldMillis)
		if len(unsettled) != 0 && !pastDeadline {
			// Waits, the round retried by the wait's name: its sources
			// unread, nothing taken up (dispositionFromLoads).
			taken = withPieceGap(taken, position, execution.GapGuardSnapshot{Identity: own.Identity, Status: execution.GapUnavailable,
				ReasonCode: execution.ReasonCode(contract.ReasonPieceSourceUnsettled)}, nil)
			continue
		}
		scopes, read, err := readPieceSources(ctx, contractRef, due, item, load)
		if err != nil {
			return execution.GapLoadResult{}, err
		}
		if !read {
			heard(observability.PieceInheritedSourceUnread)
			continue
		}
		if pastDeadline {
			// Taken up as they are, past their deadline: what the round may
			// lack is named, group by group.
			heard(observability.PieceInheritedSourceUnsettled)
			for _, source := range unsettled {
				if reads.unsettled != nil {
					reads.unsettled(ctx, due, source.group, source.nextSlot)
				}
			}
		}
		if len(scopes) == 0 {
			if !pastDeadline {
				heard(observability.PieceInheritedSourceEmpty)
			}
			taken = withPieceGap(taken, position, own, &execution.PieceSourcesTaken{From: sources.From})
			continue
		}
		if !pastDeadline {
			heard(observability.PieceInheritedTaken)
		}
		standing := own
		standing.Status, standing.Scopes, standing.LastScheduleRevision, standing.ReasonCode =
			execution.GapFound, scopes, due.ScheduleRevision, ""
		taken = withPieceGap(taken, position, standing, &execution.PieceSourcesTaken{From: sources.From, Held: true})
	}
	return taken, nil
}

// progressRead is a source group's Progress as read for the round: the Slot
// it stands at, none for a group without Progress, or unread.
type progressRead struct {
	nextSlot execution.EvaluationTime
	unread   bool
}

// unsettledSource is a group a piece was cut from that has not settled past
// the cutover, and the Slot its Progress stands at.
type unsettledSource struct {
	group    execution.QueryGroupIdentity
	nextSlot execution.EvaluationTime
}

// unsettledSources is the groups due's piece was cut from at this cutover -
// its sources' first level - that have not settled past it: the Slot each had
// in flight at the cutover not landed, its Progress short of it. A group
// without Progress never ran a Slot there, or is gone, and is settled. Only
// the first level is asked: the record keeps no cutover of the levels above
// (016 B9 6.1, known scope). read is false where a group's Progress could not
// be read. progress, when nil, takes every group as settled.
func unsettledSources(ctx context.Context, due execution.DuePlan,
	progress func(context.Context, execution.QueryGroupIdentity) (execution.ProgressLoadResult, error),
	progressOf map[execution.QueryGroupIdentity]progressRead) ([]unsettledSource, bool, error) {
	if progress == nil {
		return nil, true, nil
	}
	var unsettled []unsettledSource
	asked := make(map[execution.QueryGroupIdentity]bool)
	for _, source := range due.ShardSources.Levels[0] {
		if asked[source.QueryGroup] {
			continue
		}
		asked[source.QueryGroup] = true
		read, known := progressOf[source.QueryGroup]
		if !known {
			load, err := progress(ctx, source.QueryGroup)
			switch {
			case err != nil:
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, false, ctxErr
				}
				read.unread = true
			case load.Progress != nil:
				read.nextSlot = load.Progress.NextSlot
			}
			progressOf[source.QueryGroup] = read
		}
		if read.unread {
			return nil, false, nil
		}
		if read.nextSlot != 0 && read.nextSlot < due.ShardSources.From {
			unsettled = append(unsettled, unsettledSource{group: source.QueryGroup, nextSlot: read.nextSlot})
		}
	}
	return unsettled, true, nil
}

// sourcesSettleDeadline is when a piece stops waiting for its sources to
// settle, in Unix milliseconds: the deadline of the Slot a source group had in
// flight at the cutover - the one a period before it, due its completion
// offset on, a realtime Plan's two periods where its own is shorter - read as
// late as this round's read hold says (016 B9 6.1). Past it that Slot is no
// longer a live round: it lands as a replay, if at all, and waiting longer
// would only carry the piece's own first Slot, due a period later, past its
// deadline too. Same strategy, same period; a schedule that has no deadline
// waits for nothing.
func sourcesSettleDeadline(due execution.DuePlan, readHoldMillis int64) int64 {
	spec := due.ScheduleSpec
	spec.CompletionDeadlineOffsetSeconds = max(spec.CompletionOffsetSeconds(), int64(execution.RealtimeCompletionDeadlineOffsetSeconds))
	inFlight := due.ShardSources.From - execution.EvaluationTime(spec.EvaluationIntervalSeconds)
	deadline, ok := spec.HeldCompletionDeadlineUnixMilli(inFlight, readHoldMillis)
	if !ok {
		return 0
	}
	return deadline
}

// pieceGapPosition is where identity's marker stands in gaps, and the item it
// was read with; -1 where it was not read.
func pieceGapPosition(gaps execution.GapLoadResult, items []execution.PlanGapLoadItem, identity execution.PlanGapIdentity) (int, execution.PlanGapLoadItem) {
	for position, snapshot := range gaps.Items {
		if snapshot.Identity != identity {
			continue
		}
		for _, item := range items {
			if item.Identity == identity {
				return position, item
			}
		}
	}
	return -1, execution.PlanGapLoadItem{}
}

// withPieceGap is gaps with the marker at position standing as snapshot,
// marked taken; the gaps it was given are left as they were.
func withPieceGap(gaps execution.GapLoadResult, position int, snapshot execution.GapGuardSnapshot,
	taken *execution.PieceSourcesTaken) execution.GapLoadResult {
	items := append([]execution.GapGuardSnapshot(nil), gaps.Items...)
	snapshot.PieceSources = taken
	items[position] = snapshot
	return execution.GapLoadResult{Items: items}
}

// readPieceSources reads due's sources, without renewing their markers, and
// is the held scopes they give it, merged. It reads up from each source that
// holds no marker, not from a whole level: the sources of the level above
// that share series with it (sharesSeriesWithAny) - those it was cut from, or
// was joined from - each read once. A source that holds a marker, even a
// cleared one, is not read past. read is false where a source could not be
// read.
func readPieceSources(ctx context.Context, contractRef execution.FrozenExecutionContractRef, due execution.DuePlan,
	own execution.PlanGapLoadItem, load gapLoader) ([]execution.GapScopeState, bool, error) {
	levels := due.ShardSources.Levels
	var held []execution.GapGuardSnapshot
	open := levels[0]
	for level := 0; level < len(levels) && len(open) > 0; level++ {
		if level > 0 {
			open = sharesSeriesWithAny(levels[level], open)
		}
		request := execution.GapLoadRequest{Contract: contractRef}
		sourceOf := make(map[execution.PlanGapIdentity]execution.ShardSource, len(open))
		for _, source := range open {
			identity := execution.PlanGapIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: execution.ShardOf(source.Shard)}
			if _, asked := sourceOf[identity]; asked {
				continue
			}
			sourceOf[identity] = source
			item := own
			item.Identity, item.WithoutRenewal = identity, true
			request.Items = append(request.Items, item)
		}
		if len(request.Items) == 0 {
			break
		}
		result, err := load(ctx, request)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, false, ctxErr
			}
			return nil, false, nil
		}
		var unmarked []execution.ShardSource
		for _, snapshot := range result.Items {
			switch snapshot.Status {
			case execution.GapFound:
				held = append(held, snapshot)
			case execution.GapClearedTombstone:
			case execution.GapMissing:
				unmarked = append(unmarked, sourceOf[snapshot.Identity])
			default:
				return nil, false, nil
			}
		}
		open = unmarked
	}
	return mergeSourceScopes(held), true, nil
}

// sharesSeriesWithAny is the sources of candidates that share series with any
// of below: a piece cut by series hash with another, a piece that is none
// with every piece (execution.SeriesHashPiecesShare); a piece cut otherwise
// with every piece, so that no history is passed over.
func sharesSeriesWithAny(candidates, below []execution.ShardSource) []execution.ShardSource {
	var sharing []execution.ShardSource
	for _, candidate := range candidates {
		for _, source := range below {
			if seriesPiecesShare(candidate.Shard, source.Shard) {
				sharing = append(sharing, candidate)
				break
			}
		}
	}
	return sharing
}

// seriesPiecesShare says two sources' pieces hold series in common.
func seriesPiecesShare(left, right *execution.ShardRef) bool {
	leftIndex, leftCount, leftKnown := seriesHashPlace(left)
	rightIndex, rightCount, rightKnown := seriesHashPlace(right)
	if !leftKnown || !rightKnown {
		return true
	}
	return execution.SeriesHashPiecesShare(leftIndex, leftCount, rightIndex, rightCount)
}

// seriesHashPlace is a piece's index and count, one of one for none; false
// for a piece cut otherwise than by series hash.
func seriesHashPlace(shard *execution.ShardRef) (int, int, bool) {
	if shard == nil || shard.IsZero() {
		return 0, 1, true
	}
	if shard.Dimension != execution.SeriesHashDimension || shard.Count <= 0 {
		return 0, 0, false
	}
	return shard.Index, shard.Count, true
}

// mergeSourceScopes is the scopes several sources hold, each at the worst any
// holds it: GAPPED over WARMING, the most full Slots any requires and the
// fewest any has seen, its reason and origin the worst holder's - the one
// requiring the most where two are as bad. The fewest seen is read for the
// round alone: a write counts from what is stored (016 B9 6.1). In the order
// a marker keeps them.
func mergeSourceScopes(sources []execution.GapGuardSnapshot) []execution.GapScopeState {
	merged := make(map[execution.GapScope]execution.GapScopeState)
	for _, source := range sources {
		for _, scope := range source.Scopes {
			current, held := merged[scope.Scope]
			if !held {
				merged[scope.Scope] = scope
				continue
			}
			worst := current
			if gapStatusRank(scope.Status) > gapStatusRank(current.Status) ||
				scope.Status == current.Status && scope.RequiredFullSlots > current.RequiredFullSlots {
				worst = scope
			}
			worst.RequiredFullSlots = max(current.RequiredFullSlots, scope.RequiredFullSlots)
			worst.ObservedFullSlots = min(current.ObservedFullSlots, scope.ObservedFullSlots)
			merged[scope.Scope] = worst
		}
	}
	scopes := make([]execution.GapScopeState, 0, len(merged))
	for _, scope := range merged {
		scopes = append(scopes, scope)
	}
	sort.Slice(scopes, func(left, right int) bool {
		if scopes[left].Scope.HasLevel != scopes[right].Scope.HasLevel {
			return !scopes[left].Scope.HasLevel
		}
		return scopes[left].Scope.LevelID < scopes[right].Scope.LevelID
	})
	return scopes
}

// gapStatusRank orders held statuses by how much they hold back: GAPPED most.
func gapStatusRank(status execution.GapStatus) int {
	if status == execution.GapStatusGapped {
		return 2
	}
	return 1
}

// sourcesConsumed is which of the group's Plans consumed their pieces'
// sources: as the Slot's request said them, from the Progress the Slot was
// navigated from, or - a request built without them - as the group's Progress
// says them now.
func (stream *streamedExecution) sourcesConsumed(ctx context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
	plans := []execution.PlanSourcesFrom(nil)
	if said := stream.request.SourcesConsumed; said != nil {
		plans = said.Plans
	} else {
		if observe := stream.coordinator.ports.ObservePieceConsumedRead; observe != nil {
			reason := observability.PieceConsumedReadUnknown
			switch {
			case stream.supplement != nil:
				reason = observability.PieceConsumedReadSupplement
			case stream.request.ExpiredRange != nil:
				reason = observability.PieceConsumedReadExpiredRange
			}
			observe(reason)
		}
		identity := execution.ProgressIdentity{QueryGroup: stream.header.Contract.Slot.QueryGroup}
		load, err := stream.coordinator.ports.Progress.LoadProgress(ctx, identity)
		if err != nil {
			return nil, err
		}
		if load.Progress != nil {
			plans = load.Progress.SourcesConsumed
		}
	}
	consumed := make(map[execution.PlanKey]execution.EvaluationTime, len(plans))
	for _, plan := range plans {
		consumed[plan.Plan] = plan.From
	}
	return consumed, nil
}

// observePieceGap hears how a Plan of the Slot took up its sources' gap
// markers.
func (stream *streamedExecution) observePieceGap(result string) {
	if observe := stream.coordinator.ports.ObservePieceInherited; observe != nil {
		observe(observability.PieceInheritedGap, result)
	}
}

// pieceSourceReads is how the Slot's stream reads its pieces' sources: its
// own budgeted reads, the Progress it was navigated from, the coordinator's
// clock; every Plan's take-up heard, and every source taken up unsettled
// written as a line.
func (stream *streamedExecution) pieceSourceReads() pieceSourceReads {
	if stream.piecesProgress == nil {
		stream.piecesProgress = make(map[execution.QueryGroupIdentity]progressRead)
	}
	return pieceSourceReads{consumed: stream.consumedOnce, load: stream.loadSourceGapFacts,
		progress: stream.sourceProgress, now: stream.coordinator.now, observe: stream.observePieceGap,
		unsettled: stream.observePieceSourceUnsettled, progressOf: stream.piecesProgress}
}

// sourceProgress reads a source group's Progress.
func (stream *streamedExecution) sourceProgress(ctx context.Context, group execution.QueryGroupIdentity) (execution.ProgressLoadResult, error) {
	return stream.coordinator.ports.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: group})
}

// observePieceSourceUnsettled writes the line of a source group due took up
// past the wait's deadline unsettled.
func (stream *streamedExecution) observePieceSourceUnsettled(ctx context.Context, due execution.DuePlan,
	source execution.QueryGroupIdentity, nextSlot execution.EvaluationTime) {
	ctx = observability.ContextWithTraceFields(ctx, observability.TraceFields{StrategyID: due.Identity.StrategyID,
		BusinessID: due.Identity.BusinessID})
	stream.coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentState, Stage: observability.StageRealtimePieceSourceUnsettled,
		Operation: observability.Operation(stream.request.Operation), Result: observability.ResultDegraded,
		ReasonCode: observability.ReasonCode(contract.ReasonPieceSourceUnsettled),
		Realtime: &observability.RealtimeHoldingFacts{SourceQueryGroup: string(source), SourceNextSlot: int64(nextSlot),
			Boundary: int64(due.ShardSources.From)},
	})
}
