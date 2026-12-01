// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
)

func systemLabelCount(t *testing.T, action string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, family := range families {
		if family.GetName() != "unify_query_system_label_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "action" && label.GetValue() == action {
					total += sample.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

type systemLabelSeries struct {
	GroupKeys   []string `json:"group_keys"`
	GroupValues []string `json:"group_values"`
	Values      [][]any  `json:"values"`
}

// The mocked VM answers only the statements the query path is expected to send, so an unrewritten statement finds no
// data and the case fails.
func TestQueryPromQLHidesTheSystemLabel(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	promql.MockEngine()

	start, end := time.Unix(1741056443, 0), time.Unix(1741060043, 0)
	matrix := func(series ...victoriaMetrics.Series) victoriaMetrics.Data {
		return victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: series}
	}
	answers := map[string]victoriaMetrics.Data{
		`sum without (pod, bk_salt) (a)`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"bcs_cluster_id": "BCS-K8S-00000", "namespace": "n1"}, Values: []victoriaMetrics.Value{{1741056600, "6"}}},
		),
		// Two series of the same pod: before and after the label started.
		`a / ignoring (bk_salt) b`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "p1"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "p1", "bk_salt": "7"}, Values: []victoriaMetrics.Value{{1741057200, "2"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "p2", "bk_salt": "9"}, Values: []victoriaMetrics.Value{{1741056600, "3"}}},
		),
		// Folding Pod names into the workload collapses two salted series: the expression's doing.
		`label_replace(a, "pod", "$1", "pod", "(.*)-[^-]+")`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "3"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "4"}, Values: []victoriaMetrics.Value{{1741056600, "2"}}},
		),
		// The same collision in a plain selector: only the ingestion can have caused it.
		`a`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "3"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "4"}, Values: []victoriaMetrics.Value{{1741056600, "2"}}},
		),
		`sum by (bk_salt) (a)`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"bk_salt": "3"}, Values: []victoriaMetrics.Value{{1741056600, "4"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"bk_salt": "7"}, Values: []victoriaMetrics.Value{{1741056600, "5"}}},
		),
	}
	set := map[string]any{}
	for stmt, data := range answers {
		for _, s := range []int64{start.Unix(), 1741056000} {
			set[fmt.Sprintf("query_range:%d%d600%s", s, end.Unix(), stmt)] = data
		}
	}
	mock.Vm.Set(set)

	run := func(t *testing.T, q string) []systemLabelSeries {
		ctx = metadata.InitHashID(ctx)
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		body, _ := json.Marshal(&structured.QueryPromQL{
			PromQL: q, Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()),
			Step: "10m", Timezone: "Asia/Shanghai",
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(body))
		w := &Writer{}
		HandlerQueryPromQL(&gin.Context{Request: req, Writer: w})
		var resp struct {
			Series []systemLabelSeries `json:"series"`
		}
		require.NoError(t, json.Unmarshal([]byte(w.body()), &resp), w.body())
		sort.Slice(resp.Series, func(i, j int) bool {
			return fmt.Sprint(resp.Series[i].GroupValues) < fmt.Sprint(resp.Series[j].GroupValues)
		})
		return resp.Series
	}

	t.Run("without gets the label", func(t *testing.T) {
		before := systemLabelCount(t, "without_added")
		got := run(t, `sum without (pod) (container_cpu_usage_seconds_total)`)
		require.Len(t, got, 1)
		assert.Equal(t, []string{"bcs_cluster_id", "namespace"}, got[0].GroupKeys)
		assert.Equal(t, before+1, systemLabelCount(t, "without_added"))
	})
	t.Run("binary operation ignores the label and the result loses it", func(t *testing.T) {
		before := systemLabelCount(t, "ignoring_added")
		got := run(t, `container_cpu_usage_seconds_total / kube_pod_info`)
		require.Len(t, got, 2)
		assert.Equal(t, []string{"pod"}, got[0].GroupKeys)
		assert.Equal(t, []string{"p1"}, got[0].GroupValues)
		assert.Len(t, got[0].Values, 2, "the pod's two series are one")
		assert.Equal(t, []string{"pod"}, got[1].GroupKeys)
		assert.Equal(t, before+1, systemLabelCount(t, "ignoring_added"))
	})
	t.Run("a collision after label_replace is the expression's", func(t *testing.T) {
		plain, relabel := systemLabelCount(t, "salted_collision"), systemLabelCount(t, "salted_collision_relabel")
		got := run(t, `label_replace(container_cpu_usage_seconds_total, "pod", "$1", "pod", "(.*)-[^-]+")`)
		require.Len(t, got, 2, "both kept")
		assert.Equal(t, relabel+1, systemLabelCount(t, "salted_collision_relabel"))
		assert.Equal(t, plain, systemLabelCount(t, "salted_collision"))
	})
	t.Run("a collision in a plain selector is the ingestion's", func(t *testing.T) {
		plain, relabel := systemLabelCount(t, "salted_collision"), systemLabelCount(t, "salted_collision_relabel")
		got := run(t, `container_cpu_usage_seconds_total`)
		require.Len(t, got, 2, "both kept")
		assert.Equal(t, plain+1, systemLabelCount(t, "salted_collision"))
		assert.Equal(t, relabel, systemLabelCount(t, "salted_collision_relabel"))
	})
	t.Run("grouping by the label keeps it", func(t *testing.T) {
		before := systemLabelCount(t, "explicit")
		got := run(t, `sum by (bk_salt) (container_cpu_usage_seconds_total)`)
		require.Len(t, got, 2)
		assert.Equal(t, []string{"bk_salt"}, got[0].GroupKeys)
		assert.Equal(t, []string{"3"}, got[0].GroupValues)
		assert.Equal(t, before+1, systemLabelCount(t, "explicit"))
	})
}

