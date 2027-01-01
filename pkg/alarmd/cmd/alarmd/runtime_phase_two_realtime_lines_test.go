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
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// A realtime holding's waiting, holding, refusal and coverage gap are each a line of its group, with what the line
// says: a group long not held reads at once where it waits, a refusal by its detail and error. Each that is not a
// success names its reason: the step waited at, as the holdings count it, why the holding was refused, a coverage gap.
func TestTheRealtimeRuntimesHoldingsAreLinesOfTheirGroups(t *testing.T) {
	var mu sync.Mutex
	var seen []observability.Observation
	lines := realtimeLines{workerID: "w1", observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, o)
	})}
	since := time.UnixMilli(1_788_000_000_000)
	refusal, unopened := errors.New("fixture: cluster not configured"), errors.New("fixture: reader not opened")
	lines.waiting(realtimeruntime.Waiting{QueryGroup: "g1", Step: realtimeruntime.StepReader, Attempts: 4, Since: since, Err: unopened})
	lines.held(realtimeruntime.HeldLine{QueryGroup: "g1", Cluster: "inner", Topic: "t1", Plans: 2, UncommittedFrom: since,
		RegisterWait: 30 * time.Millisecond})
	lines.refused(realtimeruntime.Refused{QueryGroup: "g2", Err: refusal, Detail: realtimeperiod.RealtimeClusterUnconfiguredDetail})
	lines.gap(realtimeruntime.CoverageGapLine{QueryGroup: "g3", Partition: 1, From: since, To: since.Add(time.Minute)})
	type line struct {
		stage  observability.Stage
		result observability.Result
		reason observability.ReasonCode
		group  string
		err    error
		facts  observability.RealtimeHoldingFacts
	}
	var got []line
	mu.Lock()
	for _, o := range seen {
		if o.Component != observability.ComponentAccess || o.Realtime == nil || o.Trace.OwnerID != "w1" {
			t.Fatalf("observation %+v, want the worker's realtime line of the access component", o)
		}
		got = append(got, line{o.Stage, o.Result, o.ReasonCode, o.Trace.QueryGroupKey, o.Err, *o.Realtime})
	}
	mu.Unlock()
	want := []line{
		{observability.StageRealtimeHoldWaiting, observability.ResultRetrying, observability.ReasonRealtimeReaderUnopened, "g1", unopened,
			observability.RealtimeHoldingFacts{Step: realtimeruntime.StepReader, Attempts: 4, SinceUnixMilli: since.UnixMilli()}},
		{observability.StageRealtimeHeld, observability.ResultSuccess, "", "g1", nil, observability.RealtimeHoldingFacts{Cluster: "inner",
			Topic: "t1", Plans: 2, UncommittedFromUnixMilli: since.UnixMilli(), RegisterWaitMS: 30}},
		{observability.StageRealtimeHoldRefused, observability.ResultTerminal, observability.ReasonRealtimeClusterUnconfigured, "g2", refusal,
			observability.RealtimeHoldingFacts{Detail: realtimeperiod.RealtimeClusterUnconfiguredDetail}},
		{observability.StageRealtimeCoverageGap, observability.ResultDegraded, observability.ReasonRealtimeCoverageGap, "g3", nil, observability.RealtimeHoldingFacts{Partition: 1,
			GapFromUnixMilli: since.UnixMilli(), GapToUnixMilli: since.Add(time.Minute).UnixMilli()}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %+v\nwant %+v", got, want)
	}
}

// A group waiting names the step it waits at as its reason, each step its own; a refusal names why.
func TestEachRealtimeWaitAndRefusalNamesItsReason(t *testing.T) {
	var reasons []observability.ReasonCode
	lines := realtimeLines{observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
		reasons = append(reasons, o.ReasonCode)
	})}
	for _, step := range []string{realtimeruntime.StepProgress, realtimeruntime.StepPlans, realtimeruntime.StepPrime, realtimeruntime.StepReader} {
		lines.waiting(realtimeruntime.Waiting{QueryGroup: "g", Step: step, Attempts: 1})
	}
	lines.refused(realtimeruntime.Refused{QueryGroup: "g", Detail: realtimeperiod.RealtimeHoldRefusedDetail})
	want := []observability.ReasonCode{observability.ReasonRealtimeProgressUnread, observability.ReasonRealtimePlansUnread,
		observability.ReasonRealtimePrimeTimedOut, observability.ReasonRealtimeReaderUnopened, observability.ReasonRealtimeHoldRefused}
	if !reflect.DeepEqual(reasons, want) {
		t.Fatalf("reasons = %v, want %v", reasons, want)
	}
}

// Every step a holding waits at names a reason of its own on its line, none read as internal_unknown: a step the
// runtime adds without one here fails this case rather than writing lines that say nothing of where a group waits.
func TestEveryRealtimeHoldingStepNamesAReasonOfItsOwn(t *testing.T) {
	seen := map[observability.ReasonCode]string{}
	for _, step := range realtimeruntime.Steps() {
		reason := realtimeWaitingReason(step)
		if reason == observability.ReasonInternalUnknown || reason == "" {
			t.Fatalf("step %s names %q, want a reason of its own", step, reason)
		}
		if other, taken := seen[reason]; taken {
			t.Fatalf("steps %s and %s both name %s", other, step, reason)
		}
		seen[reason] = step
	}
}

