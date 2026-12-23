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
	"fmt"
	"time"
	"unsafe"

	"github.com/gin-gonic/gin"

	influxdbRouter "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// HandlerPromQLToStruct
// @Summary  promql to struct
// @ID       transform_promql_to_struct
// @Produce  json
// @Param    traceparent            header    string                          false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                          false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                          false  "空间UID" default(bkcc__2)
// @Param    data                  	body      structured.QueryPromQL  		  true   "json data"
// @Success  200                   	{object}  structured.QueryTs
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/promql_to_struct [post]
func HandlerPromQLToStruct(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}

		err error
	)

	// 这里开始context就使用trace生成的了
	ctx, span := trace.NewSpan(ctx, "handle-promql-to-struct")
	defer span.End(&err)

	// 解析请求 body
	promQL := &structured.QueryPromQL{}
	err = json.NewDecoder(c.Request.Body).Decode(promQL)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgTransformPromQL,
			"json 格式解析异常",
		).Error(ctx, err))
		return
	}

	promQLStr, _ := json.Marshal(promQL)
	span.Set("promql-body", string(promQLStr))

	query, err := promQLToStruct(ctx, promQL)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgTransformPromQL,
			"转换查询结构异常",
		).Error(ctx, err))
		return
	}

	queryStr, _ := json.Marshal(query)
	span.Set("query-body", string(queryStr))

	resp.success(ctx, gin.H{"data": query})
}

// HandlerStructToPromQL
// @Summary  query struct to promql
// @ID       transform_struct_to_promql
// @Produce  json
// @Param    traceparent            header    string                          false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                          false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                          false  "空间UID" default(bkcc__2)
// @Param    data                  	body      structured.QueryTs  			  true   "json data"
// @Success  200                   	{object}  structured.QueryPromQL
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/struct_to_promql [post]
func HandlerStructToPromQL(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &response{
			c: c,
		}

		err error
	)

	// 这里开始context就使用trace生成的了
	ctx, span := trace.NewSpan(ctx, "handle-struct-to-promql")
	defer span.End(&err)

	// 解析请求 body
	query, err := readQueryTs(ctx, c, ignoreTsDBMap, json.NewDecoder(c.Request.Body))
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgTransformTs,
			"json 格式解析异常",
		).Error(ctx, err))
		return
	}
	queryStr, _ := json.Marshal(query)
	span.Set("query-body", string(queryStr))

	promQL, err := structToPromQL(ctx, query)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgTransformTs,
			"转换查询结构异常",
		).Error(ctx, err))
		return
	}

	promQLStr, _ := json.Marshal(promQL)
	span.Set("promql-body", string(promQLStr))

	resp.success(ctx, promQL)
}

// HandlerQueryExemplar 查询时序 exemplar 数据
// @Summary  query monitor by ts exemplar
// @ID       query_ts_exemplar
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                   body      structured.QueryTs  			true   "json data"
// @Success  200                    {object}  PromData
// @Failure  400                    {object}  ErrResponse
// @Router   /query/ts/exemplar [post]
func HandlerQueryExemplar(c *gin.Context) {
	var (
		ctx = c.Request.Context()

		resp = &response{
			c: c,
		}
		user = metadata.GetUser(ctx)

		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-query-exemplar")
	defer span.End(&err)

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-tenant-id", user.TenantID)

	// 解析请求 body
	query, err := readBoundedQueryTs(ctx, c, rejectTsDBMap, false)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryExemplar,
			"请求体无效",
		).Error(ctx, err))
		return
	}

	// metadata 中的 spaceUid 是从 header 头信息中获取
	if user.SpaceUID != "" {
		query.SpaceUid = user.SpaceUID
	}
	queryStr, _ := json.Marshal(query)
	queryLogStr := log.Truncate(queryStr)
	span.Set("query-body", queryLogStr)
	span.Set("query-body-size", len(queryStr))

	metadata.NewMessage(
		metadata.MsgQueryExemplar,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), queryLogStr,
	).Info(ctx)

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), query); err != nil {
		resp.failed(ctx, err)
		return
	}

	if err = validateQueryTsDataSource(query); err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryExemplar,
			"查询参数校验异常",
		).Error(ctx, err))
		return
	}

	res, err := queryExemplar(ctx, query)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgHandlerAPI,
			"查询异常",
		).Error(ctx, err))
		return
	}

	span.Set("resp-size", fmt.Sprint(unsafe.Sizeof(res)))
	resp.success(ctx, res)
}

