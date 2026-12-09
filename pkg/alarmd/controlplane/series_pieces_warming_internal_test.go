// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Plan whose key the activation before did not hold - its strategy split
// from two pieces into four, by series hash, its series moved to piece 3 -
// is continuously active when a piece of it was active before with the same
// State generation: its series' State is keyed without the piece. Its
// generation moved, or no piece of it active before, it is not, and warms up
// as before (016 B9 section 6).
func TestAPlanWhoseKeyMovedWithItsPieceOnlyIsContinuouslyActive(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "1001"}
	record := func(index, count int, generation execution.StateGeneration) PlanActivationRecord {
		shard := execution.SeriesHashShard(index, count)
		var fact execution.PlanActivationFact
		fact.Plan, fact.Shard, fact.Selected.StateGeneration = plan, &shard, generation
		return PlanActivationRecord{Fact: fact}
	}
	before := []PlanActivationRecord{record(0, 2, "g1"), record(1, 2, "g1")}
	byPlan := activationRecordsByPlan(before)
	if got := len(byPlan[plan]); got != 2 {
		t.Fatalf("the Plan's records before: %d, want its two pieces", got)
	}
	moved := record(3, 4, "g1")
	if _, kept := mustRecordMap(t, before)[moved.Fact.Key()]; kept {
		t.Fatalf("fixture: piece 3 of 4 is a key the activation before held")
	}
	if !continuousAcrossPieces(byPlan[plan], moved) {
		t.Fatal("piece 3 of 4 of a Plan whose pieces were active with its generation warms up; want continuously active")
	}
	if continuousAcrossPieces(byPlan[plan], record(3, 4, "g2")) {
		t.Fatal("piece 3 of 4 of a Plan whose generation moved is continuously active; want it warmed up")
	}
	other := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "1002"}
	if continuousAcrossPieces(byPlan[other], moved) {
		t.Fatal("a Plan no piece of which was active before is continuously active; want it warmed up")
	}
}

func mustRecordMap(t *testing.T, records []PlanActivationRecord) map[execution.PlanKey]PlanActivationRecord {
	t.Helper()
	byKey, err := activationRecordMap(records)
	if err != nil {
		t.Fatal(err)
	}
	return byKey
}
