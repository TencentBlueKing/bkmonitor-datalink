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

// CrossPieceTracking makes a round a piece's of a Plan split by series hash (016 B9 section 6.2): the groups span its
// pieces, so it judges none - piece 0 does, from every piece's records - and remembers what it saw and lists what it
// did not. Confirmed is piece 0's confirmed watermark J, the last period it judged whole; ConfirmedKnown false is a
// watermark not read, and the round forgets nothing.
type CrossPieceTracking struct {
	Confirmed      int64
	ConfirmedKnown bool
	// RosterPublishedAt is when the host snapshot this piece resolved its target roster on was published, in unix
	// milliseconds, zero for none: what its roster bitmap says it was read against (execution.CrossPieceRoster).
	RosterPublishedAt int64
	// Relist is the piece's state of uncertain provenance (016 B9 section 6.2, item 6): its first round under this
	// holding in this process, its last record not_kept, or its memory inherited from its sources. Its candidate hash
	// and its memory may be apart - a group its memory lists the hash dropped would never be put again, piece 0 would
	// not judge it, and the piece would forget it once J passed - so the round puts again every group its memory
	// lists and does not see, as if newly absent. A partial round puts nothing; the first whole one does.
	Relist bool
	// Inherited is the round's memory taken up from its piece's sources (016 B9 6.1, item 3): every group it sees it
	// says returned, as one it never saw here, so piece 0 reads a group the sources listed and this piece sees as
	// present without reading it by name.
	Inherited bool
}

// crossPieceRosterOf is the round's account against roster, a target one (execution.CrossPieceRoster): one bit a
// group, in key order, set for a group present here.
func crossPieceRosterOf(roster Roster, present map[string]uint8, publishedAt int64) (*execution.CrossPieceRoster, []string) {
	keys := make([]string, 0, len(roster.Groups))
	for key := range roster.Groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	seen := make([]byte, (len(keys)+7)/8)
	for index, key := range keys {
		if _, here := present[key]; here {
			seen[index/8] |= 1 << (index % 8)
		}
	}
	return &execution.CrossPieceRoster{Version: roster.Version, PublishedAtMillis: publishedAt, Seen: seen}, keys
}

// CrossPieceDelta is what a piece's round changes of its two hashes, and what its record of the period says.
//
// Its memory keeps, for each group, FirstAbsent as the round it was first absent here - the mark that it is listed
// among the piece's candidates: a group is in the candidate hash exactly while its FirstAbsent is set and its
// SuppressedAt is not. So the round writes the hash's changes alone, never reading it: Put the groups it lists, each
// with its LastSeen; Drop those it no longer does - seen again, suppressed past the horizon, or forgotten once piece 0
// confirmed the period after they were last seen. Returned is the groups seen here after a round they were listed, or
// never remembered, each with this round's evaluation time and the last round it saw them in before - zero for one
// never remembered: piece 0 reads a period inside that gap as one this piece did not see the group in, whatever it has
// seen since (016 B9 section 6.2). SawAny is the round saw any group, Listed how many its memory lists after it.
type CrossPieceDelta struct {
	Put      map[string]int64
	Drop     []string
	Returned map[string]execution.CrossPieceReturn
	SawAny   bool
	Listed   uint64
	// Roster is the round's bitmap against a target roster (execution.CrossPieceRoster); nil for a history roster.
	Roster *execution.CrossPieceRoster
	// RosterKeys is that roster's groups in key order, the bits' order: what piece 0 reads the pieces' bits by. Not
	// stored.
	RosterKeys []string
}

// crossPieceRound is a round's tracking and what it gathers.
type crossPieceRound struct {
	tracking CrossPieceTracking
	period   int64
	delta    CrossPieceDelta
}

func newCrossPieceRound(tracking CrossPieceTracking, period int64, sawAny bool) *crossPieceRound {
	return &crossPieceRound{tracking: tracking, period: period, delta: CrossPieceDelta{Put: map[string]int64{},
		Returned: map[string]execution.CrossPieceReturn{}, SawAny: sawAny}}
}

// listed says a group's memory lists it among the candidates.
func listed(memory GroupMemory) bool { return memory.FirstAbsent != 0 && memory.SuppressedAt == 0 }

// judgeCrossPiece is one group's round on a piece: no verdict ever, its memory and the hashes' changes alone.
func (judge *absenceJudge) judgeCrossPiece(group *groupRound) {
	cross, now := judge.cross, judge.evaluationTime
	loaded := group.input
	switch {
	case group.whole || group.foreign:
		// The whole item is a record's SawAny, not a group; a host of another business is not this item's.
		group.kept = false
		if group.inMemory && listed(loaded) {
			cross.delta.Drop = append(cross.delta.Drop, group.key)
		}
	case group.present:
		if !group.inMemory || loaded.FirstAbsent != 0 || cross.tracking.Inherited {
			back := execution.CrossPieceReturn{At: execution.EvaluationTime(now)}
			if group.inMemory {
				back.Since = execution.EvaluationTime(loaded.LastSeen)
			}
			cross.delta.Returned[group.key] = back
		}
		if group.inMemory && listed(loaded) {
			cross.delta.Drop = append(cross.delta.Drop, group.key)
		}
		group.kept, group.current = true, GroupMemory{LastSeen: now}
	case !group.inMemory || judge.mode == modePartial:
		// Never seen here and not remembered, or a round that did not read the period whole: nothing moves, so a
		// group absent in it is listed by the next whole round.
	case cross.tracking.ConfirmedKnown && cross.tracking.Confirmed >= loaded.LastSeen+cross.period:
		// Piece 0 has judged a whole period it was absent here in: present elsewhere, another piece remembers it;
		// absent everywhere, piece 0 took it over.
		group.kept = false
		if listed(loaded) {
			cross.delta.Drop = append(cross.delta.Drop, group.key)
		}
	case loaded.FirstAbsent == 0:
		group.current.FirstAbsent = now
		cross.delta.Put[group.key] = loaded.LastSeen
	case loaded.SuppressedAt == 0 && trackingExpired(loaded.FirstAbsent, now, judge.horizonSeconds):
		group.current.SuppressedAt = now
		cross.delta.Drop = append(cross.delta.Drop, group.key)
	case cross.tracking.Relist && loaded.SuppressedAt == 0:
		// Listed here, and of uncertain provenance: the hash may have dropped it. Put again, its FirstAbsent kept so
		// its horizon runs on.
		cross.delta.Put[group.key] = loaded.LastSeen
	}
	if group.kept && listed(group.current) {
		cross.delta.Listed++
	}
}

// finishCrossPiece is the round's delta, its drops in order.
func (cross *crossPieceRound) finish() CrossPieceDelta {
	sort.Strings(cross.delta.Drop)
	return cross.delta
}
