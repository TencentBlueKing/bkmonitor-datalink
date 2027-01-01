// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

const group = execution.QueryGroupIdentity("realtime-group")

func heldBuckets(t *testing.T, early int, share uint64, plans ...realtimeperiod.HeldPlan) *realtimeperiod.PeriodBuckets {
	t.Helper()
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: early})
	if err := buckets.Hold(group, plans, share, time.Time{}); err != nil {
		t.Fatal(err)
	}
	return buckets
}

func add(t *testing.T, buckets *realtimeperiod.PeriodBuckets, plan execution.PlanIdentity, points ...realtimeinput.Point) {
	t.Helper()
	for _, point := range points {
		if got := buckets.Add(group, []execution.PlanIdentity{plan}, point); got != realtimeperiod.AddAccepted {
			t.Fatalf("point %+v: %q, want accepted", point, got)
		}
	}
}

func take(t *testing.T, buckets *realtimeperiod.PeriodBuckets, start int64) realtimeperiod.PeriodInput {
	t.Helper()
	input, ok := buckets.Take(group, start)
	if !ok {
		t.Fatalf("period %d: nothing to take", start)
	}
	return input
}

// A point crosses a level as the Plan's own detection judges the record's
// value: at or above 90 the fatal level and the warning, at or above 50 the
// warning alone, below it neither (the levels in the Plan's order, fatal
// first).
func TestAPointCrossesTheLevelsThePlansDetectionJudgesItsValueToCross(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	for _, cell := range []struct {
		value float64
		want  []bool
	}{
		{40, []bool{false, false}}, {49.999999, []bool{false, false}}, {50, []bool{false, true}},
		{89.9, []bool{false, true}}, {90, []bool{true, true}}, {120, []bool{true, true}},
	} {
		buckets := heldBuckets(t, 4, 1<<20, plan)
		add(t, buckets, plan.Identity, at("a", cell.value, periodStart, 5))
		records := take(t, buckets, periodStart).Records[plan.Identity]
		if len(records) != 1 || !slices.Equal(records[0].Crossed, cell.want) {
			t.Fatalf("value %v: records %+v, want one crossing %v", cell.value, records, cell.want)
		}
	}
}

// A series' record of a period is its first point to cross a level - not a
// later one crossing more, and not its last - and, when no point crossed,
// its last point; each series of the period one record, by Plan.
func TestASeriesRecordIsItsFirstCrossingPointElseItsLast(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	add(t, buckets, plan.Identity,
		at("crossing", 40, periodStart, 1),
		at("crossing", 60, periodStart, 2),
		at("crossing", 95, periodStart, 3),
		at("crossing", 30, periodStart, 4),
		at("quiet", 10, periodStart, 1),
		at("quiet", 20, periodStart, 59),
		// Read from another partition after a later one: the last by event
		// time, not by arrival.
		at("reordered", 20, periodStart, 59),
		at("reordered", 10, periodStart, 1),
	)
	input := take(t, buckets, periodStart)
	if input.Start != periodStart || input.Partial != "" {
		t.Fatalf("period %+v, want the one starting at %d, read whole", input, periodStart)
	}
	byHost := map[string]realtimeperiod.PeriodRecord{}
	for _, record := range input.Records[plan.Identity] {
		byHost[record.Point.Labels[0].Value] = record
	}
	if len(byHost) != 3 || len(input.Records[plan.Identity]) != 3 {
		t.Fatalf("records %+v, want one for each of the three series", input.Records)
	}
	if got := byHost["crossing"]; got.Point.Value != 60 || got.Point.EventTimeMs != (periodStart+2)*1000 ||
		!slices.Equal(got.Crossed, []bool{false, true}) {
		t.Fatalf("the crossing series' record %+v, want its first crossing point, 60 at second 2, the warning", got)
	}
	if got := byHost["quiet"]; got.Point.Value != 20 || got.Point.EventTimeMs != (periodStart+59)*1000 ||
		!slices.Equal(got.Crossed, []bool{false, false}) {
		t.Fatalf("the quiet series' record %+v, want its last point, 20 at second 59, crossing nothing", got)
	}
	if got := byHost["reordered"]; got.Point.Value != 20 || got.Point.EventTimeMs != (periodStart+59)*1000 {
		t.Fatalf("the reordered series' record %+v, want its last point by event time, 20 at second 59", got)
	}
}

// Points of the next period are that period's: a period taken hands over
// its own records and none of the next's.
func TestAPeriodIsItsOwnPointsOnly(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	add(t, buckets, plan.Identity,
		at("a", 10, periodStart, 59),
		at("a", 70, periodStart+60, 0),
	)
	first := take(t, buckets, periodStart)
	if records := first.Records[plan.Identity]; len(records) != 1 || records[0].Point.Value != 10 {
		t.Fatalf("first period's records %+v, want its own point, 10", records)
	}
	second := take(t, buckets, periodStart+60)
	if records := second.Records[plan.Identity]; len(records) != 1 || records[0].Point.Value != 70 {
		t.Fatalf("next period's records %+v, want its own point, 70", records)
	}
}

