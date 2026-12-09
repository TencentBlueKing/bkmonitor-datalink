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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// What a Slot says of its Plans' sources as it completes: every Plan its frozen activation names sources for, and of
// its due Plans those that took up what their sources gave them - a Plan whose sources gave it nothing to carry, or
// whose own marker was newer, at once; a Plan that took up a hole only once this round wrote its own marker, the hole
// under its own name. A Plan the round changed or withheld consumed nothing, nor did one not taken up; a Slot whose
// frozen Plans named no sourced set says nothing.
func TestASlotSaysWhichOfItsPlansConsumedTheirSources(t *testing.T) {
	plan := func(strategy string) execution.PlanIdentity {
		return execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategy}
	}
	piece := execution.SeriesHashShard(1, 4)
	sources := &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before"}}}, Since: 5, From: 600}
	due := func(strategy string) execution.DuePlan {
		return execution.DuePlan{Identity: plan(strategy), Shard: piece, StateGeneration: "generation", ShardSources: sources}
	}
	held := &execution.PieceSourcesTaken{From: 600, Held: true}
	clean := &execution.PieceSourcesTaken{From: 600}
	duePlans := []execution.DuePlan{due("1"), due("2"), due("3"), due("4"), due("5"), due("6")}
	taken := map[string]*execution.PieceSourcesTaken{"1": held, "2": clean, "3": held, "4": clean, "5": clean, "6": nil}
	var gaps execution.GapLoadResult
	var sourced []execution.PlanSourcesFrom
	for _, due := range duePlans {
		gaps.Items = append(gaps.Items, execution.GapGuardSnapshot{Identity: due.GapIdentity(), Status: execution.GapMissing,
			PieceSources: taken[due.Identity.StrategyID]})
		sourced = append(sourced, execution.PlanSourcesFrom{Plan: due.Key(), From: 600})
	}
	notDue := execution.PlanSourcesFrom{Plan: execution.PlanKeyOf(plan("9"), piece), From: 300}
	sourced = append(sourced, notDue)
	apply := &slotApply{
		header:         execution.InternalExecutionHeader{DuePlans: duePlans, Sourced: &execution.PlansSourced{Plans: sourced}},
		loadedGaps:     gaps,
		changedPlans:   map[execution.PlanKey]struct{}{duePlans[3].Key(): {}},
		withheldNoData: map[execution.PlanIdentity]struct{}{plan("5"): {}},
		gapStated:      map[execution.PlanIdentity]struct{}{plan("1"): {}},
	}
	got := apply.sourcesFact(context.Background(), nil, nil)
	want := []execution.PlanSourcesFrom{{Plan: duePlans[0].Key(), From: 600}, {Plan: duePlans[1].Key(), From: 600}}
	if got == nil || !reflect.DeepEqual(got.Sourced, sourced) || !reflect.DeepEqual(got.Consumed, want) {
		t.Fatalf("the Slot says %+v, want sourced %+v and consumed %+v", got, sourced, want)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("what the Slot says is out of shape: %v", err)
	}
	apply.header.Sourced = nil
	if said := apply.sourcesFact(context.Background(), nil, nil); said != nil {
		t.Fatalf("a Slot whose frozen Plans named no sourced set says %+v, want nothing", said)
	}
}

// sourcedSlot is a Slot whose due Plans each took up what their sources gave them, named sourced at the same cutover.
func sourcedSlot(duePlans []execution.DuePlan) (execution.InternalExecutionHeader, execution.GapLoadResult) {
	var gaps execution.GapLoadResult
	var sourced []execution.PlanSourcesFrom
	for _, due := range duePlans {
		gaps.Items = append(gaps.Items, execution.GapGuardSnapshot{Identity: due.GapIdentity(), Status: execution.GapMissing,
			PieceSources: &execution.PieceSourcesTaken{From: 600}})
		sourced = append(sourced, execution.PlanSourcesFrom{Plan: due.Key(), From: 600})
	}
	return execution.InternalExecutionHeader{DuePlans: duePlans, Sourced: &execution.PlansSourced{Plans: sourced}}, gaps
}

