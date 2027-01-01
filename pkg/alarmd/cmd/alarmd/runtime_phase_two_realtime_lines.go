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
	"sort"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// realtimeLines writes the realtime input runtime's holding lines (016 B6 section 2) - where a group long not held
// waits, a group held, a holding refused, a coverage gap carried in - beside the counts, so a group long not held reads
// at once where it is stuck: realtimeruntime's Config.ObserveWaiting, ObserveHeld, ObserveRefused and ObserveGap.
type realtimeLines struct {
	observer observability.Observer
	recorder *metric.Recorder
	workerID string
}

// write writes one line of queryGroup's holding; one that is not a success names its reason.
func (lines realtimeLines) write(queryGroup execution.QueryGroupIdentity, stage observability.Stage, result observability.Result,
	reason observability.ReasonCode, err error, facts observability.RealtimeHoldingFacts) {
	observeRuntime(context.Background(), lines.observer, observability.Observation{
		Component: observability.ComponentAccess, Stage: stage, Result: result, ReasonCode: reason,
		Operation: observability.OperationTransition, Err: err, Realtime: &facts,
		Trace: observability.TraceFields{QueryGroupKey: string(queryGroup), OwnerID: lines.workerID},
	})
}

// waiting writes where a group not held yet waits.
func (lines realtimeLines) waiting(line realtimeruntime.Waiting) {
	lines.write(line.QueryGroup, observability.StageRealtimeHoldWaiting, observability.ResultRetrying, realtimeWaitingReason(line.Step), line.Err,
		observability.RealtimeHoldingFacts{Step: line.Step, Attempts: line.Attempts, SinceUnixMilli: line.Since.UnixMilli()})
}

// held writes a group held.
func (lines realtimeLines) held(line realtimeruntime.HeldLine) {
	lines.write(line.QueryGroup, observability.StageRealtimeHeld, observability.ResultSuccess, "", nil,
		observability.RealtimeHoldingFacts{Cluster: line.Cluster, Topic: line.Topic, Plans: line.Plans,
			UncommittedFromUnixMilli: line.UncommittedFrom.UnixMilli(), RegisterWaitMS: line.RegisterWait.Milliseconds()})
}

// refused writes a holding refused, by the detail its Slots are read by.
func (lines realtimeLines) refused(line realtimeruntime.Refused) {
	lines.write(line.QueryGroup, observability.StageRealtimeHoldRefused, observability.ResultTerminal, realtimeRefusalReason(line.Detail), line.Err,
		observability.RealtimeHoldingFacts{Detail: line.Detail})
}

// gap counts a coverage gap and writes its line.
func (lines realtimeLines) gap(line realtimeruntime.CoverageGapLine) {
	lines.recorder.ObserveRealtimeCoverageGap()
	lines.write(line.QueryGroup, observability.StageRealtimeCoverageGap, observability.ResultDegraded, observability.ReasonRealtimeCoverageGap, nil,
		observability.RealtimeHoldingFacts{Partition: line.Partition, GapFromUnixMilli: line.From.UnixMilli(),
			GapToUnixMilli: line.To.UnixMilli()})
}

// realtimeWaitingReason is the reason a group waiting at step names: the word its tries there are counted by.
func realtimeWaitingReason(step string) observability.ReasonCode {
	switch step {
	case realtimeruntime.StepProgress:
		return observability.ReasonRealtimeProgressUnread
	case realtimeruntime.StepPlans:
		return observability.ReasonRealtimePlansUnread
	case realtimeruntime.StepPrime:
		return observability.ReasonRealtimePrimeTimedOut
	case realtimeruntime.StepReader:
		return observability.ReasonRealtimeReaderUnopened
	}
	return observability.ReasonInternalUnknown
}

// realtimeRefusalReason is the reason a refused holding names, by its detail.
func realtimeRefusalReason(detail string) observability.ReasonCode {
	if detail == realtimeperiod.RealtimeClusterUnconfiguredDetail {
		return observability.ReasonRealtimeClusterUnconfigured
	}
	return observability.ReasonRealtimeHoldRefused
}

// realtimePeriodLines writes a realtime period's line as it is handed over (realtimeperiod's SourceConfig.ObservePeriod)
// when it is read PARTIAL or closed by the clock, and not otherwise (016 B8 section 6): a group over its quota reads
// every period PARTIAL, so a reason in a row is written the first, second, fourth and eighth time and so on, as a
// holding waiting is, counted from the last period of the group that closed by its watermark whole. Each is counted all
// the same (Recorder.ObserveRealtimePeriod).
type realtimePeriodLines struct {
	lines realtimeLines
	mu    sync.Mutex
	// inRow is, by group, how many periods in a row each reason has been one of.
	inRow map[execution.QueryGroupIdentity]map[string]int
}

