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
	"strconv"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// crossPieceWrite is what one piece of a Plan split by series hash or by salt writes of a period (016 B9 section 6.2,
// item 2): its hashes' changes, before its memory, and its record of the period, after it. The period is the Slot's
// evaluation time, the one piece 0 reads a period's records under.
type crossPieceWrite struct {
	piece  execution.CrossPieceIdentity
	period execution.EvaluationTime
	delta  nodata.CrossPieceDelta
	record execution.CrossPieceRecord
	// returnedDrop is the returned groups piece 0's watermark has passed, dropped with the round's returned ones put.
	returnedDrop []string
	// judging is what piece 0 judged of its split's period this Slot (crossPieceJudging); nil on any other piece.
	judging *crossPieceJudging
}

// crossPieceWriteOf is due's write of its round, dropping the returned groups J passed (returned) but one the round
// puts back with this round's time.
func crossPieceWriteOf(header execution.InternalExecutionHeader, due execution.DuePlan, round noDataRound, returned []string,
) crossPieceWrite {
	write := crossPieceWrite{piece: crossPieceOf(due), period: header.Contract.Slot.EvaluationTime,
		record: execution.CrossPieceRecord{Incomplete: crossPieceIncompleteOf(round.outcome)}, judging: round.judging}
	if round.cross == nil {
		return write
	}
	for _, group := range returned {
		if _, back := round.cross.Returned[group]; !back {
			write.returnedDrop = append(write.returnedDrop, group)
		}
	}
	write.delta = *round.cross
	write.record.SawAny, write.record.Candidates = round.cross.SawAny, int(round.cross.Listed)
	return write
}

// crossPieceJudging is what piece 0 judged of its split's period this Slot, written after its own record and before
// Progress (016 B9 section 6.2, items 3 and 4): the taken-over groups' changes, then the watermark - the period, when
// it judged it; otherwise the watermark as it stood, with since which period, at which piece and why it is stuck. The
// changes go first: a watermark passing a period whose takeovers did not land would have the pieces forget groups
// nobody holds.
type crossPieceJudging struct {
	piece        execution.CrossPieceIdentity
	retention    execution.GenerationRetention
	put          map[string]execution.CrossPieceJudgedGroup
	drop         []string
	confirmation execution.CrossPieceConfirmation
	// advanced is the watermark moved: the split's recheck, once a process, is done (crossPieceRechecks).
	advanced bool
	// candidates and byName are the groups listed absent in some piece it judged and those it read by name.
	candidates, byName int
	// manualClosed is the absences across pieces it stopped because a user closed them.
	manualClosed uint64
}

// crossPieceSplit names a split for the once-a-process recheck: its Plan, generation and piece count.
func crossPieceSplit(piece execution.CrossPieceIdentity) string {
	return piece.Plan.TenantID + "/" + piece.Plan.BusinessID + "/" + piece.Plan.StrategyID + "/" +
		string(piece.StateGeneration) + "/" + strconv.Itoa(piece.Shard.Count)
}

// crossPieceRechecks is, for each split whose watermark this process has moved as its piece 0, the holding of piece 0
// it moved it under: until it has under the holding piece 0 runs on now, piece 0 reads every group it took over by
// name in each period it judges, so one that came back while another process held the split - before this one
// restarted, or between two holdings of it here - is caught (016 B9 section 6.2, items 3 and 6).
type crossPieceRechecks struct {
	held heldFences[string]
}

func (rechecks *crossPieceRechecks) due(split string, fence execution.OwnerFence) bool {
	return !rechecks.held.holds(split, fence)
}

func (rechecks *crossPieceRechecks) note(split string, fence execution.OwnerFence) {
	rechecks.held.hold(split, fence)
}

// crossPieceHoldingsKept bounds the pieces (crossPieceRelists) and the splits (crossPieceRechecks) a process keeps a
// holding of: each new piece, re-split and generation adds one, for as long as the process lives. The one used least
// recently goes when full; a piece dropped relists once more, a split dropped rechecks once more - the safe way.
const crossPieceHoldingsKept = 4096

// heldFences is, for each key, the holding it was last taken in under: at most kept of them (crossPieceHoldingsKept
// where zero), the one used least recently going when full.
type heldFences[K comparable] struct {
	mu    sync.Mutex
	held  map[K]heldFence
	clock uint64
	kept  int
}

type heldFence struct {
	fence execution.OwnerFence
	used  uint64
}

