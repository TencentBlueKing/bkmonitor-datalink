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
	"sync"
)

type truncatedDimensionsKey struct{}

// WithTruncatedDimensions 让派生 context 上的读取把被截断的维度记到同一处：分组超出单次查询上限，排在上限之后的没有返回。
// 与 Status 分开记：已发布的调用方把 Status 和 is_partial 当成查询失败处理，而截断时查询本身是成功的。
func WithTruncatedDimensions(ctx context.Context) context.Context {
	return context.WithValue(ctx, truncatedDimensionsKey{}, &sync.Map{})
}

// AddTruncatedDimensions 记录被截断的维度，子查询可以并发调用；context 上没有开始记录时忽略。
func AddTruncatedDimensions(ctx context.Context, dimensions ...string) {
	if recorded, ok := ctx.Value(truncatedDimensionsKey{}).(*sync.Map); ok {
		for _, dimension := range dimensions {
			recorded.Store(dimension, nil)
		}
	}
}

// GetTruncatedDimensions 按名字排序返回已记录的维度，没有截断时返回 nil。
func GetTruncatedDimensions(ctx context.Context) []string {
	var dimensions []string
	if recorded, ok := ctx.Value(truncatedDimensionsKey{}).(*sync.Map); ok {
		recorded.Range(func(dimension, _ any) bool {
			dimensions = append(dimensions, dimension.(string))
			return true
		})
	}
	slices.Sort(dimensions)
	return dimensions
}