// HandlerQueryRaw
// @Summary query monitor by raw data
// @ID query_raw
// @Produce json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      structured.QueryTs  			true   "json data"
// @Success  200                   	{object}  ListData
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/raw [post]
func HandlerQueryRaw(c *gin.Context) {
	var (
		ctx      = c.Request.Context()
		resp     = &response{c: c}
		user     = metadata.GetUser(ctx)
		err      error
		span     *trace.Span
		listData ListData
	)

	ctx, span = trace.NewSpan(ctx, "handler-query-raw")
	defer func() {
		span.End(&err)
	}()

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-tenant-id", user.TenantID)
	span.Set("query-space-uid", user.SpaceUID)

	// 解析请求 body
	queryTs, err := readBoundedQueryTs(ctx, c, rejectTsDBMap, true)
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	// metadata 中的 spaceUid 是从 header 头信息中获取
	if user.SpaceUID != "" {
		queryTs.SpaceUid = user.SpaceUID
	}

	queryStr, _ := json.Marshal(queryTs)
	span.Set("query-body", log.Truncate(queryStr))
	span.Set("query-body-size", len(queryStr))

	listData.TraceID = span.TraceID()

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), queryTs); err != nil {
		resp.failed(ctx, err)
		return
	}

	if err = validateQueryTsDataSource(queryTs); err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryRaw,
			"查询参数校验异常",
		).Error(ctx, err))
		return
	}
	if err = validateQueryTsRawOptions(queryTs); err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryRaw,
			"查询参数校验异常",
		).Error(ctx, err))
		return
	}

	var routeInfo []metadata.RouteInfo
	listData.Total, listData.List, listData.ResultTableOptions, routeInfo, err = queryRawWithInstance(ctx, queryTs)
	if err != nil {
		resp.failed(ctx, err)
		return
	}
	if err = requireExactTotalAttestation(queryTs, routeInfo); err != nil {
		resp.failed(ctx, err)
		return
	}

	// 避免空切片被解析成 null 的问题
	if listData.List == nil {
		listData.List = make([]map[string]any, 0)
	}
	if listData.ResultTableOptions == nil {
		listData.ResultTableOptions = make(metadata.ResultTableOptions)
	}
	listData.ResultTableID = resultTableIDFromRouteInfo(routeInfo)
	listData.TotalExact = exactTotalAttested(queryTs, routeInfo)

	listData.Status = metadata.GetStatus(ctx)
	resp.success(ctx, listData)
}

// exactTotalRequested reports whether any query of the request opted into an exact ES total.
func exactTotalRequested(request *structured.QueryTs) bool {
	if request == nil {
		return false
	}
	for _, item := range request.QueryList {
		if item != nil && item.ExactTotal {
			return true
		}
	}
	return false
}

// exactTotalAttested reports whether the returned total can be marked exact: one plain raw ES query that asked for it,
// every resolved route on Elasticsearch, and nothing (merge, aggregation, SQL, scroll, collapse) that changes what the
// total counts.
func exactTotalAttested(request *structured.QueryTs, routes []metadata.RouteInfo) bool {
	if request == nil || len(request.QueryList) != 1 || request.QueryList[0] == nil ||
		!request.QueryList[0].ExactTotal || request.IsESBatch || len(routes) == 0 ||
		request.MetricMerge != "" || request.ResponseContract != "" || len(request.OutputList) != 0 {
		return false
	}
	item := request.QueryList[0]
	if item.Collapse != nil || len(item.AggregateMethodList) != 0 || item.SQL != "" || item.Scroll != "" {
		return false
	}
	for _, route := range routes {
		if route.StorageType != metadata.ElasticsearchStorageType {
			return false
		}
	}
	return true
}

// requireExactTotalAttestation fails a request that asked for an exact total it cannot be given, instead of returning
// an unmarked total that looks exact.
func requireExactTotalAttestation(request *structured.QueryTs, routes []metadata.RouteInfo) error {
	if exactTotalRequested(request) && !exactTotalAttested(request, routes) {
		return fmt.Errorf("ES exact total request requires one non-aggregated ES raw branch")
	}
	return nil
}

