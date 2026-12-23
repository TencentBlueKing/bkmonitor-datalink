// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"slices"
	"strconv"
	"sync/atomic"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
)

type statusScopeContextKey struct{}

var selectorStatusScopeSequence atomic.Uint64

func statusKey(ctx context.Context) string {
	if scope, ok := ctx.Value(statusScopeContextKey{}).(string); ok {
		return StatusKey + ":" + scope
	}
	return StatusKey
}

func withStatusScope(ctx context.Context, scope string) context.Context {
	base := GetStatus(ctx)
	scoped := context.WithValue(ctx, statusScopeContextKey{}, scope)
	if base != nil {
		copyOfBase := *base
		md.set(scoped, statusKey(scoped), &copyOfBase)
	}
	return scoped
}

// WithStatusScope creates an output-local status namespace while preserving
// the routing status that was recorded before output execution.
func WithStatusScope(ctx context.Context, outputIndex int) context.Context {
	return withStatusScope(ctx, "output:"+strconv.Itoa(outputIndex))
}

// WithSelectorStatusScope creates an internal selector-local status namespace.
// The scope inherits the output status at creation but writes cannot race with
// another selector populating under the same output context.
func WithSelectorStatusScope(ctx context.Context) context.Context {
	sequence := selectorStatusScopeSequence.Add(1)
	return withStatusScope(ctx, "selector:"+strconv.FormatUint(sequence, 10))
}

// Status
type Status struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SetStatus
func SetStatus(ctx context.Context, code, message string) {
	if code != "" {
		status := &Status{
			Code:    code,
			Message: message,
		}
		md.set(ctx, statusKey(ctx), status)
		if code == QueryTsPartial || code == QueryRawPartial {
			recordRequestPartial(ctx)
		}
	}
}

func storageCoverageKey(ctx context.Context) string {
	return statusKey(ctx) + ":storage-coverage"
}

// AddStorageCoverageReason 记录一次成功读取的响应缺了请求的存储。它与 Status 分开存放：
// 查询的 partial 与 Status 只认存储后端自己的结论，缺失存储依据的是元数据里的存储归属，
// 只有需要完整拓扑的调用方（TimeGraph）读取它。
func AddStorageCoverageReason(ctx context.Context, reason string) {
	if md == nil || reason == "" {
		return
	}
	reasons := GetStorageCoverageReasons(ctx)
	if slices.Contains(reasons, reason) {
		return
	}
	md.set(ctx, storageCoverageKey(ctx), append(slices.Clone(reasons), reason))
}

// GetStorageCoverageReasons 返回当前状态作用域内记录的缺失存储原因。
func GetStorageCoverageReasons(ctx context.Context) []string {
	if md == nil {
		return nil
	}
	if r, ok := md.get(ctx, storageCoverageKey(ctx)); ok {
		if v, ok := r.([]string); ok {
			return v
		}
	}
	return nil
}

func truncatedDimensionsKey(ctx context.Context) string {
	return statusKey(ctx) + ":truncated-dimensions"
}

// AddTruncatedDimensions 记录分组超出单次查询上限、没有全部返回的维度，子查询可以并发调用。它与 Status 分开存放：
// 已发布的调用方把 Status 和 is_partial 当成查询失败处理，而截断时查询本身是成功的。
func AddTruncatedDimensions(ctx context.Context, dimensions ...string) {
	if md == nil || len(dimensions) == 0 {
		return
	}
	if recorded, ok := md.getOrSet(ctx, truncatedDimensionsKey(ctx), set.New[string]()).(*set.Set[string]); ok {
		recorded.Add(dimensions...)
	}
}

// GetTruncatedDimensions 按名字排序返回当前状态作用域内记录的维度，没有截断时返回 nil。
func GetTruncatedDimensions(ctx context.Context) []string {
	if md == nil {
		return nil
	}
	if r, ok := md.get(ctx, truncatedDimensionsKey(ctx)); ok {
		if recorded, ok := r.(*set.Set[string]); ok {
			dimensions := recorded.ToArray()
			slices.Sort(dimensions)
			return dimensions
		}
	}
	return nil
}

// GetStatus
func GetStatus(ctx context.Context) *Status {
	if md == nil {
		return nil
	}
	r, ok := md.get(ctx, statusKey(ctx))
	if ok {
		if v, ok := r.(*Status); ok {
			return v
		}
	}
	return nil
}
