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

func (skips planSkips) PlanSkips(context.Context, execution.EvaluationTime, FrozenPlan, bool) map[execution.PlanIdentity]execution.ReasonCode {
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

// A supplement of a Slot, and the read the lookback plans a handed-over Slot again by, skip the Plans its skips name
// as the Slot's own read did (alarmd 016 section 5.7): a late series of a Plan the switchover kept from being read at
// T is not evaluated at T on a read that reaches across the switchover. The Plan's consumers are bound unavailable
// under the skip's reason, Plan-local, nothing of the kept read is replayed for it, and no query is planned for it
// alone.
func TestASupplementSkipsThePlansItsSlotsSkipsName(t *testing.T) {
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	contractRef, frozen := frozenExecution(t)
	plan := frozen.DuePlans[0].Identity
	source, permits, provider := supplementSource(t, frozen, Config{PlanSkips: planSkips{plan: skip}})
	kept := &providerKeptRead{provider: &hostStreamingProvider{hosts: []string{"192.0.2.10"}}, slot: contractRef.Slot}
	consumer := &recordingConsumer{}
	completion, err := source.Execute(execution.WithKeptRead(context.Background(), kept), execution.QueryExecutionRequest{
		Contract: contractRef, Operation: execution.OperationSupplement, AttemptNo: 1,
	}, consumer)
	if err != nil {
		t.Fatal(err)
	}
	if kept.replays != 0 || len(consumer.batches) != 0 || len(permits.attempts) != 0 || len(provider.attempts) != 0 {
		t.Fatalf("replays %d, batches %d, permits %d, queries %d; want nothing replayed or sent for the skipped Plan",
			kept.replays, len(consumer.batches), len(permits.attempts), len(provider.attempts))
	}
	binding := completionBindingsByPlan(t, completion)[plan]
	if binding.ReasonCode != skip || binding.Completeness != execution.CompletenessUnavailable ||
		binding.Disposition != execution.AccessUnavailable || binding.ImpactScope != execution.ImpactPlan {
		t.Fatalf("binding %+v; want the Plan unavailable under %s", binding, skip)
	}
	if _, specs, err := source.PlannedExecution(context.Background(), contractRef); err != nil || len(specs) != 0 {
		t.Fatalf("planned %d queries (%v); want none for the skipped Plan alone", len(specs), err)
	}
}

// clearingPermits hands recovery channels over the way a full pool does: the waiter's beforeWait is called first,
// letting go of what the execution had prepared, so the execution plans its Slot again once it has them.
type clearingPermits struct{ *recordingQueryPermits }

func (permits clearingPermits) AcquireRecoveryChannels(ctx context.Context, slot execution.SlotIdentity,
	operation execution.Operation, deadline time.Time, maximum int, beforeWait func(),
) (RecoveryChannels, error) {
	if beforeWait != nil {
		beforeWait()
	}
	return permits.recordingQueryPermits.AcquireRecoveryChannels(ctx, slot, operation, deadline, maximum, beforeWait)
}

// A recovery that waited for its channels plans its Slot again with the Slot's skips: the Plan they name is still not
// read and its consumers are bound unavailable under the skip's reason (alarmd 016 section 5.7), not read across the
// switchover because the plan was made again without them.
func TestARecoveryThatWaitedForChannelsKeepsItsSlotsSkips(t *testing.T) {
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	contractRef, frozen := frozenExecution(t)
	plan := frozen.DuePlans[0].Identity
	provider := &fakeProvider{}
	permits := clearingPermits{&recordingQueryPermits{}}
	source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, permits,
		Config{MinReadyDelay: time.Second, PlanSkips: planSkips{plan: skip}})
	if err != nil {
		t.Fatal(err)
	}
	source.now = func() time.Time { return time.UnixMilli(2_000_000_000_000) }
	source.wait = func(context.Context, time.Duration) error { return nil }
	completion, err := source.Execute(context.Background(), execution.QueryExecutionRequest{
		Contract: contractRef, Operation: execution.OperationReplay, AttemptNo: 2,
	}, &recordingConsumer{})
	if err != nil {
		t.Fatal(err)
	}
	if len(provider.attempts) != 0 {
		t.Fatalf("queried %d times; want the skipped Plan not read once the Slot was planned again", len(provider.attempts))
	}
	if binding := completionBindingsByPlan(t, completion)[plan]; binding.ReasonCode != skip ||
		binding.Completeness != execution.CompletenessUnavailable || binding.ImpactScope != execution.ImpactPlan {
		t.Fatalf("binding %+v; want the Plan unavailable under %s", binding, skip)
	}
}

// countingSkips skips the Plans of skips, as planSkips does, and records each decision's count flag.
type countingSkips struct {
	skips  planSkips
	counts []bool
}

