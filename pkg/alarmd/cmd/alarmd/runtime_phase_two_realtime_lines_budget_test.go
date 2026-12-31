// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// writerPacedEnv is one case's production log path: newPhaseTwoRuntimeObserver, the scoped limiter and the bounded
// policy over it as a replica builds them, writing JSON lines to a buffer; the realtime writers over it; and a clock
// the writers that keep one read.
type writerPacedEnv struct {
	buffer   bytes.Buffer
	recorder *metric.Recorder
	observer observability.Observer
	lines    realtimeLines
	now      time.Time
}

func newWriterPacedEnv(t *testing.T) *writerPacedEnv {
	t.Helper()
	env := &writerPacedEnv{recorder: metric.NewRecorder(metric.BuildInfo{}), now: time.Unix(1_800_000_000, 0)}
	observer, err := newPhaseTwoRuntimeObserver(env.recorder, observability.New(observability.ComponentRuntime, &env.buffer))
	if err != nil {
		t.Fatal(err)
	}
	env.observer = observer
	env.lines = realtimeLines{observer: observer, recorder: env.recorder, workerID: "worker-1"}
	return env
}

// written is the lines of stage in the buffer, each as decoded.
func (env *writerPacedEnv) written(stage observability.Stage) []map[string]any {
	var out []map[string]any
	for _, raw := range bytes.Split(env.buffer.Bytes(), []byte("\n")) {
		var line map[string]any
		if json.Unmarshal(raw, &line) == nil && line["stage"] == string(stage) {
			out = append(out, line)
		}
	}
	return out
}

// pieceObservation is what the worker's piece writers hand the observer (worker/piece_gaps.go
// observePieceSourceUnsettled, worker/piece_no_data.go), under a Slot context that names the piece's Query Group.
func (env *writerPacedEnv) pieceObservation(stage observability.Stage, reason string, facts observability.RealtimeHoldingFacts) {
	ctx := observability.ContextWithTraceFields(context.Background(), observability.TraceFields{QueryGroupKey: "qg-1"})
	env.observer.Observe(ctx, observability.Observation{Component: observability.ComponentState, Stage: stage,
		Operation: observability.OperationTransition, Result: observability.ResultDegraded,
		ReasonCode: observability.ReasonCode(reason), Realtime: &facts})
}

