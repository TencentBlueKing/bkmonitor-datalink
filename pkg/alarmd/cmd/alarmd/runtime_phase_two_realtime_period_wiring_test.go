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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A realtime period closed by the clock through the production wiring - its topic's reader behind, its watermark not
// past the period's end and L when the clock is past them and ClockLag - is counted by how it closed and why it was
// read PARTIAL, and is a line of its group (016 B8 section 7a): the period source's ObservePeriod reaches the Recorder
// and the period lines. A count of zero would not tell a source not wired from a deployment with no realtime group.
func TestARealtimePeriodClosedByTheClockIsCountedAndALineThroughTheProductionWiring(t *testing.T) {
	full := openRealtimeSwitchFull(t, true)
	group, slot := full.toRealtime()
	lateness := int64(realtimeperiod.Lateness / time.Second)
	clockLag := int64(realtimeperiod.ClockLag / time.Second)
	byClock := func() float64 {
		return counterValue(t, full.metrics, "alarmd_realtime_period_closes_total", map[string]string{"by": realtimeperiod.ClosedByClock})
	}
	partialByClock := func() float64 {
		return counterValue(t, full.metrics, "alarmd_realtime_partial_periods_total",
			map[string]string{"reason": realtimeperiod.PeriodPartialClosedByClock})
	}
	closesBefore, partialsBefore := byClock(), partialByClock()

	// The group's first Slot holds it and opens its reader; the reader falls behind, its one point in the period and
	// none past it.
	full.hold(slot)
	full.reader.Load().fallBehind()
	full.reader.Load().point(90, (slot-30)*1000)
	full.clock.Store(slot + lateness + clockLag + 2)
	for try := 0; try < 6 && !full.completed(group, slot); try++ {
		full.slot()
		time.Sleep(200 * time.Millisecond) // fixed-wait: a Slot dispatched commits on its own goroutine; asked again below
	}
	if !full.completed(group, slot) {
		full.diagnose()
		t.Fatalf("the in-process Slot at %d did not complete past its clock fallback", slot)
	}
	if got := byClock() - closesBefore; got != 1 {
		t.Fatalf("realtime_period_closes_total{by=clock} rose by %v, want 1: the period source's ObservePeriod reaches the Recorder", got)
	}
	if got := partialByClock() - partialsBefore; got != 1 {
		t.Fatalf("realtime_partial_periods_total{reason=period_closed_by_clock} rose by %v, want 1", got)
	}
	full.linesMu.Lock()
	defer full.linesMu.Unlock()
	lines := 0
	for _, line := range full.lines {
		if line.Stage != observability.StageRealtimePeriodClosed || line.Trace.QueryGroupKey != string(group) {
			continue
		}
		lines++
		if line.Realtime == nil || line.Realtime.ClosedBy != realtimeperiod.ClosedByClock ||
			line.Realtime.PeriodStartUnixMilli != (slot-60)*1000 {
			t.Fatalf("the period line %+v, want the period of the Slot at %d closed by the clock", line.Realtime, slot)
		}
	}
	if lines != 1 {
		t.Fatalf("%d realtime_period_closed lines of the group, want one: the period source's ObservePeriod reaches the period lines", lines)
	}
}
