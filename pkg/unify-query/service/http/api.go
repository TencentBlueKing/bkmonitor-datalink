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
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	ants "github.com/panjf2000/ants/v2"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/spf13/cast"
	"github.com/spf13/viper"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	tsdbService "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/prometheus"
)

func effectiveTagValuesLimit(requestLimit, maxSize int) int {
	// tag_values 的缺省、非正数和超限请求统一收敛到服务端安全上限。
	if maxSize <= 0 {
		return requestLimit
	}
	if requestLimit <= 0 || requestLimit > maxSize {
		return maxSize
	}
	return requestLimit
}

func configuredTagValuesLimit(requestLimit int) int {
	maxSize := tsdbService.EsMaxSize
	if maxSize <= 0 {
		maxSize = viper.GetInt(tsdbService.EsMaxSizeConfigPath)
	}
	return effectiveTagValuesLimit(requestLimit, maxSize)
}

func sortAndLimitStrings(values []string, limit int) []string {
	sort.Strings(values)
	if limit > 0 && len(values) > limit {
		return values[:limit]
	}
	return values
}

// HandlerFieldKeys
// @Summary  info field keys
// @ID       info_field_keys
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{array}  []string
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/field_keys [post]
func HandlerFieldKeys(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-filed-keys")
	defer span.End(&err)

	params, err := readInfoParams(ctx, c, rejectTsDBMap)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	queryRef, err := infoParamsToQueryRefWithAPI(ctx, requestAPIPath(c), params)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		limitErr error
		lbl      = set.New[string]()
	)

	qb := metadata.GetQueryParams(ctx)
	queryRef.Range("", func(qry *metadata.Query) {
		wg.Add(1)
		_ = p.Submit(func() {
			defer wg.Done()
			instance := prometheus.GetTsDbInstance(ctx, qry)
			if instance == nil {
				return
			}

			res, qErr := instance.QueryLabelValues(ctx, qry, labels.MetricName, qb.Start, qb.End)
			if qErr != nil {
				captureQueryLimitError(&errMu, &limitErr, qErr)
				return
			}
			lbl.Add(res...)
		})
	})

	wg.Wait()
	if limitErr != nil {
		err = limitErr
		resp.failed(ctx, limitErr)
		return
	}

	data := lbl.ToArray()
	sort.Strings(data)

	resp.success(ctx, data)
}

// HandlerTagKeys
// @Summary  info tag keys
// @ID       info_tag_keys
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{array}   []string
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/tag_keys [post]
func HandlerTagKeys(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-tag-keys")
	defer span.End(&err)

	params, err := readInfoParams(ctx, c, rejectTsDBMap)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	queryRef, err := infoParamsToQueryRefWithAPI(ctx, requestAPIPath(c), params)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		limitErr error
		lbl      = set.New[string]()
	)

	qb := metadata.GetQueryParams(ctx)
	queryRef.Range("", func(qry *metadata.Query) {
		wg.Add(1)
		_ = p.Submit(func() {
			defer wg.Done()
			instance := prometheus.GetTsDbInstance(ctx, qry)
			if instance == nil {
				return
			}

			res, qErr := instance.QueryLabelNames(ctx, qry, qb.Start, qb.End)
			if qErr != nil {
				captureQueryLimitError(&errMu, &limitErr, qErr)
				return
			}
			lbl.Add(res...)
		})
	})
	wg.Wait()
	if limitErr != nil {
		err = limitErr
		resp.failed(ctx, limitErr)
		return
	}

	data := lbl.ToArray()
	sort.Strings(data)

	resp.success(ctx, data)
}

