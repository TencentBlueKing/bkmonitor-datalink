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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goRedis "github.com/go-redis/redis/v8"
	"github.com/jarcoal/httpmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	redisUtil "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	ir "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

func TestMixedTableRoutes(t *testing.T) {
	// Redis 客户端为全局单例，使用独立进程避免影响其他用例。
	if os.Getenv("UQ_MIXED_TEST") != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMixedTableRoutes$", "-test.count=1")
		cmd.Env = append(os.Environ(), "UQ_MIXED_TEST=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	setupTableConditionsVM(t)
	server := miniredis.RunT(t)
	require.NoError(t, redisUtil.SetInstance(context.Background(), "mixed", "mixed", &goRedis.UniversalOptions{Addrs: []string{server.Addr()}}))
	t.Cleanup(redisUtil.Close)
	ctx := tableConditionsContext()
	router, err := influxdb.GetSpaceTsDbRouter()
	require.NoError(t, err)
	const addr = "http://mixed-labels.example.test"
	tsdb.SetStorage("7123", &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: addr})
	httpmock.RegisterResponder(http.MethodGet, addr+"/", httpmock.NewStringResponder(200, `{"version":{"number":"7.17.0"}}`))
	space := ir.Space{}
	var calls [2]atomic.Int32
	var checkPage, noRows atomic.Bool
	for i, index := range []string{"standard_logs", "mixed_logs"} {
		id := "logs." + index
		cluster := ir.LabelValue{Scalar: "A"}
		if i == 1 {
			cluster = ir.LabelValue{Values: []string{"A", "B"}}
		}
		detail := &ir.ResultTableDetail{
			TableId: id, StorageId: 7123, DB: index, StorageType: metadata.ElasticsearchStorageType,
			Fields: []string{"value"},
			Labels: map[string]ir.LabelValue{"scene": {Scalar: "k8s"}, "cluster_id": cluster},
		}
		if i == 1 {
			detail.Labels["kind"] = ir.LabelValue{Scalar: "mixed"}
		}
		detail.Options.TimeField = ir.TimeField{Name: "time", Type: "long", Unit: "millisecond"}
		require.NoError(t, router.Add(ctx, ir.ResultTableDetailKey, id, detail))
		space[id] = &ir.SpaceResultTable{TableId: id}
		registerRawESBatchMappingResponderWithProperties(t, addr, index, `"time":{"type":"long"},"value":{"type":"long"},"row_cluster":{"type":"keyword"}`, nil)
		httpmock.RegisterResponder(http.MethodPost, addr+"/"+index+"/_search", func(r *http.Request) (*http.Response, error) {
			calls[i].Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			assert.Equal(t, i == 1, strings.Contains(string(body), "row_cluster"), string(body))
			assert.NotContains(t, string(body), "cluster_id")
			if i == 1 {
				assert.Contains(t, string(body), `"row_cluster":{"query":"A"}`)
			}
			if checkPage.Load() {
				var page map[string]any
				assert.NoError(t, json.Unmarshal(body, &page))
				assert.Equal(t, 0.0, page["from"])
				assert.Equal(t, 2.0, page["size"])
			}
			if noRows.Load() {
				return httpmock.NewStringResponse(200, `{"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`), nil
			}
			if strings.Contains(string(body), `"search_after"`) {
				assert.Contains(t, string(body), fmt.Sprintf(`"search_after":[170000002000%d]`, i))
				return httpmock.NewStringResponse(200, `{"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":1,"relation":"eq"},"hits":[]}}`), nil
			}
			value := i + 1
			if strings.Contains(string(body), "date_histogram") {
				return httpmock.NewStringResponse(200, fmt.Sprintf(`{"aggregations":{"time":{"buckets":[{"key":1700000020000,"_value":{"value":%d}}]}}}`, value)), nil
			}
			if strings.Contains(string(body), "aggregations") {
				return httpmock.NewStringResponse(200, fmt.Sprintf(`{"aggregations":{"_value":{"value":%d}}}`, value)), nil
			}
			total := 1
			if r.URL.Query().Get("scroll") != "" && i == 1 {
				total = 2
			}
			return httpmock.NewStringResponse(200, fmt.Sprintf(`{"_scroll_id":"%[1]s","_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":%[4]d,"relation":"eq"},"hits":[{"_index":"%[1]s","_id":"%[1]s","sort":[170000002000%[2]d],"_source":{"time":170000002000%[2]d,"value":%[3]d}}]}}`, index, i, value, total)), nil
		})
	}
	require.NoError(t, router.Add(ctx, ir.SpaceToResultTableKey, tableConditionsSpace, &space))
	newQuery := func(path string) *structured.QueryTs {
		q := &structured.QueryTs{SpaceUid: tableConditionsSpace, Start: "1700000000000", End: "1700000049999", Step: "10s", MetricMerge: "a"}
		// 查询方要显式分开两路。示例用混表标记，标准表可以没有该标签。
		for i, op := range []string{structured.ConditionNotEqual, structured.ConditionEqual} {
			part := &structured.Query{
				DataSource: "bklog", ReferenceName: "a", FieldName: "value",
				TableIDConditions: structured.AllConditions{{
					{DimensionName: "scene", Operator: structured.ConditionEqual, Value: []string{"k8s"}},
					{DimensionName: "kind", Operator: op, Value: []string{"mixed"}},
					{DimensionName: "cluster_id", Operator: structured.ConditionEqual, Value: []string{"A"}},
				}},
			}
			if i == 1 {
				part.Conditions.FieldList = []structured.ConditionField{{DimensionName: "row_cluster", Operator: structured.ConditionEqual, Value: []string{"A"}}}
			}
			if !strings.HasPrefix(path, "raw") {
				part.AggregateMethodList = structured.AggregateMethodList{{Method: "sum"}}
			}
			if path == "ts" {
				part.TimeAggregation = structured.TimeAggregation{Function: "sum_over_time", Window: "10s"}
			}
			q.QueryList = append(q.QueryList, part)
		}
		return q
	}
	for _, path := range []string{"raw", "raw-page", "raw-cursor", "raw-scroll", "reference", "ts"} {
		t.Run(path, func(t *testing.T) {
			calls[0].Store(0)
			calls[1].Store(0)
			q := newQuery(path)
			if strings.HasPrefix(path, "raw") {
				q.OrderBy = structured.OrderBy{"-time"}
				q.Limit = 1
			}
			if path == "raw-page" {
				q.From = 1
				checkPage.Store(true)
				defer checkPage.Store(false)
			}
			if path == "raw-cursor" {
				q.IsSearchAfter = true
			}
			if path == "raw-scroll" {
				q.Scroll = "1m"
				q.SliceMax = 1
				q.OrderBy = nil
				checkMixedScroll(t, addr, q)
				for i := range calls {
					require.EqualValues(t, 1, calls[i].Load())
				}
				return
			}
			q.Instant = path == "reference"
			body, err := json.Marshal(q)
			require.NoError(t, err)
			handler := HandlerQueryTs
			url := "/query/ts"
			if path == "reference" {
				handler = HandlerQueryReference
				url += "/reference"
			}
			if strings.HasPrefix(path, "raw") {
				handler = HandlerQueryRaw
				url += "/raw"
			}
			req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body)).WithContext(tableConditionsContext())
			out := runCheckHandler(t, req, handler)
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			var result struct {
				Total   int
				List    []struct{ Value int }
				Series  []struct{ Values [][]float64 }
				Options metadata.ResultTableOptions `json:"result_table_options"`
			}
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &result))
			if strings.HasPrefix(path, "raw") {
				require.Equal(t, 2, result.Total)
				if q.IsSearchAfter {
					// 游标独立推进，每一路都应返回它读到的行，不能在合并后再裁剪。
					require.Len(t, result.List, 2)
					require.Equal(t, 2, result.List[0].Value)
					require.Equal(t, 1, result.List[1].Value)
					require.Len(t, result.Options, 2)
					q.ResultTableOptions = result.Options
					next := runRawESPartialRequest(t, q, nil)
					require.Equal(t, http.StatusOK, next.Code, next.Body.String())
					var page struct{ List []any }
					require.NoError(t, json.Unmarshal(next.Body.Bytes(), &page))
					require.Empty(t, page.List)
					for i := range calls {
						require.EqualValues(t, 2, calls[i].Load())
					}
					return
				}
				require.Len(t, result.List, 1)
				require.Equal(t, 2-q.From, result.List[0].Value)
			} else {
				require.Len(t, result.Series, 1)
				require.Len(t, result.Series[0].Values, 1)
				require.Equal(t, 3.0, result.Series[0].Values[0][1])
			}

			require.EqualValues(t, 1, calls[0].Load())
			require.EqualValues(t, 1, calls[1].Load())
		})
	}
	// 选表命中与 ES 返回行数无关，空结果也不能带上另一路的路由错误。
	noRows.Store(true)
	for _, tc := range []struct {
		name      string
		tables    []string
		configure func(*structured.QueryTs)
		misses    float64
	}{
		{"standard-only", []string{"logs.standard_logs"}, nil, 0},
		{"mixed-only", []string{"logs.mixed_logs"}, nil, 0},
		{"both-miss", nil, nil, 1},
		{"different-references", []string{"logs.standard_logs"}, func(q *structured.QueryTs) {
			q.QueryList[1].ReferenceName = "b"
			q.MetricMerge = "a+b"
		}, 1},
		{"unnamed-labels", []string{"logs.standard_logs"}, func(q *structured.QueryTs) {
			q.MetricMerge = ""
			for _, part := range q.QueryList {
				part.ReferenceName = ""
			}
		}, 1},
		{"explicit-tables", []string{"logs.standard_logs"}, func(q *structured.QueryTs) {
			q.QueryList[0].TableID = "logs.standard_logs"
			q.QueryList[1].TableID = "logs.unknown"
			for _, part := range q.QueryList {
				part.TableIDConditions = nil
			}
		}, 1},
		{"explicit-among-labels", []string{"logs.standard_logs"}, func(q *structured.QueryTs) {
			explicit := *q.QueryList[1]
			explicit.TableID = "logs.unknown"
			q.QueryList = []*structured.Query{q.QueryList[0], &explicit, q.QueryList[1]}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subset := ir.Space{}
			for _, id := range tc.tables {
				subset[id] = space[id]
			}
			require.NoError(t, router.Add(ctx, ir.SpaceToResultTableKey, tableConditionsSpace, &subset))
			q := newQuery("raw")
			if tc.configure != nil {
				tc.configure(q)
			}
			calls[0].Store(0)
			calls[1].Store(0)
			before := mixedTableMissCount(t)
			out := runRawESPartialRequest(t, q, nil)
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			var result struct {
				Status *metadata.Status
				List   []any
			}
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &result))
			assert.Empty(t, result.List)
			for i, id := range []string{"logs.standard_logs", "logs.mixed_logs"} {
				var want int32
				if subset[id] != nil {
					want = 1
				}
				assert.Equal(t, want, calls[i].Load(), id)
			}
			if tc.misses == 0 {
				assert.Nil(t, result.Status)
			} else if assert.NotNil(t, result.Status) {
				assert.Equal(t, metadata.SpaceTableIDFieldIsNotExists, result.Status.Code)
			}
			assert.Equal(t, tc.misses, mixedTableMissCount(t)-before)
		})
	}
	for _, tc := range []struct {
		name   string
		tables ir.Space
		misses float64
	}{
		{"exemplar-empty", ir.Space{}, 1},
		{"exemplar-standard", ir.Space{"logs.standard_logs": space["logs.standard_logs"]}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, router.Add(ctx, ir.SpaceToResultTableKey, tableConditionsSpace, &tc.tables))
			body, err := json.Marshal(newQuery("ts"))
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/query/ts/exemplar", bytes.NewReader(body)).WithContext(tableConditionsContext())
			before := mixedTableMissCount(t)
			out := runCheckHandler(t, req, HandlerQueryExemplar)
			require.Equal(t, http.StatusOK, out.Code, out.Body.String())
			var result struct{ Status *metadata.Status }
			require.NoError(t, json.Unmarshal(out.Body.Bytes(), &result))
			if tc.misses == 0 {
				require.Nil(t, result.Status)
			} else {
				require.NotNil(t, result.Status)
				require.Equal(t, metadata.SpaceTableIDFieldIsNotExists, result.Status.Code)
			}
			require.Equal(t, tc.misses, mixedTableMissCount(t)-before)
		})
	}
}

