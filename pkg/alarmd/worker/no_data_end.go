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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/trigger"
)

// MaxNoDataEndEntriesPerPlan bounds one Plan's no-data end index. The index
// holds only series whose alert is open, a subset of the groups the Plan's
// no-data memory may track, so it takes that memory's group bound
// (contract.DefaultMaxNoDataGroups). An entry is a few hundred bytes - the
// fingerprint, the series digest, the alert dimensions and a time - so the
// bound is tens of megabytes read per round, reached only by a Plan with a
// hundred thousand alerts open at once.
const MaxNoDataEndEntriesPerPlan = contract.DefaultMaxNoDataGroups

// noDataEndMaxEvidenceBytes bounds the evidence of one absent series' end: a
// few hundred bytes a level, for at most a Plan's levels.
const noDataEndMaxEvidenceBytes = 64 << 10

// noDataEndPlan is what one Plan's absent walk decides on: its index as the
// Slot read it, whether this round's answer for it was complete, and the
// series it evaluated.
type noDataEndPlan struct {
	loaded   execution.NoDataEndLoaded
	complete bool
	present  map[execution.SeriesIdentityDigest]struct{}
	// carry is the entries the index took this round from the generation
	// the Plan's activation carries it from, nil when none.
	carry *noDataEndCarry
	// source asks whether the Plan's source is alive before an absent
	// series ends on no data; nil ends it as configured.
	source *noDataEndSource
	// seed is what the round seeds entries from for alerts open before the
	// index kept them (016 B16 section 7); nil where it seeds none.
	seed *noDataEndSeed
	// recorded is alarmd's record of the strategy's open episodes, nil where
	// it is not known: an open alert it lacks is counted (recordMissing).
	recorded map[string]struct{}
	// blind is a round that may not say which alerts its present series are
	// of, having resumed a series an earlier attempt had written; unwatched
	// one that does not follow a round whose word this process brought the
	// index (noDataEndWatch). Before either, a series may have reported
	// unsaid: the absence of an alert only the rounds answer for - no one
	// series' State does (oneSeries) - is timed from it anew. A blind round
	// seeds nothing.
	blind, unwatched bool
	// oneSeries is whether an entry's alert can be of no series but the
	// entry's own (alertOfOneSeries), whose State then answers for it
	// (holdSeenSince). Nil says so of every entry but a seeded one, which
	// names no series.
	oneSeries func(entry execution.NoDataEndEntry) bool
	// split is a piece of a split Plan: another piece may be reading another
	// series of an alert that is not of one.
	split bool
}

// noDataEndSeed is what a complete round of a Plan not split seeds absent
// entries from: alarmd's record of the strategy's open episodes, as known and
// backfilled from the link, the details the link holds of them, the Plan's
// levels its absence closes, and whether its business is global, which files
// a seeded entry under the business the alert was raised under.
type noDataEndSeed struct {
	open    map[string]struct{}
	details execution.OpenEpisodeDetails
	levels  []uint32
	global  bool
}

// seedSeries is the series an entry seeded for an open episode is filed
// under: none of the Plan's own, so a series reporting is never taken for it;
// the entry is the alert's, and leaves once one of its series reports again.
func seedSeries(fingerprint string) execution.SeriesIdentityDigest {
	digest := sha256.Sum256([]byte("alarmd absent seed\x00" + fingerprint))
	return execution.SeriesIdentityDigest(hex.EncodeToString(digest[:]))
}

// noDataEndSource is the source liveness judge for one Plan's absent ends:
// its primary query's facts, as the Slot's Access resolved them, at the
// period the round judged.
type noDataEndSource struct {
	judge  sourceliveness.Judge
	facts  execution.QueryPlanFacts
	found  bool
	plan   execution.PlanIdentity
	judged int64
}

// alive is whether entry's no-data end goes ahead.
func (source *noDataEndSource) alive(entry execution.NoDataEndEntry, spanSeconds int64) bool {
	return source.verdict(entry, spanSeconds).Ends()
}

// verdict is what the probe says of entry's source over its span.
func (source *noDataEndSource) verdict(entry execution.NoDataEndEntry, spanSeconds int64) sourceliveness.Verdict {
	// The span's first empty period is the one after the entry's last real
	// point (absenceDue times the end from it); the probe reads from there
	// on, never the last period with data.
	return source.judge.Judge(sourceliveness.Subject{Plan: source.plan, LevelID: entry.LevelID, Series: entry.Series,
		NoDataSpanSeconds: spanSeconds, LastRealPoint: entry.LastRealPoint}, source.facts, source.judged)
}

// dueNext starts the probe a round whose end is due will read, over entry's
// span.
func (source *noDataEndSource) dueNext(entry execution.NoDataEndEntry, spanSeconds int64) {
	if source.found {
		source.judge.Ahead(source.facts, entry.LastRealPoint, source.judged, spanSeconds)
	}
}

type noDataEndRound map[execution.PlanIdentity]noDataEndPlan

type noDataEndRoundKey struct{}

func withNoDataEnds(ctx context.Context, round noDataEndRound) context.Context {
	if len(round) == 0 {
		return ctx
	}
	return context.WithValue(ctx, noDataEndRoundKey{}, round)
}

func noDataEndsFrom(ctx context.Context) noDataEndRound {
	round, _ := ctx.Value(noDataEndRoundKey{}).(noDataEndRound)
	return round
}

// noDataEndKeyOf names due's no-data end index under generation: the Plan's, and its piece's where it is one of a
// split strategy - each piece ends its own series (execution.NoDataEndKey).
func noDataEndKeyOf(due execution.DuePlan, generation execution.StateGeneration) execution.NoDataEndKey {
	return execution.NoDataEndKey{Plan: due.Identity, StateGeneration: generation, Shard: due.Shard}
}

// planEndsOnNoData is whether a due Plan has a level written to end on no
// data, whose present series' ends the trigger holds on the source.
func planEndsOnNoData(due execution.DuePlan) bool {
	for _, level := range due.CompiledPlan.Levels().All() {
		if due.CompiledPlan.AbsenceTracking(level.Definition().LevelID) == strategy.AbsenceNoDataEnd {
			return true
		}
	}
	return false
}

// planTracksAbsence is whether a due Plan keeps a no-data end index: a level
// whose alert its series' absence ends (strategy.AbsenceTracking) - written to
// end on no data, or closed once its series is gone.
func planTracksAbsence(due execution.DuePlan) bool {
	return due.CompiledPlan.TracksAbsence()
}

