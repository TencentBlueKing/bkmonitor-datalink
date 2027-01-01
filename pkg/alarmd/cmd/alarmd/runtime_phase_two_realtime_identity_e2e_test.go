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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A table the aggregation link answers with a label more on every series than the cleaned stream carries - one the
// dataset contract does not leave out - is confirmed on the read a worker takes the group over with, through the
// production read paths (016 B14 section 4): the query service's answer through the UQ client and the period reader,
// the stream through the in-process read. The table, the side and the label are its line; the comparison is counted.
func TestATableTheAggregationLinkNamesWithALabelMoreIsConfirmedOnTheReadItIsTakenOverWith(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullOver(t, false, switchStrategyDocument(t),
		realtimeSwitchSeries{hosts: hosts, vmLabels: true, zone: true})
	full.warmPolled(full.onlyGroup())
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	full.linesMu.Lock()
	var confirmed []observability.Observation
	for _, line := range full.lines {
		if line.Stage == observability.StageRealtimeIdentityMismatchConfirmed {
			confirmed = append(confirmed, line)
		}
	}
	full.linesMu.Unlock()
	if len(confirmed) != 1 || confirmed[0].Realtime.ResultTableID != "system.cpu" ||
		confirmed[0].Realtime.Detail != realtimeperiod.IdentityVMExtra || !reflect.DeepEqual(confirmed[0].Realtime.Names, []string{"zone"}) {
		full.diagnose()
		t.Fatalf("confirmed %+v, want system.cpu confirmed once, the aggregation link holding zone", confirmed)
	}
	if got := counterValue(t, full.metrics, "alarmd_realtime_identity_checks_total",
		map[string]string{"result": realtimeperiod.IdentityMismatchStructural}); got < 1 {
		t.Fatalf("%v structural comparisons counted, want the read's", got)
	}
}