// Every realtime stage whose writer already decides how often a line is written - once a period, once an event, the
// first of a minute, the first, second, fourth and eighth time - is written each time it is handed to the production
// log policy: one Query Group's second line within the hour, made by the writer's own rule, is a line. The hourly
// sample of a non-failure result (observability.RoutineLogSample) kept one line an hour per (stage, Query Group) and
// dropped the rest with the period, the trigger and the count each carries. The budget is the real one, not an
// observer that writes everything; any stage taken out of the writer-paced set turns its case red.
func TestEveryWriterPacedRealtimeStageWritesItsSecondLineWithinTheHour(t *testing.T) {
	const (
		group  = "qg-1"
		period = int64(1_799_999_400)
	)
	stall := func(env *writerPacedEnv) {
		stalls := newRealtimeStalls(env.lines, func() time.Time { return env.now })
		for k, judged := range []bool{false, true, false, true, false} {
			facts := realtimeperiod.StallFacts{QueryGroup: group, Topic: "topic-1", PeriodStart: period + 60*int64(k)}
			if judged {
				facts.Trigger, facts.Result = realtimeperiod.VMReadTriggerSeriesDrop, realtimeperiod.VMReadJudged
			}
			stalls.observe(facts)
			env.now = env.now.Add(time.Minute)
		}
	}
	mismatch := func(env *writerPacedEnv) {
		identities := newRealtimeIdentities(env.lines, func(string) {})
		for k, result := range []string{realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityConsistent,
			realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityConsistent} {
			side, names := "", []string(nil)
			if result == realtimeperiod.IdentityMismatchStructural {
				side, names = realtimeperiod.IdentityVMExtra, []string{"zone"}
			}
			identities.observeCheck(realtimeperiod.IdentityFacts{QueryGroup: group, TenantID: "tenant", ResultTableID: "rt-a",
				PeriodStart: period + 60*int64(k), Trigger: realtimeperiod.VMReadTriggerSeriesDrop,
				Check: realtimeperiod.IdentityCheck{Result: result, Direction: side, Names: names}})
		}
	}
	// unscoped is the stages written under no Query Group.
	unscoped := map[observability.Stage]bool{observability.StageRealtimeRouteBaseline: true,
		observability.StageRealtimeChannelUnread: true, observability.StageRealtimeChannelReadAgain: true}
	// unread is two Kafka clusters' channels not read for ten periods each, and read again.
	unread := func(env *writerPacedEnv) {
		stalls := newRealtimeStalls(env.lines, func() time.Time { return env.now })
		for _, cluster := range []string{"kafka-1", "kafka-2"} {
			for k := int64(0); k <= 10; k++ {
				trigger, result := realtimeperiod.VMReadTriggerNotHeld, realtimeperiod.VMReadJudged
				if k == 10 {
					trigger, result = "", ""
				}
				stalls.observe(realtimeperiod.StallFacts{QueryGroup: group, Cluster: cluster, Topic: "topic-1", PeriodStart: period + 60*k,
					Trigger: trigger, Result: result})
			}
		}
	}
	for _, tc := range []struct {
		stage observability.Stage
		twice func(env *writerPacedEnv)
	}{
		{observability.StageRealtimeVMReadConcluded, func(env *writerPacedEnv) {
			stalls := newRealtimeStalls(env.lines, func() time.Time { return env.now })
			for k := int64(0); k < 2; k++ {
				stalls.observe(realtimeperiod.StallFacts{QueryGroup: group, Topic: "topic-1", PeriodStart: period + 60*k,
					Trigger: realtimeperiod.VMReadTriggerSeriesDrop, Result: realtimeperiod.VMReadRealtimeKept})
			}
		}},
		{observability.StageRealtimeIdentityIncomparable, func(env *writerPacedEnv) {
			identities := newRealtimeIdentities(env.lines, func(string) {})
			for k := int64(0); k < 2; k++ {
				identities.observeCheck(realtimeperiod.IdentityFacts{QueryGroup: group, TenantID: "tenant", ResultTableID: "rt-a",
					PeriodStart: period + 60*k, Trigger: realtimeperiod.VMReadTriggerSeriesDrop,
					Check: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityIncomparableLeftover}})
			}
		}},
		{observability.StageRealtimeEarlyFailed, func(env *writerPacedEnv) {
			// The writer's own rule: the first of a (result, cause) in a minute; the second minute's is a line again.
			early := newRealtimeEarlyFailureLines(env.lines, func() time.Time { return env.now })
			for k := int64(0); k < 2; k++ {
				early.observe(realtimeperiod.EarlyFailure{Result: observability.RealtimeEarlyJudgeFailed, Cause: "judge",
					QueryGroup: group, PeriodStart: period + 60*k})
				env.now = env.now.Add(earlyFailureLineEvery + time.Second)
			}
		}},
		{observability.StageRealtimeHoldWaiting, func(env *writerPacedEnv) {
			// The first and second try of a step, as realtimeruntime hands them on.
			for attempts := 1; attempts <= 2; attempts++ {
				env.lines.waiting(realtimeruntime.Waiting{QueryGroup: group, Step: realtimeruntime.StepProgress, Attempts: attempts})
			}
		}},
		{observability.StageRealtimePeriodClosed, func(env *writerPacedEnv) {
			// Closed by the clock the first and the second time in a row.
			closed := newRealtimePeriodLines(env.lines)
			for k := int64(0); k < 2; k++ {
				closed.observe(realtimeperiod.PeriodFacts{QueryGroup: group, PeriodStart: period + 60*k, ClosedBy: realtimeperiod.ClosedByClock})
			}
		}},
		{observability.StageRealtimeHeld, func(env *writerPacedEnv) {
			for k := 0; k < 2; k++ {
				env.lines.held(realtimeruntime.HeldLine{QueryGroup: group, Cluster: "kafka-1", Topic: "topic-1"})
			}
		}},
		{observability.StageRealtimeHoldRefused, func(env *writerPacedEnv) {
			for k := 0; k < 2; k++ {
				env.lines.refused(realtimeruntime.Refused{QueryGroup: group, Detail: "refused"})
			}
		}},
		{observability.StageRealtimeCoverageGap, func(env *writerPacedEnv) {
			for partition := int32(0); partition < 2; partition++ {
				env.lines.gap(realtimeruntime.CoverageGapLine{QueryGroup: group, Partition: partition})
			}
		}},
		{observability.StageRealtimeStallEntered, stall},
		{observability.StageRealtimeStallLeft, stall},
		{observability.StageRealtimeChannelUnread, unread},
		{observability.StageRealtimeChannelReadAgain, unread},
		{observability.StageRealtimeIdentityMismatchConfirmed, mismatch},
		{observability.StageRealtimeIdentityMismatchCleared, mismatch},
		{observability.StageRealtimePieceSplit, func(env *writerPacedEnv) {
			runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{
				Recorder: env.recorder, Observer: env.observer}}
			for _, split := range [][2]int{{1, 2}, {2, 4}} {
				runtime.observeRealtimePieceSplits(context.Background(), []controlplane.RealtimePieceSplit{{QueryGroup: group,
					From: split[0], To: split[1], Reason: controlplane.RealtimePieceSplitObserved}})
			}
		}},
		{observability.StageRealtimeRouteBaseline, func(env *writerPacedEnv) {
			// Two terms of one process within the hour, each its first publication's baseline: the line is all there is
			// of the REAL_TIME items the term starts from, the switches it counts are counted against.
			runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{
				Recorder: env.recorder, Observer: env.observer}}
			for _, realtime := range []int{3, 5} {
				runtime.observeRealtimeSwitches(context.Background(), controlplane.RealtimeRouteSwitches{Baseline: true,
					Realtime: realtime, Polled: 2})
			}
		}},
		{observability.StageRealtimePieceSourceUnsettled, func(env *writerPacedEnv) {
			// Two source groups of one piece, each taken up past the wait.
			for _, source := range []string{"qg-source-a", "qg-source-b"} {
				env.pieceObservation(observability.StageRealtimePieceSourceUnsettled, contract.ReasonPieceSourceUnsettled,
					observability.RealtimeHoldingFacts{SourceQueryGroup: source, SourceNextSlot: period, Boundary: period + 60})
			}
		}},
		{observability.StageRealtimePieceSourcesTruncated, func(env *writerPacedEnv) {
			// Two Plans of one piece, each merging more groups than its bound keeps.
			for k := 0; k < 2; k++ {
				env.pieceObservation(observability.StageRealtimePieceSourcesTruncated, contract.ReasonStateBudgetExceeded,
					observability.RealtimeHoldingFacts{MergedKept: 8, MergedDropped: 2 + k})
			}
		}},
	} {
		t.Run(string(tc.stage), func(t *testing.T) {
			env := newWriterPacedEnv(t)
			tc.twice(env)
			written := env.written(tc.stage)
			if len(written) != 2 {
				t.Fatalf("%d %s lines, want the two the writer wrote within the hour: %s", len(written), tc.stage, env.buffer.String())
			}
			for _, line := range written {
				queryGroup, _ := line["query_group_key"].(string)
				if want := group; unscoped[tc.stage] && queryGroup != "" || !unscoped[tc.stage] && queryGroup != want {
					t.Fatalf("%s line %v, want it under Query Group %s (none for an unscoped stage)", tc.stage, line, group)
				}
			}
		})
	}
}

