// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jinzhu/copier"
	ants "github.com/panjf2000/ants/v2"
	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	promPromql "github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/spf13/cast"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/downsample"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/promql_parser"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	uqMetric "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	redisUtil "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/elasticsearch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/prometheus"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/redis"
)

func warnElasticsearchIndexPrefixMissing(ctx context.Context, qry *metadata.Query, msgType string) {
	metadata.NewMessage(
		msgType,
		"%s ES 元数据 db(索引前缀)为空且无有效 dbs，已跳过该结果表",
		qry.TableID,
	).Warn(ctx)
}

func excludeElasticsearchIndexPrefixMissingQueries(ctx context.Context, queryRef metadata.QueryReference, msgType string, onSkip func(*metadata.Query)) metadata.QueryReference {
	return queryRef.Filter(func(qry *metadata.Query) bool {
		if !qry.IsElasticsearchIndexPrefixMissing() {
			return true
		}

		warnElasticsearchIndexPrefixMissing(ctx, qry, msgType)
		if onSkip != nil {
			onSkip(qry)
		}
		return false
	})
}

// filterRawRoutesForExactTotal keeps the existing warn-and-skip of ES routes without an index prefix, except when an
// exact total was requested: then a skipped route would make the attested total cover only part of the data, so the
// request fails instead.
func filterRawRoutesForExactTotal(ctx context.Context, queryRef metadata.QueryReference, queryTs *structured.QueryTs) (metadata.QueryReference, error) {
	if exactTotalRequested(queryTs) {
		missing := false
		queryRef.Range("", func(qry *metadata.Query) {
			if qry.IsElasticsearchIndexPrefixMissing() {
				missing = true
			}
		})
		if missing {
			return nil, fmt.Errorf("ES exact total route is missing an index prefix")
		}
	}
	return excludeElasticsearchIndexPrefixMissingQueries(ctx, queryRef, metadata.MsgQueryRaw, nil), nil
}

func parseLookBackDelta(s string) (time.Duration, error) {
	duration, err := model.ParseDuration(s)
	if err == nil {
		return time.Duration(duration), nil
	}
	return time.ParseDuration(s)
}

func queryLookBackDelta(queryTs *structured.QueryTs, fallback time.Duration) (time.Duration, error) {
	if queryTs.LookBackDelta == "" {
		return fallback, nil
	}
	return parseLookBackDelta(queryTs.LookBackDelta)
}

func queryExemplar(ctx context.Context, query *structured.QueryTs) (any, error) {
	var (
		err error

		tablesCh = make(chan *influxdb.Tables, 1)
		recvDone = make(chan struct{})

		resp        = NewPromData(query.ResultColumns)
		totalTables = influxdb.NewTables()
	)

	ctx, span := trace.NewSpan(ctx, "query-exemplar")
	defer func() {
		resp.TraceID = span.TraceID()
		resp.Status = metadata.GetStatus(ctx)
		span.End(&err)
	}()

	qStr, _ := json.Marshal(query)
	span.Set("query-ts", string(qStr))

	go func() {
		defer func() { recvDone <- struct{}{} }()
		var tableList []*influxdb.Tables
		for tables := range tablesCh {
			tableList = append(tableList, tables)
		}
		if len(tableList) == 0 {
			return
		}

		totalTables = influxdb.MergeTables(tableList, false)
	}()

	tablesChClosed := false
	closeTablesCh := func() {
		if tablesChClosed {
			return
		}
		close(tablesCh)
		<-recvDone
		tablesChClosed = true
	}
	defer closeTablesCh()

	_, err = query.ToQueryReference(ctx)
	if err != nil {
		return nil, err
	}
	// 如果查询 vm 的情况下则直接退出，因为 vm 不支持 Exemplar 数据
	if metadata.GetQueryParams(ctx).IsDirectQuery() {
		return resp, nil
	}

	qp := metadata.GetQueryParams(ctx)
	for _, qList := range query.QueryList {
		tsDBs := query.TsDBMap[qList.ReferenceName]
		queryMetric, err := qList.ToQueryMetric(ctx, query.SpaceUid, tsDBs)
		if err != nil {
			return nil, err
		}
		for _, qry := range queryMetric.QueryList {

			instance := prometheus.GetTsDbInstance(ctx, qry)
			if instance != nil {
				res, err := instance.QueryExemplar(ctx, qList.FieldList, qry, qp.Start, qp.End)
				if err != nil {
					_ = metadata.NewMessage(
						metadata.MsgQueryTs,
						"查询失败",
					).Error(ctx, err)
					continue
				}
				if res.Err != "" {
					return nil, errors.New(res.Err)
				}
				tables := influxdb.NewTables()
				for _, result := range res.Results {
					if result.Err != "" {
						return nil, errors.New(result.Err)
					}

					for _, series := range result.Series {
						tables.Add(influxdb.NewTable(qry.Field, series, nil))
					}
				}

				if tables.Length() > 0 {
					tablesCh <- tables
				}
			}
		}
	}

	closeTablesCh()

	tables := &promql.Tables{
		Tables: make([]*promql.Table, 0, totalTables.Length()),
	}
	for _, table := range totalTables.Tables {
		tables.Add(&promql.Table{
			Name:        table.Name,
			MetricName:  table.MetricName,
			Headers:     table.Headers,
			Types:       table.Types,
			GroupKeys:   table.GroupKeys,
			GroupValues: table.GroupValues,
			Data:        table.Data,
		})
	}

	if err = resp.Fill(tables); err != nil {
		return nil, err
	}
	return resp, err
}

