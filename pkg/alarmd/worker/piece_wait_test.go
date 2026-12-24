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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// pieceWaitSchedule is a realtime Plan's schedule as its route freezes it: one period, due two periods on.
var pieceWaitSchedule = execution.ScheduleSpec{EvaluationIntervalSeconds: execution.RealtimePeriodSeconds, Timezone: "UTC",
	CompletionDeadlineOffsetSeconds: execution.RealtimeCompletionDeadlineOffsetSeconds}

// pieceWaitCase is a piece re-cut at from from a group whose Progress stands at stuck, short of the cutover, and the
// hole that group holds, on the stub pipeline.
func pieceWaitCase(t *testing.T, fixture fixture, from, stuck execution.EvaluationTime) {
	t.Helper()
	sourcePiece := execution.SeriesHashShard(1, 2)
	fixture.ports.activatedGapMarkers = map[execution.PlanGapIdentity]execution.GapGuardSnapshot{}
	fixture.ports.groupProgress = map[execution.QueryGroupIdentity]execution.ProgressLoadResult{"qg-source": {
		Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
			Identity: execution.ProgressIdentity{QueryGroup: "qg-source"}, NextSlot: stuck}}}
	fixture.ports.shapeHeader = func(header *execution.InternalExecutionHeader) {
		due := &header.DuePlans[0]
		due.ScheduleSpec = pieceWaitSchedule
		due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "qg-source", Shard: &sourcePiece}}},
			Since: due.StateApplyEpoch + 1, From: from}
		header.Sourced = &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{{Plan: due.Key(), From: from}}}
		source := execution.PlanGapIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: sourcePiece}
		fixture.ports.activatedGapMarkers[source] = execution.GapGuardSnapshot{Identity: source, Status: execution.GapFound,
			MarkerRevision: 4, PersistedMutationDigest: "source", LastScheduleRevision: "plan-schedule-v0",
			PersistedApplyVersion: execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: 540, SlotDigest: "source"},
			Scopes: []execution.GapScopeState{{Scope: execution.GapScope{LevelID: 5, HasLevel: true}, Status: execution.GapStatusGapped,
				ReasonCode: execution.ReasonCode(contract.ReasonHistoryGapped), RequiredFullSlots: 3}}}
	}
}

// A piece whose source never settles is retried, its Slot put off by the wait's name, round after round until the
// deadline of the Slot that source had in flight - a period before the cutover, due two periods on - and no longer:
// past it that Slot lands as a replay if at all, and the piece's own first Slot, a period later, completes within its
// own deadline, taking up its sources as they are, a line naming the source group and where its Progress stood (016
// B9 6.1).
func TestAPieceWhoseSourceNeverSettlesWaitsOnlyUntilItsDeadline(t *testing.T) {
	fixture := newFixture(t, true, "")
	from := slotRequest(execution.OperationNormal).Contract.Slot.EvaluationTime
	inFlight := from - execution.EvaluationTime(pieceWaitSchedule.EvaluationIntervalSeconds)
	sourceDeadline, _ := pieceWaitSchedule.CompletionDeadlineUnixMilli(inFlight)
	ownDeadline, _ := pieceWaitSchedule.CompletionDeadlineUnixMilli(from)
	pieceWaitCase(t, fixture, from, inFlight)
	for _, at := range []int64{int64(from) + 30, sourceDeadline / 1000} {
		fixture.ports.now = func() time.Time { return time.Unix(at, 0) }
		result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
		if err != nil || result.Completed || result.Result != observability.ResultRetrying ||
			result.ReasonCode != execution.ReasonCode(contract.ReasonPieceSourceUnsettled) {
			t.Fatalf("at %d, by the source's deadline %d: Execute() = (%+v, %v), want the Slot put off as PIECE_SOURCE_UNSETTLED",
				at, sourceDeadline/1000, result, err)
		}
	}
	if fixture.ports.lastProgress.Identity != (execution.ProgressIdentity{}) {
		t.Fatalf("a Slot put off committed Progress %+v", fixture.ports.lastProgress)
	}
	completedAt := int64(0)
	for at := sourceDeadline/1000 + 1; at*1000 < ownDeadline && completedAt == 0; at += 30 {
		fixture.ports.now = func() time.Time { return time.Unix(at, 0) }
		result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
		if err == nil && result.Completed {
			completedAt = at
		}
	}
	if completedAt == 0 {
		t.Fatalf("the source never settling, the piece's Slot at %d did not complete before its own deadline %d", from,
			ownDeadline/1000)
	}
	if completedAt != sourceDeadline/1000+1 {
		t.Fatalf("the piece's Slot completed at %d, want the first round past the source's deadline %d", completedAt,
			sourceDeadline/1000)
	}
	var lines int
	for _, observation := range *fixture.observations {
		if observation.Stage == observability.StageRealtimePieceSourceUnsettled && observation.Realtime != nil &&
			observation.Realtime.SourceQueryGroup == "qg-source" && observation.Realtime.SourceNextSlot == int64(from-60) &&
			observation.Realtime.Boundary == int64(from) {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("%d lines name the unsettled source, want one naming qg-source at %d", lines, from-60)
	}
}

// An early judgment of a piece's point whose source has not settled writes no event: the Slot waits for the source,
// and the point is its to judge (016 B9 6.1).
func TestAnEarlyJudgmentOfAPieceWhoseSourceHasNotSettledWritesNothing(t *testing.T) {
	rig := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		from := slotRequest(execution.OperationNormal).Contract.Slot.EvaluationTime
		pieceWaitCase(t, fixture{ports: r.ports}, from, from-60)
		r.now = time.Unix(int64(from)+30, 0)
	})
	verdict, err := rig.judge.JudgeEarly(context.Background(), rig.request())
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Event != nil || verdict.NotWritten != observability.RealtimeEarlyActivationNotSettled || len(rig.early.requests) != 0 {
		t.Fatalf("verdict %+v after %d judgments, want nothing written, the activation not settled, nothing judged",
			verdict, len(rig.early.requests))
	}
}
