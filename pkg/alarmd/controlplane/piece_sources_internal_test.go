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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// sourcedPieceRecord is the record of strategy 1001's piece index of count, none
// for count 1, under generation at epoch, with sources.
func sourcedPieceRecord(index, count int, generation execution.StateGeneration, epoch execution.StateApplyEpoch,
	sources *execution.ShardSourceLevels) PlanActivationRecord {
	var fact execution.PlanActivationFact
	fact.Plan = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "1001"}
	if count > 1 {
		shard := execution.SeriesHashShard(index, count)
		fact.Shard = &shard
		selected := shard
		fact.Selected.Shard = &selected
	}
	fact.Selected.Identity, fact.Selected.StateGeneration, fact.Selected.StateApplyEpoch = fact.Plan, generation, epoch
	fact.Selected.ShardSources = sources
	return PlanActivationRecord{Fact: fact}
}

func sourcedPiece(group execution.QueryGroupIdentity, index, count int) execution.ShardSource {
	if count <= 1 {
		return execution.ShardSource{QueryGroup: group}
	}
	shard := execution.SeriesHashShard(index, count)
	return execution.ShardSource{QueryGroup: group, Shard: &shard}
}

// sourcedGroupsOf names each record's Query Group as qg-<count>-<index>.
func sourcedGroupsOf(records ...PlanActivationRecord) map[execution.PlanKey]execution.QueryGroupIdentity {
	groups := map[execution.PlanKey]execution.QueryGroupIdentity{}
	for _, record := range records {
		count, index := 1, 0
		if record.Fact.Shard != nil {
			count, index = record.Fact.Shard.Count, record.Fact.Shard.Index
		}
		groups[record.Fact.Key()] = sourcedPieceGroup(index, count)
	}
	return groups
}

func sourcedPieceGroup(index, count int) execution.QueryGroupIdentity {
	return execution.QueryGroupIdentity(fmt.Sprintf("qg-%d-%d", count, index))
}

func sourcedEqual(t *testing.T, got *execution.ShardSourceLevels, want *execution.ShardSourceLevels) {
	t.Helper()
	plan := func(sources *execution.ShardSourceLevels) execution.ActivatedPlan {
		return execution.ActivatedPlan{ShardSources: sources}
	}
	if !plan(got).Equal(plan(want)) {
		t.Fatalf("sources %+v, want %+v", got, want)
	}
}

// A piece's sources are the pieces of the activation before, under the same
// generation, that share series with it: one piece split from a count no
// larger - its index modulo that count, the unsplit Plan counting as one -
// and every piece of a larger count joined into it.
func TestAPiecesSourcesAreThePiecesBeforeThatShareItsSeries(t *testing.T) {
	unsplit := sourcedPieceRecord(0, 1, "g1", 1, nil)
	two := []PlanActivationRecord{sourcedPieceRecord(0, 2, "g1", 2, nil), sourcedPieceRecord(1, 2, "g1", 2, nil)}
	for name, tc := range map[string]struct {
		record   PlanActivationRecord
		previous []PlanActivationRecord
		want     *execution.ShardSourceLevels
	}{
		"split from the unsplit": {record: sourcedPieceRecord(1, 2, "g1", 2, nil), previous: []PlanActivationRecord{unsplit},
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(0, 1), 0, 1)}}, Since: 2, From: 300}},
		"split from two into four": {record: sourcedPieceRecord(3, 4, "g1", 3, nil), previous: two,
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)}}, Since: 3, From: 300}},
		"its key kept, its count moved": {record: sourcedPieceRecord(0, 4, "g1", 3, nil), previous: two,
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(0, 2), 0, 2)}}, Since: 3, From: 300}},
		"joined back into one": {record: sourcedPieceRecord(0, 1, "g1", 3, nil), previous: two,
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(0, 2), 0, 2), sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)}}, Since: 3, From: 300}},
		"its generation moved": {record: sourcedPieceRecord(1, 2, "g2", 2, nil), previous: []PlanActivationRecord{unsplit}},
		"new":                  {record: sourcedPieceRecord(1, 2, "g1", 2, nil)},
	} {
		t.Run(name, func(t *testing.T) {
			sourcedEqual(t, pieceSourcesOf(tc.record, tc.previous, sourcedGroupsOf(tc.previous...), 300), tc.want)
		})
	}
}

