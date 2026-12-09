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
	"crypto/rand"
	"encoding/hex"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// piecesConsumedRead is the Slot's one read of which Plans consumed their pieces' sources.
type piecesConsumedRead struct {
	consumed map[execution.PlanKey]execution.EvaluationTime
	err      error
}

// consumedOnce is sourcesConsumed read once a Slot, for the gap markers and the no-data memories both. A read the
// Slot's own context ended is not kept: the next asker reads again.
func (stream *streamedExecution) consumedOnce(ctx context.Context) (map[execution.PlanKey]execution.EvaluationTime, error) {
	if stream.piecesConsumed == nil {
		consumed, err := stream.sourcesConsumed(ctx)
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		stream.piecesConsumed = &piecesConsumedRead{consumed: consumed, err: err}
	}
	return stream.piecesConsumed.consumed, stream.piecesConsumed.err
}

// takeUpPieceNoData has the no-data memory of each due Plan whose activation names its piece's sources start from
// what those sources hold (016 B9 6.1, item 3), as the gap markers do (takeUpPieceGaps): where its own memory was not
// written since they were named and it has not consumed them, once they settled past the cutover. In that order,
// reading no further than it must, and what the group consumed and the source groups' Progress the gap markers' take-up
// read already.
//
// The sources are read up a level only from one that holds no record: a record, even one emptied to no group, is
// where the Plan ran, and the level above it is older (no-data memories are never deleted, only left to expire). One
// source holding a record is taken up: the round scans its groups in place of the piece's own (noDataCarried), its
// header's facts standing as the piece's - PresentAsOf, TrackingExhaustedAt, the manual closes; the roster version is
// left for the next write to derive. Where the piece holds an older record of its own, only that record's revision
// and version stand - what the write replaces it whole at (execution.NoDataRepresentationSources). The round relists
// and says every group it sees returned (nodata.CrossPieceTracking). Several sources holding records are not taken up
// here (a re-split joined back, 6b-2): counted unread, the Plan starts from its own.
//
// Sources that cannot be read, or what the group consumed that cannot be, leave the Plan on its own memory this
// round, counted; the round goes on. Sources not settled past the cutover hold the Plan's round as the gap markers'
// take-up does, by its marker.
func (stream *streamedExecution) takeUpPieceNoData(ctx context.Context, request execution.NoDataLoadRequest) error {
	for _, due := range stream.header.DuePlans {
		sources := due.ShardSources
		if sources == nil || due.CompiledPlan.NoData() == nil {
			continue
		}
		identity := due.NoDataIdentity()
		position := -1
		for index, snapshot := range stream.noData.Items {
			if snapshot.Identity == identity {
				position = index
			}
		}
		if position < 0 {
			continue
		}
		if marker, found := stream.gaps.Find(due.GapIdentity()); found && marker.Status == execution.GapUnavailable &&
			marker.ReasonCode == execution.ReasonCode(contract.ReasonPieceSourceUnsettled) {
			continue
		}
		own := stream.noData.Items[position]
		switch own.Status {
		case execution.NoDataMemoryFound:
			if own.PersistedApplyVersion.StateApplyEpoch >= sources.Since {
				continue
			}
		case execution.NoDataMemoryMissing:
		default:
			continue
		}
		consumed, err := stream.consumedOnce(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			stream.observePieceNoData(observability.PieceInheritedConsumedUnread)
			continue
		}
		if at, done := consumed[due.Key()]; done && at >= sources.From {
			continue
		}
		if stream.piecesProgress == nil {
			stream.piecesProgress = make(map[execution.QueryGroupIdentity]progressRead)
		}
		unsettled, settledRead, err := unsettledSources(ctx, due, stream.sourceProgress, stream.piecesProgress)
		if err != nil {
			return err
		}
		if !settledRead {
			stream.observePieceNoData(observability.PieceInheritedSourceUnread)
			continue
		}
		waited := stream.coordinator.now().UnixMilli() > sourcesSettleDeadline(due, stream.header.Contract.ReadHoldMillis)
		pastDeadline := len(unsettled) != 0 && waited
		if len(unsettled) != 0 && !pastDeadline {
			stream.holdPieceRound(due, contract.ReasonPieceSourceUnsettled)
			continue
		}
		var item execution.PlanNoDataLoadItem
		for _, asked := range request.Items {
			if asked.Identity == identity {
				item = asked
			}
		}
		found, outcome, err := stream.readPieceNoDataSources(ctx, request.Contract, due, item)
		if err != nil {
			return err
		}
		switch {
		case outcome == pieceSourcesUnavailable && !waited:
			// Read again once the store answers, as a source not settled is waited for: starting from nothing would
			// forget for good the groups absent there and not yet taken over.
			stream.holdPieceRound(due, contract.ReasonRedisUnavailable)
			continue
		case outcome == pieceSourcesUnavailable:
			// Past the wait: from nothing.
			stream.startPieceFromNothing(position, own)
			stream.observePieceNoData(observability.PieceInheritedSourceUnread)
			continue
		case outcome == pieceSourcesUnreadable:
			// A record this build cannot read stays unreadable: from nothing, at once.
			stream.startPieceFromNothing(position, own)
			stream.observePieceNoData(observability.PieceInheritedSourceUnreadable)
			continue
		}
		merged := false
		if len(found) > 1 || len(found) == 1 && due.Shard.IsZero() && !found[0].Identity.Shard.IsZero() {
			// Several sources holding records, a re-split joined back: their merge, taken up as one source's. A Plan
			// joined back unsplit merges even one piece's: the merge brings in piece 0's taken-over groups, where each
			// absence across pieces began.
			snapshot, status := stream.mergePieceSources(ctx, request.Contract, due, found, item)
			switch {
			case status == execution.NoDataMerged:
				found, merged = []execution.NoDataMemorySnapshot{snapshot}, true
			case status == execution.NoDataMergeUnreadable:
				stream.startPieceFromNothing(position, own)
				stream.observePieceNoData(observability.PieceInheritedSourceUnreadable)
				continue
			case !waited:
				// Lost to another merge, or the store did not answer: waited for as a read that failed.
				stream.holdPieceRound(due, contract.ReasonRedisUnavailable)
				continue
			default:
				stream.startPieceFromNothing(position, own)
				stream.observePieceNoData(observability.PieceInheritedSourceUnread)
				continue
			}
		}
		switch {
		case len(found) == 0 && own.Status == execution.NoDataMemoryMissing:
			if !pastDeadline {
				stream.observePieceNoData(observability.PieceInheritedSourceEmpty)
			}
			continue
		}
		carried := execution.NoDataMemorySnapshot{Identity: identity, Status: execution.NoDataMemoryMissing}
		if len(found) == 1 {
			carried = found[0]
		}
		if len(found) == 0 {
			// Sources holding nothing over an older record of the piece's own: the round starts from nothing all the
			// same, and its write replaces that record.
			if !pastDeadline {
				stream.observePieceNoData(observability.PieceInheritedSourceEmpty)
			}
		} else if merged {
			stream.observePieceNoData(observability.PieceInheritedMerged)
		} else if pastDeadline {
			stream.observePieceNoData(observability.PieceInheritedSourceUnsettled)
		} else {
			stream.observePieceNoData(observability.PieceInheritedTaken)
		}
		header := nodata.MergeSourceHeaders(found)
		standing := &stream.noData.Items[position]
		if own.Status == execution.NoDataMemoryFound {
			standing.Representation = execution.NoDataRepresentationSources
		}
		// The manual closes are the strategy's, read with its own header: they stand as read.
		standing.PresentAsOf, standing.TrackingExhaustedAt = header.PresentAsOf, header.TrackingExhaustedAt
		standing.RosterVersion, standing.Groups = "", nil
		if stream.noDataCarried == nil {
			stream.noDataCarried = make(map[execution.PlanNoDataIdentity]execution.NoDataMemorySnapshot)
		}
		stream.noDataCarried[identity] = carried
		if stream.noDataInherited == nil {
			stream.noDataInherited = make(map[execution.PlanIdentity]bool)
		}
		stream.noDataInherited[due.Identity] = true
	}
	return nil
}