// loadNoDataEnds reads the index of every due Plan written to end on no data
// and naming an alert identity. Without an index store nothing is read.
func (stream *streamedExecution) loadNoDataEnds(ctx context.Context) error {
	index := stream.coordinator.ports.NoDataEnds
	if index == nil || stream.coordinator.ports.OpenAlerts == nil {
		return nil
	}
	if link, ok := stream.coordinator.ports.OpenAlerts.(execution.OpenAlertLink); ok && !link.Linked() {
		// No index read: a Plan that would take its sources' entries up takes them up once the link is back.
		for _, due := range stream.header.DuePlans {
			if piecesNoDataEnds(due) && planTracksAbsence(due) && due.CompiledPlan.OutputIdentity() != nil {
				stream.noteNoDataEndsUntaken(due.Identity)
			}
		}
		return nil
	}
	var keys []execution.NoDataEndKey
	for _, due := range stream.header.DuePlans {
		if planTracksAbsence(due) && due.CompiledPlan.OutputIdentity() != nil {
			keys = append(keys, noDataEndKeyOf(due, due.StateGeneration))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	loaded, err := index.LoadNoDataEnds(ctx, keys)
	if err != nil {
		return fmt.Errorf("alarmd worker: no-data end index preflight: %w", err)
	}
	stream.noDataEnds = make(map[execution.PlanIdentity]execution.NoDataEndLoaded, len(loaded))
	for _, item := range loaded {
		stream.noDataEnds[item.Key.Plan] = item
	}
	stream.carryNoDataEnds(ctx, index)
	stream.carryPieceNoDataEnds(ctx, index)
	stream.absenceHeld = staleCloseAlerts(stream.header.DuePlans, stream.noDataEnds)
	stream.noteNoDataEndKeys()
	return nil
}

// noteNoDataEndKeys keeps the keys of the entries read, taken up ones among
// them, for keepNoDataEnds to tell the updates of theirs by.
func (stream *streamedExecution) noteNoDataEndKeys() {
	stream.noDataEndKeys = make(map[execution.PlanIdentity]map[execution.NoDataEndEntryKey]struct{}, len(stream.noDataEnds))
	for plan, read := range stream.noDataEnds {
		held := make(map[execution.NoDataEndEntryKey]struct{}, len(read.Entries))
		for _, entry := range read.Entries {
			held[entry.Key()] = struct{}{}
		}
		stream.noDataEndKeys[plan] = held
	}
}

// keepNoDataEnds leaves of one series' updates what the index is decided by
// (decideNoDataEnds). One of an entry the index holds, or that a record of the
// round puts there, stays whole. Any other changes no entry, and says only
// that a series of its alert was seen, and when: a series under its threshold
// makes one a round, and the Slot holds them all to its end, whatever it is
// read in. The keys read are shared by the slices consumed side by side, and
// are not written.
func (stream *streamedExecution) keepNoDataEnds(evaluated execution.EvaluationResult) {
	for _, plan := range evaluated.Plans {
		held, read := stream.noDataEndKeys[plan.Plan]
		if !read {
			continue
		}
		opened := map[execution.NoDataEndEntryKey]struct{}{}
		for _, update := range plan.NoDataEnds {
			if update.Open && update.Judged {
				opened[update.Entry.Key()] = struct{}{}
			}
		}
		for index, update := range plan.NoDataEnds {
			key := update.Entry.Key()
			_, found := held[key]
			if _, put := opened[key]; !found && !put {
				plan.NoDataEnds[index] = execution.NoDataEndUpdate{Entry: execution.NoDataEndEntry{
					Fingerprint: update.Entry.Fingerprint, LastRealPoint: update.Entry.LastRealPoint}}
			}
		}
	}
}

// sourceLiveness is the coordinator's source liveness judge, nil without one.
func (stream *streamedExecution) sourceLiveness() sourceliveness.Judge {
	if stream.coordinator == nil {
		return nil
	}
	return stream.coordinator.ports.SourceLiveness
}

// notAnswered is whether binding's query was not answered to its Plan, in part
// counting as answered.
func notAnswered(binding execution.NamedInputBinding) bool {
	return binding.Completeness != execution.CompletenessFull
}

// noDataEndRound is what the commit's absent walk decides on, per Plan whose
// index was read: complete when every primary binding of the Plan was answered,
// the answer was not cut short, and no read gap of the Plan is open - anything
// less is a round that cannot say a group is absent. Answered in part counts:
// an alert whose series is gone would otherwise stay open for as long as the
// storage answers so. Raising no data waits for a whole answer
// (noDataCompleteness): it would alert on every group the storage left out.
func (stream *streamedExecution) noDataEndRound() noDataEndRound {
	if len(stream.noDataEnds) == 0 {
		return nil
	}
	round := make(noDataEndRound, len(stream.noDataEnds))
	for _, due := range stream.header.DuePlans {
		loaded, read := stream.noDataEnds[due.Identity]
		if !read {
			continue
		}
		gap, found := stream.gaps.Find(due.GapIdentity())
		gapOpen := found && gap.Status == execution.GapFound && len(gap.Scopes) > 0
		plan := noDataEndPlan{loaded: loaded, present: map[execution.SeriesIdentityDigest]struct{}{},
			complete: !slices.ContainsFunc(planBindings(stream.bindings, due.Identity), notAnswered) && !stream.answerTruncated[due.Identity] &&
				stream.noDataWithheld[due.Identity] == "" && !gapOpen}
		// The series the Slot decided a Level of, which the summary kept
		// for this Plan because its index was read. A Slot's summary names
		// a Plan once.
		if part, found := stream.summary.planPart(due.Identity); found {
			if part.present != nil {
				plan.present = part.present
			}
			// A resumed series is present and says nothing of its alert.
			plan.blind = part.coverage.Resumed > 0
		}
		plan.oneSeries, plan.split = stream.alertOfOneSeries(due), !due.Shard.IsZero()
		if carry, carried := stream.noDataEndCarries[due.Identity]; carried {
			plan.carry = &carry
		}
		if judge := stream.sourceLiveness(); judge != nil {
			facts, found := stream.header.PrimaryQueryFacts(due.Identity)
			plan.source = &noDataEndSource{judge: judge, facts: facts, found: found, plan: due.Identity,
				judged: judgedSourceTime(stream.header, due)}
		}
		plan.recorded = stream.openEpisodes(due)
		plan.seed = stream.noDataEndSeed(due, plan.recorded)
		round[due.Identity] = plan
	}
	return round
}

// openEpisodes is alarmd's record of due's strategy's open episodes, nil where
// it is not known: never an empty one, which says the strategy has none.
func (stream *streamedExecution) openEpisodes(due execution.DuePlan) map[string]struct{} {
	if stream.coordinator == nil {
		return nil
	}
	word, worded := stream.coordinator.ports.OpenAlerts.(execution.OpenEpisodeWord)
	if !worded {
		return nil
	}
	open, known := word.OpenEpisodes(due.Identity.TenantID, due.CompiledPlan.StrategyRef().StrategyID)
	if !known {
		return nil
	}
	if open == nil {
		open = map[string]struct{}{}
	}
	return open
}

// noDataEndSeed is what a round of due seeds absent entries from, nil where
// it seeds none: a piece of a split Plan, whose series' pieces the alert's
// dimensions do not tell (016 B16 section 7); a Plan absence closes no level
// of; or one whose strategy's record of open episodes is not known.
func (stream *streamedExecution) noDataEndSeed(due execution.DuePlan, open map[string]struct{}) *noDataEndSeed {
	if stream.coordinator == nil || !due.Shard.IsZero() || len(open) == 0 {
		return nil
	}
	details, detailed := stream.coordinator.ports.OpenAlerts.(execution.OpenEpisodeDetails)
	if !detailed {
		return nil
	}
	var levels []uint32
	for _, level := range due.CompiledPlan.Levels().All() {
		if due.CompiledPlan.AbsenceTracking(level.Definition().LevelID) == strategy.AbsenceStaleClose {
			levels = append(levels, level.Definition().LevelID)
		}
	}
	if len(levels) == 0 {
		return nil
	}
	return &noDataEndSeed{open: open, details: details, levels: levels, global: due.CompiledPlan.GlobalBusiness()}
}

// applyNoDataEnds keeps each Plan's index and ends its absent series: the
// updates this round's evaluation made, then, on a complete round, every
// entry whose series is absent - removed if the consumer no longer holds its
// alert, ended if its last real point is (R + T + 1) periods old. The ends go
// through the Slot's output like any event; an entry leaves the index only
// once its end was taken. After every Plan's state, so the index never runs
// ahead of the decisions it follows; a Plan whose output did not land
// (withheld) is left as it was.
func (coordinator *SlotExecutionCoordinator) applyNoDataEnds(ctx context.Context, request execution.SlotExecutionRequest,
	header execution.InternalExecutionHeader, summary *slotEvaluationSummary, withheld map[execution.PlanIdentity]struct{}) error {
	defer enterOwnerPhase(ctx, slotPhaseNoDataWrite)()
	round := noDataEndsFrom(ctx)
	index := coordinator.ports.NoDataEnds
	if len(round) == 0 || index == nil || coordinator.ports.OpenAlerts == nil {
		return nil
	}
	// The ends' index and the recovery events they send are a step of their
	// own: the fence checked before the first of them (014 ⑩ F1).
	fenceStep(ctx)
	plans := make([]execution.PlanIdentity, 0, len(round))
	for plan := range round {
		plans = append(plans, plan)
	}
	sort.Slice(plans, func(i, j int) bool { return lessPlanIdentity(plans[i], plans[j]) })
	for _, identity := range plans {
		plan := round[identity]
		if _, skip := withheld[identity]; skip {
			// The output did not land, so nothing is decided on the index;
			// the held Levels are still held, and still said.
			coordinator.noDataEndWatch.lose(plan.loaded.Key)
			coordinator.keepSourceHeld(ctx, request, identity)
			continue
		}
		due, ok := duePlan(header.DuePlans, identity)
		if !ok {
			continue
		}
		if plan.loaded.Undecodable > 0 {
			coordinator.observeNoDataEnds(ctx, request, identity, observability.NoDataEndUndecodable, plan.loaded.Undecodable)
		}
		if plan.loaded.Unavailable {
			coordinator.observeNoDataEnds(ctx, request, identity, observability.NoDataEndUnavailable, 1)
			// An index that cannot be read says nothing about the Levels
			// it holds: they stay held, their clocks running, and their
			// line stays up however long the index is unreadable.
			coordinator.noDataEndWatch.lose(plan.loaded.Key)
			coordinator.keepSourceHeld(ctx, request, identity)
			continue
		}
		judged := judgedSourceTime(header, due)
		plan.unwatched = !coordinator.noDataEndWatch.follows(plan.loaded.Key, judged,
			int64(due.CompiledPlan.EvaluationSemantics().EvaluationInterval))
		if err := coordinator.applyPlanNoDataEnds(ctx, request, header.ExecutionID, judged, due, plan, updatesOf(summary, identity), index); err != nil {
			return err
		}
		if !plan.complete {
			// Nor does a round whose answer cannot say who is absent.
			coordinator.keepSourceHeld(ctx, request, identity)
			continue
		}
		coordinator.observeSourceHeld(ctx, request, identity)
	}
	return nil
}

// keepSourceHeld keeps the Plan's held Levels held through a round that
// could not ask about them - its index unreadable, its answer incomplete,
// its output withheld - and writes their account. A Level not asked about
// is otherwise let go after two spans (sourceliveness heldStaleAfter), and
// its line would leave the page while it is still held.
func (coordinator *SlotExecutionCoordinator) keepSourceHeld(ctx context.Context, request execution.SlotExecutionRequest, plan execution.PlanIdentity) {
	if reporter, ok := coordinator.ports.SourceLiveness.(SourceHeldReporter); ok {
		reporter.Keep(plan)
	}
	coordinator.observeSourceHeld(ctx, request, plan)
}

// observeSourceHeldUnindexed writes the held account of every due Plan
// written to end on no data whose no-data end index this round did not
// read - a deployment that keeps none, or a Plan naming no alert identity.
// Its present series' ends are held by the evaluator all the same, and the
// account is this process's, not the index's: without this the holds would
// reach no line and be let go unseen.
func (coordinator *SlotExecutionCoordinator) observeSourceHeldUnindexed(ctx context.Context, request execution.SlotExecutionRequest,
	header execution.InternalExecutionHeader) {
	if coordinator.ports.SourceLiveness == nil {
		return
	}
	round := noDataEndsFrom(ctx)
	for _, due := range header.DuePlans {
		if _, indexed := round[due.Identity]; indexed || !planEndsOnNoData(due) {
			continue
		}
		coordinator.observeSourceHeld(ctx, request, due.Identity)
	}
}

// SourceHeldReporter is a source liveness judge that also says which of a
// Plan's Levels it holds (sourceliveness.Checker).
type SourceHeldReporter interface {
	Held(plan execution.PlanIdentity) (sourceliveness.HeldReport, bool)
	// Keep keeps the Plan's held Levels held through a round that could not
	// ask about them.
	Keep(plan execution.PlanIdentity)
}

// observeSourceHeld writes the Plan's Levels held on a source that cannot be
// shown alive, while any is held and once more when none is: what the
// fleet's SOURCE_UNKNOWN_HELD line reads. Nothing when the judge keeps no
// such account.
func (coordinator *SlotExecutionCoordinator) observeSourceHeld(ctx context.Context, request execution.SlotExecutionRequest, plan execution.PlanIdentity) {
	reporter, ok := coordinator.ports.SourceLiveness.(SourceHeldReporter)
	if !ok {
		return
	}
	report, say := reporter.Held(plan)
	if !say {
		return
	}
	fact := observability.SourceLivenessHeldFact{Levels: report.Levels, PastBound: report.PastBound,
		SourceKind: string(report.Kind), TableID: report.TableID, LastResult: string(report.Last.Result),
		LastReason: string(report.Last.Reason), BoundSeconds: int64(report.Bound / time.Second)}
	if !report.FirstHeld.IsZero() {
		fact.FirstHeldUnix = report.FirstHeld.Unix()
	}
	ctx = observability.ContextWithTraceFields(ctx, observability.TraceFields{StrategyID: plan.StrategyID, BusinessID: plan.BusinessID})
	coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentState, Stage: observability.StageSourceLiveness, Result: observability.ResultSuccess,
		ReasonCode: observability.ReasonNone, Operation: observability.Operation(request.Operation),
		Counts: observability.Counts{Keys: int64(report.Levels)}, SourceLivenessHeld: &fact,
		Trace: observability.TraceFields{StrategyID: plan.StrategyID, BusinessID: plan.BusinessID},
	})
}

