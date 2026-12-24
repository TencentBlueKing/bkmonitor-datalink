// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package prometheus

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ants "github.com/panjf2000/ants/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

const (
	ReferenceName = "a"
)

type QueryRangeStorage struct {
	QueryMaxRouting int
	Timeout         time.Duration
	SelectorCache   *SelectorCache
}

func (s *QueryRangeStorage) Querier(ctx context.Context, min, max int64) (storage.Querier, error) {
	querier := NewQuerier(ctx, time.Unix(min, 0), time.Unix(max, 0), s.QueryMaxRouting, s.Timeout)
	querier.selectorCache = s.SelectorCache
	return querier, nil
}

func NewQuerier(ctx context.Context, min, max time.Time, maxRouting int, timeout time.Duration) *Querier {
	return &Querier{
		ctx:        ctx,
		min:        min,
		max:        max,
		maxRouting: maxRouting,
		timeout:    timeout,
	}
}

type Querier struct {
	ctx           context.Context
	min           time.Time
	max           time.Time
	maxRouting    int
	timeout       time.Duration
	selectorCache *SelectorCache
}

// checkCtxDone
func (q *Querier) checkCtxDone() bool {
	select {
	case <-q.ctx.Done():
		return true
	default:
		return false
	}
}

func (q *Querier) getQueryList(matchers []*labels.Matcher) (string, QueryList) {
	reference, queries, _ := q.getQueryListWithFailures(matchers)
	return reference, queries
}

func (q *Querier) getQueryListWithFailures(matchers []*labels.Matcher) (string, QueryList, QueryList) {
	var (
		ctx           = q.ctx
		referenceName string
		queryList     QueryList
		err           error
	)

	ctx, span := trace.NewSpan(ctx, "querier-get-query-list")
	defer span.End(&err)

	queryReference := metadata.GetQueryReference(ctx)
	for _, m := range matchers {
		if m.Name == labels.MetricName {
			referenceName = m.Value
			break
		}
	}

	queryList = make(QueryList, 0)
	var failedQueries QueryList
	queryReference.Range(referenceName, func(qry *metadata.Query) {
		instance := GetTsDbInstance(ctx, qry)
		query := &Query{
			instance: instance, qry: qry,
			start: qry.RouteStart, end: qry.RouteEnd,
			endInclusive: qry.RouteEndInclusive,
			queryStart:   qry.RouteQueryStart, queryEnd: qry.RouteQueryEnd,
		}
		if instance == nil {
			metadata.NewMessage(
				metadata.MsgQueryTs,
				"查询实例为空",
			).Warn(ctx)
			if metadata.GetQueryParams(ctx).IsReference || qry.Aggregates.TargetMethod() != "" || metadata.IsStrictQueryFailures(ctx) {
				failedQueries = append(failedQueries, query)
			}
			return
		}
		queryList = append(queryList, query)
	})

	return referenceName, queryList, failedQueries
}

