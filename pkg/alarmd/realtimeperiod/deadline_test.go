// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A realtime Slot is due no earlier than its period closes by the clock and
// the judgement after it: a Slot T of a realtime item with query delay d
// reads [T-d-60, T-d), the window the control plane freezes its primary
// requirement with (controlplane catalog's -QueryDelaySeconds - interval),
// is due at T plus the realtime deadline offset, and that is at least the
// downstream reserve (5 s) and 20 s to deliver and evaluate past the latest
// its period closes - for no delay, the latest of them, and for the delays
// an item may set, every one a multiple of the period. A deadline moved
// back to one period, or a window moved later, fails here.
func TestARealtimeSlotIsDueAfterItsPeriodClosesByTheClock(t *testing.T) {
	const judgement = 25 * time.Second
	evaluation := time.Unix(1_788_000_120, 0)
	due := evaluation.Add(time.Duration(execution.RealtimeCompletionDeadlineOffsetSeconds) * time.Second)
	for _, delay := range []int64{0, 60, 120} {
		periodStart := evaluation.Unix() - delay - execution.RealtimePeriodSeconds
		closing := realtimeperiod.PeriodClosing(nil, false, periodStart, evaluation)
		if left := due.Sub(closing.ByClock); left < judgement {
			t.Fatalf("delay %d s: a realtime Slot is due %s after its period closes by the clock at %s, want at least %s",
				delay, left, closing.ByClock.UTC().Format(time.RFC3339), judgement)
		}
	}
}
