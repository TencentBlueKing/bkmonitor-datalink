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
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jarcoal/httpmock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

const requestMetadataSpace = "bkcc__2"

var requestMetadataStart = time.Unix(1700000040, 0)

func answerAtOnce() {}

// answeringTable 把 table 路由到一个索引：调用 wait 之后答复，failed 时答 500。
func answeringTable(table string, wait func(), failed bool) queryRawCharacterizationRoute {
	index := table + "_index"
	httpmock.RegisterResponder(http.MethodGet, mock.EsUrl+"/"+index, httpmock.NewStringResponder(http.StatusOK,
		`{"`+index+`":{"mappings":{"properties":{"dtEventTimeStamp":{"type":"date"},"host":{"type":"keyword"},"value":{"type":"double"}}}}}`))
	httpmock.RegisterResponder(http.MethodPost, mock.EsUrl+"/"+index+"/_search", func(*http.Request) (*http.Response, error) {
		wait()
		if failed {
			return httpmock.NewStringResponse(http.StatusInternalServerError, `{"error":{"type":"boom","reason":"boom"},"status":500}`), nil
		}
		return httpmock.NewStringResponse(http.StatusOK, fmt.Sprintf(`{"_shards":{"total":1,"successful":1,"failed":0},"aggregations":{"host":{"buckets":[
			{"key":"h1","doc_count":1,"dtEventTimeStamp":{"buckets":[{"key":%d,"doc_count":1,"_value":{"value":2}}]}}]}}}`, requestMetadataStart.UnixMilli())), nil
	})
	return queryRawCharacterizationRoute{tableID: table, index: index, dataLabel: table}
}

// requestMetadataQuery 按 host 求和，每个 table 一个引用，全部相加。
func requestMetadataQuery(t *testing.T, tables ...string) []byte {
	t.Helper()
	query := &structured.QueryTs{
		SpaceUid: requestMetadataSpace, Step: "60s",
		Start: strconv.FormatInt(requestMetadataStart.Unix(), 10), End: strconv.FormatInt(requestMetadataStart.Add(time.Minute).Unix(), 10),
	}
	for index, table := range tables {
		reference := string(rune('a' + index))
		if index > 0 {
			query.MetricMerge += " + "
		}
		query.MetricMerge += reference
		query.QueryList = append(query.QueryList, &structured.Query{
			DataSource: structured.BkLog, TableID: structured.TableID(table), FieldName: "value", ReferenceName: reference,
			TimeAggregation:     structured.TimeAggregation{Function: "sum_over_time", Window: "60s"},
			AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Dimensions: []string{"host"}}},
		})
	}
	body, err := json.Marshal(query)
	require.NoError(t, err)
	return body
}

func postRequestMetadataQuery(engine http.Handler, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/query/ts", bytes.NewReader(body))
	request.Header.Set(metadata.SpaceUIDHeader, requestMetadataSpace)
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	return recorder
}

// 引用 a 的一路立刻失败，记下部分失败；引用 b 过了元数据缓存的时长才答复。响应仍要说明缺了数据。
func TestAPartialResultIsSaidHoweverLongTheRestTakes(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	gin.SetMode(gin.TestMode)
	ctx := metadata.InitHashID(context.Background())
	const kept = 200 * time.Millisecond
	waits := map[string]func(){"within": answerAtOnce, "past": func() { time.Sleep(2 * kept) }}
	for name, wait := range waits {
		registerQueryRawCharacterizationRoutes(t, ctx, "kept_a_"+name, answeringTable("whole_"+name, answerAtOnce, false), answeringTable("failed_"+name, answerAtOnce, true))
		registerQueryRawCharacterizationRoutes(t, ctx, "kept_b_"+name, answeringTable("slow_"+name, wait, false))
	}
	viper.Set(metadata.DefaultExpirationPath, kept)
	metadata.InitMetadata()
	t.Cleanup(func() {
		viper.Set(metadata.DefaultExpirationPath, nil)
		metadata.InitMetadata()
	})

	engine, public, _ := newEngine()
	public.POST("/query/ts", HandlerQueryTs)
	for name := range waits {
		t.Run(name, func(t *testing.T) {
			recorder := postRequestMetadataQuery(engine, requestMetadataQuery(t, "kept_a_"+name, "kept_b_"+name))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var answer struct {
				IsPartial bool             `json:"is_partial"`
				Status    *metadata.Status `json:"status"`
				Series    []any            `json:"series"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &answer))
			require.NotEmpty(t, answer.Series, recorder.Body.String())
			require.True(t, answer.IsPartial, recorder.Body.String())
			require.Equal(t, metadata.QueryTsPartial, answer.Status.Code)
		})
	}
}