// A series' first point to cross a level in a period is handed to the early
// writer, once: not its later crossings in the period, and again for the
// next period's first. A point that finds the queue full is still filed and
// accepted, the early point not made counted.
func TestAPointFirstToCrossInItsPeriodGoesEarlyOnce(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 1, 1<<20, plan)
	add(t, buckets, plan.Identity,
		at("a", 10, periodStart, 1),
		at("a", 60, periodStart, 2),
		at("a", 95, periodStart, 3),
	)
	select {
	case early := <-buckets.Early():
		if early.Plan != plan.Identity || early.PeriodStart != periodStart || early.Point.Value != 60 ||
			!slices.Equal(early.Crossed, []bool{false, true}) || early.QueryGroup != group {
			t.Fatalf("early point %+v, want the first crossing, 60, of the period at %d", early, periodStart)
		}
	default:
		t.Fatal("no early point for the series' first crossing")
	}
	select {
	case early := <-buckets.Early():
		t.Fatalf("a second early point %+v in the same period", early)
	default:
	}
	add(t, buckets, plan.Identity, at("a", 70, periodStart+60, 1))
	if early := <-buckets.Early(); early.PeriodStart != periodStart+60 || early.Point.Value != 70 {
		t.Fatalf("next period's early point %+v, want 70 of the period at %d", early, periodStart+60)
	}
	// The queue holds one: the second series' early point fills it, the
	// third's finds it full and is filed all the same.
	add(t, buckets, plan.Identity,
		at("b", 60, periodStart+60, 2),
		at("c", 60, periodStart+60, 3),
	)
	if dropped := buckets.Stats().EarlyDropped; dropped != 1 {
		t.Fatalf("early points dropped %d, want 1", dropped)
	}
	if records := take(t, buckets, periodStart+60).Records[plan.Identity]; len(records) != 3 {
		t.Fatalf("records %+v, want the three series, the one not made early filed too", records)
	}
}

// A series with no bucket yet in a group whose share is taken is dropped as
// over_quota and the group's period read PARTIAL for it; a series already
// filed is filed on. The share is what each series holds: its identity and,
// for each period it is filed in, each Plan's levels.
func TestASeriesPastTheShareIsDroppedAndItsPeriodReadPartial(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	probe := heldBuckets(t, 4, 1<<20, plan)
	add(t, probe, plan.Identity, at("a", 10, periodStart, 1))
	one := probe.HeldBytes(group)
	if one == 0 {
		t.Fatal("a filed series holds nothing of the share")
	}
	buckets := heldBuckets(t, 4, 2*one, plan)
	add(t, buckets, plan.Identity,
		at("a", 10, periodStart, 1),
		at("b", 10, periodStart, 1),
	)
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("c", 10, periodStart, 2)); got != realtimeperiod.AddOverQuota {
		t.Fatalf("a third series past a share of two: %q, want over_quota", got)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 95, periodStart, 3)); got != realtimeperiod.AddAccepted {
		t.Fatalf("a series already filed: %q, want accepted", got)
	}
	// A series filed in an open period is filed in the next one with the
	// share taken: it holds its record of the period, not a new series'.
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart+60, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("a series filed in the period before, in the next with the share taken: %q, want accepted", got)
	}
	input := take(t, buckets, periodStart)
	if input.Partial != realtimeperiod.PeriodPartialOverQuota || len(input.Records[plan.Identity]) != 2 {
		t.Fatalf("period %+v, want the two series filed, read PARTIAL as over_quota", input)
	}
	if next := take(t, buckets, periodStart+60); next.Partial != "" || len(next.Records[plan.Identity]) != 1 {
		t.Fatalf("next period %+v, want the one series filed, read whole", next)
	}
	if held := buckets.HeldBytes(group); held != 0 {
		t.Fatalf("the periods handed over still hold %d bytes of the share, want none", held)
	}
}

// A point of a period already handed over is dropped as late_after_close,
// the period left as it was; one of a period committed before the group was
// taken over is replay_skipped.
func TestAPointOfAClosedPeriodIsLateAndOneOfACommittedPeriodIsSkipped(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	add(t, buckets, plan.Identity, at("a", 10, periodStart, 1))
	take(t, buckets, periodStart)
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 95, periodStart, 30)); got != realtimeperiod.AddLateAfterClose {
		t.Fatalf("a point of the period handed over: %q, want late_after_close", got)
	}
	if again, ok := buckets.Take(group, periodStart); !ok || len(again.Records[plan.Identity]) != 1 ||
		again.Records[plan.Identity][0].Point.Value != 10 {
		t.Fatalf("the period handed over, taken again after a late point: %+v, want it as it was handed over", again)
	}
	// Taken over with its Progress at the period starting 120 s on: the
	// replay's points of the periods before it are skipped, and held again
	// with an earlier one, the later still holds.
	taken := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	for _, committed := range []int64{periodStart + 120, periodStart + 60} {
		if err := taken.Hold(group, []realtimeperiod.HeldPlan{plan}, 1<<20, time.Unix(committed, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if got := taken.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart+60, 1)); got != realtimeperiod.AddReplaySkipped {
		t.Fatalf("a point of a period committed before the takeover: %q, want replay_skipped", got)
	}
	if got := taken.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart+120, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("a point of the first period not committed: %q, want accepted", got)
	}
}

