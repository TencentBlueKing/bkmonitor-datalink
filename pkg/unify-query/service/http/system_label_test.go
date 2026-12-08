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
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb/decoder"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/memcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/endpoint"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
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
	switchSystemLabel(t, true)
	mock.Init()
	// Only this test's answers: a statement another test left an answer for must not pass here.
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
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
		// Every pod folded into one name: one pod's series written before the label started, the other's after.
		`label_replace(a, "pod", "w", "", "")`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "5"}, Values: []victoriaMetrics.Value{{1741056600, "2"}}},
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
	t.Run("label_replace folding two pods keeps both", func(t *testing.T) {
		got := run(t, `label_replace(container_cpu_usage_seconds_total, "pod", "w", "", "")`)
		require.Len(t, got, 2, "two pods, not one entity")
		var values []any
		for _, s := range got {
			assert.Equal(t, []string{"pod"}, s.GroupKeys)
			for _, v := range s.Values {
				values = append(values, v[1])
			}
		}
		assert.ElementsMatch(t, []any{float64(1), float64(2)}, values)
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
	switchSystemLabel(t, true)
	mock.Init()
	// Only this test's answers: a statement another test left an answer for must not pass here.
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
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

// switchSystemLabel sets the system label switch for one test and restores it afterwards. On, it also gives every mocked
// VM table a salt switchover long before the tests' queries, so that their requests decide on the label; tests of the
// per table decision itself use setSystemLabel and saltTables instead. The package mock is initialised first: its
// one-time configuration load sets the switch from the configuration, and would undo a switch set before it.
func switchSystemLabel(t *testing.T, on bool) {
	t.Helper()
	setSystemLabel(t, on)
	if on {
		saltTables(t, saltedSince2023)
	}
}

// setSystemLabel sets only the switch, for one test.
func setSystemLabel(t *testing.T, on bool) {
	t.Helper()
	mock.Init()
	old := systemlabel.Enabled()
	systemlabel.SetEnabled(on)
	t.Cleanup(func() { systemlabel.SetEnabled(old) })
}

// saltedSince2023 is a switchover long before every query of these tests: the ingestion started writing bk_salt in
// November 2023 and the switchover took effect.
var saltedSince2023 = routerInfluxdb.SaltSwitchover{Kind: "enable", From: 1700000000, To: int64Ptr(1700000300), Applied: true}

func int64Ptr(v int64) *int64 { return &v }

// saltTables gives every mocked VM table these switchovers for one test, as metadata publishes them with the route.
func saltTables(t *testing.T, switchovers ...routerInfluxdb.SaltSwitchover) {
	t.Helper()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	t.Cleanup(influxdb.MockSaltAllVMTables(ctx, switchovers))
}

func allSystemLabelCounts(t *testing.T) map[string]float64 {
	out := map[string]float64{}
	for _, action := range []string{"without_added", "ignoring_added", "stripped", "merged", "explicit", "salted_collision", "salted_collision_relabel", "other"} {
		out[action] = systemLabelCount(t, action)
	}
	return out
}

// Off (the default), the statements go to VM as written and a bk_salt label in the data, such as a customer's own
// report carrying one, is an ordinary dimension: kept, not merged, not counted. The mocked VM answers only the
// statements as written.
func TestQueryPromQLSwitchOffSendsTheQueryAsWritten(t *testing.T) {
	switchSystemLabel(t, false)
	mock.Init()
	// Only this test's answers: a statement another test left an answer for must not pass here.
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	promql.MockEngine()

	start, end := time.Unix(1741056443, 0), time.Unix(1741060043, 0)
	matrix := func(series ...victoriaMetrics.Series) victoriaMetrics.Data {
		return victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: series}
	}
	answers := map[string]victoriaMetrics.Data{
		`sum without (pod) (a)`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"namespace": "n1", "bk_salt": "1"}, Values: []victoriaMetrics.Value{{1741056600, "6"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"namespace": "n1", "bk_salt": "2"}, Values: []victoriaMetrics.Value{{1741056600, "4"}}},
		),
		`a / b`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "p1"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "p1", "bk_salt": "7"}, Values: []victoriaMetrics.Value{{1741057200, "2"}}},
		),
		`label_replace(a, "pod", "w", "", "")`: matrix(
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w"}, Values: []victoriaMetrics.Value{{1741056600, "1"}}},
			victoriaMetrics.Series{Metric: victoriaMetrics.Metric{"pod": "w", "bk_salt": "5"}, Values: []victoriaMetrics.Value{{1741056600, "2"}}},
		),
	}
	set := map[string]any{}
	for stmt, data := range answers {
		for _, s := range []int64{start.Unix(), 1741056000} {
			set[fmt.Sprintf("query_range:%d%d600%s", s, end.Unix(), stmt)] = data
		}
	}
	mock.Vm.Set(set)
	counts := allSystemLabelCounts(t)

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
		// The group keys of a series listing come sorted either way; sort them anyway, the assertion is about the set.
		for _, s := range resp.Series {
			sort.Strings(s.GroupKeys)
		}
		return resp.Series
	}

	got := run(t, `sum without (pod) (container_cpu_usage_seconds_total)`)
	require.Len(t, got, 2, "split by the label as written")
	assert.Equal(t, []string{"bk_salt", "namespace"}, got[0].GroupKeys)

	got = run(t, `container_cpu_usage_seconds_total / kube_pod_info`)
	require.Len(t, got, 2, "not merged")
	assert.ElementsMatch(t, [][]string{{"pod"}, {"bk_salt", "pod"}}, [][]string{got[0].GroupKeys, got[1].GroupKeys})
	got = run(t, `label_replace(container_cpu_usage_seconds_total, "pod", "w", "", "")`)
	require.Len(t, got, 2, "as VM returned them")
	assert.Equal(t, counts, allSystemLabelCounts(t), "nothing is counted while off")
}

