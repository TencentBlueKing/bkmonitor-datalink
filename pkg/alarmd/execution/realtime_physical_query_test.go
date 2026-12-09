// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// realtimeSpec is a realtime Query Group's physical query for the period
// from 1_788_000_000, for item.
func realtimeSpec(t *testing.T, item *contract.RealtimeItemKey) (execution.PhysicalQuerySpec, error) {
	t.Helper()
	input := realtimeFacts()
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderRealtime, TenantID: "tenant",
		BusinessID: "2", Realtime: &input})
	if err != nil {
		t.Fatal(err)
	}
	window := execution.QueryWindow{Start: 1_788_000_000, End: 1_788_000_060}
	return execution.BuildPhysicalQuerySpec(execution.PhysicalQuerySpec{PlanFacts: facts, LogicalWindow: window,
		ProviderRange: facts.RequestRange(window), AcceptedRange: facts.RequestRange(window), RequiredColumns: []string{"value"},
		RealtimeItem: item})
}

// Each Plan of a realtime Query Group reads the group's input through a
// physical query of its own: two items' queries of the one input are two
// queries, differing in the item alone, and one item's twice is one - so
// each Plan has its own completion and reads a period PARTIAL of its own
// (016 B3).
func TestEachRealtimeItemIsAPhysicalQueryOfItsOwn(t *testing.T) {
	first := &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"}
	second := &contract.RealtimeItemKey{StrategyID: 8, ItemID: 1, QueryMD5: "q8"}
	one, err := realtimeSpec(t, first)
	if err != nil {
		t.Fatal(err)
	}
	other, err := realtimeSpec(t, second)
	if err != nil {
		t.Fatal(err)
	}
	again, err := realtimeSpec(t, &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"})
	if err != nil {
		t.Fatal(err)
	}
	if one.Digest == other.Digest {
		t.Fatalf("two items of one realtime input are one physical query %s", one.Digest)
	}
	if one.Digest != again.Digest {
		t.Fatalf("one item's query is two: %s and %s", one.Digest, again.Digest)
	}
	sameBut := other
	sameBut.Digest, sameBut.RealtimeItem = one.Digest, first
	if sameBut.PlanFacts.QueryRevision != one.PlanFacts.QueryRevision || sameBut.LogicalWindow != one.LogicalWindow {
		t.Fatal("the two items' queries differ in more than the item")
	}
}

// A realtime physical query names its item, and only a realtime one does:
// one of the realtime provider without an item, or one of a queried group
// with one, is refused.
func TestOnlyARealtimePhysicalQueryNamesItsItem(t *testing.T) {
	if _, err := realtimeSpec(t, nil); err == nil {
		t.Fatal("a realtime physical query without its item was built")
	}
	queried := validQueryAttempt().Spec
	queried.Digest = ""
	if _, err := execution.BuildPhysicalQuerySpec(queried); err != nil {
		t.Fatalf("fixture: a queried group's physical query: %v", err)
	}
	queried.RealtimeItem = &contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"}
	if _, err := execution.BuildPhysicalQuerySpec(queried); err == nil {
		t.Fatal("a queried group's physical query naming a realtime item was built")
	}
}

// A due Plan set names its realtime Plans' items: two sets differing only in
// the item a realtime Plan judges are two sets.
func TestADuePlanSetNamesItsRealtimePlansItems(t *testing.T) {
	plan := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"},
		CompiledPlan: compiledPlanForTest(t), StateGeneration: "state-v1", StateApplyEpoch: 1, ScheduleRevision: "schedule",
		CompletionDeadlineUnixMilli: 1_788_000_100_000}
	digest := func(item *contract.RealtimeItemKey) execution.DuePlanSetDigest {
		due := plan
		due.RealtimeItem = item
		derived, err := execution.DeriveDuePlanSetDigest([]execution.DuePlan{due}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return derived
	}
	first := digest(&contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"})
	if second := digest(&contract.RealtimeItemKey{StrategyID: 7, ItemID: 2, QueryMD5: "q7"}); first == second {
		t.Fatalf("two sets differing in a realtime Plan's item are one set %s", first)
	}
	if polled := digest(nil); polled == first {
		t.Fatalf("a realtime Plan's set is its polled set %s", polled)
	}
}