// HandlerTagValues
// @Summary  info tag values
// @ID       info_tag_values
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{object}  TagValuesData
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/tag_values [post]
func HandlerTagValues(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-tag-values")
	defer span.End(&err)

	params, err := readInfoParams(ctx, c, rejectTsDBMap)
	if err != nil {
		resp.failed(ctx, err)
		return
	}
	// 先统一有效 limit，确保每个子查询和最终合并结果使用同一上限。
	effectiveLimit := configuredTagValuesLimit(params.Limit)
	params.Limit = effectiveLimit

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)
	span.Set("effective-limit", effectiveLimit)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	queryRef, err := infoParamsToQueryRefWithAPI(ctx, requestAPIPath(c), params)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		limitErr error
		data     = TagValuesData{
			Values: make(map[string][]string),
		}

		lblMap sync.Map
	)

	qb := metadata.GetQueryParams(ctx)
	left := qb.End.Sub(qb.Start)
	span.Set("left", left)

	for _, name := range params.Keys {
		lbl, _ := lblMap.LoadOrStore(name, set.New[string]())
		queryRef.Range("", func(qry *metadata.Query) {
			wg.Add(1)
			name := name
			lbl := lbl

			_ = p.Submit(func() {
				defer wg.Done()

				instance := prometheus.GetTsDbInstance(ctx, qry)
				if instance == nil {
					return
				}

				res, queryErr := instance.QueryLabelValues(ctx, qry, name, qb.Start, qb.End)
				if queryErr != nil {
					captureQueryLimitError(&errMu, &limitErr, queryErr)
					return
				}

				span.Set("result-size", len(res))
				lbl.(*set.Set[string]).Add(res...)
			})
		})
	}
	wg.Wait()
	if limitErr != nil {
		err = limitErr
		resp.failed(ctx, limitErr)
		return
	}

	lblMap.Range(func(key, value any) bool {
		name := key.(string)
		lb := value.(*set.Set[string])

		// 多路由结果合并后可能超过单路由 terms.size，需要再次截断。
		data.Values[name] = sortAndLimitStrings(lb.ToArray(), effectiveLimit)
		return true
	})

	data.TraceID = span.TraceID()
	resp.success(ctx, data)
}

// HandlerTimeSeries
// @Summary  info time series
// @ID       info_time_series
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{object}  SeriesDataList
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/time_series [post]
func HandlerTimeSeries(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-time-series")
	defer span.End(&err)

	params, err := readInfoParams(ctx, c, ignoreTsDBMap)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	data := &InfoData{}
	data.Tables = make([]*TablesItem, 0)

	resp.success(ctx, data)
}

// HandlerSeries
// @Summary  info series
// @ID       info_series
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{object}  SeriesDataList
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/series [post]
func HandlerSeries(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-series")
	defer span.End(&err)

	params, err := readInfoParams(ctx, c, rejectTsDBMap)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	queryRef, err := infoParamsToQueryRefWithAPI(ctx, requestAPIPath(c), params)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		errMu    sync.Mutex
		limitErr error
		data     = &SeriesData{
			Measurement: "",
			Keys:        make([]string, 0),
			Series:      make([][]string, 0),
		}

		keySet    = set.New[string]()
		seriesSet = set.New[string]()

		paramsSet = set.New[string]()
		// 指定 keys 时列固定为指定的 keys，最后去掉所有行都没有的列
		presentSet = set.New[string]()
	)

	for _, k := range params.Keys {
		paramsSet.Add(k)
	}
	if paramsSet.Size() > 0 {
		data.Keys = paramsSet.ToArray()
		sort.Strings(data.Keys)
	}

	qb := metadata.GetQueryParams(ctx)

	queryRef.Range("", func(qry *metadata.Query) {
		wg.Add(1)
		_ = p.Submit(func() {
			defer wg.Done()

			seriesQuery := *qry
			mu.Lock()
			full := params.Limit > 0 && len(data.Series) > params.Limit
			mu.Unlock()
			if full {
				return
			}

			// 将用户指定的 keys 传递给 query.Source，让底层存储只查询指定字段
			if len(params.Keys) > 0 {
				seriesQuery.Source = params.Keys
			}

			instance := prometheus.GetTsDbInstance(ctx, &seriesQuery)
			if instance == nil {
				return
			}

			res, qErr := instance.QuerySeries(ctx, &seriesQuery, qb.Start, qb.End)
			if qErr != nil {
				captureQueryLimitError(&errMu, &limitErr, qErr)
				return
			}

			mu.Lock()
			defer mu.Unlock()
			for _, r := range res {
				// 首先获取 series key，为了避免数据冲突，只获取一次
				if keySet.Size() == 0 {
					for k := range r {
						if k == labels.MetricName {
							data.Measurement = r[k]
						}

						if paramsSet.Size() == 0 || paramsSet.Existed(k) {
							keySet.Add(k)
						}
					}

					if paramsSet.Size() == 0 {
						data.Keys = keySet.ToArray()
						sort.Strings(data.Keys)
					}
				}

				var (
					series = make([]string, 0, len(data.Keys))
					buf    = strings.Builder{}
				)
				for _, k := range data.Keys {
					v, ok := r[k]
					if ok {
						presentSet.Add(k)
					}
					series = append(series, v)
					// 带长度前缀，避免 ["a", "bc"] 与 ["ab", "c"] 拼成同一个 key
					buf.WriteString(strconv.Itoa(len(v)))
					buf.WriteByte(':')
					buf.WriteString(v)
				}

				if !seriesSet.Existed(buf.String()) {
					seriesSet.Add(buf.String())
					data.Series = append(data.Series, series)
				}

			}
		})
	})

	wg.Wait()
	if limitErr != nil {
		err = limitErr
		resp.failed(ctx, limitErr)
		return
	}
	if paramsSet.Size() > 0 {
		keep := make([]bool, len(data.Keys))
		for i, k := range data.Keys {
			keep[i] = presentSet.Existed(k)
		}
		data.Keys = filterByIndex(data.Keys, keep)
		for i, series := range data.Series {
			data.Series[i] = filterByIndex(series, keep)
		}
	}
	data.TraceID = span.TraceID()

	resp.success(ctx, data)
}

