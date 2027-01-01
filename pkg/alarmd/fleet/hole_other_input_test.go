// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package fleet

import (
	"context"
	"testing"

	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// coverageOf is the coverage the evaluator counts for a round of levels
// windows, the first unusable of them not used, for reasons in turn.
func coverageOf(t *testing.T, levels, unusable uint32, end int64, reasons ...string) *observability.HistoryCoverageFacts {
	t.Helper()
	counted := model.HistoryCoverage{Levels: levels}
	for index := uint32(0); index < unusable; index++ {
		counted.ObserveUnusable(reasons[int(index)%len(reasons)])
	}
	return &observability.HistoryCoverageFacts{Levels: levels, Unusable: counted.Unusable, UnusableReason: counted.UnusableReason,
		UnreadInputs: counted.UnreadInputs, UnreadReasons: counted.UnreadReasons.Reasons(), End: end}
}

// A round that failed to use its records for more than one reason: what was
// not read is counted apart from the reason met first, and each window is
// told by its own guard among all the reasons an input was not read for.
func TestAMinuteIsToldByItsOwnReasonAmongTheRounds(t *testing.T) {
	const missing, late, refused = "REQUIRED_VALUE_MISSING", "QUERY_TIMEOUT", "QUERY_REJECTED"
	for name, tc := range map[string]struct {
		reasons []string
		guard   string
		cause   HoleCause
		reason  string
	}{
		"a value missing met first":         {[]string{missing, late}, late, HoleInputIncomplete, late},
		"the window whose value is missing": {[]string{missing, late}, "HISTORY_WARMING", HoleAnsweredWithoutSeries, "ROUND_REASON"},
		"two inputs, the one met second":    {[]string{refused, late}, late, HoleInputIncomplete, late},
		"two inputs, the one met first":     {[]string{refused, late}, refused, HoleInputIncomplete, refused},
		"a reason of no input":              {[]string{missing, late}, missing, HoleAnsweredWithoutSeries, "ROUND_REASON"},
	} {
		state := &queryGroupState{}
		rememberRound(state, 300, "COMPLETED_WITH_UNAVAILABLE", "ROUND_REASON", coverageOf(t, 100, 90, 240, tc.reasons...), primary("FULL", "DATA"))
		rows := windowRows(state.rounds, &observability.HistoryCoverageFacts{Levels: 100, Short: 1, Windows: []observability.HistoryWindowFact{{
			Series: "c", Level: 1, Valid: 4, Required: 5, End: 300, Missing: []int64{240}, MissingTotal: 1, Guarded: true, GuardReason: tc.guard}}}, 0, 0)
		if len(rows) != 1 || len(rows[0].Holes) != 1 {
			t.Fatalf("%s: rows = %+v, want one window with one hole", name, rows)
		}
		if hole := rows[0].Holes[0]; hole.Cause != tc.cause || hole.Reason != tc.reason {
			t.Errorf("%s: the hole is %s for %q, want %s for %q", name, hole.Cause, hole.Reason, tc.cause, tc.reason)
		}
	}
}

// A round whose primary answered whole and whose other input was not read -
// the week back of a year-on-year strategy - keeps no point for any series,
// in the primary's answer or not: the minute is one that was not read whole,
// under the reason the other input failed for, and not the series' absence.
// Where only some windows of the round needed that input, a window is told
// by the guard its own refused read raised. An input that answered with no
// data is the data's, and a round that used every record says nothing new.
func TestAMinuteWhoseOtherInputWasNotReadIsNotTheSeriesAbsence(t *testing.T) {
	const refused = "QUERY_REJECTED"
	for name, tc := range map[string]struct {
		levels, unusable uint32
		reason, guard    string
		cause            HoleCause
		holeReason       string
	}{
		"every window's":                  {2, 2, refused, refused, HoleInputIncomplete, refused},
		"every window's, no guard of it":  {2, 2, refused, "HISTORY_WARMING", HoleInputIncomplete, refused},
		"every window's, out of time":     {2, 2, "QUERY_TIMEOUT", "", HoleInputIncomplete, "QUERY_TIMEOUT"},
		"some windows', this one's":       {3, 1, refused, refused, HoleInputIncomplete, refused},
		"some windows', not this one's":   {3, 1, refused, "HISTORY_WARMING", HoleAnsweredWithoutSeries, "ROUND_REASON"},
		"an input that answered no data":  {2, 2, "QUERY_EMPTY", "QUERY_EMPTY", HoleAnsweredWithoutSeries, "ROUND_REASON"},
		"a record the detection rejected": {2, 2, "REQUIRED_VALUE_MISSING", "", HoleAnsweredWithoutSeries, "ROUND_REASON"},
		"every record used":               {2, 0, "", "", HoleAnsweredWithoutSeries, "ROUND_REASON"},
	} {
		tracker := newTracker(t, &clock{at: now})
		ctx := observability.ContextWithTraceFields(context.Background(), observability.TraceFields{QueryGroupKey: "qg-other-input"})
		round(ctx, tracker, 300, "COMPLETED_WITH_UNAVAILABLE", "LEVEL_OUTCOME_UNKNOWN", "ROUND_REASON", primary("FULL", "DATA"),
			coverageOf(t, tc.levels, tc.unusable, 240, tc.reason))
		short := &observability.HistoryCoverageFacts{Levels: tc.levels, Short: 1, WorstValid: 4, WorstRequired: 5, End: 300,
			Windows: []observability.HistoryWindowFact{{Series: "c", Level: 1, Valid: 4, Required: 5, End: 300,
				Missing: []int64{240}, MissingTotal: 1, Guarded: tc.guard != "", GuardReason: tc.guard}}}
		if tc.guard != "" {
			short.Guarded = 1
		}
		for i := int64(0); i < DefaultDegradedRounds; i++ {
			round(ctx, tracker, 360, "COMPLETED_WITH_UNAVAILABLE", "LEVEL_OUTCOME_UNKNOWN", "HISTORY_GAPPED", primary("FULL", "DATA"), short)
		}
		rows := anyColumn(tracker)
		if len(rows) != 1 || rows[0].Coverage == nil || len(rows[0].Coverage.Windows) != 1 || len(rows[0].Coverage.Windows[0].Holes) != 1 {
			t.Fatalf("%s: rows = %+v, want one window with one hole", name, rows)
		}
		if hole := rows[0].Coverage.Windows[0].Holes[0]; hole.Cause != tc.cause || hole.Reason != tc.holeReason {
			t.Errorf("%s: the hole is %s for %q, want %s for %q", name, hole.Cause, hole.Reason, tc.cause, tc.holeReason)
		}
	}
}

// The windows a round does not name are the data's only at minutes read
// whole: one whose other input was not read is not such a minute, for some
// windows of its round or for all.
func TestUnnamedWindowsAreNotTheDatasAtAMinuteWhoseOtherInputWasNotRead(t *testing.T) {
	facts := &observability.HistoryCoverageFacts{Levels: 20, Short: 14, Windows: make([]observability.HistoryWindowFact, 8),
		MissingMinutes: []int64{100, 160}, End: 400}
	for name, tc := range map[string]struct {
		unusable uint32
		reason   string
		want     bool
	}{
		"read":             {0, "", true},
		"not read by all":  {20, "QUERY_REJECTED", false},
		"not read by some": {1, "QUERY_REJECTED", false},
	} {
		state := &queryGroupState{}
		rememberRound(state, 160, "FULL_COMPLETED", "", &observability.HistoryCoverageFacts{Levels: 20, End: 100}, primary("FULL", "DATA"))
		rememberRound(state, 220, "COMPLETED_WITH_UNAVAILABLE", "", coverageOf(t, 20, tc.unusable, 160, tc.reason), primary("FULL", "DATA"))
		if got := unlistedHolesAnswered(state.rounds, facts); got != tc.want {
			t.Errorf("%s: unlisted holes answered = %v, want %v", name, got, tc.want)
		}
	}
}