func mixedTableMissCount(t *testing.T) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	var total float64
	for _, family := range families {
		if family.GetName() != "unify_query_space_router_total" {
			continue
		}
		for _, counter := range family.GetMetric() {
			for _, label := range counter.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == metadata.SpaceTableIDFieldIsNotExists {
					total += counter.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// 标准表在第二页结束，混表更新游标后继续；每一页都从 Redis 恢复会话。
func checkMixedScroll(t *testing.T, addr string, q *structured.QueryTs) {
	t.Helper()
	cursors := make(chan string, 8)
	httpmock.RegisterResponder(http.MethodPost, addr+"/_search/scroll", func(r *http.Request) (*http.Response, error) {
		var body struct {
			ID string `json:"scroll_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		cursors <- body.ID
		if body.ID == "mixed_logs" {
			return httpmock.NewStringResponse(200, `{"_scroll_id":"mixed-next","_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":2,"relation":"eq"},"hits":[{"_index":"mixed_logs","_id":"next-doc","_source":{"time":1700000020002,"value":3}}]}}`), nil
		}
		return httpmock.NewStringResponse(200, `{"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0,"relation":"eq"},"hits":[]}}`), nil
	})
	httpmock.RegisterResponder(http.MethodDelete, addr+"/_search/scroll", httpmock.NewStringResponder(200, `{"succeeded":true,"num_freed":1}`))
	for page, want := range []struct {
		ids, cursors []string
		done         bool
	}{
		{[]string{"standard_logs", "mixed_logs"}, nil, false},
		{[]string{"next-doc"}, []string{"standard_logs", "mixed_logs"}, false},
		{nil, []string{"mixed-next"}, true},
	} {
		session := redisUtil.NewScrollSession("mixed", time.Minute, time.Second, 1, 3, 1)
		total, rows, options, routes, done, err := queryRawWithScroll(tableConditionsContext(), q, session)
		require.NoError(t, err)
		// scroll 返回本页行数。
		require.EqualValues(t, len(want.ids), total)
		if page == 0 {
			require.Len(t, options, 2)
		}
		require.Len(t, routes, 2)
		require.Equal(t, want.done, done, "page %d", page)
		var ids, used []string
		for _, row := range rows {
			ids = append(ids, row[metadata.KeyDocID].(string))
		}
		for len(cursors) > 0 {
			used = append(used, <-cursors)
		}
		require.ElementsMatch(t, want.ids, ids, "page %d", page)
		require.ElementsMatch(t, want.cursors, used, "page %d", page)
	}
}
