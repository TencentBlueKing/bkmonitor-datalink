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
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/endpoint"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/middleware"
)

func TestVMDirectTimeGraphRoutes(t *testing.T) {
	old := viper.GetBool(metadata.VMDirectQueryConfigPath)
	viper.Set(metadata.VMDirectQueryConfigPath, true)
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
	for i, path := range paths {
		handlers, ok := metadata.GetHandler(*path)
		require.True(t, ok)
		engine := gin.New()
		engine.Use(middleware.QueryFlags())
		// 与代理共用注册的处理链，仅把末尾的业务处理函数替换为状态观察。
		chain := append([]gin.HandlerFunc{}, handlers[before[*path]:len(handlers)-1]...)
		engine.POST(*path, append(chain, func(c *gin.Context) {
			flags := metadata.GetQueryFlags(metadata.WithQueryMetadata(c.Request.Context()))
			require.Equal(t, i < 2, flags.VMDirectQuery, *path)
			require.True(t, flags.DorisDirectQuery)
			require.True(t, flags.MetricRollupQuery)
			c.Status(http.StatusNoContent)
		})...)
		request := httptest.NewRequest(http.MethodPost, *path, nil)
		request.Header.Set(metadata.QueryFlagsHeader, `{"vm_direct_query":true,"metric_rollup_query":true,"doris_direct_query":true}`)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusNoContent, recorder.Code)
	}
}
