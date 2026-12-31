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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A REAL_TIME item grouped by the target identity alone - model_id and model_inst_id, in either order, a host model's
// plugin item as it is saved - is read in process its table's channel applying it, a series per label set as one of no
// agg_dimension is: its group's dimensions dynamic, the same facts. One grouped by the model alone, by the target and
// the disk, or by anything else is still a shape the realtime read does not take, polled with the agg_dimension named
// (016 B11).
func TestARealtimeItemGroupedByItsTargetIdentityAloneIsReadInProcessAsASeriesPerLabelSet(t *testing.T) {
	plain := defaultRealtimeStrategy(1001)
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(plain.ref())}), realtimeNow, plain)
	if len(catalog.QueryGroups) != 1 || catalog.QueryGroups[0].QueryPlan.Realtime == nil {
		t.Fatalf("an item of no agg_dimension: %d Query Groups, dispositions %#v", len(catalog.QueryGroups), catalog.Dispositions)
	}
	want := catalog.QueryGroups[0].QueryPlan.Normalization
	for _, dimensions := range []string{`["model_id","model_inst_id"]`, `["model_inst_id","model_id"]`} {
		strategy := defaultRealtimeStrategy(1001)
		strategy.dimensions = dimensions
		catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
			realtimeNow, strategy)
		if len(catalog.QueryGroups) != 1 || catalog.QueryGroups[0].QueryPlan.Provider != execution.ProviderRealtime {
			t.Fatalf("grouped by %s: %d Query Groups, dispositions %#v; want it read in process", dimensions, len(catalog.QueryGroups),
				catalog.Dispositions)
		}
		got := catalog.QueryGroups[0].QueryPlan.Normalization
		if !got.DatasetContract.DynamicDimensions || len(got.DatasetContract.IdentityFields) != 0 ||
			got.DatasetContract.SchemaDigest != want.DatasetContract.SchemaDigest {
			t.Fatalf("grouped by %s: normalization %+v, want the item of no agg_dimension's %+v", dimensions, got, want)
		}
		if notes := realtimeNotes(catalog); len(notes) != 0 {
			t.Fatalf("grouped by %s: notes %v, want none", dimensions, notes)
		}
	}
	for _, dimensions := range []string{`["model_id"]`, `["model_id","model_inst_id","disk_name"]`, `["ip"]`} {
		strategy := defaultRealtimeStrategy(1001)
		strategy.dimensions = dimensions
		catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
			realtimeNow, strategy)
		if notes := realtimeNotes(catalog); notes[controlplane.ReasonRealtimeShapeUnsupported] != 1 {
			t.Fatalf("grouped by %s: notes %v, want the shape refused", dimensions, notes)
		}
		for _, group := range catalog.QueryGroups {
			if group.QueryPlan.Realtime != nil {
				t.Fatalf("grouped by %s: read in process over %+v, want it polled", dimensions, group.QueryPlan.Realtime)
			}
		}
	}
}
