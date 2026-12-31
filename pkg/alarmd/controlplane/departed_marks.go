// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"context"
	"sort"
	"strconv"
)

// ReasonDepartedMark is the reason of a REMOVED that the writer's departure
// mark ended the removal grace with (BuildRequest.DepartedMarks).
const ReasonDepartedMark = "DEPARTED_MARK"

// StrategyRemoval is one strategy a round's Catalog took out, and what took
// it out: the writer's departure mark, the end of the removal grace, or the
// writer's statement that it holds the last good document.
type StrategyRemoval struct {
	StrategyID string
	Cause      string
}

const (
	// RemovalCauseDepartedMark: the writer marked the strategy disabled or
	// deleted, no earlier than the last listing it left (DEPARTED_MARK).
	RemovalCauseDepartedMark = "departed_mark"
	// RemovalCauseGraceExpired: absent for the whole AbsenceGracePeriod.
	RemovalCauseGraceExpired = "grace_expired"
	// RemovalCauseWriterStatement: absent from a list the writer states it
	// holds the last good document for.
	RemovalCauseWriterStatement = "writer_statement"
)

// ByWriter is whether the writer took the strategy out - its statement that it
// holds the last good list (writer_statement), or its departure mark
// (departed_mark) - rather than the end of the removal grace. Under the
// statement, the writer every deployment that closes absent alerts runs
// under, writer_statement is the only removal there is, and the Catalog reads
// no mark for it; the strategy's mark is the absent close's to read.
func (removal StrategyRemoval) ByWriter() bool {
	return removal.Cause == RemovalCauseWriterStatement || removal.Cause == RemovalCauseDepartedMark
}

// StrategyRemovalCauses is the closed set of StrategyRemoval.Cause.
func StrategyRemovalCauses() []string {
	return []string{RemovalCauseDepartedMark, RemovalCauseGraceExpired, RemovalCauseWriterStatement}
}

const (
	// DepartedMarkRemoved: a mark that ends the strategy's grace.
	DepartedMarkRemoved = "removed"
	// DepartedMarkNone: the writer holds no mark for the strategy.
	DepartedMarkNone = "none"
	// DepartedMarkStale: a mark written before the last listing the
	// strategy left - an earlier departure it came back from.
	DepartedMarkStale = "stale"
	// DepartedMarkUnlisted: a mark, but the listing the strategy left is not
	// known (ObjectDisposition.ListedUnder is zero), so nothing tells this
	// departure from an earlier one.
	DepartedMarkUnlisted = "unlisted"
	// DepartedMarkSuperseded: a mark for a change the version last listed was
	// saved at or after - the list had moved past the departure it records.
	DepartedMarkSuperseded = "superseded"
	// DepartedMarkUnversioned: a mark that cannot be ordered with the version
	// last listed - it says nothing of when its change was saved, or the
	// version's own saving time is not known.
	DepartedMarkUnversioned = "unversioned"
	// DepartedMarkUnconfirmed: a mark no round of the writer begun after it
	// has completed yet - or a writer that leaves no completion of its rounds
	// - so nothing that writes the list has looked at the strategy since the
	// round that marked it.
	DepartedMarkUnconfirmed = "unconfirmed"
	// DepartedMarkInvalid: a mark that does not decode under the contract.
	DepartedMarkInvalid = "invalid"
	// DepartedMarkReadFailed: the read of the marks, or of the writer's round
	// completion a mark waits on, failed.
	DepartedMarkReadFailed = "read_failed"
)

// DepartedMarkLookupResults is the closed set of what a lookup of an absent
// strategy's departure mark came to. All but removed leave the strategy to
// its grace.
func DepartedMarkLookupResults() []string {
	return []string{DepartedMarkRemoved, DepartedMarkNone, DepartedMarkStale, DepartedMarkUnlisted,
		DepartedMarkSuperseded, DepartedMarkUnversioned, DepartedMarkUnconfirmed, DepartedMarkInvalid,
		DepartedMarkReadFailed}
}

// departedMarkClockMargin is how many seconds past a mark's departed_at the
// writer's round must have begun to count as begun after the mark. The two
// are read off the writer's processes' clocks - the mark off the one whose
// round wrote it, the round's start possibly off another worker's. On one
// clock no margin is needed: departed_at is rounded up and the round's start
// down, so a start no earlier than departed_at began after the mark. A clock
// running ahead of the mark's by d makes a round begun up to d before the
// mark look begun after it; requiring two seconds past departed_at holds for
// any d under two seconds, and clocks kept by NTP differ by milliseconds. A
// clock running behind only delays the confirmation. The writer's rounds are
// a minute apart, so the margin delays no removal.
const departedMarkClockMargin = 2

