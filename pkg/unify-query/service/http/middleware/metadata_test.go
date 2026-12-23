// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// 请求写下的内容在它结束之前都要读得到，不管比缓存时长久多少；里层再套一层也读得到，它写的不改外层。
func TestMetaDataKeepsWhatARequestWroteUntilItEnds(t *testing.T) {
	const kept = 20 * time.Millisecond
	viper.Set(metadata.DefaultExpirationPath, kept)
	metadata.InitMetadata()
	t.Cleanup(func() {
		viper.Set(metadata.DefaultExpirationPath, nil)
		metadata.InitMetadata()
	})
	gin.SetMode(gin.TestMode)

	reference := metadata.QueryReference{"a": {{ReferenceName: "a", MetricName: "usage"}}}
	expand := &metadata.VmExpand{ResultTableList: []string{"vm_rt"}}
	cluster := &metadata.QueryClusterMetric{MetricName: "usage"}
	for name, state := range map[string]struct {
		write func(ctx context.Context)
		read  func(ctx context.Context) any
		want  any
	}{
		"请求头里的用户": {
			read: func(ctx context.Context) any {
				user := metadata.GetUser(ctx)
				return []string{user.Key, user.TenantID, user.SpaceUID, user.SkipSpace}
			},
			want: []string{"username:reader", "tenant-a", "bkcc__2", "skip"},
		},
		"VM 直查的结果表": {
			write: func(ctx context.Context) { metadata.SetExpand(ctx, expand) },
			read:  func(ctx context.Context) any { return metadata.GetExpand(ctx) },
			want:  expand,
		},
		"查询引用": {
			write: func(ctx context.Context) { metadata.SetQueryReference(ctx, reference) },
			read:  func(ctx context.Context) any { return metadata.GetQueryReference(ctx) },
			want:  reference,
		},
		"查询参数": {
			write: func(ctx context.Context) { metadata.GetQueryParams(ctx).SetIsReference(true) },
			read:  func(ctx context.Context) any { return metadata.GetQueryParams(ctx).IsReference },
			want:  true,
		},
		"集群指标查询": {
			write: func(ctx context.Context) { require.NoError(t, metadata.SetQueryClusterMetric(ctx, cluster)) },
			read:  func(ctx context.Context) any { return metadata.GetQueryClusterMetric(ctx) },
			want:  cluster,
		},
		"状态": {
			write: func(ctx context.Context) { metadata.SetStatus(ctx, metadata.QueryTsPartial, "one failed") },
			read:  func(ctx context.Context) any { return metadata.GetStatus(ctx) },
			want:  &metadata.Status{Code: metadata.QueryTsPartial, Message: "one failed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got, nested, after any
			engine := gin.New()
			engine.Use(MetaData(nil))
			engine.GET("/", func(c *gin.Context) {
				ctx := c.Request.Context()
				if state.write != nil {
					state.write(ctx)
				}
				inner := metadata.WithQueryMetadata(ctx)
				time.Sleep(3 * kept)
				got, nested = state.read(ctx), state.read(inner)
				metadata.SetUser(inner, &metadata.User{SpaceUID: "other"})
				metadata.SetExpand(inner, nil)
				metadata.SetQueryReference(inner, nil)
				metadata.SetStatus(inner, "OTHER", "other")
				after = state.read(ctx)
			})
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			for header, value := range map[string]string{
				metadata.BkQuerySourceHeader: "username:reader", metadata.TenantIDHeader: "tenant-a",
				metadata.SpaceUIDHeader: "bkcc__2", metadata.SkipSpaceHeader: "skip",
			} {
				request.Header.Set(header, value)
			}
			engine.ServeHTTP(httptest.NewRecorder(), request)
			require.Equal(t, state.want, got)
			require.Equal(t, state.want, nested, "读自里层")
			require.Equal(t, state.want, after, "里层写过之后")
		})
	}
}
