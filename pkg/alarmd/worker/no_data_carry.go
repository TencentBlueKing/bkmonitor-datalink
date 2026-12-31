// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package worker

import (
	"context"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// What a Worker found when it read a Plan's no-data state from the
// generation its activation carries it from (execution.NoDataCarry).
const (
	NoDataCarryMemoryCarried          = "memory_carried"
	NoDataCarryMemoryPreviousEmpty    = "memory_previous_empty"
	NoDataCarryMemoryPreviousUnread   = "memory_previous_unreadable"
	NoDataCarryEndsCarried            = "ends_carried"
	NoDataCarryEndsPreviousEmpty      = "ends_previous_empty"
	NoDataCarryEndsPreviousUnread     = "ends_previous_unreadable"
	NoDataCarryEndsPreviousNotCleared = "ends_previous_not_cleared"
	noDataCarryLoadScope              = "no_data_load"
)

// NoDataCarryLoadOutcomes are the outcomes in the order a reader groups them.
var NoDataCarryLoadOutcomes = []string{NoDataCarryMemoryCarried, NoDataCarryMemoryPreviousEmpty,
	NoDataCarryMemoryPreviousUnread, NoDataCarryEndsCarried, NoDataCarryEndsPreviousEmpty,
	NoDataCarryEndsPreviousUnread, NoDataCarryEndsPreviousNotCleared}

// observeNoDataCarry reports one no-data carry outcome for count Plans.
func (coordinator *SlotExecutionCoordinator) observeNoDataCarry(
	ctx context.Context, operation execution.Operation, outcome string, count int,
) {
	if count == 0 {
		return
	}
	coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentState, Stage: observability.StageStateCarried,
		Operation: observability.Operation(operation), Result: observability.ResultSuccess,
		StateCarry: &observability.StateCarryFacts{Scope: noDataCarryLoadScope, Result: outcome, Count: count},
	})
}

// carryNoDataMemory reads, for each Plan whose activation carries its no-data
// memory and whose own generation holds no record yet, the record of the
// generation it moved from, and has the round start from those groups.
//
// The round reads them as a memory its own generation does not hold: the
// snapshot stays MISSING and names no record, so the first write replaces
// the whole record under the new generation, and until then every round
// reads the old one again. Once the new generation holds a record the old
// one is never read. A previous record that cannot be read leaves the Plan
// on its own state, which is what it had without the carry; it is counted.
//
// The previous record is read as the Plan's own is, in parts (decision-020
// batch 8, 2.7): only its header here, which names what the round starts
// from, and its groups by segments as the round judges them (noDataCarried,
// decideNoDataRound). A supplement reads no groups of it at all: the
// snapshot it judges by stays MISSING, which records nothing absent at the
// Slot (noDataStandingAt), so the carried groups were never what it decided
// on.
func (stream *streamedExecution) carryNoDataMemory(ctx context.Context, request execution.NoDataLoadRequest) {
	var items []execution.PlanNoDataLoadItem
	carried := map[execution.PlanNoDataIdentity]execution.PlanNoDataIdentity{}
	for _, due := range stream.header.DuePlans {
		carry := due.NoDataCarry
		if carry == nil || !carry.Memory || due.CompiledPlan.NoData() == nil {
			continue
		}
		identity := due.NoDataIdentity()
		snapshot, found := stream.noData.Find(identity)
		if !found || snapshot.Status != execution.NoDataMemoryMissing {
			continue
		}
		for _, item := range request.Items {
			if item.Identity != identity {
				continue
			}
			previous := item
			previous.Identity.StateGeneration = carry.From
			items = append(items, previous)
			carried[previous.Identity] = identity
		}
	}
	if len(items) == 0 {
		return
	}
	operation := stream.request.Operation
	previousRequest := execution.NoDataLoadRequest{Contract: request.Contract, Items: items}
	loaded, err := stream.coordinator.ports.NoData.ReadNoDataHeaders(ctx, previousRequest)
	if err == nil {
		err = execution.ValidateNoDataLoad(previousRequest, loaded)
	}
	if err != nil {
		stream.coordinator.observeNoDataCarry(ctx, operation, NoDataCarryMemoryPreviousUnread, len(items))
		return
	}
	outcomes := map[string]int{}
	for _, previous := range loaded.Items {
		switch previous.Status {
		case execution.NoDataMemoryFound:
		case execution.NoDataMemoryMissing:
			outcomes[NoDataCarryMemoryPreviousEmpty]++
			continue
		default:
			outcomes[NoDataCarryMemoryPreviousUnread]++
			continue
		}
		identity := carried[previous.Identity]
		for index := range stream.noData.Items {
			snapshot := &stream.noData.Items[index]
			if snapshot.Identity != identity {
				continue
			}
			if stream.noDataCarried == nil {
				stream.noDataCarried = make(map[execution.PlanNoDataIdentity]execution.NoDataMemorySnapshot)
			}
			stream.noDataCarried[identity] = previous
			snapshot.PresentAsOf = previous.PresentAsOf
			snapshot.RosterVersion = previous.RosterVersion
			snapshot.TrackingExhaustedAt = previous.TrackingExhaustedAt
			outcomes[NoDataCarryMemoryCarried]++
		}
	}
	for _, outcome := range NoDataCarryLoadOutcomes {
		stream.coordinator.observeNoDataCarry(ctx, operation, outcome, outcomes[outcome])
	}
}

