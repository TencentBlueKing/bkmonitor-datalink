// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package nodata

import (
	"sort"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Why piece 0 judged no group spanning pieces off a period, the closed set CrossPieceStuckReasons lists: a piece wrote
// no record of it (record_missing), one this build cannot read (record_unreadable), or one saying it did not read the
// period whole (piece_incomplete); or what piece 0 reads to judge it - the records, the pieces' hashes, its taken-over
// groups, a piece's memory by name - did not read (read_failed), or a piece's hash of groups is of a shape this build does
// not know (groups_unreadable): refused by name, not read some other way. Of a target roster: a piece's account of it is not
// there to read (roster_missing) - written before its record and kept as long, so expiring just before it - or not one
// this build reads (roster_unreadable); either is not a piece that saw none; the pieces resolved it apart, on snapshots published at different times - a
// passing skew, as each worker refreshes its hosts on its own clock - or piece 0's roster has moved since the period
// (roster_snapshot_skew); or they resolved it apart on one snapshot, which is a defect (roster_digest_mismatch).
const (
	CrossPieceStuckRecordMissing        = "record_missing"
	CrossPieceStuckRecordUnreadable     = "record_unreadable"
	CrossPieceStuckPieceIncomplete      = "piece_incomplete"
	CrossPieceStuckReadFailed           = "read_failed"
	CrossPieceStuckGroupsUnreadable     = "groups_unreadable"
	CrossPieceStuckRosterMissing        = "roster_missing"
	CrossPieceStuckRosterUnreadable     = "roster_unreadable"
	CrossPieceStuckRosterSnapshotSkew   = "roster_snapshot_skew"
	CrossPieceStuckRosterDigestMismatch = "roster_digest_mismatch"
)

// How piece 0's round of its split went besides stuck (CrossPieceStuckReasons): it judged the period, or the period
// was before the split's cutover - no piece of it recorded it - and it judged nothing, nothing stuck.
const (
	CrossPieceJudged        = "judged"
	CrossPieceBeforeCutover = "before_cutover"
)

// CrossPieceJudgeResults is how piece 0's round of its split went: judged, before_cutover, or why it stuck.
func CrossPieceJudgeResults() []string {
	return append([]string{CrossPieceJudged, CrossPieceBeforeCutover}, CrossPieceStuckReasons()...)
}

// What a piece read of its split's confirmed watermark at its Slot's start (016 B9 section 6.2, item 4): the
// watermark and the returned groups it passed; the watermark, its returned hash not read; or no watermark known.
const (
	CrossPieceConfirmationKnown          = "known"
	CrossPieceConfirmationReturnedUnread = "returned_unread"
	CrossPieceConfirmationMissing        = "missing"
	CrossPieceConfirmationUnreadable     = "unreadable"
	CrossPieceConfirmationReadFailed     = "read_failed"
)

// CrossPieceConfirmationResults is the closed set above.
func CrossPieceConfirmationResults() []string {
	return []string{CrossPieceConfirmationKnown, CrossPieceConfirmationReturnedUnread, CrossPieceConfirmationMissing,
		CrossPieceConfirmationUnreadable, CrossPieceConfirmationReadFailed}
}

// CrossPieceStuckReasons is the closed set of why piece 0's watermark stood still at a period.
func CrossPieceStuckReasons() []string {
	return []string{CrossPieceStuckRecordMissing, CrossPieceStuckRecordUnreadable, CrossPieceStuckPieceIncomplete,
		CrossPieceStuckReadFailed, CrossPieceStuckGroupsUnreadable, CrossPieceStuckRosterMissing, CrossPieceStuckRosterUnreadable,
		CrossPieceStuckRosterSnapshotSkew, CrossPieceStuckRosterDigestMismatch}
}

// CrossPieceRosterInput is what piece 0 reads of a target roster to judge a period: every piece's account of it, by
// piece index, and its own roster now - its version and its groups in key order, the bits' order.
type CrossPieceRosterInput struct {
	Accounts []execution.CrossPieceRosterRead
	Version  string
	Keys     []string
}

// CrossPieceUnseen is the target groups no piece saw in the period - each piece's bits ored, the groups whose bit is
// clear - or why it cannot be read: a piece's account missing (roster_missing), or unreadable (roster_unreadable) -
// bits not the roster's length included; the pieces' versions, or
// piece 0's now, apart (roster_snapshot_skew where their snapshots' times differ, roster_digest_mismatch where they
// are one snapshot). stuck names the piece.
func CrossPieceUnseen(input CrossPieceRosterInput) (unseen []string, stuck string, at int) {
	for index, read := range input.Accounts {
		switch read.Status {
		case execution.CrossPieceRecordFound:
		case execution.CrossPieceRecordMissing:
			return nil, CrossPieceStuckRosterMissing, index
		default:
			return nil, CrossPieceStuckRosterUnreadable, index
		}
	}
	for index, read := range input.Accounts {
		if read.Roster.Version == input.Version {
			continue
		}
		for _, other := range input.Accounts {
			if other.Roster.PublishedAtMillis != read.Roster.PublishedAtMillis {
				return nil, CrossPieceStuckRosterSnapshotSkew, index
			}
		}
		for _, other := range input.Accounts {
			if other.Roster.Version != read.Roster.Version {
				return nil, CrossPieceStuckRosterDigestMismatch, index
			}
		}
		// Every piece one version on one snapshot, and piece 0's roster moved since: it reads them by keys they were
		// not written in.
		return nil, CrossPieceStuckRosterSnapshotSkew, index
	}
	seen := make([]byte, (len(input.Keys)+7)/8)
	for index, read := range input.Accounts {
		// The roster's version and not its length: a shape no account has. Read as zeros, the targets past it would be
		// absent everywhere.
		if len(read.Roster.Seen) != len(seen) {
			return nil, CrossPieceStuckRosterUnreadable, index
		}
	}
	for _, read := range input.Accounts {
		for index := range seen {
			seen[index] |= read.Roster.Seen[index]
		}
	}
	for index, key := range input.Keys {
		if seen[index/8]&(1<<(index%8)) == 0 {
			unseen = append(unseen, key)
		}
	}
	return unseen, "", 0
}

// crossPieceAbsentSince is when a group piece 0 takes over has been absent since (016 B9 section 6.1, item 3, point
// 6): the latest absence start any piece's memory holds for it within (0, period], or the period where none does. A
// start past the period is a piece's that saw the group at or after it - piece 0 does not take such a group over - or
// one that never saw it since it took its memory up and marked it absent from its first whole round: neither is where
// the absence began. The latest, not the earliest: a piece may keep an old start no watermark has made it forget, of
// an absence that ended before the one that began later.
func crossPieceAbsentSince(starts []int64, period int64) int64 {
	since := int64(0)
	for _, start := range starts {
		if start > 0 && start <= period {
			since = max(since, start)
		}
	}
	if since == 0 {
		return period
	}
	return since
}

// CrossPieceJudgeInput is what piece 0 read to judge one period of a split Plan's groups spanning pieces (016 B9
// section 6.2, item 3). Judged is the period judged, the evaluation time of the round one lag behind piece 0's Slot;
// every period here is an evaluation time.
type CrossPieceJudgeInput struct {
	Judged         int64
	PeriodSeconds  int64
	HorizonSeconds int64
	// MaxGroups bounds the groups piece 0 holds taken over, as a piece's memory is bounded; zero bounds nothing.
	MaxGroups int
	// Records is every piece's record of the period, by piece index.
	Records []execution.CrossPieceRecordRead
	// Candidates is the groups some piece did not see in the period, each with the latest round before it a piece last
	// saw it in (CrossPieceNames).
	Candidates map[string]int64
	// SeenByName is, for each candidate and each taken-over group read again, the period where a piece saw it in it,
	// else the latest round before it a piece did (CrossPieceEvidenceOf): never a sighting after the period. A group no
	// memory holds is absent from it.
	SeenByName map[string]int64
	// AbsentByName is, for each candidate read by name, the FirstAbsent of each piece's memory that holds it absent,
	// one a piece: where the absence a group is taken over with began (016 B9 section 6.1, item 3, point 6).
	AbsentByName map[string][]int64
	// TakenOver is piece 0's record of the groups it judged absent everywhere and took over.
	TakenOver map[string]execution.CrossPieceJudgedGroup
	// Returned is each group a piece saw again, with the latest round at or before the period it was.
	Returned map[string]int64
	// Rechecked says SeenByName holds every taken-over group too: the read piece 0 makes once after it took the split
	// over or restarted, before its watermark first moves, so a group that came back meanwhile is caught.
	Rechecked bool
	// Targeted says the Plan's roster is a target: its groups are the targets, among the candidates where no piece saw
	// them (CrossPieceUnseen), and the whole item is no group of it.
	Targeted bool
	// ManualCloses are the absences a user closed by hand (decision-024), as piece 0 read them with its own memory: kept
	// by strategy, the same for every piece.
	ManualCloses *ManualCloses
}

// CrossPieceJudgement is what piece 0 decided of the period. Complete false is a period it judged nothing of, Stuck and
// StuckPiece why and at which piece; the watermark stays where it was. Complete, Series is what it says - an absent
// point for each taken-over group still absent and tracked, a closing NORMAL for each that came back - Put and Drop
// its changes to the taken-over groups, and the watermark moves to the period. Refused counts the groups it did not
// take over for the bound.
type CrossPieceJudgement struct {
	Complete   bool
	Stuck      string
	StuckPiece int
	Series     []SyntheticSeries
	Put        map[string]execution.CrossPieceJudgedGroup
	Drop       []string
	Refused    int
	// ManualClosed counts the absences it stopped because a user closed them.
	ManualClosed uint64
}

// JudgeCrossPieces judges one period of a split Plan's groups spanning pieces, on piece 0 (016 B9 section 6.2, item 3).
//
// It judges nothing of a period any piece did not record whole. Of a whole one: a candidate some piece saw in the
// period or after it, or saw again since it was listed, is present; one no piece saw since before it is absent
// everywhere, and taken over with the latest LastSeen anyone had for it and the FirstAbsent its absence began at - the
// pieces' own starts, or the period - unless that is past the tracking horizon already, where it is forgotten unsaid.
// A taken-over group one piece saw again by the period comes back, closed with a NORMAL and dropped; one that ran
// past the tracking horizon is forgotten unsaid, as a history roster forgets; one a user closed by hand is held
// suppressed, said nothing, as an unsplit Plan's memory is (decision-024); any other is said absent again. The
// whole item is absent when every piece recorded the period and none saw anything, and back when one did.
func JudgeCrossPieces(input CrossPieceJudgeInput) (CrossPieceJudgement, error) {
	for index, read := range input.Records {
		switch {
		case read.Status == execution.CrossPieceRecordMissing:
			return CrossPieceJudgement{Stuck: CrossPieceStuckRecordMissing, StuckPiece: index}, nil
		case read.Status != execution.CrossPieceRecordFound:
			return CrossPieceJudgement{Stuck: CrossPieceStuckRecordUnreadable, StuckPiece: index}, nil
		case !read.Record.Complete():
			return CrossPieceJudgement{Stuck: CrossPieceStuckPieceIncomplete, StuckPiece: index}, nil
		}
	}
	period := input.Judged
	sawAny := false
	for _, read := range input.Records {
		sawAny = sawAny || read.Record.SawAny
	}
	whole := WholeItemGroup().Key()
	result := CrossPieceJudgement{Complete: true, Put: map[string]execution.CrossPieceJudgedGroup{}}
	verdicts := make([]GroupJudgement, 0, len(input.TakenOver))
	for key, held := range input.TakenOver {
		if held.SuppressedAt == 0 {
			// A user closed it by hand: stopped, as an unsplit Plan's memory stops it (decision-024).
			if closed, stops := manualCloseOf(input.ManualCloses, key, GroupMemory{FirstAbsent: held.FirstAbsent,
				LastSeen: held.LastSeen}, period); stops {
				held.SuppressedAt = closed.SuppressedAt
				result.Put[key] = held
				result.ManualClosed++
				continue
			}
		}
		back := false
		switch {
		case key == whole && !input.Targeted:
			back = sawAny
		default:
			if at, returned := input.Returned[key]; returned && at > held.LastSeen && at <= period {
				back = true
			}
			if seen, read := input.SeenByName[key]; input.Rechecked && read && seen > held.LastSeen && seen <= period {
				back = true
			}
		}
		switch {
		case back:
			result.Drop = append(result.Drop, key)
			if held.SuppressedAt == 0 {
				verdicts = append(verdicts, GroupJudgement{Key: key, Verdict: VerdictNormal, Closing: true})
			}
		case held.SuppressedAt != 0:
		case trackingExpired(held.FirstAbsent, period, input.HorizonSeconds):
			result.Drop = append(result.Drop, key)
		default:
			verdicts = append(verdicts, GroupJudgement{Key: key, Verdict: VerdictAnomaly,
				Memory: GroupMemory{FirstAbsent: held.FirstAbsent, LastSeen: held.LastSeen}})
		}
	}
	absent := make([]string, 0, len(input.Candidates))
	since := make(map[string]int64, len(input.Candidates))
	for key, listed := range input.Candidates {
		if _, held := input.TakenOver[key]; held || key == whole {
			continue
		}
		if seen := input.SeenByName[key]; max(seen, listed) >= period {
			continue
		}
		firstAbsent := crossPieceAbsentSince(input.AbsentByName[key], period)
		if trackingExpired(firstAbsent, period, input.HorizonSeconds) {
			// Absent past the horizon already: the unsplit Plan's memory had forgotten it.
			continue
		}
		since[key] = firstAbsent
		absent = append(absent, key)
	}
	if _, held := input.TakenOver[whole]; !held && !sawAny && !input.Targeted {
		since[whole] = period
		absent = append(absent, whole)
	}
	sort.Strings(absent)
	room := len(absent)
	if input.MaxGroups > 0 {
		room = max(0, min(room, input.MaxGroups-(len(input.TakenOver)-len(result.Drop))))
	}
	result.Refused = len(absent) - room
	for _, key := range absent[:room] {
		judged := execution.CrossPieceJudgedGroup{FirstAbsent: since[key]}
		if key != whole {
			judged.LastSeen = max(input.Candidates[key], input.SeenByName[key])
		}
		if closed, stops := manualCloseOf(input.ManualCloses, key, GroupMemory{FirstAbsent: judged.FirstAbsent,
			LastSeen: judged.LastSeen}, period); stops {
			// Taken over already closed: held suppressed from the start, said nothing.
			judged.SuppressedAt = closed.SuppressedAt
			result.Put[key] = judged
			result.ManualClosed++
			continue
		}
		result.Put[key] = judged
		verdicts = append(verdicts, GroupJudgement{Key: key, Verdict: VerdictAnomaly,
			Memory: GroupMemory{FirstAbsent: judged.FirstAbsent, LastSeen: judged.LastSeen}})
	}
	sort.Strings(result.Drop)
	sort.Slice(verdicts, func(left, right int) bool { return verdicts[left].Key < verdicts[right].Key })
	series, err := syntheticSeriesOf(period, input.PeriodSeconds, verdicts, nil)
	if err != nil {
		return CrossPieceJudgement{}, err
	}
	result.Series = series
	return result, nil
}