// A series listing from another store leaves a bk_salt there alone, switch on or off: it is the user's own dimension.
// Two series that differ only by it stay two rows.
func TestSeriesOfOtherStoresKeepTheirLabels(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	start, end := time.Unix(1729950000, 0), time.Unix(1729953600, 0)
	row := func(salt string) *decoder.Row {
		return &decoder.Row{
			Name:    "influxdb",
			Tags:    map[string]string{"namespace": "default", "bk_salt": salt},
			Columns: []string{influxdb.TimeColumnName, influxdb.ResultColumnName},
			Values:  [][]any{{start.Add(time.Minute).UnixNano(), 1}},
		}
	}
	answer := &decoder.Response{Results: []decoder.Result{{Series: []*decoder.Row{row("A"), row("B")}}}}
	var asked []string
	mock.InfluxDB.SetFallback(func(q string) (any, bool) {
		asked = append(asked, q)
		return answer, true
	})
	t.Cleanup(func() { mock.InfluxDB.SetFallback(nil) })

	run := func(keys ...string) string {
		c := metadata.InitHashID(ctx)
		metadata.SetUser(c, &metadata.User{SpaceUID: influxdb.SpaceUid})
		body, _ := json.Marshal(&Params{
			TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info",
			Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Limit: 10, Keys: keys,
		})
		req, _ := http.NewRequestWithContext(c, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
		w := &Writer{}
		HandlerSeries(&gin.Context{Request: req, Writer: w})
		return w.body()
	}
	for _, keys := range [][]string{nil, {"namespace"}, {"namespace", "bk_salt"}} {
		switchSystemLabel(t, false)
		off := run(keys...)
		switchSystemLabel(t, true)
		on := run(keys...)
		assert.Equal(t, off, on, "keys %v", keys)
		if len(keys) != 1 {
			var resp struct {
				Series [][]string `json:"series"`
			}
			require.NoError(t, json.Unmarshal([]byte(on), &resp), on)
			assert.Len(t, resp.Series, 2, "keys %v: two rows", keys)
		}
	}
	require.NotEmpty(t, asked, "the store was asked")
}

func TestInfoAPIsSwitchOffListTheLabel(t *testing.T) {
	switchSystemLabel(t, false)
	mock.Init()
	// Only this test's answers: a statement another test left an answer for must not pass here.
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	start, end := time.Unix(1729950000, 0), time.Unix(1729953600, 0)
	selector := `{result_table_id="2_bcs_prom_computation_result_table", __name__="container_cpu_usage_seconds_total_value"}`
	mock.Vm.Set(map[string]any{
		fmt.Sprintf("labels:%d%d%s", start.Unix(), end.Unix(), selector): []string{"__name__", "bk_salt", "namespace"},
		fmt.Sprintf("series:%d%d%s", start.Unix(), end.Unix(), selector): []map[string]string{
			{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "default", "bk_salt": "3"},
			{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "bkbase", "bk_salt": "4"},
		},
	})
	run := func(handler func(*gin.Context)) string {
		ctx = metadata.InitHashID(ctx)
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		body, _ := json.Marshal(&Params{
			TableID: "result_table.vm", Metric: "container_cpu_usage_seconds_total",
			Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Limit: 10,
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
		w := &Writer{}
		handler(&gin.Context{Request: req, Writer: w})
		return w.body()
	}
	assert.Equal(t, `["__name__","bk_salt","namespace"]`, run(HandlerTagKeys))
	got := run(HandlerSeries)
	var resp struct {
		Keys []string `json:"keys"`
	}
	require.NoError(t, json.Unmarshal([]byte(got), &resp), got)
	assert.Contains(t, resp.Keys, "bk_salt")
}

// Each storage path, switch off and on: only a statement bound for VM is rewritten, and only with the switch on. The
// engine path (InfluxDB, Elasticsearch, Doris and BkSql) never is: those stores never carry the platform's label, and a
// customer's own bk_salt there stays an ordinary dimension.
func TestSystemLabelTouchesOnlyTheVMPath(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	mock.Init()
	promql.MockEngine()
	// The router mock's own feature flags send result_table.vm, and only it, to VM.
	influxdb.MockSpaceRouter(ctx)

	query := func(ds, table, field string) *structured.QueryTs {
		return &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: "1744662513", End: "1744684113", Step: "60s", MetricMerge: "a / b",
			QueryList: []*structured.Query{
				{DataSource: ds, TableID: structured.TableID(table), FieldName: field, ReferenceName: "a",
					AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Without: true, Dimensions: []string{"pod"}}}},
				{DataSource: ds, TableID: structured.TableID(table), FieldName: field, ReferenceName: "b"},
			}}
	}
	for _, c := range []struct {
		name  string
		query func() *structured.QueryTs
		vm    bool
	}{
		{"vm", func() *structured.QueryTs {
			return query(structured.BkMonitor, influxdb.ResultTableVM, "container_cpu_usage_seconds_total")
		}, true},
		{"influxdb", func() *structured.QueryTs {
			return query(structured.BkMonitor, influxdb.ResultTableInfluxDB, "cpu_summary")
		}, false},
		{"elasticsearch", func() *structured.QueryTs { return query(structured.BkLog, influxdb.ResultTableEs, "gseIndex") }, false},
		{"doris", func() *structured.QueryTs { return query(structured.BkLog, influxdb.ResultTableDoris, "gseIndex") }, false},
		{"bk_sql", func() *structured.QueryTs { return query(structured.BkData, influxdb.ResultTableBkSQL, "value") }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stmts := map[bool]string{}
			for _, on := range []bool{false, true} {
				switchSystemLabel(t, on)
				_, stmt, _, err := queryTsToInstanceAndStmt(metadata.InitHashID(ctx), c.query())
				require.NoError(t, err)
				stmts[on] = stmt
			}
			assert.NotContains(t, stmts[false], systemlabel.Salt, "off: as written")
			if c.vm {
				assert.Contains(t, stmts[true], "without (pod, bk_salt)")
				assert.Contains(t, stmts[true], "ignoring (bk_salt)")
				return
			}
			assert.Equal(t, stmts[false], stmts[true], "the engine path is left as written with the switch on")
		})
	}
}