// absence is what an absent strategy is judged against: the change signal of
// the last observation that listed it (ObjectDisposition.ListedUnder); when
// the version that observation listed was saved, on the writer's database
// clock - the update_time of its document, which is the revision of its Plan
// in the last good publication (listedVersion); and when the writer's latest
// completed round began, as this round read it (refreshedAt). Zero for any
// when it is not known.
type absence struct {
	listedUnder   int64
	listedVersion int64
	refreshedAt   int64
}

// departedMarkEndsGrace is the rule. A mark ends the grace when it says the
// strategy was disabled or deleted, and
//
//   - it was written no earlier than the change signal of the last
//     observation that listed the strategy (listedUnder), and
//   - the change it records was saved after the version that observation
//     listed (changed_at later than listedVersion), and
//   - a round of the writer begun after it has completed (refreshedAt at
//     least departedMarkClockMargin past departed_at).
//
// Not knowing any of them is not knowing which departure the mark is about,
// or whether the writer still holds it, and the grace runs.
//
// The listing is the second guard against a mark left over from an earlier
// departure the strategy came back from, not the first. The first is the
// writer's: bk-monitor's cache manager deletes the mark of every strategy it
// lists, in the same transaction as the list, on its incremental and full
// refreshes alike, so a listed strategy holds no mark to be left over. The
// listing catches what that misses only when the change signal moved between
// the departure and the listing again, and the full refresh lists strategies
// without moving it. Both moments are written by the writer, possibly by two
// of its processes and so read off two clocks; they are compared across
// neighbouring refresh rounds, a minute or more apart, and a skew wider than
// that reads a fresh mark as stale: the grace, the side that removes nothing
// early.
//
// The version guards the writer's race the listing cannot see: a round that
// confirmed the strategy disabled, then - after its owner enabled it again
// and a later round published it back - took it out of the list and marked
// it. That mark is written after the last listing, but the version last
// listed is the enabled one, saved after the disable the mark records, and
// the mark is not taken. Both times are the writer's database clock: the
// document's update_time and the change's saving time. A change saved in the
// same second as the listed version cannot be ordered with it, and is not
// taken. What the version cannot see is a re-enable that does not move
// update_time - a bulk update of the strategy rows skips it - and the first
// guard against that race is the writer's again: a round that finds the list
// published by another since it began gives up rather than writes.
//
// The writer's round completion guards the same race with no later round in
// it: a round that confirms the strategy disabled, sees its owner enable it
// again before it writes, and marks it; nothing has published the enabled
// version, so neither the listing nor the version can tell. The mark is taken
// only once a round of the writer begun after it - departedMarkClockMargin
// past departed_at - has completed (<prefix>.strategy_refreshed_at, which
// every completed incremental round writes, one that found nothing saved
// included). Such a round reads the saved changes after the mark: an enable
// it finds lists the strategy again and deletes the mark in one transaction,
// so a mark still there, its strategy still absent, is about a strategy that
// round found not enabled. The marking round's own completion began before
// its mark and never confirms it, and a writer that leaves no completion
// confirms nothing: every mark waits, and the grace runs. Waiting for the
// next round costs about a minute.
func departedMarkEndsGrace(mark DepartedMark, at absence) bool {
	return departedMarkResult(mark, true, at) == DepartedMarkRemoved
}

// departedMarkResult is what a lookup of one absent strategy came to.
func departedMarkResult(mark DepartedMark, found bool, at absence) string {
	switch {
	case !found:
		return DepartedMarkNone
	case mark.State != "disabled" && mark.State != "deleted":
		return DepartedMarkInvalid
	case at.listedUnder <= 0:
		return DepartedMarkUnlisted
	case mark.DepartedAt.Unix() < at.listedUnder:
		return DepartedMarkStale
	case mark.ChangedAt.IsZero() || at.listedVersion <= 0:
		return DepartedMarkUnversioned
	case at.listedVersion >= mark.ChangedAt.Unix():
		return DepartedMarkSuperseded
	case at.refreshedAt < mark.DepartedAt.Unix()+departedMarkClockMargin:
		return DepartedMarkUnconfirmed
	default:
		return DepartedMarkRemoved
	}
}