// A point of a group not held, or for a Plan the group does not hold, is
// dropped as not_held; a group let go of holds nothing.
func TestAPointOfAGroupOrPlanNotHeldIsDropped(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	if got := buckets.Add("another-group", []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart, 1)); got != realtimeperiod.AddNotHeld {
		t.Fatalf("a group not held: %q, want not_held", got)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{planOf("8")}, at("a", 10, periodStart, 1)); got != realtimeperiod.AddNotHeld {
		t.Fatalf("a Plan the group does not hold: %q, want not_held", got)
	}
	add(t, buckets, plan.Identity, at("a", 10, periodStart, 1))
	buckets.Release(group)
	if held := buckets.HeldBytes(group); held != 0 {
		t.Fatalf("a group let go of holds %d bytes", held)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart, 2)); got != realtimeperiod.AddNotHeld {
		t.Fatalf("a group let go of: %q, want not_held", got)
	}
	if stats := buckets.Stats(); stats.NotHeld != 3 {
		t.Fatalf("not held %d, want 3", stats.NotHeld)
	}
}

// A Plan is held with its compiled Plan and its realtime facts, each its
// own: what a point that goes early is judged and recorded by, as the
// period's Slot judges and records it (016 B5). Held without them, with
// another strategy's or tenant's compiled Plan, or with facts that are a
// polled Plan's, another tenant's or business's, or of another revision
// than they say, it is refused, and nothing is held.
func TestAPlanIsHeldWithItsOwnCompiledPlanAndRealtimeFacts(t *testing.T) {
	factsOf := func(tenant, business string) execution.QueryPlanFacts {
		facts := realtimeFacts(t)
		facts.TenantID, facts.BusinessID, facts.QueryRevision = tenant, business, ""
		built, err := execution.BuildQueryPlanFacts(facts)
		if err != nil {
			t.Fatal(err)
		}
		return built
	}
	polled, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderUQ, ProviderRouteRef: "route",
		TenantID: "tenant", BusinessID: "2", SpaceScope: "bkcc__2", QueryList: []execution.QueryClause{{DataSource: "bkmonitor",
			TableID: "system.cpu", FieldName: "usage", ReferenceName: "a", Driver: "influxdb", TimeField: "time",
			Dimensions:      []string{"host"},
			TimeAggregation: execution.QueryFunction{Method: "avg", Position: 0, Window: "60s"}}},
		MetricMerge: "a", StepMillis: 60_000, AlignmentMillis: 60_000, Timezone: "UTC", Normalization: realtimeFacts(t).Normalization})
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*realtimeperiod.HeldPlan){
		"no compiled Plan":                 func(plan *realtimeperiod.HeldPlan) { plan.Compiled = nil },
		"another strategy's compiled Plan": func(plan *realtimeperiod.HeldPlan) { plan.Compiled = thresholdPlan(t, "8") },
		"another tenant's compiled Plan": func(plan *realtimeperiod.HeldPlan) {
			plan.Identity.TenantID, plan.Facts = "other", factsOf("other", "2")
		},
		"no facts":                  func(plan *realtimeperiod.HeldPlan) { plan.Facts = execution.QueryPlanFacts{} },
		"a polled Plan's facts":     func(plan *realtimeperiod.HeldPlan) { plan.Facts = polled },
		"another tenant's facts":    func(plan *realtimeperiod.HeldPlan) { plan.Facts = factsOf("other", "2") },
		"another business's facts":  func(plan *realtimeperiod.HeldPlan) { plan.Facts = factsOf("tenant", "3") },
		"facts of another revision": func(plan *realtimeperiod.HeldPlan) { plan.Facts.QueryRevision = factsOf("tenant", "3").QueryRevision },
	} {
		plan := heldPlan(t, "7", "cpu_usage")
		change(&plan)
		buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
		if err := buckets.Hold(group, []realtimeperiod.HeldPlan{plan}, 1<<20, time.Time{}); err == nil {
			t.Errorf("%s: held, want refused", name)
		}
		if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 10, periodStart, 1)); got != realtimeperiod.AddNotHeld {
			t.Errorf("%s: a point %q, want not_held: a refused Hold holds nothing", name, got)
		}
	}
	whole := heldPlan(t, "7", "cpu_usage")
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{whole}, 1<<20, time.Time{}); err != nil {
		t.Fatalf("a Plan with its own compiled Plan and facts: %v, want held", err)
	}
	add(t, buckets, whole.Identity, at("a", 10, periodStart, 1))
}

