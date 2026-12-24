// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import "context"

// QueryIdentity 描述一次查询请求查的是什么，供失败时定位：同一条查询换了时间范围，Fingerprint 不变。
// 只由 HTTP 查询入口在解析请求后写入；字段都已截断到有限长度，可以原样写进 span 和日志。
type QueryIdentity struct {
	// Fingerprint 是去掉起止时间后的规范化请求的 xxhash64，16 位十六进制。
	Fingerprint string
	// Metrics、Tables 是请求里的指标名和结果表，按出现顺序去重，最多保留几个，多出的记作 "+N"。
	Metrics []string
	Tables  []string
	// Start、End 是请求的起止时间（Unix 秒），按查询实际使用的解析规则得到；解析失败时为 0。
	Start int64
	End   int64
	// Step 是请求里的步长原文（已截断），没有填时为空。
	Step string
}

type queryIdentityContextKey struct{}

// WithQueryIdentity 把查询身份挂到 context 上。直接用 context 值而不放进按 TTL 过期的元数据缓存：
// 失败可能发生在查询跑了超过缓存有效期之后，那时仍要读得到身份。
func WithQueryIdentity(ctx context.Context, identity *QueryIdentity) context.Context {
	if identity == nil {
		return ctx
	}
	return context.WithValue(ctx, queryIdentityContextKey{}, identity)
}

// QueryIdentityFrom 返回 context 上的查询身份；请求还没解析成功时为 nil。
func QueryIdentityFrom(ctx context.Context) *QueryIdentity {
	if ctx == nil {
		return nil
	}
	identity, _ := ctx.Value(queryIdentityContextKey{}).(*QueryIdentity)
	return identity
}