func updatesOf(summary *slotEvaluationSummary, plan execution.PlanIdentity) []execution.NoDataEndUpdate {
	if part, found := summary.planPart(plan); found {
		return part.noDataEnds
	}
	return nil
}

// noDataEndDecision is what a Plan's index does this round: the entries put
// and removed, the absent series whose end is due, and the counts of what was
// decided on nothing.
type noDataEndDecision struct {
	write                       execution.NoDataEndWrite
	ends                        map[execution.SeriesIdentityDigest][]execution.NoDataEndEntry
	overflow, notOpen, unjudged int
	// sourceUnknown counts the due ends held because the source could not
	// be shown alive: the entry stays, nothing is sent, and a later round
	// asks again.
	sourceUnknown int
	// sourceFallback counts the stale closes that go ahead with the source
	// still not shown alive, a day past their last real point
	// (strategy.AbsenceSourceFallback).
	sourceFallback int
	// staleLevels is, per absent series, how many of its levels its absence
	// closes have an entry, due or not: a series whose alert's level the set
	// cannot say is closed once every one of them is due (sendNoDataEnds).
	staleLevels map[execution.SeriesIdentityDigest]int
	// notOpenAlerts is the fingerprints of absent entries the consumer's set
	// judged not open, which alarmd's record of its open episodes lets go of
	// too. Not a round's RECOVERY: its episode leaves the record once the
	// sink took it (openepisodes Writer), and not before.
	notOpenAlerts map[string]struct{}
	// seeded counts the open episodes whose absent entries the round seeded;
	// wantDetails is those it could not seed yet, the link's details of them
	// not read.
	seeded      int
	wantDetails []string
	// watched is whether the index holds, after the round, an alert its
	// series' absence closes: the rounds from here are to be watched.
	watched bool
	// retimed counts the entries timed anew by a blind or unwatched round;
	// recordMissing the absent alerts, judged open, alarmd's record of the
	// strategy's open episodes lacks; acrossPieces the due stale closes held
	// because another piece may be reading a series of the alert.
	retimed, recordMissing, acrossPieces int
}