// The VM path hands the rewrite the conditions sent in place of the references: absent of one table's reference
// carries its result_table_id, so the side has labels and the matching gets the label as usual.
func TestSystemLabelAbsentReadsTheSentCondition(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	mock.Init()
	promql.MockEngine()
	influxdb.MockSpaceRouter(ctx)
	switchSystemLabel(t, true)
	q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: "1744662513", End: "1744684113", Step: "60s", MetricMerge: "b * absent(a)",
		QueryList: []*structured.Query{
			{DataSource: structured.BkMonitor, TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "container_cpu_usage_seconds_total", ReferenceName: "a"},
			{DataSource: structured.BkMonitor, TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "kube_pod_info", ReferenceName: "b"},
		}}
	_, stmt, _, err := queryTsToInstanceAndStmt(metadata.InitHashID(ctx), q)
	require.NoError(t, err)
	assert.Equal(t, `b * ignoring (bk_salt) absent(a)`, stmt)
}

// Named outputs bound for VM get the same rewrite as the main expression. The mocked VM answers only the rewritten
// statements, so an output left as written reads no data.
func TestNamedOutputsHideTheSystemLabel(t *testing.T) {
	switchSystemLabel(t, true)
	mock.Init()
	// Only this test's answers: a statement another test left an answer for must not pass here.
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
	promql.MockEngine()
	ctx := metadata.InitHashID(context.Background())
	for key, value := range map[string]any{
		memcache.RistrettoNumCountersPath: 1e7, memcache.RistrettoMaxCostPath: 1 << 30,
		memcache.RistrettoBufferItemsPath: 64, memcache.RistrettoExpiredTimePath: 60,
		memcache.RistrettoExpiredTimeFluxValuePath: 20,
	} {
		old := viper.Get(key)
		viper.Set(key, value)
		t.Cleanup(func() { viper.Set(key, old) })
	}
	influxdb.MockSpaceRouter(ctx)

	start, end := time.Unix(1741160443, 0), time.Unix(1741164043, 0)
	data := victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: []victoriaMetrics.Series{
		{Metric: victoriaMetrics.Metric{"pod": "p1"}, Values: []victoriaMetrics.Value{{1741160400, "1"}}},
	}}
	set := map[string]any{}
	for _, stmt := range []string{`a / ignoring (bk_salt) b`, `a`} {
		for _, s := range []int64{start.Unix(), start.Unix() - start.Unix()%600} {
			set[fmt.Sprintf("query_range:%d%d600%s", s, end.Unix(), stmt)] = data
		}
	}
	mock.Vm.Set(set)

	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
	q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Step: "10m",
		MetricMerge: "a / b", QueryList: []*structured.Query{
			{TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "container_cpu_usage_seconds_total", ReferenceName: "a"},
			{TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "kube_pod_info", ReferenceName: "b"},
		}}
	q.ResponseContract = structured.NamedOutputsV1
	q.LegacyOutputRef = "A"
	q.OutputList = []structured.QueryOutput{{ReferenceName: "A", Expression: "a / b"}, {ReferenceName: "B", Expression: "a"}}
	result, err := queryTsNamedOutputs(ctx, q)
	require.NoError(t, err)
	require.Len(t, result.Outputs, 2)
	for _, output := range result.Outputs {
		require.NotEmpty(t, output.Tables, "the mocked VM answers only the rewritten statement")
	}
}