// holds says key was last taken in under fence; asked, it is used.
func (fences *heldFences[K]) holds(key K, fence execution.OwnerFence) bool {
	fences.mu.Lock()
	defer fences.mu.Unlock()
	held, found := fences.held[key]
	if !found {
		return false
	}
	fences.clock++
	held.used = fences.clock
	fences.held[key] = held
	return held.fence == fence
}

// hold takes key in under fence, the one used least recently going where the keys kept are full.
func (fences *heldFences[K]) hold(key K, fence execution.OwnerFence) {
	fences.mu.Lock()
	defer fences.mu.Unlock()
	if fences.held == nil {
		fences.held = map[K]heldFence{}
	}
	kept := fences.kept
	if kept <= 0 {
		kept = crossPieceHoldingsKept
	}
	if _, found := fences.held[key]; !found && len(fences.held) >= kept {
		var oldest K
		oldestUsed, first := uint64(0), true
		for candidate, held := range fences.held {
			if first || held.used < oldestUsed {
				oldest, oldestUsed, first = candidate, held.used, false
			}
		}
		delete(fences.held, oldest)
	}
	fences.clock++
	fences.held[key] = heldFence{fence: fence, used: fences.clock}
}

// drop forgets key.
func (fences *heldFences[K]) drop(key K) {
	fences.mu.Lock()
	defer fences.mu.Unlock()
	delete(fences.held, key)
}

// crossPieceRelists is, for each piece this process has run, the holding its last record landed whole under (016 B9
// section 6.2, item 6). Until one has under the holding it runs on now - the process's first round of the piece,
// another process having run it in between, or a record not_kept since - its rounds relist
// (nodata.CrossPieceTracking.Relist).
type crossPieceRelists struct {
	settled heldFences[execution.CrossPieceIdentity]
}

// due says piece's round under fence relists.
func (relists *crossPieceRelists) due(piece execution.CrossPieceIdentity, fence execution.OwnerFence) bool {
	return !relists.settled.holds(piece, fence)
}

// landed takes in piece's record landing under fence: whole, the holding is settled; not_kept, it is not; any other
// - a partial period - moved nothing the piece listed and leaves it as it was.
func (relists *crossPieceRelists) landed(piece execution.CrossPieceIdentity, incomplete string, fence execution.OwnerFence) {
	switch incomplete {
	case "":
		relists.settled.hold(piece, fence)
	case execution.CrossPieceIncompleteNotKept:
		relists.settled.drop(piece)
	}
}