// pieceSourcesOutcome is how a piece's sources' memories read: all of them, one not answered by the store - for now -
// or one this build cannot read.
type pieceSourcesOutcome int

const (
	pieceSourcesRead pieceSourcesOutcome = iota
	pieceSourcesUnavailable
	pieceSourcesUnreadable
)

// readPieceNoDataSources reads the headers of due's sources' memories, without renewing them, from the first level
// up: a source that holds no record is read past to the sources of the level above that share series with it
// (sharesSeriesWithAny), each read once; one that holds a record, even of no group, is not. found is the records read
// where all read.
func (stream *streamedExecution) readPieceNoDataSources(ctx context.Context, contractRef execution.FrozenExecutionContractRef,
	due execution.DuePlan, own execution.PlanNoDataLoadItem) ([]execution.NoDataMemorySnapshot, pieceSourcesOutcome, error) {
	levels := due.ShardSources.Levels
	var found []execution.NoDataMemorySnapshot
	open := levels[0]
	for level := 0; level < len(levels) && len(open) > 0; level++ {
		if level > 0 {
			open = sharesSeriesWithAny(levels[level], open)
		}
		request := execution.NoDataLoadRequest{Contract: contractRef}
		sourceOf := make(map[execution.PlanNoDataIdentity]execution.ShardSource, len(open))
		for _, source := range open {
			identity := execution.PlanNoDataIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: execution.ShardOf(source.Shard)}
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
		result, err := stream.coordinator.ports.NoData.ReadNoDataHeaders(ctx, request)
		if err == nil {
			err = execution.ValidateNoDataLoad(request, result)
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, pieceSourcesUnavailable, ctxErr
			}
			return nil, pieceSourcesUnavailable, nil
		}
		var unrecorded []execution.ShardSource
		for _, snapshot := range result.Items {
			switch snapshot.Status {
			case execution.NoDataMemoryFound:
				found = append(found, snapshot)
			case execution.NoDataMemoryMissing:
				unrecorded = append(unrecorded, sourceOf[snapshot.Identity])
			case execution.NoDataMemoryUnavailable:
				return nil, pieceSourcesUnavailable, nil
			default:
				return nil, pieceSourcesUnreadable, nil
			}
		}
		open = unrecorded
	}
	return found, pieceSourcesRead, nil
}

