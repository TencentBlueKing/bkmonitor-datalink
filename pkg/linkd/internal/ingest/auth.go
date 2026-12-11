// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

const (
	// HeaderSourceToken 是告警源鉴权专用的自定义 HTTP 头。
	HeaderSourceToken = "X-Source-Token"
	// HeaderEventSourceID 可在通用入口指定目标 event_source_id。
	HeaderEventSourceID = "X-Event-Source-ID"
	// HeaderTenantID 可选携带调用方声明的 bk_tenant_id，须与来源绑定租户一致。
	HeaderTenantID = "X-BK-Tenant-ID"
)

// AuthCredentials 表示从传输层提取的鉴权凭据快照，绝不写入日志或错误文本。
type AuthCredentials struct {
	Token     string
	Malformed bool
	Conflict  bool
}

// ExtractCredentials 从 HTTP 请求头提取 Authorization: Bearer <token> 或 X-Source-Token。
// 当两处同时提供且值不一致，或 Authorization 头部格式非法时，标记失败而不回退。
func ExtractCredentials(headers http.Header) AuthCredentials {
	var bearerToken string
	var hasBearer bool
	if authValues := headers.Values("Authorization"); len(authValues) > 0 {
		if len(authValues) > 1 {
			return AuthCredentials{Malformed: true}
		}
		raw := strings.TrimSpace(authValues[0])
		if raw != "" {
			scheme, token, found := strings.Cut(raw, " ")
			token = strings.TrimSpace(token)
			if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
				return AuthCredentials{Malformed: true}
			}
			bearerToken = token
			hasBearer = true
		}
	}

	var headerToken string
	var hasHeader bool
	if tokenValues := headers.Values(HeaderSourceToken); len(tokenValues) > 0 {
		if len(tokenValues) > 1 {
			return AuthCredentials{Malformed: true}
		}
		raw := strings.TrimSpace(tokenValues[0])
		if raw != "" {
			headerToken = raw
			hasHeader = true
		}
	}

	if hasBearer && hasHeader {
		if subtle.ConstantTimeCompare([]byte(bearerToken), []byte(headerToken)) != 1 {
			return AuthCredentials{Conflict: true}
		}
		return AuthCredentials{Token: bearerToken}
	}
	if hasBearer {
		return AuthCredentials{Token: bearerToken}
	}
	if hasHeader {
		return AuthCredentials{Token: headerToken}
	}
	return AuthCredentials{}
}

// Authenticate 按来源路由配置执行恒定时间 Token 鉴权。
// 返回的 reason_code 仅使用封闭分类字符串，绝不包含任何 Token 原值。
func Authenticate(route SourceRoute, creds AuthCredentials) (string, error) {
	if creds.Malformed {
		return "malformed_auth_header", ErrUnauthorized
	}
	if creds.Conflict {
		return "conflicting_auth_headers", ErrUnauthorized
	}
	if route.AllowAnonymous {
		// 开启无认证开关时允许无参请求直接通过；若来源同时配置了 Token 且请求显式携带了 Token，
		// 仍做恒定时间核对以尽早暴露错误凭据。
		if creds.Token == "" || route.Token == "" {
			return "", nil
		}
		if subtle.ConstantTimeCompare([]byte(creds.Token), []byte(route.Token)) != 1 {
			return "invalid_token", ErrUnauthorized
		}
		return "", nil
	}
	// 未开启 AllowAnonymous 时强制 fail-closed，空配置令牌不得放行任何请求。
	if route.Token == "" {
		return "source_token_not_configured", ErrUnauthorized
	}
	if creds.Token == "" {
		return "missing_token", ErrUnauthorized
	}
	if subtle.ConstantTimeCompare([]byte(creds.Token), []byte(route.Token)) != 1 {
		return "invalid_token", ErrUnauthorized
	}
	return "", nil
}
