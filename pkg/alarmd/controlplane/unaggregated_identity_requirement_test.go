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
	"slices"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// The primary of a REAL_TIME item grouped by agg_dimension carries the identity it reads its raw series under, under
// a threshold - whose primary the control plane builds itself - and under a ring ratio, whose primary is bound from a
// frozen template (016 B12 section 8). An aggregated item and a REAL_TIME item of no agg_dimension carry none. The
// mark is observation only: the requirement's identity and the due Plan set digest are those of the same item
// without it.
func TestARealTimeItemGroupedByAggDimensionMarksItsPrimary(t *testing.T) {
	metric := func(method string, dimensions ...any) map[string]any {
		return map[string]any{"data_source_label": "bk_monitor", "data_type_label": "time_series", "result_table_id": "k8s.custom",
			"metric_field": "requests", "agg_method": method, "alias": "a", "agg_interval": 60, "agg_dimension": dimensions}
	}
	queries := map[string]struct {
		query map[string]any
		want  []string
	}{
		"REAL_TIME grouped by pod": {metric("REAL_TIME", "pod"), []string{"pod"}},
		"AVG grouped by pod":       {metric("AVG", "pod"), nil},
		"REAL_TIME ungrouped":      {metric("REAL_TIME"), nil},
	}
	families := map[string]any{
		strategy.DetectorKindThreshold:       []any{map[string]any{"method": "gte", "threshold": 1}},
		strategy.DetectorKindSimpleRingRatio: map[string]any{"floor": 50, "ceil": nil},
	}
	for name, test := range queries {
		for kind, config := range families {
			t.Run(name+"/"+kind, func(t *testing.T) {
				source := g4SourceStrategy(t, 902, kind, config)
				var document map[string]any
				if err := json.Unmarshal(source.Document, &document); err != nil {
					t.Fatal(err)
				}
				document["items"].([]any)[0].(map[string]any)["query_configs"] = []any{test.query}
				raw, err := json.Marshal(document)
				if err != nil {
					t.Fatal(err)
				}
				source.Document = raw
				fact, err := freezeG4Catalog(t, buildG4Catalog(t, source))
				if err != nil {
					t.Fatal(err)
				}
				var primary *execution.DataRequirement
				for index := range fact.Requirements {
					if fact.Requirements[index].Role == execution.InputRolePrimary {
						primary = &fact.Requirements[index]
					}
				}
				if primary == nil {
					t.Fatalf("no primary requirement in %+v", fact.Requirements)
				}
				if !slices.Equal(primary.UnaggregatedIdentity, test.want) {
					t.Fatalf("primary unaggregated identity %v, want %v", primary.UnaggregatedIdentity, test.want)
				}
				// What the requirement's identity and the due Plan set digest are derived from does not carry it.
				if encoded, err := json.Marshal(primary); err != nil || strings.Contains(string(encoded), "UnaggregatedIdentity") {
					t.Fatalf("the primary as it is digested names the mark: %s (%v)", encoded, err)
				}
				for index := range fact.Requirements {
					if fact.Requirements[index].Role != execution.InputRolePrimary && len(fact.Requirements[index].UnaggregatedIdentity) != 0 {
						t.Fatalf("a dependency carries the mark: %+v", fact.Requirements[index])
					}
				}
			})
		}
	}
}