// judgeCrossPieces is piece 0's judgement of its split's groups spanning pieces, one period behind its Slot (016 B9
// section 6.2, item 3). It reads every piece's record of the period; read whole, the pieces' candidates and returned
// groups, the groups it took over, and each candidate - every group it took over, too, while the split's recheck is
// due - by name in every piece's memory; judges (nodata.JudgeCrossPieces); and says what it judged as this Slot's
// series, its event time the Slot's and its points the period's. A read that fails judges nothing: the watermark
// stands, stuck read_failed. A period before the split's cutover it does not judge at all: nil.
func (stream *streamedExecution) judgeCrossPieces(ctx context.Context, due execution.DuePlan, view execution.DuePlan,
	version execution.ApplyVersion, emit func(completedSeries) error, own *nodata.CrossPieceDelta, closes *nodata.ManualCloses,
) (*crossPieceJudging, error) {
	config := due.CompiledPlan.NoData()
	period := int64(due.CompiledPlan.EvaluationSemantics().EvaluationInterval)
	judged := int64(stream.header.Contract.Slot.EvaluationTime) - execution.CrossPieceJudgeLagPeriods*period
	if sources := due.ShardSources; sources != nil && judged < int64(sources.From) {
		// A period before this split's cutover is not its pieces' (016 B9 6.1, item 3, point 4): a split joined back
		// and split again in the generation names its pieces as the last one did, and that one's records and roster
		// accounts outlive it by CrossPieceRecordPeriods. Judged by no one: none taken over from them, nothing stuck.
		stream.coordinator.observeCrossPieceJudged(nodata.CrossPieceBeforeCutover)
		return nil, nil
	}
	piece := crossPieceOf(due)
	pieces := piece.Pieces()
	levels, err := execution.DeriveStateRetentionRequirement(due.CompiledPlan)
	if err != nil {
		return nil, derivationFailed(err)
	}
	judging := &crossPieceJudging{piece: piece,
		retention: execution.GenerationRetention{ByPlan: map[execution.PlanIdentity][]execution.StateRetentionRequirement{due.Identity: levels}}}
	previous := stream.crossConfirmed[due.Identity].confirmation
	stuck := func(reason string, at int) (*crossPieceJudging, error) {
		judging.confirmation = previous
		if previous.StuckReason == "" {
			judging.confirmation.StuckSince = execution.EvaluationTime(judged)
		}
		judging.confirmation.StuckPiece, judging.confirmation.StuckReason = at, reason
		stream.coordinator.observeCrossPieceJudged(reason)
		return judging, nil
	}
	store := stream.coordinator.ports.CrossPieces
	records, err := store.ReadCrossPieceRecords(ctx, pieces, execution.EvaluationTime(judged))
	if err != nil || len(records) != len(pieces) {
		return stuck(nodata.CrossPieceStuckReadFailed, 0)
	}
	if whole, _ := nodata.JudgeCrossPieces(nodata.CrossPieceJudgeInput{Judged: judged, PeriodSeconds: period,
		Records: records}); !whole.Complete {
		return stuck(whole.Stuck, whole.StuckPiece)
	}
	// Each piece's hashes as it holds them, kept piece by piece: a piece may have run past the period, and what it has
	// seen since never speaks for the period (nodata.CrossPieceEvidenceOf).
	reads := make([]nodata.CrossPieceRead, len(pieces))
	listed := map[string]bool{}
	for index, each := range pieces {
		candidates, err := store.ReadCrossPieceGroups(ctx, each, execution.CrossPieceCandidates)
		if err != nil {
			return stuck(crossPieceGroupsStuck(err), index)
		}
		returned, err := store.ReadCrossPieceReturned(ctx, each)
		if err != nil {
			return stuck(crossPieceGroupsStuck(err), index)
		}
		reads[index] = nodata.CrossPieceRead{Candidates: make(map[string]int64, len(candidates)), Returned: returned,
			LastSeen: map[string]int64{}, FirstAbsent: map[string]int64{}}
		for group, last := range candidates {
			reads[index].Candidates[group], listed[group] = int64(last), true
		}
	}
	names := nodata.CrossPieceNames(judged, reads)
	// A target roster: every piece expects every target and lists none, so the groups no piece saw come from their
	// accounts, read by the roster piece 0 holds now (016 B9 section 6.2, item 5).
	class, classErr := nodata.ClassifyTarget(due.CompiledPlan.TargetScope(), due.CompiledPlan.TargetPlan(), config.AggDimension)
	targeted := classErr == nil && (class.Source == nodata.RosterTargetStatic || class.Source == nodata.RosterTargetPlan)
	unseenTargets := map[string]bool{}
	if targeted {
		if own == nil || own.Roster == nil {
			return stuck(nodata.CrossPieceStuckRosterMissing, 0)
		}
		accounts, err := store.ReadCrossPieceRosters(ctx, pieces, execution.EvaluationTime(judged))
		if err != nil || len(accounts) != len(pieces) {
			return stuck(nodata.CrossPieceStuckReadFailed, 0)
		}
		unseen, reason, at := nodata.CrossPieceUnseen(nodata.CrossPieceRosterInput{Accounts: accounts,
			Version: own.Roster.Version, Keys: own.RosterKeys})
		if reason != "" {
			return stuck(reason, at)
		}
		for _, group := range unseen {
			unseenTargets[group] = true
			if _, named := names[group]; !named {
				names[group] = 0
			}
		}
	}
	held, err := store.ReadCrossPieceJudged(ctx, execution.CrossPieceJudgedIdentity{Plan: piece.Plan,
		StateGeneration: piece.StateGeneration}, levels)
	if err != nil {
		return stuck(nodata.CrossPieceStuckReadFailed, 0)
	}
	recheck := stream.coordinator.crossRechecks.due(crossPieceSplit(piece), stream.request.OwnerFence)
	var byName []string
	for group := range names {
		if _, taken := held[group]; !taken {
			byName = append(byName, group)
		}
	}
	if recheck {
		for group := range held {
			byName = append(byName, group)
		}
	}
	sort.Strings(byName)
	behind, failedAt, read := stream.readCrossPieceSeen(ctx, due, pieces, version, levels, byName, reads, judged+2*period)
	if !read {
		return stuck(nodata.CrossPieceStuckReadFailed, failedAt)
	}
	if behind {
		stream.coordinator.observeCrossPieceBehind()
	}
	evidence := nodata.CrossPieceEvidenceOf(judged, period, reads, names, unseenTargets)
	result, err := nodata.JudgeCrossPieces(nodata.CrossPieceJudgeInput{Judged: judged, PeriodSeconds: period,
		HorizonSeconds: config.TrackingHorizonSeconds, MaxGroups: int(config.MaxGroups), Records: records, ManualCloses: closes,
		Candidates: evidence.Candidates, SeenByName: evidence.SeenByName, AbsentByName: evidence.AbsentByName, TakenOver: held,
		Returned: evidence.Returned, Rechecked: recheck, Targeted: targeted})
	if err != nil {
		return nil, outputFailed(err)
	}
	stream.raiseWindowCeiling(len(result.Series))
	for _, synthetic := range result.Series {
		entry, err := stream.noDataCompletedSeries(view, synthetic, version)
		if err != nil {
			return nil, outputFailed(err)
		}
		if err := emit(entry); err != nil {
			return nil, err
		}
	}
	judging.put, judging.drop, judging.advanced = result.Put, result.Drop, true
	judging.candidates, judging.byName, judging.manualClosed = len(listed), len(byName), result.ManualClosed
	judging.confirmation = execution.CrossPieceConfirmation{Confirmed: execution.EvaluationTime(judged)}
	stream.coordinator.observeCrossPieceJudged(nodata.CrossPieceJudged)
	return judging, nil
}