// noDataEndCarry is the entries a Plan's no-data end index took from the
// generation it moved from this round, and where from.
type noDataEndCarry struct {
	from    execution.NoDataEndKey
	entries []execution.NoDataEndEntry
	// shared is a source index the Plans of a split or joined strategy each take their own entries from
	// (carryPieceNoDataEnds): it is not cleared once one holds its entries - another may not have taken its own yet -
	// and expires as an index no Plan writes.
	shared bool
}

// carryNoDataEnds reads, for each Plan whose activation carries its no-data
// end index and whose own index is empty, the index of the generation it
// moved from, and has the round decide on those entries. Only entries of a
// Level that still ends on no data are taken: the others have nothing left
// to end them. The entries move: the round writes them under the new
// generation and then removes them from the old index, so an index the new
// generation later empties by ending its alerts does not take them again.
func (stream *streamedExecution) carryNoDataEnds(ctx context.Context, index execution.NoDataEndIndex) {
	var keys []execution.NoDataEndKey
	plans := map[execution.NoDataEndKey]execution.DuePlan{}
	for _, due := range stream.header.DuePlans {
		carry := due.NoDataCarry
		loaded, read := stream.noDataEnds[due.Identity]
		if carry == nil || !carry.Ends || !read || loaded.Unavailable || len(loaded.Entries) != 0 || loaded.Undecodable != 0 {
			continue
		}
		key := noDataEndKeyOf(due, carry.From)
		keys = append(keys, key)
		plans[key] = due
	}
	if len(keys) == 0 {
		return
	}
	operation := stream.request.Operation
	previous, err := index.LoadNoDataEnds(ctx, keys)
	if err != nil {
		stream.coordinator.observeNoDataCarry(ctx, operation, NoDataCarryEndsPreviousUnread, len(keys))
		return
	}
	outcomes := map[string]int{}
	for _, item := range previous {
		due, asked := plans[item.Key]
		if !asked {
			continue
		}
		if item.Unavailable {
			outcomes[NoDataCarryEndsPreviousUnread]++
			continue
		}
		var entries []execution.NoDataEndEntry
		for _, entry := range item.Entries {
			if levelTracksAbsence(due, entry.LevelID) {
				entries = append(entries, entry)
			}
		}
		if len(entries) == 0 {
			outcomes[NoDataCarryEndsPreviousEmpty]++
			continue
		}
		loaded := stream.noDataEnds[due.Identity]
		loaded.Entries = entries
		stream.noDataEnds[due.Identity] = loaded
		if stream.noDataEndCarries == nil {
			stream.noDataEndCarries = map[execution.PlanIdentity]noDataEndCarry{}
		}
		stream.noDataEndCarries[due.Identity] = noDataEndCarry{from: item.Key, entries: entries}
		outcomes[NoDataCarryEndsCarried]++
	}
	for _, outcome := range NoDataCarryLoadOutcomes {
		stream.coordinator.observeNoDataCarry(ctx, operation, outcome, outcomes[outcome])
	}
}

