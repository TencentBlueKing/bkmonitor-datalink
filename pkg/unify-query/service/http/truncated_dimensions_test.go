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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	tsdbservice "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

// truncatedStore 注册一个 ES，按 node（或 node.name，都是字段 host 的别名）、service 分组时 service 在外层（写在后面的维度在外层，
// 与真实 ES 的应答一致）：外层没有返回的文档数是 serviceOmitted，返回的两个 service 下各有 hostOmitted 个文档没有返回，0 表示没有截断。
func truncatedStore(t *testing.T, id string, serviceOmitted, hostOmitted int64, at time.Time) structured.TsDBs {
	t.Helper()
	address := fmt.Sprintf("http://%s.example.test", id)
	index := strings.ReplaceAll(id, "-", "_")
	tsdb.SetStorage(id, &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: address})
	httpmock.RegisterResponder(http.MethodGet, address+"/", httpmock.NewStringResponder(http.StatusOK, `{"version":{"number":"7.10.2"}}`))
	httpmock.RegisterResponder(http.MethodGet, address+"/"+index, httpmock.NewStringResponder(http.StatusOK,
		`{"`+index+`":{"mappings":{"properties":{"event_time":{"type":"long"},"host":{"type":"keyword"},"service":{"type":"keyword"},"value":{"type":"double"}}}}}`))
	httpmock.RegisterResponder(http.MethodPost, address+"/"+index+"/_search", func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		values := map[string]any{"event_time": map[string]any{"buckets": []any{
			map[string]any{"key": at.UnixMilli(), "doc_count": 1, "_value": map[string]any{"value": 2}},
		}}}
		if !strings.Contains(string(body), `"date_histogram"`) {
			values = map[string]any{"_value": map[string]any{"value": 2}}
		}
		bucket := func(key string, inner map[string]any) map[string]any {
			out := map[string]any{"key": key, "doc_count": 1}
			for name, agg := range inner {
				out[name] = agg
			}
			return out
		}
		hosts := map[string]any{"host": map[string]any{"sum_other_doc_count": hostOmitted, "buckets": []any{bucket("h1", values)}}}
		services := map[string]any{"sum_other_doc_count": serviceOmitted, "buckets": []any{bucket("api", hosts), bucket("web", hosts)}}
		return httpmock.NewJsonResponse(http.StatusOK, map[string]any{
			"_shards": map[string]any{"total": 1, "successful": 1, "failed": 0}, "aggregations": map[string]any{"service": services},
		})
	})
	return structured.TsDBs{{
		TableID: "truncated." + index, DB: index, StorageID: id, StorageType: metadata.ElasticsearchStorageType,
		TimeField: metadata.TimeField{Name: "event_time", Type: "long", Unit: "millisecond"}, FieldAlias: metadata.FieldAlias{"node": "host", "node.name": "host"},
	}}
}

