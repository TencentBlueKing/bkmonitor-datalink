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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// An event's line is written each time its writer says it, whatever else its stage says beside it: the writers of the
// runtime, over the log policy a replica builds. A stage that also says something every round, or that fails, keeps
// the budget it had for that: one a minute of a failure here.
func TestEveryEventsLineIsWrittenWithinTheHourAndWhatRepeatsIsNot(t *testing.T) {
	bundle := func(env *writerPacedEnv) *phaseTwoWorkerBundle {
		return &phaseTwoWorkerBundle{dependencies: phaseTwoWorkerBundleDependencies{Recorder: env.recorder, Observer: env.observer,
			Now: func() time.Time { return env.now }}}
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		stage observability.Stage
		write func(env *writerPacedEnv)
		// results is each written line's result, in order.
		results []string
	}{
		{"the activation's renewal, failing twice and answering twice", observability.StageActiveQGSet, func(env *writerPacedEnv) {
			runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{Recorder: env.recorder, Observer: env.observer}}
			down := errors.New("connection refused")
			for _, err := range []error{down, down, nil, nil, down, nil} {
				runtime.observeCurrentObjectRenewal(ctx, err)
			}
		}, []string{"degraded", "recovered", "degraded", "recovered"}},
		{"a handback watch started over by two gaps", observability.StageControlHandbackWatch, func(env *writerPacedEnv) {
			watching := bundle(env)
			for range 2 {
				watching.noteHandbackWatchReset(ctx, metric.ControlHandbackWatchResetGap, observability.ResultDegraded, errors.New("no reading for 5m"))
			}
		}, []string{"degraded", "degraded"}},
		{"the handback's candidates not read, round after round", observability.StageControlHandbackWatch, func(env *writerPacedEnv) {
			watching := bundle(env)
			for range 5 {
				watching.noteHandbackWatchReset(ctx, metric.ControlHandbackWatchResetListFailed, observability.ResultFailed, errors.New("refused"))
			}
		}, []string{"failed"}},
		{"a Query Group handed over twice", observability.StageHandoverDrained, func(env *writerPacedEnv) {
			for waited := range 2 {
				bundle(env).recordHandoverDrain("qg-1", observability.SlotDrainFacts{Site: observability.SlotDrainSiteHandover,
					Outcome: observability.SlotDrainFinished, Waited: waited})
			}
		}, []string{"success", "success"}},
		{"two hung executions of one Query Group returned", observability.StageExecutionHung, func(env *writerPacedEnv) {
			for range 2 {
				bundle(env).recordHungExecution("qg-1", &declinedQueryGroup{}, observability.ExecutionHungReturned, nil)
			}
		}, []string{"success", "success"}},
		{"the registration renewed again after each of two outages", observability.StageLeaseRenewed, func(env *writerPacedEnv) {
			for range 2 {
				bundle(env).observeRegistrationRenewal(observability.ResultFailed, errors.New("refused"))
				bundle(env).observeRegistrationRenewal(observability.ResultResumed, nil)
			}
		}, []string{"failed", "resumed", "resumed"}},
		{"two fallbacks of the legacy Pod cache, a minute apart by its writer", observability.StageLegacyPodCache, func(env *writerPacedEnv) {
			// As the bundle hands on what legacyoutput.DjangoPodResolver says once a minute.
			for _, reason := range []string{"cache_unavailable", "cache_decode_failed"} {
				env.observer.Observe(ctx, observability.Observation{Component: observability.ComponentRuntime, Stage: observability.StageLegacyPodCache,
					Result: observability.ResultDegraded, Err: errors.New("legacy Pod cache fallback: " + reason)})
			}
		}, []string{"degraded", "degraded"}},
		{"the no-data half of two strategies suspended in one round", observability.StageNoDataSuspended, func(env *writerPacedEnv) {
			observeSuspendedNoDataObjects(ctx, env.observer, controlplane.WithheldReport{Lines: []controlplane.ObjectDisposition{
				{SourceID: "301", Scope: "no_data", Disposition: controlplane.DispositionAccepted, Reason: "SUSPENDED_A"},
				{SourceID: "302", Scope: "no_data", Disposition: controlplane.DispositionAccepted, Reason: "SUSPENDED_A"}}})
		}, []string{"success", "success"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWriterPacedEnv(t)
			tc.write(env)
			var results []string
			for _, line := range env.written(tc.stage) {
				result, _ := line["result"].(string)
				results = append(results, result)
			}
			if len(results) != len(tc.results) {
				t.Fatalf("lines %v, want %v: %s", results, tc.results, env.buffer.String())
			}
			for index := range results {
				if results[index] != tc.results[index] {
					t.Fatalf("lines %v, want %v", results, tc.results)
				}
			}
		})
	}
}
