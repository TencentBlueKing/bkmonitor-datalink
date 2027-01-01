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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// lapseProcess ends what a killed process of every role left on the store's clock beside its Query Groups' leases: its
// worker session and the Leader's place.
func (full *realtimeSwitchFull) lapseProcess(workerID string) {
	full.t.Helper()
	full.lapseIdentity(ownership.WorkerSessionIdentity(workerID), "session")
	full.lapseIdentity(ownership.ControlLeaderIdentity, "ownership")
}

// lapseIdentity ends one identity's hold on the store's clock.
func (full *realtimeSwitchFull) lapseIdentity(identity execution.QueryGroupIdentity, record string) {
	full.t.Helper()
	key := productionPhaseTwoPrefix(full.cfg.Redis.StatePrefix, "ownership") + ":{" + ownership.ControlHashTag(identity) + "}:" + record
	if held, err := full.redis.HExists(context.Background(), key, "deadline_ms").Result(); err != nil || !held {
		full.t.Fatalf("fixture: %s held %t, %v", key, held, err)
	}
	if err := full.redis.HSet(context.Background(), key, "deadline_ms", 1).Err(); err != nil {
		full.t.Fatal(err)
	}
}

// The Leader's rounds that find no worker ready leave a REAL_TIME item in the Query Group it is read in process in, so
// the worker that is ready next judges the first period nobody judged and each after it: the crossing before the kill
// and the one after are two of five. The only Worker killed beside a Control process that goes on with its rounds, and
// the one process of a deployment killed and started again in its place, whose first round comes before it is ready
// itself.
func TestARealtimeItemRunsOnAfterATimeWithNoWorkerReady(t *testing.T) {
	for name, everyRole := range map[string]bool{"the only Worker": false, "the one process of every role": true} {
		t.Run(name, func(t *testing.T) {
			full := openRealtimeSwitchFullOver(t, false, switchStrategyDocument(t),
				realtimeSwitchSeries{hosts: []string{switchHost}, everyRole: everyRole})
			full.warmPolled(full.onlyGroup())
			group, boundary := full.toRealtime()
			full.realtimeSlot(group, boundary, 90)
			id := full.worker.dependencies.Config.PhaseTwo.Worker.ID
			full.kill()
			if everyRole {
				full.lapseProcess(id)
				full.openWorker(id)
				full.worker.mu.RLock()
				leading := full.worker.controlLeader
				full.worker.mu.RUnlock()
				if !leading {
					t.Fatal("fixture: the process started again does not lead, want its first round run before it is ready itself")
				}
			} else {
				for range 3 {
					if err := full.control.refreshAndReconcile(context.Background(), true); err != nil {
						t.Fatal(err)
					}
				}
			}
			if now := full.realtimeGroup(); now != group {
				t.Fatalf("with no worker ready the item is read in process in %s, want %s still", now, group)
			}
			if everyRole {
				full.await("the process takes the realtime Query Group back", func() bool {
					full.rounds()
					full.lapse(group)
					full.worker.mu.RLock()
					defer full.worker.mu.RUnlock()
					return full.worker.runners[group] != nil
				})
			} else {
				full.takeOver(group)
			}
			full.clock.Store(max(full.clock.Load(), boundary+61))
			full.judgedAfterTakeover(group, boundary, boundary+60)
			// Crossing as well: one of five periods judged that does not is told as the window warming up.
			full.realtimeSlot(group, boundary+120, 90)
			if unjudged := full.unjudged(group, boundary, boundary+180); len(unjudged) != 0 {
				full.diagnose()
				t.Fatalf("Slots %v left their periods unjudged, want none", unjudged)
			}
		})
	}
}