// A request decides once, when its VmExpand is built: one that decided the label away runs as written even if the switch
// is turned on before it is done, and nothing re-reads the switch.
func TestDecisionIsTheRequestsOwn(t *testing.T) {
	setSystemLabel(t, false)
	ctx := metadata.InitHashID(context.Background())
	metadata.GetQueryParams(ctx).SetSystemLabelActive(false)
	expr, err := parser.ParseExpr(`sum without (pod) (a)`)
	require.NoError(t, err)
	systemlabel.SetEnabled(true)
	assert.Equal(t, `sum without (pod) (a)`, hideSystemLabels(ctx, expr, nil).String())
	assert.False(t, metadata.GetQueryParams(ctx).SystemLabelActive)
	assert.False(t, metadata.GetQueryParams(ctx).KeepSystemLabels)
}

// GET /capabilities answers without authentication, like the health check, and follows the switch.
func TestCapabilities(t *testing.T) {
	setDefaultConfig()
	oldJwt := JwtEnabled
	JwtEnabled = true
	t.Cleanup(func() { JwtEnabled = oldJwt })
	engine, public, private := newEngine()
	registerOtherHandlers(endpoint.NewRegisterHandler(context.Background(), private))
	public.POST("/probe", func(c *gin.Context) { c.Status(http.StatusOK) })

	t.Setenv("POD_NAME", "unify-query-0")
	for _, on := range []bool{false, true} {
		switchSystemLabel(t, on)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, viper.GetString(CapabilitiesHandlePathConfigPath), nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body.String())
		want := "disabled"
		if on {
			want = "per_table"
		}
		assert.Equal(t, map[string]any{
			"capabilities": map[string]any{"bk_salt_system_label": want},
			"instance":     "unify-query-0",
			"version":      config.Version,
			"commit_id":    config.CommitHash,
		}, got)
	}

	// The same engine does authenticate: an unauthenticated call to a public route is refused.
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/probe", bytes.NewReader([]byte("{}"))))
	assert.NotEqual(t, http.StatusOK, w.Code)
}

