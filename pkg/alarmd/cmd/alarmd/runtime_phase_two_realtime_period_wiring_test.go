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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A realtime period closed by the clock through the production wiring - its topic's reader behind, its watermark not
// past the period's end and L as long past them as a period waits - is counted by how it closed and is a line of its
// group (016 B8 section 7a): the period source's ObservePeriod reaches the Recorder and the period lines. It is judged
// on the query service in the channel's place (016 B17), and read PARTIAL, by the clock's reason, where that does not
// answer. A count of zero would not tell a source not wired from a deployment with no realtime group.
func TestARealtimePeriodClosedByTheClockIsCountedAndALineThroughTheProductionWiring(t *testing.T) {
	for name, test := range map[string]struct {
		failing bool
		partial float64
	}{"judged on the query service": {}, "the query service not answering": {failing: true, partial: 1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			full := openRealtimeSwitchFull(t, true)
			group, slot := full.toRealtime()
			byClock := func() float64 {
				return counterValue(t, full.metrics, "alarmd_realtime_period_closes_total", map[string]string{"by": realtimeperiod.ClosedByClock})
			}
			partialByClock := func() float64 {
				return counterValue(t, full.metrics, "alarmd_realtime_partial_periods_total",
					map[string]string{"reason": realtimeperiod.PeriodPartialClosedByClock})
			}
			closesBefore, partialsBefore, readsBefore := byClock(), partialByClock(), full.vmReads(realtimeperiod.VMReadTriggerClosedByClock)

			// The group's first Slot holds it and opens its reader; the reader falls behind, its one point in the period and
			// none past it.
			full.hold(slot)
			full.reader.Load().fallBehind()
			full.reader.Load().point(90, (slot-30)*1000)
			full.failing.Store(test.failing)
			full.runUnread(group, slot, unreadPeriod)
			if got := byClock() - closesBefore; got != 1 {
				t.Fatalf("realtime_period_closes_total{by=clock} rose by %v, want 1: the period source's ObservePeriod reaches the Recorder", got)
			}
			if got := partialByClock() - partialsBefore; got != test.partial {
				t.Fatalf("realtime_partial_periods_total{reason=period_closed_by_clock} rose by %v, want %v", got, test.partial)
			}
			if got := full.vmReads(realtimeperiod.VMReadTriggerClosedByClock) - readsBefore; got != 1 {
				t.Fatalf("realtime_vm_reads_total{trigger=closed_by_clock} rose by %d, want 1", got)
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
		})
	}
}

// unreadPeriod and unreadNext are how long past its period's end the first Slot of an outage is judged at the latest,
// and each after it: 90 s and 40 s, and the 14 s its Query Group may ask later than others by.
const (
	unreadPeriod = 110
	unreadNext   = 60
)

// runUnread runs the in-process Slot at slot, its period's points not read, to its completion by latest past its
// period's end.
func (full *realtimeSwitchFull) runUnread(group execution.QueryGroupIdentity, slot, latest int64) {
	full.t.Helper()
	full.clock.Store(max(full.clock.Load(), slot+latest-25))
	for tries := 0; tries < 12; tries++ {
		full.slot()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) { // fixed-wait: a Slot dispatched commits on its own goroutine; one not done in this try is asked again on the case's clock, which the loop moves
			if full.completed(group, slot) {
				last := full.completion(group)
				full.t.Logf("the unread Slot at %d completed at %d: %s %s", slot, full.clock.Load()-slot, last.Kind, last.ReasonCode)
				return
			}
			time.Sleep(20 * time.Millisecond) // fixed-wait: the poll interval of the try above
		}
		full.clock.Store(max(full.clock.Load(), min(full.clock.Load()+5, slot+latest)))
	}
	full.diagnose()
	full.t.Fatalf("the unread Slot at %d did not complete by %d s past its period", slot, latest)
}

// vmReads is how many periods were read from the query service for trigger.
func (full *realtimeSwitchFull) vmReads(trigger string) int {
	total := 0
	for _, result := range realtimeperiod.VMReadResults() {
		total += int(counterValue(full.t, full.metrics, "alarmd_realtime_vm_reads_total", map[string]string{"trigger": trigger, "result": result}))
	}
	return total
}