// A Plan's held revision is what its points' crossings are judged by: its levels' detections, in the Plan's order. The
// same Plan compiled again is held at the same revision; one whose fatal or warning threshold moved is held at another,
// so the records its old levels chose are let go of as it is held again; one whose trigger alone changed is held at the
// same, its records still the points that crossed (016 B6). A Plan not compiled has none.
func TestAPlansHeldRevisionIsItsLevelsDetectionInOrder(t *testing.T) {
	revision := func(plan *strategy.CompiledPlan) string {
		t.Helper()
		got, err := realtimeperiod.HeldRevision(plan)
		if err != nil || got == "" {
			t.Fatalf("held revision %q err %v", got, err)
		}
		return got
	}
	first := revision(thresholdPlan(t, "7"))
	if again := revision(thresholdPlan(t, "7")); again != first {
		t.Errorf("the same Plan compiled again held at %q, want %q", again, first)
	}
	for name, plan := range map[string]*strategy.CompiledPlan{
		"its fatal threshold moved":   thresholdPlanOf(t, "7", nil, "95", warningAt, 1),
		"its warning threshold moved": thresholdPlanOf(t, "7", nil, fatalAt, "60", 1),
		"its thresholds swapped":      thresholdPlanOf(t, "7", nil, warningAt, fatalAt, 1),
	} {
		if moved := revision(plan); moved == first {
			t.Errorf("%s: held at %q, the same as before", name, moved)
		}
	}
	if triggered := revision(thresholdPlanOf(t, "7", nil, fatalAt, warningAt, 2)); triggered != first {
		t.Errorf("its trigger alone changed: held at %q, want %q", triggered, first)
	}
	if got, err := realtimeperiod.HeldRevision(nil); err == nil {
		t.Errorf("a Plan not compiled held at %q, want refused", got)
	}
}

// A realtime Plan's held revision takes in its realtime part too: which points are filed for it - the metric they
// carry, the condition groups their series passes - is judged on the point stream and nowhere after, so a Plan whose
// metric or conditions changed, its thresholds as they were, lets go of the records its old part filed as it is held
// again, rather than hand them over as its new part's (016 B6). The same part compiled again is the same
// revision.
func TestAPlansHeldRevisionTakesInItsRealtimePart(t *testing.T) {
	revision := func(plan *strategy.CompiledPlan) string {
		t.Helper()
		got, err := realtimeperiod.HeldRevision(plan)
		if err != nil || got == "" {
			t.Fatalf("held revision %q err %v", got, err)
		}
		return got
	}
	conditions := func(values ...string) [][]contract.RealtimeConditionV2 {
		return [][]contract.RealtimeConditionV2{{{Key: "host", Method: contract.RealtimeConditionEq, Values: values}}}
	}
	first := revision(realtimePlanOf(t, "7", "cpu_usage", conditions("a", "b")))
	if again := revision(realtimePlanOf(t, "7", "cpu_usage", conditions("a", "b"))); again != first {
		t.Errorf("the same realtime part compiled again held at %q, want %q", again, first)
	}
	for name, plan := range map[string]*strategy.CompiledPlan{
		"its metric changed":           realtimePlanOf(t, "7", "mem_usage", conditions("a", "b")),
		"a condition's value changed":  realtimePlanOf(t, "7", "cpu_usage", conditions("a", "c")),
		"its conditions dropped":       realtimePlanOf(t, "7", "cpu_usage", nil),
		"its realtime part not frozen": thresholdPlan(t, "7"),
	} {
		if moved := revision(plan); moved == first {
			t.Errorf("%s: held at %q, the same as before", name, moved)
		}
	}
	// The space filter is judged on the point stream too (016 B15): a route that changed is a part that changed, and
	// none is the part as it was.
	unscoped := revision(realtimePlanOf(t, "7", "cpu_usage", nil))
	if scoped := revision(realtimeScopedPlanOf(t, "7", "cpu_usage",
		contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "2"}}))); scoped == unscoped {
		t.Errorf("read under a space filter: held at %q, the same as with none", scoped)
	}
	if none := revision(realtimeScopedPlanOf(t, "7", "cpu_usage", nil)); none != unscoped {
		t.Errorf("no space filter: held at %q, want %q as before", none, unscoped)
	}
}

// A Plan held again whose thresholds are as they were but one of whose conditions changed is held at another revision,
// so its records of the open period - filed under the condition it no longer has - are let go of, and the period reads
// PARTIAL for it as plan_changed rather than handing them over as its new condition's (016 B6).
func TestAPlanHeldAgainWithAnotherConditionLetsGoOfItsRecordsOfTheOpenPeriod(t *testing.T) {
	evaluator, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		t.Fatal(err)
	}
	held := func(host string) realtimeperiod.HeldPlan {
		t.Helper()
		compiled := realtimePlanOf(t, "7", "cpu_usage",
			[][]contract.RealtimeConditionV2{{{Key: "host", Method: contract.RealtimeConditionEq, Values: []string{host}}}})
		revision, err := realtimeperiod.HeldRevision(compiled)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := evaluator.PreparePlan(compiled)
		if err != nil {
			t.Fatal(err)
		}
		return realtimeperiod.HeldPlan{Identity: planOf("7"), Revision: revision, Metric: "cpu_usage", Levels: 2,
			Judge: realtimeperiod.DetectJudge{Evaluator: evaluator, Prepared: prepared}, Compiled: compiled, Facts: realtimeFacts(t)}
	}
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{Now: func() time.Time { return time.Unix(periodStart+30, 0) }})
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{held("a")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 10, periodStart, 1))
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{held("b")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	period, taken := buckets.Take(group, periodStart)
	if !taken || len(period.Records[planOf("7")]) != 0 || period.PlanPartial[planOf("7")] != realtimeperiod.PeriodPartialPlanChanged {
		t.Fatalf("period = %+v (taken %v), want the Plan's old records let go of and the period plan_changed for it", period, taken)
	}
}

