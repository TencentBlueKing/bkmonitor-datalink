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
	"sync/atomic"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	queryPkg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

func TestReferenceEventESPartialAverageAcrossRoutes(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	start := time.Unix(1700000000, 0)
	cut := start.Add(time.Hour)
	end := cut.Add(time.Hour)
	for _, tc := range []struct {
		name                                                           string
		enabled, partialOld, partialNew, singleRoute, grouped, instant bool
	}{
		{name: "healthy"},
		{name: "old route partial", enabled: true, partialOld: true},
		{name: "new route partial", enabled: true, partialNew: true, grouped: true},
		{name: "both routes partial", enabled: true, partialOld: true, partialNew: true, instant: true},
		{name: "partial results disabled", partialOld: true, partialNew: true},
		{name: "single route partial", enabled: true, partialNew: true, singleRoute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls [2]atomic.Int32
			for route, partial := range []bool{tc.partialOld, tc.partialNew} {
				address := fmt.Sprintf("http://partial-average-%d.example.test", route)
				storageID := fmt.Sprintf("partial-average-%d", route)
				tsdb.SetStorage(storageID, &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: address})
				httpmock.RegisterResponder(http.MethodGet, address+"/avg_route",
					httpmock.NewStringResponder(http.StatusOK, `{"avg_route":{"mappings":{"properties":{"event_time":{"type":"long"},"service":{"type":"keyword"},"value":{"type":"double"}}}}}`))
				httpmock.RegisterResponder(http.MethodPost, address+"/avg_route/_search", func(req *http.Request) (*http.Response, error) {
					calls[route].Add(1)
					assertPartialESNativeParameter(t, req, tc.enabled)
					var body struct {
						Query struct {
							Bool struct {
								Filter struct {
									Range map[string]map[string]int64
								}
							}
						}
						Aggregations json.RawMessage
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						return nil, err
					}
					assert.Equal(t, map[string]int64{"gte": start.UnixMilli(), "lte": end.UnixMilli()}, body.Query.Bool.Filter.Range["event_time"])
					assert.Contains(t, string(body.Aggregations), `"stats":{"field":"value"}`)
					shards := rawESHealthyShards
					if partial {
						shards = rawESPartialShards
					}
					// 两个目标的有效样本数不同；单独对两个均值取平均会得到 20。
					stats := `{"sum":30,"count":3}`
					if route == 1 {
						stats = `{"sum":30,"count":1}`
					}
					aggregations := fmt.Sprintf(`{"_value":%s}`, stats)
					if tc.grouped {
						aggregations = fmt.Sprintf(`{"service":{"buckets":[{"key":"api","doc_count":5,"_value":%s}]}}`, stats)
					}
					return httpmock.NewStringResponse(http.StatusOK, fmt.Sprintf(`{"_shards":%s,"aggregations":%s}`, shards, aggregations)), nil
				})
			}
			routes := queryPkg.StorageClusterRecords{
				{StorageID: "partial-average-0", EnableTime: start.Add(-time.Hour).Unix()},
				{StorageID: "partial-average-1", EnableTime: cut.Unix()},
			}
			if tc.singleRoute {
				routes = nil
			}
			agg := structured.AggregateMethod{Method: "avg"}
			if tc.grouped {
				agg.Dimensions = []string{"service"}
			}
			q := &structured.QueryTs{
				SpaceUid:              "bkcc__2",
				Start:                 strconv.FormatInt(start.UnixMilli(), 10),
				End:                   strconv.FormatInt(end.UnixMilli(), 10),
				Step:                  "1h",
				Instant:               tc.instant,
				MetricMerge:           "a",
				AllowPartialESResults: tc.enabled,
				QueryList: []*structured.Query{{
					DataSource:          structured.BkLog,
					TableID:             "average.routes",
					FieldName:           "value",
					ReferenceName:       "a",
					AggregateMethodList: structured.AggregateMethodList{agg},
				}},
				TsDBMap: map[string]structured.TsDBs{"a": {{
					TableID:               "average.routes",
					DB:                    "avg_route",
					StorageID:             "partial-average-1",
					StorageType:           metadata.ElasticsearchStorageType,
					TimeField:             metadata.TimeField{Name: "event_time", Type: "long", Unit: "millisecond"},
					StorageClusterRecords: routes,
				}}},
			}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			body, err := json.Marshal(q)
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/query/ts/reference", bytes.NewReader(body)).WithContext(ctx)
			recorder := runCheckHandler(t, request, HandlerQueryReference)
			if tc.singleRoute {
				assert.Zero(t, calls[0].Load())
			} else {
				assert.EqualValues(t, 1, calls[0].Load())
			}
			assert.EqualValues(t, 1, calls[1].Load())
			if !tc.enabled && tc.partialOld && tc.partialNew {
				// 两路都因节点断连缺分片，是存储后端的失败。
				require.Equal(t, http.StatusBadGateway, recorder.Code, recorder.Body.String())
				return
			}
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var response struct {
				IsPartial bool             `json:"is_partial"`
				Status    *metadata.Status `json:"status"`
				Series    []struct {
					GroupValues []string    `json:"group_values"`
					Values      [][]float64 `json:"values"`
				} `json:"series"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			require.Len(t, response.Series, 1)
			require.NotEmpty(t, response.Series[0].Values)
			want := 15.0
			if tc.singleRoute {
				want = 30
			}
			assert.Equal(t, want, response.Series[0].Values[0][1])
			if tc.grouped {
				assert.Equal(t, []string{"api"}, response.Series[0].GroupValues)
			}
			wantPartial := tc.partialOld || tc.partialNew
			assert.Equal(t, wantPartial, response.IsPartial)
			if wantPartial {
				require.NotNil(t, response.Status)
				assert.Equal(t, metadata.QueryTsPartial, response.Status.Code)
			} else {
				assert.Nil(t, response.Status)
			}
		})
	}
}
