// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// planSkips skips the Plans it names, each for its reason, whatever the Slot.
type planSkips map[execution.PlanIdentity]execution.ReasonCode

func (skips planSkips) PlanSkips(context.Context, execution.EvaluationTime, FrozenPlan) map[execution.PlanIdentity]execution.ReasonCode {
	return skips
}

// A Plan the Slot's skips name is not read: its consumers are bound unavailable under the skip's reason, Plan-local, as
// a readiness-invalid consumer is, and a query only it reads is not sent; a query it shares is sent and delivered to the
// others alone (alarmd 016 section 5.7).
func TestASkippedPlanIsBoundUnavailableUnderItsReasonAndItsQueryNotSentForIt(t *testing.T) {
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	t.Run("a query of its own", func(t *testing.T) {
		contractRef, frozen := frozenExecution(t)
		evaluationMillis := int64(contractRef.Slot.EvaluationTime) * 1000
		plan := frozen.DuePlans[0].Identity
		provider := &fakeProvider{}
		permits := &recordingQueryPermits{}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, permits,
			Config{MinReadyDelay: 10 * time.Second, PlanSkips: planSkips{plan: skip}})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return time.UnixMilli(evaluationMillis + int64((10*time.Second)/time.Millisecond)) }
		source.wait = func(context.Context, time.Duration) error { return nil }
		consumer := &recordingConsumer{}
		completion, err := source.Execute(context.Background(), execution.QueryExecutionRequest{
			Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1,
		}, consumer)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if len(provider.attempts) != 0 || len(permits.attempts) != 0 || len(consumer.batches) != 0 {
			t.Fatalf("provider %d, permits %d, batches %d; want nothing sent or delivered", len(provider.attempts),
				len(permits.attempts), len(consumer.batches))
		}
		binding := completionBindingsByPlan(t, completion)[plan]
		if binding.ReasonCode != skip || binding.Completeness != execution.CompletenessUnavailable ||
			binding.DataState != execution.DataStateUnknown || binding.Disposition != execution.AccessUnavailable ||
			binding.ImpactScope != execution.ImpactPlan {
			t.Fatalf("binding %+v; want the Plan unavailable under %s", binding, skip)
		}
	})
	t.Run("a query it shares", func(t *testing.T) {
		contractRef, frozen := frozenExecution(t)
		evaluationMillis := int64(contractRef.Slot.EvaluationTime) * 1000
		healthy := &frozen.DuePlans[0]
		healthy.ScheduleSpec = execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Timezone: "UTC"}
		healthy.CompletionDeadlineUnixMilli = evaluationMillis + int64((60*time.Second)/time.Millisecond)
		frozen.Requirements[0].Consumers[0].ConsumerDeadlineUnixMilli = healthy.CompletionDeadlineUnixMilli
		skipped := *healthy
		skipped.Identity = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "1002"}
		skipped.CompiledPlan = compilePlanForStrategy(t, skipped.Identity.StrategyID)
		skipped.ScheduleRevision = "skipped-plan-schedule-v1"
		frozen.DuePlans = append(frozen.DuePlans, skipped)
		second := frozen.Requirements[0].Consumers[0]
		second.Consumer = execution.ConsumerRef{Plan: skipped.Identity}
		frozen.Requirements[0].Consumers = append(frozen.Requirements[0].Consumers, second)
		contractRef = bindFrozenDueDigest(t, contractRef, frozen)
		provider := &fakeProvider{}
		permits := &recordingQueryPermits{}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, permits,
			Config{MinReadyDelay: 10 * time.Second, PlanSkips: planSkips{skipped.Identity: skip}})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return time.UnixMilli(evaluationMillis + int64((10*time.Second)/time.Millisecond)) }
		source.wait = func(context.Context, time.Duration) error { return nil }
		consumer := &recordingConsumer{}
		completion, err := source.Execute(context.Background(), execution.QueryExecutionRequest{
			Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1,
		}, consumer)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if len(provider.attempts) != 1 || len(consumer.batches) != 1 || len(consumer.batches[0].Inputs) != 1 ||
			consumer.batches[0].Inputs[0].Consumer.Plan != healthy.Identity {
			t.Fatalf("provider %d, batches %+v; want the shared query sent once and delivered to the other Plan alone",
				len(provider.attempts), consumer.batches)
		}
		byPlan := completionBindingsByPlan(t, completion)
		assertEmptyShareBinding(t, byPlan[healthy.Identity], completion.PhysicalQueries)
		if binding := byPlan[skipped.Identity]; binding.ReasonCode != skip || binding.Completeness != execution.CompletenessUnavailable ||
			binding.ImpactScope != execution.ImpactPlan {
			t.Fatalf("skipped Plan's binding %+v; want it unavailable under %s", binding, skip)
		}
	})
}
