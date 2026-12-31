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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// tableChannels are channel records under each of tables, each applying
// items, its topic named after its table.
func tableChannels(items []controlplane.RealtimeItemRef, tables ...string) map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel {
	channels := map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{}
	for _, table := range tables {
		key := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: table}
		channels[key] = controlplane.RealtimeChannel{Key: key, Topic: "inner_" + table, KafkaCluster: "kafka-inner", SchemaVersion: 1,
			SourceKind: contract.RealtimeSourcePluginFlat, Phase: "Ok", AppliedItems: items, AppliedAt: time.Unix(1700000100, 0).UTC()}
	}
	return channels
}

// A REAL_TIME item's channel is keyed by its query's result table, or,
// where the query names none - a built-in metric published by its data
// label alone - by its data label, in the order the channel publisher keys
// it: a query naming both is keyed by its result table, so a channel
// published for it keeps its key. A query naming neither is not looked up
// under an empty key; it is polled, its note saying it names neither.
func TestARealtimeItemsChannelIsKeyedByItsResultTableOrElseItsDataLabel(t *testing.T) {
	for _, cell := range []struct {
		name, tables, wantTable, wantDetail string
	}{
		{name: "a data label alone", tables: `"result_table_id":"","data_label":"k8s"`, wantTable: "k8s"},
		{name: "both", tables: `"result_table_id":"system.cpu","data_label":"k8s"`, wantTable: "system.cpu"},
		{name: "neither", tables: `"result_table_id":""`, wantDetail: "the query names no result table or data label"},
	} {
		t.Run(cell.name, func(t *testing.T) {
			strategy := defaultRealtimeStrategy(1001)
			strategy.tables = cell.tables
			input := routed(controlplane.RealtimeInput{Admission: admitted(),
				Channels: tableChannels([]controlplane.RealtimeItemRef{strategy.ref()}, "system.cpu", "k8s", "")})
			catalog := buildRealtimeCatalog(t, input, realtimeNow, strategy)
			if cell.wantTable == "" {
				for _, group := range catalog.QueryGroups {
					if group.QueryPlan.Realtime != nil {
						t.Fatalf("read in process over %+v, want it polled", group.QueryPlan.Realtime)
					}
				}
				noted := false
				for _, disposition := range catalog.Dispositions {
					if disposition.Reason == controlplane.ReasonRealtimeChannelAbsent {
						noted = noted || disposition.Detail == cell.wantDetail
						if disposition.Detail != cell.wantDetail {
							t.Fatalf("channel absent, detail %q; want %q", disposition.Detail, cell.wantDetail)
						}
					}
				}
				if !noted {
					t.Fatalf("dispositions %#v, want the item polled as %s", catalog.Dispositions, controlplane.ReasonRealtimeChannelAbsent)
				}
				return
			}
			if len(catalog.QueryGroups) != 1 {
				t.Fatalf("query groups %d, dispositions %#v", len(catalog.QueryGroups), catalog.Dispositions)
			}
			want := execution.RealtimeInputFacts{ResultTableID: cell.wantTable, Cluster: "kafka-inner", Topic: "inner_" + cell.wantTable,
				SourceKind: contract.RealtimeSourcePluginFlat, PeriodSeconds: 60}
			if got := catalog.QueryGroups[0].QueryPlan.Realtime; got == nil || *got != want {
				t.Fatalf("read over %+v, want %+v", got, want)
			}
		})
	}
}