// Two Plans of a group each keep their own record of a series: a point
// crossing one Plan's levels and not the other's is the first's record and
// leaves the other's on its last point.
func TestEachPlanKeepsItsOwnRecordOfASeries(t *testing.T) {
	low, high := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, low, high)
	both := []execution.PlanIdentity{low.Identity, high.Identity}
	for _, point := range []realtimeinput.Point{at("a", 60, periodStart, 1), at("a", 10, periodStart, 2)} {
		if got := buckets.Add(group, both, point); got != realtimeperiod.AddAccepted {
			t.Fatalf("%q", got)
		}
	}
	if got := buckets.Add(group, []execution.PlanIdentity{high.Identity}, at("a", 20, periodStart, 3)); got != realtimeperiod.AddAccepted {
		t.Fatalf("%q", got)
	}
	input := take(t, buckets, periodStart)
	if records := input.Records[low.Identity]; len(records) != 1 || records[0].Point.Value != 60 {
		t.Fatalf("Plan 7's records %+v, want its first crossing, 60", records)
	}
	if records := input.Records[high.Identity]; len(records) != 1 || records[0].Point.Value != 60 {
		t.Fatalf("Plan 8's records %+v, want its first crossing, 60", records)
	}
	// A Plan the third point was not for keeps the record it had.
	if records := input.Records[low.Identity]; records[0].Point.EventTimeMs != (periodStart+1)*1000 {
		t.Fatalf("Plan 7's record %+v moved with a point that was not its", records[0])
	}
}

// The goroutine of every partition files at once: no point is lost and
// each series one record.
func TestPointsFiledFromManyGoroutinesAtOnceAreAllFiled(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 1<<10, 1<<24, plan)
	var wg sync.WaitGroup
	for partition := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range 250 {
				point := at(fmt.Sprintf("host-%d-%d", partition, index), float64(index%100), periodStart, int64(index%60))
				if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, point); got != realtimeperiod.AddAccepted {
					t.Errorf("%q", got)
				}
			}
		}()
	}
	wg.Wait()
	if records := take(t, buckets, periodStart).Records[plan.Identity]; len(records) != 1000 {
		t.Fatalf("%d records, want the 1000 series filed from four goroutines", len(records))
	}
}

// reholdingJudge holds the group again with the Plans given as it judges -
// what a worker's Hold does between a point's judgement and its filing -
// and then judges as inner does.
type reholdingJudge struct {
	hold  func()
	inner realtimeperiod.LevelJudge
}

func (judge reholdingJudge) Crossed(ctx context.Context, value float64) ([]bool, error) {
	judge.hold()
	return judge.inner.Crossed(ctx, value)
}

// A Plan the group stops holding while a point is judged for it is not
// filed for: its record is let go of with it, the Plans still held filed.
func TestAPlanLetGoOfWhileAPointIsJudgedIsNotFiledFor(t *testing.T) {
	kept := heldPlan(t, "8", "cpu_usage")
	dropped := heldPlan(t, "7", "cpu_usage")
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	inner := dropped.Judge
	dropped.Judge = reholdingJudge{inner: inner, hold: func() {
		if err := buckets.Hold(group, []realtimeperiod.HeldPlan{kept}, 1<<20, time.Time{}); err != nil {
			t.Error(err)
		}
	}}
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{dropped, kept}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{dropped.Identity, kept.Identity}, at("a", 60, periodStart, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("%q, want accepted for the Plan still held", got)
	}
	input := take(t, buckets, periodStart)
	if records := input.Records[dropped.Identity]; len(records) != 0 {
		t.Fatalf("the Plan let go of has records %+v", records)
	}
	if records := input.Records[kept.Identity]; len(records) != 1 {
		t.Fatalf("the Plan still held has records %+v, want one", records)
	}
}

