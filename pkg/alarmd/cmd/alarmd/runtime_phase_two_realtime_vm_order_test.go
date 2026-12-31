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
	"context"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A's previous high has a regular ACK. The stream carries a low for A, but
// gets cut off and VM can answer only for B. Progress records that the
// worker still has to ask about this period. Only then does VM catch up.
func TestRealtimeEarlyOrderAcrossShortVMRead(t *testing.T) {
	f := openEarlyOrder(t)
	p := f.first
	open := f.eventsAt(p)[0]
	delivered := func(end int64) []contract.TriggerEventV1 {
		_, events := eventsAbout(f.eventsAt(end), "host", realtimeHostA)
		return events
	}

	f.reader.Load().fallBehind()
	f.cross(p+60, 1)
	if got := delivered(p + 120); len(got) != 0 {
		t.Fatal("A was already sent before the short read")
	}
	f.polled.Store(float64(10))
	f.reportOnly(realtimeHostB)
	f.clock.Store(p + 150 + realtimeperiod.ChannelReadStagger(f.group))
	f.runUnread(f.group, p+60, unreadPeriod)

	loaded, err := ownershipOf(t, f.worker).dependencies.Progress.LoadProgress(context.Background(),
		execution.ProgressIdentity{QueryGroup: f.group})
	if err != nil || loaded.Progress == nil || loaded.Progress.Missed == nil {
		t.Fatalf("expected a missed round on Progress, got %+v, err %v", loaded.Progress, err)
	}
	m := loaded.Progress.Missed
	short := counterValue(t, f.metrics, "alarmd_realtime_vm_reads_total",
		map[string]string{"trigger": realtimeperiod.VMReadTriggerClosedByClock, "result": realtimeperiod.VMReadShort})
	if int64(m.From) != p+60 || m.Rounds != 1 || !m.PartJudged || short < 1 || len(delivered(p+60)) != 0 {
		t.Fatalf("setup: missed=%+v short=%v A at P=%d", m, short, len(delivered(p+60)))
	}

	// No scheduler tick here. Give a released early send the same opportunity
	// as cross, but don't require it: a correct fix may withhold it.
	until := time.Now().Add(5 * time.Second)
	f.await("early send or budget", func() bool { return len(delivered(p+120)) != 0 || time.Now().After(until) })
	early := len(delivered(p + 120))
	t.Logf("short=%v missed=%+v early H before reask=%d", short, m, early)
	f.reportOnly(realtimeHostA, realtimeHostB)
	f.reader.Load().catchUp(nil)
	f.closeAt(p + 120)

	reasked := counterValue(t, f.metrics, "alarmd_missed_rounds_total", map[string]string{"outcome": string(execution.ReaskReasked)})
	r, h := delivered(p+60), delivered(p+120)
	if reasked < 1 || len(r) != 1 || len(h) == 0 || r[0].EventKind != contract.TriggerEventRecovery ||
		r[0].RecordRef.Absent || r[0].RecordRef.SourceTime != p {
		t.Fatalf("expected A's low to be recovered by the supplement: reasked=%v recoveries=%d high writes=%d", reasked, len(r), len(h))
	}
	for _, event := range h {
		if event.EventKind != contract.TriggerEventAbnormal || event.RecordRef.SourceTime != p+60 || event.EventID != h[0].EventID {
			t.Fatal("expected a single logical H at +60")
		}
	}
	for _, event := range append(r, h...) {
		if event.PlanRef != open.PlanRef || event.DedupeMD5 != f.key || event.TenantID != open.TenantID ||
			event.RecordRef.DimensionIdentityDigest != open.RecordRef.DimensionIdentityDigest {
			t.Fatalf("event of another plan or series at %d", event.RecordRef.SourceTime-p)
		}
	}
	t.Logf("reasked=%v plan=%+v fp=%s R=%s high writes=%d H=%s", reasked, open.PlanRef, f.key, r[0].EventID, len(h), h[0].EventID)
	if got, want := f.deliveries(t), []string{"RECOVERY@0", "ABNORMAL@60"}; !slices.Equal(got, want) {
		t.Fatalf("first deliveries=%v, want %v", got, want)
	}
}
