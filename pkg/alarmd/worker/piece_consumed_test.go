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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Slot that applied a piece's Plan commits, with its Progress, what it says of its Plans' sources: the frozen
// activation's sourced Plans, and the Plan as consumed - its own marker newer than its sources, there was nothing for
// it to carry. A Slot whose frozen Plans named no sourced set commits nothing of sources.
func TestASlotCommitsWhichOfItsPlansConsumedTheirSources(t *testing.T) {
	for name, sourced := range map[string]bool{"named": true, "not named": false} {
		t.Run(name, func(t *testing.T) {
			fixture := newFixture(t, true, "")
			var plan execution.PlanSourcesFrom
			fixture.ports.shapeHeader = func(header *execution.InternalExecutionHeader) {
				due := &header.DuePlans[0]
				due.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before"}}},
					Since: due.StateApplyEpoch, From: 600}
				plan = execution.PlanSourcesFrom{Plan: due.Key(), From: 600}
				if sourced {
					header.Sourced = &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{plan}}
				}
			}
			result, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if err != nil || !result.Completed {
				t.Fatalf("Execute() = (%+v, %v), want completed", result, err)
			}
			got := fixture.ports.lastProgress.Completion.Sources
			if !sourced {
				if got != nil {
					t.Fatalf("the Slot committed %+v of sources, want nothing", got)
				}
				return
			}
			want := &execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{plan}, Consumed: []execution.PlanSourcesFrom{plan}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the Slot committed %+v of sources, want %+v", got, want)
			}
		})
	}
}