// Held again, a Plan whose revision changed lets go of its records of the
// open periods, which it reads PARTIAL as plan_changed - its records were
// taken by its levels before, and another point may cross the new ones -
// and files from its next point; the group's other Plans read them whole,
// and a Plan of the same revision keeps its records.
func TestAPlanHeldAgainWithAnotherRevisionLetsGoOfItsRecordsAndReadsItsPeriodsPartial(t *testing.T) {
	changed, same := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, changed, same)
	both := []execution.PlanIdentity{changed.Identity, same.Identity}
	for _, point := range []realtimeinput.Point{at("a", 60, periodStart, 1), at("b", 10, periodStart, 1)} {
		if got := buckets.Add(group, both, point); got != realtimeperiod.AddAccepted {
			t.Fatalf("%q", got)
		}
	}
	revised := changed
	revised.Revision = "r2"
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{revised, same}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, changed.Identity, at("c", 20, periodStart, 2))
	input := take(t, buckets, periodStart)
	if input.Partial != "" || input.PlanPartial[changed.Identity] != realtimeperiod.PeriodPartialPlanChanged ||
		input.PlanPartial[same.Identity] != "" {
		t.Fatalf("period %+v, want the revised Plan alone to read it PARTIAL as plan_changed", input)
	}
	if records := input.Records[changed.Identity]; len(records) != 1 || records[0].Point.Labels[0].Value != "c" {
		t.Fatalf("the revised Plan's records %+v, want only its point filed after it was held again", records)
	}
	if records := input.Records[same.Identity]; len(records) != 2 {
		t.Fatalf("the Plan of the same revision's records %+v, want both it had", records)
	}
	unchanged := heldBuckets(t, 4, 1<<20, same)
	add(t, unchanged, same.Identity, at("a", 60, periodStart, 1))
	if err := unchanged.Hold(group, []realtimeperiod.HeldPlan{same}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if input := take(t, unchanged, periodStart); input.Partial != "" || len(input.PlanPartial) != 0 || len(input.Records[same.Identity]) != 1 {
		t.Fatalf("held again with the same revision: %+v, want its record, read whole", input)
	}
	// A period the group reads PARTIAL keeps that reason beside a Plan's
	// own: the first a period is read PARTIAL for is the one it is counted
	// by.
	full := heldBuckets(t, 4, 0, changed)
	if got := full.Add(group, []execution.PlanIdentity{changed.Identity}, at("a", 10, periodStart, 1)); got != realtimeperiod.AddOverQuota {
		t.Fatalf("a series past a share of none: %q, want over_quota", got)
	}
	if err := full.Hold(group, []realtimeperiod.HeldPlan{revised}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, full, changed.Identity, at("a", 10, periodStart, 2))
	if err := full.Hold(group, []realtimeperiod.HeldPlan{changed}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if input := take(t, full, periodStart); input.Partial != realtimeperiod.PeriodPartialOverQuota ||
		input.PlanPartial[changed.Identity] != realtimeperiod.PeriodPartialPlanChanged {
		t.Fatalf("a period over quota, then its Plan held with another revision: %+v, want the group's over_quota and the Plan's plan_changed", input)
	}
}

// clocked is buckets whose clock reads now.
func clocked(t *testing.T, now int64, share uint64, plans ...realtimeperiod.HeldPlan) *realtimeperiod.PeriodBuckets {
	t.Helper()
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4,
		Now: func() time.Time { return time.Unix(now, 0) }})
	if err := buckets.Hold(group, plans, share, time.Time{}); err != nil {
		t.Fatal(err)
	}
	return buckets
}

// A period handed over stays handed over until its Slot commits it: taken
// again - a Slot retried after its attempt failed - it is the same input,
// its points still late; committed, or past the committedBefore the group is
// held with, it is gone. The share it held is given back as it is first
// handed over.
func TestAPeriodTakenAgainIsTheSameUntilCommitted(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	add(t, buckets, plan.Identity, at("a", 60, periodStart, 1), at("b", 10, periodStart, 2))
	first := take(t, buckets, periodStart)
	if held := buckets.HeldBytes(group); held != 0 {
		t.Fatalf("the period handed over holds %d bytes, want none", held)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("c", 10, periodStart, 3)); got != realtimeperiod.AddLateAfterClose {
		t.Fatalf("a point of the period handed over: %q, want late_after_close", got)
	}
	again := take(t, buckets, periodStart)
	if !reflect.DeepEqual(first, again) {
		t.Fatalf("taken again:\n%+v\nwant the input first handed over:\n%+v", again, first)
	}
	buckets.Commit(group, periodStart)
	if _, ok := buckets.Take(group, periodStart); ok {
		t.Fatal("a period committed was handed over again")
	}
	held := heldBuckets(t, 4, 1<<20, plan)
	add(t, held, plan.Identity, at("a", 60, periodStart, 1))
	take(t, held, periodStart)
	if err := held.Hold(group, []realtimeperiod.HeldPlan{plan}, 1<<20, time.Unix(periodStart+60, 0)); err != nil {
		t.Fatal(err)
	}
	if _, ok := held.Take(group, periodStart); ok {
		t.Fatal("a period before the committedBefore the group was held with was handed over again")
	}
}