// The /check preview shows the statement the query path would send, deciding the same way from the expression and the
// tables it reads: as written over tables without a switchover, rewritten over a salted one, with the switch on.
func TestCheckPreviewFollowsTheDecision(t *testing.T) {
	setSystemLabel(t, true)
	ctx := vmCheckMetricqlTestCtx(t)
	start, end := time.Unix(1718865258, 0), time.Unix(1718868858, 0)
	metadata.GetQueryParams(ctx).SetTime(start, start, end, time.Minute, "s", "UTC").SetLookBackDelta(5 * time.Minute)
	preview := func(switchovers []routerInfluxdb.SaltSwitchover) string {
		qr := metadata.QueryReference{
			"a": {{QueryList: []*metadata.Query{{TableID: "t.a", VmRt: "rt_a", VmCondition: `__name__="a_value", result_table_id="rt_a"`, SaltSwitchovers: switchovers}}}},
			"b": {{QueryList: []*metadata.Query{{TableID: "t.b", VmRt: "rt_b", VmCondition: `__name__="b_value", result_table_id="rt_b"`}}}},
		}
		got, err := vmCheckMetricql(ctx, queryTsMinimalForVmCheck(t, ctx, `sum without (pod) (a) / b`, "a", "b"), qr)
		require.NoError(t, err)
		return got
	}
	plain := preview(nil)
	assert.NotContains(t, plain, systemlabel.Salt)
	assert.Contains(t, plain, "sum without (pod) (")
	salted := preview([]routerInfluxdb.SaltSwitchover{saltedSince2023})
	assert.Contains(t, salted, "sum without (pod, bk_salt) (")
	assert.Contains(t, salted, "/ ignoring (bk_salt) ")
}

// queryPromQLSeries runs one PromQL request against the mocked space over [start, end] with a 10m step.
func queryPromQLSeries(t *testing.T, q string, start, end time.Time) []systemLabelSeries {
	t.Helper()
	ctx := metadata.InitHashID(context.Background())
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
	return resp.Series
}

// With the switch on, a request decides by the tables it reads: one whose tables never had a switchover, or whose read
// window ends before a table's switchover (less the late margin), is sent as written and keeps a bk_salt label of its
// data as an ordinary dimension, uncounted; only a request reading salted data is rewritten. The mocked VM answers the
// written and the rewritten statement differently.
func TestQueryPromQLDecidesPerTable(t *testing.T) {
	setSystemLabel(t, true)
	mock.Init()
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	promql.MockEngine()

	start, end := time.Unix(1741056443, 0), time.Unix(1741060043, 0)
	answer := func(value string, metric victoriaMetrics.Metric) victoriaMetrics.Data {
		return victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: []victoriaMetrics.Series{
			{Metric: metric, Values: []victoriaMetrics.Value{{1741056600, value}}},
		}}
	}
	set := map[string]any{}
	for stmt, data := range map[string]victoriaMetrics.Data{
		`sum without (pod) (a)`:          answer("1", victoriaMetrics.Metric{"namespace": "n1", "bk_salt": "7"}),
		`sum without (pod, bk_salt) (a)`: answer("2", victoriaMetrics.Metric{"namespace": "n1"}),
	} {
		for _, s := range []int64{start.Unix(), 1741056000} {
			set[fmt.Sprintf("query_range:%d%d600%s", s, end.Unix(), stmt)] = data
		}
	}
	mock.Vm.Set(set)
	const q = `sum without (pod) (container_cpu_usage_seconds_total)`

	asWritten := func(t *testing.T) {
		before := allSystemLabelCounts(t)
		got := queryPromQLSeries(t, q, start, end)
		require.Len(t, got, 1)
		assert.Equal(t, []string{"bk_salt", "namespace"}, got[0].GroupKeys, "an ordinary dimension")
		assert.Equal(t, float64(1), got[0].Values[0][1])
		assert.Equal(t, before, allSystemLabelCounts(t))
	}
	t.Run("tables without a switchover", asWritten)
	t.Run("a switchover after the read window", func(t *testing.T) {
		// The window ends at end; the table starts getting Salt 2h later, more than the 1h late margin.
		saltTables(t, routerInfluxdb.SaltSwitchover{Kind: "enable", From: end.Unix() + 2*3600})
		asWritten(t)
	})
	t.Run("a salted table", func(t *testing.T) {
		saltTables(t, saltedSince2023)
		before := systemLabelCount(t, "without_added")
		got := queryPromQLSeries(t, q, start, end)
		require.Len(t, got, 1)
		assert.Equal(t, []string{"namespace"}, got[0].GroupKeys)
		assert.Equal(t, float64(2), got[0].Values[0][1])
		assert.Equal(t, before+1, systemLabelCount(t, "without_added"))
	})
}