// queryRawWithInstance 执行本页 Raw 查询，统一汇总普通查询与 Batch 的数据、计数和分页状态。
func queryRawWithInstance(ctx context.Context, queryTs *structured.QueryTs) (total int64, list []map[string]any, resultTableOptions metadata.ResultTableOptions, routeInfo []metadata.RouteInfo, err error) {
	ignoreDimensions := []string{metadata.KeyTableUUID}
	list = make([]map[string]any, 0)
	resultTableOptions = make(metadata.ResultTableOptions)

	ctx, span := trace.NewSpan(ctx, "query-raw-with-instance")
	defer span.End(&err)

	if err = validateQueryTsRawOptions(queryTs); err != nil {
		return total, list, resultTableOptions, routeInfo, err
	}

	var partialESResults *atomic.Uint32
	if queryTs.AllowPartialESResults {
		ctx, partialESResults = elasticsearch.WithPartialShardResults(ctx)
	}

	var (
		receiveWg sync.WaitGroup
		dataCh    = make(chan map[string]any)
		errCh     = make(chan error)

		errorMessage   strings.Builder
		routeErrors    []error
		successedPaths atomic.Uint32
		skippedRoutes  atomic.Uint32
		lock           sync.Mutex

		allLabelMap  = make(map[string][]function.LabelMapValue)
		allFieldsMap = make(metadata.FieldsMap)

		queryRef metadata.QueryReference
	)

	plan, err := queryTs.ToRawQueryPlan(ctx)
	if err != nil {
		return total, list, resultTableOptions, routeInfo, err
	}
	stats := newRawQueryTraceStats(plan)
	defer func() {
		stats.record(ctx, span)
		succeeded := int(successedPaths.Load())
		span.Set("raw.succeeded_query_count", succeeded)
		// 未成功完成的逻辑查询包含实例构建、请求准备或执行失败。
		span.Set("raw.failed_query_count", stats.readyQueries-succeeded)
	}()
	span.Set("raw.is_es_batch", queryTs.IsESBatch)
	queryRef, err = filterRawRoutesForExactTotal(ctx, plan.Queries, queryTs)
	if err != nil {
		return total, list, resultTableOptions, routeInfo, err
	}
	// routeInfo 只描述本次解析出的路由范围，不能从返回行或分页状态反推。
	routeInfo = plan.Routes.Filter(func(qry *metadata.Query) bool {
		return !qry.IsElasticsearchIndexPrefixMissing()
	}).CollectRouteInfo()
	queryRef, skipped := prepareRawQueryExecutions(queryRef, queryTs)
	skippedRoutes.Add(uint32(skipped))
	stats.paginationSkippedQueries = skipped
	stats.readyQueries = queryRef.Count()

	receiveWg.Add(1)
	go func() {
		defer receiveWg.Done()
		for e := range errCh {
			errorMessage.WriteString(fmt.Sprintf("query error: %s ", e.Error()))
			routeErrors = append(routeErrors, e)
		}
	}()

	receiveWg.Add(1)

	// 启动合并数据
	go func() {
		defer receiveWg.Done()

		var (
			data      []map[string]any
			fieldType = make(map[string]string)
		)
		for d := range dataCh {
			data = append(data, d)
		}

		for _, rto := range resultTableOptions {
			for k, v := range rto.FieldType {
				fieldType[k] = v
			}
		}

		span.Set("query-list-num", queryRef.Count())
		span.Set("result-data-num", len(data))

		query.SortSliceListWithTime(data, queryTs.OrderBy.Orders(), fieldType)

		span.Set("query-scroll", queryTs.Scroll)
		span.Set("query-result-table", queryTs.ResultTableOptions)

		//  scroll 和 searchAfter 模式不进行裁剪
		if queryTs.Scroll == "" && !queryTs.IsSearchAfter && queryTs.ResultTableOptions.IsCrop() {
			// 判定是否启用 multi from 特性
			span.Set("query-multi-from", queryTs.IsMultiFrom)
			span.Set("data-length", len(data))
			span.Set("query-ts-from", queryTs.From)
			span.Set("query-ts-limit", queryTs.Limit)

			if queryTs.Limit > 0 {
				if queryTs.IsMultiFrom {
					if len(data) > 0 && len(data) > queryTs.Limit {
						data = data[0:queryTs.Limit]
					}
					for _, l := range data {
						tableUUID := l[metadata.KeyTableUUID].(string)

						option := resultTableOptions.GetOption(tableUUID)
						if option == nil || option.From == nil {
							resultTableOptions.SetOption(tableUUID, &metadata.ResultTableOption{From: function.IntPoint(1)})
						} else {
							*option.From++
						}
					}
				} else {
					// 只有合并数据才需要进行裁剪，否则原始数据里面就已经经过裁剪了
					if queryRef.Count() > 1 {
						// 只有长度符合的数据才进行裁剪
						if len(data) > queryTs.From {
							maxLength := queryTs.From + queryTs.Limit
							if len(data) < maxLength {
								maxLength = len(data)
							}

							data = data[queryTs.From:maxLength]
						} else {
							data = make([]map[string]any, 0)
						}
					}
				}
			}
		}

		span.Set("query-label-map", allLabelMap)
		span.Set("query-highlight", queryTs.HighLight)

		var hlF *function.HighLightFactory
		if queryTs.HighLight != nil && queryTs.HighLight.Enable && len(allLabelMap) > 0 {
			hlF = function.NewHighLightFactory(allLabelMap, allFieldsMap, queryTs.HighLight.MaxAnalyzedOffset)
		}

		for _, item := range data {
			if item == nil {
				continue
			}

			for _, ignoreDimension := range ignoreDimensions {
				delete(item, ignoreDimension)
			}

			if hlF != nil {
				if highlightResult := hlF.Process(item); len(highlightResult) > 0 {
					item[function.KeyHighLight] = highlightResult
				}
			}
			list = append(list, item)
		}

		span.Set("result-list-num", len(list))
		span.Set("result-option", resultTableOptions)
	}()

	// 多协程查询数据
	var (
		sendWg sync.WaitGroup
	)

	esBatchSettings := getQueryRawESBatchSettings()
	if queryTs.IsESBatch {
		go func() {
			runRawQueryExecutionProducer(dataCh, errCh, func() {
				executeQueryRawWithESBatch(
					ctx,
					queryTs,
					queryRef,
					esBatchSettings,
					&rawQueryExecutionSink{
						dataCh:             dataCh,
						errCh:              errCh,
						resultTableOptions: resultTableOptions,
						successedPaths:     &successedPaths,
						total:              &total,
						lock:               &lock,
						allLabelMap:        allLabelMap,
						allFieldsMap:       allFieldsMap,
					},
				)
			})
		}()
	} else {
		p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(uqMetric.PanicHandler(ctx, uqMetric.PanicSiteQueryWorker)))
		defer p.Release()

		go func() {
			defer func() {
				sendWg.Wait()
				close(dataCh)
				close(errCh)
			}()

			qb := metadata.GetQueryParams(ctx)
			queryRef.Range("", func(qry *metadata.Query) {
				localQry := *qry

				sendWg.Add(1)

				labelMap := function.LabelMap(ctx, &localQry)
				// 合并 labelMap
				lock.Lock()
				for k, lm := range labelMap {
					if _, ok := allLabelMap[k]; !ok {
						allLabelMap[k] = make([]function.LabelMapValue, 0)
					}

					allLabelMap[k] = append(allLabelMap[k], lm...)
				}
				lock.Unlock()

				_ = p.Submit(func() {
					defer func() {
						sendWg.Done()
					}()

					instance := prometheus.GetTsDbInstance(ctx, &localQry)
					if instance == nil {
						errCh <- metadata.NewMessage(
							metadata.MsgQueryRaw,
							"查询实例为空",
						).Error(ctx, nil)
						return
					}

					// 如果开启了高亮，收集字段映射信息用于判断大小写敏感性
					if queryTs.HighLight != nil && queryTs.HighLight.Enable {
						if fieldsMap, fmErr := instance.QueryFieldMap(ctx, &localQry, qb.Start, qb.End); fmErr == nil && fieldsMap != nil {
							lock.Lock()
							for k, v := range fieldsMap {
								if _, ok := allFieldsMap[k]; !ok {
									allFieldsMap[k] = v
								}
							}
							lock.Unlock()
						}
					}

					_, size, option, queryErr := instance.QueryRawData(ctx, &localQry, qb.Start, qb.End, dataCh)
					if queryErr != nil {
						errCh <- queryErr
						return
					}

					successedPaths.Add(1)

					// 如果配置了 IsMultiFrom，则无需使用 scroll 和 searchAfter 配置
					lock.Lock()
					resultTableOptions.SetOption(localQry.TableUUID(), option)
					lock.Unlock()

					atomic.AddInt64(&total, size)
				})
			})
		}()
	}

	// 等待数据组装完毕
	receiveWg.Wait()

	if errorMessage.Len() > 0 && (successedPaths.Load() == 0 || exactTotalRequested(queryTs)) {
		err = metadata.NewMessage(
			metadata.MsgQueryRaw,
			"查询原始数据报错",
		).Error(ctx, metadata.ErrorWithCauses(strings.TrimSpace(errorMessage.String()), routeErrors...))
		return total, list, resultTableOptions, routeInfo, err
	}

	if partialESResults != nil {
		if count := partialESResults.Load(); count > 0 {
			span.Set("raw.es_partial_shard_query_count", int64(count))
			fmt.Fprintf(&errorMessage, "Elasticsearch 有 %d 路查询返回了部分分片结果", count)
		}
	}
	if errorMessage.Len() > 0 {
		partialDetail := strings.TrimSpace(errorMessage.String())
		span.Set("partial_errors", partialDetail)
		fullMsg := "查询原始数据部分失败: " + partialDetail
		if existing := metadata.GetStatus(ctx); existing != nil && existing.Message != "" {
			fullMsg = existing.Message + "; " + fullMsg
		}
		metadata.SetStatus(ctx, metadata.QueryRawPartial, fullMsg)
	}

	// A total summed over routes is exact only if every route answered: a failed route, or a finished route that
	// search_after skipped on this page, leaves its hits out of the total.
	if err == nil && exactTotalRequested(queryTs) && skippedRoutes.Load() > 0 {
		err = fmt.Errorf("ES exact total unavailable: %d route(s) were not queried on this page", skippedRoutes.Load())
	}

	return total, list, resultTableOptions, routeInfo, err
}