// decideNoDataEnds decides a Plan's index for one round, without I/O. First
// this round's updates: an update nobody could judge only refreshes an entry
// that is there; a judged one keeps or removes it; a new open entry past the
// capacity is not indexed. Then, on a complete round only, each entry whose
// series is absent: left alone when the consumer's set cannot be judged,
// removed when it judges the alert not open, and ended when its last real
// point is (R + T + 1) periods older than the judged period.
//
// A stale close is of the alert and timed by it: from the latest record any of
// its series the index holds had, moved on in every round one of them reports
// - complete or not, judged or not, over the capacity or not (keepSeen) - so
// that an entry is due only where every round since would have moved it had it
// seen the alert's series. Seeing it is never taken from alarmd's record of
// its open episodes, which saves work and may miss one.
func decideNoDataEnds(due execution.DuePlan, plan noDataEndPlan, updates []execution.NoDataEndUpdate,
	judge execution.OpenAlertJudge, judgedAt int64, capacity int) noDataEndDecision {
	held := make(map[execution.NoDataEndEntryKey]execution.NoDataEndEntry, len(plan.loaded.Entries))
	for _, entry := range plan.loaded.Entries {
		held[entry.Key()] = entry
	}
	decision := noDataEndDecision{write: execution.NoDataEndWrite{Key: plan.loaded.Key},
		ends: map[execution.SeriesIdentityDigest][]execution.NoDataEndEntry{}, staleLevels: map[execution.SeriesIdentityDigest]int{},
		notOpenAlerts: map[string]struct{}{}}
	// The alerts this round's present series are of: a stale close is of
	// the alert, and an alert one of whose series still reports is not gone
	// (016 B16 section 7), however many series its dimensions file under it.
	presentAlerts := make(map[string]int64, len(updates))
	for _, update := range updates {
		presentAlerts[update.Entry.Fingerprint] = max(presentAlerts[update.Entry.Fingerprint], update.Entry.LastRealPoint)
		key := update.Entry.Key()
		previous, found := held[key]
		if found {
			// A round judging a period again, or late, never times it from
			// earlier.
			update.Entry.LastRealPoint = max(update.Entry.LastRealPoint, previous.LastRealPoint)
		}
		switch {
		case !update.Judged:
			// Nobody could say whether the alert is open: keep what is
			// there fresh, and decide nothing else.
			if found && !withinStride(due, previous, update.Entry) {
				held[key] = update.Entry
				decision.write.Puts = append(decision.write.Puts, update.Entry)
			}
		case !update.Open:
			if found {
				decision.write.Deletes = append(decision.write.Deletes, key)
				delete(held, key)
			}
		case !found && len(held) >= capacity:
			decision.overflow++
		case found && withinStride(due, previous, update.Entry):
			// Its last real point has not moved a stride on: the entry
			// stands, and its end is timed a stride longer (absenceDue).
		default:
			held[key] = update.Entry
			decision.write.Puts = append(decision.write.Puts, update.Entry)
		}
	}
	latest := decision.keepSeen(due, plan, held, presentAlerts, judgedAt)
	decision.watched = len(latest) > 0
	if !plan.complete {
		return decision
	}
	strategyID := due.CompiledPlan.StrategyRef().StrategyID
	for key, entry := range held {
		if _, present := plan.present[key.Series]; present {
			continue
		}
		tracking := due.CompiledPlan.AbsenceTracking(entry.LevelID)
		if tracking == strategy.AbsenceStaleClose {
			if _, present := presentAlerts[entry.Fingerprint]; present {
				continue
			}
			entry.LastRealPoint = latest[entry.Fingerprint]
		}
		open, judged := false, false
		if judge != nil {
			open, judged = judge.Holds(due.Identity.TenantID, strategyID, entry.Fingerprint)
		}
		span := due.CompiledPlan.AbsenceSpanSeconds(entry.LevelID)
		if tracking == strategy.AbsenceStaleClose && judged && open {
			decision.staleLevels[key.Series]++
			if _, recorded := plan.recorded[entry.Fingerprint]; plan.recorded != nil && !recorded {
				decision.recordMissing++
			}
		}
		switch {
		case !judged:
			decision.unjudged++
		case !open:
			decision.write.Deletes = append(decision.write.Deletes, key)
			decision.notOpenAlerts[entry.Fingerprint] = struct{}{}
			decision.notOpen++
		case tracking == strategy.AbsenceStaleClose && absenceDue(due, entry, judgedAt) && plan.split && !plan.ofOneSeries(entry):
			decision.acrossPieces++
		case tracking == strategy.AbsenceStaleClose && absenceDue(due, entry, judgedAt):
			// Before its absence closes it, the source itself, as a no-data
			// end asks - but a day past its last point it closes all the
			// same (strategy.AbsenceSourceFallback).
			switch {
			case plan.staleSourceAlive(entry, span, len(plan.present) > 0 || len(presentAlerts) > 0):
			case judgedAt-entry.LastRealPoint >= max(span+due.CompiledPlan.AbsenceStrideSeconds(entry.LevelID),
				int64(strategy.AbsenceSourceFallback/time.Second)):
				decision.sourceFallback++
			default:
				decision.sourceUnknown++
				continue
			}
			decision.ends[key.Series] = append(decision.ends[key.Series], entry)
		case tracking == strategy.AbsenceNoDataEnd && absenceDue(due, entry, judgedAt):
			// Before no data ends it, the source itself: no data from a
			// source that may be down is not "it stopped happening".
			if plan.source != nil && !plan.source.alive(entry, span) {
				decision.sourceUnknown++
				continue
			}
			decision.ends[key.Series] = append(decision.ends[key.Series], entry)
		case plan.source != nil && tracking != strategy.AbsenceUntracked && absenceDue(due, entry, judgedAt+absenceStep(due, entry.LevelID)):
			plan.source.dueNext(entry, span)
		}
	}
	if plan.seed != nil && !plan.blind {
		decision.seed(due, plan.seed, held, presentAlerts, judge, judgedAt, capacity)
	}
	return decision
}

