// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Slot's contract peeked ahead of its Runner is sealed as its freeze seals it, and observed as no freeze: none of
// the frozen Plan generation stage's observations - content freshness, assembled bytes, the no-data hops, state
// generation skew - which each Slot's freeze reports once (016 B5, B6). The freeze beside it reports them.
func TestAPeekedSlotContractIsSealedAsFrozenAndObservedAsNoFreeze(t *testing.T) {
	ctx := context.Background()
	fixture := newNoDataHopFixture(t, "peek-contract", noDataSourceCatalog(t))
	observed := 0
	fixture.repository.ConfigureObserver(observability.ObserverFunc(
		func(_ context.Context, observation observability.Observation) {
			if observation.Stage == observability.StageFrozenPlanGeneration {
				observed++
			}
		}))
	schedule, err := fixture.runtime.ReadFrozenSchedule(ctx, fixture.group, 60)
	if err != nil {
		t.Fatal(err)
	}
	request := execution.FreezeSlotContractRequest{
		QueryGroup: schedule.Segment.QueryGroup, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, EvaluationTime: 60, DuePlans: schedule.DuePlanRefs(60),
	}
	peeked, err := fixture.runtime.PeekSlotContractFact(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if observed != 0 {
		t.Errorf("a peek observed %d frozen Plan generation observations, want none", observed)
	}
	frozen, err := fixture.runtime.FreezeSlotContract(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if observed == 0 {
		t.Fatal("the freeze beside it observed nothing: the fixture does not reach what a peek leaves out")
	}
	if peeked.Contract != frozen.Contract || len(peeked.DuePlans) != len(frozen.DuePlans) || len(peeked.Requirements) != len(frozen.Requirements) {
		t.Errorf("peeked %+v, want the contract the freeze seals %+v", peeked.Contract, frozen.Contract)
	}
}
