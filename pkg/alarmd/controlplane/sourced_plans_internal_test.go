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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The Plans a Segment's activation names sources for are every record that names them - whatever the Slot is due
// for, since a Plan not due this round keeps what it consumed - each by its key and the cutover its sources were
// named at, in key order; an activation that names none says so with an empty list, which is not saying nothing.
func TestTheSourcedPlansAreEveryRecordThatNamesSources(t *testing.T) {
	piece := execution.SeriesHashShard(1, 2)
	record := func(strategy string, shard *execution.ShardRef, from execution.EvaluationTime) PlanActivationRecord {
		plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategy}
		fact := execution.PlanActivationFact{Plan: plan, Selection: execution.ActivationCurrent,
			Selected: execution.ActivatedPlan{Identity: plan, StateApplyEpoch: 3}}
		fact.Shard = shard
		if from != 0 {
			fact.Selected.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "before"}}},
				Since: 3, From: from}
		}
		return PlanActivationRecord{Fact: fact}
	}
	records := []PlanActivationRecord{record("9", &piece, 120), record("5", nil, 0), record("7", &piece, 60), record("8", nil, 60)}
	got := sourcedPlansOf(records)
	want := []execution.PlanSourcesFrom{
		{Plan: records[2].Fact.Key(), From: 60}, {Plan: records[3].Fact.Key(), From: 60}, {Plan: records[0].Fact.Key(), From: 120}}
	if got == nil || !reflect.DeepEqual(got.Plans, want) {
		t.Fatalf("sourced %+v, want %+v", got, want)
	}
	if none := sourcedPlansOf(records[1:2]); none == nil || none.Plans == nil || len(none.Plans) != 0 {
		t.Fatalf("an activation naming no sources says %+v, want an empty list", none)
	}
}