func hasRawPaginationCursor(option *metadata.ResultTableOption) bool {
	return option != nil && ((option.From != nil && *option.From > 0) || len(option.SearchAfter) > 0)
}

func hasRawOffsetCursor(option *metadata.ResultTableOption) bool {
	return option != nil && option.From != nil && *option.From > 0
}

// queryRawWithScroll 根据下载会话调度尚未完成的切片，并更新各切片的游标和重试状态。
func queryRawWithScroll(ctx context.Context, queryTs *structured.QueryTs, session *redisUtil.ScrollSession) (total int64, list []map[string]any, resultTableOptions metadata.ResultTableOptions, routeInfo []metadata.RouteInfo, done bool, err error) {
	var (
		receiveWg sync.WaitGroup
		dataCh    = make(chan map[string]any)
		errCh     = make(chan error)
	)
	resultTableOptions = make(metadata.ResultTableOptions)

	ctx, span := trace.NewSpan(ctx, "query-raw-with-scroll")
	defer span.End(&err)

	// 先获取分布式锁，是否正在使用中
	err = session.Start(ctx)
	if err != nil {
		return 0, nil, nil, nil, true, metadata.NewMessage(
			metadata.MsgQueryRawScroll,
			"下载已经触发，请稍后重试",
		).Error(ctx, err)
	}
	defer func() {
		if stopErr := session.Stop(ctx, prometheus.ClearScroll); stopErr != nil {
			stopErr = metadata.NewMessage(metadata.MsgQueryRawScroll, "保存下载会话失败").Error(ctx, stopErr)
			// 未保存的分页不能确认成功，否则调用方追加数据后会在续页时重复读取。
			if err == nil {
				err = stopErr
			}
		}
	}()

	list = make([]map[string]any, 0)

	plan, err := queryTs.ToRawQueryPlan(ctx)
	if err != nil {
		return 0, nil, nil, nil, true, metadata.NewMessage(
			metadata.MsgQueryRawScroll,
			"查询参数配置异常",
		).Error(ctx, err)
	}
	if err = checkLegacyBkSqlScrollSlices(plan.Queries, session); err != nil {
		return 0, nil, nil, nil, true, metadata.NewMessage(
			metadata.MsgQueryRawScroll,
			"查询参数配置异常",
		).Error(ctx, err)
	}
	stats := newRawQueryTraceStats(plan)
	defer func() { stats.record(ctx, span) }()
	nativeESRoutes := make(map[string]bool)
	plan.Queries.Range("", func(query *metadata.Query) {
		if query.StorageType == metadata.ElasticsearchStorageType && query.SourceType != structured.BkData {
			nativeESRoutes[query.TableUUID()] = true
		}
	})
	queryRef := excludeElasticsearchIndexPrefixMissingQueries(ctx, plan.Queries, metadata.MsgQueryRawScroll, func(qry *metadata.Query) {
		for i := 0; i < session.SliceLength(); i++ {
			sliceQry := *qry
			sliceQry.SliceID = cast.ToString(i)
			sliceKey := scrollSliceKey(&sliceQry, nativeESRoutes)
			slice := session.Slice(sliceKey)
			slice.Status = redisUtil.StatusCompleted
			session.UpdateSliceStatus(sliceKey, slice)
		}
	})
	stats.readyQueries = queryRef.Count()
	// scroll 每次只取部分分片，routeInfo 仍返回完整解析范围。
	routeInfo = plan.Routes.Filter(func(qry *metadata.Query) bool {
		return !qry.IsElasticsearchIndexPrefixMissing()
	}).CollectRouteInfo()

	receiveWg.Add(1)
	go func() {
		defer receiveWg.Done()

		var (
			msg    strings.Builder
			causes []error
		)
		for e := range errCh {
			msg.WriteString(e.Error())
			causes = append(causes, e)
		}

		if msg.Len() > 0 {
			err = metadata.NewMessage(
				metadata.MsgQueryRawScroll,
				"下载接口调用失败",
			).Error(ctx, metadata.ErrorWithCauses(msg.String(), causes...))
		}
	}()

	receiveWg.Add(1)

	go func() {
		defer receiveWg.Done()

		for d := range dataCh {
			list = append(list, d)
		}
	}()

	// 多协程查询数据
	var (
		wg         sync.WaitGroup
		optionLock sync.Mutex
	)
	sliceStats := rawScrollTraceStats{candidates: stats.readyQueries * session.SliceLength()}
	defer sliceStats.record(span)

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(uqMetric.PanicHandler(ctx, uqMetric.PanicSiteQueryWorker)))
	defer p.Release()

	qb := metadata.GetQueryParams(ctx)
	queryRef.Range("", func(qry *metadata.Query) {
		for i := 0; i < session.SliceLength(); i++ {
			sliceIndex := i

			newQry := &metadata.Query{}
			if copyErr := copier.CopyWithOption(newQry, qry, copier.Option{DeepCopy: true}); copyErr != nil {
				sliceStats.preparationFailed.Add(1)
				errCh <- metadata.NewMessage(
					metadata.MsgQueryRawScroll,
					"查询失败",
				).Error(ctx, copyErr)
				continue
			}

			localQry := newQry
			localSliceIndex := sliceIndex
			wg.Add(1)

			if submitErr := p.Submit(func() {
				defer func() {
					wg.Done()
				}()

				// 使用 slice 配置查询
				localQry.SliceID = cast.ToString(localSliceIndex)

				// slice info
				sliceKey := scrollSliceKey(localQry, nativeESRoutes)
				slice := session.Slice(sliceKey)
				defer func() {
					session.UpdateSliceStatus(sliceKey, slice)
				}()
				// 在完成判断前补齐旧会话的清理目标，让已完成且即将跳过的分片也能被回收。
				setScrollTarget(ctx, slice, localQry)

				if slice.Done() {
					sliceStats.completed.Add(1)
					return
				}

				from := slice.Offset + localSliceIndex*slice.Limit
				localQry.Size = slice.Limit
				localQry.ResultTableOption = &metadata.ResultTableOption{
					SliceIndex: localSliceIndex,
					ScrollID:   slice.ScrollID,
					SliceMax:   slice.SliceMax,
					From:       &from,
				}

				instance := prometheus.GetTsDbInstance(ctx, localQry)
				if instance == nil {
					sliceStats.preparationFailed.Add(1)
					errCh <- metadata.NewMessage(
						metadata.MsgQueryRawScroll,
						"查询实例为空",
					).Error(ctx, nil)
					return
				}

				sliceStats.attempted.Add(1)
				size, _, option, rawErr := instance.QueryRawData(ctx, localQry, qb.Start, qb.End, dataCh)
				if rawErr != nil {
					sliceStats.failed.Add(1)
					slice.FailedNum++
					// 只有重试次数超过了最大限制才把错误返回，否则正常往后执行
					if slice.FailedNum >= slice.MaxFailedNum {
						errCh <- rawErr
					}
					return
				}
				sliceStats.succeeded.Add(1)

				// 查询成功，更新 scroll 状态
				if option != nil {
					// ES 翻页可能返回新游标；EOF 未返回游标时保留最后一个有效 ID，供会话结束时清理。
					if option.ScrollID != "" {
						slice.ScrollID = option.ScrollID
					}
					slice.Offset = slice.Offset + slice.Limit*session.SliceLength()
				}

				atomic.AddInt64(&total, size)

				if size == 0 {
					slice.Status = redisUtil.StatusCompleted
				}

				optionLock.Lock()
				resultTableOptions.SetOption(localQry.TableUUID(), option)
				optionLock.Unlock()
			}); submitErr != nil {
				sliceStats.submissionFailed.Add(1)
				errCh <- metadata.NewMessage(
					metadata.MsgQueryRawScroll,
					"提交查询任务失败",
				).Error(ctx, submitErr)
				wg.Done()
			}
		}
	})

	wg.Wait()

	close(dataCh)
	close(errCh)

	receiveWg.Wait()

	return total, list, resultTableOptions, routeInfo, session.Done(), err
}

