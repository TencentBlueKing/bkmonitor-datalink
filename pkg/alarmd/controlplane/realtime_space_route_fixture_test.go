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
	"encoding/json"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// routed is input with the space route read as a deployment that renders it reads it, holding every table of the
// input's channels with no filter for every space the tests' strategies are scoped to: the route of tables no space
// shares - a name of two parts as the table it names, one of one part as a data label of its own table - which leaves
// what a test is about where it was before the route was read (016 B15).
func routed(input controlplane.RealtimeInput) controlplane.RealtimeInput {
	tables := map[string]any{}
	labels := map[string]string{}
	for key := range input.Channels {
		if key.ResultTable == "" {
			continue
		}
		if strings.Contains(key.ResultTable, ".") {
			tables[key.ResultTable] = map[string]any{"filters": []any{}}
			continue
		}
		// A name of one part is only a data label: of one table the route holds, as the writer publishes a built-in
		// metric's table.
		table := key.ResultTable + "_table.__default__"
		tables[table] = map[string]any{"filters": []any{}}
		labels[key.ResultTable] = `["` + table + `"]`
	}
	value, err := json.Marshal(tables)
	if err != nil {
		panic(err)
	}
	routes := controlplane.RealtimeSpaceRoutes{Rendered: true, Answered: true, Asked: map[controlplane.RealtimeSpaceKey]struct{}{},
		Values: map[controlplane.RealtimeSpaceKey]string{}, TablesAsked: map[controlplane.RealtimeTableKey]struct{}{},
		Labels: map[controlplane.RealtimeTableKey]string{}}
	for _, tenant := range []string{"tenant-a", "tenant-b", "tenant", "system"} {
		// Each name read: one of two parts as the result table it names, one of one part as the data label of its table.
		for key := range input.Channels {
			name := controlplane.RealtimeTableKey{Tenant: tenant, Name: key.ResultTable}
			routes.TablesAsked[name] = struct{}{}
			if label, held := labels[key.ResultTable]; held {
				routes.Labels[name] = label
			}
		}
		for _, space := range []string{"bkcc__2", "bkcc__3", "bkcc__4", "bkcc__5", "bkcc__-2", "bkci__project"} {
			key := controlplane.RealtimeSpaceKey{Tenant: tenant, Space: space}
			routes.Asked[key] = struct{}{}
			routes.Values[key] = string(value)
		}
	}
	input.SpaceRoutes = routes
	return input
}