// HandlerQueryRawWithScroll
// @Summary query monitor by raw data with scroll
// @ID query_raw_with_scroll
// @Produce json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      structured.QueryTs  			true   "json data"
// @Success  200                   	{object}  ListData
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/raw_with_scroll [post]
func HandlerQueryRawWithScroll(c *gin.Context) {
	var (
		ctx      = c.Request.Context()
		resp     = &response{c: c}
		user     = metadata.GetUser(ctx)
		err      error
		span     *trace.Span
		listData ListData
		session  *redis.ScrollSession
	)

	ctx, span = trace.NewSpan(ctx, "handler-query-raw-with-scroll")
	defer func() {
		if err != nil {
			resp.failed(ctx, metadata.NewMessage(
				metadata.MsgQueryRawScroll,
				"下载接口异常",
			).Error(ctx, err))
		}

		span.End(&err)
	}()

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-tenant-id", user.TenantID)
	span.Set("query-space-uid", user.SpaceUID)

	queryTs, err := readBoundedQueryTs(ctx, c, rejectTsDBMap, true)
	if err != nil {
		return
	}

	if user.SpaceUID != "" {
		queryTs.SpaceUid = user.SpaceUID
	}

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), queryTs); err != nil {
		return
	}

	if err = validateQueryTsDataSource(queryTs); err != nil {
		return
	}
	// 选表在滚动会话建好之后才发生（queryRawWithScroll），畸形的表标签条件要在碰 Redis 会话之前报错。
	if err = queryTs.ValidateTableIDConditions(ctx); err != nil {
		return
	}
	if queryTs.IsSearchAfter {
		err = fmt.Errorf("is_search_after is not supported by query_raw_with_scroll")
		return
	}
	if exactTotalRequested(queryTs) {
		// a scrolled total is summed page by page and across routes; it cannot be attested as exact
		err = fmt.Errorf("exact_total is not supported by query_raw_with_scroll")
		return
	}
	if queryTs.AllowPartialESResults {
		err = fmt.Errorf("allow_partial_es_results is not supported by query_raw_with_scroll")
		return
	}

	if queryTs.Scroll == "" {
		queryTs.Scroll = ScrollWindowTimeout
	}
	if queryTs.Limit == 0 {
		queryTs.Limit = ScrollSliceLimit
	}

	// 把是否清理的标记位提取出来，避免后续生成的 key 不一致
	clearCache := queryTs.ClearCache
	queryTs.ClearCache = false
	queryByte, _ := json.Marshal(queryTs)
	queryStr := string(queryByte)
	queryStrWithUserName := scrollSessionKey(user, queryStr)
	// 新后端与原会话隔离，默认 false 保持已有会话标识。
	if metadata.GetQueryFlags(ctx).DorisDirectQuery {
		queryStrWithUserName += ":doris_direct_query=true"
	}
	session, err = redis.GetOrCreateScrollSession(ctx, queryStrWithUserName, ScrollWindowTimeout, ScrollSessionLockTimeout, queryTs.SliceMax, queryTs.Limit)
	if err != nil {
		return
	}

	span.Set("query-body", log.Truncate(queryStr))
	span.Set("query-body-size", len(queryStr))

	if clearCache {
		span.Set("clear-cache", "true")
		err = session.Reset(ctx)
		if err != nil {
			return
		}
	}

	sessionStr, _ := json.Marshal(session)
	span.Set("session-object", sessionStr)

	span.Set("session-lock-key", queryStrWithUserName)
	listData.TraceID = span.TraceID()
	var routeInfo []metadata.RouteInfo
	listData.Total, listData.List, listData.ResultTableOptions, routeInfo, listData.Done, err = queryRawWithScroll(ctx, queryTs, session)
	if err != nil {
		return
	}

	// 避免空切片被解析成 null 的问题
	if listData.List == nil {
		listData.List = make([]map[string]any, 0)
	}
	if listData.ResultTableOptions == nil {
		listData.ResultTableOptions = make(metadata.ResultTableOptions)
	}
	listData.ResultTableID = resultTableIDFromRouteInfo(routeInfo)
	listData.Status = metadata.GetStatus(ctx)
	resp.success(ctx, listData)
}

