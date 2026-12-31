// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import "testing"

// A REAL_TIME item of two series answered as the computing platform's VictoriaMetrics answers - __bk_db__ beside the
// labels VictoriaMetrics adds - and switched from its polled read to its in-process one runs on per series: each
// series is the same series both ways only when __bk_db__ is left out with the others, and then a crossing before the
// switch and one after alert as two of five. Both read paths as production reads them: the query service's answer
// through the UQ client, a cleaned row through the in-process read.
func TestABKBaseAnsweredItemSwitchedToItsInProcessReadRunsOnPerSeries(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullOver(t, false, switchStrategyDocument(t),
		realtimeSwitchSeries{hosts: hosts, vmLabels: true, bkdb: true})
	polled := full.onlyGroup()
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	group, boundary := full.toRealtime()
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it", boundary, polledEnd)
	}
	full.realtimeSlot(group, boundary, 90)
	full.alertsPerHost(boundary, hosts)
}