// carryPieceNoDataEnds has a Plan whose activation names its piece's sources (016 B9), and whose own end index holds
// nothing, take up the entries of the sources' indexes that fall in it, as its gap markers and no-data memory take up
// theirs: the series of an alert open and absent as its group was split, or joined back, still ends on no data in
// the Plan that now reads the series. A piece split by series hash takes the series that hash into it, and only
// those: a series of another piece is absent from this piece's every answer, and ending it here would end an alert
// another piece still reads. A seeded entry (seedSeries) is of no piece and taken by none. A Plan joined back takes
// them all; a piece split by salt takes none - a series' salt is its row's, not derivable from the series - a known
// limit. The levels are read in order, the first holding an entry of the Plan taken. A Plan whose round waits for its
// sources takes up nothing until it runs, and one that has consumed them - written state of its own since their cutover
// - reads them no more: what it holds since is its own, and an entry it ended is not taken up again. The sources are
// not cleared: each piece takes its own from them, and they expire as indexes no Plan writes.
func (stream *streamedExecution) carryPieceNoDataEnds(ctx context.Context, index execution.NoDataEndIndex) {
	type wanted struct {
		due    execution.DuePlan
		levels [][]execution.NoDataEndKey
	}
	var keys []execution.NoDataEndKey
	var pieces []wanted
	outcomes := map[string]int{}
	if stream.supplement != nil {
		// A supplement re-reads a period: it takes up nothing, as it takes up no memory.
		return
	}
	for _, due := range stream.header.DuePlans {
		sources := due.ShardSources
		loaded, read := stream.noDataEnds[due.Identity]
		if !piecesNoDataEnds(due) || !read || len(loaded.Entries) != 0 || loaded.Undecodable != 0 {
			continue
		}
		if loaded.Unavailable {
			// Its own index unread: whether it holds entries of its own is not known, so its sources are not taken up
			// and not consumed.
			stream.noteNoDataEndsUntaken(due.Identity)
			outcomes[NoDataCarryEndsPreviousUnread]++
			continue
		}
		if _, carried := stream.noDataEndCarries[due.Identity]; carried {
			continue
		}
		if marker, found := stream.gaps.Find(due.GapIdentity()); found && marker.Status == execution.GapUnavailable &&
			marker.ReasonCode == execution.ReasonCode(contract.ReasonPieceSourceUnsettled) {
			continue
		}
		consumed, err := stream.consumedOnce(ctx)
		if err != nil {
			stream.noteNoDataEndsUntaken(due.Identity)
			outcomes[NoDataCarryEndsPreviousUnread]++
			continue
		}
		if at, done := consumed[due.Key()]; done && at >= sources.From {
			continue
		}
		piece := wanted{due: due}
		for _, level := range sources.Levels {
			var at []execution.NoDataEndKey
			for _, source := range level {
				key := execution.NoDataEndKey{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: execution.ShardOf(source.Shard)}
				at = append(at, key)
				keys = append(keys, key)
			}
			piece.levels = append(piece.levels, at)
		}
		pieces = append(pieces, piece)
	}
	operation := stream.request.Operation
	if len(keys) != 0 {
		read, err := index.LoadNoDataEnds(ctx, keys)
		if err != nil {
			for _, piece := range pieces {
				stream.noteNoDataEndsUntaken(piece.due.Identity)
			}
			outcomes[NoDataCarryEndsPreviousUnread] += len(pieces)
			pieces = nil
		}
		byKey := make(map[execution.NoDataEndKey]execution.NoDataEndLoaded, len(read))
		for _, item := range read {
			byKey[item.Key] = item
		}
		for _, piece := range pieces {
			stream.takePieceNoDataEnds(piece.due, piece.levels, byKey, outcomes)
		}
	}
	for _, outcome := range []string{NoDataCarryEndsCarried, NoDataCarryEndsPreviousEmpty, NoDataCarryEndsPreviousUnread} {
		if outcomes[outcome] != 0 {
			stream.coordinator.observeNoDataCarry(ctx, operation, outcome, outcomes[outcome])
		}
	}
}