func queryReferenceWithPromEngine(ctx context.Context, queryTs *structured.QueryTs) (*PromData, error) {
	var (
		res       any
		err       error
		resp      = NewPromData(queryTs.ResultColumns)
		isPartial bool
	)

	if err = validatePartialESResults(queryTs); err != nil {
		return nil, err
	}
	var partialESResults *atomic.Uint32
	if queryTs.AllowPartialESResults {
		ctx, partialESResults = elasticsearch.WithPartialShardResults(ctx)
	}
	ctx, span := trace.NewSpan(metadata.WithTruncatedDimensions(ctx), "query-reference-with-prom-engine")
	defer func() {
		if err == nil && partialESResults != nil {
			if count := partialESResults.Load(); count > 0 {
				message := fmt.Sprintf("Elasticsearch 有 %d 路查询返回了部分分片结果", count)
				if existing := metadata.GetStatus(ctx); existing != nil && existing.Message != "" {
					message = existing.Message + "; " + message
				}
				metadata.SetStatus(ctx, metadata.QueryTsPartial, message)
			}
		}
		resp.TraceID = span.TraceID()
		resp.Status = metadata.GetStatus(ctx)
		resp.TruncatedDimensions = metadata.GetTruncatedDimensions(ctx)
		if resp.Status != nil && resp.Status.Code == metadata.QueryTsPartial {
			resp.IsPartial = true
		}
		span.End(&err)
	}()

	qStr, _ := json.Marshal(queryTs)
	span.Set("query-ts", string(qStr))

	for _, ql := range queryTs.QueryList {
		ql.NotPromFunc = true

		// 排序复用
		ql.OrderBy = queryTs.OrderBy

		// 如果 qry.Step 不存在去外部统一的 step
		if ql.Step == "" {
			ql.Step = queryTs.Step
		}

		// 如果 Limit / From 没有单独指定的话，同时外部指定了的话，使用外部的
		if ql.Limit == 0 && queryTs.Limit > 0 {
			ql.Limit = queryTs.Limit
		}
		if ql.From == 0 && queryTs.From > 0 {
			ql.From = queryTs.From
		}
	}

	// reference 接口背后都使用了存储引擎计算，未指定时使用 1s 补点逻辑，防止出的数据异常。
	lookBackDelta, err := queryLookBackDelta(queryTs, time.Second)
	if err != nil {
		return nil, err
	}
	metadata.GetQueryParams(ctx).SetLookBackDelta(lookBackDelta)

	// 开启时间 Reference 模式
	queryTs.Reference = true
	queryRef, err := queryTs.ToQueryReference(ctx)
	if err != nil {
		return nil, err
	}
	// reference 查询复用内部路由摘要，并在响应阶段投影成 RT 列表。
	resp.SetResultTableIDFromRouteInfo(queryRef.CollectRouteInfo())

	instance := prometheus.NewInstance(ctx, promql.GlobalEngine, &prometheus.QueryRangeStorage{
		QueryMaxRouting: QueryMaxRouting,
		Timeout:         SingleflightTimeout,
	}, lookBackDelta, QueryMaxRouting)

	// 根据 step 重新对齐开始时间，因为 prometheus engine 中时间如果不能覆盖源数据，则会丢弃，而源数据是通过聚合而来

	// 获取配置里面的最大时间聚合以及时区
	window, _ := queryRef.GetMaxWindowAndTimezone()

	qb := metadata.GetQueryParams(ctx)
	var startTime time.Time
	// 只有聚合场景需要对齐
	if window.Seconds() > 0 {
		startTime = qb.AlignStart
	} else {
		startTime = qb.Start
	}

	queryEnd := qb.End
	if queryTs.Instant {
		queryEnd = startTime
	}
	res, isPartial, releaseResult, err := executeQueryWithClose(
		ctx,
		instance,
		queryTs.MetricMerge,
		startTime,
		queryEnd,
		qb.Step,
		queryTs.Instant,
	)
	if releaseResult != nil {
		defer releaseResult()
	}
	if err != nil {
		return nil, err
	}

	tables := promql.NewTables()
	seriesNum := 0
	pointsNum := 0

	decodeFunc := metadata.GetFieldFormat(ctx).DecodeFunc()

	switch v := res.(type) {
	case promPromql.Matrix:
		for index, series := range v {
			tables.Add(promql.NewTable(index, series, decodeFunc))

			seriesNum++
			pointsNum += len(series.Points)
		}
	case promPromql.Vector:
		for index, series := range v {
			// 层级需要转换
			tables.Add(promql.NewTableWithSample(index, series, decodeFunc))

			seriesNum++
			pointsNum++
		}
	default:
		err = fmt.Errorf("data type wrong: %T", v)
		return nil, err
	}

	span.Set("resp-series-num", seriesNum)
	span.Set("resp-points-num", pointsNum)

	sortTablesByOrderBy(tables, queryTs.OrderBy)

	resp.IsPartial = isPartial
	err = resp.Fill(tables)
	if err != nil {
		return nil, err
	}

	return resp, err
}

