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
	"net/http"
	"net/http/httptest"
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

func TestQueryTsEventAggregateAcrossStorageSwitch(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	const start int64 = 1700000000000
	const bucket = start + 20000
	// A → B → A。第一次切换后，同一个 10 秒桶内 A 有五个 2 和一个 14，B 有五个 10。
	for _, tc := range []struct {
		source, method, outer string
		old, next, want       float64
		oldBackend            string
	}{
		{"bk_log_search", "count", "sum", 6, 5, 11, "es"},
		{"bklog", "sum", "sum", 24, 50, 74, "es"},
		{"bklog", "min", "min", 2, 10, 2, "es"},
		{"bk_apm", "max", "max", 14, 10, 14, "es"},
		{"bkapm", "avg", "avg", 24, 50, 74.0 / 11, "es"},
		{"bkapm", "avg", "avg", 24, 50, 74.0 / 11, "doris"},
		{"bklog", "count", "sum", 6, 5, 5, "missing"},
	} {
		t.Run(tc.source+"/"+tc.method+"/"+tc.oldBackend, func(t *testing.T) {
			ids := []string{"event-ts-a", "event-ts-b"}
			var calls [2]atomic.Int32
			for i, part := range []struct {
				value float64
				count int
			}{{tc.old, 6}, {tc.next, 5}} {
				if i == 0 && tc.oldBackend == "missing" {
					ids[i] = "event-ts-missing"
					continue
				}
				if i == 0 && tc.oldBackend == "doris" {
					ids[i] = "event-ts-doris"
					matcher := httpmock.BodyContainsString("event_ts_doris").WithName("event-ts-doris")
					httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, func(r *http.Request) (*http.Response, error) {
						var req struct{ SQL string }
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							return nil, err
						}
						if strings.HasPrefix(req.SQL, "SHOW") || strings.HasPrefix(req.SQL, "DESC") {
							return onlineQueryGoldenBKSQLResponse([]map[string]any{{"Field": "time", "Type": "BIGINT"}, {"Field": "value", "Type": "BIGINT"}, {"Field": "service", "Type": "VARCHAR"}})
						}
						calls[i].Add(1)
						assert.Contains(t, req.SQL, "SUM(`value`)")
						assert.Contains(t, req.SQL, "COUNT(`value`)")
						return onlineQueryGoldenBKSQLResponse([]map[string]any{{sql_expr.TimeStamp: bucket, "service": "api", sql_expr.Value: part.value, "__bk_avg_count__": part.count}})
					})
					t.Cleanup(func() { httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, nil) })
					continue
				}
				addr := "http://" + ids[i] + ".example.test"
				tsdb.SetStorage(ids[i], &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: addr})
				httpmock.RegisterResponder(http.MethodGet, addr+"/", httpmock.NewStringResponder(http.StatusOK, `{"version":{"number":"7.17.0"}}`))
				registerRawESBatchMappingResponderWithProperties(t, addr, "events", `"time":{"type":"long"},"value":{"type":"long"},"service":{"type":"keyword"}`, nil)
				httpmock.RegisterResponder(http.MethodPost, addr+"/events/_search", func(r *http.Request) (*http.Response, error) {
					calls[i].Add(1)
					var body struct{ Aggregations json.RawMessage }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						return nil, err
					}
					method := tc.method
					metric := fmt.Sprintf(`{"value":%v}`, part.value)
					switch method {
					case "count":
						method = "value_count"
					case "avg":
						method = "stats"
						metric = fmt.Sprintf(`{"sum":%v,"count":%d}`, part.value, part.count)
					}
					assert.Contains(t, string(body.Aggregations), fmt.Sprintf(`"%s":{"field":"value"}`, method))
					response := fmt.Sprintf(`{"aggregations":{"service":{"buckets":[{"key":"api","time":{"buckets":[{"key":%d,"_value":%s}]}}]}}}`, bucket, metric)
					return httpmock.NewStringResponse(http.StatusOK, response), nil
				})
			}
			routes := query.StorageClusterRecords{
				{StorageID: ids[0], EnableTime: start/1000 - 3600},
				{StorageID: ids[1], EnableTime: start/1000 + 10},
				{StorageID: ids[0], EnableTime: start/1000 + 40},
			}
			if tc.oldBackend == "doris" {
				old := query.Record{StorageID: ids[0], StorageType: metadata.BkSqlStorageType, DB: "event_ts_doris", Measurement: "doris", ClusterName: "old"}
				for _, i := range []int{0, 2} {
					old.EnableTime = routes[i].EnableTime
					routes[i] = old
				}
			}
			q := &structured.QueryTs{
				SpaceUid:    "bkcc__2",
				Start:       strconv.FormatInt(start, 10),
				End:         strconv.FormatInt(start+49999, 10),
				Step:        "10s",
				MetricMerge: "a",
				QueryList: []*structured.Query{{
					DataSource:          tc.source,
					TableID:             "logs.events",
					ReferenceName:       "a",
					FieldName:           "value",
					TimeAggregation:     structured.TimeAggregation{Function: tc.method + "_over_time", Window: "10s"},
					AggregateMethodList: structured.AggregateMethodList{{Method: tc.outer, Dimensions: []string{"service"}}},
				}},
				TsDBMap: map[string]structured.TsDBs{"a": {{
					TableID:               "logs.events",
					DB:                    "events",
					StorageID:             ids[1],
					StorageType:           metadata.ElasticsearchStorageType,
					TimeField:             metadata.TimeField{Name: "time", Type: "long", Unit: "millisecond"},
					StorageClusterRecords: routes,
				}}},
			}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			body, err := json.Marshal(q)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/query/ts", bytes.NewReader(body)).WithContext(ctx)
			recorder := runCheckHandler(t, req, HandlerQueryTs)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var out struct {
				Status    *metadata.Status `json:"status"`
				IsPartial bool             `json:"is_partial"`
				Tables    []struct {
					GroupValues []string    `json:"group_values"`
					Values      [][]float64 `json:"values"`
				} `json:"series"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
			require.Len(t, out.Tables, 1)
			assert.Equal(t, []string{"api"}, out.Tables[0].GroupValues)
			assert.Contains(t, out.Tables[0].Values, []float64{float64(bucket), tc.want})
			assert.EqualValues(t, 1, calls[1].Load())
			if tc.oldBackend == "missing" {
				require.NotNil(t, out.Status)
				assert.Equal(t, metadata.QueryTsPartial, out.Status.Code)
			} else {
				assert.EqualValues(t, 1, calls[0].Load())
				assert.Nil(t, out.Status)
			}
			assert.Equal(t, tc.oldBackend == "missing", out.IsPartial)
		})
	}
}