// HandlerQueryTs
// @Summary  query monitor by ts
// @ID       query_ts
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      structured.QueryTs  			true   "json data"
// @Success  200                   	{object}  QueryTsResponse  "未指定 response_contract 时返回 legacy PromData；named_outputs/v1 返回命名多输出"
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts [post]
func HandlerQueryTs(c *gin.Context) {
	var (
		ctx = c.Request.Context()

		resp = &response{
			c: c,
		}
		user = metadata.GetUser(ctx)

		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-query-ts")
	defer span.End(&err)

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-tenant-id", user.TenantID)

	// 解析请求 body
	query, err := readBoundedQueryTs(ctx, c, rejectTsDBMap, false)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryTs,
			"请求体无效",
		).Error(ctx, err))
		return
	}

	// metadata 中的 spaceUid 是从 header 头信息中获取，header 如果有的话，覆盖参数里的
	if user.SpaceUID != "" {
		query.SpaceUid = user.SpaceUID
	}
	ctx = setQueryIdentity(ctx, span, queryTsIdentity(query))
	queryStr, _ := json.Marshal(query)
	queryLogStr := log.Truncate(queryStr)
	span.Set("query-body", queryLogStr)
	span.Set("query-body-size", len(queryStr))

	metadata.NewMessage(
		metadata.MsgQueryTs,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), queryLogStr,
	).Info(ctx)

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), query); err != nil {
		resp.failed(ctx, err)
		return
	}

	settings := getNamedOutputSettings()
	namedOutputValidationStart := time.Now()
	if err = query.ValidateNamedOutputs(settings.MaxOutputs); err != nil {
		if query.ResponseContract != "" || query.LegacyOutputRef != "" || len(query.OutputList) > 0 {
			metric.NamedOutputsRequestInc(ctx, metric.NamedOutputsRequestReceived)
			metric.NamedOutputsRequestInc(ctx, metric.NamedOutputsRequestError)
			metric.NamedOutputsRejectInc(ctx, namedOutputsValidationRejectReason(err))
			metric.NamedOutputsDurationObserve(ctx, metric.NamedOutputsRequestError, time.Since(namedOutputValidationStart))
		}
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryTs,
			"命名多输出参数校验异常",
		).Error(ctx, err))
		return
	}

	if err = validateQueryTsDataSource(query); err != nil {
		if query.ResponseContract == structured.NamedOutputsV1 {
			metric.NamedOutputsRequestInc(ctx, metric.NamedOutputsRequestReceived)
			metric.NamedOutputsRequestInc(ctx, metric.NamedOutputsRequestError)
			metric.NamedOutputsRejectInc(ctx, metric.NamedOutputsRejectValidation)
			metric.NamedOutputsDurationObserve(ctx, metric.NamedOutputsRequestError, time.Since(namedOutputValidationStart))
		}
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryTs,
			"查询参数校验异常",
		).Error(ctx, err))
		return
	}

	negotiation := resp.queryTsSharedSchemaNegotiation(query)
	if negotiation.explicit {
		varyAccept(c.Writer.Header())
	}
	if negotiation.reject {
		err = fmt.Errorf("shared schema v1 requires application/json fallback in Accept")
		resp.sharedSchemaNotAcceptable(ctx)
		return
	}

	var res any
	if query.ResponseContract == structured.NamedOutputsV1 {
		res, err = queryTsNamedOutputs(ctx, query)
	} else {
		res, err = queryTsWithPromEngine(ctx, query)
	}
	if err != nil {
		resp.failed(ctx, err)
		return
	}

	span.Set("resp-size", fmt.Sprint(unsafe.Sizeof(res)))

	if negotiation.selected {
		if data, ok := res.(*PromData); ok {
			err = resp.sharedSchemaSuccess(ctx, data)
			return
		}
	}
	resp.success(ctx, res)
}

