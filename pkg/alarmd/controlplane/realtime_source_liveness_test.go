// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
)

// The source liveness verdict on the facts a REAL_TIME item's Query Group is composed with (016 B16 section 8): read
// in process, its facts are the realtime provider's, which carry no query, and the source is refused by name,
// realtime - not judged unknown for want of facts, which would hold a no-data end for good and every stale close to
// its 24-hour fallback. The same item polled, its channel not applied, is probed from its query as before.
func TestARealtimeItemsSourceIsRefusedAsRealtimeAndThePolledOneProbed(t *testing.T) {
	const lastPoint, judged = 1_700_000_000, 1_700_000_600
	strategy := defaultRealtimeStrategy(1001)
	realtime := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	if len(realtime.QueryGroups) != 1 || realtime.QueryGroups[0].QueryPlan.Provider != execution.ProviderRealtime {
		t.Fatalf("query groups %+v, want one read in process", realtime.QueryGroups)
	}
	_, verdict, ok := sourceliveness.Derive(realtime.QueryGroups[0].QueryPlan, lastPoint, judged, 1800)
	if ok || verdict.Result != sourceliveness.ResultUnsupported || verdict.Reason != sourceliveness.ReasonRealtime || !verdict.Ends() {
		t.Fatalf("read in process: verdict %+v ok %t, want unsupported realtime and no probe", verdict, ok)
	}
	polled := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel()}),
		time.Unix(1700000000, 0).Add(controlplane.RealtimeChannelMissingAfter).UTC(), strategy)
	if len(polled.QueryGroups) != 1 || polled.QueryGroups[0].QueryPlan.Provider == execution.ProviderRealtime {
		t.Fatalf("query groups %+v, want one polled", polled.QueryGroups)
	}
	probe, verdict, ok := sourceliveness.Derive(polled.QueryGroups[0].QueryPlan, lastPoint, judged, 1800)
	if !ok || probe.Clause.TableID != "system.cpu" {
		t.Fatalf("polled: probe %+v verdict %+v ok %t, want a probe of system.cpu", probe, verdict, ok)
	}
}
