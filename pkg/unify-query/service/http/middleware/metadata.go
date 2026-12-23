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
	"time"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/bkapi"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// Params
type Params struct {
	SlowQueryThreshold time.Duration
}

// MetaData 初始化所有原数据
func MetaData(p *Params) gin.HandlerFunc {
	return func(c *gin.Context) {
		var (
			start     = time.Now()
			source    = c.Request.Header.Get(metadata.BkQuerySourceHeader)
			tenantID  = c.Request.Header.Get(metadata.TenantIDHeader)
			spaceUID  = c.Request.Header.Get(metadata.SpaceUIDHeader)
			skipSpace = c.Request.Header.Get(metadata.SkipSpaceHeader)

			hostName, ip = metadata.GetLocalHost()

			ctx = c.Request.Context()
			err error
		)

		// 请求的用户、查询引用、状态等跟着请求留到结束：进程级缓存会过期，过期后读到的是空值。
		ctx = metadata.WithQueryMetadata(metadata.InitHashID(ctx))
		// Older callers may still send a signature. Discard it before tracing headers.
		c.Request.Header.Del("X-Bk-Query-Signature")
		ctx = bkapi.WithQueryUser(ctx, tenantID, spaceUID, skipSpace, c.Request.Header.Get(metadata.QueryUsernameHeader))
		c.Request = c.Request.WithContext(ctx)

		ctx, span := trace.NewSpan(ctx, "http-api-metadata")

		// 把用户名注入到 metadata 中
		metadata.SetUser(ctx, &metadata.User{
			Key:       source,
			TenantID:  tenantID,
			SpaceUID:  spaceUID,
			SkipSpace: skipSpace,
		})
		user := metadata.GetUser(ctx)
		metric.APIRequestInc(ctx, c.Request.URL.Path, metric.StatusReceived, spaceUID, user.Source)

		if span != nil {
			defer func() {
				span.Set("local-ip", ip)
				span.Set("local-host-name", hostName)

				sub := time.Since(start)
				metric.APIRequestSecond(ctx, sub, c.Request.URL.Path, spaceUID)

				// 记录慢查询
				if p != nil {
					if p.SlowQueryThreshold > 0 && sub.Milliseconds() > p.SlowQueryThreshold.Milliseconds() {
						metadata.NewMessage(
							metadata.MsgQueryTs,
							"慢查询 %+v",
							sub.String(),
						).Warn(ctx)
					}
				}

				span.Set("http-api-query-cost", int(sub.Milliseconds()))

				status := metadata.GetStatus(ctx)
				if status != nil {
					span.Set("http-api-status-code", status.Code)
					span.Set("http-api-status-message", status.Message)
				}

				span.End(&err)
			}()
		}

		c.Next()
	}
}
