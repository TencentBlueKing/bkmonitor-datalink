// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func TestOnlyUnsplitRealtimeMayRepairRegistration(t *testing.T) {
	plan := execution.DuePlan{RealtimeItem: &contract.RealtimeItemKey{}}
	events := make([]contract.TriggerEventV1, 1)
	for _, want := range []bool{true, false, false, false} {
		prepareTriggerEvents(plan, events)
		if events[0].UnsplitRealtime != want {
			t.Fatalf("unexpected release evidence for %+v", plan)
		}
		if !plan.Shard.IsZero() {
			plan.Shard = execution.ShardRef{}
			plan.ShardSources = &execution.ShardSourceLevels{}
		} else if plan.ShardSources != nil {
			plan = execution.DuePlan{}
		} else {
			plan.Shard = execution.SeriesHashShard(0, 2)
		}
	}
}
