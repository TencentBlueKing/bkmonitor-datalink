// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// SeriesPlanReading is what the replica that holds a realtime Query Group reported of it (016 B9 section 11, 3b):
// Observed, the most (series, Plan) records its last periods filed and refused; Bound, the most one Slot of it holds
// within its share. A Bound of zero is a reading too: a share that holds not one.
type SeriesPlanReading struct {
	Observed uint64
	Bound    uint64
}

// How a Leader's read of the realtime groups' readings went, the closed set SeriesPlanReadResults lists (016 B9
// section 11, 3c): ok, read from the replicas the owners name; failed, the store could not be read; owners_unknown, no
// owners of this Leader's term to take them by. Each but ok leaves every group without a reading that round - none is
// split further, none joined back - and says why, apart from a group whose readings are short of a split.
const (
	SeriesPlanReadOK            = "ok"
	SeriesPlanReadFailed        = "failed"
	SeriesPlanReadOwnersUnknown = "owners_unknown"
)

// SeriesPlanReadResults is the closed set of how a read of the realtime groups' readings went.
func SeriesPlanReadResults() []string {
	return []string{SeriesPlanReadOK, SeriesPlanReadFailed, SeriesPlanReadOwnersUnknown}
}

// PieceSplitAdmission is whether a round may split a realtime Query Group into more pieces (016 B9 sections 5, 6.2
// and 11, 3c), on the ready set the realtime input's admission is read on: every ready worker declares the split
// contract (shard-aware.v1) and takes, of a piece's input, its piece's series alone (series-hash-pieces.v1) - a
// worker that does not judges every series in each piece it holds - and, for a group a Plan of which detects no-data,
// judges absence across pieces (cross-piece-no-data.v1). Known is whether the workers were read, Ready how many are;
// the three lists are the ready workers that do not declare each. The zero value splits none.
type PieceSplitAdmission struct {
	Known         bool
	Ready         int
	ShardUnaware  []string
	PieceUnaware  []string
	NoDataUnaware []string
	// InitialBound sizes new series-hash pieces only after a split is admitted.
	// Zero means no common estimate, including older registrations.
	InitialBound uint64
}

// The capabilities a split is held for, as the workers declare them (ownership.CapabilityShardAware,
// ownership.CapabilitySeriesHashPieces and ownership.CapabilityCrossPieceNoData).
const (
	pieceSplitShardWord  = "shard-aware.v1"
	pieceSplitPieceWord  = "series-hash-pieces.v1"
	pieceSplitNoDataWord = "cross-piece-no-data.v1"
)

// ReasonPieceSplitHeld: the readings of a realtime Query Group's pieces call for more of them, and a ready worker
// does not declare what a split needs (PieceSplitAdmission), named in the note's detail. The group keeps the pieces
// it has and is judged as before; what its Slots cannot hold its buckets refuse (016 B9 section 3).
const ReasonPieceSplitHeld = "PIECE_SPLIT_HELD"

// Why a round split a realtime Query Group into more pieces, the closed set RealtimePieceSplitReasons lists:
// observed, its pieces' records past 0.8 of the least of their bounds; n_max_zero, a piece's bound of zero, which
// doubles the pieces (execution.SeriesHashPieces).
const (
	RealtimePieceSplitObserved = "observed"
	RealtimePieceSplitNMaxZero = "n_max_zero"
)

// RealtimePieceSplitReasons is the closed set of why a realtime Query Group is split further.
func RealtimePieceSplitReasons() []string {
	return []string{RealtimePieceSplitObserved, RealtimePieceSplitNMaxZero}
}

// RealtimePieceSplit is one realtime Query Group a round split into more pieces: the identity it has unsplit, the
// pieces it had and has, and why.
type RealtimePieceSplit struct {
	QueryGroup execution.QueryGroupIdentity
	From, To   int
	Reason     string
}

// pieceSplitHeldWorkersListed bounds the workers a held split's detail names; the count carries the rest.
const pieceSplitHeldWorkersListed = 5

// heldSplit is why the admission holds a split: the gate - the capability a worker does not declare, or that the
// workers are not known or none is ready - which the round's key carries, and the detail naming the workers, which
// only the note does. A split waits at a gate until every ready worker declares it, and the workers that do not change
// with every restart of a roll: keyed by them, each change would build the Catalog again for nothing.
type heldSplit struct {
	gate   string
	detail string
}

