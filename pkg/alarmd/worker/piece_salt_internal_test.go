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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func saltSourceOf(group execution.QueryGroupIdentity, index, count int) execution.ShardSource {
	shard := execution.SaltShard(index, count)
	return execution.ShardSource{QueryGroup: group, Shard: &shard}
}

// A piece of a salt split reads its gap marker and no-data memory from the sources holding its rows (016 section 4):
// of the pieces of eight a level names, those a salt of piece 1 of 12 falls in - 1 and 5 - not the others, as a
// series hash piece reads only those sharing its series; a series hash source is read beside any salt piece.
func TestASaltPieceReadsTheSourcesHoldingItsRows(t *testing.T) {
	var eight []execution.ShardSource
	for index := 0; index < 8; index++ {
		eight = append(eight, saltSourceOf(execution.QueryGroupIdentity("salt-8"), index, 8))
	}
	below := []execution.ShardSource{saltSourceOf("salt-12", 1, 12)}
	if got, want := sharesSeriesWithAny(eight, below), []execution.ShardSource{eight[1], eight[5]}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the pieces of eight read for piece 1 of 12: %+v, want 1 and 5", got)
	}
	hash := execution.SeriesHashShard(0, 2)
	hashed := []execution.ShardSource{{QueryGroup: "hash-2", Shard: &hash}}
	if got := sharesSeriesWithAny(hashed, below); !reflect.DeepEqual(got, hashed) {
		t.Fatalf("a series hash source of a salt piece: %+v, want it read", got)
	}
}

// A piece of a salt split reads its split's watermark at the Slot's start as a series hash piece does (016 B9 section
// 6.2, item 4).
func TestASaltPieceReadsItsSplitsWatermark(t *testing.T) {
	plan := noDataWiredPlan(t)
	plan.Shard = execution.SaltShard(5, 12)
	store := &orderedCrossPieces{order: &[]string{}, confirmations: []execution.CrossPieceConfirmationRead{{
		Status: execution.CrossPieceRecordFound, Confirmation: execution.CrossPieceConfirmation{Confirmed: 1_788_000_000}}},
		hashes: map[execution.CrossPieceGroupSet]map[string]execution.EvaluationTime{}}
	stream := noDataWiredStream(t, plan, &horizonNoDataStore{})
	stream.coordinator.ports.CrossPieces = store
	stream.readCrossPieceConfirmations(context.Background())
	if got, read := stream.crossConfirmed[plan.Identity]; !read || !got.tracking.ConfirmedKnown {
		t.Fatalf("a salt piece's watermark: read %t as %+v, want it known", read, got)
	}
}

// A piece of a salt split with no round of its period records it not_kept, as a series hash piece does: piece 0 reads
// every piece's record of a period before it judges a group spanning them.
func TestASaltPieceWithNoRoundRecordsItsPeriodNotKept(t *testing.T) {
	f := newPieceSlotFixture(t)
	salt := f.piece
	salt.Identity.StrategyID, salt.Shard = "salt", execution.SaltShard(5, 12)
	apply := &slotApply{coordinator: f.coordinator,
		header: execution.InternalExecutionHeader{Contract: f.header.Contract, DuePlans: []execution.DuePlan{salt}}}
	want := []crossPieceWrite{{piece: crossPieceOf(salt), period: f.period,
		record: execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompleteNotKept}}}
	if got := apply.crossPieceWrites(&crossPieceRounds{}); !reflect.DeepEqual(got, want) {
		t.Fatalf("writes %+v, want %+v", got, want)
	}
}

// A Plan joined back unsplit from a salt split clears what that split kept of its groups spanning pieces as it
// consumes its sources, as one joined back from a series hash split does (016 B9 section 6.1, item 3, point 4).
func TestAPlanJoinedBackFromASaltSplitClearsIt(t *testing.T) {
	low, high := saltSourceOf("low", 0, 2), saltSourceOf("high", 1, 2)
	joined := noDataWiredPlan(t)
	joined.ShardSources = &execution.ShardSourceLevels{Since: 5, From: 600, Levels: [][]execution.ShardSource{{low, high}}}
	stream := noDataWiredStream(t, joined, &horizonNoDataStore{})
	store := &clearingStore{orderedCrossPieces: &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}}
	stream.coordinator.ports.CrossPieces = store
	apply := &slotApply{coordinator: stream.coordinator}
	if !apply.clearJoinedSplit(context.Background(), joined) {
		t.Fatal("the clear failed")
	}
	want := []clearedSplit{{identity: execution.CrossPieceJudgedIdentity{Plan: joined.Identity, StateGeneration: joined.StateGeneration},
		pieces: []execution.CrossPieceIdentity{{Plan: joined.Identity, StateGeneration: joined.StateGeneration, Shard: *low.Shard},
			{Plan: joined.Identity, StateGeneration: joined.StateGeneration, Shard: *high.Shard}}}}
	if !reflect.DeepEqual(store.cleared, want) {
		t.Fatalf("cleared %+v, want the salt split's two pieces", store.cleared)
	}
}