// HandlerQueryPromQL
// @Summary  query monitor by promql
// @ID       query_promql
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      structured.QueryPromQL  		true   "json data"
// @Success  200                   	{object}  QueryTsResponse
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/ts/promql [post]
func HandlerQueryPromQL(c *gin.Context) {
	var (
		ctx = c.Request.Context()

		resp = &response{
			c: c,
		}
		user = metadata.GetUser(ctx)

		err error
	)

	ctx, span := trace.NewSpan(ctx, "handler-query-promql")
	defer span.End(&err)

	span.Set("headers", c.Request.Header)
	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-tenant-id", user.TenantID)

	// 解析请求 body
	queryPromQL, err := readBoundedQueryPromQL(ctx, c)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgParserPromQL,
			"json 格式解析异常",
		).Error(ctx, err))
		return
	}
	identity := queryPromQLIdentity(queryPromQL)
	ctx = setQueryIdentity(ctx, span, identity)

	queryStr, _ := json.Marshal(queryPromQL)
	queryLogStr := log.Truncate(queryStr)
	span.Set("query-body", queryLogStr)
	span.Set("query-body-size", len(queryStr))
	span.Set("query-promql", log.Truncate(queryPromQL.PromQL))

	metadata.NewMessage(
		metadata.MsgParserPromQL,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), queryLogStr,
	).Info(ctx)

	if queryPromQL.PromQL == "" {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryPromQL,
			"查询语句不能为空",
		).Error(ctx, err))
		return
	}
	if queryPromQL.ResponseContract != "" || queryPromQL.LegacyOutputRef != "" || len(queryPromQL.OutputList) > 0 {
		res, queryErr := queryPromQLNamedOutputs(ctx, queryPromQL)
		if queryErr != nil {
			resp.failed(ctx, queryErr)
			return
		}
		resp.success(ctx, res)
		return
	}

	// promql to struct
	query, err := promQLToStruct(ctx, queryPromQL)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgParserPromQL,
			"PromQL 语法解析异常",
		).Error(ctx, err))
		return
	}
	if identity != nil {
		identity.Metrics, identity.Tables = queryTsTargets(query)
		setQueryTargets(span, identity)
	}

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), query); err != nil {
		resp.failed(ctx, err)
		return
	}

	res, err := queryTsWithPromEngine(ctx, query)
	if err != nil {
		resp.failed(ctx, err)
		return
	}
	resp.success(ctx, res)
}

// HandlerQueryReference
// @Summary  query monitor by reference
// @ID       query_reference
// @Produce  json
// @Param    traceparent            header    string                        false  "TraceID" default(00-3967ac0f1648bf0216b27631730d7eb9-8e3c31d5109e78dd-01)
// @Param    Bk-Query-Source   		header    string                        false  "来源" default(username:goodman)
// @Param    X-Bk-Scope-Space-Uid   header    string                        false  "空间UID" default(bkcc__2)
// @Param	 X-Bk-Scope-Skip-Space  header	  string						false  "是否跳过空间验证" default()
// @Param    data                  	body      structured.QueryTs  			true   "json data"
// @Success  200                   	{object}  PromData
// @Failure  400                   	{object}  ErrResponse
// @Router   /query/reference [post]
func HandlerQueryReference(c *gin.Context) {
	var (
		ctx = c.Request.Context()

		resp = &response{
			c: c,
		}
		user = metadata.GetUser(ctx)
		err  error
	)

	ctx, span := trace.NewSpan(ctx, "handler-query-reference")
	defer span.End(&err)

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)

	span.Set("query-source", user.Key)
	setQueryStrategy(span, c.Request.Header)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-tenant-id", user.TenantID)

	// 解析请求 body
	query, err := readBoundedQueryTs(ctx, c, rejectTsDBMap, false)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryReference,
			"请求体无效",
		).Error(ctx, err))
		return
	}

	// metadata 中的 spaceUid 是从 header 头信息中获取
	if user.SpaceUID != "" {
		query.SpaceUid = user.SpaceUID
	}
	ctx = setQueryIdentity(ctx, span, queryTsIdentity(query))

	queryStr, _ := json.Marshal(query)
	queryLogStr := log.Truncate(queryStr)
	span.Set("query-body", queryLogStr)
	span.Set("query-body-size", len(queryStr))

	metadata.NewMessage(
		metadata.MsgQueryReference,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), queryLogStr,
	).Info(ctx)

	if err = validateQueryTsGuardrail(ctx, requestAPIPath(c), query); err != nil {
		resp.failed(ctx, err)
		return
	}

	if err = validateQueryTsDataSource(query); err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryReference,
			"查询参数校验异常",
		).Error(ctx, err))
		return
	}

	res, err := queryReferenceWithPromEngine(ctx, query)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryReference,
			"查询异常",
		).Error(ctx, err))
		return
	}
	if res != nil {
		span.Set("resp-table-length", len(res.Tables))
		span.Set("resp-size", fmt.Sprint(unsafe.Sizeof(res)))
	}

	resp.success(ctx, res)
}

// HandleInfluxDBPrint  打印 InfluxDB 路由信息
func HandleInfluxDBPrint(c *gin.Context) {
	ctx := c.Request.Context()
	refresh := c.Query("refresh")

	res := influxdbRouter.GetInfluxDBRouter().Print(ctx, refresh != "")
	c.String(200, res)
}