func filterByIndex(s []string, keep []bool) []string {
	out := make([]string, 0, len(s))
	for i, v := range s {
		if keep[i] {
			out = append(out, v)
		}
	}
	return out
}

// HandlerLabelValues
// @Summary  info label values
// @ID       info_label_values
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{array}   []string
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/label/{label_name}/values [get]
func HandlerLabelValues(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}

		data = TagValuesData{
			Values: make(map[string][]string),
		}

		queryLimit int

		err error
	)

	ctx, span := trace.NewSpan(ctx, "label-values-handler")
	defer func() {
		span.End(&err)
		if err != nil {
			resp.failed(ctx, err)
		}
	}()

	labelName := c.Param("label_name")
	labelName = metadata.GetFieldFormat(ctx).DecodeFunc()(labelName)
	start := c.Query("start")
	end := c.Query("end")
	matches := c.QueryArray("match[]")
	limit := c.Query("limit")
	if limit == "" {
		queryLimit = viper.GetInt(LabelValuesDefaultLimitConfigPath)
	} else {
		queryLimit, err = cast.ToIntE(limit)
		if err != nil {
			return
		}
	}
	queryLimit = configuredTagValuesLimit(queryLimit)

	span.Set("request-start", start)
	span.Set("request-end", end)
	span.Set("request-label-name", labelName)
	span.Set("request-matches", matches)

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header),
	).Info(ctx)

	if len(matches) != 1 {
		err = fmt.Errorf("match[] 参数只支持 1 个, %+v", matches)
		return
	}

	query, err := promQLToStruct(ctx, &structured.QueryPromQL{
		PromQL: matches[0],
		Start:  start,
		End:    end,
	})
	if err != nil {
		return
	}
	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), query); err != nil {
		return
	}

	instance, stmt, _, err := queryTsToInstanceAndStmt(ctx, query)
	if err != nil {
		return
	}

	matcher, err := parser.ParseMetricSelector(stmt)
	if err != nil {
		return
	}

	qb := metadata.GetQueryParams(ctx)
	result, err := instance.DirectLabelValues(ctx, labelName, qb.Start, qb.End, queryLimit, matcher...)
	if err != nil {
		return
	}

	span.Set("result-num", len(result))
	data.Values[labelName] = result
	data.TraceID = span.TraceID()

	resp.success(ctx, data)
	return
}

