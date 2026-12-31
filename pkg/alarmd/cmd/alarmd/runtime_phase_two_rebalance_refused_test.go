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
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// The candidates a round refused are on the rebalance line and the fleet
// page by reason, and the line is marked changed only when the reasons are
// not the previous round's: the first-hour hold starting, going on, giving
// way to the landings, ending.
func TestTheRefusedCandidatesAreOnTheLineAndThePageAndMarkedWhenTheyChange(t *testing.T) {
	var lines []observability.RebalanceFacts
	runtime := &productionPhaseTwoOwnership{dependencies: productionPhaseTwoOwnershipDependencies{Observer: observability.ObserverFunc(
		func(_ context.Context, observation observability.Observation) {
			if observation.Rebalance != nil {
				lines = append(lines, *observation.Rebalance)
			}
		})}}
	held := map[string]int{scheduler.RebalanceRefusedByteHeld: 1487}
	rounds := []struct {
		refused map[string]int
		changed bool
	}{
		{held, true},
		{map[string]int{scheduler.RebalanceRefusedByteHeld: 1486}, false},
		{map[string]int{scheduler.RebalanceRefusedByteLanding: 1487}, true},
		{nil, true},
		{nil, false},
	}
	for index, round := range rounds {
		runtime.observeRebalance(context.Background(), scheduler.RebalancePlan{Owned: map[string]int{}, Refused: round.refused},
			rebalanceOutcome{}, scheduler.BytePlan{}, rebalanceOutcome{}, ownership.ShardSplitGate{}, ownership.CapabilityGate{},
			ownership.CapabilityGate{}, observability.SegmentSkipFacts{}, scheduler.RoundSettlement{}, time.Now())
		line := lines[len(lines)-1]
		if line.RefusedChanged != round.changed || !reflect.DeepEqual(line.Refused, round.refused) {
			t.Fatalf("round %d: line refused %v changed %v, want %v changed %v", index, line.Refused, line.RefusedChanged,
				round.refused, round.changed)
		}
		runtime.mu.Lock()
		published := runtime.lastRebalance
		runtime.mu.Unlock()
		if published == nil || !reflect.DeepEqual(published.Refused, round.refused) {
			t.Fatalf("round %d: page %+v, want refused %v", index, published, round.refused)
		}
	}
}
