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

// An early judgment of a piece's point stands the piece under what its sources give it, as its Slot does: re-cut and
// not yet consumed, a hole its source holds is the hole the point is judged under, so no early event goes out that
// the Slot would not send (016 B9 6.1). What the group consumed is read once a period however many points are
// judged, and the judgment writes none of it. Once the Slot wrote the piece's own marker - its count started over -
// the next point is judged under that marker, never the hole it took up.
func TestAnEarlyJudgmentStandsAPieceUnderWhatItsSourcesGiveIt(t *testing.T) {
	sourcePiece := execution.SeriesHashShard(1, 2)
	var own, source execution.PlanGapIdentity
	hole := []execution.GapScopeState{{Status: execution.GapStatusGapped, ReasonCode: execution.ReasonCode(contract.ReasonHistoryGapped),
		RequiredFullSlots: 3}}
	rig := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		r.ports.activatedGapMarkers = map[execution.PlanGapIdentity]execution.GapGuardSnapshot{}
		r.ports.shapeHeader = func(header *execution.InternalExecutionHeader) {
			due := &header.DuePlans[0]
			// Named after the piece's own marker, the stub's, was written: that marker is older than its sources.
			due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before", Shard: &sourcePiece}}},
				Since: due.StateApplyEpoch + 1, From: 600}
			own = due.GapIdentity()
			source = execution.PlanGapIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: sourcePiece}
			if _, set := r.ports.activatedGapMarkers[source]; !set {
				r.ports.activatedGapMarkers[source] = execution.GapGuardSnapshot{Identity: source, Status: execution.GapFound,
					MarkerRevision: 4, PersistedMutationDigest: "source", LastScheduleRevision: "plan-schedule-v0", Scopes: hole,
					PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: 540, SlotDigest: "source"}}
			}
		}
	})
	judgeUnder := func(step string) execution.GapGuardSnapshot {
		t.Helper()
		before := len(rig.early.requests)
		if _, err := rig.judge.JudgeEarly(context.Background(), rig.request()); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if len(rig.early.requests) != before+1 {
			t.Fatalf("%s: the point was not judged", step)
		}
		snapshot, found := rig.early.requests[before].Gaps.Find(own)
		if !found {
			t.Fatalf("%s: the judgment had no marker for the piece", step)
		}
		return snapshot
	}
	first := judgeUnder("re-cut, not consumed")
	if first.Status != execution.GapFound || !reflect.DeepEqual(first.Scopes, hole) {
		t.Fatalf("the point was judged under %+v, want the hole its source holds", first)
	}
	judgeUnder("a second point of the period")
	group := slotRequest(execution.OperationNormal).Contract.Slot.QueryGroup
	if reads := rig.ports.progressLoadsOf[group]; reads != 1 {
		t.Fatalf("what the group consumed was read %d times over two points of one period, want once", reads)
	}
	if rig.ports.lastProgress.Identity != (execution.ProgressIdentity{}) {
		t.Fatalf("an early judgment committed Progress %+v, want none", rig.ports.lastProgress)
	}
	recounted := []execution.GapScopeState{{Status: execution.GapStatusWarming, ReasonCode: execution.ReasonCode(contract.ReasonHistoryWarming),
		ObservedFullSlots: 1, RequiredFullSlots: 3}}
	rig.ports.activatedGapMarkers[own] = execution.GapGuardSnapshot{Identity: own, Status: execution.GapFound, MarkerRevision: 1,
		PersistedMutationDigest: "own", LastScheduleRevision: "plan-schedule-v1", Scopes: recounted,
		PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: 2, EvaluationTime: 600, SlotDigest: "own"}}
	if after := judgeUnder("the Slot wrote the piece's own marker"); !reflect.DeepEqual(after.Scopes, recounted) {
		t.Fatalf("the next point was judged under %+v, want the piece's own count started over %+v", after.Scopes, recounted)
	}
}