// observeCrossPieceWatermarks says each split's watermark piece 0 wrote, once written: where it stands, since when, at
// which piece and why, for the replica's fleet snapshot to keep (016 B9 6.2, item 4).
func (coordinator *SlotExecutionCoordinator) observeCrossPieceWatermarks(ctx context.Context, request execution.SlotExecutionRequest,
	writes []crossPieceWrite,
) {
	trace := observability.TraceFields{QueryGroupKey: string(request.Contract.Slot.QueryGroup),
		EvaluationTime: int64(request.Contract.Slot.EvaluationTime)}
	for _, write := range writes {
		judging := write.judging
		if judging == nil {
			continue
		}
		confirmation := judging.confirmation
		observability.ObserveCrossPieceWatermark(ctx, coordinator.ports.Observer, trace, observability.Operation(request.Operation),
			observability.CrossPieceWatermarkFacts{TenantID: judging.piece.Plan.TenantID, BusinessID: judging.piece.Plan.BusinessID,
				StrategyID: judging.piece.Plan.StrategyID, Generation: string(judging.piece.StateGeneration), Pieces: judging.piece.Shard.Count,
				Confirmed: int64(confirmation.Confirmed), StuckSince: int64(confirmation.StuckSince), StuckPiece: confirmation.StuckPiece,
				StuckReason: confirmation.StuckReason})
	}
}

// observeCrossPieceJudged hears how piece 0's round of its split went.
func (coordinator *SlotExecutionCoordinator) observeCrossPieceJudged(result string) {
	if observe := coordinator.ports.ObserveCrossPieceJudged; observe != nil {
		observe(result)
	}
}

// observeCrossPieceBehind hears a round of piece 0 judging a period two or more behind a piece's latest round.
func (coordinator *SlotExecutionCoordinator) observeCrossPieceBehind() {
	if observe := coordinator.ports.ObserveCrossPieceBehind; observe != nil {
		observe()
	}
}

// observeCrossPieceConfirmation hears how a piece read its split's watermark.
func (coordinator *SlotExecutionCoordinator) observeCrossPieceConfirmation(result string) {
	if observe := coordinator.ports.ObserveCrossPieceConfirmation; observe != nil {
		observe(result)
	}
}

// crossPieceProgressFacts is what a Slot's pieces 0 read judging their splits, summed over its Plans, for its progress
// line; nil where no piece 0 judged in it.
func crossPieceProgressFacts(rounds *crossPieceRounds) *observability.CrossPieceFacts {
	if rounds == nil {
		return nil
	}
	var facts *observability.CrossPieceFacts
	for _, write := range rounds.writes {
		if write.judging == nil || !write.judging.advanced {
			continue
		}
		if facts == nil {
			facts = &observability.CrossPieceFacts{}
		}
		facts.Candidates += write.judging.candidates
		facts.ByName += write.judging.byName
	}
	return facts
}