// sortTablesByOrderBy 按 order_by 对结果进行排序
// Prometheus 引擎会按 labels 字典序排序，这里需要按用户指定的 order_by 重新排序
// 支持多字段排序，按 orderBy 中的顺序依次比较
func sortTablesByOrderBy(tables *promql.Tables, orderBy structured.OrderBy) {
	if len(orderBy) == 0 {
		return
	}

	orders := make([]promql.Order, 0, len(orderBy))
	for _, ob := range orderBy {
		if len(ob) == 0 {
			continue
		}

		order := promql.Order{
			Name: ob,
			Asc:  true,
		}
		if strings.HasPrefix(ob, "-") {
			order.Name = ob[1:]
			order.Asc = false
		}
		orders = append(orders, order)
	}

	tables.SortByOrders(orders)
}

// queryTsToReference 统一 QueryTs 到 QueryReference 前的前置处理，供查询和 check 接口复用。
func queryTsToReference(ctx context.Context, queryTs *structured.QueryTs) (metadata.QueryReference, time.Duration, error) {
	var lookBackDelta time.Duration
	// 限制 queryList 是否过长
	if DefaultQueryListLimit > 0 {
		if len(queryTs.QueryList) > DefaultQueryListLimit {
			user := metadata.GetUser(ctx)
			uqMetric.QueryGuardrailRejectInc(ctx, "query_ts", user.Source, "query_list_limit")
			return nil, lookBackDelta, metadata.NewQueryLimitError(
				"query_list_limit",
				fmt.Sprintf("the number of query lists cannot be greater than %d", DefaultQueryListLimit),
			)
		}
	}

	// 判断是否打开对齐
	for _, ql := range queryTs.QueryList {
		ql.NotPromFunc = false
		// 只有时间对齐模式，才需要开启
		ql.AlignInfluxdbResult = AlignInfluxdbResult && !queryTs.Reference && !queryTs.NotTimeAlign

		// 排序复用
		ql.OrderBy = queryTs.OrderBy

		// 如果 qry.Step 不存在去外部统一的 step
		if ql.Step == "" {
			ql.Step = queryTs.Step
		}

		// 如果 Limit / From 没有单独指定的话，同时外部指定了的话，使用外部的
		if ql.Limit == 0 && queryTs.Limit > 0 {
			ql.Limit = queryTs.Limit
		}
		if ql.From == 0 && queryTs.From > 0 {
			ql.From = queryTs.From
		}
	}

	// 判断是否指定 LookBackDelta
	lookBackDelta, err := queryLookBackDelta(queryTs, promql.GetDefaultLookbackDelta())
	if err != nil {
		return nil, lookBackDelta, err
	}
	metadata.GetQueryParams(ctx).SetLookBackDelta(lookBackDelta)

	// 如果 step 为空，则补充默认 step
	if queryTs.Step == "" {
		queryTs.Step = promql.GetDefaultStep().String()
	}

	// 转换成 queryRef
	queryRef, err := queryTs.ToQueryReference(ctx)
	if err == nil {
		user := metadata.GetUser(ctx)
		uqMetric.QueryRequestRTFanoutObserve(ctx, "query_ts", user.Source, queryRef.Count())
	}
	return queryRef, lookBackDelta, err
}

// queryTsToInstanceAndStmt query 结构体转换为 instance 以及 stmt
func queryTsToInstanceAndStmt(ctx context.Context, queryTs *structured.QueryTs) (instance tsdb.Instance, stmt string, routeInfo []metadata.RouteInfo, err error) {
	return queryTsToInstanceAndStmtWithCache(ctx, queryTs, nil)
}

func queryTsToInstanceAndStmtWithCache(ctx context.Context, queryTs *structured.QueryTs, selectorCache *prometheus.SelectorCache) (instance tsdb.Instance, stmt string, routeInfo []metadata.RouteInfo, err error) {
	promExprOpt := &structured.PromExprOption{}

	ctx, span := trace.NewSpan(ctx, "query-ts-to-instance")
	defer func() {
		span.End(&err)
	}()

	queryString, _ := json.Marshal(queryTs)
	span.Set("query-ts", truncateForLog(string(queryString)))

	queryRef, lookBackDelta, err := queryTsToReference(ctx, queryTs)
	if err != nil {
		return instance, stmt, routeInfo, err
	}
	// 在生成 PromQL 前固定路由摘要，后续存储查询结果不参与推导。
	routeInfo = queryRef.CollectRouteInfo()

	directQuery := metadata.GetQueryParams(ctx).IsDirectQuery()
	if !directQuery {
		promExprOpt.IgnoreTimeAggregationEnable = true
	}
	expr, err := queryTs.ToPromExpr(ctx, promExprOpt)
	if err != nil {
		return instance, stmt, routeInfo, err
	}

	if directQuery {
		var vmExpand *metadata.VmExpand
		vmExpand, err = query.ToVmExpandForExpression(ctx, queryRef, expr)
		if err != nil {
			return instance, stmt, routeInfo, err
		}
		// Only VM data carries the system label; the engine path (InfluxDB, Elasticsearch, Doris and BkSql, ...) is
		// left as written even with the switch on.
		expr = hideSystemLabels(ctx, expr, vmExpand)
		systemLabelsSpanMetrics(ctx, vmExpand)
		metadata.SetExpand(ctx, vmExpand)
		instance = prometheus.GetTsDbInstance(ctx, &metadata.Query{
			// 兼容 storage 结构体，用于单元测试
			StorageID:   metadata.VictoriaMetricsStorageType,
			StorageType: metadata.VictoriaMetricsStorageType,
		})
	} else {
		span.Set("query-max-routing", QueryMaxRouting)
		span.Set("singleflight-timeout", SingleflightTimeout.String())

		instance = prometheus.NewInstance(ctx, promql.GlobalEngine, &prometheus.QueryRangeStorage{
			QueryMaxRouting: QueryMaxRouting,
			Timeout:         SingleflightTimeout,
			SelectorCache:   selectorCache,
		}, lookBackDelta, QueryMaxRouting)
	}

	stmt = expr.String()

	if instance == nil {
		err = fmt.Errorf("storage get error")
		return instance, stmt, routeInfo, err
	}

	span.Set("storage-type", instance.InstanceType())
	span.Set("stmt", stmt)
	return instance, stmt, routeInfo, err
}

