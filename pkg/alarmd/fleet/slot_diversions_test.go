// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Query Group is one that keeps being diverted from its third round in a row on. What a slow Query Group writes in
// between is no break: a round's wait for its data before it is diverted, the replays' completions, a round past its
// deadline replayed as backlog, one given up and one that lost its read. A round read in its place ends it, whatever its
// Levels then say, and so does leaving this replica; one diverted for a takeover is none.
func TestTheQueryGroupsThatKeepBeingDivertedAreCounted(t *testing.T) {
	tracker := newTracker(t, &clock{at: time.Unix(10_000, 0)})
	observe := func(queryGroup string, slot int64, observation observability.Observation) {
		observation.Component, observation.Trace = observability.ComponentScheduler, observability.TraceFields{QueryGroupKey: queryGroup, EvaluationTime: slot}
		tracker.Observe(context.Background(), observation)
	}
	completed := func(queryGroup string, slot int64, operation model.Operation, kind model.CompletionKind) {
		observe(queryGroup, slot, observability.Observation{Stage: observability.StageSlotCompleted, Result: observability.ResultSuccess,
			Operation: observability.Operation(operation), SlotCompletionKind: string(kind)})
	}
	waited := func(queryGroup string, slot int64) {
		observe(queryGroup, slot, observability.Observation{Stage: observability.StageSlotCompleted, Result: observability.ResultRetrying,
			Operation: observability.OperationNormal, ReasonCode: observability.ReasonCode(contract.ReasonQueryNotReady)})
	}
	onTime := func(queryGroup string, slot int64) {
		waited(queryGroup, slot)
		completed(queryGroup, slot, model.OperationNormal, model.CompletionFull)
	}
	replayed := func(queryGroup string, slot int64, stage observability.Stage) {
		waited(queryGroup, slot)
		observe(queryGroup, slot, observability.Observation{Stage: stage, Result: observability.ResultSuccess})
		completed(queryGroup, slot, model.OperationReplay, model.CompletionFull)
	}
	want := func(when string, diverting int) {
		t.Helper()
		if got := tracker.SlotsDiverting(); got != diverting {
			t.Fatalf("%s: %d Query Groups diverting, want %d", when, got, diverting)
		}
	}
	const late, takeover = observability.StageSlotDiverted, observability.StageReplayTakeover
	for _, queryGroup := range []string{"slow", "slower", "slowest", "taken over", "on time"} {
		onTime(queryGroup, 60)
	}
	for slot := int64(120); slot <= 180; slot += 60 {
		replayed("slow", slot, late)
		replayed("slower", slot, late)
		replayed("taken over", slot, takeover)
		onTime("on time", slot)
	}
	replayed("slowest", 120, late)
	completed("slowest", 180, model.OperationReplay, model.CompletionFull)
	replayed("slowest", 240, late)
	completed("slowest", 300, model.OperationNormal, model.CompletionGapSkipped)
	want("two rounds in a row", 0)
	replayed("slow", 240, late)
	replayed("slower", 240, late)
	replayed("taken over", 240, takeover)
	want("three rounds in a row", 2)
	replayed("slowest", 360, late)
	want("three with a backlog replay and a round given up between", 3)
	onTime("slow", 300)
	want("one read in its round", 2)
	replayed("slow", 360, late)
	replayed("slow", 420, late)
	want("two after a round on time", 2)
	observe("slow", 480, observability.Observation{Stage: observability.StageSlotCompleted, Result: observability.ResultDegraded,
		Operation: observability.OperationNormal, SlotCompletionKind: string(model.CompletionUnavailable),
		QueryBudget: &observability.QueryBudgetFacts{}})
	want("two and a round that lost its read", 2)
	replayed("slow", 540, late)
	want("three with a round that lost its read between", 3)
	completed("slower", 300, model.OperationNormal, model.CompletionUnavailable)
	want("one read in its round whose Level is unknown", 2)
	replayed("slower", 360, late)
	replayed("slower", 420, late)
	replayed("slower", 480, late)
	want("three after it", 3)
	tracker.Forget(map[string]struct{}{"slow": {}, "slowest": {}, "on time": {}})
	want("one moved away", 2)
}