func HandlerQueryTsClusterMetrics(c *gin.Context) {
	var (
		ctx = c.Request.Context()

		resp = &response{c: c}

		err error
	)
	ctx, span := trace.NewSpan(ctx, "handler-query-ts-cluster-metrics")
	defer span.End(&err)

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	query, err := readQueryTs(ctx, c, ignoreTsDBMap, json.NewDecoder(c.Request.Body))
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryClusterMetrics,
			"json 格式解析异常",
		).Error(ctx, err))
		return
	}
	queryStr, _ := json.Marshal(query)

	metadata.NewMessage(
		metadata.MsgQueryClusterMetrics,
		"%s, header: %+v, data: %+v",
		c.Request.URL.String(), trace.RedactHeaders(c.Request.Header), string(queryStr),
	).Info(ctx)

	span.Set("query-body", string(queryStr))
	res, err := QueryTsClusterMetrics(ctx, query)
	if err != nil {
		resp.failed(ctx, metadata.NewMessage(
			metadata.MsgQueryClusterMetrics,
			"查询异常",
		).Error(ctx, err))
		return
	}
	resp.success(ctx, res)
}

// validateQueryTsDataSource 针对 bklog / bkapm 数据源做基础校验：
// 当 data_source 为 bklog 或 bkapm 时，TableID 为空则必须提供有效的 TableIDConditions，其他 data_source 不做处理，保持原流程。
// "有效" 的判定：AllConditions 中至少存在一个 DimensionName 非空的 ConditionField；
// 涵盖 nil、`[]`、`[[]]`、`[[{}]]` 以及所有字段全零值等"空壳"形态，避免此类请求退化为全空间盲扫。
func validateQueryTsDataSource(queryTs *structured.QueryTs) error {
	if queryTs == nil {
		return nil
	}
	for _, q := range queryTs.QueryList {
		if q == nil {
			continue
		}
		ds := q.DataSource
		if ds != structured.BkLog && ds != structured.BkApm {
			continue
		}
		if string(q.TableID) == "" && !hasEffectiveTableIDConditions(q.TableIDConditions) {
			return fmt.Errorf(
				"data_source 为 %q 时，table_id 与 table_id_conditions 不能同时为空（reference_name=%s）",
				ds, q.ReferenceName,
			)
		}
	}
	return nil
}

// validateQueryTsRawPagination validates options that are incompatible with
// the raw SearchAfter execution path. Doris may fall back to per-result-table
// offset pagination when a legacy table has neither __unique_key__ nor the
// composite cursor fields, so from is intentionally validated by the query
// factory after the storage schema is known.
func validateQueryTsRawPagination(queryTs *structured.QueryTs) error {
	if queryTs == nil || !queryTs.IsSearchAfter {
		return nil
	}
	if queryTs.Scroll != "" {
		return fmt.Errorf("is_search_after cannot be combined with scroll")
	}
	return nil
}

func validateQueryTsRawOptions(queryTs *structured.QueryTs) error {
	if err := validateQueryTsRawPagination(queryTs); err != nil {
		return err
	}
	return validatePartialESResults(queryTs)
}

func validatePartialESResults(queryTs *structured.QueryTs) error {
	if queryTs == nil || !queryTs.AllowPartialESResults {
		return nil
	}
	if exactTotalRequested(queryTs) {
		return fmt.Errorf("allow_partial_es_results cannot be combined with exact_total")
	}
	if queryTs.Scroll != "" {
		return fmt.Errorf("allow_partial_es_results cannot be combined with scroll")
	}
	for _, option := range queryTs.ResultTableOptions {
		if option != nil && option.ScrollID != "" {
			return fmt.Errorf("allow_partial_es_results cannot be combined with scroll")
		}
	}
	return nil
}

// hasEffectiveTableIDConditions 判断 table_id_conditions 是否存在可用于匹配结果表 Labels 的条件：
// 只要 AllConditions 中存在一个 DimensionName 非空的 ConditionField，即视为有效（与 MatchResultTableLabels 的匹配前提一致）。
func hasEffectiveTableIDConditions(conds structured.AllConditions) bool {
	for _, group := range conds {
		for _, c := range group {
			if c.DimensionName != "" {
				return true
			}
		}
	}
	return false
}