// A Plan the group is held with anew, its points read already, has not
// seen the points of the periods that began before it was held: it reads
// them PARTIAL as plan_added, and the Plans held before read them whole; a
// period beginning after it was held it reads whole.
func TestAPlanAddedToAHeldGroupReadsThePeriodsBegunBeforePartial(t *testing.T) {
	old, added := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	buckets := clocked(t, periodStart+30, 1<<20, old)
	add(t, buckets, old.Identity, at("a", 60, periodStart, 1))
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{old, added}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	both := []execution.PlanIdentity{old.Identity, added.Identity}
	for _, point := range []realtimeinput.Point{at("a", 10, periodStart, 40), at("a", 10, periodStart+60, 1)} {
		if got := buckets.Add(group, both, point); got != realtimeperiod.AddAccepted {
			t.Fatalf("%q", got)
		}
	}
	input := take(t, buckets, periodStart)
	if input.Partial != "" || input.PlanPartial[added.Identity] != realtimeperiod.PeriodPartialPlanAdded ||
		input.PlanPartial[old.Identity] != "" {
		t.Fatalf("the period begun before the Plan was held: %+v, want it PARTIAL as plan_added for that Plan alone", input)
	}
	if next := take(t, buckets, periodStart+60); len(next.PlanPartial) != 0 || next.Partial != "" {
		t.Fatalf("the period begun after the Plan was held: %+v, want it read whole", next)
	}
	// The group's first Hold is its takeover, which the replay from
	// committedBefore covers: no Plan of it reads anything PARTIAL for it.
	if first := take(t, clocked(t, periodStart+30, 1<<20, old), periodStart); len(first.PlanPartial) != 0 {
		t.Fatalf("a group first held: %+v, want its Plans to read it whole", first)
	}
}

// A point judged for a Plan the group is held with again, with another
// revision, before it is filed was judged by the levels the Plan no longer
// has: it is not filed for it, and the Plan reads the point's period
// PARTIAL as plan_changed - a period begun after the Hold too, which the Hold
// itself did not mark.
func TestAPointJudgedBeforeItsPlanWasHeldWithAnotherRevisionIsNotFiledForIt(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	revised := plan
	revised.Revision = "r2"
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4,
		Now: func() time.Time { return time.Unix(periodStart, 0) }})
	stale := plan
	stale.Judge = reholdingJudge{inner: plan.Judge, hold: func() {
		if err := buckets.Hold(group, []realtimeperiod.HeldPlan{revised}, 1<<20, time.Time{}); err != nil {
			t.Error(err)
		}
	}}
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{stale}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{plan.Identity}, at("a", 95, periodStart+60, 1)); got != realtimeperiod.AddPlanRevised {
		t.Fatalf("a point judged by the Plan's levels before it was held with another revision: %q, want plan_revised", got)
	}
	if stats := buckets.Stats(); stats.NotHeld != 0 {
		t.Fatalf("a Plan held with another revision as its point was judged counted %d points not held, want none: it is held", stats.NotHeld)
	}
	input := take(t, buckets, periodStart+60)
	if len(input.Records[plan.Identity]) != 0 || input.PlanPartial[plan.Identity] != realtimeperiod.PeriodPartialPlanChanged {
		t.Fatalf("the point's period %+v, want no record and the Plan reading it PARTIAL as plan_changed", input)
	}
}

// failingJudge judges nothing.
type failingJudge struct{}

func (failingJudge) Crossed(context.Context, float64) ([]bool, error) {
	return nil, fmt.Errorf("the judgement failed")
}

// A record holds its Plan's levels of the share whatever its first point's
// judgement came to: one whose judgement failed holds as much as one judged,
// and crosses none of the Plan's levels.
func TestARecordHoldsItsPlansLevelsWhateverItsJudgement(t *testing.T) {
	judged := heldPlan(t, "7", "cpu_usage")
	failing := judged
	failing.Judge = failingJudge{}
	one, other := heldBuckets(t, 4, 1<<20, judged), heldBuckets(t, 4, 1<<20, failing)
	add(t, one, judged.Identity, at("a", 10, periodStart, 1))
	add(t, other, failing.Identity, at("a", 10, periodStart, 1))
	if a, b := one.HeldBytes(group), other.HeldBytes(group); a != b {
		t.Fatalf("a record judged holds %d bytes, one whose judgement failed %d: want the same", a, b)
	}
	if failed := other.Stats().JudgeFailed; failed != 1 {
		t.Fatalf("judgements failed %d, want 1", failed)
	}
	if records := take(t, other, periodStart).Records[failing.Identity]; len(records) != 1 ||
		!slices.Equal(records[0].Crossed, []bool{false, false}) {
		t.Fatalf("records %+v, want one crossing neither of the Plan's two levels", records)
	}
}

// A period passed over - a later one handed over first, as when the earlier
// period's Slot was given up - is counted, with its records, so a reading
// tells a period skipped from one with nothing in it.
func TestAPeriodPassedOverIsCounted(t *testing.T) {
	plan := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, plan)
	add(t, buckets, plan.Identity, at("a", 10, periodStart, 1), at("b", 10, periodStart, 2), at("a", 10, periodStart+60, 1))
	take(t, buckets, periodStart+60)
	if stats := buckets.Stats(); stats.PeriodsPassedOver != 1 || stats.RecordsPassedOver != 2 {
		t.Fatalf("passed over %d periods and %d records, want 1 and 2", stats.PeriodsPassedOver, stats.RecordsPassedOver)
	}
}