// A piece split again before it ran a Slot reaches through the sources its
// own source named, a level up; a piece that did not change carries the
// sources it had, since when it had them, and its record does not change for
// them; one whose generation then moved carries none.
func TestAPiecesSourcesReachUpAndAreCarriedWhileItStays(t *testing.T) {
	first := &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(0, 1), 0, 1)}}, Since: 2, From: 180}
	two := []PlanActivationRecord{sourcedPieceRecord(0, 2, "g1", 2, first), sourcedPieceRecord(1, 2, "g1", 2, first)}
	again := pieceSourcesOf(sourcedPieceRecord(3, 4, "g1", 3, nil), two, sourcedGroupsOf(two...), 300)
	sourcedEqual(t, again, &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{
		{sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)}, {sourcedPiece(sourcedPieceGroup(0, 1), 0, 1)}}, Since: 3, From: 300})
	stayed := pieceSourcesOf(sourcedPieceRecord(1, 2, "g1", 4, nil), two, sourcedGroupsOf(two...), 300)
	sourcedEqual(t, stayed, first)
	if moved := pieceSourcesOf(sourcedPieceRecord(1, 2, "g2", 4, nil), two, sourcedGroupsOf(two...), 300); moved != nil {
		t.Fatalf("a piece whose generation moved carries sources %+v, want none", moved)
	}
	// A level up keeps to the pieces sharing its series: piece 1 of 2, joined
	// from pieces 1 and 3 of 4, split again - piece 3 of 4 reaches piece 3 of
	// 4 through it, not piece 1.
	rejoined := &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{
		{sourcedPiece(sourcedPieceGroup(1, 4), 1, 4), sourcedPiece(sourcedPieceGroup(3, 4), 3, 4)}}, Since: 2, From: 180}
	half := []PlanActivationRecord{sourcedPieceRecord(1, 2, "g1", 2, rejoined)}
	resplit := pieceSourcesOf(sourcedPieceRecord(3, 4, "g1", 3, nil), half, sourcedGroupsOf(half...), 300)
	sourcedEqual(t, resplit, &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{
		{sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)}, {sourcedPiece(sourcedPieceGroup(3, 4), 3, 4)}}, Since: 3, From: 300})
	// Joined back into one before either piece ran: both name the unsplit
	// Plan they came from, a level up, which is one source.
	joined := pieceSourcesOf(sourcedPieceRecord(0, 1, "g1", 3, nil), two, sourcedGroupsOf(two...), 300)
	sourcedEqual(t, joined, &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{
		{sourcedPiece(sourcedPieceGroup(0, 2), 0, 2), sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)},
		{sourcedPiece(sourcedPieceGroup(0, 1), 0, 1)}}, Since: 3, From: 300})
}

// saltPieceRecord is sourcedPieceRecord's record with piece index of count of a salt split.
func saltPieceRecord(index, count int, generation execution.StateGeneration, epoch execution.StateApplyEpoch) PlanActivationRecord {
	record := sourcedPieceRecord(0, 1, generation, epoch, nil)
	shard := execution.SaltShard(index, count)
	record.Fact.Shard = &shard
	selected := shard
	record.Fact.Selected.Shard = &selected
	return record
}

// saltGroupsOf names each record's Query Group as salt-qg-<count>-<index>, its piece's.
func saltGroupsOf(records ...PlanActivationRecord) map[execution.PlanKey]execution.QueryGroupIdentity {
	groups := map[execution.PlanKey]execution.QueryGroupIdentity{}
	for _, record := range records {
		groups[record.Fact.Key()] = saltPieceGroup(record.Fact.Shard.Index, record.Fact.Shard.Count)
	}
	return groups
}

func saltPieceGroup(index, count int) execution.QueryGroupIdentity {
	return execution.QueryGroupIdentity(fmt.Sprintf("salt-qg-%d-%d", count, index))
}

func saltSource(index, count int) execution.ShardSource {
	shard := execution.SaltShard(index, count)
	return execution.ShardSource{QueryGroup: saltPieceGroup(index, count), Shard: &shard}
}

// A piece of a salt split takes its sources as a series hash piece does, by which pieces before hold its series
// (016 section 4): every piece of a series hash split it was cut from, a series' salt and its digest unrelated; the
// pieces of a salt split of another count whose salts it holds - 1 of 12 holds 1, 13, 25 and so on, which fall in 1
// and 5 of 8; and a series hash piece cut back from a salt split takes every salt piece.
func TestASaltPiecesSourcesAreThePiecesBeforeThatHoldItsRows(t *testing.T) {
	hashTwo := []PlanActivationRecord{sourcedPieceRecord(0, 2, "g1", 2, nil), sourcedPieceRecord(1, 2, "g1", 2, nil)}
	var saltEight, saltThree []PlanActivationRecord
	for index := 0; index < 8; index++ {
		saltEight = append(saltEight, saltPieceRecord(index, 8, "g1", 2))
	}
	for index := 0; index < 3; index++ {
		saltThree = append(saltThree, saltPieceRecord(index, 3, "g1", 2))
	}
	for name, tc := range map[string]struct {
		record   PlanActivationRecord
		previous []PlanActivationRecord
		groups   map[execution.PlanKey]execution.QueryGroupIdentity
		want     *execution.ShardSourceLevels
	}{
		"salt from series hash": {record: saltPieceRecord(4, 12, "g1", 3), previous: hashTwo, groups: sourcedGroupsOf(hashTwo...),
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{sourcedPiece(sourcedPieceGroup(0, 2), 0, 2),
				sourcedPiece(sourcedPieceGroup(1, 2), 1, 2)}}, Since: 3, From: 300}},
		"salt from eight salt pieces into twelve": {record: saltPieceRecord(1, 12, "g1", 3), previous: saltEight, groups: saltGroupsOf(saltEight...),
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{saltSource(1, 8), saltSource(5, 8)}}, Since: 3, From: 300}},
		"series hash back from salt": {record: sourcedPieceRecord(1, 2, "g1", 3, nil), previous: saltThree, groups: saltGroupsOf(saltThree...),
			want: &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{saltSource(0, 3), saltSource(1, 3), saltSource(2, 3)}},
				Since: 3, From: 300}},
		"salt with its generation moved": {record: saltPieceRecord(4, 12, "g2", 3), previous: hashTwo, groups: sourcedGroupsOf(hashTwo...)},
	} {
		t.Run(name, func(t *testing.T) {
			sourcedEqual(t, pieceSourcesOf(tc.record, tc.previous, tc.groups, 300), tc.want)
		})
	}
}