// mergePieceSources has due's several sources' memories merged into one record under its merge identity
// (execution.MergeShardOf) and reads that record's header, without renewing it, for the round to take up as one
// source's: piece 0's taken-over groups go in where the Plan is unsplit - a re-split joined back - and the start of
// an absence across pieces with them; a piece of a split judges those itself. Each merge is given a marker of its own.
// Its groups past the bound are dropped, heard; the record is cleared once the round is done with it.
func (stream *streamedExecution) mergePieceSources(ctx context.Context, contractRef execution.FrozenExecutionContractRef,
	due execution.DuePlan, found []execution.NoDataMemorySnapshot, own execution.PlanNoDataLoadItem,
) (execution.NoDataMemorySnapshot, execution.NoDataMergeStatus) {
	merger := stream.coordinator.ports.NoDataMerges
	if merger == nil {
		return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
	}
	var judged map[string]execution.CrossPieceJudgedGroup
	if due.Shard.IsZero() && stream.coordinator.ports.CrossPieces != nil {
		levels, err := execution.DeriveStateRetentionRequirement(due.CompiledPlan)
		if err != nil {
			return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
		}
		judged, err = stream.coordinator.ports.CrossPieces.ReadCrossPieceJudged(ctx,
			execution.CrossPieceJudgedIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration}, levels)
		if err != nil {
			return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
		}
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
	}
	target := execution.PlanNoDataIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: execution.MergeShardOf(due.Shard)}
	header := nodata.MergeSourceHeaders(found)
	result, err := merger.MergeNoDataSources(ctx, execution.NoDataMergeRequest{Target: target, Sources: found, Judged: judged,
		Limit: int(due.CompiledPlan.NoData().MaxGroups), Marker: []byte(hex.EncodeToString(nonce)), Merge: nodata.MergeSourceGroup,
		PresentAsOf: header.PresentAsOf, TrackingExhaustedAt: header.TrackingExhaustedAt, ApplyVersion: own.ApplyVersion,
		ScheduleRevision: own.ScheduleRevision, RosterVersion: found[0].RosterVersion})
	if err != nil || result.Status != execution.NoDataMerged {
		if err != nil {
			return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
		}
		return execution.NoDataMemorySnapshot{}, result.Status
	}
	if stream.noDataMerged == nil {
		stream.noDataMerged = make(map[execution.PlanIdentity]execution.PlanNoDataIdentity)
	}
	stream.noDataMerged[due.Identity] = target
	if result.Dropped > 0 {
		stream.observePieceNoData(observability.PieceInheritedTruncatedOverLimit)
		stream.coordinator.emitObservation(ctx, observability.Observation{
			Component: observability.ComponentState, Stage: observability.StageRealtimePieceSourcesTruncated,
			Operation: observability.Operation(stream.request.Operation), Result: observability.ResultDegraded,
			ReasonCode: observability.ReasonCode(contract.ReasonStateBudgetExceeded),
			Realtime:   &observability.RealtimeHoldingFacts{MergedKept: result.Groups, MergedDropped: result.Dropped},
		})
	}
	item := own
	item.Identity, item.WithoutRenewal = target, true
	request := execution.NoDataLoadRequest{Contract: contractRef, Items: []execution.PlanNoDataLoadItem{item}}
	headers, err := stream.coordinator.ports.NoData.ReadNoDataHeaders(ctx, request)
	if err == nil {
		err = execution.ValidateNoDataLoad(request, headers)
	}
	if err != nil || headers.Items[0].Status != execution.NoDataMemoryFound {
		return execution.NoDataMemorySnapshot{}, execution.NoDataMergeUnavailable
	}
	return headers.Items[0], execution.NoDataMerged
}

