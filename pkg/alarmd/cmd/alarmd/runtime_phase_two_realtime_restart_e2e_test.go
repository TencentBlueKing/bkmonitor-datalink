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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// begun is the Slot of group its Progress holds begun and unfinished, 0 for none.
func (full *realtimeSwitchFull) begun(group execution.QueryGroupIdentity) int64 {
	full.t.Helper()
	loaded, err := ownershipOf(full.t, full.worker).dependencies.Progress.LoadProgress(context.Background(), execution.ProgressIdentity{QueryGroup: group})
	if err != nil || loaded.Progress == nil {
		full.t.Fatalf("the Progress of %s: %+v, %v", group, loaded, err)
	}
	if loaded.Progress.UnfinishedSlot == nil {
		return 0
	}
	return int64(loaded.Progress.UnfinishedSlot.Contract.Slot.EvaluationTime)
}

// stop ends the Worker as a rolling update does: told to stop, it lets go of its leases.
func (full *realtimeSwitchFull) stop() {
	full.t.Helper()
	if err := full.worker.Shutdown(context.Background()); err != nil {
		full.t.Fatal(err)
	}
}

// kill ends the Worker with nothing let go of: the case drives it no more, and its registration lapses.
func (full *realtimeSwitchFull) kill() {
	full.t.Helper()
	full.killed[full.worker] = true
	gone, err := phaseTwoWorkerRegistration(full.cfg, ownership.WorkerDraining, time.Unix(full.clock.Load(), 0), nil, nil, viewStreamIdentity{})
	if err != nil {
		full.t.Fatal(err)
	}
	store, err := ownership.NewRedisStoreWithClient(full.redis, productionPhaseTwoPrefix(full.cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		full.t.Fatal(err)
	}
	if err := store.RegisterWorker(context.Background(), gone); err != nil {
		full.t.Fatal(err)
	}
}

// lapse ends the lease of group a killed Worker left, on the store's clock: its deadline, and the grace the Leader
// gives a holder it moves the group from.
func (full *realtimeSwitchFull) lapse(group execution.QueryGroupIdentity) {
	full.t.Helper()
	ctx := context.Background()
	record := productionPhaseTwoPrefix(full.cfg.Redis.StatePrefix, "ownership") + ":{" + ownership.ControlHashTag(group) + "}:"
	for key, field := range map[string]string{record + "ownership": "deadline_ms", record + "assignment": "effective_at_ms"} {
		if held, err := full.redis.HExists(ctx, key, field).Result(); err != nil {
			full.t.Fatal(err)
		} else if !held {
			continue
		}
		if err := full.redis.HSet(ctx, key, field, 1).Err(); err != nil {
			full.t.Fatal(err)
		}
	}
}

// takeOver opens a second Worker at the clock as it is and has it take group over.
func (full *realtimeSwitchFull) takeOver(group execution.QueryGroupIdentity) {
	full.t.Helper()
	full.openWorker("worker-after")
	killed := len(full.killed) > 0
	full.await("the second Worker takes the realtime Query Group over", func() bool {
		if full.rounds(); killed {
			full.lapse(group)
		}
		full.worker.mu.RLock()
		defer full.worker.mu.RUnlock()
		return full.worker.runners[group] != nil
	})
}

// A process that takes a realtime Query Group over while its Slot is under way - begun by the process before, waiting
// for its period's points - judges that Slot: the group is held at once, its topic read again from the period on, and
// the points that come in after are judged and alert. The process before told to stop or killed is one to it.
func TestARealtimeSlotUnderWayIsJudgedByTheProcessThatTakesItOver(t *testing.T) {
	for name, end := range map[string]func(*realtimeSwitchFull){
		"told to stop": (*realtimeSwitchFull).stop, "killed": (*realtimeSwitchFull).kill,
	} {
		t.Run(name, func(t *testing.T) {
			full := openRealtimeSwitchFull(t, false)
			full.warmPolled(full.onlyGroup())
			group, boundary := full.toRealtime()
			full.realtimeSlot(group, boundary, 90)
			// The next Slot begins and waits: its period is over, and no point of it has come.
			underWay := boundary + 60
			full.clock.Store(underWay + 10)
			full.await("the Slot begins", func() bool { full.slot(); return full.begun(group) == underWay })
			end(full)
			full.takeOver(group)
			if begun := full.begun(group); begun != underWay {
				t.Fatalf("fixture: the Slot begun after the takeover is %d, want %d still under way", begun, underWay)
			}
			full.judgedAfterTakeover(group, boundary, underWay)
		})
	}
}

// Taken over between two Slots there is no Slot under way and no hold kept for the next: the group is held once that
// Slot is begun here, in time to judge it.
func TestARealtimeSlotNotBegunIsJudgedByTheProcessThatTakesItsGroupOver(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	full.warmPolled(full.onlyGroup())
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	full.clock.Store(boundary + 50)
	if begun := full.begun(group); begun != 0 {
		t.Fatalf("fixture: the Slot at %d is under way, want none", begun)
	}
	full.stop()
	full.takeOver(group)
	full.clock.Store(boundary + 61)
	full.judgedAfterTakeover(group, boundary, boundary+60)
}

// Once the Slot under way is judged, a point of the period after it that crosses alerts as it comes in, before that
// period's Slot is begun - the first of the group this process begins - as it would have had the group stayed where it
// was: not a period later, when that Slot is.
func TestAPointThatCrossesAfterATakeoverAlertsAsItComesIn(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	full.warmPolled(full.onlyGroup())
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	underWay := boundary + 60
	full.clock.Store(underWay + 10)
	full.await("the Slot begins", func() bool { full.slot(); return full.begun(group) == underWay })
	full.stop()
	full.takeOver(group)
	full.awaitHeld()
	// Judged before the next Slot: its point is in before the clock is moved to where its period closes - the reader is
	// caught up, so its watermark follows the clock - and the clock stops short of that Slot however long the host takes.
	next := underWay + 60
	full.reader.Load().point(90, (underWay-30)*1000)
	full.clock.Store(underWay + 32)
	full.await("the Slot under way is judged", func() bool {
		if at := full.clock.Load() + 1; at <= next-10 {
			full.clock.Store(at)
		}
		full.slot()
		return full.completed(group, underWay)
	})
	full.clock.Store(next - 5)
	full.reader.Load().point(90, (next-10)*1000)
	full.await("the crossing alerts early", func() bool { return len(full.eventIDsAt(next)) == 1 })
	if begun := full.begun(group); begun != 0 {
		t.Fatalf("the Slot at %d is begun, want the alert ahead of it", begun)
	}
}

// awaitHeld runs the Worker's Slots until it holds the realtime group. The clock stands, short of where a period would
// be read without its points: no Slot ends unread meanwhile.
func (full *realtimeSwitchFull) awaitHeld() {
	full.t.Helper()
	full.await("the second Worker holds the realtime Query Group", func() bool { full.slot(); return full.held() >= 1 && full.reader.Load() != nil })
}

// judgedAfterTakeover has the second Worker hold group and the points of slot's period come in, crossing, and fails the
// case unless the Slot at slot is judged on them: the crossing at boundary and this one are two of five.
func (full *realtimeSwitchFull) judgedAfterTakeover(group execution.QueryGroupIdentity, boundary, slot int64) {
	full.t.Helper()
	full.awaitHeld()
	full.realtimeSlot(group, slot, 90)
	if unjudged := full.unjudged(group, boundary, slot+60); len(unjudged) != 0 {
		full.diagnose()
		full.t.Fatalf("Slots %v left their periods unjudged across the takeover, want none", unjudged)
	}
	if ids := full.eventIDsAt(slot); len(ids) != 1 {
		full.diagnose()
		full.t.Fatalf("the Slot at %d wrote events %v, want one event id: its crossing is the second of two", slot, ids)
	}
}