// unrecordedOf is how many of the alerts closed alarmd's record of the
// strategy's open episodes did not hold: every one where the record is not
// known.
func (plan noDataEndPlan) unrecordedOf(closed map[string]struct{}) int {
	count := 0
	for fingerprint := range closed {
		if _, recorded := plan.recorded[fingerprint]; !recorded {
			count++
		}
	}
	return count
}

// ofOneSeries is whether an entry's alert is of the series it names alone.
func (plan noDataEndPlan) ofOneSeries(entry execution.NoDataEndEntry) bool {
	return entry.Series != seedSeries(entry.Fingerprint) && (plan.oneSeries == nil || plan.oneSeries(entry))
}

// keepSeen moves the held stale close entries of every alert a series of this
// round reports on to the period it reports at - its own series' and any other
// of the alert's, a stride at a time as an update's (withinStride) - and lets
// go of its seeded ones, its series' own entry timing it from here. A blind or
// unwatched round times anew the alerts no one series' State answers for: a
// series of theirs may have reported unsaid. It returns the latest record held
// of each alert, which its close is timed from.
func (decision *noDataEndDecision) keepSeen(due execution.DuePlan, plan noDataEndPlan,
	held map[execution.NoDataEndEntryKey]execution.NoDataEndEntry, presentAlerts map[string]int64, judgedAt int64) map[string]int64 {
	latest := make(map[string]int64, len(held))
	for key, entry := range held {
		if due.CompiledPlan.AbsenceTracking(entry.LevelID) != strategy.AbsenceStaleClose {
			continue
		}
		seen, reporting := presentAlerts[entry.Fingerprint]
		if _, present := plan.present[key.Series]; present {
			seen = max(seen, judgedAt)
		}
		if reporting && key.Series == seedSeries(entry.Fingerprint) {
			decision.write.Deletes = append(decision.write.Deletes, key)
			delete(held, key)
			continue
		}
		if (plan.blind || plan.unwatched) && seen < judgedAt && entry.LastRealPoint < judgedAt && !plan.ofOneSeries(entry) {
			entry.LastRealPoint = judgedAt
			held[key] = entry
			decision.write.Puts = append(decision.write.Puts, entry)
			decision.retimed++
		}
		if seen-entry.LastRealPoint >= due.CompiledPlan.AbsenceStrideSeconds(entry.LevelID) {
			entry.LastRealPoint = seen
			held[key] = entry
			decision.write.Puts = append(decision.write.Puts, entry)
		}
		latest[entry.Fingerprint] = max(latest[entry.Fingerprint], entry.LastRealPoint)
	}
	return latest
}

