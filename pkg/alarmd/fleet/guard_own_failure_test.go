// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package fleet

import "testing"

// A round's own query failure raises a history guard that carries its code,
// and the minutes the refused read would have filled look like minutes the
// query answered without the series. The row is that failure's for as long
// as the rounds keep meeting it. Once a round reads again, the guard left
// over is a window to refill, and the row is the window's.
func TestARoundsOwnQueryFailureIsNotReadAsItsWindow(t *testing.T) {
	const slot = 1_797_918_720
	row := func(code string, failure FailureRef) Anomaly {
		failure.Code = code
		return Anomaly{
			Kind: KindDegradedRun, ReasonCode: "COMPLETED_WITH_UNAVAILABLE", Cause: "LEVEL_OUTCOME_UNKNOWN", CauseReason: code,
			RoundSlot: slot, Consecutive: 539, Failure: &failure, Strategies: []StrategyRef{{StrategyID: "1001", BusinessID: "2"}},
			Coverage: &HistoryCoverage{Levels: 1, Short: 1, Guarded: 1, WorstValid: 0, WorstRequired: 1,
				Windows: []WindowRow{{Key: "series-one/1", Series: "series-one", Level: 1, Required: 1, MissingTotal: 1,
					Verdict: VerdictDataAbsentWhenQueried, HolesBy: WindowHoleCounts{AnsweredWithoutSeries: 1}}}},
		}
	}
	refusal := func(class string, at int64) FailureRef {
		return FailureRef{Stage: "provider", Category: "source_backend", Detail: "http_status=400", Slot: at, Rejection: &RejectionRef{Class: class}}
	}
	refilling := row("QUERY_REJECTED", refusal("VM_SAMPLE_LIMIT", slot-60))
	refilling.Coverage.Windows[0].Verdict = VerdictInputIncomplete
	refilling.Coverage.Windows[0].HolesBy = WindowHoleCounts{InputIncomplete: 1}
	for _, test := range []struct {
		name string
		row  Anomaly
		want Check
	}{
		{"the storage's sample limit, every round", row("QUERY_REJECTED", refusal("VM_SAMPLE_LIMIT", slot)), CheckPlanUnevaluable},
		{"a refusal nobody named, every round", row("QUERY_REJECTED", refusal("HTTP_400", slot)), CheckQueryRefused},
		{
			"a backend that does not answer, every round",
			row("QUERY_TIMEOUT", FailureRef{Stage: "provider", Category: "source_backend", Detail: "transport=timeout", Slot: slot}),
			CheckBackendNotAnswering,
		},
		{"refused a round ago, read this round", refilling, CheckWindowUndecided},
	} {
		check, under, unclassified := checkOf(test.row, ScheduleOnTime)
		if check != test.want || !under || unclassified {
			t.Errorf("%s: under %q (%t, unclassified %t), want %q", test.name, check, under, unclassified, test.want)
		}
	}
}
