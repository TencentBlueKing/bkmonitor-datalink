// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// realtimeSlotAt is a realtime Slot's deadline by the schedule a realtime
// Plan is frozen with, and when its period [slot-60, slot) closes by the
// clock at the latest.
func realtimeSlotAt(t *testing.T, slot execution.EvaluationTime) (int64, time.Time) {
	t.Helper()
	spec := execution.DeriveScheduleSpec(execution.RealtimePeriodSeconds)
	spec.CompletionDeadlineOffsetSeconds = execution.RealtimeCompletionDeadlineOffsetSeconds
	deadline, ok := spec.HeldCompletionDeadlineUnixMilli(slot, 0)
	if !ok {
		t.Fatalf("no deadline for %+v", spec)
	}
	start := int64(slot) - execution.RealtimePeriodSeconds
	return deadline, realtimeperiod.PeriodClosing(nil, false, start, time.Unix(start, 0)).ByClock
}

// Three Slots of a realtime Query Group in a row whose periods each close by
// the clock are each read then as a live round, neither diverted nor given
// up on, and one after the other: each read is due before the next Slot's
// period has closed.
func TestRealtimeSlotsReadAtTheirPeriodsClockCloseAreLiveRoundsInTurn(t *testing.T) {
	source, observer := heldSource(t, 5*time.Second)
	var previousDeadline int64
	for k := 0; k < 3; k++ {
		slot := divertSlot + execution.EvaluationTime(60*k)
		deadline, closed := realtimeSlotAt(t, slot)
		operation, facts, err := source.classifyRecovery(context.Background(), slot, deadline, 0, closed, testFence(7))
		if err != nil || operation != execution.OperationNormal || facts.Disposition != ReplayLive {
			t.Fatalf("Slot %d read at %s, due %s: %s %+v (%v), want a live round", slot, closed.UTC().Format(time.RFC3339),
				time.UnixMilli(deadline).UTC().Format(time.RFC3339), operation, facts, err)
		}
		if k > 0 && closed.UnixMilli() <= previousDeadline {
			t.Fatalf("Slot %d is read at %s, before the Slot before it is due at %s", slot, closed.UTC().Format(time.RFC3339),
				time.UnixMilli(previousDeadline).UTC().Format(time.RFC3339))
		}
		previousDeadline = deadline
	}
	if len(observer.diversions) != 0 || len(observer.facts) != 0 {
		t.Fatalf("diversions %+v, takeover facts %+v, want none", observer.diversions, observer.facts)
	}
}

// A realtime Slot read at its period's clock close has 30 s of its budget
// left: it runs as normal on the fallback bound and on a reading of its
// query of up to those 30 s, and goes to replay on a reading any longer.
func TestARealtimeSlotAtItsClockCloseIsDivertedOnlyByAQueryLongerThanItsThirtySecondsLeft(t *testing.T) {
	deadline, closed := realtimeSlotAt(t, divertSlot)
	if left := time.UnixMilli(deadline).Sub(closed); left != 30*time.Second {
		t.Fatalf("a realtime Slot has %s left at its clock close, want 30s", left)
	}
	for name, tc := range map[string]struct {
		reading time.Duration
		divert  bool
	}{
		"the fallback bound": {0, false},
		"a 30 s reading":     {30 * time.Second, false},
		"a 30.001 s reading": {30*time.Second + time.Millisecond, true},
	} {
		source, _ := heldSource(t, 5*time.Second)
		if tc.reading > 0 {
			reading := tc.reading
			source.queryLatency = func(group execution.QueryGroupIdentity) (time.Duration, bool) {
				return reading, group == source.queryGroup
			}
		}
		operation, _, err := source.classifyRecovery(context.Background(), divertSlot, deadline, 0, closed, testFence(7))
		if err != nil || (operation == execution.OperationReplay) != tc.divert {
			t.Fatalf("%s: %s (%v), diverted want %v", name, operation, err, tc.divert)
		}
	}
}