// 截断从 ES 的应答一直带到每种响应：按请求的维度名写，多路读取合在一起，named_outputs 各输出只带自己用到的，
// 不改变 status 和 is_partial；没有截断、或请求自己要的更少时不出现。
func TestTruncatedDimensionsInResponses(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	gin.SetMode(gin.TestMode)
	start := time.Unix(1700000040, 0)
	first := truncatedStore(t, "truncated-first", 7, 3, start)
	nodeOnly := truncatedStore(t, "truncated-node", 0, 3, start)
	serviceOnly := truncatedStore(t, "truncated-service", 5, 0, start)
	whole := truncatedStore(t, "truncated-whole", 0, 0, start)

	const nodeAndService = `["node","service"]`
	for _, tc := range []struct {
		name string
		// node 是第一个维度在请求里的名字，空为 node。
		node      string
		stores    map[string]structured.TsDBs
		merge     string
		limit     int
		reference bool
		shared    bool
		outputs   []structured.QueryOutput
		// want 是整个响应里依次出现的 truncated_dimensions，按输出顺序。
		want []string
	}{
		{name: "one store", stores: map[string]structured.TsDBs{"a": first}, merge: "a", want: []string{nodeAndService}},
		{name: "aggregated again by PromQL", stores: map[string]structured.TsDBs{"a": first}, merge: "sum(a)", want: []string{nodeAndService}},
		{name: "two stores of one reference", stores: map[string]structured.TsDBs{"a": append(append(structured.TsDBs{}, nodeOnly...), serviceOnly...)}, merge: "a", want: []string{nodeAndService}},
		{name: "two references", stores: map[string]structured.TsDBs{"a": nodeOnly, "b": serviceOnly}, merge: "a / b", want: []string{nodeAndService}},
		{
			name: "a dimension with a dot in its name", node: "node.name", stores: map[string]structured.TsDBs{"a": first}, merge: "a",
			want: []string{`["node.name","service"]`},
		},
		{
			// 和响应的 group_keys 一样写成还原后的名字。
			name: "the dot written as PromQL has to", node: "node__bk_46__name", stores: map[string]structured.TsDBs{"a": first}, merge: "a",
			want: []string{`["node.name","service"]`},
		},
		{name: "nothing omitted", stores: map[string]structured.TsDBs{"a": whole}, merge: "a"},
		{name: "fewer asked for", stores: map[string]structured.TsDBs{"a": first}, merge: "a", limit: 2},
		{name: "one fewer than the most", stores: map[string]structured.TsDBs{"a": first}, merge: "a", limit: tsdbservice.EsMaxSize - 1},
		{name: "the most asked for", stores: map[string]structured.TsDBs{"a": first}, merge: "a", limit: tsdbservice.EsMaxSize, want: []string{nodeAndService}},
		{name: "more asked for than the most", stores: map[string]structured.TsDBs{"a": first}, merge: "a", limit: tsdbservice.EsMaxSize + 1, want: []string{nodeAndService}},
		{name: "reference", stores: map[string]structured.TsDBs{"a": first}, merge: "a", reference: true, want: []string{nodeAndService}},
		{
			name: "reference of two stores", stores: map[string]structured.TsDBs{"a": append(append(structured.TsDBs{}, nodeOnly...), serviceOnly...)}, merge: "a",
			reference: true, want: []string{nodeAndService},
		},
		{name: "shared schema", stores: map[string]structured.TsDBs{"a": first}, merge: "a", shared: true, want: []string{nodeAndService}},
		{
			// 后两个输出命中第一个输出读过的缓存。
			name: "named outputs", stores: map[string]structured.TsDBs{"a": nodeOnly, "b": serviceOnly}, merge: "a / b",
			outputs: []structured.QueryOutput{{ReferenceName: "C", Expression: "a / b"}, {ReferenceName: "A", Expression: "a"}, {ReferenceName: "B", Expression: "b"}},
			want:    []string{nodeAndService, `["node"]`, `["service"]`},
		},
		{
			name: "a named output with nothing omitted", stores: map[string]structured.TsDBs{"a": first, "b": whole}, merge: "a",
			outputs: []structured.QueryOutput{{ReferenceName: "A", Expression: "a"}, {ReferenceName: "B", Expression: "b"}},
			want:    []string{nodeAndService, ""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := &structured.QueryTs{
				SpaceUid: "bkcc__2", Start: strconv.FormatInt(start.Unix(), 10), End: strconv.FormatInt(start.Add(time.Minute).Unix(), 10), Step: "60s",
				MetricMerge: tc.merge, TsDBMap: tc.stores,
			}
			for _, name := range []string{"a", "b"} {
				if _, ok := tc.stores[name]; !ok {
					continue
				}
				query.QueryList = append(query.QueryList, &structured.Query{
					TableID: "truncated.dimensions", FieldName: "value", ReferenceName: name, Limit: tc.limit,
					TimeAggregation:     structured.TimeAggregation{Function: "sum_over_time", Window: "60s"},
					AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Dimensions: []string{cmp.Or(tc.node, "node"), "service"}}},
				})
			}
			if len(tc.outputs) > 0 {
				query.ResponseContract, query.LegacyOutputRef, query.OutputList = structured.NamedOutputsV1, tc.outputs[0].ReferenceName, tc.outputs
			}
			body, err := json.Marshal(query)
			require.NoError(t, err)
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: query.SpaceUid})
			path, handler := "/query/ts", HandlerQueryTs
			if tc.reference {
				path, handler = "/query/ts/reference", HandlerQueryReference
			}
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)).WithContext(ctx)
			if tc.shared {
				request.Header.Set("Accept", sharedSchemaV1MediaType+", application/json")
			}
			// shared-schema 只在底层能报告刷新错误时才用。
			recorder := &sharedErrorAwareRecorder{ResponseRecorder: httptest.NewRecorder()}
			c, _ := gin.CreateTestContext(recorder)
			c.Request = request
			handler(c)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			answer := recorder.Body.String()
			require.NotContains(t, answer, `"is_partial":true`)
			require.NotContains(t, answer, `"status"`)
			require.NotContains(t, answer, `"series":[]`)
			if tc.shared {
				require.Contains(t, recorder.Header().Get("Content-Type"), sharedSchemaV1MediaType)
				lines := strings.Split(strings.TrimSpace(answer), "\n")
				var last struct {
					End json.RawMessage `json:"end"`
				}
				require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &last))
				answer = string(last.End)
			}
			type truncated struct {
				Dimensions json.RawMessage `json:"truncated_dimensions"`
			}
			var response struct {
				truncated
				Outputs []truncated `json:"outputs"`
			}
			require.NoError(t, json.Unmarshal([]byte(answer), &response), answer)
			var got []string
			if len(tc.outputs) > 0 {
				require.Nil(t, response.Dimensions, answer)
				for _, output := range response.Outputs {
					got = append(got, string(output.Dimensions))
				}
			} else if response.Dimensions != nil {
				got = append(got, string(response.Dimensions))
			}
			require.Equal(t, tc.want, got, answer)
			if len(tc.want) == 0 {
				require.NotContains(t, answer, "truncated_dimensions")
			}
		})
	}
}
