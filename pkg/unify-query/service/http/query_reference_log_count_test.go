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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/bksql/sql_expr"
)

func TestReferenceESCountWithoutKeepsQueryStart(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	const esURL = "http://count-without.example.test"
	const index = "count_without"
	const storageID = "reference-count-without"
	tsdb.SetStorage(storageID, &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: esURL})
	registerRawESBatchMappingResponder(t, esURL, index)
	httpmock.RegisterResponder(http.MethodPost, esURL+"/"+index+"/_search", func(r *http.Request) (*http.Response, error) {
		var body struct{ Aggregations json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		assert.JSONEq(t, `{"_value":{"value_count":{"field":"trace_id"}}}`, string(body.Aggregations))
		return httpmock.NewStringResponse(http.StatusOK, `{"aggregations":{"_value":{"value":3}}}`), nil
	})
	for _, instant := range []bool{false, true} {
		t.Run(fmt.Sprintf("instant=%t", instant), func(t *testing.T) {
			q := rawESBatchIntegrationQuery(storageID, "trace-a", rawESBatchIntegrationRoute{
				referenceName: "a", tableID: "logs.count", index: index,
			})
			// 查询完全落在同一分钟内，起点晚于分钟边界。
			const startMillis int64 = 1700000000000
			q.Start = strconv.FormatInt(startMillis, 10)
			q.End = strconv.FormatInt(startMillis+30000, 10)
			q.Instant, q.Step, q.MetricMerge = instant, "1m", "a"
			q.QueryList[0].DataSource = structured.BkLog
			q.QueryList[0].FieldName = "trace_id"
			q.QueryList[0].AggregateMethodList = structured.AggregateMethodList{{Method: "count", Window: "1m", Without: true}}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			data, err := queryReferenceWithPromEngine(ctx, q)
			require.NoError(t, err)
			require.Len(t, data.Tables, 1)
			require.Len(t, data.Tables[0].Values, 1)
			assert.EqualValues(t, startMillis, data.Tables[0].Values[0][0])
			assert.EqualValues(t, 3, data.Tables[0].Values[0][1])
		})
	}
}

func TestReferenceLogTotalCountAcrossDorisAndES(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	const base int64 = 1700000000000
	const esURL = "http://log-count.example.test"
	old := query.Record{
		StorageID: "count-old", StorageType: metadata.BkSqlStorageType,
		DB: "count_old_doris", Measurement: "doris", ClusterName: "count-test",
		EnableTime: base/1000 - 3600,
	}
	next := query.Record{
		StorageID: "count-new", StorageType: metadata.ElasticsearchStorageType,
		DB: "count_new_es", Measurement: "__default__", EnableTime: base/1000 + 4,
	}
	back := old
	back.EnableTime = base/1000 + 8
	tsdb.SetStorage(next.StorageID, &tsdb.Storage{Type: next.StorageType, Address: esURL})
	registerRawESBatchMappingResponderWithProperties(t, esURL, next.DB, `"dtEventTimeStamp":{"type":"long"}`, nil)

	// 切换前同一秒的三条不同日志分布在两侧。第 5 秒的同一条日志在两侧各存一份。
	oldDocs := []int64{385, 391, 5000}
	newDocs := []int64{844, 4000, 5000}
	for _, tc := range []struct {
		name     string
		from, to int64
		want     int
	}{
		{"切点前同秒分流", 0, 999, 3},
		{"跨切点并包含切点上的新日志", 391, 4000, 3},
		{"双写的两条明细", 5000, 5999, 2},
		{"回切到同一张表", 0, 10000, 6},
		{"两端都没有命中", 10000, 10999, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to := base+tc.from, base+tc.to
			count := func(docs []int64) int {
				n := 0
				for _, offset := range docs {
					if tc.from <= offset && offset <= tc.to {
						n++
					}
				}
				return n
			}
			var dorisCalls, esCalls atomic.Int32
			matcher := httpmock.BodyContainsString(old.DB).WithName("log-total-count")
			httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, func(r *http.Request) (*http.Response, error) {
				var req struct{ SQL string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				if strings.HasPrefix(req.SQL, "SHOW") || strings.HasPrefix(req.SQL, "DESC") {
					return onlineQueryGoldenBKSQLResponse([]map[string]any{{"Field": "dtEventTimeStamp", "Type": "BIGINT"}})
				}
				dorisCalls.Add(1)
				assert.Contains(t, req.SQL, "COUNT(")
				assert.Contains(t, req.SQL, fmt.Sprintf("`dtEventTimeStamp` >= %d AND `dtEventTimeStamp` <= %d", from, to))
				return onlineQueryGoldenBKSQLResponse([]map[string]any{{sql_expr.Value: count(oldDocs)}})
			})
			t.Cleanup(func() { httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, nil) })
			httpmock.RegisterResponder(http.MethodPost, esURL+"/"+next.DB+"/_search", func(r *http.Request) (*http.Response, error) {
				esCalls.Add(1)
				var req struct{ Query, Aggregations json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				assert.JSONEq(t, fmt.Sprintf(`{"bool":{"filter":{"range":{"dtEventTimeStamp":{"gte":%d,"lte":%d}}}}}`, from, to), string(req.Query))
				assert.Contains(t, string(req.Aggregations), `"value_count"`)
				return httpmock.NewStringResponse(http.StatusOK, fmt.Sprintf(`{"aggregations":{"_value":{"value":%d}}}`, count(newDocs))), nil
			})
			q := &structured.QueryTs{
				SpaceUid:    "bkcc__2",
				Start:       strconv.FormatInt(from, 10),
				End:         strconv.FormatInt(to, 10),
				Step:        "1m",
				MetricMerge: "a",
				QueryList: []*structured.Query{{
					DataSource:          structured.BkLog,
					TableID:             "logs.cutover",
					FieldName:           "dtEventTimeStamp",
					ReferenceName:       "a",
					AggregateMethodList: structured.AggregateMethodList{{Method: "count"}},
				}},
				TsDBMap: map[string]structured.TsDBs{"a": {{
					TableID:               "logs.cutover",
					TimeField:             metadata.TimeField{Name: "dtEventTimeStamp", Type: "long", Unit: "millisecond"},
					StorageClusterRecords: query.StorageClusterRecords{old, next, back},
				}}},
			}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			data, err := queryReferenceWithPromEngine(ctx, q)
			require.NoError(t, err)
			require.Nil(t, data.Status)
			assert.False(t, data.IsPartial)
			require.Len(t, data.Tables, 1)
			require.Len(t, data.Tables[0].Values, 1)
			assert.EqualValues(t, tc.want, data.Tables[0].Values[0][1])
			assert.EqualValues(t, 1, dorisCalls.Load())
			assert.EqualValues(t, 1, esCalls.Load())
		})
	}
}

