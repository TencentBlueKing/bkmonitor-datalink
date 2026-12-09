// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Slot navigated from its group's Progress carries which of the group's Plans consumed their pieces' sources, as
// that Progress said them, on to its request: the Slot reads no Progress of its own to know (016 B9 6.1). A group
// without Progress has consumed none, and says so with an empty list.
func TestASlotCarriesWhatItsGroupsPlansConsumedToItsRequest(t *testing.T) {
	consumed := []execution.PlanSourcesFrom{{Plan: execution.PlanKey{PlanIdentity: execution.PlanIdentity{
		TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}, ShardIndex: 1}, From: 30}}
	withConsumed := foundProgress(60, 0)
	withConsumed.Progress.SourcesConsumed = consumed
	for name, test := range map[string]struct {
		progress execution.ProgressLoadResult
		want     []execution.PlanSourcesFrom
	}{
		"consumed some": {withConsumed, consumed},
		"no Progress":   {missingProgress(), []execution.PlanSourcesFrom{}},
	} {
		schedule := schedulerSchedule(t, 60, 30, nil, "snapshot-1", 1)
		catalog := &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedule}}
		source := newProductionSlotSourceForTest(t, catalog, test.progress, time.Unix(200, 0))
		slot, due, _, err := source.Next(context.Background(), "query-group-1")
		if err != nil || !due {
			t.Fatalf("%s: Next() due=%v error=%v", name, due, err)
		}
		if slot.SourcesConsumed == nil || slot.SourcesConsumed.Plans == nil || !reflect.DeepEqual(slot.SourcesConsumed.Plans, test.want) {
			t.Fatalf("%s: the Slot carries consumed %+v, want %+v", name, slot.SourcesConsumed, test.want)
		}
	}
	clock := newMutableClock(time.Unix(200, 0))
	slot := frozenSlot("query-group-1")
	slot.SourcesConsumed = &execution.PlansConsumed{Plans: consumed}
	var requests []execution.SlotExecutionRequest
	flights, err := NewFlightCoordinatorWithRecovery(testRecoveryLimits(), clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner("query-group-1", &fakeSession{fence: slot.Dispatch.OwnerFence}, &fakeSlotSource{slot: slot},
		&segmentSkipRecordingExecutor{requests: &requests}, flights, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runner.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || !reflect.DeepEqual(requests[0].SourcesConsumed, slot.SourcesConsumed) {
		t.Fatalf("requests %+v, want one carrying the Slot's consumed %+v", requests, slot.SourcesConsumed)
	}
}