func (counting *countingSkips) PlanSkips(ctx context.Context, at execution.EvaluationTime, frozen FrozenPlan, count bool,
) map[execution.PlanIdentity]execution.ReasonCode {
	counting.counts = append(counting.counts, count)
	return counting.skips.PlanSkips(ctx, at, frozen, count)
}

func countedOf(counts []bool) int {
	counted := 0
	for _, count := range counts {
		if count {
			counted++
		}
	}
	return counted
}

// A Slot's skips are counted, and said on a line, once an attempt - its first planning - however often the attempt
// plans it again: a recovery that waited for its channels takes the decision again, uncounted, and a supplement and the
// read the lookback plans it again by take it uncounted too (016 section 5.7). The rounds counter reads an attempt of a
// polled round, not a planning.
func TestASlotsSkipsAreCountedOnceAnAttemptAndNotForASupplement(t *testing.T) {
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	t.Run("a recovery planned again after its channels", func(t *testing.T) {
		contractRef, frozen := frozenExecution(t)
		skips := &countingSkips{skips: planSkips{frozen.DuePlans[0].Identity: skip}}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, &fakeProvider{}, clearingPermits{&recordingQueryPermits{}},
			Config{MinReadyDelay: time.Second, PlanSkips: skips})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return time.UnixMilli(2_000_000_000_000) }
		source.wait = func(context.Context, time.Duration) error { return nil }
		if _, err := source.Execute(context.Background(), execution.QueryExecutionRequest{
			Contract: contractRef, Operation: execution.OperationReplay, AttemptNo: 2,
		}, &recordingConsumer{}); err != nil {
			t.Fatal(err)
		}
		if len(skips.counts) != 2 || countedOf(skips.counts) != 1 || !skips.counts[0] {
			t.Fatalf("decisions %v; want two, the first planning's counted alone", skips.counts)
		}
	})
	t.Run("a supplement and its planned read", func(t *testing.T) {
		contractRef, frozen := frozenExecution(t)
		skips := &countingSkips{skips: planSkips{frozen.DuePlans[0].Identity: skip}}
		source, _, _ := supplementSource(t, frozen, Config{PlanSkips: skips})
		kept := &providerKeptRead{provider: &hostStreamingProvider{hosts: []string{"192.0.2.10"}}, slot: contractRef.Slot}
		if _, err := source.Execute(execution.WithKeptRead(context.Background(), kept), execution.QueryExecutionRequest{
			Contract: contractRef, Operation: execution.OperationSupplement, AttemptNo: 1,
		}, &recordingConsumer{}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := source.PlannedExecution(context.Background(), contractRef); err != nil {
			t.Fatal(err)
		}
		if len(skips.counts) != 2 || countedOf(skips.counts) != 0 {
			t.Fatalf("decisions %v; want two, neither counted", skips.counts)
		}
	})
}

// expiringPermits waits for recovery channels until the recovery deadline passes, its ctx still live.
type expiringPermits struct{ *recordingQueryPermits }

func (expiringPermits) AcquireRecoveryChannels(context.Context, execution.SlotIdentity, execution.Operation, time.Time, int,
	func(),
) (RecoveryChannels, error) {
	return nil, context.DeadlineExceeded
}

// A recovery whose wait for channels ran out completes every query budget exhausted, except a Plan its Slot's skips
// name: that one completes unavailable under the skip's reason, Plan-local, as the attempt's first planning bound it
// (alarmd 016 section 5.7) - neither read across the switchover as budget exhausted nor left without a binding.
func TestARecoveryWhoseChannelsRanOutKeepsItsSlotsSkips(t *testing.T) {
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	contractRef, frozen := frozenExecution(t)
	plan := frozen.DuePlans[0].Identity
	source, err := NewSource(staticFrozenPlan{plan: frozen}, &fakeProvider{}, expiringPermits{&recordingQueryPermits{}},
		Config{MinReadyDelay: time.Second, PlanSkips: planSkips{plan: skip}})
	if err != nil {
		t.Fatal(err)
	}
	source.now = func() time.Time { return time.UnixMilli(2_000_000_000_000) }
	source.wait = func(context.Context, time.Duration) error { return nil }
	completion, err := source.Execute(context.Background(), execution.QueryExecutionRequest{
		Contract: contractRef, Operation: execution.OperationReplay, AttemptNo: 2,
	}, &recordingConsumer{})
	if err != nil {
		t.Fatal(err)
	}
	if binding, found := completionBindingsByPlan(t, completion)[plan]; !found || binding.ReasonCode != skip ||
		binding.Completeness != execution.CompletenessUnavailable || binding.ImpactScope != execution.ImpactPlan {
		t.Fatalf("binding %+v (found %t); want the Plan unavailable under %s", binding, found, skip)
	}
}