// held is why the admission holds a split of a group, a Plan of which detects no-data when noData; the zero value
// when it does not.
func (admission PieceSplitAdmission) held(noData bool) heldSplit {
	switch {
	case !admission.Known:
		return heldSplit{gate: "unknown", detail: "the workers' capabilities are not known"}
	case admission.Ready == 0:
		return heldSplit{gate: "none_ready", detail: "no worker is ready"}
	case len(admission.ShardUnaware) > 0:
		return heldSplit{gate: pieceSplitShardWord, detail: workersNotDeclaring(pieceSplitShardWord, admission.ShardUnaware)}
	case len(admission.PieceUnaware) > 0:
		return heldSplit{gate: pieceSplitPieceWord, detail: workersNotDeclaring(pieceSplitPieceWord, admission.PieceUnaware)}
	case noData && len(admission.NoDataUnaware) > 0:
		return heldSplit{gate: pieceSplitNoDataWord, detail: workersNotDeclaring(pieceSplitNoDataWord, admission.NoDataUnaware)}
	}
	return heldSplit{}
}

func workersNotDeclaring(capability string, workers []string) string {
	unaware := append([]string(nil), workers...)
	sort.Strings(unaware)
	listed := unaware
	if len(listed) > pieceSplitHeldWorkersListed {
		listed = listed[:pieceSplitHeldWorkersListed]
	}
	detail := fmt.Sprintf("%d of the ready workers do not declare %s: %s", len(unaware), capability, strings.Join(listed, ","))
	if len(unaware) > len(listed) {
		detail += fmt.Sprintf(" and %d more", len(unaware)-len(listed))
	}
	return detail
}

// realtimePieces is how many pieces a round splits each realtime Query Group into, by the identity the group has
// unsplit: the groups split into more than one, and why a group its readings call to split further keeps the
// pieces it has.
type realtimePieces struct {
	count  map[execution.QueryGroupIdentity]int
	held   map[execution.QueryGroupIdentity]heldSplit
	splits map[execution.QueryGroupIdentity]RealtimePieceSplit
	// salt is the topic's partitions of each group split by salt (016 section 4); saltHeld why a group split into
	// pieces is split by series hash instead (RealtimeSaltHeldReasons).
	salt     map[execution.QueryGroupIdentity]int32
	saltHeld map[execution.QueryGroupIdentity]string
}

