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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
)

// The crosschecks are counted by trigger and result, the questions asked
// again by result and the phase reads by how they went, every cell present,
// as the crosscheck counts them.
func TestRealtimeCrosschecksAreCountedByTriggerAndResult(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	counts := realtimecrosscheck.New(nil, nil).Counts()
	counts.Crosschecks[realtimecrosscheck.Count{Trigger: realtimecrosscheck.TriggerPhaseNotOK, Result: realtimecrosscheck.ResultVMPresent}] = 3
	counts.PhaseReads[realtimecrosscheck.PhaseReadFailed] = 2
	counts.Reasks[realtimecrosscheck.ResultVMPresent] = 4
	r.SetRealtimeCrosscheckSource(func() realtimecrosscheck.Counts { return counts })
	crosschecks := gatherFamily(t, r, "alarmd_realtime_crosschecks_total")
	if len(crosschecks) != len(realtimecrosscheck.Triggers())*len(realtimecrosscheck.Results()) {
		t.Fatalf("%d crosscheck series, want every trigger and result", len(crosschecks))
	}
	for _, m := range crosschecks {
		labels := map[string]string{}
		for _, l := range m.Label {
			labels[l.GetName()] = l.GetValue()
		}
		want := 0.0
		if labels["trigger"] == realtimecrosscheck.TriggerPhaseNotOK && labels["result"] == realtimecrosscheck.ResultVMPresent {
			want = 3
		}
		if m.GetCounter().GetValue() != want {
			t.Fatalf("%v = %v, want %v", labels, m.GetCounter().GetValue(), want)
		}
	}
	reasks := gatherFamily(t, r, "alarmd_realtime_crosscheck_reasks_total")
	if len(reasks) != len(realtimecrosscheck.ReaskResults()) {
		t.Fatalf("%d reask series, want every outcome", len(reasks))
	}
	for _, m := range reasks {
		want := 0.0
		if m.Label[0].GetValue() == realtimecrosscheck.ResultVMPresent {
			want = 4
		}
		if m.GetCounter().GetValue() != want {
			t.Fatalf("reask %s = %v, want %v", m.Label[0].GetValue(), m.GetCounter().GetValue(), want)
		}
	}
	reads := gatherFamily(t, r, "alarmd_realtime_channel_phase_reads_total")
	if len(reads) != len(realtimecrosscheck.PhaseReads()) {
		t.Fatalf("%d phase read series, want every outcome", len(reads))
	}
	for _, m := range reads {
		want := 0.0
		if m.Label[0].GetValue() == realtimecrosscheck.PhaseReadFailed {
			want = 2
		}
		if m.GetCounter().GetValue() != want {
			t.Fatalf("phase read %s = %v, want %v", m.Label[0].GetValue(), m.GetCounter().GetValue(), want)
		}
	}
}
