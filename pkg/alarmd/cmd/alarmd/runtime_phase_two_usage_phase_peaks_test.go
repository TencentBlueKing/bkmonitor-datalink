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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The completion line carries the input's and the State's own highest the
// Slot reported, beside their shares at its peak: each its own value, so a
// line that carried one under the other's name, or the share for the highest,
// is told apart (016 B9 3).
func TestTheCompletionLineCarriesEachPhasesOwnHighest(t *testing.T) {
	facts := slotBudgetUsageFacts(execution.SlotBudgetUsage{RetainedBytes: 900, RetainedInputBytes: 300,
		RetainedStateBytes: 500, RetainedOutputBytes: 100, RetainedInputPeakBytes: 700, RetainedStatePeakBytes: 650})
	if facts == nil {
		t.Fatal("a usage with retained bytes carries no facts")
	}
	if facts.RetainedInputPeakBytes != 700 || facts.RetainedStatePeakBytes != 650 {
		t.Fatalf("the line's highs input %d State %d, want the Slot's 700 and 650", facts.RetainedInputPeakBytes,
			facts.RetainedStatePeakBytes)
	}
	if facts.RetainedInputBytes != 300 || facts.RetainedStateBytes != 500 {
		t.Fatalf("the line's shares at the peak input %d State %d, want 300 and 500 beside the highs",
			facts.RetainedInputBytes, facts.RetainedStateBytes)
	}
}
