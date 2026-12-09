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
// which the Leader's round does not read. The rule is the activation's (execution.SeriesHashPiecesShare); a
// strategy's count of pieces in a publication is how many of its realtime Query Groups carry it. A Leader that has
// just taken over has no publication before the one it reads first, and names no piece of it: those are counted at
// the estimate, as any Query Group not run yet; so does a Leader in a new term, whatever it read in its last.
type pieceSources struct {
	// term is the Leader term the publications were read in.
	term uint64
	// groups are the realtime Query Groups of the publication read last, none before the first, and layout each
	// strategy's pieces among them, by index.
	groups map[execution.QueryGroupIdentity]struct{}
	layout map[execution.PlanIdentity]map[int]execution.QueryGroupIdentity
	// cut is the pieces of the publications read that stand in the last, each with the Query Groups it was cut
	// from.
	cut map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity
}

// next takes a publication's realtime Query Groups with their Plans, read in a round of term, and gives its pieces
// with their sources: a Query Group new to it whose strategies stand in another number of pieces than in the
// publication read before, cut from the Query Groups of that one holding series of it - one where it was split, each
// where pieces merged into it. A piece keeps its sources while it stands; a Query Group new under the same number of
// pieces is none.
func (sources *pieceSources) next(term uint64, plans map[execution.QueryGroupIdentity][]execution.PlanKey) map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity {
	if term != sources.term {
		// The publication read in the term before may be long past: this
		// term's first is read as the first.
		*sources = pieceSources{term: term}
	}
	layout := make(map[execution.PlanIdentity]map[int]execution.QueryGroupIdentity)
	groups := make(map[execution.QueryGroupIdentity]struct{}, len(plans))
	for group, keys := range plans {
		groups[group] = struct{}{}
		for _, key := range keys {
			if layout[key.PlanIdentity] == nil {
				layout[key.PlanIdentity] = make(map[int]execution.QueryGroupIdentity)
			}
			layout[key.PlanIdentity][key.ShardIndex] = group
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
			count, before := len(layout[key.PlanIdentity]), sources.layout[key.PlanIdentity]
			if len(before) == 0 || len(before) == count {
				continue
			}
			for index, source := range before {
				if execution.SeriesHashPiecesShare(key.ShardIndex, count, index, len(before)) && !slices.Contains(from, source) {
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
