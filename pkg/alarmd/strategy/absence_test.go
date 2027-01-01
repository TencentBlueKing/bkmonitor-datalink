// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package strategy

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// absencePlan compiles one level of the given signal type, trigger window, recovery window, period and recovery
// ending.
func absencePlan(t *testing.T, signal string, window, recovery, step uint32, ending string) *CompiledPlan {
	t.Helper()
	plan := validPlan()
	plan.SignalType = signal
	level := &plan.StrategyIR.Levels[0]
	level.TriggerPlan.Config = json.RawMessage(fmt.Sprintf(`{"window_size":%d,"required_anomalies":1,"step_seconds":%d}`, window, step))
	level.RecoveryPlan.Config = json.RawMessage(fmt.Sprintf(`{"enabled":true,"consecutive_windows":%d%s}`, recovery, ending))
	semantics := &plan.StrategyIR.ExecutionSemantics
	semantics.AggregationInterval, semantics.EvaluationInterval = step, step
	semantics.QueryWindow = max(semantics.QueryWindow, window*step)
	compiled := mustCompilePlan(t, newTestCompiler(t), plan)
	if compiled.Levels().Len() != 1 {
		t.Fatalf("level 1 did not compile: %+v", mustCompileResult(t, newTestCompiler(t), plan).LevelTerminals())
	}
	return compiled
}

// Which levels a series' absence ends, and how (016 B16 sections 3.1 and 4): a level written to end on no data
// (status_setter recovery-nodata or close-nodata) keeps its no-data end; every other level of a metric or log Plan -
// status_setter recovery or close alike, which the platform does not tell apart (checker/close.py:267-326) - is
// closed once its series is gone; an event Plan, a Plan whose signal this build cannot name, and the no-data view's
// level are not tracked.
func TestWhichLevelsASeriesAbsenceEnds(t *testing.T) {
	for _, test := range []struct {
		name, signal, ending string
		want                 AbsenceTracking
	}{
		{"metric, recovery", contract.SignalTypeMetric, "", AbsenceStaleClose},
		{"metric, close", contract.SignalTypeMetric, `,"end":"close"`, AbsenceStaleClose},
		{"log, recovery", contract.SignalTypeLog, "", AbsenceStaleClose},
		{"metric, recovery-nodata", contract.SignalTypeMetric, `,"missing_data":"evaluate_as_zero"`, AbsenceNoDataEnd},
		{"metric, close-nodata", contract.SignalTypeMetric, `,"end":"close","missing_data":"evaluate_as_zero"`, AbsenceNoDataEnd},
		{"event, close-nodata", contract.SignalTypeEvent, `,"end":"close","missing_data":"evaluate_as_zero"`, AbsenceNoDataEnd},
		{"event, recovery", contract.SignalTypeEvent, "", AbsenceUntracked},
		{"no signal type, recovery", "", "", AbsenceUntracked},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := absencePlan(t, test.signal, 1, 1, 60, test.ending)
			if got := plan.AbsenceTracking(1); got != test.want {
				t.Fatalf("level 1 tracked %v, want %v", got, test.want)
			}
			if got, want := plan.TracksAbsence(), test.want != AbsenceUntracked; got != want {
				t.Fatalf("the Plan tracks absence %t, want %t", got, want)
			}
			if got := plan.AbsenceTracking(2); got != AbsenceUntracked {
				t.Fatalf("a level the Plan does not have tracked %v, want untracked", got)
			}
		})
	}
	plan := validPlan()
	plan.SignalType = contract.SignalTypeMetric
	plan.NoData = &contract.NoDataConfigV1{Continuous: 3, Level: 1}
	view := mustCompilePlan(t, newTestCompiler(t), plan).NoDataView()
	if got := view.AbsenceTracking(1); got != AbsenceUntracked || view.TracksAbsence() {
		t.Fatalf("the no-data view's level tracked %v, want untracked: its series are the absence itself", got)
	}
}

// How long a series is gone before its absence ends the alert, and the stride its entry's last real point is written
// at, in seconds. The spans are the platform's tolerance (checker/close.py:311-316, EVENT_NO_DATA_TOLERANCE_WINDOW_SIZE
// = 5): a metric max(max(T, 5) x step, 1800), a log max((T + R) x step, 300); a no-data end (R + T + 1) x step
// (recover.py). The stride is max(step, span / 6 cut to a whole period), none for a no-data end, whose entry is
// written each round as before. Written out, not recomputed.
func TestHowLongASeriesIsGoneBeforeItsAbsenceEndsTheAlert(t *testing.T) {
	for _, test := range []struct {
		name                   string
		signal                 string
		window, recovery, step uint32
		ending                 string
		wantSpan, wantStride   int64
	}{
		{"metric, one minute, T=1: the 30-minute floor", contract.SignalTypeMetric, 1, 1, 60, "", 1800, 300},
		{"metric, five minutes, T=10", contract.SignalTypeMetric, 10, 1, 300, "", 3000, 300},
		{"metric, a day, T=1: five days", contract.SignalTypeMetric, 1, 1, 86400, "", 432000, 86400},
		{"metric, T=2 under the five-period floor", contract.SignalTypeMetric, 2, 1, 600, "", 3000, 600},
		{"metric, T=10 x 120 s under the 30-minute floor", contract.SignalTypeMetric, 10, 1, 120, "", 1800, 240},
		{"log, T=4, R=6", contract.SignalTypeLog, 4, 6, 60, "", 600, 60},
		{"log, T=1, R=1: the 5-minute floor", contract.SignalTypeLog, 1, 1, 60, "", 300, 60},
		{"log, T=3, R=2 on the floor", contract.SignalTypeLog, 3, 2, 60, "", 300, 60},
		{"recovery-nodata, T=1, R=1", contract.SignalTypeMetric, 1, 1, 60, `,"missing_data":"evaluate_as_zero"`, 180, 0},
		{"recovery-nodata, T=3, R=2, five minutes", contract.SignalTypeMetric, 3, 2, 300, `,"missing_data":"evaluate_as_zero"`, 1800, 0},
		{"event, recovery", contract.SignalTypeEvent, 1, 1, 60, "", 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := absencePlan(t, test.signal, test.window, test.recovery, test.step, test.ending)
			if span, stride := plan.AbsenceSpanSeconds(1), plan.AbsenceStrideSeconds(1); span != test.wantSpan || stride != test.wantStride {
				t.Fatalf("span %d s, stride %d s, want %d s and %d s", span, stride, test.wantSpan, test.wantStride)
			}
		})
	}
}