// selectFn 获取原始数据
func (q *Querier) selectFn(hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	var (
		ctx context.Context

		referenceName string

		set storage.SeriesSet

		successedPaths atomic.Uint32

		setCh    = make(chan storage.SeriesSet, 1)
		recvDone = make(chan struct{})

		errorMessage strings.Builder
		routeErrors  []error
		lock         sync.Mutex

		wg  sync.WaitGroup
		err error
	)

	ctx, span := trace.NewSpan(q.ctx, "prometheus-querier-select-fn")
	defer span.End(&err)

	qp := metadata.GetQueryParams(ctx)

	span.Set("max-routing", q.maxRouting)

	referenceName, queryList, failedQueries := q.getQueryListWithFailures(matchers)
	span.Set("reference_name", referenceName)
	if qp.IsReference {
		// 缺实例的有效路由也参与分段判断，不能把多目标去重降为单库成功。
		routes := append(queryList, failedQueries...)
		if routes.hasRoutedRangeAggregate() {
			span.Set("range_aggregation", true)
			return q.selectRangeAggregate(ctx, routes)
		}
	}
	mergeFunc := queryList.mergeFuncName(hints)
	bucketDuration := queryList.mergeBucketDuration(mergeFunc, qp.Step)
	span.Set("merge_func", mergeFunc)
	span.Set("merge_bucket_duration", bucketDuration)

	go func() {
		defer func() {
			recvDone <- struct{}{}
		}()
		var sets []storage.SeriesSet
		for s := range setCh {
			if s != nil {
				sets = append(sets, s)
			}
		}

		set = storage.NewMergeSeriesSet(sets, function.NewMergeSeriesSetWithFuncAndSortByStep(mergeFunc, bucketDuration))
	}()

	p, _ := ants.NewPool(q.maxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	// 统一收敛子路由错误，最终用于 partial status 或全失败报错。
	recordQueryError := func(queryErr error) {
		if queryErr == nil {
			return
		}
		lock.Lock()
		errorMessage.WriteString(fmt.Sprintf("query error: %s ", queryErr.Error()))
		routeErrors = append(routeErrors, queryErr)
		lock.Unlock()
	}

	var startTime, endTime time.Time
	if qp.IsReference || hints == nil {
		startTime, endTime = qp.Start, qp.End
	} else {
		// SelectHints are milliseconds; retain the request's sub-millisecond tail.
		startTime = function.MsIntMergeNs(hints.Start, qp.Start)
		endTime = function.MsIntMergeNs(hints.End, qp.End)
	}
	for _, failed := range failedQueries {
		if _, relevant := failed.calcSelectStrategyWithMergeContext(startTime, endTime, mergeFunc); relevant {
			recordQueryError(fmt.Errorf("query instance unavailable for storage type %q, storage ID %q", failed.qry.StorageType, failed.qry.StorageID))
		}
	}

	for i, query := range queryList {
		wg.Add(1)
		err = p.Submit(func() {
			defer func() {
				wg.Done()
			}()

			span.Set(fmt.Sprintf("query_%d_instance_type", i), query.instance.InstanceType())
			span.Set(fmt.Sprintf("query_%d_qry_source", i), query.qry.SourceType)
			span.Set(fmt.Sprintf("query_%d_qry_db", i), query.qry.DB)
			span.Set(fmt.Sprintf("query_%d_qry_vmrt", i), query.qry.VmRt)

			strategy, ok := query.calcSelectStrategyWithMergeContext(startTime, endTime, mergeFunc)
			if !ok {
				return
			}

			// 逐路查询：失败只记录，不立即中断其他路由；成功路由进入 merge 阶段。
			currentSet := query.instance.QuerySeriesSet(ctx, query.qry, strategy.queryStart, strategy.queryEnd)
			if currentSet == nil {
				recordQueryError(fmt.Errorf("query series set is nil"))
				return
			}
			if setErr := currentSet.Err(); setErr != nil {
				recordQueryError(setErr)
				return
			}

			successedPaths.Add(1)
			switch strategy.wrapKind {
			case seriesSetWrapValidRouteRange:
				metric.RouteSeriesWrapInc(ctx, metric.RouteSeriesWrapValid, mergeFunc)
				timeRangeSet := function.NewTimeRangeSeriesSet(currentSet, strategy.weightStart, strategy.weightEnd)
				opts := make([]function.RouteRangeFilterOption, 0, 2)
				if queryList.allowRouteStartBoundaryBucket(query) {
					// 当前逻辑 source 的 routeStart 前没有相邻时间路由时，保留首个 backward range bucket。
					// 其他独立 RT 不影响该判定；真正的后续 route 仍不能开启这个例外。
					opts = append(opts, function.WithRouteStartBoundaryBucket())
				}
				if query.endInclusive {
					opts = append(opts, function.WithRouteEndInclusive())
				}
				setCh <- function.NewRouteRangeFilterSeriesSet(timeRangeSet, mergeFunc, bucketDuration, opts...)
			case seriesSetWrapZeroRouteRange:
				metric.RouteSeriesWrapInc(ctx, metric.RouteSeriesWrapZero, mergeFunc)
				setCh <- function.NewZeroTimeRangeSeriesSet(currentSet)
			default:
				metric.RouteSeriesWrapInc(ctx, metric.RouteSeriesWrapNone, mergeFunc)
				setCh <- currentSet
			}
		})
		if err != nil {
			recordQueryError(err)
			wg.Done()
		}
	}
	wg.Wait()

	close(setCh)
	<-recvDone

	if metadata.IsStrictQueryFailures(ctx) && ctx.Err() != nil {
		return storage.ErrSeriesSet(ctx.Err())
	}

	// 多路并发后的兜底语义：
	// 1) 至少一路成功：返回成功数据，并通过 status 标记部分失败；
	// 2) 全部失败：保持历史行为，整体返回错误。
	if errorMessage.Len() > 0 {
		partialDetail := strings.TrimSpace(errorMessage.String())
		if successedPaths.Load() > 0 {
			span.Set("partial_errors", partialDetail)
			const warnPrefix = "查询时序数据部分失败: "
			fullMsg := warnPrefix + partialDetail
			if existing := metadata.GetStatus(ctx); existing != nil && existing.Message != "" {
				fullMsg = existing.Message + "; " + fullMsg
			}
			metadata.SetStatus(ctx, metadata.QueryTsPartial, fullMsg)
		} else {
			return storage.ErrSeriesSet(metadata.NewMessage(
				metadata.MsgQueryTs,
				"查询异常",
			).Error(ctx, metadata.ErrorWithCauses(partialDetail, routeErrors...)))
		}
	}

	return set
}

func (q *Querier) Select(_ bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	promise := make(chan storage.SeriesSet, 1)
	go func() {
		defer close(promise)
		if ok := q.checkCtxDone(); ok {
			promise <- storage.ErrSeriesSet(ErrContextDone)
			return
		}

		if q.selectorCache == nil {
			promise <- q.selectFn(hints, matchers...)
			return
		}
		key := q.selectorKey(hints, matchers...)
		promise <- q.selectorCache.GetOrLoad(q.ctx, key, func(selectorCtx context.Context) storage.SeriesSet {
			selectorQuerier := *q
			selectorQuerier.ctx = selectorCtx
			return selectorQuerier.selectFn(hints, matchers...)
		})
	}()

	return &lazySeriesSet{
		create: func() (s storage.SeriesSet, ok bool) {
			set, ok := <-promise
			if set.Err() != nil {
				err := metadata.NewMessage(
					metadata.MsgQueryTs,
					"查询异常",
				).Error(q.ctx, set.Err())
				return storage.ErrSeriesSet(err), false
			}
			if !ok {
				return storage.ErrSeriesSet(ErrChannelReceived), false
			}
			return set, set.Next()
		},
		set: nil,
	}
}

func (q *Querier) selectorKey(hints *storage.SelectHints, matchers ...*labels.Matcher) string {
	matcherValues := make([]string, 0, len(matchers))
	referenceName := ""
	for _, matcher := range matchers {
		matcherValues = append(matcherValues, matcher.String())
		if matcher.Name == labels.MetricName {
			referenceName = matcher.Value
		}
	}
	sort.Strings(matcherValues)

	grouping := make([]string, 0)
	if hints != nil {
		grouping = append(grouping, hints.Grouping...)
		sort.Strings(grouping)
	}
	routeQueries := metadata.GetQueryReference(q.ctx)[referenceName]
	routeDigest := make([]string, 0)
	for _, queryMetric := range routeQueries {
		if queryMetric == nil {
			continue
		}
		for _, routeQuery := range queryMetric.QueryList {
			if routeQuery == nil {
				continue
			}
			encoded, _ := json.Marshal(routeQuery)
			routeDigest = append(routeDigest, routeQuery.StorageUUID()+"|"+string(encoded))
		}
	}
	sort.Strings(routeDigest)
	params := metadata.GetQueryParams(q.ctx)
	payload := struct {
		ReferenceName  string
		Matchers       []string
		Hints          *storage.SelectHints
		Grouping       []string
		Min            int64
		Max            int64
		Start          int64
		End            int64
		Step           int64
		Routes         []string
		StrictFailures bool
	}{
		ReferenceName:  referenceName,
		Matchers:       matcherValues,
		Hints:          hints,
		Grouping:       grouping,
		Min:            q.min.UnixNano(),
		Max:            q.max.UnixNano(),
		Start:          params.Start.UnixNano(),
		End:            params.End.UnixNano(),
		Step:           params.Step.Nanoseconds(),
		Routes:         routeDigest,
		StrictFailures: metadata.IsStrictQueryFailures(q.ctx),
	}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// LabelValues 返回可能的标签(维度)值。
// 在查询器的生命周期以外使用这些字符串是不安全的
func (q *Querier) LabelValues(name string, matchers ...*labels.Matcher) ([]string, storage.Warnings, error) {
	var (
		ctx context.Context
		err error

		labelMap = make(map[string]struct{}, 0)
	)

	ctx, span := trace.NewSpan(q.ctx, "prometheus-querier-label-values")
	defer span.End(&err)

	_, queryList := q.getQueryList(matchers)
	for _, query := range queryList {
		lbl, err := query.instance.QueryLabelValues(ctx, query.qry, name, q.min, q.max)
		if err != nil {
			_ = metadata.NewMessage(
				metadata.MsgQueryTs,
				"查询异常",
			).Error(q.ctx, err)
			continue
		}
		for _, l := range lbl {
			labelMap[l] = struct{}{}
		}
	}

	lbn := make([]string, 0, len(labelMap))
	for k := range labelMap {
		lbn = append(lbn, k)
	}

	sort.Strings(lbn)
	return lbn, nil, nil
}

// LabelNames 以块中的排序顺序返回所有的唯一的标签
func (q *Querier) LabelNames(matchers ...*labels.Matcher) ([]string, storage.Warnings, error) {
	var (
		ctx context.Context
		err error

		labelMap = make(map[string]struct{}, 0)
	)

	ctx, span := trace.NewSpan(q.ctx, "prometheus-querier-label-names")
	defer span.End(&err)

	_, queryList := q.getQueryList(matchers)
	for _, query := range queryList {
		lbl, err := query.instance.QueryLabelNames(ctx, query.qry, q.min, q.max)
		if err != nil {
			return nil, nil, err
		}
		for _, lb := range lbl {
			labelMap[lb] = struct{}{}
		}
	}

	lbn := make([]string, 0, len(labelMap))
	for k := range labelMap {
		lbn = append(lbn, k)
	}

	sort.Strings(lbn)
	return lbn, nil, nil
}

// Close 释放查询器的所有资源
func (q *Querier) Close() error {
	return nil
}