// seed seeds absent entries for the open episodes of the strategy no series
// of this round reports, no entry holds and the consumer's set judges open
// (016 B16 section 7): one per level absence closes, its last real point this
// period - the absence is timed from the round that first sees it - with the
// alert's dimensions, and its business for a global business Plan, as the
// link holds them. An episode whose details are not read yet is asked for and
// seeded on a later round; one the set judges not open is let go of. A no-data
// alert - the strategy's no-data detection raises its own, open just while its
// series is absent - is none of absence's to close, as the platform leaves it
// out (checker/close.py:271): the detection ends it.
func (decision *noDataEndDecision) seed(due execution.DuePlan, seed *noDataEndSeed, held map[execution.NoDataEndEntryKey]execution.NoDataEndEntry,
	presentAlerts map[string]int64, judge execution.OpenAlertJudge, judgedAt int64, capacity int) {
	if judge == nil {
		return
	}
	indexed := make(map[string]struct{}, len(held))
	for _, entry := range held {
		indexed[entry.Fingerprint] = struct{}{}
	}
	candidates := make([]string, 0, len(seed.open))
	for fingerprint := range seed.open {
		_, present := presentAlerts[fingerprint]
		_, kept := indexed[fingerprint]
		if !present && !kept {
			candidates = append(candidates, fingerprint)
		}
	}
	sort.Strings(candidates)
	tenantID, strategyID := due.Identity.TenantID, due.CompiledPlan.StrategyRef().StrategyID
	for _, fingerprint := range candidates {
		open, judged := judge.Holds(tenantID, strategyID, fingerprint)
		switch {
		case !judged:
			continue
		case !open:
			decision.notOpenAlerts[fingerprint] = struct{}{}
			continue
		}
		dimensions, business, ok := seed.details.EpisodeDetail(tenantID, strategyID, fingerprint)
		if !ok {
			decision.wantDetails = append(decision.wantDetails, fingerprint)
			continue
		}
		if _, noData := dimensions[contract.NoDataDimensionTag]; noData {
			continue
		}
		if len(held)+len(seed.levels) > capacity {
			decision.overflow++
			continue
		}
		attributed := ""
		if seed.global {
			attributed = business
		}
		for _, level := range seed.levels {
			entry := execution.NoDataEndEntry{Series: seedSeries(fingerprint), LevelID: level, Fingerprint: fingerprint,
				Dimensions: dimensions, LastRealPoint: judgedAt, AttributedBusinessID: attributed}
			held[entry.Key()] = entry
			decision.write.Puts = append(decision.write.Puts, entry)
		}
		decision.seeded++
		decision.watched = true
	}
}

// staleSourceAlive is whether a stale close goes ahead on its source (016 B16
// section 3.5): the probe shows it alive; or the probe cannot judge the source
// - or there is no probe - and this round of the Plan's piece has a series
// present (presentAny), the source's own evidence that it still answers. None
// present on a source the probe cannot judge is no evidence: held, as a source
// the probe cannot show alive is.
func (plan noDataEndPlan) staleSourceAlive(entry execution.NoDataEndEntry, spanSeconds int64, presentAny bool) bool {
	if plan.source == nil {
		return presentAny
	}
	switch plan.source.verdict(entry, spanSeconds).Result {
	case sourceliveness.ResultAlive:
		return true
	case sourceliveness.ResultUnsupported:
		return presentAny
	}
	return false
}

// withinStride is whether next only moves previous's last real point less than
// its level's stride on (strategy.AbsenceStrideSeconds): a stale close's entry
// of a present series is written once its last point moved a stride, not each
// round; anything else of the entry moved, or a no-data end's, is written.
func withinStride(due execution.DuePlan, previous, next execution.NoDataEndEntry) bool {
	stride := due.CompiledPlan.AbsenceStrideSeconds(next.LevelID)
	if stride <= 0 || next.LastRealPoint < previous.LastRealPoint || next.LastRealPoint-previous.LastRealPoint >= stride ||
		next.Fingerprint != previous.Fingerprint || next.AttributedBusinessID != previous.AttributedBusinessID ||
		len(next.Dimensions) != len(previous.Dimensions) {
		return false
	}
	for name, value := range next.Dimensions {
		if other, found := previous.Dimensions[name]; !found || string(other) != string(value) {
			return false
		}
	}
	return true
}

func (coordinator *SlotExecutionCoordinator) applyPlanNoDataEnds(ctx context.Context, request execution.SlotExecutionRequest,
	executionID string, judgedAt int64, due execution.DuePlan, plan noDataEndPlan, updates []execution.NoDataEndUpdate, index execution.NoDataEndIndex) error {
	judge, _ := coordinator.ports.OpenAlerts.(execution.OpenAlertJudge)
	decision := decideNoDataEnds(due, plan, updates, judge, judgedAt, MaxNoDataEndEntriesPerPlan)
	if forgetter, ok := coordinator.ports.OpenAlerts.(execution.OpenEpisodeForgetter); ok && len(decision.notOpenAlerts) > 0 {
		fingerprints := make([]string, 0, len(decision.notOpenAlerts))
		for fingerprint := range decision.notOpenAlerts {
			fingerprints = append(fingerprints, fingerprint)
		}
		sort.Strings(fingerprints)
		forgetter.ForgetEpisodes(due.Identity.TenantID, due.CompiledPlan.StrategyRef().StrategyID, fingerprints)
	}
	if len(decision.wantDetails) > 0 && plan.seed != nil {
		plan.seed.details.WantEpisodeDetails(due.Identity.TenantID, due.CompiledPlan.StrategyRef().StrategyID, decision.wantDetails)
	}
	seenSince, stateUnread := coordinator.holdSeenSince(ctx, request, judgedAt, due, &decision)
	write := decision.write
	write.TTL = noDataEndTTL(due)
	for outcome, count := range map[string]int{observability.NoDataEndOverflow: decision.overflow,
		observability.NoDataEndRetimed: decision.retimed, observability.NoDataEndRecordMissing: decision.recordMissing,
		observability.NoDataEndAcrossPieces: decision.acrossPieces, observability.NoDataEndSeenSince: seenSince,
		observability.NoDataEndStateUnread: stateUnread,
		observability.NoDataEndNotOpen:     decision.notOpen, observability.NoDataEndUnjudged: decision.unjudged,
		observability.NoDataEndSourceUnknown: decision.sourceUnknown, observability.NoDataEndSourceFallback: decision.sourceFallback,
		observability.NoDataEndSeeded: decision.seeded} {
		if count > 0 {
			coordinator.observeNoDataEnds(ctx, request, due.Identity, outcome, count)
		}
	}
	if len(decision.ends) > 0 {
		// Before the recovery events, whose send reports a failure rather
		// than raising it: a refused owner sends none and returns.
		cleared, notCleared := coordinator.beforeWrite(ctx, true)
		if notCleared != nil {
			return notCleared
		}
		ctx = cleared
		sends := coordinator.sendNoDataEnds(ctx, request, executionID, judgedAt, due, decision.ends, decision.staleLevels)
		write.Deletes = append(append(write.Deletes, sends.sent...), sends.held...)
		// Its series' absence closed the alert at every level: none of its
		// entries ends anything any more, due or not, whichever of its
		// series they are of.
		for _, entry := range plan.loaded.Entries {
			if _, closed := sends.staleClosed[entry.Fingerprint]; closed {
				write.Deletes = append(write.Deletes, entry.Key())
			}
		}
		for outcome, count := range map[string]int{observability.NoDataEndSent: len(sends.sent) - sends.staleEntries,
			observability.NoDataEndStaleClosed: len(sends.staleClosed), observability.NoDataEndLevelNotOpen: len(sends.held),
			observability.NoDataEndClosedUnrecorded: plan.unrecordedOf(sends.staleClosed),
			observability.NoDataEndSendFailed:       sends.failed, observability.NoDataEndUnjudged: sends.levelUnknown} {
			if count > 0 {
				coordinator.observeNoDataEnds(ctx, request, due.Identity, outcome, count)
			}
		}
	}
	if plan.carry != nil {
		write = withCarriedEnds(write, *plan.carry)
	}
	if len(write.Puts) == 0 && len(write.Deletes) == 0 {
		coordinator.noDataEndWatch.keep(plan.loaded.Key, judgedAt, decision.watched)
		return nil
	}
	// The index's write takes no owner fence: checked before it, in this
	// step, the Slot begun. Raised, unlike the write's own failure.
	cleared, notCleared := coordinator.beforeWrite(ctx, true)
	if notCleared != nil {
		return notCleared
	}
	ctx = cleared
	if err := execution.EnterCommit(ctx, execution.SlotStageState); err != nil {
		return err
	}
	if err := index.ApplyNoDataEnds(ctx, write); err != nil {
		// Reported, not raised: what this round decided is already sent, and
		// the next round that evaluates or walks these series writes again.
		coordinator.noDataEndWatch.lose(plan.loaded.Key)
		coordinator.observeNoDataEnds(ctx, request, due.Identity, observability.NoDataEndUnavailable, 1)
		if plan.carry != nil && plan.carry.shared {
			// Taken up from its sources and not written: its sources are not consumed, and it takes them up again
			// next round.
			crossPiecesFrom(ctx).noteEndsUntaken(due.Identity)
		}
		return nil
	}
	coordinator.noDataEndWatch.keep(plan.loaded.Key, judgedAt, decision.watched)
	if plan.carry != nil && !plan.carry.shared {
		// Only once the new generation holds them: an entry removed from
		// the old index first and not written to the new one would be lost
		// with the alert it ends.
		if err := index.ApplyNoDataEnds(ctx, clearCarriedEnds(*plan.carry, write)); err != nil {
			coordinator.observeNoDataCarry(ctx, request.Operation, NoDataCarryEndsPreviousNotCleared, 1)
		}
	}
	return nil
}

