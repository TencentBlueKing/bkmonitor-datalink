// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"net/http"
	"time"

	"linkd/internal/ingest"
	"linkd/internal/store"
)

const (
	routeV2EventsSearch             = "POST /api/v2/events/search"
	routeV2AlertsSearch             = "POST /api/v2/alerts/search"
	routeV2PolicyPreview            = "POST /api/v2/policies/preview"
	routeHandleDispositionOperation = "POST /internal/handle/disposition-operation"
	routeHandleCallbacks            = "POST /internal/handle/callbacks"
)

type v2AuthMode int

const (
	v2AuthDefault v2AuthMode = iota
	// v2AuthBypass 跳过控制面外层 JWT / WorkerToken 鉴权，由目标子处理器自行鉴权。
	v2AuthBypass
	// v2AuthManageJWT 强制走控制面管理 JWT 鉴权（即便路径带 /internal/ 前缀也不按 WorkerToken 误拦）。
	v2AuthManageJWT
)

// registerV2Routes 按已注入的可选依赖挂载 Linkd 2.0 全部 HTTP 路由，未注入时保持零侵入。
func (a *API) registerV2Routes(mux *http.ServeMux) {
	if a.PolicyV2Handler != nil {
		a.PolicyV2Handler.RegisterRoutes(mux)
	}
	if a.IngestHandler != nil {
		a.IngestHandler.RegisterRoutes(mux)
	}
	if a.HandleHandler != nil {
		// 仅挂载 HandleHandler 明确暴露的两个内部处置端点，避免与其他 /internal/ 路由产生前缀冲突。
		mux.Handle(routeHandleDispositionOperation, a.HandleHandler)
		mux.Handle(routeHandleCallbacks, a.HandleHandler)
	}
	if v2Store := a.resolveV2Store(); v2Store != nil {
		mux.HandleFunc(routeV2EventsSearch, a.searchEventsV2(v2Store))
		mux.HandleFunc(routeV2AlertsSearch, a.searchAlertsV2(v2Store))
	}
}

// resolveV2Store 优先使用显式注入的 V2Store，其次检查 Repository 与 AlertSearch.reader 是否实现 store.V2Store。
func (a *API) resolveV2Store() store.V2Store {
	if a.V2Store != nil {
		return a.V2Store
	}
	if a.Repository != nil {
		if v2, ok := a.Repository.(store.V2Store); ok {
			return v2
		}
	}
	if a.AlertSearch != nil && a.AlertSearch.reader != nil {
		if v2, ok := a.AlertSearch.reader.(store.V2Store); ok {
			return v2
		}
	}
	return nil
}

// v2RouteAuthMode 划分 Linkd 2.0 路由的鉴权边界：
// - Ingest 端点保留 ingest.Handler 自身的来源 Token / 匿名鉴权，不被管理 JWT 误拦；
// - Handle 外部回调保留 handle.HTTPHandler 自身的签名 / Internal-Token 鉴权，不被 WorkerToken 误拦；
// - Handle 人工处置接口走管理 JWT 鉴权（与 HandleHandler 的 Internal-Token 兼容），不被 WorkerToken 误拦；
// - Policy v2 管理 API 与 Event/Alert v2 检索沿用控制面管理 JWT；
// - GET /internal/v2/policy-catalog 沿用控制面 WorkerToken。
func v2RouteAuthMode(method, route string) v2AuthMode {
	if method == http.MethodPost {
		switch route {
		case ingest.RouteIngestEvents, ingest.RouteSourceEvents, routeHandleCallbacks:
			return v2AuthBypass
		case routeHandleDispositionOperation:
			return v2AuthManageJWT
		}
	}
	return v2AuthDefault
}

// v2RouteBudget 为可能执行跨索引查询或 Kafka 发布的 2.0 端点分配更充裕的请求预算。
func v2RouteBudget(method, route string) time.Duration {
	if method != http.MethodPost {
		return 0
	}
	switch route {
	case ingest.RouteIngestEvents, ingest.RouteSourceEvents, routeV2PolicyPreview, routeV2EventsSearch, routeV2AlertsSearch:
		return 20 * time.Second
	default:
		return 0
	}
}