// GET /capabilities?table_id= lists the table's switchovers as the query path resolves it: through the router's local
// store and memory cache, in the request's tenant, not by reading Redis (which the mocked router never wrote them to).
func TestCapabilitiesListsTheTablesSwitchovers(t *testing.T) {
	setDefaultConfig()
	setSystemLabel(t, true)
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	engine, _, private := newEngine()
	registerOtherHandlers(endpoint.NewRegisterHandler(context.Background(), private))
	saltTable := func(t *testing.T, query string) (any, bool) {
		t.Helper()
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, viper.GetString(CapabilitiesHandlePathConfigPath)+query, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body.String())
		v, ok := got["salt_table"]
		return v, ok
	}

	_, ok := saltTable(t, "")
	assert.False(t, ok, "only when a table is named")
	for _, query := range []string{"?table_id=a%20b", "?table_id=" + strings.Repeat("x", 257), "?table_id=t.x&bk_tenant_id=a/b"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, viper.GetString(CapabilitiesHandlePathConfigPath)+query, nil))
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
	}
	got, _ := saltTable(t, "?table_id="+influxdb.ResultTableVM)
	assert.Equal(t, []any{}, got, "no switchover yet")
	got, _ = saltTable(t, "?table_id=no.such_table")
	assert.Equal(t, []any{}, got)

	saltTables(t, saltedSince2023, routerInfluxdb.SaltSwitchover{Kind: "rekey", From: 1765000000})
	got, _ = saltTable(t, "?table_id="+influxdb.ResultTableVM)
	assert.Equal(t, []any{float64(1700000000), float64(1765000000)}, got, "every from, not only the first")

	t.Run("each tenant's own table", func(t *testing.T) {
		router, err := influxdb.GetSpaceTsDbRouter()
		require.NoError(t, err)
		old := influxdb.MultiTenantMode
		influxdb.MultiTenantMode = true
		t.Cleanup(func() { influxdb.MultiTenantMode = old })
		detail := routerInfluxdb.ResultTableDetail{TableId: influxdb.ResultTableVM, VmRt: "2_bcs_prom_computation_result_table",
			SaltSwitchovers: []routerInfluxdb.SaltSwitchover{saltedSince2023}}
		key := influxdb.ResultTableVM + "|tenant-a"
		require.NoError(t, router.Add(ctx, routerInfluxdb.ResultTableDetailKey, key, &detail))
		t.Cleanup(func() { _ = router.Delete(ctx, routerInfluxdb.ResultTableDetailKey, key) })

		got, _ := saltTable(t, "?table_id="+influxdb.ResultTableVM+"&bk_tenant_id=tenant-a")
		assert.Equal(t, []any{float64(1700000000)}, got)
		got, _ = saltTable(t, "?table_id="+influxdb.ResultTableVM+"&bk_tenant_id=tenant-b")
		assert.Equal(t, []any{}, got)
	})
}