// awaitsRound is whether a mark ends the grace once a round of the writer
// begun after it has completed: whether this round needs to know when the
// writer's latest completed round began.
func awaitsRound(mark DepartedMark, at absence) bool {
	return departedMarkResult(mark, true, at) == DepartedMarkUnconfirmed
}

// departedMarkDetail is the evidence a DEPARTED_MARK removal carries, in the
// audit and on the line that names the removal.
func departedMarkDetail(mark DepartedMark, at absence) string {
	return "state=" + mark.State + " departed_at=" + strconv.FormatInt(mark.DepartedAt.Unix(), 10) +
		" listed_under=" + strconv.FormatInt(at.listedUnder, 10) +
		" changed_at=" + strconv.FormatInt(mark.ChangedAt.Unix(), 10) +
		" listed_version=" + strconv.FormatInt(at.listedVersion, 10) +
		" refreshed_at=" + strconv.FormatInt(at.refreshedAt, 10)
}

// planSavedAt is when the version a Plan was compiled from was saved: its
// strategy revision, which for the Legacy source's documents is their
// update_time in whole seconds. Zero when the revision is not such a number
// (a digest, for a document without update_time).
func planSavedAt(plan FrozenPlan) int64 {
	saved, err := strconv.ParseInt(plan.Plan.StrategyRef.Revision, 10, 64)
	if err != nil || saved <= 0 {
		return 0
	}
	return saved
}

// listedVersions is when the version of each strategy these Query Groups run
// was saved (planSavedAt): every piece of a strategy runs the same version.
func listedVersions(groups []QueryGroup) map[string]int64 {
	result := map[string]int64{}
	for _, group := range groups {
		for _, plan := range group.Plans {
			result[plan.Identity.StrategyID] = planSavedAt(plan)
		}
	}
	return result
}

// indexListedUnder is the listing each strategy under grace left, from the
// published audit's PENDING_REMOVAL dispositions. One without it is left
// out, and the strategy reads as not known.
func indexListedUnder(dispositions []ObjectDisposition) map[string]int64 {
	result := make(map[string]int64)
	for _, disposition := range dispositions {
		if disposition.Scope == "STRATEGY" && disposition.Disposition == DispositionPendingRemoval &&
			disposition.SourceID != "" && disposition.ListedUnder > 0 {
			result[disposition.SourceID] = disposition.ListedUnder
		}
	}
	return result
}

// pendingRemovals is the strategies a Catalog keeps under the grace, with
// what each is judged against: the listing it left (zero when not known),
// and the version its retained Plan runs.
func pendingRemovals(catalog Catalog) map[string]absence {
	versions := listedVersions(catalog.QueryGroups)
	result := map[string]absence{}
	for _, disposition := range catalog.Dispositions {
		if disposition.Scope == "STRATEGY" && disposition.Disposition == DispositionPendingRemoval && disposition.SourceID != "" {
			result[disposition.SourceID] = absence{listedUnder: disposition.ListedUnder, listedVersion: versions[disposition.SourceID]}
		}
	}
	return result
}

// absences is the strategies of the last good publication this observation
// does not list, with what each is judged against: the listing it left - the
// one its PENDING_REMOVAL carries when it is under the grace already, the
// reconciler's own memory of the observation before (listedUnder) when it is
// newly absent - and the version its last good Plan runs.
func absences(lastGood *PublishedSnapshot, cycle observedCycle, previous []ObjectDisposition, listedUnder map[string]int64) map[string]absence {
	result := map[string]absence{}
	if lastGood == nil {
		return result
	}
	observed := make(map[string]struct{}, len(cycle.strategies))
	for _, strategy := range cycle.strategies {
		observed[strategy.SourceID] = struct{}{}
	}
	graced := indexAbsentSince(previous)
	carried := indexListedUnder(previous)
	for _, group := range lastGood.QueryGroups {
		for _, plan := range group.Plans {
			sourceID := plan.Identity.StrategyID
			if _, found := observed[sourceID]; found {
				continue
			}
			at := absence{listedUnder: listedUnder[sourceID], listedVersion: planSavedAt(plan)}
			if _, under := graced[sourceID]; under {
				at.listedUnder = carried[sourceID]
			}
			result[sourceID] = at
		}
	}
	return result
}