// piecesOf decides the round's realtimePieces from the last publication (016 B9 sections 4 and 11, 3c). A group
// keeps the pieces the last publication split it into - a Leader that has just started, its readings not yet in,
// joins none back - and is split into more only when every one of those pieces has a reading: their Observed
// summed, the least of their Bound, by execution.SeriesHashPieces, which never gives fewer. A piece without a reading
// - moved and not yet reported by its new owner, or its owner's reading expired - holds its group at the pieces it
// has until it has one. A split the admission holds keeps the pieces too, and says why.
//
// Whether a Plan of a group detects no-data is read off the last publication: a Plan that starts to in the round
// that splits its group is placed only on workers that judge absence across pieces, and a worker that does not
// skips it (016 B9 section 6.2).
func (input RealtimeInput) piecesOf(lastGood *PublishedSnapshot) (realtimePieces, error) {
	decided := realtimePieces{count: map[execution.QueryGroupIdentity]int{}, held: map[execution.QueryGroupIdentity]heldSplit{},
		splits: map[execution.QueryGroupIdentity]RealtimePieceSplit{}, salt: map[execution.QueryGroupIdentity]int32{},
		saltHeld: map[execution.QueryGroupIdentity]string{}}
	if lastGood == nil {
		return decided, nil
	}
	type split struct {
		count  int
		pieces map[int]execution.QueryGroupIdentity
		noData bool
		// salted says its pieces are split by salt; facts are a piece's, its table's and, split by salt, its topic's
		// partitions.
		salted bool
		facts  execution.QueryPlanFacts
	}
	splits := map[execution.QueryGroupIdentity]*split{}
	for _, group := range lastGood.QueryGroups {
		facts := group.QueryPlan
		if facts.Realtime == nil {
			continue
		}
		count, index, salted := 1, 0, false
		if facts.Shard != nil {
			if facts.Shard.Dimension != execution.SeriesHashDimension && facts.Shard.Dimension != execution.SaltDimension {
				continue
			}
			count, index, salted = facts.Shard.Count, facts.Shard.Index, facts.Shard.Dimension == execution.SaltDimension
		}
		base, err := unsplitQueryGroupIdentity(facts)
		if err != nil {
			return realtimePieces{}, err
		}
		entry := splits[base]
		if entry == nil || count > entry.count {
			// A strategy retained at the pieces it had beside the group's split further: the larger count is the
			// group's.
			entry = &split{count: count, pieces: map[int]execution.QueryGroupIdentity{}, noData: entry != nil && entry.noData,
				salted: salted, facts: facts}
			splits[base] = entry
		}
		if count == entry.count {
			entry.pieces[index] = group.Identity
		}
		for _, plan := range group.Plans {
			entry.noData = entry.noData || plan.Plan.NoData != nil
		}
	}
	for base, entry := range splits {
		count := entry.count
		observed, bound, read := input.readingsOf(entry.pieces, entry.count)
		if read {
			if wanted := execution.SeriesHashPieces(observed, bound, count); wanted > count {
				if held := input.Pieces.held(entry.noData); held.gate != "" {
					decided.held[base] = held
				} else {
					reason := RealtimePieceSplitObserved
					if bound == 0 {
						reason = RealtimePieceSplitNMaxZero
					}
					decided.splits[base] = RealtimePieceSplit{QueryGroup: base, From: count, To: wanted, Reason: reason}
					count = wanted
				}
			}
		}
		if (count > 1 && input.Salt.Known) || entry.salted {
			// A group of more than one piece is split by salt where its table's salt allows, its pieces then the
			// fewest dividing its topic's partitions that are no fewer; back by series hash otherwise, into a power of
			// two no fewer than the pieces it had (016 section 4 items 4 and 8). A deployment that reads no salt asks
			// nothing of it.
			var current int32
			if entry.salted && entry.facts.Realtime != nil {
				current = entry.facts.Realtime.Partitions
			}
			partitions, pieces, why := input.Salt.splitBySalt(entry.facts, input.Now, current, entry.count, count)
			if why != "" {
				decided.saltHeld[base] = why
			}
			switch {
			case partitions > 0:
				decided.salt[base], count = partitions, pieces
			case entry.salted:
				count = powerOfTwoAtLeast(count)
			}
			// The split is what the round publishes: none where the group keeps the pieces it has - split by salt
			// while a soft condition fails - and the pieces its salt or series hash take where those differ from
			// what its readings called for.
			if split, recorded := decided.splits[base]; recorded {
				if count <= entry.count {
					delete(decided.splits, base)
				} else {
					split.To = count
					decided.splits[base] = split
				}
			}
		}
		// A split changes every piece identity. The new pieces start cold even
		// when the current ones are warm. Keep salt placement and zero-bound
		// doubling unchanged, and never split a group just because it is warm.
		if initial := input.Pieces.InitialBound; initial > 0 && initial < bound && decided.salt[base] == 0 {
			if split, ok := decided.splits[base]; ok {
				count = execution.SeriesHashPieces(observed, initial, count)
				split.To = count
				decided.splits[base] = split
			}
		}
		if count > 1 {
			decided.count[base] = count
		}
	}
	return decided, nil
}

// powerOfTwoAtLeast is the least power of two no less than count.
func powerOfTwoAtLeast(count int) int {
	power := 1
	for power < count {
		power *= 2
	}
	return power
}

// readingsOf sums what the count pieces of a group observed and takes the least of their bounds; false when a piece
// has no reading, or the last publication no such piece.
func (input RealtimeInput) readingsOf(pieces map[int]execution.QueryGroupIdentity, count int) (observed, bound uint64, read bool) {
	bound = math.MaxUint64
	for index := 0; index < count; index++ {
		identity, published := pieces[index]
		reading, reported := input.SeriesPlans[identity]
		if !published || !reported {
			return 0, 0, false
		}
		observed += reading.Observed
		bound = min(bound, reading.Bound)
	}
	return observed, bound, true
}

// unsplitQueryGroupIdentity is the identity a group of facts has unsplit: the one its pieces are split from, whether
// by series hash or by salt - a piece split by salt names its topic's partitions, which the group unsplit does not.
func unsplitQueryGroupIdentity(facts execution.QueryPlanFacts) (execution.QueryGroupIdentity, error) {
	facts.Shard = nil
	if facts.Realtime != nil && facts.Realtime.Partitions != 0 {
		realtime := *facts.Realtime
		realtime.Partitions = 0
		facts.Realtime = &realtime
	}
	return deriveQueryGroupIdentity(facts)
}