// takePieceNoDataEnds takes up, for one Plan, the entries of the first level of its sources' indexes that holds one
// of its series, deduplicated, and counts how it went. A level with a source unread is taken from not at all, and
// the levels above it not read: what that source holds is not known, and taking the rest would have the Plan's own
// index hold entries, so that it never read that source again. The Plan is left untaken, to take them up next round.
func (stream *streamedExecution) takePieceNoDataEnds(due execution.DuePlan, levels [][]execution.NoDataEndKey,
	byKey map[execution.NoDataEndKey]execution.NoDataEndLoaded, outcomes map[string]int) {
	inPlan := func(series execution.SeriesIdentityDigest) bool {
		return due.Shard.IsZero() || execution.SeriesHashPiece(string(series), due.Shard.Count) == due.Shard.Index
	}
	var entries []execution.NoDataEndEntry
	var from execution.NoDataEndKey
	for _, level := range levels {
		seen := map[execution.NoDataEndEntryKey]struct{}{}
		for _, key := range level {
			if item, found := byKey[key]; !found || item.Unavailable {
				stream.noteNoDataEndsUntaken(due.Identity)
				outcomes[NoDataCarryEndsPreviousUnread]++
				return
			}
		}
		for _, key := range level {
			item := byKey[key]
			for _, entry := range item.Entries {
				if _, twice := seen[entry.Key()]; twice || !levelTracksAbsence(due, entry.LevelID) || !inPlan(entry.Series) {
					continue
				}
				if !due.Shard.IsZero() && entry.Series == seedSeries(entry.Fingerprint) {
					// Seeded by the Plan before it was split: under no series
					// of its own, whose piece it does not tell. No piece
					// seeds, and none could see the alert's series report.
					continue
				}
				seen[entry.Key()] = struct{}{}
				entries, from = append(entries, entry), key
			}
		}
		if len(entries) != 0 {
			break
		}
	}
	switch {
	case len(entries) != 0:
		loaded := stream.noDataEnds[due.Identity]
		loaded.Entries = entries
		stream.noDataEnds[due.Identity] = loaded
		if stream.noDataEndCarries == nil {
			stream.noDataEndCarries = map[execution.PlanIdentity]noDataEndCarry{}
		}
		stream.noDataEndCarries[due.Identity] = noDataEndCarry{from: from, entries: entries, shared: true}
		outcomes[NoDataCarryEndsCarried]++
	default:
		outcomes[NoDataCarryEndsPreviousEmpty]++
	}
}

// levelTracksAbsence is whether a due Plan's Level keeps entries in the
// no-data end index (strategy.AbsenceTracking): an entry of a Level that no
// longer does is not taken up.
func levelTracksAbsence(due execution.DuePlan, levelID uint32) bool {
	return due.CompiledPlan.AbsenceTracking(levelID) != strategy.AbsenceUntracked
}

// withCarriedEnds adds to a Plan's index write the carried entries the round
// neither removed nor rewrote, so they are held under the new generation.
func withCarriedEnds(write execution.NoDataEndWrite, carry noDataEndCarry) execution.NoDataEndWrite {
	written := make(map[execution.NoDataEndEntryKey]struct{}, len(write.Puts)+len(write.Deletes))
	for _, entry := range write.Puts {
		written[entry.Key()] = struct{}{}
	}
	for _, key := range write.Deletes {
		written[key] = struct{}{}
	}
	for _, entry := range carry.entries {
		if _, done := written[entry.Key()]; !done {
			write.Puts = append(write.Puts, entry)
		}
	}
	return write
}

// clearCarriedEnds removes the carried entries from the old generation's
// index once the new one holds them.
func clearCarriedEnds(carry noDataEndCarry, write execution.NoDataEndWrite) execution.NoDataEndWrite {
	cleared := execution.NoDataEndWrite{Key: carry.from, TTL: write.TTL}
	for _, entry := range carry.entries {
		cleared.Deletes = append(cleared.Deletes, entry.Key())
	}
	return cleared
}

// piecesNoDataEnds is whether due takes its end index up from its sources: its activation names them, and it is not
// a piece split by salt, whose series' pieces are not derivable from the series.
func piecesNoDataEnds(due execution.DuePlan) bool {
	return due.ShardSources != nil && (due.Shard.IsZero() || due.Shard.Dimension == execution.SeriesHashDimension)
}

// noteNoDataEndsUntaken records that a Plan's end index was not taken up from its sources this Slot.
func (stream *streamedExecution) noteNoDataEndsUntaken(plan execution.PlanIdentity) {
	if stream.noDataEndsUntaken == nil {
		stream.noDataEndsUntaken = map[execution.PlanIdentity]bool{}
	}
	stream.noDataEndsUntaken[plan] = true
}
