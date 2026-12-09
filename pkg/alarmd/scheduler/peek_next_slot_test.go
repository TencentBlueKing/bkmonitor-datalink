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
)

// The Slot a Runner runs next is its Progress' next Slot; a group with no Progress yet - new to the catalog, its
// Runner not having written one - runs the first Slot its initial frozen schedule holds, as the Runner's first round
// takes it, and is not left waiting for a Progress that its first Slot writes (016 B6). Peeking freezes nothing.
func TestTheSlotARunnerRunsNextIsPeekedWithOrWithoutItsProgress(t *testing.T) {
	end := execution.EvaluationTime(600)
	schedule := schedulerSchedule(t, 60, 120, &end, "snapshot-1", 1)
	for name, test := range map[string]struct {
		load execution.ProgressLoadResult
		want execution.EvaluationTime
	}{
		"its Progress' next Slot":           {foundProgress(240, 180), 240},
		"no Progress: its schedule's first": {missingProgress(), 120},
	} {
		t.Run(name, func(t *testing.T) {
			catalog := &sealingSlotCatalog{fakeSlotCatalog: &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedule}}}
			source := sealingSlotSource(t, catalog, test.load, time.Unix(130, 0))
			next, err := source.PeekNextSlot(context.Background())
			if err != nil || next != test.want {
				t.Fatalf("PeekNextSlot() = %d, %v; want %d", next, err, test.want)
			}
			if catalog.frozen != 0 || catalog.sealed != 0 {
				t.Fatalf("a peek froze %d and sealed %d Slots, want none", catalog.frozen, catalog.sealed)
			}
		})
	}
}
