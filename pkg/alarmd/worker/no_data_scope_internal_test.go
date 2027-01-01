// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// A remembered group is out of scope when its dimensions carry a group of the filter's labels and pass none: judged
// as a host of another business. One whose dimensions carry none of them is not decided and is judged as before (the
// known limit of b15 section 8), and no filter puts nothing out.
func TestARememberedGroupOutsideTheSpaceIsJudgedAsAnotherBusinesssHost(t *testing.T) {
	scope, err := admission.NewRealtimeScope(contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}}))
	if err != nil {
		t.Fatal(err)
	}
	key := func(dimensions map[string]string, agg ...string) string {
		group, ok := nodata.Project(dimensions, agg)
		if !ok {
			t.Fatalf("no group of %v by %v", dimensions, agg)
		}
		return group.Key()
	}
	for name, test := range map[string]struct {
		key  string
		want bool
	}{
		"another business's host": {key(map[string]string{"bk_biz_id": "2", "ip": "a"}, "bk_biz_id", "ip"), true},
		"this business's host":    {key(map[string]string{"bk_biz_id": "6", "ip": "a"}, "bk_biz_id", "ip"), false},
		"no label of the filter":  {key(map[string]string{"bk_biz_id": "2", "ip": "a"}, "ip"), false},
		"not a group key":         {"not a key", false},
	} {
		if got := outOfScope(scope, test.key); got != test.want {
			t.Fatalf("%s: out of scope %v, want %v", name, got, test.want)
		}
	}
	if outOfScope(nil, key(map[string]string{"bk_biz_id": "2"}, "bk_biz_id")) {
		t.Fatal("no filter put a group out")
	}
}

// A realtime Plan read under its space's filter whose memory holds a group of another business with its absence open -
// remembered before the filter, absent since, as the filter turns its points away - recovers that group and forgets
// it: one NORMAL, the group deleted from the memory, no no-data. A group of the Plan's own business absent alike is
// still reported absent, and kept. The memory is read as a Slot reads it, a header, its groups a segment at a time and
// the absent ones by name; the group is put out where the round reads it (resolveHost).
func TestARememberedAbsenceOfAnotherBusinessUnderTheSpaceFilterRecoversAndIsForgotten(t *testing.T) {
	agg := []string{"bk_biz_id", "bk_target_ip", "bk_target_cloud_id"}
	plan := func(scope [][]contract.RealtimeConditionV2) execution.DuePlan {
		return execution.DuePlan{
			Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"},
			CompiledPlan: noDataPreflightPlanRealtime(t, contract.StrategyRefV2{TenantID: "tenant", StrategyID: "7", Revision: "strategy-v1"},
				&contract.NoDataConfigV1{Continuous: 1, Level: 2, AggDimension: agg}, nil, nil,
				&contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: 7, ItemID: 1, QueryMD5: "q7"}, Metric: "usage",
					Scope: scope}),
			StateGeneration: "state-v1", StateApplyEpoch: 1, ScheduleRevision: "plan-schedule-v1",
		}
	}
	keyOf := func(dimensions map[string]string) string {
		group, ok := nodata.Project(dimensions, agg)
		if !ok {
			t.Fatalf("fixture: %v did not project", dimensions)
		}
		return group.Key()
	}
	evaluation := int64(1_788_000_000)
	foreign := map[string]string{"bk_biz_id": "9", "bk_target_ip": "192.0.2.1", "bk_target_cloud_id": "0"}
	own := map[string]string{"bk_biz_id": "2", "bk_target_ip": "192.0.2.2", "bk_target_cloud_id": "0"}
	reporting := map[string]string{"bk_biz_id": "2", "bk_target_ip": "192.0.2.3", "bk_target_cloud_id": "0"}
	groups := []execution.NoDataGroupMemory{
		{GroupKey: keyOf(foreign), LastSeen: evaluation - 600, FirstAbsent: evaluation - 300},
		{GroupKey: keyOf(own), LastSeen: evaluation - 600, FirstAbsent: evaluation - 300},
		{GroupKey: keyOf(reporting), LastSeen: evaluation - 60},
	}
	round := func(due execution.DuePlan) (map[string]string, execution.PlanNoDataMutation) {
		t.Helper()
		store := &rosterStore{
			headers: map[execution.StateGeneration]execution.NoDataMemorySnapshot{due.StateGeneration: rosterHeader(evaluation - 60)},
			groups:  map[execution.StateGeneration][]execution.NoDataGroupMemory{due.StateGeneration: groups},
		}
		stream := rosterStream(t, due, store, 2)
		result, err := stream.noDataRoundFor(due, []map[string]string{reporting}, execution.CompletenessFull)
		if err != nil {
			t.Fatal(err)
		}
		if result.outcome != nodata.OutcomeEvaluated || result.mutation == nil {
			t.Fatalf("outcome %s, statement %+v: want the round judged and written", result.outcome, result.mutation)
		}
		said := map[string]string{}
		for _, entry := range result.series {
			record, ok := entry.inputs[0].Inputs[0].View.Record(0)
			if !ok {
				t.Fatal("a no-data series carries no record")
			}
			// The whole item's group says its NORMAL while any group reports, and carries no host.
			ip := "whole item"
			if raw, host := record.Dimensions()["bk_target_ip"]; host {
				if err := json.Unmarshal(raw, &ip); err != nil {
					t.Fatalf("a no-data series' host: %v", err)
				}
			}
			said[ip] = string(record.Values()[strategy.NoDataValueField])
		}
		return said, *result.mutation
	}
	deleted := func(mutation execution.PlanNoDataMutation, key string) bool {
		for _, gone := range mutation.Del {
			if gone == key {
				return true
			}
		}
		return false
	}

	said, mutation := round(plan(contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "2"}})))
	if got := said["192.0.2.1"]; got != "0" {
		t.Fatalf("the other business's group said %q (all said %v), want its one NORMAL", got, said)
	}
	if !deleted(mutation, keyOf(foreign)) {
		t.Fatalf("deleted %v, want the other business's group forgotten", mutation.Del)
	}
	if got := said["192.0.2.2"]; got != "1" || deleted(mutation, keyOf(own)) {
		t.Fatalf("the Plan's own absent group said %q (deleted %v), want it reported absent and kept", got, mutation.Del)
	}

	// The same memory under no filter: both absences are the Plan's, both reported absent, neither forgotten.
	said, mutation = round(plan(nil))
	if said["192.0.2.1"] != "1" || said["192.0.2.2"] != "1" || deleted(mutation, keyOf(foreign)) {
		t.Fatalf("without a filter said %v and deleted %v, want both absent and kept", said, mutation.Del)
	}
}