// of is the identity a group of unsplit facts has, how many pieces it is split into this round, the topic's
// partitions where it is split by salt - zero by series hash - and why a further split is held.
func (pieces realtimePieces) of(facts execution.QueryPlanFacts) (execution.QueryGroupIdentity, int, int32, string, error) {
	base, err := unsplitQueryGroupIdentity(facts)
	if err != nil {
		return "", 0, 0, "", err
	}
	return base, max(pieces.count[base], 1), pieces.salt[base], pieces.held[base].detail, nil
}

// splitsOf are the round's splits of the groups bases names - those the Catalog holds - in order of identity.
func (pieces realtimePieces) splitsOf(bases map[execution.QueryGroupIdentity]bool) []RealtimePieceSplit {
	var splits []RealtimePieceSplit
	for base, split := range pieces.splits {
		if bases[base] {
			splits = append(splits, split)
		}
	}
	sort.Slice(splits, func(left, right int) bool { return splits[left].QueryGroup < splits[right].QueryGroup })
	return splits
}

// key is the decision as the round key carries it: the counts and the gates the holds wait at, in order - not the
// workers a hold's note names (heldSplit) - and, for a group split by salt alone, its topic's partitions: what decides
// the pieces, not why a group is or is not split by salt, which moves without moving them.
func (pieces realtimePieces) key() string {
	bases := make([]string, 0, len(pieces.count)+len(pieces.held))
	for base := range pieces.count {
		bases = append(bases, string(base))
	}
	for base := range pieces.held {
		if _, counted := pieces.count[base]; !counted {
			bases = append(bases, string(base))
		}
	}
	sort.Strings(bases)
	var key strings.Builder
	for _, base := range bases {
		identity := execution.QueryGroupIdentity(base)
		key.WriteString(base + "=" + strconv.Itoa(max(pieces.count[identity], 1)) + "/" + pieces.held[identity].gate)
		if partitions := pieces.salt[identity]; partitions > 0 {
			key.WriteString("/salt" + strconv.Itoa(int(partitions)))
		}
		key.WriteString(";")
	}
	return key.String()
}

// realtimePiecesOf is the count pieces of a realtime Plan read in process, each with its group's facts: the facts
// and the Plan carrying the piece's ShardRef - by series hash (execution.SeriesHashShard), or by salt
// (execution.SaltShard) where partitions, the topic's, are given, the facts then naming them - the facts' revision
// derived again. One piece is the Plan as it is.
func realtimePiecesOf(facts execution.QueryPlanFacts, plan FrozenPlan, count int, partitions int32) ([]execution.QueryPlanFacts, []FrozenPlan, error) {
	if count <= 1 {
		return []execution.QueryPlanFacts{facts}, []FrozenPlan{plan}, nil
	}
	pieceFacts := make([]execution.QueryPlanFacts, 0, count)
	piecePlans := make([]FrozenPlan, 0, count)
	for index := 0; index < count; index++ {
		shard := execution.SeriesHashShard(index, count)
		piece := facts
		if partitions > 0 && facts.Realtime != nil {
			shard = execution.SaltShard(index, count)
			realtime := *facts.Realtime
			realtime.Partitions = partitions
			piece.Realtime = &realtime
		}
		piece.QueryRevision, piece.Shard = "", &shard
		built, err := execution.BuildQueryPlanFacts(piece)
		if err != nil {
			return nil, nil, err
		}
		planShard := shard
		piecePlan := plan
		piecePlan.Shard = &planShard
		pieceFacts, piecePlans = append(pieceFacts, built), append(piecePlans, piecePlan)
	}
	return pieceFacts, piecePlans, nil
}

// pieceSplitHeldNote is the note each Plan of a group whose further split is held carries.
func pieceSplitHeldNote(sourceID, detail string) ObjectDisposition {
	return ObjectDisposition{SourceID: sourceID, Scope: "PLAN", Disposition: DispositionConfigNoted, Reason: ReasonPieceSplitHeld,
		FieldPath: "items[0].query_configs[*].agg_method", Detail: dispositionDetail(detail)}
}
