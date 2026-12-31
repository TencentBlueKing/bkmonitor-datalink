// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/endpoint"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/middleware"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/proxy"
)

func TestVMDirectTimeGraphRoutes(t *testing.T) {
	log.InitTestLogger()
	old := viper.GetBool(metadata.VMDirectQueryConfigPath)
	t.Cleanup(func() { viper.Set(metadata.VMDirectQueryConfigPath, old) })
	paths := []*string{&RelationMultiResource, &RelationMultiResourceRange, &RelationV1Beta3MultiResource, &RelationV1Beta3MultiResourceRange, &RelationV1Beta3Topology, &RelationV1Beta3TopologyRange}
	before := make(map[string]int)
	for i, path := range paths {
		original := *path
		t.Cleanup(func() { *path = original })
		*path = []string{"/instant", "/range", "/tg", "/tg-range", "/topology", "/topology-range"}[i]
		existing, _ := metadata.GetHandler(*path)
		before[*path] = len(existing)
	}
	RegisterRelation(endpoint.NewRegisterHandler(context.Background(), gin.New().Group("/")))
	engine := gin.New()
	engine.Use(middleware.QueryFlags())
	engine.POST("/proxy", proxy.HandleProxy)
	for _, path := range paths {
		handlers, ok := metadata.GetHandler(*path)
		require.True(t, ok)
		// 保留实际注册的中间件，在测试路径上观察直连和代理传给业务处理函数的开关。
		chain := append([]gin.HandlerFunc{}, handlers[before[*path]:len(handlers)-1]...)
		chain = append(chain, func(c *gin.Context) {
			flags := metadata.GetQueryFlags(metadata.WithQueryMetadata(c.Request.Context()))
			c.Header("VM-Direct", strconv.FormatBool(flags.VMDirectQuery))
			c.Header("Doris-Direct", strconv.FormatBool(flags.DorisDirectQuery))
			c.Header("Metric-Rollup", strconv.FormatBool(flags.MetricRollupQuery))
		})
		engine.POST(*path, chain...)
		proxyPath := "/flags" + *path
		if _, exists := metadata.GetHandler(proxyPath); !exists {
			metadata.AddHandler(proxyPath, chain...)
		}
		for _, tc := range []struct {
			enabled bool
			request string
			want    string
		}{
			{true, "null", "true"},
			{true, "true", "true"},
			{true, "false", "false"},
			{false, "null", "false"},
			{false, "true", "true"},
			{false, "false", "false"},
		} {
			viper.Set(metadata.VMDirectQueryConfigPath, tc.enabled)
			for _, route := range []string{*path, "/proxy"} {
				request := httptest.NewRequest(http.MethodPost, route, strings.NewReader(`{"path":"`+proxyPath+`","data":{}}`))
				request.Header.Set(metadata.QueryFlagsHeader, `{"vm_direct_query":`+tc.request+`,"metric_rollup_query":true,"doris_direct_query":true}`)
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, tc.want, recorder.Header().Get("VM-Direct"), "%s via %s", *path, route)
				require.Equal(t, "true", recorder.Header().Get("Doris-Direct"))
				require.Equal(t, "true", recorder.Header().Get("Metric-Rollup"))
			}
		}
	}
}
