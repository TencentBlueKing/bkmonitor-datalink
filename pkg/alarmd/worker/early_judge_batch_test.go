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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/evaluation"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
)

// reads is how many times the rig's activations, markers and States were
// read.
func (r *earlyJudgeRig) reads() [3]int {
	gaps := 0
	for _, call := range *r.ports.trace {
		if call == "gap_load" {
			gaps++
		}
	}
	return [3]int{r.ports.activationLoadCalls, gaps, r.ports.stateLoadCalls}
}

// The points of one batch are judged on one read of their Plans'
// activations, one of the group's markers and one of their States, whatever
// their number, and each is answered of its own: one judged under another
// revision, or of a series not delivered, leaves the others judged (016 B5
// section 10).
func TestEarlyPointsJudgedTogetherShareOneReadAndAreAnsweredEachOfItsOwn(t *testing.T) {
	alone := newEarlyJudgeRig(t, nil)
	alone.judge.JudgeEarly(context.Background(), []realtimeperiod.EarlyRequest{alone.request()})
	if alone.reads() != [3]int{1, 1, 1} {
		t.Fatalf("one point read activations, markers and State %v times, want once each", alone.reads())
	}
	r := newEarlyJudgeRig(t, nil)
	revised, absent := r.request(), r.request()
	revised.Point.Held.Revision = "another"
	absent.Record.DimensionIdentity.Digest = "e" + absent.Record.DimensionIdentity.Digest[1:]
	requests := []realtimeperiod.EarlyRequest{r.request(), revised, r.request(), absent, r.request()}
	var went []string
	for _, answer := range r.judge.JudgeEarly(context.Background(), requests) {
		if answer.Err != nil {
			t.Fatal(answer.Err)
		}
		went = append(went, answer.Verdict.NotWritten)
	}
	if want := []string{observability.RealtimeEarlyNotAbnormal, observability.RealtimeEarlyPlanRevised, observability.RealtimeEarlyNotAbnormal,
		observability.RealtimeEarlyNotAdmitted, observability.RealtimeEarlyNotAbnormal}; !slices.Equal(went, want) {
		t.Fatalf("answered %v, want %v", went, want)
	}
	if r.reads() != alone.reads() || r.frozenReads != 1 || len(r.early.requests) != 3 {
		t.Fatalf("five points read %v times and the Slot %d, evaluated %d: want what one point reads, and three evaluated", r.reads(),
			r.frozenReads, len(r.early.requests))
	}
}

// appliedSeries is the fixture's State with one series' applied by the
// period's Slot already.
type appliedSeries struct {
	*recordingPorts
	series execution.SeriesIdentityDigest
}

func (state appliedSeries) LoadRuntime(ctx context.Context, request execution.StatePreflightRequest) (execution.StatePreflightResult, error) {
	loaded, err := state.recordingPorts.LoadRuntime(ctx, request)
	if err != nil {
		return loaded, err
	}
	applied, err := (&recordingPorts{trace: &[]string{}, alreadyApplied: true}).LoadRuntime(ctx, request)
	for index, item := range request.Items {
		if item.Identity.SeriesIdentityDigest == state.series {
			loaded.Items[index] = applied.Items[index]
		}
	}
	return loaded, err
}

// The States of a batch are read together and each point is judged on its
// own series': one the Slot applied already is written nothing for, the
// other is judged, whichever came first (016 B5 section 10).
func TestAPointJudgedWithAnotherSeriesIsJudgedOnItsOwnState(t *testing.T) {
	applied := strings.Repeat("d", 64)
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		r.ports.extraSeries = []string{applied}
		r.state = appliedSeries{recordingPorts: r.ports, series: execution.SeriesIdentityDigest(applied)}
	})
	open, done := r.request(), r.request()
	done.Record.DimensionIdentity.Digest = applied
	for name, tc := range map[string]struct {
		requests []realtimeperiod.EarlyRequest
		want     []string
	}{
		"the applied one last":  {[]realtimeperiod.EarlyRequest{open, done}, []string{observability.RealtimeEarlyNotAbnormal, observability.RealtimeEarlySlotApplied}},
		"the applied one first": {[]realtimeperiod.EarlyRequest{done, open}, []string{observability.RealtimeEarlySlotApplied, observability.RealtimeEarlyNotAbnormal}},
	} {
		var went []string
		for _, answer := range r.judge.JudgeEarly(context.Background(), tc.requests) {
			if answer.Err != nil {
				t.Fatalf("%s: %v", name, answer.Err)
			}
			went = append(went, answer.Verdict.NotWritten)
		}
		if !slices.Equal(went, tc.want) {
			t.Fatalf("%s: answered %v, want %v", name, went, tc.want)
		}
	}
	if len(r.early.requests) != 2 {
		t.Fatalf("%d evaluated over the two batches, want the series not applied in each", len(r.early.requests))
	}
}

