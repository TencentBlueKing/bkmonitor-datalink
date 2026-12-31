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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/memoryline"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
)

// wireLeaderFleetStore installs everything a process that may run the Leader's rounds reads from, or meters on, the
// fleet store, once it is open. Every assembly that may lead calls it - a control process of its own
// (openProductionControlRoleBundle), and a process with the Worker role, every role in one or a Worker that leads for
// want of a control process (openProductionPhaseTwoBundleAssembly) - so none is assembled without one of them, as the
// one-process assembly once was without the series-plan readings and split no realtime group:
//   - the store's own meters, and the memory line's count of the views an operator reads from it;
//   - each realtime group's series-plan reading from its current owner, read by the source round (016 B9 section 11,
//     3c);
//   - the lookback planning on the Workers' late lists, preferred where the process is the preferred candidate.
func wireLeaderFleetStore(core *phaseTwoCoreResources, owner *productionPhaseTwoOwnership, store *fleet.RedisStore, preferred bool,
	recorder *metric.Recorder, observationMemory *memoryline.Line,
) {
	store.Meter(recorder)
	operatorFleetLoads(store, observationMemory)
	core.RealtimeInput.withSeriesPlans(store, core.ReadyWorkers.currentOwners, recorder.ObserveRealtimeSeriesPlanRead)
	owner.WithLookbackPlanner(store, preferred, recorder)
}