// HandlerFieldMap
// @Summary  info field map
// @ID       info_field_map
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      Params 		  			true   "json data"
// @Success  200                   	{object}  SeriesDataList
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/info/field_map [post]
func HandlerFieldMap(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}
		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-field-map")
	defer func() {
		span.End(&err)
		if err != nil {
			resp.failed(ctx, err)
		}
	}()

	params, err := readInfoParams(ctx, c, allowTsDBMap)
	if err != nil {
		return
	}

	paramsStr, _ := json.Marshal(params)
	paramsLogStr := log.Truncate(paramsStr)
	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	span.Set("request-data", paramsLogStr)

	metadata.NewMessage(
		metadata.MsgQueryInfo,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), paramsLogStr,
	).Info(ctx)

	queryRef, err := infoParamsToQueryRefWithAPI(ctx, requestAPIPath(c), params)
	if err != nil {
		return
	}

	p, _ := ants.NewPool(QueryMaxRouting, ants.WithPanicHandler(metric.PanicHandler(ctx, metric.PanicSiteQueryWorker)))
	defer p.Release()

	var (
		wg       sync.WaitGroup
		lock     sync.Mutex
		errMu    sync.Mutex
		limitErr error
		dataMap  = make(metadata.FieldsMap)
		keys     []string
	)

	qb := metadata.GetQueryParams(ctx)
	queryRef.Range("", func(qry *metadata.Query) {
		wg.Add(1)
		err = p.Submit(func() {
			defer wg.Done()

			instance := prometheus.GetTsDbInstance(ctx, qry)
			if instance == nil {
				return
			}

			res, qErr := instance.QueryFieldMap(ctx, qry, qb.Start, qb.End)
			if qErr != nil {
				captureQueryLimitError(&errMu, &limitErr, qErr)
				_ = metadata.NewMessage(
					metadata.MsgQueryInfo,
					"查询字段列表接口报错",
				).Error(ctx, qErr)
				return
			}

			for k, v := range res {
				if v.SearchOnly {
					continue
				}
				lock.Lock()
				if _, ok := dataMap[k]; !ok {
					keys = append(keys, k)
					dataMap[k] = v
				}
				lock.Unlock()
			}
		})
		if err != nil {
			wg.Done()
		}
	})
	wg.Wait()
	if limitErr != nil {
		err = limitErr
		return
	}

	sort.Strings(keys)

	span.Set("keys", keys)

	data := make([]metadata.FieldOption, 0, len(dataMap))
	for _, k := range keys {
		if v, ok := dataMap[k]; ok && v.FieldType != "" {
			data = append(data, dataMap[k])
		}
	}

	resp.success(ctx, &DataResponse{
		Data:    data,
		TraceID: span.TraceID(),
	})
}

func captureQueryLimitError(mu *sync.Mutex, dst *error, qErr error) {
	if _, ok := metadata.IsQueryLimitError(qErr); !ok {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if *dst == nil {
		*dst = qErr
	}
}

func infoParamsToQueryRef(ctx context.Context, params *Params) (metadata.QueryReference, error) {
	return infoParamsToQueryRefWithAPI(ctx, "/query/ts/info", params)
}

func infoParamsToQueryRefWithAPI(ctx context.Context, apiPath string, params *Params) (queryRef metadata.QueryReference, err error) {
	user := metadata.GetUser(ctx)

	queryTs := &structured.QueryTs{
		TsDBMap:  params.TsDBMap,
		SpaceUid: user.SpaceUID,
		QueryList: []*structured.Query{
			{
				DataSource:        params.DataSource,
				TableID:           params.TableID,
				FieldName:         params.Metric,
				IsRegexp:          params.IsRegexp,
				Conditions:        params.Conditions,
				QueryString:       params.QueryString,
				TableIDConditions: params.TableIDConditions,
				Limit:             params.Limit,
				ReferenceName:     metadata.DefaultReferenceName,
			},
		},
		MetricMerge: metadata.DefaultReferenceName,
		Start:       params.Start,
		End:         params.End,
		Timezone:    params.Timezone,
	}

	if err = validateQueryTsGuardrail(ctx, apiPath, queryTs); err != nil {
		return nil, err
	}

	queryRef, err = queryTs.ToQueryReference(ctx)
	if err != nil {
		return queryRef, err
	}
	metric.QueryRequestRTFanoutObserve(ctx, apiPath, user.Source, queryRef.Count())
	// 与 query/raw、raw_with_scroll 一致：db/dbs 都为空的 ES 结果表没有可读的索引，跳过并告警，
	// 不让同一 data_label 下的其他结果表因它报错。
	return excludeElasticsearchIndexPrefixMissingQueries(ctx, queryRef, metadata.MsgQueryInfo, nil), nil
}
