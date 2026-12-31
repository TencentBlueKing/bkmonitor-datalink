// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A round read in slices some of which were not answered whole says how many
// of how many on its object's row, and its sentence says part of it was
// read, not that nothing answered. The next round read whole ends it; one no
// slice of which was answered keeps the check's own sentence.
func TestARowSaysHowManyOfItsSlicesWereReadShort(t *testing.T) {
	at := &clock{at: now}
	tracker := newTracker(t, at)
	round := func(slices, short uint64) {
		observed := completion("qg-large", "COMPLETED_WITH_UNAVAILABLE", "128")
		observed.ProgressCompletionCause, observed.ProgressCompletionReason = "PRIMARY_INPUT_UNAVAILABLE", "QUERY_TIMEOUT"
		observed.Component, observed.Stage = observability.ComponentScheduler, observability.StageSlotCompleted
		observed.Trace.EvaluationTime = at.at.Unix()
		observed.SlotBudgetUsage = &observability.SlotBudgetUsageFacts{InputSlices: slices, InputSlicesShort: short}
		tracker.Observe(context.Background(), observed)
		at.at = at.at.Add(time.Minute)
	}
	row := func() Anomaly {
		t.Helper()
		rows := anyColumn(tracker)
		if len(rows) != 1 {
			t.Fatalf("rows %+v, want the one object", rows)
		}
		return rows[0]
	}
	for range DefaultDegradedRounds {
		round(97, 3)
	}
	got := row()
	if got.PartialRead == nil || got.PartialRead.Slices != 97 || got.PartialRead.ShortSlices != 3 || got.PartialRead.Slot != at.at.Add(-time.Minute).Unix() {
		t.Fatalf("partial read %+v, want 3 slices short of 97 at the latest round", got.PartialRead)
	}
	sentence, facts, given := factSentence(CheckBackendNotAnswering, got, at.at)
	if !given || facts == nil || facts.PartialRead == nil || !strings.Contains(sentence, "分 97 片查询，3 片没有读全") {
		t.Fatalf("sentence %q facts %+v, want it to say 3 slices of 97 were short", sentence, facts)
	}
	round(97, 97)
	if sentence, _, given := factSentence(CheckBackendNotAnswering, row(), at.at); given {
		t.Fatalf("no slice answered: sentence %q, want the check's own", sentence)
	}
	round(97, 0)
	if got := row(); got.PartialRead != nil {
		t.Fatalf("after a round read whole: partial read %+v, want none", got.PartialRead)
	}
}
