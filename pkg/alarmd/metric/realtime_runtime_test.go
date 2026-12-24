// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// Every result a realtime holding comes to, every outcome of a point the realtime input runtime routes, every result of
// refreshing a topic's reader and every detail a Slot is read refused by is counted by its name in its family (016 B6
// sections 6 and 7b); a word outside the closed set is counted as nothing, so no series
// appears that the closed set does not name.
func TestTheRealtimeRuntimesHoldsAndPointsAreCountedByName(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	for _, family := range []struct {
		name    string
		words   []string
		observe func(string)
		value   func(string) float64
		series  func() int
	}{
		{"realtime_holds_total", realtimeruntime.HoldResults(), recorder.ObserveRealtimeHold,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeHolds.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeHolds) }},
		{"realtime_catchups_total", realtimeruntime.CatchUpResults(), recorder.ObserveRealtimeCatchUp,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeCatchUps.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeCatchUps) }},
		{"realtime_points_total", realtimeruntime.PointOutcomes(), recorder.ObserveRealtimePoint,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimePoints.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimePoints) }},
		{"realtime_partition_refreshes_total", realtimeruntime.RefreshResults(), recorder.ObserveRealtimeRefresh,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeRefreshes.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeRefreshes) }},
		{"realtime_salt_left_total", controlplane.RealtimeSaltHeldReasons(), recorder.ObserveRealtimeSaltLeft,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeSaltLeft.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeSaltLeft) }},
		{"realtime_salt_acks_writes_total", controlplane.RealtimeSaltAcksWriteResults(), recorder.ObserveRealtimeSaltAcksWrite,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeSaltAcksWrites.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeSaltAcksWrites) }},
		{"realtime_metric_fields_omitted_total", ownership.RealtimeMetricFieldsOmittedReasons(), recorder.ObserveRealtimeMetricFieldsOmitted,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeMetricFieldsOmitted.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeMetricFieldsOmitted) }},
		{"realtime_salt_widened_total", realtimeruntime.SaltWidenReasons(), recorder.ObserveRealtimeSaltWiden,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeSaltWidened.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeSaltWidened) }},
		{"realtime_early_slot_reads_total", observability.RealtimeEarlySlotReadResults(), recorder.ObserveRealtimeEarlySlotRead,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeEarlySlotReads.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeEarlySlotReads) }},
		{"realtime_channel_reads_total", controlplane.RealtimeChannelReadResults(), recorder.ObserveRealtimeChannelRead,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeChannelReads.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeChannelReads) }},
		{"realtime_slots_refused_total", realtimeperiod.RefusalDetails(), recorder.ObserveRealtimeSlotRefused,
			func(word string) float64 {
				return testutil.ToFloat64(recorder.phaseTwo.realtimeSlotsRefused.WithLabelValues(word))
			},
			func() int { return testutil.CollectAndCount(recorder.phaseTwo.realtimeSlotsRefused) }},
	} {
		family.observe("not_a_word_of_it")
		if got := family.series(); got != len(family.words) {
			t.Errorf("%s has %d series after a word outside its set, want its %d words'", family.name, got, len(family.words))
		}
		for _, word := range family.words {
			family.observe(word)
			if got := family.value(word); got != 1 {
				t.Errorf("%s{%s} = %v after one, want 1", family.name, word, got)
			}
		}
	}
}

// Each coverage gap a group carried in as it was taken over is counted, one series.
func TestTheRealtimeRuntimesCoverageGapsAreCounted(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	recorder.ObserveRealtimeCoverageGap()
	recorder.ObserveRealtimeCoverageGap()
	if got := testutil.ToFloat64(recorder.phaseTwo.realtimeCoverageGaps); got != 2 {
		t.Fatalf("realtime_coverage_gaps_total = %v after two, want 2", got)
	}
}

// A publication's switches are counted in their directions, each by how many items moved; both directions are
// series from the start, so a rate reads zero, not absent, before the first switch (016 B7).
func TestTheRealtimeRouteSwitchesAreCountedByDirection(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	if got := testutil.CollectAndCount(recorder.phaseTwo.realtimeRouteSwitches); got != len(controlplane.RealtimeRouteDirections()) {
		t.Fatalf("%d series before any switch, want one per direction", got)
	}
	recorder.ObserveRealtimeRouteSwitches(2, 1)
	recorder.ObserveRealtimeRouteSwitches(0, 3)
	for direction, want := range map[string]float64{controlplane.RealtimeRouteToRealtime: 2, controlplane.RealtimeRouteToPolled: 4} {
		if got := testutil.ToFloat64(recorder.phaseTwo.realtimeRouteSwitches.WithLabelValues(direction)); got != want {
			t.Errorf("realtime_route_switches_total{direction=%q} = %v, want %v", direction, got, want)
		}
	}
}

