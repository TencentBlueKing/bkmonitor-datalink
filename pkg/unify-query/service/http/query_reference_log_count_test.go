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
