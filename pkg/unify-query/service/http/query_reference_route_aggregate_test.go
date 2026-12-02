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

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

func TestReferenceAcrossStorageRoutes(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	const base int64 = 1700000000000
	// 旧库和新库各有越过交接时间的记录，区分完整时间查询与半开分段查询。
	docs := [][]struct{ ms, value int64 }{
		{{1000, 2}, {4000, 20}, {8000, 5}},
		{{2000, 7}, {4000, 3}, {8000, 11}},
	}
	var calls [2]atomic.Int32
	for i, id := range []string{"reference-old", "reference-new"} {
		address := "http://" + id + ".example.test"
		tsdb.SetStorage(id, &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: address})
		registerRawESBatchMappingResponderWithProperties(t, address, "route_metrics", `"event_time":{"type":"long"},"value":{"type":"long"}`, nil)
		httpmock.RegisterResponder(http.MethodPost, address+"/route_metrics/_search", func(r *http.Request) (*http.Response, error) {
			var body struct {
				Query struct {
					Bool struct {
						Filter struct{ Range map[string]map[string]int64 }
					}
				}
				Aggregations map[string]map[string]json.RawMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				return nil, err
			}
			calls[i].Add(1)
			bounds := body.Query.Bool.Filter.Range["event_time"]
			lower, hasLower := bounds["gte"]
			upper, inclusive := bounds["lte"]
			if !inclusive {
				upper = bounds["lt"]
			}
			if !hasLower || upper == 0 {
				return nil, fmt.Errorf("unexpected ES range: %v", bounds)
			}
			var value int64
			distinct := make(map[int64]bool)
			for _, doc := range docs[i] {
				ts := base + doc.ms
				if ts < lower || ts > upper || (!inclusive && ts == upper) {
					continue
				}
				value += doc.value
				distinct[doc.value] = true
			}
			if _, ok := body.Aggregations["_value"]["cardinality"]; ok {
				value = int64(len(distinct))
			}
			return httpmock.NewStringResponse(http.StatusOK, fmt.Sprintf(`{"aggregations":{"_value":{"value":%d}}}`, value)), nil
		})
	}
	old := query.Record{StorageID: "reference-old", EnableTime: base/1000 - 3600}
	next := query.Record{StorageID: "reference-new", EnableTime: base/1000 + 4}
	missing := query.Record{StorageID: "reference-unavailable", EnableTime: next.EnableTime}
	back := query.Record{StorageID: "reference-old", EnableTime: base/1000 + 8}
	switchOnce := query.StorageClusterRecords{old, next}
	switchBack := query.StorageClusterRecords{old, next, back}
	for _, tc := range []struct {
		name, source, method string
		routes               query.StorageClusterRecords
		start, end           int64
		want                 int
		calls                [2]int32
	}{
		{"省略数据源按切点求和", "", "sum", switchOnce, 0, 7000, 5, [2]int32{1, 1}},
		{"显式监控源按切点求和", "bkmonitor", "sum", switchOnce, 0, 7000, 5, [2]int32{1, 1}},
		{"监控回切保留三个分段", "", "sum", switchBack, 0, 10000, 10, [2]int32{2, 1}},
		{"日志回切按两个物理目标求和", "bklog", "sum", switchBack, 0, 10000, 48, [2]int32{1, 1}},
		{"APM 按完整时间求和", "bkapm", "sum", switchOnce, 0, 7000, 32, [2]int32{1, 1}},
		{"跨库去重缺少中间态", "bklog", "cardinality", switchOnce, 0, 7000, -1, [2]int32{}},
		{"跨库去重新库缺实例也不能返回旧库结果", "bklog", "cardinality", query.StorageClusterRecords{old, missing}, 0, 7000, -1, [2]int32{}},
		{"终点正好切换也涉及两个目标", "bklog", "cardinality", switchOnce, 0, 4000, -1, [2]int32{}},
		{"切点前只有旧段生效", "bklog", "cardinality", switchOnce, 0, 3999, 1, [2]int32{1, 0}},
		{"切点后只有新段生效", "bklog", "cardinality", switchOnce, 4000, 7999, 1, [2]int32{0, 1}},
		{"回切跨库去重", "bkapm", "cardinality", switchBack, 0, 10000, -1, [2]int32{}},
		{"同一目标重复登记只做一次去重", "bklog", "cardinality", query.StorageClusterRecords{old, back}, 0, 10000, 3, [2]int32{1, 0}},
		{"无历史的单库去重", "bklog", "cardinality", nil, 0, 7000, 2, [2]int32{1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls[0].Store(0)
			calls[1].Store(0)
			q := &structured.QueryTs{
				SpaceUid:    "bkcc__2",
				Start:       strconv.FormatInt(base+tc.start, 10),
				End:         strconv.FormatInt(base+tc.end, 10),
				Step:        "1m",
				Instant:     true,
				MetricMerge: "a",
				QueryList: []*structured.Query{{
					DataSource: tc.source, TableID: "logs.switch", FieldName: "value", ReferenceName: "a",
					AggregateMethodList: structured.AggregateMethodList{{Method: tc.method}},
				}},
				TsDBMap: map[string]structured.TsDBs{"a": {{
					TableID: "logs.switch", DB: "route_metrics", StorageID: old.StorageID, StorageType: metadata.ElasticsearchStorageType,
					TimeField:             metadata.TimeField{Name: "event_time", Type: "long", Unit: "millisecond"},
					StorageClusterRecords: tc.routes,
				}}},
			}
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: q.SpaceUid})
			body, err := json.Marshal(q)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "/query/ts/reference", bytes.NewReader(body)).WithContext(ctx)
			out := runCheckHandler(t, req, HandlerQueryReference)
			if tc.want < 0 {
				require.Equal(t, http.StatusBadRequest, out.Code, out.Body.String())
				require.Contains(t, out.Body.String(), "cardinality cannot be merged across storage routes")
			} else {
				require.Equal(t, http.StatusOK, out.Code, out.Body.String())
				var data struct {
					Series    []struct{ Values [][]float64 } `json:"series"`
					Status    *metadata.Status
					IsPartial bool `json:"is_partial"`
				}
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &data))
				require.Nil(t, data.Status)
				require.False(t, data.IsPartial)
				require.Len(t, data.Series, 1)
				require.Len(t, data.Series[0].Values, 1)
				require.EqualValues(t, tc.want, data.Series[0].Values[0][1])
			}
			require.Equal(t, tc.calls, [2]int32{calls[0].Load(), calls[1].Load()})
		})
	}
}