// What a batch is judged on is read for it, not kept from the batch before:
// a Plan's activation moved or stopped, a marker that appeared forcing it to
// warm up, a State its Slot applied, and a State that cannot be read, each
// come between two batches, stop the second (016 B5 section 10).
func TestAnEarlyBatchIsJudgedOnWhatIsReadForItAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(*earlyJudgeRig)
		want    string
	}{
		{"nothing changed", func(*earlyJudgeRig) {}, observability.RealtimeEarlyNotAbnormal},
		{"its activation moved", func(r *earlyJudgeRig) { r.ports.activationChangeAt = 1 }, observability.RealtimeEarlyActivationNotSettled},
		{"its Plan disabled", func(r *earlyJudgeRig) {
			r.ports.activationChangeAt, r.ports.activationSelection = 1, execution.ActivationNone
		}, observability.RealtimeEarlyActivationNotSettled},
		{"a marker not settled", func(r *earlyJudgeRig) { r.ports.activationForceWarming, r.ports.gapMissing = true, true },
			observability.RealtimeEarlyActivationNotSettled},
		{"applied by its Slot", func(r *earlyJudgeRig) { r.ports.alreadyApplied = true }, observability.RealtimeEarlySlotApplied},
		{"its State not read", func(r *earlyJudgeRig) { r.ports.stateLoadStatus = execution.StateRetryableIO },
			observability.RealtimeEarlyStateUnread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEarlyJudgeRig(t, nil)
			both := []realtimeperiod.EarlyRequest{r.request(), r.request()}
			judged := func() []string {
				var went []string
				for _, answer := range r.judge.JudgeEarly(context.Background(), both) {
					if answer.Err != nil {
						t.Fatal(answer.Err)
					}
					went = append(went, answer.Verdict.NotWritten)
				}
				return went
			}
			if went := judged(); !slices.Equal(went, []string{observability.RealtimeEarlyNotAbnormal, observability.RealtimeEarlyNotAbnormal}) {
				t.Fatalf("the first batch answered %v", went)
			}
			tc.between(r)
			if went := judged(); !slices.Equal(went, []string{tc.want, tc.want}) {
				t.Fatalf("the batch after answered %v, want both %s", went, tc.want)
			}
		})
	}
}

// A gap of the Plan's found as a batch is read is in the request each of
// its points is evaluated by: the markers the batch read, not a batch
// before's.
func TestAGapFoundForAnEarlyBatchIsWhatItsPointsAreEvaluatedUnder(t *testing.T) {
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		r.ports.gapMissing = true
		r.early.judged = evaluation.EarlyJudgement{Result: evaluation.EarlyDeferredOpenPeriod}
	})
	both := []realtimeperiod.EarlyRequest{r.request(), r.request()}
	r.judge.JudgeEarly(context.Background(), both)
	r.ports.gapMissing = false
	r.judge.JudgeEarly(context.Background(), both)
	if len(r.early.requests) != 4 {
		t.Fatalf("%d evaluated, want both batches' points", len(r.early.requests))
	}
	for index, request := range r.early.requests {
		want := execution.GapMissing
		if index >= 2 {
			want = execution.GapFound
		}
		if len(request.Gaps.Items) != 1 || request.Gaps.Items[0].Status != want {
			t.Fatalf("point %d evaluated under %+v, want the marker %s", index, request.Gaps.Items, want)
		}
	}
}

// countedTargets counts the target plans resolved, and resolves none.
type countedTargets struct{ resolved int }

func (targets *countedTargets) ResolveFor(context.Context, string, *contract.TargetPlanV1, time.Duration) *targetplan.Resolution {
	targets.resolved++
	return nil
}

// targetedDelivery delivers the fixture's period with its Plan carrying a
// target plan.
type targetedDelivery struct {
	source execution.QueryExecutionSource
	plan   *strategy.CompiledPlan
}

type targetedConsumer struct {
	execution.QueryExecutionConsumer
	plan *strategy.CompiledPlan
}

func (consumer targetedConsumer) Begin(ctx context.Context, header execution.InternalExecutionHeader) error {
	header.DuePlans = slices.Clone(header.DuePlans)
	header.DuePlans[0].CompiledPlan = consumer.plan
	return consumer.QueryExecutionConsumer.Begin(ctx, header)
}

func (delivery targetedDelivery) DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, _ access.FrozenPlan,
	_ realtimeperiod.EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	return delivery.source.Execute(ctx, execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal,
		AttemptNo: 1}, targetedConsumer{consumer, delivery.plan})
}

// The targets the points of a batch are admitted by are resolved once for
// the batch, and again for the next: a target that moved is seen by it.
func TestTheTargetsOfAnEarlyBatchAreResolvedOnceForIt(t *testing.T) {
	targets := &countedTargets{}
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		r.targets = targets
		r.delivery = targetedDelivery{source: r.ports, plan: compiledPlanWithTargetForTest(t, "7", &contract.TargetPlanV1{SchemaVersion: 1,
			ModelID: "cw-Host", Rule: contract.TargetPlanRuleHostID, StaticKeys: []string{"1"},
			Identity: contract.TargetPlanIdentityV1{Dimensions: []string{"bk_host_id"}, HostIdentity: true}})}
	})
	for batch := 1; batch <= 2; batch++ {
		r.judge.JudgeEarly(context.Background(), []realtimeperiod.EarlyRequest{r.request(), r.request(), r.request()})
		if targets.resolved != batch || len(r.delivered) != 3*batch {
			t.Fatalf("after %d batches of three delivered %d, the target plan resolved %d times: want once a batch", batch,
				len(r.delivered), targets.resolved)
		}
	}
}
