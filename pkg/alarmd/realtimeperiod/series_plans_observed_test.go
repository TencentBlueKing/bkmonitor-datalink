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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A period handed over says the (series, Plan) records it filed and those it refused, each refused one once however
// many of its points came (016 B9 section 11, 3a): under a bound of two, one series of two Plans filed is two, and
// three refused, the second twice, are six more. A group that handed over nothing says nothing.
func TestAPeriodHandedOverSaysTheSeriesPlansItFiledAndRefused(t *testing.T) {
	cpu, cpuToo := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	both := []execution.PlanIdentity{cpu.Identity, cpuToo.Identity}
	buckets := boundBuckets(t, 2, cpu, cpuToo)
	if _, known := buckets.SeriesPlansObserved(group); known {
		t.Fatal("a group that handed over no period says what it observed")
	}
	for _, host := range []string{"a", "b", "b", "c", "d"} {
		buckets.Add(group, both, at(host, 10, periodStart, 1))
	}
	take(t, buckets, periodStart)
	if got, known := buckets.SeriesPlansObserved(group); !known || got != 8 {
		t.Fatalf("observed (%d, %t), want 8: two filed and six refused", got, known)
	}
}

// What a group observed is the most of its last ten periods handed over: a period of eight, then ten of two each -
// eight while that period is among the last ten, two from the eleventh on.
func TestWhatAGroupObservedIsTheMostOfItsLastTenPeriods(t *testing.T) {
	cpu, cpuToo := heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")
	both := []execution.PlanIdentity{cpu.Identity, cpuToo.Identity}
	buckets := boundBuckets(t, 2, cpu, cpuToo)
	for _, host := range []string{"a", "b", "c", "d"} {
		buckets.Add(group, both, at(host, 10, periodStart, 1))
	}
	take(t, buckets, periodStart)
	for period := int64(1); period <= 10; period++ {
		start := periodStart + 60*period
		buckets.Add(group, both, at("a", 10, start, 1))
		take(t, buckets, start)
		want := uint64(8)
		if period == 10 {
			want = 2
		}
		if got, _ := buckets.SeriesPlansObserved(group); got != want {
			t.Fatalf("after %d periods of two: observed %d, want %d", period, got, want)
		}
	}
}
