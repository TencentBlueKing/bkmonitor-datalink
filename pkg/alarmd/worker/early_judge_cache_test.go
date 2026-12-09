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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The early points of one period share one read of the period's Slot. A Slot
// of the group read with the same snapshot, query and schedule revisions as
// the Slot kept lets go of nothing; one read with another of any of them is a
// group whose Plans may be judged otherwise (016 B6 section 7b): the first
// early point after it reads its period's Slot again, and is delivered by the
// Slot as it is frozen now - not by the one kept.
func TestAnEarlyPointAfterASlotOfAnotherRevisionReadsItsPeriodsSlotAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revise func(*execution.FrozenExecutionContractRef)
	}{
		{name: "snapshot", revise: func(c *execution.FrozenExecutionContractRef) { c.SnapshotRevision = "snapshot-v2" }},
		{name: "query", revise: func(c *execution.FrozenExecutionContractRef) { c.QueryRevision = "query-v2" }},
		{name: "schedule", revise: func(c *execution.FrozenExecutionContractRef) { c.ScheduleRevision = "schedule-v2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEarlyJudgeRig(t, nil)
			judge := func(what string) {
				t.Helper()
				if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
					t.Fatalf("%s: JudgeEarly() error = %v", what, err)
				}
			}
			judge("the first point")
			judge("the second point")
			if r.frozenReads != 1 {
				t.Fatalf("the period's Slot read %d times for two points, want once", r.frozenReads)
			}
			same := slotRequest(execution.OperationNormal).Contract
			r.judge.SlotContract(same.Slot.QueryGroup, same)
			judge("a point after a Slot of the same revisions")
			if r.frozenReads != 1 {
				t.Fatalf("the period's Slot read %d times after a Slot of the same revisions, want once", r.frozenReads)
			}
			revised := same
			tc.revise(&revised)
			r.revise = tc.revise
			r.judge.SlotContract(revised.Slot.QueryGroup, revised)
			judge("the first point after a Slot of another revision")
			if r.frozenReads != 2 {
				t.Fatalf("the period's Slot read %d times, want read again after a Slot of another %s revision", r.frozenReads, tc.name)
			}
			if last := r.delivered[len(r.delivered)-1]; last != revised {
				t.Fatalf("the point after it delivered by %+v, want the Slot as it is frozen now %+v", last, revised)
			}
			judge("the point after that")
			if r.frozenReads != 2 {
				t.Fatalf("the period's Slot read %d times, want the one read again kept", r.frozenReads)
			}
		})
	}
}

// A Slot of another revision read while a point's period's Slot is being
// read: what that read comes to may have been frozen before the revision,
// and is not kept - the point it was read for is judged by it, and the next
// reads the period's Slot again.
func TestAPeriodsSlotReadAsASlotOfAnotherRevisionComesIsNotKept(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	revised := slotRequest(execution.OperationNormal).Contract
	revised.QueryRevision = "query-v2"
	r.resolving = func() {
		r.resolving = nil
		r.judge.SlotContract(revised.Slot.QueryGroup, revised)
	}
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	r.revise = func(c *execution.FrozenExecutionContractRef) { c.QueryRevision = revised.QueryRevision }
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	if r.frozenReads != 2 {
		t.Fatalf("the period's Slot read %d times, want the read of the revision before not kept", r.frozenReads)
	}
	if last := r.delivered[len(r.delivered)-1]; last != revised {
		t.Fatalf("the next point delivered by %+v, want %+v", last, revised)
	}
}

// A group whose Plans are frozen with newer revisions than its Slots were
// read with yet - a strategy changed, its thresholds among it - and every
// series of it crossing at once: its points share one read of the period's
// Slot while those revisions are unconfirmed, read again once they are some
// seconds old and none of its Slots has come with them; once one has, the
// read is kept. Its store is read the same few times however many series
// cross (016 B6 section 7b).
func TestAGroupWhoseSeriesCrossAtOnceReadsItsPeriodsSlotFewTimes(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	contract := slotRequest(execution.OperationNormal).Contract
	r.judge.SlotContract(contract.Slot.QueryGroup, contract)
	newer := contract
	newer.QueryRevision = "query-v2"
	r.revise = func(c *execution.FrozenExecutionContractRef) { c.QueryRevision = newer.QueryRevision }
	start := time.Unix(int64(contract.Slot.EvaluationTime), 0)
	judge := func(at time.Duration, points int) {
		t.Helper()
		r.now = start.Add(at)
		for range points {
			if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
				t.Fatal(err)
			}
		}
	}
	judge(0, 50)
	if r.frozenReads != 1 {
		t.Fatalf("the period's Slot read %d times for 50 points crossing at once, want once", r.frozenReads)
	}
	judge(6*time.Second, 1)
	if r.frozenReads != 2 {
		t.Fatalf("the period's Slot read %d times, want read again once its unconfirmed read is some seconds old", r.frozenReads)
	}
	r.judge.SlotContract(newer.Slot.QueryGroup, newer)
	judge(30*time.Second, 10)
	if r.frozenReads != 2 {
		t.Fatalf("the period's Slot read %d times after a Slot came with its revisions, want the read kept", r.frozenReads)
	}
}

