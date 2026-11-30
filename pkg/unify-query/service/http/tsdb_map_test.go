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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/proxy"
)

func TestRequestTsDBMapOnlyForFieldMap(t *testing.T) {
	mock.Init()
	gin.SetMode(gin.TestMode)
	engine, public, _ := newEngine()
	public.POST("/query/ts", HandlerQueryTs)
	public.POST("/query/ts/info/field_keys", HandlerFieldKeys)
	public.POST("/query/ts/info/field_map", HandlerFieldMap)
	public.POST("/test/tsdb-map/proxy", proxy.HandleProxy)
	for path, handler := range map[string]gin.HandlerFunc{
		"/test/tsdb-map/field_keys": HandlerFieldKeys,
		"/test/tsdb-map/field_map":  HandlerFieldMap,
	} {
		// handler 表是全局追加的，-count=N 重跑时不能重复登记
		if _, ok := metadata.GetHandler(path); !ok {
			metadata.AddHandler(path, handler)
		}
	}
	prebuildRequestOutcomes(engine)

	es := `{"a":[{"source_type":"bklog","storage_type":"elasticsearch","storage_id":"3","db":"demo_*"}]}`
	doris := `{"a":[{"storage_type":"doris","storage_id":"3","physical_tables":{"main":"logs.events"}}]}`
	dorisRecord := `{"a":[{"storage_type":"elasticsearch","storage_id":"3","db":"demo_*","storage_cluster_records":[{"storage_id":"3","physical_tables":{"main":"logs.events"}}]}]}`
	info := `"data_source":"bklog","table_id":"demo.log","start_time":"1700000000","end_time":"1700000300"`

	for name, c := range map[string]struct {
		path, body, err string
	}{
		"query_ts rejects empty tsdb_map": {
			path: "/query/ts",
			body: `{"tsdb_map":{},"query_list":[{"reference_name":"a","table_id":"demo.log","field_name":"x"}],"metric_merge":"a","start_time":"1700000000","end_time":"1700000300"}`,
			err:  "tsdb_map 已不再支持: /query/ts",
		},
		"field_keys rejects tsdb_map": {
			path: "/query/ts/info/field_keys",
			body: `{"tsdb_map":` + es + `,` + info + `}`,
			err:  "tsdb_map 已不再支持: /query/ts/info/field_keys",
		},
		"field_map rejects physical_tables": {
			path: "/query/ts/info/field_map",
			body: `{"tsdb_map":` + doris + `,` + info + `}`,
			err:  "tsdb_map 不支持 physical_tables",
		},
		"field_map rejects physical_tables in storage_cluster_records": {
			path: "/query/ts/info/field_map",
			body: `{"tsdb_map":` + dorisRecord + `,` + info + `}`,
			err:  "tsdb_map 不支持 physical_tables",
		},
		"field_map keeps the log platform payload": {
			path: "/query/ts/info/field_map",
			body: `{"tsdb_map":` + es + `,` + info + `}`,
		},
		"proxy rejects by the proxied path": {
			path: "/test/tsdb-map/proxy",
			body: `{"path":"/test/tsdb-map/field_keys","data":{"tsdb_map":` + es + `,` + info + `}}`,
			err:  "tsdb_map 已不再支持: /test/tsdb-map/field_keys",
		},
		"proxy keeps field_map": {
			path: "/test/tsdb-map/proxy",
			body: `{"path":"/test/tsdb-map/field_map","data":{"tsdb_map":` + es + `,` + info + `}}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)

			if c.err == "" {
				assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				return
			}
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), c.err)
		})
	}
}
