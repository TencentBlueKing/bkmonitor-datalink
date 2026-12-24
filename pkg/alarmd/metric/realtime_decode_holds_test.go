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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// A Control Leader's decisions on the topics failing to decode are counted by the reason each hold begun was reported
// with, every reason a series from the start and one outside the set not counted; the topics held are a gauge, as the
// latest decision says.
func TestTheHoldsOfTopicsFailingToDecodeAreCountedByReasonAndGauged(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	reasons := realtimeinput.DecodeFailureReasons()
	if got := gatherFamily(t, r, "alarmd_realtime_decode_fallbacks_total"); len(got) != len(reasons) {
		t.Fatalf("%d fallback series before any, want one a reason", len(got))
	}
	r.ObserveRealtimeDecodeHolds([]controlplane.RealtimeDecodeHold{{Reason: reasons[0]}, {Reason: reasons[0]}, {Reason: reasons[1]},
		{Reason: "not_a_reason"}}, 3)
	r.ObserveRealtimeDecodeHolds(nil, 2)
	for _, m := range gatherFamily(t, r, "alarmd_realtime_decode_fallbacks_total") {
		want := map[string]float64{reasons[0]: 2, reasons[1]: 1}[m.Label[0].GetValue()]
		if got := m.GetCounter().GetValue(); got != want {
			t.Fatalf("fallbacks{%s} = %v, want %v", m.Label[0].GetValue(), got, want)
		}
	}
	if got := gatherFamily(t, r, "alarmd_realtime_decode_failing_topics"); len(got) != 1 || got[0].GetGauge().GetValue() != 2 {
		t.Fatalf("topics failing = %v, want the latest decision's 2", got)
	}
}