// A realtime period handed over is counted once by how it closed, and once under each reason its Plans read it PARTIAL
// by, however many Plans read it by that reason (016 B8 section 2); a word outside either closed set, or a reason no
// Plan read it by, is counted as nothing.
func TestARealtimePeriodIsCountedByHowItClosedAndEachReasonItWasPartialBy(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	closes := func(by string) float64 {
		return testutil.ToFloat64(recorder.phaseTwo.realtimePeriodCloses.WithLabelValues(by))
	}
	partial := func(reason string) float64 {
		return testutil.ToFloat64(recorder.phaseTwo.realtimePartialPeriods.WithLabelValues(reason))
	}
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: realtimeperiod.ClosedByWatermark, Plans: 3})
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: realtimeperiod.ClosedByClock, Plans: 3,
		PartialPlans: map[string]int{realtimeperiod.PeriodPartialClosedByClock: 3}})
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: realtimeperiod.ClosedByWatermark, Plans: 3,
		PartialPlans: map[string]int{realtimeperiod.PeriodPartialOverQuota: 2, realtimeperiod.PeriodPartialPlanAdded: 1,
			realtimeperiod.PeriodPartialCoverageGap: 0, "not_a_reason": 1}})
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: "not_a_way", Plans: 1})
	for by, want := range map[string]float64{realtimeperiod.ClosedByWatermark: 2, realtimeperiod.ClosedByClock: 1} {
		if got := closes(by); got != want {
			t.Errorf("realtime_period_closes_total{by=%q} = %v, want %v", by, got, want)
		}
	}
	for _, reason := range realtimeperiod.PeriodPartialReasons() {
		want := 0.0
		switch reason {
		case realtimeperiod.PeriodPartialClosedByClock, realtimeperiod.PeriodPartialOverQuota, realtimeperiod.PeriodPartialPlanAdded:
			want = 1
		}
		if got := partial(reason); got != want {
			t.Errorf("realtime_partial_periods_total{reason=%q} = %v, want %v", reason, got, want)
		}
	}
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimePeriodCloses), len(realtimeperiod.ClosedByValues()); got != want {
		t.Errorf("realtime_period_closes_total has %d series, want its %d ways", got, want)
	}
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimePartialPeriods), len(realtimeperiod.PeriodPartialReasons()); got != want {
		t.Errorf("realtime_partial_periods_total has %d series, want its %d reasons", got, want)
	}
}