// A realtime period handed over is a line of its group only when it was read PARTIAL or closed by the clock (016 B8
// section 6), and a reason in a row only the first, second, fourth and eighth time and so on: a group over its quota
// every period writes three lines in its first five, not five. A period that closed by its watermark whole starts the
// count again, and a reason that stops starts its own again when it comes back; the line says its period's facts and
// how many in a row its reason has been one of.
func TestARealtimePeriodIsALineOnlyWhenPartialAndThenFewerInARow(t *testing.T) {
	var seen []observability.Observation
	closed := newRealtimePeriodLines(realtimeLines{workerID: "w1", observer: observability.ObserverFunc(
		func(_ context.Context, o observability.Observation) { seen = append(seen, o) })})
	whole := func(group string, start int64) realtimeperiod.PeriodFacts {
		return realtimeperiod.PeriodFacts{QueryGroup: execution.QueryGroupIdentity(group), PeriodStart: start,
			ClosedBy: realtimeperiod.ClosedByWatermark, Plans: 2, Series: 9}
	}
	partial := func(group string, start int64, reasons ...string) realtimeperiod.PeriodFacts {
		facts := whole(group, start)
		facts.PartialPlans = map[string]int{}
		for _, reason := range reasons {
			facts.PartialPlans[reason] = 2
			if reason == realtimeperiod.PeriodPartialClosedByClock {
				facts.ClosedBy = realtimeperiod.ClosedByClock
			}
		}
		return facts
	}
	quota, gap, clock := realtimeperiod.PeriodPartialOverQuota, realtimeperiod.PeriodPartialCoverageGap, realtimeperiod.PeriodPartialClosedByClock
	type line struct {
		group   string
		start   int64
		repeats int
	}
	var want []line
	closed.observe(whole("g1", 60))
	for period := int64(1); period <= 5; period++ {
		closed.observe(partial("g1", 60*(period+1), quota))
	}
	want = append(want, line{"g1", 120, 1}, line{"g1", 180, 2}, line{"g1", 300, 4})
	closed.observe(whole("g1", 420))
	closed.observe(partial("g1", 480, quota))
	want = append(want, line{"g1", 480, 1})
	closed.observe(partial("g2", 60, clock))
	want = append(want, line{"g2", 60, 1})
	for period := int64(1); period <= 3; period++ {
		closed.observe(partial("g3", 60*period, quota))
	}
	closed.observe(partial("g3", 240, quota, gap))
	closed.observe(partial("g3", 300, gap))
	closed.observe(partial("g3", 360, quota, gap))
	want = append(want, line{"g3", 60, 1}, line{"g3", 120, 2}, line{"g3", 240, 4}, line{"g3", 300, 2}, line{"g3", 360, 1})
	// A period closed by the clock whose Plans name no reason is still a line, by the clock.
	clocked := whole("g4", 60)
	clocked.ClosedBy = realtimeperiod.ClosedByClock
	closed.observe(clocked)
	want = append(want, line{"g4", 60, 1})
	var got []line
	for _, o := range seen {
		if o.Stage != observability.StageRealtimePeriodClosed || o.Result != observability.ResultDegraded ||
			o.ReasonCode != observability.ReasonRealtimePeriodPartial || o.Realtime == nil || o.Trace.OwnerID != "w1" {
			t.Fatalf("observation %+v, want the worker's period line, degraded, its reason a period read PARTIAL", o)
		}
		got = append(got, line{o.Trace.QueryGroupKey, o.Realtime.PeriodStartUnixMilli / 1000, o.Realtime.Repeats})
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("period lines (group, start, in a row) = %v, want %v", got, want)
	}
	first := seen[0].Realtime
	if first.ClosedBy != realtimeperiod.ClosedByWatermark || first.Series != 9 || first.PartialPlans[quota] != 2 {
		t.Fatalf("the first line's facts %+v, want the period's: by its watermark, 9 series, 2 Plans over quota", first)
	}
}

// A group let go of is forgotten by its period lines with the rest of what the realtime input keeps of it (016 B8
// section 7a): a group over its quota twice in a row and let go of keeps no count, and held again its next period
// read PARTIAL is the first in a row, a line again, not the third.
func TestAGroupLetGoOfIsForgottenByItsPeriodLines(t *testing.T) {
	var seen []observability.Observation
	closed := newRealtimePeriodLines(realtimeLines{workerID: "w1", observer: observability.ObserverFunc(
		func(_ context.Context, o observability.Observation) { seen = append(seen, o) })})
	partial := func(start int64) realtimeperiod.PeriodFacts {
		return realtimeperiod.PeriodFacts{QueryGroup: "g1", PeriodStart: start, ClosedBy: realtimeperiod.ClosedByWatermark, Plans: 1,
			PartialPlans: map[string]int{realtimeperiod.PeriodPartialOverQuota: 1}}
	}
	closed.observe(partial(60))
	closed.observe(partial(120))
	realtime := &phaseTwoRealtime{router: &phaseTwoRealtimeRouter{}, periods: &realtimeperiod.Source{}, periodLines: closed}
	realtime.forget("g1")
	closed.mu.Lock()
	_, kept := closed.inRow["g1"]
	closed.mu.Unlock()
	if kept {
		t.Fatal("the group let go of still has its count")
	}
	closed.observe(partial(300))
	if len(seen) != 3 || seen[2].Realtime == nil || seen[2].Realtime.Repeats != 1 {
		t.Fatalf("%d lines, the last %+v; want the period after it held again the first in a row", len(seen), seen[len(seen)-1].Realtime)
	}
}
