// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"slices"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// pieceSources reads, off the realtime Query Groups of each publication the Leader reads and of the one before it,
// the pieces of a re-split and the Query Groups each was cut from (016 B9 6.1, level 0), for the cost ledger to
// count a piece at their peaks until it has run (scheduler.CostLedger.Cut).
//
// It reads the publications rather than the activation's sources: those are on each Segment's activation records,
// which the Leader's round does not read. The rule is the activation's (execution.PiecesShare); a strategy's count of
// pieces in a publication is how many of its realtime Query Groups carry it, its pieces cut by salt where those name
// a salt table, else by series hash. A Leader that has just taken over has no publication before the one it reads
// first, and names no piece of it: those are counted at the estimate, as any Query Group not run yet; so does a Leader
// in a new term, whatever it read in its last.
type pieceSources struct {
	// term is the Leader term the publications were read in.
	term uint64
	// groups are the realtime Query Groups of the publication read last, none before the first, and layout each
	// strategy's pieces among them.
	groups map[execution.QueryGroupIdentity]struct{}
	layout map[execution.PlanIdentity]pieceLayout
	// cut is the pieces of the publications read that stand in the last, each with the Query Groups it was cut
	// from.
	cut map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity
}

// pieceLayout is a strategy's pieces in a publication: the Query Group of each, by index, and whether they are cut by
// salt.
type pieceLayout struct {
	groups map[int]execution.QueryGroupIdentity
	salt   bool
}

// piece is piece index of the layout as a ShardRef: none for one piece.
func (layout pieceLayout) piece(index int) *execution.ShardRef {
	count := len(layout.groups)
	if count <= 1 {
		return nil
	}
	shard := execution.SeriesHashShard(index, count)
	if layout.salt {
		shard = execution.SaltShard(index, count)
	}
	return &shard
}

// next takes a publication's realtime Query Groups with their Plans, and those of them that are pieces of a salt
// split, read in a round of term, and gives its pieces with their sources: a Query Group new to it whose strategies
// stand in another number of pieces than in the publication read before, or cut another way, cut from the Query
// Groups of that one holding series of it - one where it was split, each where pieces merged into it, every one where
// the split's dimension changed. A piece keeps its sources while it stands; a Query Group new under the same split is
// none.
func (sources *pieceSources) next(term uint64, plans map[execution.QueryGroupIdentity][]execution.PlanKey,
	salt map[execution.QueryGroupIdentity]struct{}) map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity {
	if term != sources.term {
		// The publication read in the term before may be long past: this
		// term's first is read as the first.
		*sources = pieceSources{term: term}
	}
	layout := make(map[execution.PlanIdentity]pieceLayout)
	groups := make(map[execution.QueryGroupIdentity]struct{}, len(plans))
	for group, keys := range plans {
		groups[group] = struct{}{}
		_, salted := salt[group]
		for _, key := range keys {
			pieces, seen := layout[key.PlanIdentity]
			if !seen {
				pieces = pieceLayout{groups: make(map[int]execution.QueryGroupIdentity)}
			}
			pieces.groups[key.ShardIndex] = group
			pieces.salt = pieces.salt || salted
			layout[key.PlanIdentity] = pieces
		}
	}
	cut := make(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity, len(sources.cut))
	for group, keys := range plans {
		if from, kept := sources.cut[group]; kept {
			cut[group] = from
			continue
		}
		if _, stood := sources.groups[group]; stood {
			continue
		}
		var from []execution.QueryGroupIdentity
		for _, key := range keys {
			now, before := layout[key.PlanIdentity], sources.layout[key.PlanIdentity]
			if len(before.groups) == 0 || len(before.groups) == len(now.groups) && before.salt == now.salt {
				continue
			}
			mine := now.piece(key.ShardIndex)
			for index, source := range before.groups {
				if execution.PiecesShare(before.piece(index), mine) && !slices.Contains(from, source) {
					from = append(from, source)
				}
			}
		}
		if len(from) > 0 {
			slices.Sort(from)
			cut[group] = from
		}
	}
	sources.groups, sources.layout, sources.cut = groups, layout, cut
	return cut
}
