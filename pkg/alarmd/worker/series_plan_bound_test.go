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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// A group's series bound is read off its Slots that ran whole: a success sets
// it from its own highs, (S/2 − State's highest) / (input's highest ÷ series ×
// Plans); a Slot that ended degraded, or was given up as GAP_SKIPPED, leaves
// it where it was (016 B9 3).
func TestASeriesBoundIsReadOffTheSlotsThatRanWholeOnly(t *testing.T) {
	ctx := context.Background()
	group := slotRequest(execution.OperationNormal).Contract.Slot.QueryGroup

	// An activation that changed under the Slot: retried, then ended
	// degraded on a partial gap.
	fixture := newFixture(t, true, "")
	before := worker.SeriesPlanBound(fixture.coordinator, group)
	fixture.ports.activationChangeAt = 2
	fixture.ports.persistActivatedGaps = true
	if _, err := fixture.coordinator.Execute(ctx, slotRequest(execution.OperationNormal)); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.coordinator.Execute(ctx, slotRequest(execution.OperationNormal))
	if err != nil || result.Result != observability.ResultDegraded {
		t.Fatalf("second Execute() result=%+v error=%v, want the Slot ended degraded", result, err)
	}
	if got := worker.SeriesPlanBound(fixture.coordinator, group); got != before {
		t.Fatalf("a degraded Slot moved the bound from %d to %d", before, got)
	}

	// Given up as GAP_SKIPPED.
	skipped := newQueryFreeFixture(t, []execution.PlanActivationResult{activePlanResult("state-v2", 2)})
	skipped.ports.finalization.Mode = execution.FinalizationGapSkipped
	skipped.ports.finalization.ReasonCode = execution.ReasonCode(contract.ReasonGapSkipped)
	before = worker.SeriesPlanBound(skipped.coordinator, group)
	if result, err := skipped.coordinator.Execute(ctx, slotRequest(execution.OperationReplay)); err != nil ||
		result.CompletionKind != execution.CompletionGapSkipped {
		t.Fatalf("Execute() result=%+v error=%v, want GAP_SKIPPED", result, err)
	}
	if got := worker.SeriesPlanBound(skipped.coordinator, group); got != before {
		t.Fatalf("a GAP_SKIPPED Slot moved the bound from %d to %d", before, got)
	}

	// Completed degraded through the Slot's last exit: its query unavailable.
	unready := newFixture(t, false, "")
	before = worker.SeriesPlanBound(unready.coordinator, group)
	if result, err := unready.coordinator.Execute(ctx, slotRequest(execution.OperationNormal)); err != nil || !result.Completed ||
		result.Result != observability.ResultDegraded {
		t.Fatalf("Execute() result=%+v error=%v, want the Slot completed degraded", result, err)
	}
	if got := worker.SeriesPlanBound(unready.coordinator, group); got != before {
		t.Fatalf("a Slot completed degraded moved the bound from %d to %d", before, got)
	}

	// A success.
	fixture = newFixtureWithBudget(t, worker.ProvisionalBudget{
		MaxSeries: 100, MaxRetainedBytes: 4 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10})
	fixture.ports.reverseStateReceipts = true
	fixture.ports.querySeriesBytes = []uint64{50 << 10, 50 << 10, 50 << 10, 50 << 10}
	before = worker.SeriesPlanBound(fixture.coordinator, group)
	result, err = fixture.coordinator.Execute(ctx, slotRequest(execution.OperationNormal))
	if err != nil || result.Result != observability.ResultSuccess {
		t.Fatalf("Execute() result=%+v error=%v, want a success", result, err)
	}
	usage := result.Usage
	if usage.Series == 0 || usage.RetainedInputPeakBytes == 0 || usage.RetainedShareBytes == 0 {
		t.Fatalf("the success reports series %d, input high %d, share %d: nothing to read a bound off", usage.Series,
			usage.RetainedInputPeakBytes, usage.RetainedShareBytes)
	}
	perSeriesPlan := (usage.RetainedInputPeakBytes + usage.Series - 1) / usage.Series
	want := uint64(0)
	if half := usage.RetainedShareBytes / 2; usage.RetainedStatePeakBytes < half {
		want = (half - usage.RetainedStatePeakBytes) / perSeriesPlan
	}
	if got := worker.SeriesPlanBound(fixture.coordinator, group); got != want || got == before {
		t.Fatalf("after a success of %d series × Plans, input high %d, State high %d, share %d: bound %d (before %d), want %d",
			usage.Series, usage.RetainedInputPeakBytes, usage.RetainedStatePeakBytes, usage.RetainedShareBytes, got, before, want)
	}
}
