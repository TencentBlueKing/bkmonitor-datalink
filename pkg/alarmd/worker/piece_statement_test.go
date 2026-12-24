// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A piece re-cut and not yet consumed, read short of whole, writes under its own name its round's statement - the
// scope the round was short of, opened for one Slot - and the hole it took up from its source beside it: the Level its
// source holds GAPPED opened with its own Required. Its own marker holds both, so the round records it as having
// consumed its sources (016 B9 6.1).
func TestAPieceReadShortOfWholeWritesTheHoleItTookUpUnderItsOwnName(t *testing.T) {
	fixture := newFixture(t, true, "")
	fixture.ports.degraded = true
	sourcePiece := execution.SeriesHashShard(1, 2)
	levelTwo := execution.GapScope{LevelID: 2, HasLevel: true}
	var own execution.PlanGapIdentity
	var plan execution.PlanSourcesFrom
	fixture.ports.activatedGapMarkers = map[execution.PlanGapIdentity]execution.GapGuardSnapshot{}
	fixture.ports.shapeHeader = func(header *execution.InternalExecutionHeader) {
		due := &header.DuePlans[0]
		due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before", Shard: &sourcePiece}}},
			Since: due.StateApplyEpoch + 1, From: 600}
		own = due.GapIdentity()
		plan = execution.PlanSourcesFrom{Plan: due.Key(), From: 600}
		header.Sourced = &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{plan}}
		source := execution.PlanGapIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: sourcePiece}
		fixture.ports.activatedGapMarkers[source] = execution.GapGuardSnapshot{Identity: source, Status: execution.GapFound,
			MarkerRevision: 4, PersistedMutationDigest: "source", LastScheduleRevision: "plan-schedule-v0",
			PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: 540, SlotDigest: "source"},
			Scopes: []execution.GapScopeState{{Scope: levelTwo, Status: execution.GapStatusGapped,
				ReasonCode: execution.ReasonCode(contract.ReasonHistoryGapped), RequiredFullSlots: 3}}}
	}
	result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() = (%+v, %v), want completed", result, err)
	}
	var written []execution.GapScopeMutation
	for _, mutation := range fixture.ports.gapMutations {
		if mutation.Identity == own {
			written = append(written, mutation.Scopes...)
		}
	}
	var roundsOwn, holeOpened bool
	for _, scope := range written {
		roundsOwn = roundsOwn || scope.Scope != levelTwo && scope.Kind == execution.GapOpen &&
			scope.ReasonCode == execution.ReasonCode(contract.ReasonQueryPartial)
		holeOpened = holeOpened || scope.Scope == levelTwo && scope.Kind == execution.GapOpen && scope.RequiredFullSlots == 3 &&
			scope.ReasonCode == execution.ReasonCode(contract.ReasonHistoryGapped)
	}
	if !roundsOwn || !holeOpened {
		t.Fatalf("the piece wrote %+v under its own name, want the round's own statement and Level 2 opened for 3 beside it", written)
	}
	sources := fixture.ports.lastProgress.Completion.Sources
	if want := []execution.PlanSourcesFrom{plan}; sources == nil || !reflect.DeepEqual(sources.Consumed, want) {
		t.Fatalf("the Slot committed %+v of sources, want %+v consumed", sources, want)
	}
}