// clearPieceMerge clears the record due's round took up from its sources' merge, now the round is done with it: a
// large key left to expire is freed in one go, at a moment no one chose. A clear that fails is left to the record's
// lifetime.
func (stream *streamedExecution) clearPieceMerge(ctx context.Context, due execution.DuePlan) {
	target, merged := stream.noDataMerged[due.Identity]
	if !merged || stream.coordinator.ports.NoDataMerges == nil {
		return
	}
	delete(stream.noDataMerged, due.Identity)
	_ = stream.coordinator.ports.NoDataMerges.ClearNoDataMerge(ctx, target)
}

// startPieceFromNothing has the Plan whose own memory is at position start from nothing this round: over an older
// record of its own, the round reads no group and its write replaces that record whole at its revision.
func (stream *streamedExecution) startPieceFromNothing(position int, own execution.NoDataMemorySnapshot) {
	if own.Status != execution.NoDataMemoryFound {
		return
	}
	standing := &stream.noData.Items[position]
	standing.Representation = execution.NoDataRepresentationSources
	standing.PresentAsOf, standing.TrackingExhaustedAt, standing.RosterVersion, standing.Groups = 0, 0, "", nil
	if stream.noDataCarried == nil {
		stream.noDataCarried = make(map[execution.PlanNoDataIdentity]execution.NoDataMemorySnapshot)
	}
	stream.noDataCarried[own.Identity] = execution.NoDataMemorySnapshot{Identity: own.Identity, Status: execution.NoDataMemoryMissing}
}

// holdPieceRound holds due's round, by its gap marker, as the gap markers' take-up holds one whose sources have not
// settled past the cutover: the Slot is retried by reason (dispositionFromLoads).
func (stream *streamedExecution) holdPieceRound(due execution.DuePlan, reason string) {
	position, _ := pieceGapPosition(stream.gaps, stream.gapItems, due.GapIdentity())
	if position < 0 {
		return
	}
	held := stream.gaps.Items[position]
	stream.gaps = withPieceGap(stream.gaps, position, execution.GapGuardSnapshot{Identity: held.Identity,
		Status: execution.GapUnavailable, ReasonCode: execution.ReasonCode(reason)}, nil)
}

// observePieceNoData hears how a Plan of the Slot took up its sources' no-data memories.
func (stream *streamedExecution) observePieceNoData(result string) {
	if observe := stream.coordinator.ports.ObservePieceInherited; observe != nil {
		observe(observability.PieceInheritedNoData, result)
	}
}
