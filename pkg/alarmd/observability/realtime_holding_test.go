// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// Each realtime holding line keeps its name - not _other - and is a line with the facts of its stage: a group waiting
// says where and since when, one held its input and Plans, a refusal its detail and error, a coverage gap its
// partition and span (016 B6 section 2).
func TestRealtimeHoldingLinesAreNamedAndCarryTheirFacts(t *testing.T) {
	facts := &RealtimeHoldingFacts{Step: "reader", Attempts: 4, SinceUnixMilli: 1_000, Cluster: "inner", Topic: "t1", Plans: 2,
		UncommittedFromUnixMilli: 2_000, RegisterWaitMS: 30, Detail: "realtime=cluster_unconfigured", Partition: 3,
		GapFromUnixMilli: 3_000, GapToUnixMilli: 4_000, PeriodStartUnixMilli: 60_000, ClosedBy: "clock", Series: 7,
		PartialPlans: map[string]int{"period_closed_by_clock": 2}, NoDataWithheld: map[string]int{"channel_not_applied": 1},
		Repeats: 4}
	for _, test := range []struct {
		stage  Stage
		result Result
		err    error
		want   map[string]any
	}{
		{StageRealtimeHoldWaiting, ResultRetrying, nil,
			map[string]any{"realtime_step": "reader", "realtime_attempts": 4.0, "realtime_since_ms": 1_000.0}},
		{StageRealtimeHeld, ResultSuccess, nil, map[string]any{"realtime_cluster": "inner", "realtime_topic": "t1",
			"realtime_plans": 2.0, "realtime_uncommitted_from_ms": 2_000.0, "realtime_register_wait_ms": 30.0}},
		{StageRealtimeHoldRefused, ResultTerminal, errors.New("the realtime input cluster is not configured"),
			map[string]any{"realtime_detail": "realtime=cluster_unconfigured"}},
		{StageRealtimeCoverageGap, ResultDegraded, nil,
			map[string]any{"realtime_partition": 3.0, "realtime_gap_from_ms": 3_000.0, "realtime_gap_to_ms": 4_000.0}},
		{StageRealtimePeriodClosed, ResultDegraded, nil, map[string]any{"realtime_period_start_ms": 60_000.0,
			"realtime_closed_by": "clock", "realtime_series": 7.0, "realtime_repeats": 4.0}},
	} {
		t.Run(string(test.stage), func(t *testing.T) {
			if component, stage := NormalizeComponentStage(ComponentAccess, test.stage); component != ComponentAccess || stage != test.stage {
				t.Fatalf("normalized to (%s, %s), want its own name", component, stage)
			}
			var output bytes.Buffer
			now := time.Unix(1_000, 0)
			limiter, err := newScopedLogLimiter(ScopedLogLimiterConfig{Window: time.Minute, MaxEvents: 600, MaxScopes: 16}, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			policy, err := NewScopedBoundedLogPolicy(limiter)
			if err != nil {
				t.Fatal(err)
			}
			NewLoggingObserver(New("alarmd", &output), policy).Observe(context.Background(), Observation{
				Component: ComponentAccess, Stage: test.stage, Result: test.result, Operation: OperationTransition, Err: test.err,
				Trace: TraceFields{QueryGroupKey: "g1"}, Realtime: facts})
			lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
			if len(lines) != 1 || len(lines[0]) == 0 {
				t.Fatalf("lines = %q, want one", output.String())
			}
			var line map[string]any
			if err := json.Unmarshal(lines[0], &line); err != nil {
				t.Fatal(err)
			}
			for key, want := range test.want {
				if line[key] != want {
					t.Fatalf("%s = %v, want %v in %s", key, line[key], want, lines[0])
				}
			}
			if test.stage == StageRealtimePeriodClosed {
				plans, _ := line["realtime_partial_plans"].(map[string]any)
				withheld, _ := line["realtime_no_data_withheld"].(map[string]any)
				if plans["period_closed_by_clock"] != 2.0 || withheld["channel_not_applied"] != 1.0 {
					t.Fatalf("partial plans %v, no-data withheld %v, want the period's by reason in %s", plans, withheld, lines[0])
				}
			}
			for _, other := range []string{"realtime_step", "realtime_cluster", "realtime_detail", "realtime_partition",
				"realtime_period_start_ms"} {
				if _, wanted := test.want[other]; !wanted && line[other] != nil {
					t.Fatalf("%s = %v on the %s line, want only its stage's facts", other, line[other], test.stage)
				}
			}
		})
	}
}

// A Control Leader term's first publication of REAL_TIME items is a line of its own, named, with the items by the
// way each is read: the baseline its switches are counted against (016 B7).
func TestTheRealtimeRouteBaselineIsALineWithThePublicationsItems(t *testing.T) {
	if component, stage := NormalizeComponentStage(ComponentControlPlane, StageRealtimeRouteBaseline); component != ComponentControlPlane ||
		stage != StageRealtimeRouteBaseline {
		t.Fatalf("normalized to (%s, %s), want its own name", component, stage)
	}
	var output bytes.Buffer
	now := time.Unix(1_000, 0)
	limiter, err := newScopedLogLimiter(ScopedLogLimiterConfig{Window: time.Minute, MaxEvents: 600, MaxScopes: 16}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		t.Fatal(err)
	}
	NewLoggingObserver(New("alarmd", &output), policy).Observe(context.Background(), Observation{
		Component: ComponentControlPlane, Stage: StageRealtimeRouteBaseline, Result: ResultSuccess, Operation: OperationTransition,
		RealtimeRoutes: &RealtimeRouteFacts{Realtime: 3, Polled: 1}})
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	if len(lines) != 1 || len(lines[0]) == 0 {
		t.Fatalf("lines = %q, want one", output.String())
	}
	var line map[string]any
	if err := json.Unmarshal(lines[0], &line); err != nil {
		t.Fatal(err)
	}
	if line["realtime_items"] != 3.0 || line["polled_items"] != 1.0 {
		t.Fatalf("the baseline line %s, want realtime_items 3 and polled_items 1", lines[0])
	}
}
