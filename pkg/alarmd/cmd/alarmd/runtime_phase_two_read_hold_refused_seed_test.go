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
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

// closedPredecessor writes old's record as its owner closed it at the edit, its Plan's last Slot held for holdMillis;
// lets old go from this Worker, as its retirement does (holds.forget); and starts next afresh, as a group that has not
// frozen a Slot since the edit: its record gone, its Segment not prepared, nothing of it in memory. It returns next's
// first Segment and its first Slot due, the one the seed freezes (the Segment's start need not be one: a Slot not due
// is refused, and SlotReadHold degrades that to a zero hold without an error).
func closedPredecessor(t *testing.T, f *cutoverStallFixture, old, next execution.QueryGroupIdentity,
	link controlplane.ReadHoldLinkPlan, holdMillis int64) (execution.FrozenQueryGroupSchedule, execution.EvaluationTime) {
	t.Helper()
	ctx := context.Background()
	holds := f.bundle.dependencies.ReadHolds
	schedule, err := f.production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := holds.spec(ctx, schedule)
	if err != nil {
		t.Fatal(err)
	}
	links, _, err := f.repository.ReadHoldPredecessors(ctx, schedule)
	if err != nil || len(links) != 1 {
		t.Fatalf("links %+v %v", links, err)
	}
	closed := readhold.Record{SinceSlot: 1, HoldMillis: holdMillis, SegmentStart: f.initialSchedule.Segment.Start, Closed: true,
		Plans: []readhold.PlanRecord{{PlanRef: spec.Plans[0], ClosedAt: links[0].ClosedAt, ClosedQueryGroup: old,
			PreviousSlot: link.PreviousSlot, PreviousHoldMillis: holdMillis, CompletionOffsetMillis: link.CompletionOffsetMillis}}}
	raw, err := json.Marshal(closed)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.redisClient.Set(ctx, holdRecordKey(f, old), raw, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.redisClient.Del(ctx, holdRecordKey(f, next)).Err(); err != nil {
		t.Fatal(err)
	}
	holds.mu.Lock()
	held := holds.groups[old]
	holds.mu.Unlock()
	if held != nil {
		holds.forget(old, held.session)
	}
	holds.mu.Lock()
	holds.groups[next].prepared = execution.ScheduleSegmentFact{}
	holds.mu.Unlock()
	holds.controller.Forget(next)
	for at := schedule.Segment.Start; schedule.Segment.Contains(at); at++ {
		if len(schedule.DuePlanRefs(at)) > 0 {
			return schedule, at
		}
	}
	t.Fatalf("next's Segment %+v has no Slot due", schedule.Segment)
	return schedule, 0
}

// seededFrom is the Plan record next's seed took from its predecessor.
func seededFrom(t *testing.T, f *cutoverStallFixture, next execution.QueryGroupIdentity) readhold.PlanRecord {
	t.Helper()
	record, _ := f.bundle.dependencies.ReadHolds.controller.Reading(next)
	if len(record.Plans) != 1 {
		t.Fatalf("next's record %+v, want the one Plan it took over", record)
	}
	return record.Plans[0]
}

// A successor whose first read hold write the store refused - a fence or content scope moved under it, any write it
// refused - takes its predecessor's hold on the next round as if the refusal had not been: the round froze nothing,
// so the next prepares its Segment again and reads the predecessor again, and lets it go once the seed froze. It used to keep the Segment prepared while
// it forgot the predecessor, and the next seed found the predecessor unread: waiting on it to no end, or past the
// wait's end frozen at the bound (MaxHold), delaying the group's next Slots by that much.
func TestASuccessorWhoseFirstHoldWriteWasRefusedTakesItsPredecessorsHoldOnTheNextRound(t *testing.T) {
	ctx := context.Background()
	f, old, next, link := delayEdited(t)
	holds := f.bundle.dependencies.ReadHolds
	schedule, at := closedPredecessor(t, f, old, next, link, 300_000)
	lease, _ := holds.groups[next].session.Current()
	refused := lease.Fence
	refused.LeaseToken += "-not-held"
	if _, err := holds.SlotReadHold(ctx, schedule, at, refused); err == nil {
		t.Fatal("the seed's write under a fence the store does not hold was not refused: the fixture refuses nothing")
	}
	unreadable, inherited := predecessorCount(f, readhold.PredecessorUnreadable), predecessorCount(f, readhold.PredecessorInherited)

	if _, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence); err != nil {
		t.Fatalf("the round after the refusal: %v", err)
	}

	if plan := seededFrom(t, f, next); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 300_000 {
		t.Fatalf("seeded %+v, want the predecessor's hold of 300000 ms as it closed, not the bound", plan)
	}
	if got := predecessorCount(f, readhold.PredecessorInherited); got != inherited+1 ||
		predecessorCount(f, readhold.PredecessorUnreadable) != unreadable {
		t.Fatalf("predecessors %v, want one more inherited and no record_unreadable", holds.controller.Stats().Predecessors)
	}
	// Prepared again, the Segment's predecessors are the group's again, and let go once its seed froze: a predecessor
	// read only by the seed would stay in memory with nothing to let it go.
	if holds.controller.Inspect(old).Loaded {
		t.Fatal("the predecessor's record is still held after the seed froze: the round after the refusal did not prepare again")
	}
}

// A predecessor read for its successor's Segment and forgotten before the seed froze - unread, not a read that
// failed - is read once more by the seed and taken as its record says, not as the bound: whatever forgot it, the
// record is there to be read.
func TestAPredecessorForgottenBeforeTheSeedIsReadOnceMore(t *testing.T) {
	ctx := context.Background()
	f, old, next, link := delayEdited(t)
	holds := f.bundle.dependencies.ReadHolds
	schedule, at := closedPredecessor(t, f, old, next, link, 300_000)
	lease, _ := holds.groups[next].session.Current()
	if err := holds.PrepareSchedule(ctx, schedule, lease.Fence); err != nil {
		t.Fatal(err)
	}
	holds.controller.Forget(old)
	if inspection := holds.controller.Inspect(old); inspection.Loaded || inspection.ReadFailed {
		t.Fatalf("the predecessor %+v, want it unread: not loaded, its read not failed", inspection)
	}
	unreadable := predecessorCount(f, readhold.PredecessorUnreadable)

	if _, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence); err != nil {
		t.Fatalf("the seed: %v", err)
	}

	if plan := seededFrom(t, f, next); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 300_000 {
		t.Fatalf("seeded %+v, want the predecessor read once more and its 300000 ms taken", plan)
	}
	if predecessorCount(f, readhold.PredecessorUnreadable) != unreadable {
		t.Fatalf("predecessors %v, want no record_unreadable", holds.controller.Stats().Predecessors)
	}
}

// A predecessor whose read failed - Redis answered its record with an error - is not an unread one: the group goes on
// and its seed reads the bound once its wait is over, counted as record_unreadable, as it always did.
func TestAPredecessorWhoseReadFailedIsStillReadAsTheBound(t *testing.T) {
	ctx := context.Background()
	f, old, next, _ := delayEdited(t)
	key := holdRecordKey(f, old)
	if err := f.redisClient.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.redisClient.RPush(ctx, key, "not a record").Err(); err != nil {
		t.Fatal(err)
	}
	restartUntilFull(t, f, next)
	if plan := seededFrom(t, f, next); !plan.PreviousHoldUnknown || predecessorCount(f, readhold.PredecessorUnreadable) == 0 {
		t.Fatalf("seeded %+v, predecessors %v: want the bound, counted record_unreadable", plan,
			f.bundle.dependencies.ReadHolds.controller.Stats().Predecessors)
	}
}