func newRealtimePeriodLines(lines realtimeLines) *realtimePeriodLines {
	return &realtimePeriodLines{lines: lines, inRow: map[execution.QueryGroupIdentity]map[string]int{}}
}

// observe writes facts' line, when one of its reasons is due.
func (closed *realtimePeriodLines) observe(facts realtimeperiod.PeriodFacts) {
	reasons := make([]string, 0, len(facts.PartialPlans)+1)
	for reason, plans := range facts.PartialPlans {
		if plans > 0 {
			reasons = append(reasons, reason)
		}
	}
	if facts.ClosedBy == realtimeperiod.ClosedByClock && facts.PartialPlans[realtimeperiod.PeriodPartialClosedByClock] == 0 {
		reasons = append(reasons, realtimeperiod.PeriodPartialClosedByClock)
	}
	sort.Strings(reasons)
	closed.mu.Lock()
	if len(reasons) == 0 {
		delete(closed.inRow, facts.QueryGroup)
		closed.mu.Unlock()
		return
	}
	row := closed.inRow[facts.QueryGroup]
	if row == nil {
		row = map[string]int{}
		closed.inRow[facts.QueryGroup] = row
	}
	repeats := 0
	for reason := range row {
		if !sortedHas(reasons, reason) {
			delete(row, reason)
		}
	}
	for _, reason := range reasons {
		row[reason]++
		if n := row[reason]; n&(n-1) == 0 {
			repeats = max(repeats, n)
		}
	}
	closed.mu.Unlock()
	if repeats == 0 {
		return
	}
	closed.lines.write(facts.QueryGroup, observability.StageRealtimePeriodClosed, observability.ResultDegraded,
		observability.ReasonRealtimePeriodPartial, nil, observability.RealtimeHoldingFacts{
			PeriodStartUnixMilli: facts.PeriodStart * 1000, ClosedBy: facts.ClosedBy, Series: facts.Series,
			PartialPlans: facts.PartialPlans, NoDataWithheld: facts.NoDataWithheld, Repeats: repeats})
}

// forget lets go of what is counted of queryGroup, a group let go of: one still read PARTIAL as it went would keep
// its count until it is held again.
func (closed *realtimePeriodLines) forget(queryGroup execution.QueryGroupIdentity) {
	if closed == nil {
		return
	}
	closed.mu.Lock()
	defer closed.mu.Unlock()
	delete(closed.inRow, queryGroup)
}

// sortedHas says whether sorted holds value.
func sortedHas(sorted []string, value string) bool {
	at := sort.SearchStrings(sorted, value)
	return at < len(sorted) && sorted[at] == value
}

// earlyFailureLineEvery is how often a (result, cause) of an early point's failure writes a line.
const earlyFailureLineEvery = time.Minute

// realtimeEarlyFailureLines counts each early point the writer counted judge_failed or refused_no_lease by its cause
// (alarmd_realtime_early_failures_total) and writes a line of it: the first of a result and cause in a minute, the
// rest of that minute counted on the next line written for it (016 B5 section 9.5). The writer calls it from the
// goroutines that write a batch's groups side by side (section 10), which the lock is for.
type realtimeEarlyFailureLines struct {
	lines realtimeLines
	now   func() time.Time

	mu         sync.Mutex
	written    map[[2]string]time.Time
	suppressed map[[2]string]int
}

func newRealtimeEarlyFailureLines(lines realtimeLines, now func() time.Time) *realtimeEarlyFailureLines {
	if now == nil {
		now = time.Now
	}
	return &realtimeEarlyFailureLines{lines: lines, now: now, written: map[[2]string]time.Time{}, suppressed: map[[2]string]int{}}
}

// observe counts failure and writes its line when its (result, cause) has written none in the last minute.
func (lines *realtimeEarlyFailureLines) observe(failure realtimeperiod.EarlyFailure) {
	if lines == nil {
		return
	}
	lines.lines.recorder.ObserveRealtimeEarlyFailure(failure.Result, failure.Cause)
	cell, now := [2]string{failure.Result, failure.Cause}, lines.now()
	lines.mu.Lock()
	last, seen := lines.written[cell]
	if seen && now.Sub(last) < earlyFailureLineEvery {
		lines.suppressed[cell]++
		lines.mu.Unlock()
		return
	}
	repeats := lines.suppressed[cell]
	lines.written[cell], lines.suppressed[cell] = now, 0
	lines.mu.Unlock()
	reason := observability.ReasonRealtimeEarlyJudgeFailed
	if failure.Result == observability.RealtimeEarlyRefusedNoLease {
		reason = observability.ReasonRealtimeEarlyRefusedNoLease
	}
	lines.lines.write(failure.QueryGroup, observability.StageRealtimeEarlyFailed, observability.ResultDegraded, reason, failure.Err,
		observability.RealtimeHoldingFacts{Detail: failure.Cause, PeriodStartUnixMilli: failure.PeriodStart * 1000, Repeats: repeats})
}
