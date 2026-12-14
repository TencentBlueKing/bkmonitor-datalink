// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// The lines of a Worker's realtime input holdings (016 B6 section 2), each a line of its own beside its count
// (alarmd_realtime_holds_total, alarmd_realtime_coverage_gaps_total): where a group long not held waits, a group
// held, a holding refused and why, and a coverage gap a group carried in as it was taken over.
const (
	// StageRealtimeHoldWaiting: a group not held yet, at the step it waits at, written at the first, second, fourth
	// and eighth try of the step and so on.
	StageRealtimeHoldWaiting = "realtime_hold_waiting"
	// StageRealtimeHeld: a group held, its topic read for it.
	StageRealtimeHeld = "realtime_held"
	// StageRealtimeHoldRefused: a group's holding refused, by the detail its Slots are read by; the error says what.
	StageRealtimeHoldRefused = "realtime_hold_refused"
	// StageRealtimeCoverageGap: what a catch-up could not read of a partition, carried into its group's progress.
	StageRealtimeCoverageGap = "realtime_coverage_gap"
	// StageRealtimePeriodClosed: a group's period handed over read PARTIAL, or closed by the clock: the first, second,
	// fourth and eighth time in a row by a reason, and so on, from the last period that closed by its watermark whole.
	StageRealtimePeriodClosed = "realtime_period_closed"
	// StageRealtimeEarlyFailed: an early point counted judge_failed or refused_no_lease, by its cause: the first of a
	// (result, cause) in a minute, the ones after it in that minute counted on the next line written for it
	// (016 B5 section 9.5).
	StageRealtimeEarlyFailed = "realtime_early_failed"
)

// The reasons a realtime holding line that is not a success names: where a group long not held waits - the words its
// tries are counted by in alarmd_realtime_holds_total - why a holding was refused, and a coverage gap.
const (
	ReasonRealtimeProgressUnread      ReasonCode = "progress_unread"
	ReasonRealtimePlansUnread         ReasonCode = "plans_unread"
	ReasonRealtimePrimeTimedOut       ReasonCode = "prime_timed_out"
	ReasonRealtimeReaderUnopened      ReasonCode = "reader_unopened"
	ReasonRealtimeClusterUnconfigured ReasonCode = "cluster_unconfigured"
	ReasonRealtimeHoldRefused         ReasonCode = "hold_refused"
	ReasonRealtimeCoverageGap         ReasonCode = "coverage_gap"
	ReasonRealtimePeriodPartial       ReasonCode = "period_partial"
	// ReasonRealtimeEarlyJudgeFailed and ReasonRealtimeEarlyRefusedNoLease are an early point's failure lines, by the
	// result it was counted under.
	ReasonRealtimeEarlyJudgeFailed    ReasonCode = "early_judge_failed"
	ReasonRealtimeEarlyRefusedNoLease ReasonCode = "early_refused_no_lease"
)

// RealtimeHoldingReasons is the closed list of the reasons a realtime holding line names.
var RealtimeHoldingReasons = []ReasonCode{ReasonRealtimeProgressUnread, ReasonRealtimePlansUnread, ReasonRealtimePrimeTimedOut,
	ReasonRealtimeReaderUnopened, ReasonRealtimeClusterUnconfigured, ReasonRealtimeHoldRefused, ReasonRealtimeCoverageGap,
	ReasonRealtimePeriodPartial, ReasonRealtimeEarlyJudgeFailed, ReasonRealtimeEarlyRefusedNoLease}

// RealtimeHoldingFacts is a realtime holding line's facts, those of its stage set.
type RealtimeHoldingFacts struct {
	// Step is where a holding not held yet waits (progress, plans, prime or reader), Attempts how many times it was
	// tried there, and SinceUnixMilli since when.
	Step           string `json:"step,omitempty"`
	Attempts       int    `json:"attempts,omitempty"`
	SinceUnixMilli int64  `json:"since_ms,omitempty"`
	// Cluster and Topic are the group's realtime input; Plans how many of its Plans are held, from
	// UncommittedFromUnixMilli, and RegisterWaitMS how long registering with its topic's reader waited.
	Cluster                  string `json:"cluster,omitempty"`
	Topic                    string `json:"topic,omitempty"`
	Plans                    int    `json:"plans,omitempty"`
	UncommittedFromUnixMilli int64  `json:"uncommitted_from_ms,omitempty"`
	RegisterWaitMS           int64  `json:"register_wait_ms,omitempty"`
	// Detail is a refused holding's (realtimeperiod.RefusalDetails), and an early point's failure cause
	// (RealtimeEarlyJudgeCauses, RealtimeEarlyRefusalCauses).
	Detail string `json:"detail,omitempty"`
	// Partition, GapFromUnixMilli and GapToUnixMilli are a coverage gap's.
	Partition        int32 `json:"partition,omitempty"`
	GapFromUnixMilli int64 `json:"gap_from_ms,omitempty"`
	GapToUnixMilli   int64 `json:"gap_to_ms,omitempty"`
	// PeriodStartUnixMilli, ClosedBy, Series, PartialPlans and NoDataWithheld are a period closed's
	// (realtimeperiod.PeriodFacts): how it closed, its records, its Plans read PARTIAL by reason and withholding their
	// no-data by reason; Repeats is how many periods in a row its reason has been one of.
	PeriodStartUnixMilli int64          `json:"period_start_ms,omitempty"`
	ClosedBy             string         `json:"closed_by,omitempty"`
	Series               int            `json:"series,omitempty"`
	PartialPlans         map[string]int `json:"partial_plans,omitempty"`
	NoDataWithheld       map[string]int `json:"no_data_withheld,omitempty"`
	Repeats              int            `json:"repeats,omitempty"`
	// SourceQueryGroup, SourceNextSlot and Boundary are a piece's unsettled
	// source's (StageRealtimePieceSourceUnsettled): the group it was re-cut
	// from, the Slot that group's Progress stood at, and the cutover.
	SourceQueryGroup string `json:"source_query_group,omitempty"`
	SourceNextSlot   int64  `json:"source_next_slot,omitempty"`
	Boundary         int64  `json:"boundary,omitempty"`
	// MergedKept and MergedDropped are a piece's merge of several sources truncated past its Plan's bound
	// (StageRealtimePieceSourcesTruncated): the groups it kept and those it dropped.
	MergedKept    int `json:"merged_kept,omitempty"`
	MergedDropped int `json:"merged_dropped,omitempty"`
}