// readCrossPieceSeen reads names by name in every piece's memory, its header first for the present-as-of a compact
// memory's present groups read their LastSeen from, into that piece's read: its LastSeen for each, and its FirstAbsent
// where it holds one absent - what each says of the period is nodata.CrossPieceEvidenceOf's to say, piece by piece.
// behind says some piece's memory was written for a round at or after behindAt: read of every judged period, a name to
// read or none, as a period two behind with nothing to read is where a lost gap goes unseen. Headers that do not read
// stop the judgement only where there are names to read.
// A piece with no memory holds none of them; one whose memory did not read is where the read failed.
func (stream *streamedExecution) readCrossPieceSeen(ctx context.Context, due execution.DuePlan,
	pieces []execution.CrossPieceIdentity, version execution.ApplyVersion, levels []execution.StateRetentionRequirement,
	names []string, reads []nodata.CrossPieceRead, behindAt int64,
) (bool, int, bool) {
	request := execution.NoDataLoadRequest{Contract: stream.header.Contract}
	for _, each := range pieces {
		request.Items = append(request.Items, execution.PlanNoDataLoadItem{
			Identity:     execution.PlanNoDataIdentity{Plan: each.Plan, StateGeneration: each.StateGeneration, Shard: each.Shard},
			ApplyVersion: version, ScheduleRevision: due.ScheduleRevision, Retention: levels,
		})
	}
	store := stream.coordinator.ports.NoData
	headers, err := store.ReadNoDataHeaders(ctx, request)
	if err != nil || len(headers.Items) != len(pieces) {
		return false, 0, len(names) == 0
	}
	behind := false
	for _, header := range headers.Items {
		// A piece whose memory was written for a round two or more past the one judged ran that far ahead.
		if header.Status == execution.NoDataMemoryFound && int64(header.PersistedApplyVersion.EvaluationTime) >= behindAt {
			behind = true
		}
	}
	if len(names) == 0 {
		return behind, 0, true
	}
	for index, header := range headers.Items {
		switch header.Status {
		case execution.NoDataMemoryMissing:
			continue
		case execution.NoDataMemoryFound:
		default:
			return false, index, false
		}
		segment := execution.NoDataRosterSegmentGroups
		for start := 0; start < len(names); start += segment {
			result, err := store.ReadNoDataGroups(ctx, execution.NoDataGroupsRequest{Identity: header.Identity,
				Keys: names[start:min(start+segment, len(names))], PresentAsOf: header.PresentAsOf})
			if err != nil || result.Status != execution.NoDataMemoryFound {
				return false, index, false
			}
			for _, group := range result.Groups {
				if group.GroupKey == "" {
					continue
				}
				reads[index].LastSeen[group.GroupKey] = group.LastSeen
				if group.FirstAbsent > 0 {
					reads[index].FirstAbsent[group.GroupKey] = group.FirstAbsent
				}
			}
		}
	}
	return behind, 0, true
}

// crossPieceGroupsStuck is why a read of a piece's hash of groups stopped piece 0: one this build cannot read, by name;
// any other failure, read_failed.
func crossPieceGroupsStuck(err error) string {
	if errors.Is(err, execution.ErrCrossPieceGroupsUnreadable) {
		return nodata.CrossPieceStuckGroupsUnreadable
	}
	return nodata.CrossPieceStuckReadFailed
}

// writeCrossPieceJudgings writes what piece 0 judged: the taken-over groups' changes, then the watermark. Any failure
// fails the attempt. A watermark moved this process marks the split's recheck done.
func (coordinator *SlotExecutionCoordinator) writeCrossPieceJudgings(ctx context.Context, writes []crossPieceWrite,
	fence execution.OwnerFence,
) error {
	var judgings []*crossPieceJudging
	for _, write := range writes {
		if write.judging != nil {
			judgings = append(judgings, write.judging)
		}
	}
	if len(judgings) == 0 {
		return nil
	}
	ctx, err := coordinator.beforeCrossPieceWrite(ctx)
	if err != nil {
		return err
	}
	for _, judging := range judgings {
		if len(judging.put) > 0 || len(judging.drop) > 0 {
			if err := coordinator.ports.CrossPieces.ApplyCrossPieceJudged(ctx, execution.CrossPieceJudgedIdentity{
				Plan: judging.piece.Plan, StateGeneration: judging.piece.StateGeneration}, judging.retention,
				judging.put, judging.drop); err != nil {
				return fmt.Errorf("alarmd worker: store piece 0's taken-over groups: %w", err)
			}
		}
		if err := coordinator.ports.CrossPieces.WriteCrossPieceConfirmation(ctx, judging.piece, judging.confirmation); err != nil {
			return fmt.Errorf("alarmd worker: store piece 0's confirmed watermark: %w", err)
		}
		if judging.advanced {
			coordinator.crossRechecks.note(crossPieceSplit(judging.piece), fence)
		}
	}
	return nil
}