func queryTsWithPromEngine(ctx context.Context, query *structured.QueryTs) (any, error) {
	var (
		err error

		instance tsdb.Instance
		stmt     string

		res       any
		resp      = NewPromData(query.ResultColumns)
		isPartial bool
	)

	ctx, span := trace.NewSpan(metadata.WithTruncatedDimensions(ctx), "query-ts")
	defer func() {
		resp.TraceID = span.TraceID()
		resp.Status = metadata.GetStatus(ctx)
		resp.TruncatedDimensions = metadata.GetTruncatedDimensions(ctx)
		if resp.Status != nil && resp.Status.Code == metadata.QueryTsPartial {
			resp.IsPartial = true
		}
		span.End(&err)
	}()

	instance, stmt, routeInfo, err := queryTsToInstanceAndStmt(ctx, query)
	if err != nil {
		return nil, err
	}
	// QueryTs/PromQL 成功响应复用内部路由摘要，并在响应阶段投影成 RT 列表。
	resp.SetResultTableIDFromRouteInfo(routeInfo)

	span.Set("storage-type", instance.InstanceType())

	qb := metadata.GetQueryParams(ctx)
	span.Set("query-params", qb)

	res, isPartial, releaseResult, err := executeQueryWithClose(
		ctx,
		instance,
		stmt,
		qb.AlignStart,
		qb.End,
		qb.Step,
		query.Instant,
	)
	if releaseResult != nil {
		defer releaseResult()
	}
	if err != nil {
		return nil, err
	}

	span.Set("stmt", stmt)
	span.Set("start", qb.Start)
	span.Set("end", qb.End)
	span.Set("step", qb.Step)

	tables := promql.NewTables()
	seriesNum := 0
	pointsNum := 0

	decodeFunc := metadata.GetFieldFormat(ctx).DecodeFunc()

	switch v := res.(type) {
	case promPromql.Matrix:
		for index, series := range v {
			tables.Add(promql.NewTable(index, series, decodeFunc))

			seriesNum++
			pointsNum += len(series.Points)
		}
	case promPromql.Vector:
		for index, series := range v {
			// 层级需要转换
			tables.Add(promql.NewTableWithSample(index, series, decodeFunc))

			seriesNum++
			pointsNum++
		}
	default:
		err = metadata.NewMessage(
			metadata.MsgQueryTs,
			"data type wrong: %T", v,
		).Error(ctx, nil)
		return nil, err
	}

	span.Set("resp-series-num", seriesNum)
	span.Set("resp-points-num", pointsNum)

	sortTablesByOrderBy(tables, query.OrderBy)

	resp.IsPartial = isPartial
	err = resp.Fill(tables)
	if err != nil {
		return nil, err
	}

	if ok, factor, downSampleError := downsample.CheckDownSampleRange(qb.Step.String(), query.DownSampleRange); ok {
		if downSampleError == nil {
			resp.Downsample(factor)
		}
	}

	return resp, err
}

func queryTsNamedOutputs(ctx context.Context, queryTs *structured.QueryTs) (*NamedOutputsData, error) {
	requestStarted := time.Now()
	settings := getNamedOutputSettings()
	requestCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	ctx = requestCtx
	uqMetric.NamedOutputsRequestInc(ctx, uqMetric.NamedOutputsRequestReceived)
	requestMetricResult := uqMetric.NamedOutputsRequestError
	defer func() {
		uqMetric.NamedOutputsRequestInc(ctx, requestMetricResult)
		uqMetric.NamedOutputsDurationObserve(ctx, requestMetricResult, time.Since(requestStarted))
	}()
	if err := queryTs.ValidateNamedOutputs(settings.MaxOutputs); err != nil {
		uqMetric.NamedOutputsRejectInc(ctx, namedOutputsValidationRejectReason(err))
		return nil, err
	}
	uqMetric.NamedOutputsOutputCountObserve(ctx, len(queryTs.OutputList))

	var err error
	ctx, span := trace.NewSpan(ctx, "query-ts-named-outputs")
	defer span.End(&err)

	queryRef, lookBackDelta, err := queryTsToReference(ctx, queryTs)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	routeInfo := queryRef.CollectRouteInfo()
	queryParams := metadata.GetQueryParams(ctx)

	var instance tsdb.Instance
	var selectorCache *prometheus.SelectorCache
	executionMode := uqMetric.NamedOutputsModePromEngine
	directCalls := 0
	defer func() {
		calls := directCalls
		if selectorCache != nil {
			calls = int(selectorCache.Stats().Misses)
		}
		uqMetric.NamedOutputsDownstreamCallsObserve(ctx, executionMode, calls)
		uqMetric.NamedOutputsDownstreamAmplificationObserve(ctx, executionMode, calls, len(queryTs.OutputList))
	}()
	promExprOption := &structured.PromExprOption{}
	if queryParams.IsDirectQuery() {
		executionMode = uqMetric.NamedOutputsModeDirect
		instance = prometheus.GetTsDbInstance(ctx, &metadata.Query{
			StorageID:   metadata.VictoriaMetricsStorageType,
			StorageType: metadata.VictoriaMetricsStorageType,
		})
	} else {
		promExprOption.IgnoreTimeAggregationEnable = true
		selectorCache = prometheus.NewSelectorCache(prometheus.SelectorCacheLimits{
			MaxSeries: settings.MaxSeries,
			MaxPoints: settings.MaxPoints,
			MaxBytes:  settings.MaxCacheBytes,
		})
		instance = prometheus.NewInstance(ctx, promql.GlobalEngine, &prometheus.QueryRangeStorage{
			QueryMaxRouting: QueryMaxRouting,
			Timeout:         SingleflightTimeout,
			SelectorCache:   selectorCache,
		}, lookBackDelta, QueryMaxRouting)
	}
	if instance == nil {
		return nil, fmt.Errorf("storage get error")
	}

	execute := func(outputCtx context.Context, output structured.QueryOutput) (any, bool, error) {
		return compileAndExecuteNamedOutput(
			outputCtx,
			func() (fmt.Stringer, error) {
				expr, err := queryTs.ToPromExprFor(outputCtx, output.Expression, promExprOption)
				if err != nil {
					return expr, err
				}
				if executionMode != uqMetric.NamedOutputsModeDirect {
					return expr, nil
				}
				vmExpand, err := query.ToVmExpandForExpression(outputCtx, queryRef, expr)
				if err != nil {
					return nil, err
				}
				expr = hideSystemLabels(outputCtx, expr, vmExpand)
				systemLabelsSpanMetrics(outputCtx, vmExpand)
				metadata.SetExpand(outputCtx, vmExpand)
				return expr, nil
			},
			func(executeCtx context.Context, stmt string) (any, bool, error) {
				if executionMode == uqMetric.NamedOutputsModeDirect {
					directCalls++
				}
				result, partial, releaseResult, queryErr := executeQueryWithClose(
					executeCtx,
					instance,
					stmt,
					queryParams.AlignStart,
					queryParams.End,
					queryParams.Step,
					queryTs.Instant,
				)
				if queryErr != nil {
					return nil, partial, queryErr
				}
				return &ownedQueryResult{value: result, release: releaseResult}, partial, nil
			},
		)
	}

	result, executeErr := executeNamedOutputsWith(ctx, queryTs, settings, routeInfo, span.TraceID(), execute)
	if executeErr != nil {
		var outputLimit *namedOutputLimitError
		var selectorLimit *prometheus.SelectorCacheLimitError
		switch {
		case errors.Is(executeErr, context.DeadlineExceeded), errors.Is(executeErr, context.Canceled):
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectDeadline)
		case errors.As(executeErr, &outputLimit), errors.As(executeErr, &selectorLimit):
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectCapacity)
		}
		err = executeErr
		return nil, err
	}
	requestMetricResult = uqMetric.NamedOutputsRequestSuccess
	return result, nil
}