func TestAPMTokensAcrossStorageSwitch(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	// 第一分桶跨切点。同一 trace 在 Doris 有 10、30 两个值，在 ES 有 80；
	// 下一桶旧侧只有 NULL，新侧有 7。trace-b 只在 ES 返回。
	const start int64 = 1699999980000
	const end = start + 119999
	const esURL = "http://apm-tokens.example.test"
	old := query.Record{
		StorageID: "tokens-old", StorageType: metadata.BkSqlStorageType,
		DB: "tokens_old_doris", Measurement: "doris", ClusterName: "old", EnableTime: start/1000 - 3600,
	}
	next := query.Record{
		StorageID: "tokens-new", StorageType: metadata.ElasticsearchStorageType,
		DB: "tokens_new_es", Measurement: "__default__", EnableTime: start/1000 + 45,
	}
	back := old
	back.EnableTime = start/1000 + 95
	tsdb.SetStorage(next.StorageID, &tsdb.Storage{Type: next.StorageType, Address: esURL})
	registerRawESBatchMappingResponderWithProperties(t, esURL, next.DB, `"dtEventTimeStamp":{"type":"long"},"tokens":{"type":"double"},"trace_id":{"type":"keyword"}`, nil)
	httpmock.RegisterResponder(http.MethodGet, esURL+"/", httpmock.NewStringResponder(http.StatusOK, `{"version":{"number":"7.17.0"}}`))

	for _, tc := range []struct {
		name, method string
		bucket       bool
		oldValue     float64
		wantA, wantB []float64
	}{
		{"按Trace汇总Tokens", "sum", false, 40, []float64{127}, []float64{7}},
		{"每分钟Tokens", "sum", true, 40, []float64{120, 7}, []float64{7}},
		{"每分钟有效数", "count", true, 2, []float64{3, 1}, []float64{1}},
		{"每分钟最小值", "min", true, 10, []float64{10, 7}, []float64{7}},
		{"每分钟最大值", "max", true, 30, []float64{80, 7}, []float64{7}},
		{"每分钟加权均值", "avg", true, 40, []float64{40, 7}, []float64{7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var oldCalls, newCalls atomic.Int32
			matcher := httpmock.BodyContainsString(old.DB).WithName("apm-tokens")
			httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, func(r *http.Request) (*http.Response, error) {
				var req struct{ SQL string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				if strings.HasPrefix(req.SQL, "SHOW") || strings.HasPrefix(req.SQL, "DESC") {
					return onlineQueryGoldenBKSQLResponse([]map[string]any{{"Field": "dtEventTimeStamp", "Type": "BIGINT"}, {"Field": "trace_id", "Type": "VARCHAR"}, {"Field": "tokens", "Type": "DOUBLE"}})
				}
				oldCalls.Add(1)
				assert.Contains(t, req.SQL, fmt.Sprintf("`dtEventTimeStamp` >= %d AND `dtEventTimeStamp` <= %d", start, end))
				assert.Contains(t, req.SQL, "GROUP BY COALESCE(`trace_id`, ' ')")
				rows := []map[string]any{{"trace_id": "trace-a", sql_expr.Value: tc.oldValue}}
				if tc.bucket {
					rows[0][sql_expr.TimeStamp] = start
					rows = append(rows, map[string]any{"trace_id": "trace-a", sql_expr.TimeStamp: start + 60000, sql_expr.Value: nil})
				}
				if tc.method == "avg" {
					assert.Contains(t, req.SQL, "SUM(`tokens`)")
					assert.Contains(t, req.SQL, "COUNT(`tokens`)")
					rows[0]["__bk_avg_count__"] = 2
					rows[1]["__bk_avg_count__"] = 0
				} else {
					assert.Contains(t, req.SQL, strings.ToUpper(tc.method)+"(`tokens`)")
				}
				return onlineQueryGoldenBKSQLResponse(rows)
			})
			t.Cleanup(func() { httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, nil) })

			httpmock.RegisterResponder(http.MethodPost, esURL+"/"+next.DB+"/_search", func(r *http.Request) (*http.Response, error) {
				newCalls.Add(1)
				var req struct{ Aggregations, Query json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, err
				}
				assert.JSONEq(t, fmt.Sprintf(`{"bool":{"filter":{"range":{"dtEventTimeStamp":{"gte":%d,"lte":%d}}}}}`, start, end), string(req.Query))
				esMethod := tc.method
				if esMethod == "avg" {
					esMethod = "stats"
				} else if esMethod == "count" {
					esMethod = "value_count"
				}
				assert.Contains(t, string(req.Aggregations), fmt.Sprintf(`"%s":{"field":"tokens"}`, esMethod))
				assert.Contains(t, string(req.Aggregations), `"field":"trace_id"`)
				assert.Equal(t, tc.bucket, strings.Contains(string(req.Aggregations), `"date_histogram"`))
				term := func(trace string, value float64) map[string]any {
					metric := map[string]any{"value": value}
					switch tc.method {
					case "avg":
						metric = map[string]any{"sum": value, "count": 1}
					case "count":
						metric["value"] = 1
					}
					return map[string]any{"key": trace, "doc_count": 1, "_value": metric}
				}
				terms := func(buckets ...map[string]any) map[string]any { return map[string]any{"buckets": buckets} }
				aggs := map[string]any{"trace_id": terms(term("trace-a", 87), term("trace-b", 7))}
				if tc.bucket {
					aggs = map[string]any{"dtEventTimeStamp": map[string]any{"buckets": []map[string]any{
						{"key": start, "trace_id": terms(term("trace-a", 80), term("trace-b", 7))},
						{"key": start + 60000, "trace_id": terms(term("trace-a", 7))},
					}}}
				}
				return httpmock.NewJsonResponse(http.StatusOK, map[string]any{"aggregations": aggs})
			})
			methods := structured.AggregateMethodList{{Method: tc.method, Dimensions: structured.Dimensions{"trace_id"}}}
			if tc.bucket {
				methods = append(methods, structured.AggregateMethod{Method: "date_histogram", Window: "1m"})
			}
			q := &structured.QueryTs{
				SpaceUid: "bkcc__2",
				Start:    strconv.FormatInt(start, 10),
				End:      strconv.FormatInt(end, 10),
				Step:     "1m", MetricMerge: "a", Instant: !tc.bucket,
				QueryList: []*structured.Query{{
					DataSource: structured.BkApm, TableID: "apm.spans",
					FieldName: "tokens", ReferenceName: "a", AggregateMethodList: methods,
				}},
				TsDBMap: map[string]structured.TsDBs{"a": {{
					TableID:               "apm.spans",
					TimeField:             metadata.TimeField{Name: "dtEventTimeStamp", Type: "long", Unit: "millisecond"},
					StorageClusterRecords: query.StorageClusterRecords{old, next, back},
				}}},
			}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			data, err := queryReferenceWithPromEngine(ctx, q)
			require.NoError(t, err)
			require.Nil(t, data.Status)
			assert.EqualValues(t, 1, oldCalls.Load())
			assert.EqualValues(t, 1, newCalls.Load())
			require.Len(t, data.Tables, 2)
			got := map[string][]float64{}
			for _, table := range data.Tables {
				require.Equal(t, []string{"trace_id"}, table.GroupKeys)
				for n, row := range table.Values {
					assert.EqualValues(t, start+int64(n)*60000, row[0])
					got[table.GroupValues[0]] = append(got[table.GroupValues[0]], row[1].(float64))
				}
			}
			assert.Equal(t, map[string][]float64{"trace-a": tc.wantA, "trace-b": tc.wantB}, got)
		})
	}
}