// The writer's own rule is the only bound on a writer-paced stage's lines, the hourly sample no longer behind it: what
// the rule holds back stays unwritten under the production policy as well. An early failure's (result, cause) writes
// the first of a minute, not the second and third; a reason's periods in a row write the first, second and fourth,
// not the third and fifth. A hold's waiting lines are held back before they reach the writer, by realtimeruntime at
// the first, second, fourth and eighth try (TestAGroupNotHeldYetSaysWhereItWaits).
func TestAWriterPacedStageWritesNoMoreThanItsWritersRule(t *testing.T) {
	t.Run(string(observability.StageRealtimeEarlyFailed), func(t *testing.T) {
		env := newWriterPacedEnv(t)
		early := newRealtimeEarlyFailureLines(env.lines, func() time.Time { return env.now })
		for k := int64(0); k < 3; k++ {
			early.observe(realtimeperiod.EarlyFailure{Result: observability.RealtimeEarlyJudgeFailed, Cause: "judge",
				QueryGroup: "qg-1", PeriodStart: 1_799_999_400 + 10*k})
			env.now = env.now.Add(10 * time.Second)
		}
		if written := env.written(observability.StageRealtimeEarlyFailed); len(written) != 1 {
			t.Fatalf("%d lines of three failures in a minute, want the first alone: %s", len(written), env.buffer.String())
		}
	})
	t.Run(string(observability.StageRealtimePeriodClosed), func(t *testing.T) {
		env := newWriterPacedEnv(t)
		closed := newRealtimePeriodLines(env.lines)
		for k := int64(0); k < 5; k++ {
			closed.observe(realtimeperiod.PeriodFacts{QueryGroup: "qg-1", PeriodStart: 1_799_999_400 + 60*k,
				ClosedBy: realtimeperiod.ClosedByClock})
		}
		var repeats []float64
		for _, line := range env.written(observability.StageRealtimePeriodClosed) {
			n, _ := line["realtime_repeats"].(float64)
			repeats = append(repeats, n)
		}
		if len(repeats) != 3 || repeats[0] != 1 || repeats[1] != 2 || repeats[2] != 4 {
			t.Fatalf("lines with repeats %v of five periods in a row closed by the clock, want the first, second and fourth",
				repeats)
		}
	})
}