// judgedSourceTime is the source time of the period this round judged for a
// Plan: the newest step its primary requirement accepted, which is the
// source time a record of a present series carries. An absent series' end
// is timed from it as a present one's is (trigger noDataEndDueV2), and its
// event is about that period.
func judgedSourceTime(header execution.InternalExecutionHeader, due execution.DuePlan) int64 {
	evaluation := int64(header.Contract.Slot.EvaluationTime)
	judged, found := int64(0), false
	for _, requirement := range header.Requirements {
		if requirement.Role != execution.InputRolePrimary || requirement.StepMillis <= 0 {
			continue
		}
		for _, consumer := range requirement.Consumers {
			if consumer.Consumer.Plan != due.Identity {
				continue
			}
			end := min(evaluation+requirement.RelativeWindow.EndOffsetSeconds, evaluation)
			judged, found = max(judged, end-requirement.StepMillis/1000), true
		}
	}
	if !found {
		return evaluation - int64(due.CompiledPlan.EvaluationSemantics().EvaluationInterval)
	}
	return judged
}

// absenceDue is whether an entry's level has had no real point through its
// absence span (strategy.AbsenceSpanSeconds) at the judged period's source
// time: (R + T + 1) periods for a no-data end; the platform's tolerance for a
// stale close, and its stride more, the entry's last real point being up to a
// stride behind (withinStride) - the close lands in [span, span + stride] past
// the series' last point, never before. False for a level not tracked.
func absenceDue(due execution.DuePlan, entry execution.NoDataEndEntry, now int64) bool {
	plan := due.CompiledPlan
	if plan.AbsenceTracking(entry.LevelID) == strategy.AbsenceUntracked {
		return false
	}
	return now-entry.LastRealPoint >= plan.AbsenceSpanSeconds(entry.LevelID)+plan.AbsenceStrideSeconds(entry.LevelID)
}

// absenceStep is an entry's level's period, in seconds.
func absenceStep(due execution.DuePlan, levelID uint32) int64 {
	for _, level := range due.CompiledPlan.Levels().All() {
		if level.Definition().LevelID == levelID {
			return int64(level.Trigger().StepSeconds)
		}
	}
	return 0
}

// noDataEndTTL is how long a Plan's index lives without a write: twice the
// longest wait of its levels for an absent series' end, and a day at least,
// so an entry outlives the wait - a no-data end's span; a stale close's span
// and stride, or a day where its source cannot be shown alive
// (strategy.AbsenceSourceFallback), when no series of the Plan writes at all.
func noDataEndTTL(due execution.DuePlan) time.Duration {
	plan := due.CompiledPlan
	longest := int64(0)
	for _, level := range plan.Levels().All() {
		levelID := level.Definition().LevelID
		wait := plan.AbsenceSpanSeconds(levelID) + plan.AbsenceStrideSeconds(levelID)
		if plan.AbsenceTracking(levelID) == strategy.AbsenceStaleClose {
			wait = max(wait, int64(strategy.AbsenceSourceFallback/time.Second))
		}
		longest = max(longest, wait)
	}
	return max(24*time.Hour, 2*time.Duration(longest)*time.Second)
}

// noDataEndSends is what sending a Plan's due ends did: the entries whose end
// the sink took and those held because none of their due levels is the one the
// alert is at; the alerts, by fingerprint, their series' absence closed -
// every entry of theirs is moot, due or not - and how many of the entries sent
// were theirs;
// how many series the sink did not take; and how many stale closes waited, the
// set not saying which level the alert is at and a level of theirs not due.
type noDataEndSends struct {
	sent, held           []execution.NoDataEndEntryKey
	staleClosed          map[string]struct{}
	staleEntries         int
	failed, levelUnknown int
}

