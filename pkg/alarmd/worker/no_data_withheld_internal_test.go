// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
)

func withheldRoute(reason string) execution.ProviderRouteFacts {
	return execution.ProviderRouteFacts{NoDataWithheld: reason}
}

// Only a primary answer says its Plan judges no absence this round, and
// the first reason it says is kept: a dependency answer, an answer saying
// nothing, and another Plan's answer leave the Plan unmarked.
func TestOnlyAPrimaryAnswerWithholdingNoDataMarksItsPlan(t *testing.T) {
	due := noDataWiredPlan(t)
	other := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "8"}
	stream := noDataWiredStream(t, due, &emptyNoDataStore{})
	stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRoleAlgorithmDependency),
		withheldRoute(execution.NoDataWithheldRealtimeChannelPending))
	stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRolePrimary), execution.ProviderRouteFacts{})
	stream.noteNoDataWithheld(noDataBinding(other, execution.InputRolePrimary), withheldRoute(execution.NoDataWithheldRealtimeChannelUnread))
	if stream.noDataWithheld[due.Identity] != "" {
		t.Fatal("the Plan is marked by a dependency answer, an answer saying nothing or another Plan's answer")
	}
	stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRolePrimary), withheldRoute(execution.NoDataWithheldRealtimeChannelPending))
	stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRolePrimary), withheldRoute(execution.NoDataWithheldRealtimeChannelUnread))
	if stream.noDataWithheld[due.Identity] != execution.NoDataWithheldRealtimeChannelPending ||
		stream.noDataWithheld[other] != execution.NoDataWithheldRealtimeChannelUnread {
		t.Fatalf("marked %v, want each Plan by the first reason its primary answer said", stream.noDataWithheld)
	}
}

// A group with an absence open. A round read whole, the group away or back,
// says something of the Plan's no-data and writes its memory; withheld,
// the round says nothing and writes nothing either way - the absence open
// before is neither said again nor closed by the group reporting, its memory
// neither moved on nor cleared - and the next round with the channel in
// effect, the memory as it was, says and writes what the round read whole
// does.
func TestAWithheldRoundLeavesAnOpenAbsenceAsItWasUntilTheChannelTakesEffect(t *testing.T) {
	due := noDataWiredPlan(t)
	evaluation := int64(noDataPreflightContract(t, []execution.DuePlan{due}).Slot.EvaluationTime)
	const groupKey = "bk_target_cloud_id=0,bk_target_ip=192.0.2.30," + contract.NoDataDimensionTag + "=true"
	open := execution.NoDataGroupMemory{GroupKey: groupKey, LastSeen: evaluation - 300, FirstAbsent: evaluation - 240}
	reported := []map[string]string{{"bk_target_ip": "192.0.2.30", "bk_target_cloud_id": "0"}}
	round := func(withheld bool, seen []map[string]string) noDataRound {
		t.Helper()
		stream := noDataWiredStream(t, due, &horizonNoDataStore{groups: []execution.NoDataGroupMemory{open}, present: open.LastSeen})
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatal(err)
		}
		if withheld {
			stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRolePrimary),
				withheldRoute(execution.NoDataWithheldRealtimeChannelPending))
		}
		decided, err := stream.noDataRoundFor(due, seen, execution.CompletenessFull)
		if err != nil {
			t.Fatal(err)
		}
		return decided
	}
	said := func(decided noDataRound) string {
		t.Helper()
		return fmt.Sprintf("%+v", noDataPointsOf(t, decided.series))
	}
	for name, seen := range map[string][]map[string]string{"away": nil, "back": reported} {
		whole := round(false, seen)
		if whole.outcome != nodata.OutcomeEvaluated || len(whole.series) == 0 || whole.mutation == nil {
			t.Fatalf("read whole and %s: %q with %d series and mutation %v; the control has to say and write something",
				name, whole.outcome, len(whole.series), whole.mutation != nil)
		}
		withheld := round(true, seen)
		if withheld.outcome != nodata.OutcomeSkippedRealtimeChannelPending || len(withheld.series) != 0 || withheld.mutation != nil {
			t.Fatalf("withheld and %s: %q with %d series and mutation %v, want nothing said and nothing written",
				name, withheld.outcome, len(withheld.series), withheld.mutation != nil)
		}
		after := round(false, seen)
		if after.outcome != nodata.OutcomeEvaluated || said(after) != said(whole) || after.mutation == nil {
			t.Fatalf("the channel in effect and %s: %q saying %s, want what the round read whole says, %s",
				name, after.outcome, said(after), said(whole))
		}
	}
}

// A withheld round cannot say a group is absent: an absent series already
// past due is not ended in it, and is on the first round not withheld.
func TestAWithheldRoundEndsNoAbsentSeries(t *testing.T) {
	plan := internalCompiledPlanRecovering(t, "302", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`))
	due := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "302"}, CompiledPlan: plan,
		StateGeneration: "generation-3"}
	const now = int64(1_788_000_000)
	overdue := noDataEndEntryFor("c", "fc", now-600)
	held := fakeOpenAlertJudge{held: map[string]bool{"fc": true}, judged: true}
	round := func(withheld bool) noDataEndPlan {
		stream := &streamedExecution{
			slotStream: &slotStream{
				header:     execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{due}},
				noDataEnds: map[execution.PlanIdentity]execution.NoDataEndLoaded{due.Identity: {Entries: []execution.NoDataEndEntry{overdue}}},
			},
		}
		if withheld {
			stream.noteNoDataWithheld(noDataBinding(due.Identity, execution.InputRolePrimary),
				withheldRoute(execution.NoDataWithheldRealtimeChannelUnread))
		}
		return stream.noDataEndRound()[due.Identity]
	}
	if withheld := round(true); withheld.complete {
		t.Fatal("a withheld round read as complete")
	} else if decided := decideNoDataEnds(due, withheld, nil, held, now, 10); len(decided.ends) != 0 || len(decided.write.Deletes) != 0 {
		t.Fatalf("a withheld round decided %+v, want nothing", decided)
	}
	if whole := round(false); !whole.complete {
		t.Fatal("a round not withheld read as incomplete")
	} else if decided := decideNoDataEnds(due, whole, nil, held, now, 10); len(decided.ends) != 1 || decided.ends[overdue.Series] == nil {
		t.Fatalf("the round not withheld decided %+v, want the overdue series ended", decided)
	}
}
