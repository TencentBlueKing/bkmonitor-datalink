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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A publication that splits a realtime group is cut over to, piece by piece, and so is the publication after it (016
// B9 section 11): the cutover compiles each changed Query Group's Plans into activation records, and the record of a
// piece names its piece the way its selection does - a record and its selection naming two pieces is refused whole,
// on every round after the split, and no publication is ever activated again.
func TestASplitRealtimeGroupIsCutOverToAndSoIsThePublicationAfterIt(t *testing.T) {
	rig := newRealtimeSplitHarness(t)
	harness := rig.changeGateHarness
	var readings map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading
	rig.readings = func() map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading { return readings }
	settled := harness.settleActive()
	groups := rig.piecesOf(settled.Publication)
	if len(groups) != 1 {
		t.Fatalf("the settled publication's realtime groups: %d, want one", len(groups))
	}
	cutover, err := controlplane.NewScheduleActivationReconciler(harness.repository, harness.compiler, harness.semantics,
		func() time.Time { return harness.clock })
	if err != nil {
		t.Fatal(err)
	}
	cutTo := func(name string, result controlplane.SourceRefreshResult, pieces int) {
		t.Helper()
		if result.Status != controlplane.SourceRefreshPublished {
			t.Fatalf("%s: the round = %+v, want it published", name, result)
		}
		groups := rig.piecesOf(result.Publication)
		if len(groups) != pieces {
			t.Fatalf("%s: the publication's realtime groups: %d, want %d pieces", name, len(groups), pieces)
		}
		harness.clock = harness.clock.Add(time.Minute)
		if _, err := cutover.Ensure(harness.ctx, result.Publication); err != nil {
			t.Fatalf("%s: the cutover to it: %v", name, err)
		}
		activation, err := harness.repository.LoadActivation(harness.ctx)
		if err != nil {
			t.Fatalf("%s: the activation read back: %v", name, err)
		}
		if activation.Current != result.Publication {
			t.Fatalf("%s: the activation is at %+v, want %+v", name, activation.Current, result.Publication)
		}
		records := make(map[execution.PlanKey]controlplane.PlanActivationRecord, len(activation.Plans))
		for _, record := range activation.Plans {
			records[record.Fact.Key()] = record
		}
		for _, group := range groups {
			for _, plan := range group.Plans {
				if plan.Shard == nil {
					t.Fatalf("%s: a Plan of the split group %s names no piece", name, group.Identity)
				}
				record, held := records[plan.Key()]
				if !held {
					t.Fatalf("%s: the piece %+v of %s has no activation record", name, *plan.Shard, group.Identity)
				}
				if !execution.ShardsEqual(record.Fact.Shard, plan.Shard) || !execution.ShardsEqual(record.Fact.Selected.Shard, plan.Shard) {
					t.Fatalf("%s: the record of the piece %+v names %v, its selection %v", name, *plan.Shard,
						record.Fact.Shard, record.Fact.Selected.Shard)
				}
			}
		}
	}

	readings = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{groups[0].Identity: {Observed: 150_000, Bound: 100_000}}
	split, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil {
		t.Fatal(err)
	}
	cutTo("the split", split, 2)

	// The publication after it: every piece reads a bound of zero, and the pieces double.
	readings = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{}
	for _, piece := range rig.piecesOf(split.Publication) {
		readings[piece.Identity] = controlplane.SeriesPlanReading{Observed: 1}
	}
	doubled, err := harness.reconciler.Refresh(harness.ctx, harness.source, harness.planner)
	if err != nil {
		t.Fatal(err)
	}
	cutTo("the publication after the split", doubled, 4)
}
