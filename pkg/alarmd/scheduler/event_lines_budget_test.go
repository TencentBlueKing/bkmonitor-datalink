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
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// budgetedLines is an observer over the log policy a replica builds (newPhaseTwoRuntimeObserver), and a reading of
// field on each line of stage it wrote.
func budgetedLines(t *testing.T) (observability.Observer, func(stage observability.Stage, field string) []any) {
	t.Helper()
	limiter, err := observability.NewScopedLogLimiter(observability.ScopedLogLimiterConfig{Window: time.Minute, MaxEvents: 1, MaxScopes: 64})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := observability.NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	return observability.NewLoggingObserver(observability.New(observability.ComponentRuntime, &buffer), policy),
		func(stage observability.Stage, field string) []any {
			var out []any
			for _, raw := range bytes.Split(buffer.Bytes(), []byte("\n")) {
				var line map[string]any
				if json.Unmarshal(raw, &line) == nil && line["stage"] == string(stage) {
					out = append(out, line[field])
				}
			}
			return out
		}
}

// A cooldown entered and left within the hour is a line each, and each time; extended, while its backend is down, it
// is one an hour.
func TestACooldownsEntryAndExitAreLinesAndItsExtensionsOneAnHour(t *testing.T) {
	now := time.Unix(100, 0)
	observer, lines := budgetedLines(t)
	runner := &Runner{queryGroup: "qg", now: func() time.Time { return now }, flights: &FlightCoordinator{limits: RecoveryLimits{}, observer: observer}}
	runner = runner.WithQueryCooldownStore(newMemoryCooldownStore())
	runner.restoreQueryCooldown(context.Background(), fenceAt(1))
	slot := frozenSlot("qg")
	ran := func(result execution.SlotExecutionResult) {
		slot.Contract.Slot.EvaluationTime++
		now = now.Add(time.Minute)
		result.Completed = true
		runner.recordQueryAvailability(context.Background(), slot, execution.OperationNormal, result, 60, runner.queryCooldownDecidedBy(execution.OperationNormal))
	}
	for range 2 {
		for range unavailableThreshold + 3 {
			ran(execution.SlotExecutionResult{QueryAvailability: execution.QueryAvailabilityUnavailable, QueryUnavailableReason: contract.ReasonQueryUnavailable})
		}
		ran(execution.SlotExecutionResult{QueryAvailability: execution.QueryAvailabilityAvailable})
	}
	var got []any
	for _, facts := range lines(observability.StageQueryCooldown, "query_cooldown") {
		got = append(got, facts.(map[string]any)["event"])
	}
	if want := []any{QueryCooldownEntered, QueryCooldownExtended, QueryCooldownRecovered,
		QueryCooldownReentered, QueryCooldownRecovered}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lines %v, want %v", got, want)
	}
}

// A cursor moved past Slots is a line each time; a move the store does not apply is tried again each round, one an
// hour.
func TestACursorMovedPastSlotsIsALineEachTimeAndOneNotAppliedOneAnHour(t *testing.T) {
	observer, lines := budgetedLines(t)
	source := &ProductionSlotSource{queryGroup: "qg", observer: observer}
	for _, status := range []execution.ProgressCommitStatus{execution.ProgressRetryableIO, execution.ProgressRetryableIO, execution.ProgressCommitted,
		execution.ProgressRetryableIO, execution.ProgressCommitted} {
		source.observeCursorAdvance(context.Background(), execution.ProgressSkipPrunedRequest{ExpectedNextSlot: 60, ResumeAt: 600},
			execution.ProgressSkipResult{Status: status}, nil, 0)
	}
	if got := lines(observability.StageScheduleCursorAdvanced, "result"); !reflect.DeepEqual(got, []any{"retrying", "success", "success"}) {
		t.Fatalf("lines %v, want both moves and one not applied", got)
	}
}

// A Slot sent to replay for its lateness is followed by the next for as long as the query stays slow: one line an
// hour, however many Slots.
func TestSlotsDivertedForTheirLatenessAreALineAnHour(t *testing.T) {
	source, _ := divertSource(t, divertLimits(5*time.Second))
	observer, lines := budgetedLines(t)
	source.observer = observer
	for _, late := range []int64{0, 0, 60, 120} {
		at := divertSlot + execution.EvaluationTime(late)
		deadline := divertDeadline + late*1000
		if diverted, _ := source.divertShortOfTime(context.Background(), at, deadline, time.UnixMilli(deadline-1500), time.Time{}, false); !diverted {
			t.Fatalf("Slot %d not diverted", at)
		}
	}
	if got := lines(observability.StageSlotDiverted, "evaluation_time"); !reflect.DeepEqual(got, []any{float64(divertSlot)}) {
		t.Fatalf("lines of Slots %v, want the first alone", got)
	}
}
