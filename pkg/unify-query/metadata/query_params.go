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
	"strconv"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
)

type strictQueryFailuresKey struct{}

// WithStrictQueryFailures includes physical instance setup failures in query
// errors and partial results. Ordinary queries retain their existing behavior.
func WithStrictQueryFailures(ctx context.Context) context.Context {
	return context.WithValue(ctx, strictQueryFailuresKey{}, true)
}

func IsStrictQueryFailures(ctx context.Context) bool {
	strict, _ := ctx.Value(strictQueryFailuresKey{}).(bool)
	return strict
}

type exactTimeGridKey struct{}

// WithExactTimeGrid 要求查询严格保留评估网格，禁止查询层或后端缓存重新对齐。
func WithExactTimeGrid(ctx context.Context) context.Context {
	return context.WithValue(ctx, exactTimeGridKey{}, true)
}

// IsExactTimeGrid 表示调用方按精确时间戳消费结果，不能接受采样点偏移。
func IsExactTimeGrid(ctx context.Context) bool {
	exact, _ := ctx.Value(exactTimeGridKey{}).(bool)
	return exact
}

type leftOpenTimeWindowKey struct{}

// WithLeftOpenTimeWindow preserves (start, end] bucket semantics in the local engine.
func WithLeftOpenTimeWindow(ctx context.Context) context.Context {
	return context.WithValue(ctx, leftOpenTimeWindowKey{}, true)
}

func IsLeftOpenTimeWindow(ctx context.Context) bool {
	leftOpen, _ := ctx.Value(leftOpenTimeWindowKey{}).(bool)
	return leftOpen
}

type namedOutputScopeContextKey struct{}

// WithNamedOutputScope isolates mutable query metadata while retaining request metadata.
func WithNamedOutputScope(ctx context.Context, index int) context.Context {
	scoped := WithTruncatedDimensions(context.WithValue(ctx, namedOutputScopeContextKey{}, strconv.Itoa(index)))
	params := *GetQueryParams(ctx)
	params.ctx = scoped
	params.StorageType = set.New[string]()
	params.set()
	return scoped
}

// QueryParams 查询信息
type QueryParams struct {
	ctx context.Context

	AlignStart    time.Time
	Start         time.Time
	End           time.Time
	Step          time.Duration
	TimeUnit      string
	Timezone      string
	LookBackDelta time.Duration

	StorageType *set.Set[string]

	IsReference bool
	IsSkipK8s   bool

	// KeepSystemLabels keeps the system label in result series: set when the expression itself uses it or was left as
	// written with the switch off (query/systemlabel.Rewrite), otherwise the result paths strip it.
	KeepSystemLabels bool
	// SystemLabelRelabels tells the result paths the expression rewrote labels (query/systemlabel Result.Relabels),
	// so salted series colliding once the system label is stripped are reported apart from an ingestion defect.
	SystemLabelRelabels bool
	// SystemLabelActive is the request's one decision on the system label (query/systemlabel Active): the switch is on
	// and a table it reads may hold the label in its read window. Every result path strips the label only when it is
	// set; a request that never decided (one reading no VM table) leaves it unset and runs as before the label existed.
	SystemLabelActive bool
}

func (q *QueryParams) SetSystemLabelActive(active bool) *QueryParams {
	q.SystemLabelActive = active
	return q
}

func (q *QueryParams) SetKeepSystemLabels(keep bool) *QueryParams {
	q.KeepSystemLabels = keep
	return q
}

func (q *QueryParams) SetSystemLabelRelabels(relabels bool) *QueryParams {
	q.SystemLabelRelabels = relabels
	return q
}

func (q *QueryParams) SetIsSkipK8s(isSkipK8s bool) *QueryParams {
	q.IsSkipK8s = isSkipK8s
	return q
}

func (q *QueryParams) SetIsReference(isReference bool) *QueryParams {
	q.IsReference = isReference
	return q
}

func (q *QueryParams) IsDirectQuery() bool {
	return q.StorageType.Existed(VictoriaMetricsStorageType)
}

func (q *QueryParams) SetStorageType(ds string) *QueryParams {
	q.StorageType.Add(ds)
	return q
}

func (q *QueryParams) SetTime(alignStart, start, end time.Time, step time.Duration, unit, timezone string) *QueryParams {
	q.AlignStart = alignStart
	q.Start = start
	q.End = end
	q.Step = step
	q.TimeUnit = unit
	q.Timezone = timezone
	return q
}

func (q *QueryParams) SetLookBackDelta(lookBackDelta time.Duration) *QueryParams {
	q.LookBackDelta = lookBackDelta
	return q
}

func (q *QueryParams) set() *QueryParams {
	if md != nil {
		md.set(q.ctx, QueryParamsKey, q)
	}
	return q
}

// GetQueryParams 读取
func GetQueryParams(ctx context.Context) *QueryParams {
	if md != nil {
		r, ok := md.get(ctx, QueryParamsKey)
		if ok {
			if qp, ok := r.(*QueryParams); ok {
				return qp
			}
		}
	}

	return (&QueryParams{
		ctx:         ctx,
		StorageType: set.New[string](),
	}).set()
}
