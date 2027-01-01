// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

const (
	// stayingItem and leavingItem are the two strategies' items as the channel applies them.
	stayingItem = `{"strategy_id":101,"item_id":11,"query_md5":"g1-full-query-md5"}`
	leavingItem = `{"strategy_id":102,"item_id":12,"query_md5":"g1-full-query-md5"}`
	// contentChangeAfter is how long after a cutover its content change takes effect: a lease of 30 seconds renewed
	// at the cutover, and the margin.
	contentChangeAfter = 35
	// endsWithin is how long after its evaluation time a period's Slot ends: a point a minute, twenty seconds into it,
	// moves the topic's watermark past the period's end and the lateness with the next period's point, eighty seconds
	// after the evaluation time; and a few steps.
	endsWithin = 100
)

// realtimeSharedStrategy is the full-flow fixture strategy as a REAL_TIME item over 80 alerting on one period.
func realtimeSharedStrategy(t *testing.T, id int) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	document["id"] = id
	document["items"].([]any)[0].(map[string]any)["id"] = id - 90
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// realtimeMinutes runs the pipeline on the case's clock five seconds at a time: a point twenty seconds into each
// minute as its time comes, on a topic whose watermark follows its points, the Leader's and the Worker's rounds every
// thirty seconds, and the Worker's due Query Groups at each step. A content change
// pending on the group's record takes effect contentChangeAfter seconds of that clock after its cutover: the record
// is written on Redis's own clock, which the case's leaves behind.
type realtimeMinutes struct {
	*realtimeSwitchFull
	group execution.QueryGroupIdentity
	dueAt int64
	// ended is when each of the group's Slots was first seen ended, on the case's clock.
	ended map[int64]int64
	// said are the rounds' errors already on the case's log.
	said map[string]bool
}

func (minutes *realtimeMinutes) until(end int64) {
	minutes.t.Helper()
	for minutes.clock.Load() < end {
		at := minutes.clock.Add(5)
		if reader := minutes.reader.Load(); reader != nil && at%60 == 20 {
			reader.fallBehind()
			reader.point(90, at*1000)
		}
		minutes.changeDue(at)
		if at%30 == 0 {
			minutes.rounds()
		}
		minutes.runDue()
		for slot := range minutes.endings() {
			if _, seen := minutes.ended[slot]; !seen {
				minutes.ended[slot] = at
			}
		}
	}
}

// runDue runs each of the Worker's Query Groups that is due at the clock as it is. The scheduler's own pass waits on
// the wall clock for a group due soon, which the case's clock does not follow.
func (minutes *realtimeMinutes) runDue() {
	minutes.t.Helper()
	ctx := context.Background()
	settleExecutableViewBestEffort(ctx, minutes.worker, 300*time.Millisecond)
	minutes.worker.mu.RLock()
	runners := maps.Clone(minutes.worker.runners)
	minutes.worker.mu.RUnlock()
	for group, lifecycle := range runners {
		runner, under := lifecycle.runner, realtimeruntime.WithLifecycle(ctx, lifecycle.realtime)
		for round := 0; round < 4 && !runner.NextReadyAt().After(time.Unix(minutes.clock.Load(), 0)); round++ {
			_, attempted, err := runner.RunOne(under)
			if err != nil && !minutes.said[err.Error()] {
				minutes.said[err.Error()] = true
				minutes.t.Logf("round of %.8s at %d: %v", group, minutes.clock.Load(), err)
			}
			if err != nil || !attempted {
				break
			}
		}
	}
}

// changeDue has the change pending on the group's record, if one is, due as far off on Redis's clock as it is on the
// case's.
func (minutes *realtimeMinutes) changeDue(at int64) {
	minutes.t.Helper()
	ctx := context.Background()
	key := ownershipOf(minutes.t, minutes.worker).dependencies.Store.(*ownership.RedisStore).AssignmentKey(minutes.group)
	pending, err := minutes.redis.HExists(ctx, key, "pending_content_scope").Result()
	if err != nil {
		minutes.t.Fatal(err)
	}
	if !pending {
		return
	}
	server, err := minutes.redis.Time(ctx).Result()
	if err != nil {
		minutes.t.Fatal(err)
	}
	due := server.Add(time.Duration(minutes.dueAt-at) * time.Second)
	if err := minutes.redis.HSet(ctx, key, "effective_at_ms", strconv.FormatInt(due.UnixMilli(), 10)).Err(); err != nil {
		minutes.t.Fatal(err)
	}
}

// endings is how each of the group's Slots ended.
func (minutes *realtimeMinutes) endings() map[int64]string {
	minutes.linesMu.Lock()
	defer minutes.linesMu.Unlock()
	endings := map[int64]string{}
	for _, line := range minutes.lines {
		if line.Trace.QueryGroupKey == string(minutes.group) && line.Stage == observability.StageSlotCompleted &&
			line.Result != "retrying" && line.SlotCompletionKind != "" {
			endings[line.Trace.EvaluationTime] = line.SlotCompletionKind + "/" + string(line.ReasonCode)
		}
	}
	return endings
}