// departedMarkRound is what one round asked of the writer's marks: which
// strategies, what it found, what each lookup came to, and - asked at most
// once, and only when a mark waits on it - when the writer's latest
// completed round began (refreshedAt; refreshedRead once asked, and
// refreshedFailed when that read failed).
type departedMarkRound struct {
	asked           map[string]bool
	marks           map[string]DepartedMark
	lookups         map[string]int
	refreshedAt     int64
	refreshedRead   bool
	refreshedFailed bool
}

// judged is an absence with what this round read of the writer's rounds.
func (round *departedMarkRound) judged(at absence) absence {
	at.refreshedAt = round.refreshedAt
	return at
}

// endsAnyGrace is whether a mark this round read ends the grace of one of
// these strategies.
func (round *departedMarkRound) endsAnyGrace(absent map[string]absence) bool {
	for sourceID, at := range absent {
		if mark, found := round.marks[sourceID]; found && departedMarkEndsGrace(mark, round.judged(at)) {
			return true
		}
	}
	return false
}

// read asks the source for the marks of the absent strategies not asked
// for yet this round: one call for all of them, none when there are none or
// the source keeps no marks; and, when a mark it found waits on the writer's
// next round, when the writer's latest completed round began - one more call,
// once a round. A failed read leaves them without marks - the grace - and is
// counted, as is a mark that does not decode; a failed read of the writer's
// round counts the marks that waited on it, which wait on.
func (round *departedMarkRound) read(ctx context.Context, source StrategySource, absent map[string]absence) {
	marker, ok := source.(DepartedMarkSource)
	if !ok {
		return
	}
	ids := make([]string, 0, len(absent))
	for sourceID := range absent {
		if !round.asked[sourceID] {
			ids = append(ids, sourceID)
		}
	}
	if len(ids) == 0 {
		return
	}
	sort.Strings(ids)
	if round.asked == nil {
		round.asked, round.marks, round.lookups = map[string]bool{}, map[string]DepartedMark{}, map[string]int{}
	}
	for _, sourceID := range ids {
		round.asked[sourceID] = true
	}
	marks, invalid, err := marker.DepartedMarksOf(ctx, ids)
	if err != nil {
		round.lookups[DepartedMarkReadFailed] += len(ids)
		return
	}
	refused := make(map[string]bool, len(invalid))
	for _, sourceID := range invalid {
		refused[sourceID] = true
	}
	if !round.refreshedRead {
		for _, sourceID := range ids {
			if mark, found := marks[sourceID]; found && !refused[sourceID] && awaitsRound(mark, round.judged(absent[sourceID])) {
				round.refreshedRead = true
				round.refreshedAt, err = marker.StrategyRefreshedAt(ctx)
				round.refreshedFailed = err != nil
				break
			}
		}
	}
	for _, sourceID := range ids {
		mark, found := marks[sourceID]
		if refused[sourceID] {
			round.lookups[DepartedMarkInvalid]++
			continue
		}
		result := departedMarkResult(mark, found, round.judged(absent[sourceID]))
		if result == DepartedMarkUnconfirmed && round.refreshedFailed {
			result = DepartedMarkReadFailed
		}
		round.lookups[result]++
		if found {
			round.marks[sourceID] = mark
		}
	}
}

// noteUnlisted remembers, for each strategy the observation before listed
// and this one does not, the change signal of the observation before: the
// listing it left (ObjectDisposition.ListedUnder). A strategy this one lists
// is forgotten, so a later absence is measured from its own listing. Called
// on a round that read the source; the entries stay until a round succeeds,
// when the Catalog it published carries them on its dispositions.
func (reconciler *SourceReconciler) noteUnlisted(previous *sourceRoundMemory, cycle observedCycle) {
	listed := make(map[string]struct{}, len(cycle.ids))
	for _, id := range cycle.ids {
		listed[id] = struct{}{}
		delete(reconciler.listedUnder, id)
	}
	if previous == nil || !previous.signal.Present || previous.signal.WrittenAt.Unix() <= 0 {
		return
	}
	at := previous.signal.WrittenAt.Unix()
	for _, id := range previous.cycle.ids {
		if _, still := listed[id]; still {
			continue
		}
		if _, known := reconciler.listedUnder[id]; known {
			continue
		}
		if reconciler.listedUnder == nil {
			reconciler.listedUnder = map[string]int64{}
		}
		reconciler.listedUnder[id] = at
	}
}