// A group let go of is forgotten: its next point reads its period's Slot
// again, and no revision a Slot of it was read with is held against the
// read.
func TestAGroupForgottenByItsEarlyJudgeReadsItsPeriodsSlotAgain(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	contract := slotRequest(execution.OperationNormal).Contract
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	r.judge.SlotContract(contract.Slot.QueryGroup, contract)
	r.judge.Forget(contract.Slot.QueryGroup)
	r.revise = func(c *execution.FrozenExecutionContractRef) { c.QueryRevision = "query-v2" }
	start := time.Unix(int64(contract.Slot.EvaluationTime), 0)
	for _, at := range []time.Duration{0, 30 * time.Second} {
		r.now = start.Add(at)
		if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
			t.Fatal(err)
		}
	}
	if r.frozenReads != 2 {
		t.Fatalf("the period's Slot read %d times, want read again once after the group was forgotten, and kept", r.frozenReads)
	}
}

// A Slot of the same revisions read while a point's period's Slot is being
// read changes nothing of it: the read is kept, and the next point shares
// it.
func TestAPeriodsSlotReadAsASlotOfTheSameRevisionsComesIsKept(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	same := slotRequest(execution.OperationNormal).Contract
	r.judge.SlotContract(same.Slot.QueryGroup, same)
	r.resolving = func() {
		r.resolving = nil
		r.judge.SlotContract(same.Slot.QueryGroup, same)
	}
	for range 2 {
		if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
			t.Fatal(err)
		}
	}
	if r.frozenReads != 1 {
		t.Fatalf("the period's Slot read %d times, want the read kept across a Slot of the same revisions", r.frozenReads)
	}
}

// A Slot replayed from before the one its group's revisions were last shown
// by - a backlog taken over, an old window run again - is of revisions older
// than the group's period's: it says nothing of them, and leaves the
// period's Slot as it was kept.
func TestASlotReplayedFromBeforeTheShownOneLeavesItsGroupsPeriodsSlotKept(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	contract := slotRequest(execution.OperationNormal).Contract
	r.judge.SlotContract(contract.Slot.QueryGroup, contract)
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	replayed := contract
	replayed.Slot.EvaluationTime -= 60
	replayed.QueryRevision = "query-v0"
	r.judge.SlotContract(replayed.Slot.QueryGroup, replayed)
	r.now = time.Unix(int64(contract.Slot.EvaluationTime), 0).Add(30 * time.Second)
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	if r.frozenReads != 1 {
		t.Fatalf("the period's Slot read %d times, want the read kept across a Slot replayed from before", r.frozenReads)
	}
}

// A period's Slot read as its group is forgotten is not kept for it: the
// group was let go of, and what is kept of it is gone with it, though it
// was never shown a Slot.
func TestAPeriodsSlotReadAsItsGroupIsForgottenIsNotKept(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	contract := slotRequest(execution.OperationNormal).Contract
	r.resolving = func() {
		r.resolving = nil
		r.judge.Forget(contract.Slot.QueryGroup)
	}
	for range 2 {
		if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
			t.Fatal(err)
		}
	}
	if r.frozenReads != 2 {
		t.Fatalf("the period's Slot read %d times, want the read as the group was forgotten not kept", r.frozenReads)
	}
}

// A Slot replayed from between Slots shown since is from before the latest
// of them: the latest one shown is what it is compared with, not the first.
func TestASlotReplayedFromBetweenTheShownOnesLeavesItsGroupsPeriodsSlotKept(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	contract := slotRequest(execution.OperationNormal).Contract
	earlier := contract
	earlier.Slot.EvaluationTime -= 120
	r.judge.SlotContract(earlier.Slot.QueryGroup, earlier)
	r.judge.SlotContract(contract.Slot.QueryGroup, contract)
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	replayed := contract
	replayed.Slot.EvaluationTime -= 60
	replayed.QueryRevision = "query-v0"
	r.judge.SlotContract(replayed.Slot.QueryGroup, replayed)
	r.now = time.Unix(int64(contract.Slot.EvaluationTime), 0).Add(30 * time.Second)
	if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
		t.Fatal(err)
	}
	if r.frozenReads != 1 {
		t.Fatalf("the period's Slot read %d times, want the read kept across a Slot replayed from between", r.frozenReads)
	}
}

// How the judge came by each point's period's Slot is heard (016 B8 section 4a): the first point of the period reads
// it, the next keeps it; after a Slot of another revision the next point reads it again, and the one after keeps it.
// Each read heard is a read of the store.
func TestHowAnEarlyJudgeCameByAPeriodsSlotIsHeard(t *testing.T) {
	r := newEarlyJudgeRig(t, nil)
	judge := func() {
		t.Helper()
		if _, err := r.judge.JudgeEarly(context.Background(), r.request()); err != nil {
			t.Fatalf("JudgeEarly() error = %v", err)
		}
	}
	judge()
	judge()
	revised := slotRequest(execution.OperationNormal).Contract
	revised.QueryRevision = "query-v2"
	r.revise = func(c *execution.FrozenExecutionContractRef) { c.QueryRevision = "query-v2" }
	r.judge.SlotContract(revised.Slot.QueryGroup, revised)
	judge()
	judge()
	want := []string{observability.RealtimeEarlySlotRead, observability.RealtimeEarlySlotKept, observability.RealtimeEarlySlotRead,
		observability.RealtimeEarlySlotKept}
	if !reflect.DeepEqual(r.slotReads, want) {
		t.Fatalf("slot reads heard %v, want %v", r.slotReads, want)
	}
	if r.frozenReads != 2 {
		t.Fatalf("the store read %d times, want the two reads heard", r.frozenReads)
	}
}