// A Plan whose round started from its sources' no-data memory consumed them only once that memory is written under its
// own name (016 B9 section 6.1, item 3, point 8): one whose memory did not land reads them again next round. A Plan
// that took no memory up consumed them with its gap marker.
func TestAPlanConsumesItsNoDataSourcesOnlyOnceItsMemoryIsWritten(t *testing.T) {
	sources := &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before"}}}, Since: 5, From: 600}
	var duePlans []execution.DuePlan
	for _, strategy := range []string{"1", "2", "3"} {
		duePlans = append(duePlans, execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategy},
			Shard: execution.SeriesHashShard(1, 4), StateGeneration: "generation", ShardSources: sources})
	}
	header, gaps := sourcedSlot(duePlans)
	apply := &slotApply{header: header, loadedGaps: gaps}
	rounds := &crossPieceRounds{inherited: map[execution.PlanIdentity]bool{duePlans[0].Identity: true, duePlans[1].Identity: true}}
	stored := map[execution.PlanNoDataIdentity]bool{duePlans[0].NoDataIdentity(): true}
	got := apply.sourcesFact(context.Background(), rounds, stored)
	want := []execution.PlanSourcesFrom{{Plan: duePlans[0].Key(), From: 600}, {Plan: duePlans[2].Key(), From: 600}}
	if got == nil || !reflect.DeepEqual(got.Consumed, want) {
		t.Fatalf("consumed %+v, want %+v: the one whose memory did not land not among them", got, want)
	}
}

// clearingStore is a split's store that clears as asked, failing the first fails times.
type clearingStore struct {
	*orderedCrossPieces
	fails   int
	cleared []clearedSplit
}

type clearedSplit struct {
	identity execution.CrossPieceJudgedIdentity
	pieces   []execution.CrossPieceIdentity
}

func (store *clearingStore) ClearCrossPieceSplit(_ context.Context, identity execution.CrossPieceJudgedIdentity,
	pieces []execution.CrossPieceIdentity,
) error {
	store.cleared = append(store.cleared, clearedSplit{identity: identity, pieces: pieces})
	if store.fails > 0 {
		store.fails--
		return errors.New("unreachable")
	}
	return nil
}

// A Plan joined back unsplit clears what the split its sources were pieces of kept of its groups spanning pieces as it
// consumes them (016 B9 section 6.1, item 3, point 4): a clear that fails leaves them unconsumed, heard split_uncleared,
// and the next round clears again. A piece of a new split clears nothing of the split it came from.
func TestAPlanJoinedBackClearsItsSplitAsItConsumesItsSources(t *testing.T) {
	low, high := execution.SeriesHashShard(0, 2), execution.SeriesHashShard(1, 2)
	joined := noDataWiredPlan(t)
	joined.ShardSources = &execution.ShardSourceLevels{Since: 5, From: 600,
		Levels: [][]execution.ShardSource{{{QueryGroup: "low", Shard: &low}, {QueryGroup: "high", Shard: &high}}}}
	piece := noDataWiredPlan(t)
	piece.Identity.StrategyID = "8"
	piece.Shard = execution.SeriesHashShard(1, 4)
	piece.ShardSources = &execution.ShardSourceLevels{Since: 5, From: 600, Levels: [][]execution.ShardSource{{{QueryGroup: "high", Shard: &high}}}}
	stream := noDataWiredStream(t, joined, &horizonNoDataStore{})
	store := &clearingStore{orderedCrossPieces: &orderedCrossPieces{order: &[]string{},
		records: map[execution.EvaluationTime]execution.CrossPieceRecord{}}, fails: 1}
	stream.coordinator.ports.CrossPieces = store
	var heard []string
	stream.coordinator.ports.ObservePieceInherited = func(kind, result string) { heard = append(heard, kind+"/"+result) }
	header, gaps := sourcedSlot([]execution.DuePlan{joined, piece})
	apply := &slotApply{coordinator: stream.coordinator, header: header, loadedGaps: gaps}
	split := clearedSplit{identity: execution.CrossPieceJudgedIdentity{Plan: joined.Identity, StateGeneration: joined.StateGeneration},
		pieces: []execution.CrossPieceIdentity{{Plan: joined.Identity, StateGeneration: joined.StateGeneration, Shard: low},
			{Plan: joined.Identity, StateGeneration: joined.StateGeneration, Shard: high}}}
	got := apply.sourcesFact(context.Background(), nil, nil)
	if !reflect.DeepEqual(got.Consumed, []execution.PlanSourcesFrom{{Plan: piece.Key(), From: 600}}) ||
		!reflect.DeepEqual(store.cleared, []clearedSplit{split}) || !reflect.DeepEqual(heard, []string{"no_data/split_uncleared"}) {
		t.Fatalf("a clear that failed: consumed %+v, cleared %+v, heard %v; want the joined Plan unconsumed, its split asked, heard", got.Consumed,
			store.cleared, heard)
	}
	got = apply.sourcesFact(context.Background(), nil, nil)
	if len(got.Consumed) != 2 || !reflect.DeepEqual(store.cleared, []clearedSplit{split, split}) || len(heard) != 1 {
		t.Fatalf("the next round: consumed %+v, cleared %+v, heard %v; want both consumed, the split cleared again", got.Consumed,
			store.cleared, heard)
	}
}