func queryPromQLNamedOutputs(ctx context.Context, request *structured.QueryPromQL) (*NamedOutputsData, error) {
	started := time.Now()
	settings := getNamedOutputSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	uqMetric.NamedOutputsRequestInc(ctx, uqMetric.NamedOutputsRequestReceived)
	resultName := uqMetric.NamedOutputsRequestError
	defer func() {
		uqMetric.NamedOutputsRequestInc(ctx, resultName)
		uqMetric.NamedOutputsDurationObserve(ctx, resultName, time.Since(started))
	}()
	if err := request.ValidateNamedOutputs(settings.MaxOutputs); err != nil {
		uqMetric.NamedOutputsRejectInc(ctx, namedOutputsValidationRejectReason(err))
		return nil, err
	}
	uqMetric.NamedOutputsOutputCountObserve(ctx, len(request.OutputList))

	ctx, span := trace.NewSpan(ctx, "query-promql-named-outputs")
	var err error
	defer span.End(&err)

	queries := make(map[string]*structured.QueryTs, len(request.OutputList))
	for _, output := range request.OutputList {
		outputRequest := *request
		outputRequest.PromQL = output.Expression
		queries[output.ReferenceName], err = promQLToStruct(ctx, &outputRequest)
		if err != nil {
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectValidation)
			return nil, fmt.Errorf("output %s conversion failed: %w", output.ReferenceName, err)
		}
		if err = validateQueryTsGuardrail(ctx, "/query/ts/promql", queries[output.ReferenceName]); err != nil {
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectValidation)
			return nil, err
		}
	}

	selectorCache := prometheus.NewSelectorCache(prometheus.SelectorCacheLimits{
		MaxSeries: settings.MaxSeries,
		MaxPoints: settings.MaxPoints,
		MaxBytes:  settings.MaxCacheBytes,
	})
	var routeInfo []metadata.RouteInfo
	var outputMu sync.Mutex
	currentRoutes := func() []metadata.RouteInfo {
		outputMu.Lock()
		defer outputMu.Unlock()
		return append([]metadata.RouteInfo(nil), routeInfo...)
	}
	directCalls := 0
	directOutputs := 0
	engineOutputs := 0
	defer func() {
		if directOutputs > 0 {
			uqMetric.NamedOutputsDownstreamCallsObserve(ctx, uqMetric.NamedOutputsModeDirect, directCalls)
			uqMetric.NamedOutputsDownstreamAmplificationObserve(ctx, uqMetric.NamedOutputsModeDirect, directCalls, directOutputs)
		}
		if engineOutputs > 0 {
			calls := int(selectorCache.Stats().Misses)
			uqMetric.NamedOutputsDownstreamCallsObserve(ctx, uqMetric.NamedOutputsModePromEngine, calls)
			uqMetric.NamedOutputsDownstreamAmplificationObserve(ctx, uqMetric.NamedOutputsModePromEngine, calls, engineOutputs)
		}
	}()

	query := &structured.QueryTs{
		LegacyOutputRef: request.LegacyOutputRef,
		OutputList:      request.OutputList,
		DownSampleRange: request.DownSampleRange,
	}
	execute := func(outputCtx context.Context, output structured.QueryOutput) (any, bool, error) {
		queryTs := queries[output.ReferenceName]
		// Routing storage types belong to this output, not a preceding PromQL output.
		metadata.GetQueryParams(outputCtx).StorageType.Clean()
		instance, stmt, outputRoutes, queryErr := queryTsToInstanceAndStmtWithCache(outputCtx, queryTs, selectorCache)
		outputMu.Lock()
		routeInfo = append(routeInfo, outputRoutes...)
		outputMu.Unlock()
		if queryErr != nil {
			return nil, false, queryErr
		}
		if err := outputCtx.Err(); err != nil {
			return nil, false, err
		}
		if metadata.GetQueryParams(outputCtx).IsDirectQuery() {
			outputMu.Lock()
			directOutputs++
			directCalls++
			outputMu.Unlock()
		} else {
			outputMu.Lock()
			engineOutputs++
			outputMu.Unlock()
		}
		params := metadata.GetQueryParams(outputCtx)
		result, partial, release, queryErr := executeQueryWithClose(
			outputCtx, instance, stmt, params.AlignStart, params.End, params.Step, queryTs.Instant,
		)
		if queryErr != nil {
			return nil, partial, queryErr
		}
		return &ownedQueryResult{value: result, release: release}, partial, nil
	}

	data, executeErr := executeNamedOutputsWithRoutesMode(ctx, query, settings, currentRoutes, span.TraceID(), execute, true)
	if executeErr != nil {
		var outputLimit *namedOutputLimitError
		var selectorLimit *prometheus.SelectorCacheLimitError
		switch {
		case errors.Is(executeErr, context.DeadlineExceeded), errors.Is(executeErr, context.Canceled):
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectDeadline)
		case errors.As(executeErr, &outputLimit), errors.As(executeErr, &selectorLimit):
			uqMetric.NamedOutputsRejectInc(ctx, uqMetric.NamedOutputsRejectCapacity)
		}
		err = executeErr
		return nil, err
	}
	resultName = uqMetric.NamedOutputsRequestSuccess
	return data, nil
}

func structToPromQL(ctx context.Context, query *structured.QueryTs) (*structured.QueryPromQL, error) {
	if query == nil {
		return nil, nil
	}

	promQL, err := query.ToPromQL(ctx)
	if err != nil {
		return nil, metadata.NewMessage(
			metadata.MsgParserUnifyQuery,
			"转换结构体异常",
		).Error(ctx, err)
	}

	return &structured.QueryPromQL{
		PromQL:        promQL,
		Start:         query.Start,
		End:           query.End,
		Step:          query.Step,
		AddDimensions: query.AddDimensions,
	}, nil
}

