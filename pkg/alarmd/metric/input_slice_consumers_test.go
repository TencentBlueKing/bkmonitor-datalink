// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A completed Slot read in slices side by side is counted once, under where
// its number of consumers came from - the process's cores, the share's room,
// or set for a measurement (observability.InputSliceConsumersFromSources) -
// so how many Slots the room lowered it for is read without the completion
// lines, which are written at a bounded rate. A Slot that never chose one,
// and a source outside the set, count nothing; every source reads zero
// before any Slot completes.
func TestASideBySideSlotIsCountedUnderWhereItsConsumersCameFrom(t *testing.T) {
	recorder := NewRecorder(BuildInfo{Version: "0.7.9999", Commit: "0123456789abcdef", SchemaVersion: "v3"})
	const family = "alarmd_worker_input_slice_consumers_total"
	for _, from := range observability.InputSliceConsumersFromSources {
		if samples := redisSamples(t, recorder, family, map[string]string{"from": from}); len(samples) != 1 ||
			samples[0].GetCounter().GetValue() != 0 {
			t.Fatalf("from %q: %d samples before any Slot, want one cell at zero", from, len(samples))
		}
	}
	complete := func(consumers uint64, from string) {
		recorder.Observe(context.Background(), observability.Observation{
			Component: observability.ComponentScheduler, Stage: observability.StageSlotCompleted,
			Result: observability.ResultSuccess,
			SlotBudgetUsage: &observability.SlotBudgetUsageFacts{InputSlices: 6, InputSliceConsumers: consumers,
				InputSliceConsumersFrom: from},
		})
	}
	complete(0, "")
	complete(2, observability.InputSliceConsumersFromCores)
	complete(1, observability.InputSliceConsumersFromRoom)
	complete(1, observability.InputSliceConsumersFromRoom)
	complete(3, observability.InputSliceConsumersFromForced)
	complete(2, "elsewhere")
	for from, want := range map[string]float64{observability.InputSliceConsumersFromCores: 1,
		observability.InputSliceConsumersFromRoom: 2, observability.InputSliceConsumersFromForced: 1} {
		if got := redisCounterSum(t, recorder, family, map[string]string{"from": from}); got != want {
			t.Fatalf("from %q = %v, want %v", from, got, want)
		}
	}
	if got := redisCounterSum(t, recorder, family, nil); got != 4 {
		t.Fatalf("all sources = %v, want 4: a Slot without a source, or one outside the set, counted", got)
	}
}