// An event written early is noted on the record of the point it was judged
// on, and the period hands it over with the record: a later point that
// crosses leaves both as they were, and a series none was written for has
// none (016 B5 section 3).
func TestAnEarlyEventIsNotedOnItsRecordAndHandedOverWithIt(t *testing.T) {
	buckets := heldBuckets(t, 4, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 95, periodStart, 12))
	early := <-buckets.Early()
	if early.Point.Labels[0].Value != "a" {
		t.Fatalf("fixture: the first early point is %+v", early.Point)
	}
	event := realtimeperiod.EarlyEvent{EventID: "early-a", EventTimeMs: early.Point.EventTimeMs}
	if !buckets.NoteEarly(group, planOf("7"), periodStart, early.Point.Identity(), event) {
		t.Fatal("the early event was not noted on its open period's record")
	}
	if buckets.NoteEarly(group, planOf("7"), periodStart, early.Point.Identity(), realtimeperiod.EarlyEvent{EventID: "again"}) {
		t.Fatal("a second event was noted on the record")
	}
	add(t, buckets, planOf("7"), at("a", 99, periodStart, 20))
	records := take(t, buckets, periodStart).Records[planOf("7")]
	if len(records) != 2 {
		t.Fatalf("records %+v", records)
	}
	for _, record := range records {
		switch record.Point.Labels[0].Value {
		case "a":
			if record.Early == nil || *record.Early != event || record.Point.EventTimeMs != early.Point.EventTimeMs {
				t.Fatalf("series a handed over %+v early %+v, want the first point and %+v", record.Point, record.Early, event)
			}
		case "b":
			if record.Early != nil {
				t.Fatalf("series b handed over early %+v, want none", record.Early)
			}
		}
	}
}

// A period handed over takes no event: the Slot holds what it took, and a
// Slot retried takes the same input (016 B5 section 3).
func TestAnEarlyEventIsNotNotedOnceItsPeriodIsHandedOver(t *testing.T) {
	buckets := heldBuckets(t, 4, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	early := <-buckets.Early()
	take(t, buckets, periodStart)
	if buckets.NoteEarly(group, planOf("7"), periodStart, early.Point.Identity(), realtimeperiod.EarlyEvent{EventID: "late"}) {
		t.Fatal("an event was noted on a period handed over")
	}
	if records := take(t, buckets, periodStart).Records[planOf("7")]; len(records) != 1 || records[0].Early != nil {
		t.Fatalf("the period taken again %+v, want its record without an event", records)
	}
}

// An event for a series or a Plan with no record of a crossing point in the
// period, or one without an id, is not noted.
func TestAnEarlyEventForNoCrossingRecordIsNotNoted(t *testing.T) {
	buckets := heldBuckets(t, 4, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("c", 1, periodStart, 11))
	early := <-buckets.Early()
	event := realtimeperiod.EarlyEvent{EventID: "early"}
	for name, noted := range map[string]bool{
		"another series":              buckets.NoteEarly(group, planOf("7"), periodStart, at("z", 95, periodStart, 10).Identity(), event),
		"another Plan":                buckets.NoteEarly(group, planOf("8"), periodStart, early.Point.Identity(), event),
		"a series that never crossed": buckets.NoteEarly(group, planOf("7"), periodStart, at("c", 1, periodStart, 11).Identity(), event),
		"another period":              buckets.NoteEarly(group, planOf("7"), periodStart+60, early.Point.Identity(), event),
		"an event without an id":      buckets.NoteEarly(group, planOf("7"), periodStart, early.Point.Identity(), realtimeperiod.EarlyEvent{}),
	} {
		if noted {
			t.Errorf("%s: noted", name)
		}
	}
	if !buckets.NoteEarly(group, planOf("7"), periodStart, early.Point.Identity(), event) {
		t.Fatal("the record's own event was not noted")
	}
}

// A point that goes early carries the Plan as held when it was judged by
// it - its revision, compiled Plan and facts - so the event written early
// is judged and recorded by the levels it crossed, whatever is held as it
// is written (016 B5 section 4).
func TestAnEarlyPointCarriesThePlanAsHeldWhenItWasJudged(t *testing.T) {
	held := heldPlan(t, "7", "cpu_usage")
	buckets := heldBuckets(t, 4, 1<<20, held)
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	early := <-buckets.Early()
	if early.Held.Identity != held.Identity || early.Held.Revision != held.Revision || early.Held.Compiled != held.Compiled ||
		early.Held.Facts.QueryRevision != held.Facts.QueryRevision {
		t.Fatalf("the early point carries %+v, want the Plan held as it was judged, %+v", early.Held.Identity, held.Identity)
	}
}