// crossTrackingOf is what due's round, a piece's, tracks by: its split's watermark as the Slot read it, and when the
// host snapshot its target was resolved on was published, which its roster account says (execution.CrossPieceRoster).
func (stream *streamedExecution) crossTrackingOf(due execution.DuePlan) nodata.CrossPieceTracking {
	tracking := stream.crossConfirmed[due.Identity].tracking
	inherited := stream.noDataInherited[due.Identity]
	tracking.Relist = inherited || stream.coordinator.crossRelists.due(crossPieceOf(due), stream.request.OwnerFence)
	tracking.Inherited = inherited
	if target := stream.targetResolutions[due.Identity]; target != nil && !target.publishedAt.IsZero() {
		tracking.RosterPublishedAt = target.publishedAt.UnixMilli()
	}
	return tracking
}

// crossPieceConfirmed is what a piece read of its split's confirmed watermark at the Slot's start: the tracking its
// round forgets by, and its returned groups the watermark has passed.
type crossPieceConfirmed struct {
	tracking     nodata.CrossPieceTracking
	returnedDrop []string
	// confirmation is the watermark as read, what piece 0 writes back with a period it is stuck at.
	confirmation execution.CrossPieceConfirmation
}

// readCrossPieceConfirmations reads, for each due piece of a split by series hash or by salt judging no-data, its
// split's confirmed watermark J and, where J is known, the piece's returned groups to drop: those J has passed, whose
// return piece 0 has read (016 B9 section 6.2, items 2 and 4). A watermark not read - missing, unreadable, or its read
// failed - is unknown, never 0: the round forgets nothing and no returned group is dropped. A returned hash that could
// not be read drops nothing. Neither fails the Slot.
func (stream *streamedExecution) readCrossPieceConfirmations(ctx context.Context) {
	stream.crossConfirmed = nil
	if stream.coordinator.ports.CrossPieces == nil {
		return
	}
	var plans []execution.PlanIdentity
	var pieces []execution.CrossPieceIdentity
	for _, due := range stream.header.DuePlans {
		if due.CompiledPlan.NoData() == nil || !execution.JudgesAbsenceAcrossPieces(due.Shard) {
			continue
		}
		plans, pieces = append(plans, due.Identity), append(pieces, crossPieceOf(due))
	}
	if len(pieces) == 0 {
		return
	}
	reads, err := stream.coordinator.ports.CrossPieces.ReadCrossPieceConfirmations(ctx, pieces)
	if err != nil || len(reads) != len(pieces) {
		for range pieces {
			stream.coordinator.observeCrossPieceConfirmation(nodata.CrossPieceConfirmationReadFailed)
		}
		return
	}
	stream.crossConfirmed = make(map[execution.PlanIdentity]crossPieceConfirmed, len(pieces))
	for index, read := range reads {
		switch read.Status {
		case execution.CrossPieceRecordFound:
		case execution.CrossPieceRecordMissing:
			stream.coordinator.observeCrossPieceConfirmation(nodata.CrossPieceConfirmationMissing)
			continue
		default:
			stream.coordinator.observeCrossPieceConfirmation(nodata.CrossPieceConfirmationUnreadable)
			continue
		}
		confirmed := read.Confirmation.Confirmed
		known := crossPieceConfirmed{tracking: nodata.CrossPieceTracking{Confirmed: int64(confirmed), ConfirmedKnown: true},
			confirmation: read.Confirmation}
		returned, err := stream.coordinator.ports.CrossPieces.ReadCrossPieceReturned(ctx, pieces[index])
		if err != nil {
			stream.coordinator.observeCrossPieceConfirmation(nodata.CrossPieceConfirmationReturnedUnread)
		} else {
			for group, back := range returned {
				if back.At <= confirmed {
					known.returnedDrop = append(known.returnedDrop, group)
				}
			}
			sort.Strings(known.returnedDrop)
			stream.coordinator.observeCrossPieceConfirmation(nodata.CrossPieceConfirmationKnown)
		}
		stream.crossConfirmed[plans[index]] = known
	}
}

func crossPieceOf(due execution.DuePlan) execution.CrossPieceIdentity {
	return execution.CrossPieceIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: due.Shard}
}