// A structured query with an aligned time aggregation is rendered with offset -(step-1ms) (align_influxdb_result, on by
// default). The offset reads up to a step later than the query's end, no more: a table whose switchover comes (less the
// late margin) a little after the end decides on the label through it, one whose switchover comes later does not, and
// a salted one does.
func TestStructuredTimeAggregationDecidesPerTable(t *testing.T) {
	setSystemLabel(t, true)
	influxdb.MockSpaceRouter(metadata.InitHashID(context.Background()))
	old := AlignInfluxdbResult
	AlignInfluxdbResult = true
	t.Cleanup(func() { AlignInfluxdbResult = old })

	const end = int64(1741060043)
	decide := func(t *testing.T) (string, bool) {
		t.Helper()
		ctx := metadata.InitHashID(context.Background())
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: "1741056443", End: fmt.Sprintf("%d", end), Step: "1m",
			MetricMerge: "a", QueryList: []*structured.Query{{
				TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "container_cpu_usage_seconds_total",
				ReferenceName:       "a",
				TimeAggregation:     structured.TimeAggregation{Function: "count_over_time", Window: "1m"},
				AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Without: true, Dimensions: []string{"pod"}}},
			}}}
		_, stmt, _, err := queryTsToInstanceAndStmt(ctx, q)
		require.NoError(t, err)
		return stmt, metadata.GetQueryParams(ctx).SystemLabelActive
	}
	late := int64(systemlabel.LateMargin().Seconds())
	for _, c := range []struct {
		name string
		from int64
		want bool
	}{
		// The window reads to end plus a step (the range end rounded up) plus 59.999s (the offset): 90s after end is
		// within it, 5m after is not.
		{"switchover reached only through the offset", end + late + 90, true},
		{"switchover after what the offset reads", end + late + 300, false},
		{"salted", saltedSince2023.From, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			saltTables(t, routerInfluxdb.SaltSwitchover{Kind: "enable", From: c.from})
			stmt, active := decide(t)
			assert.Contains(t, stmt, "offset -", "the aligned rendering")
			assert.Equal(t, c.want, active)
			assert.Equal(t, c.want, strings.Contains(stmt, "bk_salt"), stmt)
		})
	}
}

