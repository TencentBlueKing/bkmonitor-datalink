// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package progress

import (
	"context"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// rangeMissed is, for each Query Group whose expired range this process
// began, what the record kept beside it that a range record leaves out: its
// missed rounds and how the last ones ended. A range is begun and committed
// by one process but for a restart or a handover between the two, whose
// commit finds nothing here and puts nothing back.
type rangeMissed struct {
	mu     sync.Mutex
	groups map[execution.QueryGroupIdentity]rangeHeld
}

type rangeHeld struct {
	first  execution.EvaluationTime
	missed *execution.MissedRounds
	last   *execution.ReaskSummary
}

// of is what was kept for the group's range beginning at first.
func (ranges *rangeMissed) of(group execution.QueryGroupIdentity, first execution.EvaluationTime) (rangeHeld, bool) {
	ranges.mu.Lock()
	defer ranges.mu.Unlock()
	held, found := ranges.groups[group]
	if !found || held.first != first {
		return rangeHeld{}, false
	}
	return held, true
}

func (ranges *rangeMissed) keep(group execution.QueryGroupIdentity, first execution.EvaluationTime, held rangeHeld) {
	ranges.mu.Lock()
	defer ranges.mu.Unlock()
	if ranges.groups == nil {
		ranges.groups = map[execution.QueryGroupIdentity]rangeHeld{}
	}
	held.first = first
	ranges.groups[group] = held
}

func (ranges *rangeMissed) forget(group execution.QueryGroupIdentity) {
	ranges.mu.Lock()
	defer ranges.mu.Unlock()
	delete(ranges.groups, group)
}

// roundsBefore is whether a round after the record's last full one ended
// before the range began: one that may have been missed. The range record
// cannot say whether it was. An unreadable timeline says nothing of it.
func roundsBefore(ctx context.Context, slots ContinuousSlotResolver, record execution.ScheduleProgress, projection execution.ExpiredRangeProjectionV1) bool {
	if record.LastFullSlot == 0 {
		return false
	}
	next, err := slots.NextSlotAfter(ctx, record.Identity.QueryGroup, record.LastFullSlot)
	return err == nil && next < projection.First.Contract.Slot.EvaluationTime
}
