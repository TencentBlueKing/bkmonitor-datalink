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
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

func boundBuckets(t *testing.T, bound uint64, plans ...realtimeperiod.HeldPlan) *realtimeperiod.PeriodBuckets {
	t.Helper()
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	if err := buckets.Hold(group, plans, 1<<30, time.Time{}, realtimeperiod.WithSeriesPlanBound(func() uint64 { return bound })); err != nil {
		t.Fatal(err)
	}
	return buckets
}

func metricAt(metric, host string, value float64, start, offset int64) realtimeinput.Point {
	point := at(host, value, start, offset)
	point.Metric = metric
	return point
}

// A group held under a bound of (series, Plan) records takes a series new to it only while the records its series
// file, with the new one's - one for each Plan the point is judged for - stay within the bound, whatever the share of
// bytes leaves (016 B9 section 3): with two Plans reading one metric a series files two, with two Plans reading a
// metric each it files one. Past the bound the series is over_quota, every Plan's record of it together, and its
// period reads PARTIAL; a series already held is filed on, in its period and the next; one handed over gives its
// records back. A bound of zero takes none.
func TestAGroupHeldUnderASeriesPlanBoundTakesNoMoreRecordsThanItsSlotReads(t *testing.T) {
	cpu, cpuToo := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	both := []execution.PlanIdentity{cpu.Identity, cpuToo.Identity}

	shared := boundBuckets(t, 3, cpu, cpuToo)
	if got := shared.Add(group, both, at("a", 10, periodStart, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("one metric, two Plans: the first series, two records of three: %q, want accepted", got)
	}
	if got := shared.Add(group, both, at("b", 10, periodStart, 2)); got != realtimeperiod.AddOverQuota {
		t.Fatalf("one metric, two Plans: a second series, four records of three: %q, want over_quota", got)
	}
	if got := shared.Add(group, both, at("a", 95, periodStart, 3)); got != realtimeperiod.AddAccepted {
		t.Fatalf("one metric, two Plans: the series held: %q, want accepted", got)
	}
	if got := shared.Add(group, both, at("a", 10, periodStart+60, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("one metric, two Plans: the series held, in the next period: %q, want accepted", got)
	}
	input := take(t, shared, periodStart)
	if input.Partial != realtimeperiod.PeriodPartialOverQuota || len(input.Records[cpu.Identity]) != 1 ||
		len(input.Records[cpuToo.Identity]) != 1 {
		t.Fatalf("one metric, two Plans: period %+v, want the one series filed for both Plans, read PARTIAL as over_quota", input)
	}
	take(t, shared, periodStart+60)
	if got := shared.Add(group, both, at("b", 10, periodStart+120, 1)); got != realtimeperiod.AddAccepted {
		t.Fatalf("one metric, two Plans: a series once the held one was handed over: %q, want accepted", got)
	}

	mem := heldPlan(t, "9", "mem_usage")
	apart := boundBuckets(t, 3, cpu, mem)
	add(t, apart, cpu.Identity, at("a", 10, periodStart, 1), at("b", 10, periodStart, 2))
	add(t, apart, mem.Identity, metricAt("mem_usage", "a", 10, periodStart, 3))
	if got := apart.Add(group, []execution.PlanIdentity{mem.Identity}, metricAt("mem_usage", "b", 10, periodStart, 4)); got != realtimeperiod.AddOverQuota {
		t.Fatalf("a metric for each Plan: a fourth series, four records of three: %q, want over_quota", got)
	}

	none := boundBuckets(t, 0, cpu)
	if got := none.Add(group, []execution.PlanIdentity{cpu.Identity}, at("a", 10, periodStart, 1)); got != realtimeperiod.AddOverQuota {
		t.Fatalf("a bound of zero: the first series: %q, want over_quota", got)
	}
}

// A group's bound is read as each series enters a period, and each period counts its own records (016 B9 section 3):
// a bound that grows takes a series it refused, from the next point of it; one that shrinks refuses, from the next
// period, a series the group already holds, that period read PARTIAL, while the series that came first in it is filed.
// No period's records count against the next one's.
func TestASeriesPlanBoundIsReadAsSeriesEnterAPeriodAndEachPeriodCountsItsOwn(t *testing.T) {
	cpu, cpuToo := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	both := []execution.PlanIdentity{cpu.Identity, cpuToo.Identity}
	var bound atomic.Uint64
	bound.Store(3)
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{cpu, cpuToo}, 1<<30, time.Time{},
		realtimeperiod.WithSeriesPlanBound(bound.Load)); err != nil {
		t.Fatal(err)
	}
	step := func(what string, point realtimeinput.Point, want realtimeperiod.AddResult) {
		t.Helper()
		if got := buckets.Add(group, both, point); got != want {
			t.Fatalf("%s: %q, want %q", what, got, want)
		}
	}
	step("a first series, two records of three", at("a", 10, periodStart, 1), realtimeperiod.AddAccepted)
	step("a second, four of three", at("b", 10, periodStart, 2), realtimeperiod.AddOverQuota)
	bound.Store(4)
	step("the second again, the bound grown to four", at("b", 10, periodStart, 3), realtimeperiod.AddAccepted)
	bound.Store(2)
	step("the first in the next period, the bound shrunk to two: two of two", at("a", 10, periodStart+60, 1),
		realtimeperiod.AddAccepted)
	step("the second, held, in the next period: four of two", at("b", 10, periodStart+60, 2), realtimeperiod.AddOverQuota)
	if input := take(t, buckets, periodStart); input.Partial != realtimeperiod.PeriodPartialOverQuota ||
		len(input.Records[cpu.Identity]) != 2 {
		t.Fatalf("the first period %+v, want both series filed and read PARTIAL as over_quota", input)
	}
	if next := take(t, buckets, periodStart+60); next.Partial != realtimeperiod.PeriodPartialOverQuota ||
		len(next.Records[cpu.Identity]) != 1 {
		t.Fatalf("the next period %+v, want the first series filed and read PARTIAL as over_quota", next)
	}
}

// A Plan let go of gives back what its series filed: held again without it, a series it alone was judged for leaves
// its period, and so do its records, so a series of the Plan still held takes their place under the same bound.
func TestASeriesOfAPlanLetGoOfGivesItsPeriodsRecordsBack(t *testing.T) {
	cpu, mem := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "9", "mem_usage")
	var bound atomic.Uint64
	bound.Store(1)
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4})
	hold := func(plans ...realtimeperiod.HeldPlan) {
		t.Helper()
		if err := buckets.Hold(group, plans, 1<<30, time.Time{}, realtimeperiod.WithSeriesPlanBound(bound.Load)); err != nil {
			t.Fatal(err)
		}
	}
	hold(cpu, mem)
	add(t, buckets, cpu.Identity, at("a", 10, periodStart, 1))
	memAt := metricAt("mem_usage", "b", 10, periodStart, 2)
	if got := buckets.Add(group, []execution.PlanIdentity{mem.Identity}, memAt); got != realtimeperiod.AddOverQuota {
		t.Fatalf("a mem series beside the cpu one, two records of one: %q, want over_quota", got)
	}
	hold(mem)
	if got := buckets.Add(group, []execution.PlanIdentity{mem.Identity}, memAt); got != realtimeperiod.AddAccepted {
		t.Fatalf("the mem series once the cpu Plan was let go of: %q, want accepted in the place its series left", got)
	}
}