// A request that does not decide on the label answers exactly as with the switch off, the version before the label
// existed: the same request with the switch off and on gives the same response body byte for byte, over tables without a
// switchover, on /query/ts (an aligned time aggregation), /query/ts/promql, named outputs, series and tag keys. The mocked VM answers whatever it is sent with data carrying
// bk_salt, so a request that rewrote, stripped or merged would show.
func TestUndecidedRequestsAnswerAsWithTheSwitchOff(t *testing.T) {
	setSystemLabel(t, false)
	mock.Vm.Clear()
	t.Cleanup(mock.Vm.Clear)
	influxdb.MockSpaceRouter(metadata.InitHashID(context.Background()))
	promql.MockEngine()
	oldAlign := AlignInfluxdbResult
	AlignInfluxdbResult = true
	t.Cleanup(func() { AlignInfluxdbResult = oldAlign })

	start, end := time.Unix(1741056443, 0), time.Unix(1741060043, 0)
	wrap := func(data any) any {
		resp := mock.VmResponse{Result: true, Code: "00"}
		resp.Data.List = append(resp.Data.List, mock.VmList{Data: data})
		return resp
	}
	series := []victoriaMetrics.Series{
		{Metric: victoriaMetrics.Metric{"namespace": "n1", "pod": "p1", "bk_salt": "7"}, Values: []victoriaMetrics.Value{{1741056600, "1"}, {1741057200, "2"}}},
		{Metric: victoriaMetrics.Metric{"namespace": "n1", "pod": "p1"}, Values: []victoriaMetrics.Value{{1741056600, "3"}}},
		{Metric: victoriaMetrics.Metric{"namespace": "n2", "pod": "p2", "bk_salt": "9"}, Values: []victoriaMetrics.Value{{1741056600, "4"}}},
	}
	mock.Vm.SetFallback(func(key string) (any, bool) {
		switch {
		case strings.HasPrefix(key, "query_range:"):
			return wrap(victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: series}), true
		case strings.HasPrefix(key, "labels:"):
			return wrap([]string{"__name__", "bk_salt", "namespace"}), true
		case strings.HasPrefix(key, "series:"):
			return wrap([]map[string]string{
				{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "default", "bk_salt": "3"},
				{"__name__": "container_cpu_usage_seconds_total_value", "namespace": "default"},
			}), true
		}
		return nil, false
	})
	t.Cleanup(func() { mock.Vm.SetFallback(nil) })

	newCtx := func() context.Context {
		ctx := metadata.InitHashID(context.Background())
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		return ctx
	}
	handle := func(handler func(*gin.Context), body any) string {
		ctx := newCtx()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(raw))
		w := &Writer{}
		handler(&gin.Context{Request: req, Writer: w})
		return w.body()
	}
	queryTs := func() *structured.QueryTs {
		return &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()),
			Step: "10m", Timezone: "Asia/Shanghai", MetricMerge: "a", QueryList: []*structured.Query{{
				TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "container_cpu_usage_seconds_total", ReferenceName: "a",
				TimeAggregation:     structured.TimeAggregation{Function: "count_over_time", Window: "10m"},
				AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Without: true, Dimensions: []string{"pod"}}},
			}}}
	}
	info := &Params{TableID: "result_table.vm", Metric: "container_cpu_usage_seconds_total",
		Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Limit: 10}
	requests := map[string]func() string{
		"query_ts": func() string { return handle(HandlerQueryTs, queryTs()) },
		"promql without": func() string {
			return handle(HandlerQueryPromQL, &structured.QueryPromQL{PromQL: `sum without (pod) (container_cpu_usage_seconds_total)`,
				Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Step: "10m", Timezone: "Asia/Shanghai"})
		},
		"promql selector": func() string {
			return handle(HandlerQueryPromQL, &structured.QueryPromQL{PromQL: `container_cpu_usage_seconds_total`,
				Start: fmt.Sprintf("%d", start.Unix()), End: fmt.Sprintf("%d", end.Unix()), Step: "10m", Timezone: "Asia/Shanghai"})
		},
		"named outputs": func() string {
			q := queryTs()
			q.ResponseContract = structured.NamedOutputsV1
			q.LegacyOutputRef = "A"
			q.OutputList = []structured.QueryOutput{{ReferenceName: "A", Expression: "a"}}
			result, err := queryTsNamedOutputs(newCtx(), q)
			require.NoError(t, err)
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			return string(raw)
		},
		"series":   func() string { return handle(HandlerSeries, info) },
		"tag keys": func() string { return handle(HandlerTagKeys, info) },
	}
	for _, state := range []string{"no switchover"} {
		t.Run(state, func(t *testing.T) {
			for name, request := range requests {
				systemlabel.SetEnabled(false)
				off := request()
				systemlabel.SetEnabled(true)
				on := request()
				assert.Contains(t, off, "bk_salt", "%s: the data carries the label", name)
				assert.Equal(t, off, on, name)
			}
		})
	}
}

// /check from the routes, through checkQueryTsData: the preview of a query over a table without a switchover is the
// statement as written, over a salted table it is rewritten, as the query path sends them.
func TestCheckPreviewFromTheRoutes(t *testing.T) {
	setSystemLabel(t, true)
	influxdb.MockSpaceRouter(metadata.InitHashID(context.Background()))
	preview := func(t *testing.T) string {
		t.Helper()
		ctx := metadata.InitHashID(context.Background())
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: "1741056443", End: "1741060043", Step: "1m",
			MetricMerge: "sum without (pod) (a)", QueryList: []*structured.Query{{
				TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "container_cpu_usage_seconds_total", ReferenceName: "a",
			}}}
		_, _, err := checkQueryTsData(ctx, q)
		require.NoError(t, err)
		return metadata.GetCheckPreviewMetricQL(ctx)
	}
	plain := preview(t)
	assert.Contains(t, plain, "sum without (pod) (")
	assert.NotContains(t, plain, systemlabel.Salt)
	saltTables(t, saltedSince2023)
	assert.Contains(t, preview(t), "sum without (pod, bk_salt) (")
}