func TestInfoAPIsHideTheSystemLabel(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	start, end := time.Unix(1729950000, 0), time.Unix(1729953600, 0)
	selector := `{result_table_id="2_bcs_prom_computation_result_table", __name__="container_cpu_usage_seconds_total_value"}`
	mock.Vm.Set(map[string]any{
		fmt.Sprintf("labels:%d%d%s", start.Unix(), end.Unix(), selector): []string{"__name__", "bk_salt", "namespace"},
		fmt.Sprintf("series:%d%d%s", start.Unix(), end.Unix(), selector): []map[string]string{
			// The handler takes the keys from the first series; it carries the label here.
			{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "default", "bk_salt": "3"},
			{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "default"},
			{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "bkbase", "bk_salt": "4"},
		},
	})

	run := func(t *testing.T, handler func(*gin.Context), params *Params) string {
		ctx = metadata.InitHashID(ctx)
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		body, _ := json.Marshal(params)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
		w := &Writer{}
		handler(&gin.Context{Request: req, Writer: w})
		return w.body()
	}
	params := func(keys ...string) *Params {
		return &Params{
			TableID: "result_table.vm", Metric: "container_cpu_usage_seconds_total",
			Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Limit: 10, Keys: keys,
		}
	}

	t.Run("tag keys", func(t *testing.T) {
		assert.Equal(t, `["__name__","namespace"]`, run(t, HandlerTagKeys, params()))
	})
	t.Run("series", func(t *testing.T) {
		got := run(t, HandlerSeries, params())
		var resp struct {
			Keys   []string   `json:"keys"`
			Series [][]string `json:"series"`
		}
		require.NoError(t, json.Unmarshal([]byte(got), &resp), got)
		assert.Equal(t, []string{"__name__", "namespace"}, resp.Keys)
		assert.ElementsMatch(t, [][]string{
			{"container_cpu_usage_seconds_total_value", "default"},
			{"container_cpu_usage_seconds_total_value", "bkbase"},
		}, resp.Series)
	})
	t.Run("series naming the label lists it", func(t *testing.T) {
		got := run(t, HandlerSeries, params("namespace", "bk_salt"))
		var resp struct {
			Keys []string `json:"keys"`
		}
		require.NoError(t, json.Unmarshal([]byte(got), &resp), got)
		assert.Contains(t, resp.Keys, "bk_salt")
	})
}