func promQLToStruct(ctx context.Context, queryPromQL *structured.QueryPromQL) (query *structured.QueryTs, err error) {
	var matchers []*labels.Matcher

	if queryPromQL == nil {
		return query, err
	}

	sp := structured.NewQueryPromQLExpr(queryPromQL.PromQL)
	query, err = sp.QueryTs()
	if err != nil {
		return query, err
	}

	query.Start = queryPromQL.Start
	query.End = queryPromQL.End
	query.Step = queryPromQL.Step
	query.Timezone = queryPromQL.Timezone
	query.LookBackDelta = queryPromQL.LookBackDelta
	query.Instant = queryPromQL.Instant
	query.DownSampleRange = queryPromQL.DownSampleRange
	query.Reference = queryPromQL.Reference
	query.NotTimeAlign = queryPromQL.NotTimeAlign
	query.AddDimensions = queryPromQL.AddDimensions

	if queryPromQL.Match != "" {
		matchers, err = promql_parser.ParseMetricSelector(ctx, queryPromQL.Match)
		if err != nil {
			return query, err
		}
	}

	decodeFunc := metadata.GetFieldFormat(ctx).DecodeFunc()
	if decodeFunc == nil {
		decodeFunc = func(q string) string {
			return q
		}
	}

	for _, q := range query.QueryList {
		// decode table id and field name
		q.TableID = structured.TableID(decodeFunc(string(q.TableID)))
		q.FieldName = decodeFunc(q.FieldName)

		// decode condition
		for i, d := range q.Conditions.FieldList {
			q.Conditions.FieldList[i].DimensionName = decodeFunc(d.DimensionName)
		}

		// decode agg
		for aggIdx, agg := range q.AggregateMethodList {
			for i, d := range agg.Dimensions {
				q.AggregateMethodList[aggIdx].Dimensions[i] = decodeFunc(d)
			}
		}

		// 应用 add_dimensions 到每个聚合方法
		if len(queryPromQL.AddDimensions) > 0 {
			// 对 add_dimensions 也进行 decode
			decodedAddDimensions := make([]string, 0, len(queryPromQL.AddDimensions))
			for _, dim := range queryPromQL.AddDimensions {
				decodedAddDimensions = append(decodedAddDimensions, decodeFunc(dim))
			}

			for aggIdx := range q.AggregateMethodList {
				q.AggregateMethodList[aggIdx].Dimensions = structured.MergeDimensions(
					q.AggregateMethodList[aggIdx].Dimensions,
					decodedAddDimensions,
				)
			}
		}

		// 补充业务ID
		if len(queryPromQL.BKBizIDs) > 0 {
			q.Conditions.Append(structured.ConditionField{
				DimensionName: structured.BizID,
				Value:         queryPromQL.BKBizIDs,
				Operator:      structured.Contains,
			}, structured.ConditionAnd)
		}

		// 补充 Match
		verifyDimensions := func(key string) bool {
			return true
		}

		if len(matchers) > 0 {
			if queryPromQL.IsVerifyDimensions {
				dimSet := set.New[string]()
				for _, a := range q.AggregateMethodList {
					dimSet.Add(a.Dimensions...)
				}

				verifyDimensions = func(key string) bool {
					return dimSet.Existed(key)
				}
			}

			for _, m := range matchers {
				if !verifyDimensions(m.Name) {
					continue
				}

				q.Conditions.Append(structured.ConditionField{
					DimensionName: m.Name,
					Value:         []string{m.Value},
					Operator:      structured.PromOperatorToConditions(m.Type),
				}, structured.ConditionAnd)
			}
		}
	}

	return query, err
}

func QueryTsClusterMetrics(ctx context.Context, query *structured.QueryTs) (any, error) {
	var (
		err       error
		res       any
		isPartial bool
		resp      = NewPromData(query.ResultColumns)
	)
	ctx, span := trace.NewSpan(ctx, "query-ts-cluster-metrics")
	defer func() {
		resp.TraceID = span.TraceID()
		resp.Status = metadata.GetStatus(ctx)
		span.End(&err)
	}()

	err = query.ToTime(ctx)
	if err != nil {
		return nil, metadata.NewMessage(
			metadata.MsgQueryTs,
			"查询失败",
		).Error(ctx, err)
	}

	qb := metadata.GetQueryParams(ctx)

	queryCM, err := query.ToQueryClusterMetric(ctx)
	if err != nil {
		return nil, err
	}
	err = metadata.SetQueryClusterMetric(ctx, queryCM)
	if err != nil {
		return nil, err
	}
	instance := redis.Instance{Ctx: ctx, Timeout: ClusterMetricQueryTimeout, ClusterMetricPrefix: ClusterMetricQueryPrefix}
	if query.Instant {
		res, err = instance.DirectQuery(ctx, "", qb.End)
	} else {
		res, isPartial, err = instance.DirectQueryRange(ctx, "", qb.Start, qb.End, qb.Step)
	}
	if err != nil {
		return nil, err
	}

	span.Set("start", qb.Start.String())
	span.Set("end", qb.End.String())
	span.Set("step", qb.Step.String())
	tables := promql.NewTables()
	seriesNum := 0
	pointsNum := 0

	decodeFunc := metadata.GetFieldFormat(ctx).DecodeFunc()

	switch v := res.(type) {
	case promPromql.Matrix:
		for index, series := range v {
			tables.Add(promql.NewTable(index, series, decodeFunc))
			seriesNum++
			pointsNum += len(series.Points)
		}
	case promPromql.Vector:
		for index, series := range v {
			tables.Add(promql.NewTableWithSample(index, series, decodeFunc))
			seriesNum++
			pointsNum++
		}
	default:
		err = fmt.Errorf("data type wrong: %T", v)
		return nil, err
	}

	span.Set("resp-series-num", seriesNum)
	span.Set("resp-points-num", pointsNum)

	resp.IsPartial = isPartial
	err = resp.Fill(tables)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// hideSystemLabels rewrites a VM-bound expression so the system label does not change its result (query/systemlabel)
// and records on the request whether the result keeps the label, when the expression uses it itself. It does nothing
// for a request that decided the label away (QueryParams.SystemLabelActive, set when its VmExpand was built): the
// switch is off or no table it reads may hold the label, and the expression runs as written, uncounted. vmExpand gives
// the conditions that replace the references (systemlabel.Rewrite).
func hideSystemLabels(ctx context.Context, expr parser.Expr, vmExpand *metadata.VmExpand) parser.Expr {
	params := metadata.GetQueryParams(ctx)
	if !params.SystemLabelActive {
		return expr
	}
	var conditions map[string]string
	if vmExpand != nil {
		conditions = vmExpand.MetricFilterCondition
	}
	expr, res := systemlabel.Rewrite(expr, conditions)
	params.SetKeepSystemLabels(res.Explicit).SetSystemLabelRelabels(res.Relabels)
	if res.Explicit {
		uqMetric.SystemLabelAdd(ctx, uqMetric.SystemLabelExplicit)
	}
	if res.WithoutAdded > 0 {
		uqMetric.SystemLabelAdd(ctx, uqMetric.SystemLabelWithoutAdded)
	}
	if res.IgnoringAdded > 0 {
		uqMetric.SystemLabelAdd(ctx, uqMetric.SystemLabelIgnoringAdded)
	}
	return expr
}

// systemLabelsSpanMetrics marks the request when a reference's VM condition can select more than one metric: series of
// two metrics can meet once a function drops the name, so the result path must not merge them as one entity.
func systemLabelsSpanMetrics(ctx context.Context, vmExpand *metadata.VmExpand) {
	if !metadata.GetQueryParams(ctx).SystemLabelActive || vmExpand == nil || !systemlabel.SpansMetrics(vmExpand.MetricFilterCondition) {
		return
	}
	metadata.GetQueryParams(ctx).SetSystemLabelRelabels(true)
}
