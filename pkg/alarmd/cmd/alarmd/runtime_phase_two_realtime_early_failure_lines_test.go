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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// Every early point counted judge_failed or refused_no_lease is counted by its cause, and lines are written of them a
// (result, cause) a minute: the first of the minute written, at WARN, naming the group, the period, the cause and the
// error; the rest of the minute counted on the line written next for it; another cause written on its own (016 B5
// section 9.5).
func TestEarlyFailuresAreCountedEachAndWrittenACauseAMinute(t *testing.T) {
	recorder := metric.NewRecorder(metric.BuildInfo{})
	var written []observability.Observation
	now := time.Unix(1_800_000_000, 0)
	lines := newRealtimeEarlyFailureLines(realtimeLines{recorder: recorder, workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func() time.Time { return now })
	failed := errors.New("fixture: the store did not answer")
	slot := realtimeperiod.EarlyFailure{Result: observability.RealtimeEarlyJudgeFailed, Cause: observability.RealtimeEarlyCausePeriodSlot,
		QueryGroup: "group-1", PeriodStart: 1_799_999_940, Err: failed}
	refused := realtimeperiod.EarlyFailure{Result: observability.RealtimeEarlyRefusedNoLease, Cause: observability.RealtimeEarlyCauseConfirmRefused,
		QueryGroup: "group-1", PeriodStart: 1_799_999_940}
	lines.observe(slot)
	now = now.Add(10 * time.Second)
	lines.observe(slot)
	lines.observe(slot)
	lines.observe(refused)
	if len(written) != 2 {
		t.Fatalf("%d lines in the minute, want the first of each cause", len(written))
	}
	first := written[0]
	if first.Stage != observability.StageRealtimeEarlyFailed || first.ReasonCode != observability.ReasonRealtimeEarlyJudgeFailed ||
		first.Realtime == nil || first.Realtime.Detail != observability.RealtimeEarlyCausePeriodSlot ||
		first.Realtime.PeriodStartUnixMilli != 1_799_999_940_000 || first.Realtime.Repeats != 0 || !errors.Is(first.Err, failed) ||
		first.Trace.QueryGroupKey != "group-1" {
		t.Fatalf("first line %+v, want the period_slot failure of group-1 at its period, its error kept", first)
	}
	if observability.ReasonLogLevel(first.ReasonCode) != observability.ReasonLogLevel("REDIS_UNAVAILABLE") {
		t.Fatalf("the line's level is %v, want WARN as a dependency's failure is", observability.ReasonLogLevel(first.ReasonCode))
	}
	if second := written[1]; second.ReasonCode != observability.ReasonRealtimeEarlyRefusedNoLease ||
		second.Realtime.Detail != observability.RealtimeEarlyCauseConfirmRefused {
		t.Fatalf("second line %+v, want the confirm_refused refusal on its own", second)
	}
	now = now.Add(time.Minute)
	lines.observe(slot)
	if len(written) != 3 || written[2].Realtime.Repeats != 2 {
		t.Fatalf("lines %d, the last %+v: want a line past the minute counting the two held back", len(written), written[len(written)-1].Realtime)
	}
	if got := counterValue(t, recorder, "alarmd_realtime_early_failures_total",
		map[string]string{"result": "judge_failed", "cause": "period_slot"}); got != 4 {
		t.Fatalf("judge_failed/period_slot counted %v, want each of the 4", got)
	}
	if got := counterValue(t, recorder, "alarmd_realtime_early_failures_total",
		map[string]string{"result": "refused_no_lease", "cause": "confirm_refused"}); got != 1 {
		t.Fatalf("refused_no_lease/confirm_refused counted %v, want 1", got)
	}
	total := 0.0
	for _, cell := range observability.RealtimeEarlyFailureCells() {
		total += counterValue(t, recorder, "alarmd_realtime_early_failures_total", map[string]string{"result": cell[0], "cause": cell[1]})
	}
	if total != 5 {
		t.Fatalf("the family counts %v in all, want the 5 heard and no other cell", total)
	}
}
