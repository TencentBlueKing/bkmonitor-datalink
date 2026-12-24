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
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// skipEvery skips every due Plan of a Slot for a salt switchover.
type skipEvery struct{}

func (skipEvery) PlanSkips(_ context.Context, _ execution.EvaluationTime, frozen access.FrozenPlan, _ bool,
) map[execution.PlanIdentity]execution.ReasonCode {
	skips := map[execution.PlanIdentity]execution.ReasonCode{}
	for _, due := range frozen.DuePlans {
		skips[due.Identity] = execution.ReasonCode(contract.ReasonSaltSwitchover)
	}
	return skips
}

// A realtime Slot reads its period's points as the input stream carried them, which no salt switchover of VM's
// biases (016 section 5.7): the polled source's skips do not reach it, and its period is delivered whole.
func TestARealtimeSlotIsReadWhateverThePolledSourceSkips(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress,
		Channels: everEffective(), Now: clockAt(periodStart + 91), Access: access.Config{PlanSkips: skipEvery{}}})
	if err != nil {
		t.Fatal(err)
	}
	consumer := &recordingConsumer{}
	completion, err := source.Execute(context.Background(), normalRead(contractRef), consumer)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(completion.PhysicalQueries) != 1 || completion.PhysicalQueries[0].Completeness != execution.CompletenessFull ||
		len(consumer.batches) != 1 {
		t.Fatalf("%+v with %d batches, want the period delivered whole", completion.PhysicalQueries, len(consumer.batches))
	}
	for _, binding := range completion.CompletionBindings {
		if binding.ReasonCode == execution.ReasonCode(contract.ReasonSaltSwitchover) {
			t.Fatalf("binding %+v skipped for a salt switchover", binding)
		}
	}
}
