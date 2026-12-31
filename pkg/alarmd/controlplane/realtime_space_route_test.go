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
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// A round reads the route of the spaces it is asked about in one batch: a space's field as the writer writes it
// single-tenant, or tenant-qualified where it writes that, which is taken over the other; a space the hash holds
// nothing of is asked and not held.
func TestARoundReadsTheRouteOfTheSpacesItIsAskedAbout(t *testing.T) {
	client := newControlplaneRedis(t)
	ctx := context.Background()
	key := "bkmonitorv3:spaces:space_to_result_table"
	if err := client.HSet(ctx, key, "bkcc__6", `{"plain":{}}`, "bkcc__2", `{"plain":{}}`, "bkcc__2|tenant-a", `{"qualified":{}}`).Err(); err != nil {
		t.Fatal(err)
	}
	spaces := []controlplane.RealtimeSpaceKey{{Tenant: "system", Space: "bkcc__6"}, {Tenant: "tenant-a", Space: "bkcc__2"},
		{Tenant: "system", Space: "bkcc__3"}, {Tenant: "system", Space: "bkcc__6"}}
	keys, _ := controlplane.RealtimeSpaceRouteKeysOf(key)
	routes, err := controlplane.ReadRealtimeSpaceRoutes(ctx, client, keys, spaces, nil)
	if err != nil || !routes.Answered {
		t.Fatalf("read: %+v, %v", routes, err)
	}
	if len(routes.Asked) != 3 || routes.Values[spaces[0]] != `{"plain":{}}` || routes.Values[spaces[1]] != `{"qualified":{}}` {
		t.Fatalf("routes %+v, want three spaces asked, 6 plain and 2 tenant-qualified", routes)
	}
	if _, held := routes.Values[spaces[2]]; held {
		t.Fatalf("routes %+v, want bkcc__3 asked and not held", routes)
	}
}

// A round reads each name its items read their tables by beside the route: its data label's tables, the field as the
// writer writes it or tenant-qualified, taken over the other; and for a name of two parts whether the details hold it
// as a result table, in either form. A name that is no data label is asked and holds none; a name of one part asks no
// detail. A route's key that names no place for them is not read at all.
func TestARoundReadsTheNamesItsItemsReadTheirTablesByBesideTheRoute(t *testing.T) {
	client := newControlplaneRedis(t)
	ctx := context.Background()
	keys, ok := controlplane.RealtimeSpaceRouteKeysOf("bkmonitorv3:spaces:space_to_result_table")
	if !ok {
		t.Fatal("the route's key names no place for the names")
	}
	if err := client.HSet(ctx, keys.Space, "bkcc__2", `{"2_bkmonitor_time_series_1500001.__default__":{"filters":[]}}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, keys.DataLabel, "k8s", `["2_bkmonitor_time_series_1500001.__default__"]`,
		"k8s_cluster.bcs_k8s_00000", `["plain"]`, "k8s_cluster.bcs_k8s_00000|tenant-a", `["qualified"]`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.HSet(ctx, keys.TableDetail, "system.cpu_summary", `{}`, "x_db.x_measurement|tenant-a", `{}`).Err(); err != nil {
		t.Fatal(err)
	}
	space := controlplane.RealtimeSpaceKey{Tenant: "system", Space: "bkcc__2"}
	label := controlplane.RealtimeTableKey{Tenant: "system", Name: "k8s"}
	qualified := controlplane.RealtimeTableKey{Tenant: "tenant-a", Name: "k8s_cluster.bcs_k8s_00000"}
	table := controlplane.RealtimeTableKey{Tenant: "system", Name: "system.cpu_summary"}
	threeParts := controlplane.RealtimeTableKey{Tenant: "tenant-a", Name: "x_db.x_measurement.extra"}
	routes, err := controlplane.ReadRealtimeSpaceRoutes(ctx, client, keys, []controlplane.RealtimeSpaceKey{space},
		[]controlplane.RealtimeTableKey{label, qualified, table, threeParts, label})
	if err != nil || !routes.Answered {
		t.Fatalf("read: %+v, %v", routes, err)
	}
	if len(routes.TablesAsked) != 4 || routes.Labels[label] != `["2_bkmonitor_time_series_1500001.__default__"]` ||
		routes.Labels[qualified] != `["qualified"]` {
		t.Fatalf("labels %+v asked %d, want k8s's table and the tenant-qualified field taken", routes.Labels, len(routes.TablesAsked))
	}
	if _, held := routes.Labels[table]; held {
		t.Fatalf("labels %+v, want system.cpu_summary asked and no data label", routes.Labels)
	}
	for name, want := range map[controlplane.RealtimeTableKey]bool{
		{Tenant: "system", Name: "system.cpu_summary"}:          true,
		{Tenant: "tenant-a", Name: "x_db.x_measurement"}:        true,
		{Tenant: "tenant-a", Name: "k8s_cluster.bcs_k8s_00000"}: false,
	} {
		if got, read := routes.Tables[name]; !read || got != want {
			t.Fatalf("%+v: a result table %v (read %v), want %v", name, got, read, want)
		}
	}
	if _, read := routes.Tables[controlplane.RealtimeTableKey{Tenant: "system", Name: "k8s"}]; read {
		t.Fatal("a name of one part asked for a detail")
	}
	if _, err := controlplane.ReadRealtimeSpaceRoutes(ctx, client, controlplane.RealtimeSpaceRouteKeys{Space: keys.Space},
		[]controlplane.RealtimeSpaceKey{space}, nil); err == nil {
		t.Fatal("a route read with no place for the names answered")
	}
}