// publish has the source hold the strategies given and the channel apply the items given, at the clock as it is, and
// runs the rounds that cut the schedule over.
func (minutes *realtimeMinutes) publish(ids []int64, applied string) {
	minutes.t.Helper()
	publishStrategyIDs(minutes.t, context.Background(), minutes.redis, ids)
	minutes.channelOf(applied, 1700000000)
	minutes.dueAt = minutes.clock.Load() + contentChangeAfter
	for round := 0; round < 3; round++ {
		minutes.rounds()
	}
	minutes.changeDue(minutes.clock.Load())
}

func (minutes *realtimeMinutes) planAdded() float64 {
	return counterValue(minutes.t, minutes.metrics, "alarmd_realtime_partial_periods_total",
		map[string]string{"reason": realtimeperiod.PeriodPartialPlanAdded})
}

func (minutes *realtimeMinutes) wrote(slot int64, strategy string) bool {
	minutes.sink.mu.Lock()
	defer minutes.sink.mu.Unlock()
	for _, event := range minutes.sink.events {
		if event.EvaluationTime == slot && event.PlanRef.StrategyID == strategy {
			return true
		}
	}
	return false
}

// A strategy of a realtime Query Group is disabled and enabled again, twice, under a lease of the length a deployment
// gives it. Enabled, it is read polled in a group of its own until the channel applies its item, and then comes back
// at a cutover. At every cutover the strategy that stayed has each period's Slot ended on time and its event
// written; the one that came back reads its first two periods partial (plan_added), the period it came back in and
// the one open as the group was held for it, and from the third on the group's periods are read whole.
func TestAStrategyBackInItsRealtimeGroupReadsTwoPeriodsPartialAndStallsNone(t *testing.T) {
	full := openRealtimeSwitchFullOver(t, true, realtimeSharedStrategy(t, 101), realtimeSwitchSeries{hosts: []string{switchHost},
		opened: func(bundle *phaseTwoWorkerBundle) { shortQueryGroupLease(t, bundle) }, external: askingTheLease})
	ctx := context.Background()
	full.polled.Store(float64(90))
	if err := full.redis.Set(ctx, "alarm-config.strategy_102", realtimeSharedStrategy(t, 102), 0).Err(); err != nil {
		t.Fatal(err)
	}
	minutes := &realtimeMinutes{realtimeSwitchFull: full, ended: map[int64]int64{}, said: map[string]bool{}}
	publishStrategyIDs(t, ctx, full.redis, []int64{101, 102})
	full.channelOf(stayingItem+","+leavingItem, 1700000000)
	for round := 0; round < 3; round++ {
		full.rounds()
	}
	minutes.group = full.realtimeGroup()
	start := full.clock.Load()
	start -= start % 60
	minutes.until(start + 5*60 + 15)
	for cycle := 0; cycle < 2; cycle++ {
		// Disabled fifteen seconds into a minute, before the period that ended with it is read.
		left := full.clock.Load()
		minutes.publish([]int64{101}, stayingItem)
		minutes.until(left + 3*60)
		minutes.publish([]int64{101, 102}, stayingItem) // enabled, its item not applied yet
		minutes.until(left + 5*60)
		added, back := minutes.planAdded(), full.clock.Load()
		minutes.publish([]int64{101, 102}, stayingItem+","+leavingItem)
		if group := full.realtimeGroup(); group != minutes.group {
			t.Fatalf("back in Query Group %s, want the one it left, %s", group, minutes.group)
		}
		minutes.until(back + 6*60)
		endings, first := minutes.endings(), back-back%60+60
		if got := minutes.planAdded() - added; got != 2 {
			t.Errorf("cycle %d: plan_added rose by %v once strategy 102 was back, want 2; endings %v", cycle, got, endings)
		}
		for slot := left - left%60; slot <= back+4*60; slot += 60 {
			onTime := slot + endsWithin
			if at, ended := minutes.ended[slot]; !ended || at > onTime {
				t.Errorf("cycle %d: Slot %d (left %d, back %d) ended %q at %d, want by %d", cycle, slot, left, back, endings[slot], at, onTime)
			}
			if !minutes.wrote(slot, "101") {
				t.Errorf("cycle %d: strategy 101 wrote no event for Slot %d, which ended %q", cycle, slot, endings[slot])
			}
		}
		for slot := first + 2*60; slot <= back+4*60; slot += 60 {
			if endings[slot] != fullEnding || !minutes.wrote(slot, "102") {
				t.Errorf("cycle %d: Slot %d, past the two partial ones from %d, ended %q, 102's event written: %t; want it whole with its event",
					cycle, slot, first, endings[slot], minutes.wrote(slot, "102"))
			}
		}
		t.Logf("cycle %d: left %d back %d plan_added +%v endings %v seen ended %v", cycle, left, back, minutes.planAdded()-added, endings, minutes.ended)
	}
	if t.Failed() {
		full.diagnose()
	}
}