// A realtime latency is counted on its path (016 B8 section 4): an event written 1.5 s after its point's message lands
// in the early path's 2 s bucket and not its 1 s one; a period handed over 70 s after its latest point's message in the
// close path's 120 s bucket and not its 60 s one, a period none of whose messages' timestamps is known not at all. A
// latency the clock puts before its message is counted as 0 and as a clock skew of its path, and a path outside the
// closed set is not counted.
func TestARealtimeLatencyIsCountedOnItsPathAndAClockSkewAsZero(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	histogram := func(path string) *dto.Histogram {
		t.Helper()
		var out dto.Metric
		if err := recorder.phaseTwo.realtimeLatency.WithLabelValues(path).(prometheus.Metric).Write(&out); err != nil {
			t.Fatal(err)
		}
		return out.GetHistogram()
	}
	below := func(h *dto.Histogram, bound float64) uint64 {
		for _, bucket := range h.GetBucket() {
			if bucket.GetUpperBound() == bound {
				return bucket.GetCumulativeCount()
			}
		}
		t.Fatalf("no bucket of bound %v", bound)
		return 0
	}
	handed := time.Unix(1_788_000_000, 0)
	recorder.ObserveRealtimeLatency(realtimeperiod.LatencyEarly, 1500*time.Millisecond)
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: realtimeperiod.ClosedByWatermark, HandedOverAt: handed,
		LatestCreateTimeMs: handed.Add(-70 * time.Second).UnixMilli()})
	recorder.ObserveRealtimePeriod(realtimeperiod.PeriodFacts{ClosedBy: realtimeperiod.ClosedByWatermark, HandedOverAt: handed})
	early, closing := histogram(realtimeperiod.LatencyEarly), histogram(realtimeperiod.LatencyClose)
	if early.GetSampleCount() != 1 || below(early, 1) != 0 || below(early, 2) != 1 {
		t.Fatalf("early: %d counted, %d within 1 s, %d within 2 s; want the one event of 1.5 s, within 2 s and not 1 s",
			early.GetSampleCount(), below(early, 1), below(early, 2))
	}
	if closing.GetSampleCount() != 1 || below(closing, 60) != 0 || below(closing, 120) != 1 {
		t.Fatalf("close: %d counted, %d within 60 s, %d within 120 s; want the one period of 70 s, within 120 s and not 60 s",
			closing.GetSampleCount(), below(closing, 60), below(closing, 120))
	}
	recorder.ObserveRealtimeLatency(realtimeperiod.LatencyEarly, -2*time.Second)
	recorder.ObserveRealtimeLatency("not_a_path", time.Second)
	if early := histogram(realtimeperiod.LatencyEarly); early.GetSampleCount() != 2 || below(early, 0.1) != 1 || early.GetSampleSum() != 1.5 {
		t.Fatalf("early after a skew: %d counted, %d within 0.1 s, %v s in all; want it counted as 0, 1.5 s in all",
			early.GetSampleCount(), below(early, 0.1), early.GetSampleSum())
	}
	skews := testutil.ToFloat64(recorder.phaseTwo.realtimeLatencyClockSkews.WithLabelValues(realtimeperiod.LatencyEarly))
	closeSkews := testutil.ToFloat64(recorder.phaseTwo.realtimeLatencyClockSkews.WithLabelValues(realtimeperiod.LatencyClose))
	if skews != 1 || closeSkews != 0 {
		t.Fatalf("clock skews early %v, close %v; want the one on the early path", skews, closeSkews)
	}
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimeLatency), len(realtimeperiod.LatencyPaths()); got != want {
		t.Fatalf("realtime_latency_seconds has %d series, want its %d paths'", got, want)
	}
}

// The salt mode's gauges are a Control Leader's readings: held_groups has a series for each word of the closed set and
// none for a word outside it, and a replica that stops leading reads 0 groups split by salt and 0 held by any word -
// every replica's series are summed or maxed by whoever reads whether salt is off everywhere, and the last value of a
// term that ended is not an answer about the fleet now.
func TestTheSaltModesGaugesHoldTheClosedSetAndGoToZeroOnSteppingDown(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	held := map[string]int{"not_a_word_of_it": 3}
	for index, reason := range controlplane.RealtimeSaltHeldReasons() {
		held[reason] = index + 1
	}
	recorder.SetRealtimeSaltModes(2, held)
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimeSaltHeld), len(controlplane.RealtimeSaltHeldReasons()); got != want {
		t.Fatalf("realtime_salt_held_groups has %d series after a word outside its set, want its %d words'", got, want)
	}
	for index, reason := range controlplane.RealtimeSaltHeldReasons() {
		if got := testutil.ToFloat64(recorder.phaseTwo.realtimeSaltHeld.WithLabelValues(reason)); got != float64(index+1) {
			t.Fatalf("realtime_salt_held_groups{%s} = %v, want %d", reason, got, index+1)
		}
	}
	if got := testutil.ToFloat64(recorder.phaseTwo.realtimeSaltGroups); got != 2 {
		t.Fatalf("realtime_salt_groups = %v, want 2", got)
	}
	recorder.ControlLeaderStepDown()
	if got := testutil.ToFloat64(recorder.phaseTwo.realtimeSaltGroups); got != 0 {
		t.Fatalf("realtime_salt_groups = %v after stepping down, want 0", got)
	}
	for _, reason := range controlplane.RealtimeSaltHeldReasons() {
		if got := testutil.ToFloat64(recorder.phaseTwo.realtimeSaltHeld.WithLabelValues(reason)); got != 0 {
			t.Fatalf("realtime_salt_held_groups{%s} = %v after stepping down, want 0", reason, got)
		}
	}
}
