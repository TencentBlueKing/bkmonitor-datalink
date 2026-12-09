// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Plan whose round was skipped for a salt switchover completes as its input unavailable, SALT_SWITCHOVER (alarmd 016
// section 5.7): the round degraded under that reason, its own scope's gap strengthened before Progress, nothing judged
// and no state or event written for it; a Plan sharing its query completes whole and recovers.
func TestASaltSwitchoverSkipCompletesThePlanUnavailableUnderItsReason(t *testing.T) {
	plans, requirements := baseDuePlanAndRequirements()
	healthyPlan := plans[0]
	skippedPlan := healthyPlan
	skippedPlan.Identity.BusinessID = "3"
	plans = append(plans, skippedPlan)
	requirements[0].Consumers = append(requirements[0].Consumers, execution.DataRequirementConsumer{
		Consumer:                           execution.ConsumerRef{Plan: skippedPlan.Identity, LevelID: 5, HasLevel: true},
		ConsumerDeadlineUnixMilli:          skippedPlan.CompletionDeadlineUnixMilli,
		DownstreamExecutionReserveMilliSec: 5_000,
	})
	reason := execution.ReasonCode(contract.ReasonSaltSwitchover)
	fixture, request := newCompletionOnlyFixture(t, plans, requirements, func(completion *execution.QueryExecutionCompletion) {
		for index := range completion.CompletionBindings {
			binding := &completion.CompletionBindings[index]
			if binding.Consumer.Plan != skippedPlan.Identity {
				continue
			}
			binding.Dataset, binding.View = nil, nil
			binding.Completeness = execution.CompletenessUnavailable
			binding.DataState = execution.DataStateUnknown
			binding.Disposition = execution.AccessUnavailable
			binding.ReasonCode = reason
			binding.ImpactScope = execution.ImpactPlan
		}
	})
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed || result.Result != observability.ResultDegraded || result.ReasonCode != reason {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	assertQueryAvailability(t, result, execution.QueryAvailabilityAvailable)
	assertCompletionGapBeforeProgress(t, fixture, execution.CompletenessUnavailable, execution.CompletionUnavailable, reason, 1)
	var opened, recovered []execution.GapScopeMutation
	for _, mutation := range fixture.ports.gapMutations {
		switch mutation.Identity.Plan {
		case skippedPlan.Identity:
			opened = append(opened, mutation.Scopes...)
		case healthyPlan.Identity:
			recovered = append(recovered, mutation.Scopes...)
		default:
			t.Fatalf("gap mutation for an unrelated Plan: %+v", mutation)
		}
	}
	if len(opened) != 1 || opened[0].Kind != execution.GapStrengthen || opened[0].ReasonCode != reason {
		t.Fatalf("skipped Plan scopes=%+v, want its scope strengthened under %s", opened, reason)
	}
	if len(recovered) != 1 || recovered[0].Kind != execution.GapClear {
		t.Fatalf("sharing Plan scopes=%+v, want its scope recovered", recovered)
	}
}
