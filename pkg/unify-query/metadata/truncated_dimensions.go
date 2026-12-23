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
	"sort"
	"sync"
	"time"
)

// TruncatedDimension 是一个分组超出单次查询上限的维度：排在上限之后的分组没有返回。
type TruncatedDimension struct {
	// Dimension 是请求里写的维度名。
	Dimension string `json:"dimension" example:"host"`
	// OmittedDocCount 是没有返回的分组里的文档数，不是分组数；同一维度有多个父分组、多路查询时累加。
	OmittedDocCount int64 `json:"omitted_doc_count" example:"1024"`
}

// TruncatedRead 是一次读取里被截断的维度，写入后不再修改。
type TruncatedRead struct {
	omitted map[string]int64
}

// truncatedReadsMu 保护同一作用域内的先读后写：子查询并发执行，会同时往里加。
var truncatedReadsMu sync.Mutex

// truncatedReadsLifetime 是记录保留的时长，要长过一次查询。缓存缺省只留 1 分钟，而查询的时限（promql.timeout）
// 可以配成几分钟：一路先返回并记下截断，另一路过了 1 分钟才返回，记录就过期了，响应会当成没有截断。
const truncatedReadsLifetime = 10 * time.Minute

func truncatedReadsKey(ctx context.Context) string {
	return statusKey(ctx) + ":truncated-reads"
}

// AddTruncatedDimensions 记录一次成功读取里被截断的维度和没有返回的文档数。它与 Status 分开存放：
// 已发布的调用方把 Status 和 is_partial 当成查询失败处理，而截断不是失败，已返回的分组仍然可用。
func AddTruncatedDimensions(ctx context.Context, omitted map[string]int64) {
	if len(omitted) == 0 {
		return
	}
	AddTruncatedReads(ctx, []*TruncatedRead{{omitted: omitted}})
}

// AddTruncatedReads 把其他作用域记录的读取并入当前作用域，同一次读取只计一次。
func AddTruncatedReads(ctx context.Context, reads []*TruncatedRead) {
	if md == nil || len(reads) == 0 {
		return
	}
	truncatedReadsMu.Lock()
	defer truncatedReadsMu.Unlock()
	merged := slices.Clone(GetTruncatedReads(ctx))
	for _, read := range reads {
		if !slices.Contains(merged, read) {
			merged = append(merged, read)
		}
	}
	md.setFor(ctx, truncatedReadsKey(ctx), merged, truncatedReadsLifetime)
}

// GetTruncatedReads 返回当前状态作用域内被截断的各次读取。
func GetTruncatedReads(ctx context.Context) []*TruncatedRead {
	if md == nil {
		return nil
	}
	if r, ok := md.get(ctx, truncatedReadsKey(ctx)); ok {
		if v, ok := r.([]*TruncatedRead); ok {
			return v
		}
	}
	return nil
}

// GetTruncatedDimensions 按维度汇总当前状态作用域内的截断，没有截断时返回 nil。
func GetTruncatedDimensions(ctx context.Context) []TruncatedDimension {
	var omitted map[string]int64
	for _, read := range GetTruncatedReads(ctx) {
		for dimension, count := range read.omitted {
			if omitted == nil {
				omitted = make(map[string]int64)
			}
			omitted[dimension] += count
		}
	}
	var dimensions []TruncatedDimension
	for dimension, count := range omitted {
		dimensions = append(dimensions, TruncatedDimension{Dimension: dimension, OmittedDocCount: count})
	}
	sort.Slice(dimensions, func(i, j int) bool { return dimensions[i].Dimension < dimensions[j].Dimension })
	return dimensions
}