// crossPieceIncompleteOf is why a round's record of its period is incomplete, empty for a round that read it whole.
// A round that judged nothing kept no memory of the period.
func crossPieceIncompleteOf(outcome nodata.SlotOutcome) string {
	switch outcome {
	case nodata.OutcomeEvaluated:
		return ""
	case nodata.OutcomeSkippedQueryNotFull:
		return execution.CrossPieceIncompletePartial
	case nodata.OutcomeSkippedAnswerTruncated:
		return execution.CrossPieceIncompleteAnswerTruncated
	case nodata.OutcomeSkippedRealtimeReadShort:
		return execution.CrossPieceIncompletePartial
	case nodata.OutcomeSkippedTargetSelectorUnavailable, nodata.OutcomeSkippedTargetMembersDropped:
		return execution.CrossPieceIncompleteRosterUnresolved
	}
	return execution.CrossPieceIncompleteNotKept
}

// crossPieceRounds is the rounds a Slot's no-data pass left its pieces; nil for an execution that decided no absence,
// a supplement, which writes nothing of any piece's period.
type crossPieceRounds struct {
	writes []crossPieceWrite
	// inherited is the Plans whose round started from their sources' no-data memory (noDataInherited): their sources
	// are consumed only once that memory is written (sourcesFact).
	inherited map[execution.PlanIdentity]bool
	// endsUntaken is the Plans whose end index was not taken up from their sources: not read this Slot
	// (noDataEndsUntaken), or taken up and not written (applyPlanNoDataEnds). They consume no source (sourcesFact).
	endsUntaken map[execution.PlanIdentity]bool
}

// crossPieceRounds is the stream's pieces' rounds, nil on a supplement.
func (stream *streamedExecution) crossPieceRounds() *crossPieceRounds {
	if stream.supplement != nil {
		return nil
	}
	untaken := make(map[execution.PlanIdentity]bool, len(stream.noDataEndsUntaken))
	for plan := range stream.noDataEndsUntaken {
		untaken[plan] = true
	}
	return &crossPieceRounds{writes: stream.crossPieces, inherited: stream.noDataInherited, endsUntaken: untaken}
}

// noteEndsUntaken records that a Plan's end index, taken up from its sources, was not written this Slot; nothing on a
// Slot without rounds, a supplement, which takes nothing up.
func (rounds *crossPieceRounds) noteEndsUntaken(plan execution.PlanIdentity) {
	if rounds == nil {
		return
	}
	if rounds.endsUntaken == nil {
		rounds.endsUntaken = map[execution.PlanIdentity]bool{}
	}
	rounds.endsUntaken[plan] = true
}

type crossPiecesContextKey struct{}

// withCrossPieces carries the Slot's pieces' rounds to its apply.
func withCrossPieces(ctx context.Context, rounds *crossPieceRounds) context.Context {
	if rounds == nil {
		return ctx
	}
	return context.WithValue(ctx, crossPiecesContextKey{}, rounds)
}

func crossPiecesFrom(ctx context.Context) *crossPieceRounds {
	rounds, _ := ctx.Value(crossPiecesContextKey{}).(*crossPieceRounds)
	return rounds
}

// crossPieceWrites is a write for every due Plan of the Slot that is a piece of a Plan split by series hash or by salt
// judging no-data: its round's, where it ran and its output landed; otherwise no change to the hashes - its memory is
// not written either - and its record not_kept. Without it piece 0 would read a period a piece kept no memory of as
// whole, J would pass groups the piece never listed, and the piece would forget them unjudged. Nil for an apply its
// no-data pass did not hand rounds to, or on a worker without the store.
func (apply *slotApply) crossPieceWrites(rounds *crossPieceRounds) []crossPieceWrite {
	if rounds == nil || apply.coordinator.ports.CrossPieces == nil {
		return nil
	}
	ran := make(map[execution.PlanIdentity]crossPieceWrite, len(rounds.writes))
	for _, write := range rounds.writes {
		ran[write.piece.Plan] = write
	}
	var writes []crossPieceWrite
	for _, due := range apply.header.DuePlans {
		if due.CompiledPlan.NoData() == nil || !execution.JudgesAbsenceAcrossPieces(due.Shard) {
			continue
		}
		write, found := ran[due.Identity]
		if _, withheld := apply.withheldNoData[due.Identity]; withheld || !found {
			write = crossPieceWrite{piece: crossPieceOf(due), period: apply.header.Contract.Slot.EvaluationTime,
				record: execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompleteNotKept}}
		}
		writes = append(writes, write)
	}
	return writes
}

