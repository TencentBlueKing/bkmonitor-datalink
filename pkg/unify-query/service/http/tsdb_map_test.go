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
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	elastic "github.com/olivere/elastic/v7"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/proxy"
	tsdbService "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

func TestRequestTsDBMapOnlyForFieldMap(t *testing.T) {
	var output scrollCleanupLogBuffer
	log.SetOutput(&output)
	log.InitTestLogger()
	t.Cleanup(func() {
		log.SetOutput(nil)
		log.InitTestLogger()
	})
	metadata.InitMetadata()

	const (
		ts            = "/query/ts"
		scroll        = "/query/ts/raw_with_scroll"
		fields        = "/query/ts/info/field_map"
		timeSeries    = "/query/ts/info/time_series"
		fieldKeys     = "/test/tsdb-map/field_keys"
		proxiedFields = "/test/tsdb-map/field_map"
		proxyPath     = "/test/tsdb-map/proxy"
	)
	engine, public, _ := newEngine()
	public.POST(ts, HandlerQueryTs)
	public.POST(scroll, HandlerQueryRawWithScroll)
	public.POST(fields, HandlerFieldMap)
	public.POST(timeSeries, HandlerTimeSeries)
	public.POST(proxyPath, proxy.HandleProxy)
	// 代理表按路径追加，重复运行测试时复用同一组处理函数。
	for path, handler := range map[string]gin.HandlerFunc{fieldKeys: HandlerFieldKeys, proxiedFields: HandlerFieldMap} {
		if _, ok := metadata.GetHandler(path); !ok {
			metadata.AddHandler(path, handler)
		}
	}
	prebuildRequestOutcomes(engine)

	// 创建下载会话的第一步会解析窗口；收到 tsdb_map 时应在此之前返回字段错误。
	previousWindow := ScrollWindowTimeout
	ScrollWindowTimeout = "invalid-session-window"
	t.Cleanup(func() { ScrollWindowTimeout = previousWindow })

	type requestCase struct {
		name, path, body string
		viaProxy         bool
		wantErr          string
		decision         string
	}
	post := func(t *testing.T, tc requestCase) []byte {
		t.Helper()
		path, body := tc.path, tc.body
		if tc.viaProxy {
			path, body = proxyPath, fmt.Sprintf(`{"path":%q,"data":%s}`, tc.path, body)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(metadata.BkQuerySourceHeader, "bklog")
		req.Header.Set(metadata.SpaceUIDHeader, "bkcc__2")
		rec := httptest.NewRecorder()
		before := len(output.String())
		engine.ServeHTTP(rec, req)
		if tc.wantErr != "" {
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.wantErr)
		} else {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
		logs := output.String()[before:]
		const message = "[query_router] 请求体携带 tsdb_map"
		require.Equal(t, 1, strings.Count(logs, message))
		wantLog := fmt.Sprintf("%s, path: %s, decision: %s, source: bklog, space_uid: bkcc__2", message, tc.path, tc.decision)
		require.Regexp(t, `\twarn\t[^\n]*`+regexp.QuoteMeta(wantLog), logs)
		return rec.Body.Bytes()
	}

	// 不依赖真实 ES，只锁定放行判定；存储不存在时接口返回空字段列表。
	const bklogFieldMap = `{"bk_biz_id":2,"tsdb_map":{"a":[{"source_type":"bklog","storage_type":"elasticsearch","storage_id":"3","db":"*demo*"}]}}`
	for _, tc := range []requestCase{
		{
			name: "查询拒绝显式 null", path: ts, body: `{"tsdb_map":null}`,
			wantErr: "tsdb_map 已不再支持: " + ts, decision: "rejected",
		},
		{
			name: "清除下载进度前拒绝空映射", path: scroll, body: `{"tsdb_map":{},"clear_cache":true}`,
			wantErr: "tsdb_map 已不再支持: " + scroll, decision: "rejected",
		},
		{
			name: "代理的错误和日志使用目标路径", path: fieldKeys, viaProxy: true, body: `{"tsdb_map":{}}`,
			wantErr: "tsdb_map 已不再支持: " + fieldKeys, decision: "rejected",
		},
		{
			name: "当前存储显式声明物理表", path: fields, body: `{"tsdb_map":{"a":[{"physical_tables":null}]}}`,
			wantErr: "tsdb_map 不支持 physical_tables", decision: "rejected",
		},
		{
			name: "历史存储带有物理表", path: fields,
			body:    `{"tsdb_map":{"a":[{"storage_cluster_records":[{"physical_tables":{"main":"logs.events"}}]}]}}`,
			wantErr: "tsdb_map 不支持 physical_tables", decision: "rejected",
		},
		{
			name: "时间序列接口忽略存储映射并记录来源", path: timeSeries,
			body: `{"tsdb_map":{"a":[{"storage_type":"elasticsearch","db":"demo_*"}]}}`, decision: "ignored",
		},
		{
			name: "放行日志平台形态的索引映射", path: fields, body: bklogFieldMap, decision: "allowed",
		},
		{
			name: "网关代理放行日志平台形态的索引映射", path: proxiedFields, viaProxy: true, body: bklogFieldMap, decision: "allowed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			post(t, tc)
		})
	}

	t.Run("日志平台读取索引字段", func(t *testing.T) {
		address := os.Getenv("BKMONITOR_TEST_ES_URL")
		if address == "" {
			t.Skip("设置 BKMONITOR_TEST_ES_URL 后验证真实索引映射")
		}
		// 使用实际 HTTP 连接，独立于同包其他测试配置的默认传输器。
		previousClient := http.DefaultClient
		transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
		http.DefaultClient = &http.Client{Transport: transport, Timeout: 10 * time.Second}
		t.Cleanup(func() {
			http.DefaultClient = previousClient
			transport.CloseIdleConnections()
		})
		username, password := os.Getenv("BKMONITOR_TEST_ES_USERNAME"), os.Getenv("BKMONITOR_TEST_ES_PASSWORD")
		client, err := elastic.NewClient(elastic.SetURL(address), elastic.SetBasicAuth(username, password), elastic.SetSniff(false), elastic.SetHealthcheck(false))
		require.NoError(t, err)
		t.Cleanup(client.Stop)
		index := fmt.Sprintf("uq_tsdb_map_%d", time.Now().UnixNano())
		_, err = client.CreateIndex(index).BodyString(`{"settings":{"number_of_shards":1,"number_of_replicas":0},"mappings":{"properties":{"index_marker":{"type":"keyword"}}}}`).Do(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := client.DeleteIndex(index).Do(context.Background())
			require.NoError(t, err)
		})
		const storageID = "test-tsdb-map-field-map"
		tsdb.SetStorage(storageID, &tsdb.Storage{Type: metadata.ElasticsearchStorageType, Address: address, Username: username, Password: password})
		previousTimeout := tsdbService.EsTimeout
		tsdbService.EsTimeout = 10 * time.Second
		t.Cleanup(func() { tsdbService.EsTimeout = previousTimeout })
		// 新建索引集时尚无 table_id，目标索引只能来自请求中的 tsdb_map。
		body := fmt.Sprintf(`{"tsdb_map":{"a":[{"source_type":"bklog","storage_type":"elasticsearch","storage_id":%q,"db":%q}]}}`, storageID, index+"*")
		for _, tc := range []requestCase{
			{name: "直接请求", path: fields, body: body, decision: "allowed"},
			{name: "网关代理", path: proxiedFields, viaProxy: true, body: body, decision: "allowed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := post(t, tc)
				if tc.viaProxy {
					var envelope struct {
						Result bool
						Data   json.RawMessage
					}
					require.NoError(t, json.Unmarshal(data, &envelope))
					require.True(t, envelope.Result)
					data = envelope.Data
				}
				var response struct{ Data []metadata.FieldOption }
				require.NoError(t, json.Unmarshal(data, &response))
				types := make(map[string]string, len(response.Data))
				for _, field := range response.Data {
					types[field.FieldName] = field.FieldType
				}
				require.Equal(t, "keyword", types["index_marker"], "ES 返回的字段映射: %v", types)
			})
		}
	})
}