// sendNoDataEnds sends each absent series' end: the close of its alert at
// every level when its absence closes the level the alert is at (016 B16
// section 5), otherwise one event for its due no-data levels. staleLevels is
// how many levels absence closes each series has an entry of.
func (coordinator *SlotExecutionCoordinator) sendNoDataEnds(ctx context.Context, request execution.SlotExecutionRequest,
	executionID string, sourceTime int64, due execution.DuePlan, ends map[execution.SeriesIdentityDigest][]execution.NoDataEndEntry,
	staleLevels map[execution.SeriesIdentityDigest]int) noDataEndSends {
	series := make([]execution.SeriesIdentityDigest, 0, len(ends))
	for digest := range ends {
		series = append(series, digest)
	}
	sort.Slice(series, func(i, j int) bool { return series[i] < series[j] })
	now := int64(request.Contract.Slot.EvaluationTime)
	sends := noDataEndSends{staleClosed: map[string]struct{}{}}
	write := func(event *contract.TriggerEventV1, err error) bool {
		if err == nil {
			// Its entry stays in the index until it is taken.
			err = coordinator.writeEvents(ctx, request.Operation, due, []contract.TriggerEventV1{*event}, nil)
		}
		if err != nil {
			sends.failed++
			return false
		}
		// writeEvents told the copy of the acknowledged end; told again, the
		// open-episode record and the open count heard it twice.
		return true
	}
	for _, digest := range series {
		var stale, noData []execution.NoDataEndEntry
		for _, entry := range ends[digest] {
			if due.CompiledPlan.AbsenceTracking(entry.LevelID) == strategy.AbsenceStaleClose {
				stale = append(stale, entry)
			} else {
				noData = append(noData, entry)
			}
		}
		if len(stale) > 0 {
			if _, closed := sends.staleClosed[stale[0].Fingerprint]; closed {
				// Closed already for another of the alert's series.
				continue
			}
			// Timed by the level the alert is at (016 B16 section 3.2): its
			// entry must be among the due ones. Where the set cannot say
			// which level that is - an alert this process did not open, or
			// not since it was last forgotten - by the longest: every level
			// of the series it closes must be due, and the close names the
			// most severe of them. Never earlier than the alert's own level
			// would close it.
			current, known := currentLevel(coordinator.ports.OpenAlerts, due.Identity, stale[0].Fingerprint)
			if !known && len(stale) == staleLevels[digest] {
				current, known = slices.MinFunc(stale, func(left, right execution.NoDataEndEntry) int {
					return int(left.LevelID) - int(right.LevelID)
				}).LevelID, true
			}
			index := slices.IndexFunc(stale, func(entry execution.NoDataEndEntry) bool { return entry.LevelID == current })
			switch {
			case !known:
				sends.levelUnknown++
			case index >= 0:
				entry := stale[index]
				if write(trigger.BuildAbsentStaleCloseV1(trigger.AbsentNoDataEndV1{
					TenantID: due.Identity.TenantID, BusinessID: due.Identity.BusinessID, Plan: due.CompiledPlan,
					DimensionIdentityDigest: string(digest), Dimensions: entry.Dimensions, DedupeMD5: entry.Fingerprint,
					SourceTime: sourceTime, EvaluationTime: now, ExecutionID: executionID, LevelIDs: []uint32{current},
					MaxEvidenceBytes: noDataEndMaxEvidenceBytes, AttributedBusinessID: entry.AttributedBusinessID,
				})) {
					sends.staleClosed[entry.Fingerprint] = struct{}{}
					for _, entry := range stale {
						sends.sent = append(sends.sent, entry.Key())
					}
					sends.staleEntries += len(stale)
				}
				// Closed at every level, or to be closed next round: its
				// no-data levels end nothing of their own.
				continue
			default:
				for _, entry := range stale {
					sends.held = append(sends.held, entry.Key())
				}
			}
		}
		if len(noData) == 0 {
			continue
		}
		levels := make([]uint32, 0, len(noData))
		for _, entry := range noData {
			levels = append(levels, entry.LevelID)
		}
		sort.Slice(levels, func(i, j int) bool { return levels[i] < levels[j] })
		levels, ended := currentLevelEnds(coordinator.ports.OpenAlerts, due.Identity, noData[0].Fingerprint, levels)
		if !ended {
			for _, entry := range noData {
				sends.held = append(sends.held, entry.Key())
			}
			continue
		}
		if write(trigger.BuildAbsentNoDataEndV1(trigger.AbsentNoDataEndV1{
			TenantID: due.Identity.TenantID, BusinessID: due.Identity.BusinessID, Plan: due.CompiledPlan,
			DimensionIdentityDigest: string(digest), Dimensions: noData[0].Dimensions, DedupeMD5: noData[0].Fingerprint,
			SourceTime: sourceTime, EvaluationTime: now, ExecutionID: executionID,
			LevelIDs: levels, MaxEvidenceBytes: noDataEndMaxEvidenceBytes, AttributedBusinessID: noData[0].AttributedBusinessID,
		})) {
			for _, entry := range noData {
				sends.sent = append(sends.sent, entry.Key())
			}
		}
	}
	return sends
}

// currentLevel is the level the alert of fingerprint is at - the lowest open
// level id, as the open-alert gate takes it - and whether the set can say: a
// set that keeps no levels, or does not know the alert's, cannot; nor can one
// that holds none of its levels open.
func currentLevel(set any, plan execution.PlanIdentity, fingerprint string) (uint32, bool) {
	levelSet, ok := set.(contract.OpenLevelSet)
	if !ok {
		return 0, false
	}
	open, known := levelSet.OpenLevels(plan.TenantID, plan.StrategyID, fingerprint)
	if !known || len(open) == 0 {
		return 0, false
	}
	return slices.Min(open), true
}

// currentLevelEnds is the due levels an absent series' end carries: only
// the Level the alert is at - the lowest open Level id, as the open-alert
// gate takes it (trigger openLevelResultsV2) - when the set knows the
// series' open Levels; every due level otherwise, as before it could tell.
// ended is false when none of them is that Level.
func currentLevelEnds(set any, plan execution.PlanIdentity, fingerprint string, levels []uint32) ([]uint32, bool) {
	levelSet, ok := set.(contract.OpenLevelSet)
	if !ok {
		return levels, true
	}
	open, known := levelSet.OpenLevels(plan.TenantID, plan.StrategyID, fingerprint)
	if !known {
		return levels, true
	}
	if len(open) == 0 || !slices.Contains(levels, slices.Min(open)) {
		return nil, false
	}
	return []uint32{slices.Min(open)}, true
}

// observeNoDataEnds reports one outcome of a Plan's index, counted.
func (coordinator *SlotExecutionCoordinator) observeNoDataEnds(ctx context.Context, request execution.SlotExecutionRequest,
	plan execution.PlanIdentity, outcome string, count int) {
	ctx = observability.ContextWithTraceFields(ctx, observability.TraceFields{StrategyID: plan.StrategyID, BusinessID: plan.BusinessID})
	coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentState, Stage: observability.StageNoDataEnd, Result: observability.ResultSuccess,
		ReasonCode: observability.ReasonNone, Operation: observability.Operation(request.Operation),
		Counts: observability.Counts{Keys: int64(count)}, NoDataEnd: outcome,
		Trace: observability.TraceFields{StrategyID: plan.StrategyID, BusinessID: plan.BusinessID},
	})
}