// notKeptCrossPieces marks not_kept the record of each piece whose memory was asked to be written and the store did
// not keep: its hashes' changes landed, its memory is the one before them.
func notKeptCrossPieces(writes []crossPieceWrite, asked []execution.PlanNoDataMutation, stored map[execution.PlanNoDataIdentity]bool) {
	written := make(map[execution.PlanNoDataIdentity]struct{}, len(asked))
	for _, mutation := range asked {
		written[mutation.Identity] = struct{}{}
	}
	for index := range writes {
		piece := writes[index].piece
		identity := execution.PlanNoDataIdentity{Plan: piece.Plan, StateGeneration: piece.StateGeneration, Shard: piece.Shard}
		if _, wrote := written[identity]; wrote && !stored[identity] {
			writes[index].record.Incomplete = execution.CrossPieceIncompleteNotKept
		}
	}
}

// applyCrossPieceGroups writes each piece's hashes' changes. Any failure fails the attempt: a change left out would
// leave the hash and the memory apart, the one invariant the hash is kept by.
func (coordinator *SlotExecutionCoordinator) applyCrossPieceGroups(ctx context.Context, writes []crossPieceWrite) error {
	if len(writes) == 0 {
		return nil
	}
	ctx, err := coordinator.beforeCrossPieceWrite(ctx)
	if err != nil {
		return err
	}
	for _, write := range writes {
		delta := write.delta
		// The returned groups first, then the candidates: piece 0 reads a piece's candidates and then its returned
		// groups, so a group seen again is never between them - dropped from the one and not yet in the other - and
		// read as seen in a period it was not (016 B9 section 6.2).
		if len(delta.Returned) > 0 || len(write.returnedDrop) > 0 {
			if err := coordinator.ports.CrossPieces.ApplyCrossPieceReturned(ctx, write.piece, delta.Returned,
				write.returnedDrop); err != nil {
				return fmt.Errorf("alarmd worker: store a piece's returned no-data groups: %w", err)
			}
		}
		if len(delta.Put) > 0 || len(delta.Drop) > 0 {
			if err := coordinator.ports.CrossPieces.ApplyCrossPieceGroups(ctx, write.piece, execution.CrossPieceCandidates,
				periodsOf(delta.Put), delta.Drop); err != nil {
				return fmt.Errorf("alarmd worker: store a piece's no-data candidates: %w", err)
			}
		}
	}
	return nil
}

// writeCrossPieceRecords writes each piece's record of its period. Any failure fails the attempt: a period committed
// without its record would read to piece 0 as a piece that has not finished it.
func (coordinator *SlotExecutionCoordinator) writeCrossPieceRecords(ctx context.Context, writes []crossPieceWrite,
	fence execution.OwnerFence,
) error {
	if len(writes) == 0 {
		return nil
	}
	ctx, err := coordinator.beforeCrossPieceWrite(ctx)
	if err != nil {
		return err
	}
	for _, write := range writes {
		// Its roster account first: a record piece 0 reads whole is one whose account is there too.
		if write.delta.Roster != nil {
			if err := coordinator.ports.CrossPieces.WriteCrossPieceRoster(ctx, write.piece, write.period, *write.delta.Roster); err != nil {
				return fmt.Errorf("alarmd worker: store a piece's roster account of its period: %w", err)
			}
		}
		if err := coordinator.ports.CrossPieces.WriteCrossPieceRecord(ctx, write.piece, write.period, write.record); err != nil {
			return fmt.Errorf("alarmd worker: store a piece's record of its period: %w", err)
		}
		coordinator.crossRelists.landed(write.piece, write.record.Incomplete, fence)
	}
	return nil
}

// beforeCrossPieceWrite clears a write the store does not fence by owner, as the no-data memory's: the fence checked
// just before it, the Slot begun.
func (coordinator *SlotExecutionCoordinator) beforeCrossPieceWrite(ctx context.Context) (context.Context, error) {
	fenceStep(ctx)
	cleared, err := coordinator.beforeWrite(ctx, true)
	if err != nil {
		return ctx, err
	}
	if err := execution.EnterCommit(cleared, execution.SlotStageState); err != nil {
		return ctx, err
	}
	return cleared, nil
}

func periodsOf(groups map[string]int64) map[string]execution.EvaluationTime {
	periods := make(map[string]execution.EvaluationTime, len(groups))
	for group, period := range groups {
		periods[group] = execution.EvaluationTime(period)
	}
	return periods
}

// crossPieceManualClosed is the absences across pieces piece 0's judgement stopped because a user closed them, for its
// round's line: a piece's own round closes none of its groups (016 B9 section 6.2).
func crossPieceManualClosed(judging *crossPieceJudging) uint64 {
	if judging == nil {
		return 0
	}
	return judging.manualClosed
}
