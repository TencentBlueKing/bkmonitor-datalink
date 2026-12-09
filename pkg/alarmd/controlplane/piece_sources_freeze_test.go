// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// A Slot frozen for a Plan whose activation names its piece's sources hands the due Plan those sources, as it hands
// it what its activation carries: the Worker reads the piece's history from them. A Plan whose activation names none
// is handed none.
func TestAFrozenDuePlanIsHandedTheSourcesItsActivationNames(t *testing.T) {
	split := execution.SeriesHashShard(1, 2)
	sources := &execution.ShardSourceLevels{
		Levels: [][]execution.ShardSource{{{QueryGroup: "qg-before", Shard: &split}}, {{QueryGroup: "qg-unsplit"}}},
		From:   60,
	}
	for name, named := range map[string]*execution.ShardSourceLevels{"named": sources, "none": nil} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			catalog := buildG4Catalog(t, g4SourceStrategy(t, 421, strategy.DetectorKindSimpleRingRatio,
				map[string]any{"floor": 50, "ceil": nil}))
			repository, err := controlplane.NewRedisCatalogRepository(newControlplaneRedis(t), "alarmd:control:piece-sources-freeze", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, _, err := repository.PublishCatalog(ctx, catalog)
			if err != nil {
				t.Fatal(err)
			}
			schedule := frozenSchedule(t, snapshot.Publication, catalog.QueryGroups[0], 60, nil)
			activation := activationState(t, 1, snapshot, schedule, nil)
			var want *execution.ShardSourceLevels
			if named != nil {
				copied := *named
				copied.Since = activation.Plans[0].Fact.Selected.StateApplyEpoch
				activation.Plans[0].Fact.Selected.ShardSources, want = &copied, &copied
			}
			if err := repository.CompareAndSetInitialScheduleActivation(ctx, controlplane.ActivationExpectation{}, activation,
				[]execution.InitialScheduleActivationFact{{Segment: schedule.Segment}}); err != nil {
				t.Fatal(err)
			}
			compiler, stateSemantics := runtimePlanCompiler(t)
			runtime, err := controlplane.NewRedisCatalogRuntime(repository, compiler, stateSemantics, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			fact, err := runtime.FreezeSlotContract(ctx, execution.FreezeSlotContractRequest{
				QueryGroup: schedule.Segment.QueryGroup, ScheduleRevision: schedule.Segment.ScheduleRevision,
				ScheduleSegmentStart: schedule.Segment.Start, EvaluationTime: 60, DuePlans: schedule.DuePlanRefs(60),
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(fact.DuePlans) != 1 || !reflect.DeepEqual(fact.DuePlans[0].ShardSources, want) {
				var got *execution.ShardSourceLevels
				if len(fact.DuePlans) == 1 {
					got = fact.DuePlans[0].ShardSources
				}
				t.Fatalf("%d due Plans, the first handed sources %+v, want one handed %+v", len(fact.DuePlans), got, want)
			}
			// The fact names the Plans of the activation that name sources - an empty list when none does, which is
			// a word the Slot passes on, unlike none at all.
			wantSourced := []execution.PlanSourcesFrom{}
			if want != nil {
				wantSourced = []execution.PlanSourcesFrom{{Plan: activation.Plans[0].Fact.Key(), From: want.From}}
			}
			if fact.Sourced == nil || fact.Sourced.Plans == nil || !reflect.DeepEqual(fact.Sourced.Plans, wantSourced) {
				t.Fatalf("the frozen Slot names sourced %+v, want %+v", fact.Sourced, wantSourced)
			}
		})
	}
}
