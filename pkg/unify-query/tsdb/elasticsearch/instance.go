// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	elastic "github.com/olivere/elastic/v7"
	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/storage"
	"github.com/samber/lo"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/bkapi"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

var _ tsdb.Instance = (*Instance)(nil)

const esIndexMetadataErrorMaxLength = 512

type Instance struct {
	tsdb.DefaultInstance

	ctx context.Context
	wg  sync.WaitGroup

	lock sync.Mutex

	connect Connect

	healthCheck bool

	headers map[string]string
	bkData  *bkapi.BkDataAPI

	timeout time.Duration
	maxSize int
}

type Connect struct {
	Address  string
	UserName string
	Password string
}

func (c Connect) String() string {
	var s strings.Builder
	s.WriteString(c.Address)
	return s.String()
}

type InstanceOption struct {
	Connect Connect

	MaxSize     int
	Timeout     time.Duration
	Headers     map[string]string
	BkData      *bkapi.BkDataAPI
	HealthCheck bool
}

type queryOption struct {
	indexes         []string
	physicalIndexes []string
	start           time.Time
	end             time.Time

	timeZone string

	conn Connect

	query *metadata.Query
}

func cloneAllConditions(conditions metadata.AllConditions) metadata.AllConditions {
	if conditions == nil {
		return nil
	}

	clone := make(metadata.AllConditions, len(conditions))
	for i, group := range conditions {
		clone[i] = make([]metadata.ConditionField, len(group))
		for j, condition := range group {
			clone[i][j] = condition
			if condition.Value != nil {
				clone[i][j].Value = append([]string{}, condition.Value...)
			}
		}
	}

	return clone
}

func NewInstance(ctx context.Context, opt *InstanceOption) (*Instance, error) {
	ins := &Instance{
		ctx:     ctx,
		maxSize: opt.MaxSize,
		connect: opt.Connect,

		headers:     cloneStringMap(opt.Headers),
		bkData:      opt.BkData,
		healthCheck: opt.HealthCheck,
		timeout:     opt.Timeout,
	}

	return ins, nil
}

func (i *Instance) getClient(ctx context.Context, connect Connect, options ...elastic.ClientOptionFunc) (*elastic.Client, error) {
	cliOpts := []elastic.ClientOptionFunc{
		elastic.SetURL(connect.Address),
		elastic.SetSniff(false),
		elastic.SetHealthcheck(i.healthCheck),
	}
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()

	headers := cloneStringMap(i.headers)
	user := *metadata.GetUser(ctx)
	if i.bkData != nil {
		var err error
		_, headers, err = bkapi.QueryAuthForUser(ctx, i.bkData, user, headers)
		if err != nil {
			return nil, err
		}
		headers = bkapi.QueryHeadersForUser(user, headers)
	} else {
		headers = user.Headers(headers)
	}
	if len(headers) > 0 {
		httpHeaders := make(http.Header, len(headers))
		for k, v := range headers {
			httpHeaders[k] = []string{v}
		}
		cliOpts = append(cliOpts, elastic.SetHeaders(httpHeaders))
	}

	if connect.UserName != "" && connect.Password != "" {
		cliOpts = append(
			cliOpts,
			elastic.SetBasicAuth(connect.UserName, connect.Password),
		)
	}

	cliOpts = append(cliOpts, options...)
	return elastic.DialContext(ctx, cliOpts...)
}

func cloneStringMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	cloned := make(map[string]string, len(source))
	for key, value := range source {
		cloned[key] = value
	}
	return cloned
}

func effectiveQuerySize(querySize, maxSize int) int {
	// 聚合查询的 size 受存储侧最大值保护，避免请求值过大或缺省时退化为 ES 默认 10。
	if maxSize <= 0 {
		return querySize
	}
	if querySize <= 0 || querySize > maxSize {
		return maxSize
	}
	return querySize
}

func (i *Instance) Check(ctx context.Context, promql string, start, end time.Time, step time.Duration) string {
	return ""
}

func (i *Instance) checkQuery(query *metadata.Query) error {
	if query == nil {
		return nil
	}

	if query.DB == "" {
		return fmt.Errorf("%s 元数据中 db(ES 索引前缀)为空", query.TableID)
	}
	return nil
}

type esIndexMetadata struct {
	settings        map[string]map[string]any
	mappings        map[string]map[string]any
	physicalIndexes []string
	directQuerySafe map[string]bool
}

func resolveIndexMetadata(ctx context.Context, span *trace.Span, cli *elastic.Client, aliases ...string) (map[string]map[string]any, map[string]map[string]any, []string, error) {
	snapshot, err := resolveIndexMetadataSnapshot(ctx, span, cli, aliases...)
	if err != nil {
		return nil, nil, nil, err
	}
	return snapshot.settings, snapshot.mappings, snapshot.physicalIndexes, nil
}

func resolveIndexMetadataSnapshot(ctx context.Context, span *trace.Span, cli *elastic.Client, aliases ...string) (*esIndexMetadata, error) {
	settings := make(map[string]map[string]any)
	directQuerySafe := make(map[string]bool)
	mappings := make(map[string]map[string]any)

	span.Set("get-indexes", aliases)
	indexStartedAt := time.Now()
	indices, indicesErr := cli.IndexGet(aliases...).Do(ctx)
	span.Set("index-get-duration-ms", float64(time.Since(indexStartedAt))/float64(time.Millisecond))
	span.Set("index-get-fallback", indicesErr != nil)
	if indicesErr != nil {
		indexGetError := truncateString(indicesErr.Error(), esIndexMetadataErrorMaxLength)
		span.Set("index-get-error", indexGetError)
		// 兼容没有索引接口的情况，例如 bkbase
		metadata.NewMessage(
			metadata.MsgQueryES,
			"索引查询 index 接口异常，回退 mapping 接口: aliases=%+v, error=%s",
			aliases,
			indexGetError,
		).Warn(ctx)

		span.Set("get-mapping", aliases)
		mappingStartedAt := time.Now()
		res, err := cli.GetMapping().Index(aliases...).Type("").Do(ctx)
		metric.TsDBRequestInc(ctx, metadata.ElasticsearchStorageType, withBackendStatus(err))
		span.Set("get-mapping-duration-ms", float64(time.Since(mappingStartedAt))/float64(time.Millisecond))
		if err != nil {
			span.Set("get-mapping-error", truncateString(err.Error(), esIndexMetadataErrorMaxLength))
			return nil, metadata.NewMessage(
				metadata.MsgQueryES,
				"索引查询异常: %+v",
				aliases,
			).Error(ctx, withBackendStatus(err))
		}

		for index, r := range res {
			if nr, ok := r.(map[string]any); ok {
				mappings[index] = nr
			}
		}
	} else {
		for index, indice := range indices {
			settings[index] = indice.Settings
			mappings[index] = indice.Mappings
			directQuerySafe[index] = collapseDirectQuerySafe(index, indice.Aliases, aliases)
		}
	}

	physicalIndexes := make([]string, 0, len(mappings))
	for index := range mappings {
		physicalIndexes = append(physicalIndexes, index)
	}
	sort.Strings(physicalIndexes)

	return &esIndexMetadata{settings: settings, mappings: mappings, physicalIndexes: physicalIndexes, directQuerySafe: directQuerySafe}, nil
}

// fieldMap 获取es索引的字段映射
func (i *Instance) fieldMap(ctx context.Context, fieldAlias metadata.FieldAlias, aliases ...string) (metadata.FieldsMap, error) {
	fieldMap, _, err := i.fieldMapWithPhysicalIndexes(ctx, fieldAlias, aliases...)
	return fieldMap, err
}

func (i *Instance) fieldMapWithPhysicalIndexes(ctx context.Context, fieldAlias metadata.FieldAlias, aliases ...string) (metadata.FieldsMap, []string, error) {
	fields, indexes, _, err := i.fieldMapWithIndexFields(ctx, fieldAlias, aliases...)
	return fields, indexes, err
}

func (i *Instance) fieldMapWithIndexFields(ctx context.Context, fieldAlias metadata.FieldAlias, aliases ...string) (metadata.FieldsMap, []string, *collapseIndexMetadata, error) {
	if len(aliases) == 0 {
		return nil, nil, nil, fmt.Errorf("query indexes is empty")
	}

	var err error
	ctx, span := trace.NewSpan(ctx, "elasticsearch-get-mapping")
	defer func() {
		if r := recover(); r != nil {
			metric.PanicInc(ctx, metric.PanicSiteStorage)
			err = fmt.Errorf("get mapping error: %s", r)
		}
		span.End(&err)
	}()
	span.Set("aliases", aliases)
	decoder := &indexMetadataDecoder{}
	defer decoder.record(span)
	clientStartedAt := time.Now()
	cli, err := i.getClient(ctx, i.connect, elastic.SetDecoder(decoder))
	span.Set("mapping-client-duration-ms", float64(time.Since(clientStartedAt))/float64(time.Millisecond))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("get client error: %w", err)
	}
	defer cli.Stop()

	snapshot, err := resolveIndexMetadataSnapshot(ctx, span, cli, aliases...)
	if err != nil {
		return nil, nil, nil, err
	}
	settings, mappings, physicalIndexes := snapshot.settings, snapshot.mappings, snapshot.physicalIndexes
	span.Set("mapping-length", len(mappings))
	span.Set("physical-index-length", len(physicalIndexes))

	parseStartedAt := time.Now()
	defer func() {
		span.Set("mapping-field-parse-duration-ms", float64(time.Since(parseStartedAt))/float64(time.Millisecond))
	}()
	iof := NewIndexOptionFormat(fieldAlias)
	indexFields := &collapseIndexMetadata{fields: make(map[string]map[string]bool, len(mappings)), directQuerySafe: snapshot.directQuerySafe}

	// 忽略 mapping 为空的情况的报错
	if len(mappings) == 0 {
		span.Set("field-map-length", 0)
		return iof.FieldsMap(), physicalIndexes, indexFields, nil
	}

	indexes := make([]string, 0)
	for k := range mappings {
		indexes = append(indexes, k)
	}

	sort.Strings(indexes)

	// 按照时间倒序排列
	for idx := len(indexes) - 1; idx >= 0; idx-- {
		index := indexes[idx]
		if in, ok := mappings[index]; ok && in != nil {
			indexFields.fields[index] = iof.ParseIndex(index, settings[index], in)
		}
	}

	fields := iof.FieldsMap()
	span.Set("field-map-length", len(fields))
	return fields, physicalIndexes, indexFields, nil
}

func buildESQuerySource(ctx context.Context, qb *metadata.Query, fact *FormatFactory, forceUnmappedTypes map[string]string) (*elastic.SearchSource, elastic.Query, string, error) {
	filterQueries := make([]elastic.Query, 0)

	// 过滤条件生成 elastic.query
	query, err := fact.Query(qb.AllConditions)
	if err != nil {
		return nil, nil, "", err
	}
	if query != nil {
		filterQueries = append(filterQueries, query)
	}

	// 查询时间生成 elastic.query
	rangeQuery, err := fact.rangeQuery(qb.RangeEndExclusive)
	if err != nil {
		return nil, nil, "", err
	}
	filterQueries = append(filterQueries, rangeQuery)

	// querystring 生成 elastic.query
	if qb.QueryString != "" {
		q := fact.ParserQueryString(ctx, qb.QueryString, qb.IsPrefix)
		if q != nil {
			filterQueries = append(filterQueries, q)
		}
	}

	source := elastic.NewSearchSource()
	if qb.ExactTotal {
		source.TrackTotalHits(true)
	}
	for _, order := range fact.Orders() {
		fs := elastic.NewFieldSort(order.Name).Order(order.Ast)
		unmappedType := order.UnmappedType
		if forceUnmappedTypes != nil && forceUnmappedTypes[order.Name] != "" {
			unmappedType = forceUnmappedTypes[order.Name]
		}
		if unmappedType != "" {
			fs = fs.UnmappedType(unmappedType)
		}
		source.SortBy(fs)
	}
	var countQuery elastic.Query
	if len(filterQueries) > 0 {
		esQuery := elastic.NewBoolQuery().Filter(filterQueries...)
		countQuery = esQuery
		source.Query(esQuery)
	}
	sources := fact.Source(qb.Source)
	if len(sources) > 0 {
		fetchSource := elastic.NewFetchSourceContext(true)
		fetchSource.Include(sources...)
		source.FetchSourceContext(fetchSource)
	}
	// 判断是否有聚合
	if len(qb.Aggregates) > 0 {
		name, agg, aggErr := fact.EsAgg(qb.Aggregates)
		if aggErr != nil {
			return nil, nil, "", aggErr
		}
		source.Size(0)
		source.Aggregation(name, agg)
	} else {
		source.Size(qb.Size)
		if qb.Scroll == "" {
			source.From(qb.From)
		}
	}
	collapse := fact.Collapse(qb.Collapse)
	if collapse != "" {
		source.Collapse(elastic.NewCollapseBuilder(collapse))
	}
	if source == nil {
		return nil, nil, "", fmt.Errorf("empty es query source")
	}
	if option := qb.ResultTableOption; option != nil && option.ScrollID == "" && len(option.SearchAfter) > 0 {
		source.SearchAfter(option.SearchAfter...)
	}
	body, _ := source.Source()
	if body == nil {
		return nil, nil, "", fmt.Errorf("empty query body")
	}
	bodyJson, _ := json.Marshal(body)
	return source, countQuery, string(bodyJson), nil
}

func (i *Instance) esQuery(ctx context.Context, qo *queryOption, fact *FormatFactory) (*elastic.SearchResult, error) {
	if err := i.configureDateHistogram(ctx, qo.query, fact, qo.indexes); err != nil {
		return nil, err
	}
	source, countQuery, bodyString, err := buildESQuerySource(ctx, qo.query, fact, nil)
	if err != nil {
		return nil, err
	}
	return i.executeESQuery(ctx, qo, fact, source, countQuery, bodyString)
}

func (i *Instance) executeESQuery(
	ctx context.Context,
	qo *queryOption,
	fact *FormatFactory,
	source *elastic.SearchSource,
	countQuery elastic.Query,
	bodyString string,
) (*elastic.SearchResult, error) {
	var (
		err error
		qb  = qo.query
	)
	ctx, span := trace.NewSpan(ctx, "elasticsearch-query")
	defer func() {
		// 忽略 elastic返回的io.EOF报错
		if errors.Is(err, io.EOF) {
			err = nil
		}
		span.End(&err)
	}()

	qbString, _ := json.Marshal(qb)
	span.Set("metadata-query", qbString)
	span.Set("query-connect", qo.conn.String())
	span.Set("query-header-count", len(i.headers))
	span.Set("query-indexes", qo.indexes)
	span.Set("query-body", bodyString)

	metadata.NewMessage(
		metadata.MsgQueryES,
		"es 查询 index: %+v, body: %s",
		qo.indexes, bodyString,
	).Info(ctx)

	startAnalyze := time.Now()
	client, err := i.getClient(ctx, qo.conn)
	if err != nil {
		return nil, err
	}
	defer client.Stop()
	opt := qb.ResultTableOption
	search := client.Search().Index(qo.indexes...).SearchSource(source)
	if partialShardResults(ctx) != nil {
		search.AllowPartialSearchResults(true)
	}
	var res *elastic.SearchResult
	func() {
		defer func() {
			if r := recover(); r != nil {
				metric.PanicInc(ctx, metric.PanicSiteStorage)
				err = metadata.NewMessage(
					metadata.MsgQueryES,
					"es 查询发生 panic index: %+v, panic: %v",
					qo.indexes, r,
				).Error(ctx, nil)
			}
		}()

		if opt != nil {
			if opt.ScrollID != "" {
				span.Set("query-scroll-id", opt.ScrollID)
				res, err = client.Scroll(qo.indexes...).Scroll(qb.Scroll).ScrollId(opt.ScrollID).Do(ctx)
				return
			}
			if len(opt.SearchAfter) > 0 {
				span.Set("query-search-after", opt.SearchAfter)
				res, err = search.Do(ctx)
				return
			}
		}
		if qb.Scroll != "" {
			span.Set("query-scroll", qb.Scroll)
			scroll := client.Scroll(qo.indexes...).Scroll(qb.Scroll).SearchSource(source)
			option := qb.ResultTableOption
			if option != nil {
				if option.ScrollID != "" {
					span.Set("query-scroll-id", option.ScrollID)
					scroll.ScrollId(option.ScrollID)
				}
				if option.SliceMax > 1 {
					span.Set("query-scroll-slice", fmt.Sprintf("%d/%d", option.SliceIndex, option.SliceMax))
					scroll.Slice(elastic.NewSliceQuery().Id(option.SliceIndex).Max(option.SliceMax))
				}
			}
			res, err = scroll.Do(ctx)
		} else {
			span.Set("query-from", qb.From)
			res, err = search.Do(ctx)
		}
	}()

	recordESQueryShards(ctx, span, qo, res)
	if fallbackRes, retryIndexes, ok := i.tryFallbackEmptyMissingMappingIndexes(ctx, span, client, qo, fact, countQuery, err, res); ok {
		res = fallbackRes
		err = nil
		retryQo := *qo
		retryQo.indexes = retryIndexes
		recordESQueryShardsWithPrefix(ctx, span, &retryQo, res, "fallback_retry_")
	}
	// 一次查询（含缺 mapping 的回退重试）计一次，按 handleESError 归一后的结果。
	err = handleESError(ctx, qo.conn.Address, err, res)
	metric.TsDBRequestInc(ctx, metadata.ElasticsearchStorageType, err)
	if err != nil {
		return nil, err
	}
	if res.Hits != nil {
		span.Set("total_hits", res.Hits.TotalHits)
		span.Set("hits_length", len(res.Hits.Hits))
	}
	if res.Aggregations != nil {
		span.Set("aggregations_length", len(res.Aggregations))
	}
	queryCost := time.Since(startAnalyze)
	span.Set("query-cost", queryCost.String())
	metric.TsDBRequestSecond(
		ctx, queryCost, metadata.ElasticsearchStorageType, qo.conn.Address,
	)
	return res, err
}

func (i *Instance) queryWithAgg(ctx context.Context, qo *queryOption, fact *FormatFactory) storage.SeriesSet {
	var err error
	ctx, span := trace.NewSpan(ctx, "query-with-aggregation")
	defer func() {
		span.End(&err)
	}()

	span.Set("query-conn", qo.conn)

	metricLabel := qo.query.MetricLabels(ctx)

	sr, err := i.esQuery(ctx, qo, fact)
	if err != nil {
		return storage.ErrSeriesSet(err)
	}

	if sr == nil || sr.Aggregations == nil {
		recordPartialShardResult(ctx, sr)
		return storage.EmptySeriesSet()
	}

	// 如果是非时间聚合计算，则无需进行指标名的拼接作用
	qr, err := fact.AggDataFormat(sr.Aggregations, metricLabel)
	if err != nil {
		return storage.ErrSeriesSet(err)
	}

	span.Set("time-series-length", len(qr.Timeseries))
	recordPartialShardResult(ctx, sr)
	i.recordTruncatedDimensions(ctx, qo.query, fact)

	return fact.averageParts.SeriesSet(qr)
}

// recordTruncatedDimensions 记录因超出单次查询上限而没有返回全部分组的维度。
// 调用方自己要求了更小的 size 时，只返回前几组是它要的结果，不记录。
func (i *Instance) recordTruncatedDimensions(ctx context.Context, query *metadata.Query, fact *FormatFactory) {
	if len(fact.omittedDocCounts) == 0 || (query.Size > 0 && query.Size < i.maxSize) {
		return
	}
	decode := metadata.GetFieldFormat(ctx).DecodeFunc()
	omitted := make(map[string]int64, len(fact.omittedDocCounts))
	for requested, count := range fact.omittedDocCounts {
		omitted[decode(requested)] += count
	}
	metadata.AddTruncatedDimensions(ctx, omitted)
}

func (i *Instance) getAlias(ctx context.Context, query *metadata.Query, start, end time.Time) ([]string, error) {
	allAlias := make([]string, 0)
	dbs := query.DBs
	if len(dbs) == 0 {
		dbs = []string{query.DB}
	}

	// 多表的字段进行合并查询，进行倒序遍历
	for idx := len(dbs) - 1; idx >= 0; idx-- {
		db := dbs[idx]
		if db == "" {
			continue
		}

		alias := i.explainDB(ctx, db, query.NeedAddTime, start, end, query.SourceType)
		allAlias = append(allAlias, alias...)
	}

	if len(allAlias) == 0 {
		return nil, metadata.NewMessage(
			metadata.MsgQueryES,
			"%s 构建索引异常",
			query.TableID,
		).Error(ctx, fmt.Errorf("es 查询没有匹配到索引"))
	}
	return allAlias, nil
}

func (i *Instance) explainDB(ctx context.Context, db string, needAddTime bool, start, end time.Time, sourceType string) []string {
	var (
		aliases []string
		_, span = trace.NewSpan(ctx, "explain-db")
		err     error
		loc     *time.Location
	)
	defer span.End(&err)

	if db == "" {
		return nil
	}

	aliases = strings.Split(db, ",")

	span.Set("need-add-time", needAddTime)
	if !needAddTime {
		return aliases
	}

	span.Set("source-type", sourceType)

	// bkdata 数据源使用东八区创建别名，而自建 es 则使用 UTC 创建别名，所以需要特殊处理该逻辑
	var timezone string
	if sourceType == structured.BkData {
		timezone = "Asia/Shanghai"
	} else {
		timezone = "UTC"
	}

	loc, err = time.LoadLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	start = start.In(loc)
	end = end.In(loc)

	left := end.Unix() - start.Unix()
	// 超过 6 个月

	span.Set("timezone", loc.String())
	span.Set("start", start.String())
	span.Set("end", end.String())
	span.Set("left", left)

	var unit string

	if left > int64(time.Hour.Seconds()*24*14) {
		halfYear := time.Hour * 24 * 30 * 6
		if left > int64(halfYear.Seconds()) {
			start = end.Add(halfYear * -1)
		}

		unit = "month"
	} else {
		unit = "day"
	}

	newAliases := make([]string, 0)
	dates := function.RangeDateWithUnit(unit, start, end, 1)

	for _, d := range dates {
		for _, alias := range aliases {
			newAliases = append(newAliases, fmt.Sprintf("%s_%s*", alias, d))
		}
	}

	span.Set("new_alias_num", len(newAliases))
	return newAliases
}

// QueryFieldMap 查询字段映射
func (i *Instance) QueryFieldMap(ctx context.Context, query *metadata.Query, start, end time.Time) (metadata.FieldsMap, error) {
	var err error
	defer func() {
		if r := recover(); r != nil {
			metric.PanicInc(ctx, metric.PanicSiteStorage)
			err = fmt.Errorf("es query error: %s", r)
		}
	}()

	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-field-map")
	defer span.End(&err)

	err = i.checkQuery(query)
	if err != nil {
		return nil, err
	}

	aliases, err := i.getAlias(ctx, query, start, end)
	if err != nil {
		return nil, err
	}
	span.Set("query-db", query.DB)
	span.Set("query-dbs", query.DBs)
	span.Set("aliases", aliases)

	fieldMap, err := i.fieldMap(ctx, query.FieldAlias, aliases...)
	if err != nil {
		return nil, err
	}

	return fieldMap, nil
}

// QueryRawData 直接查询原始返回
func (i *Instance) QueryRawData(ctx context.Context, query *metadata.Query, start, end time.Time, dataCh chan<- map[string]any) (size int64, total int64, option *metadata.ResultTableOption, err error) {
	defer func() {
		if r := recover(); r != nil {
			metric.PanicInc(ctx, metric.PanicSiteStorage)
			err = fmt.Errorf("es query error: %s", r)
		}
	}()

	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-raw")
	defer span.End(&err)

	span.Set("instance-connect", i.connect.String())
	span.Set("instance-query-result-table-option", query.ResultTableOption)

	prepared, err := i.PrepareRawQuery(ctx, query, start, end, nil)
	if err != nil {
		return size, total, option, err
	}
	span.Set("field-map-length", len(prepared.fieldMetadata.fieldMap))

	return i.QueryPreparedRawData(ctx, prepared, dataCh)
}

// QueryPreparedRawData executes and decodes one prepared logical raw query.
func (i *Instance) QueryPreparedRawData(
	ctx context.Context,
	prepared *PreparedRawQuery,
	dataCh chan<- map[string]any,
) (size int64, total int64, option *metadata.ResultTableOption, err error) {
	defer func() {
		if r := recover(); r != nil {
			metric.PanicInc(ctx, metric.PanicSiteStorage)
			err = fmt.Errorf("es query error: %s", r)
		}
	}()

	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-prepared-raw")
	defer span.End(&err)

	if prepared == nil || prepared.query == nil || prepared.queryOption == nil || prepared.fact == nil || prepared.source == nil {
		return size, total, option, fmt.Errorf("prepared raw query is incomplete")
	}
	if prepared.connectionKey != i.RawBatchConnectionKey(ctx) {
		return size, total, option, fmt.Errorf("prepared raw query connection mismatch")
	}
	if !prepared.claimed.CompareAndSwap(false, true) {
		return size, total, option, fmt.Errorf("prepared raw query already consumed")
	}

	rawQuery := prepared.query
	fact := prepared.fact
	option = rawQuery.ResultTableOption
	sr, err := i.executeESQuery(
		ctx,
		prepared.queryOption,
		fact,
		prepared.source,
		prepared.countQuery,
		prepared.body,
	)
	if err != nil {
		return size, total, option, metadata.NewMessage(
			metadata.MsgQueryES,
			"原始数据查询异常",
		).Error(ctx, err)
	}

	// Match executeESQuery's cursor precedence: ScrollID, SearchAfter, then Scroll.
	isScroll := rawQuery.Scroll != ""
	if option != nil {
		if option.ScrollID != "" {
			isScroll = true
		} else if len(option.SearchAfter) > 0 {
			isScroll = false
		}
	}

	// Scroll keeps its existing streaming behavior; other queries publish only a fully decoded route.
	destination := dataCh
	var rows chan map[string]any
	if !isScroll {
		rowCapacity := 0
		if sr != nil && sr.Hits != nil {
			rowCapacity = len(sr.Hits.Hits)
		}
		rows = make(chan map[string]any, rowCapacity)
		destination = rows
	}
	size, total, option, err = decodePreparedRawResult(prepared, sr, destination)
	if err != nil {
		return size, total, option, err
	}
	if rows != nil {
		close(rows)
		for row := range rows {
			dataCh <- row
		}
	}
	recordPartialShardResult(ctx, sr)
	if sr != nil && sr.Hits != nil {
		span.Set("instance-out-list-size", len(sr.Hits.Hits))
	}

	span.Set("instance-out-total", total)
	span.Set("instance-out-result-table-option", option)

	return size, total, option, err
}

// QuerySeriesSet 给 PromEngine 提供查询接口
func (i *Instance) QuerySeriesSet(
	ctx context.Context,
	query *metadata.Query,
	start time.Time,
	end time.Time,
) storage.SeriesSet {
	var err error

	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-series-set")
	defer func() {
		if r := recover(); r != nil {
			metric.PanicInc(ctx, metric.PanicSiteStorage)
			err = fmt.Errorf("es query panic error: %s", r)
		}
		span.End(&err)
	}()

	if len(query.Aggregates) == 0 {
		err = fmt.Errorf("聚合函数不能为空以及聚合周期跟 Step 必须一样")
		return storage.ErrSeriesSet(err)
	}

	err = i.checkQuery(query)
	if err != nil {
		return storage.ErrSeriesSet(err)
	}

	unit := metadata.GetQueryParams(ctx).TimeUnit

	rangeLeftTime := end.Sub(start)
	metric.TsDBRequestRangeMinute(ctx, rangeLeftTime, i.InstanceType())

	user := metadata.GetUser(ctx)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-source", user.Source)
	span.Set("query-username", user.Name)
	span.Set("query-connects", i.connect.String())

	span.Set("query-storage-id", query.StorageID)

	span.Set("query-max-size", i.maxSize)
	span.Set("query-db", query.DB)
	span.Set("query-measurement", query.Measurement)
	span.Set("query-measurements", query.Measurements)
	span.Set("query-field", query.Field)
	span.Set("query-fields", query.Fields)

	aliases, err := i.getAlias(ctx, query, start, end)
	if err != nil {
		return storage.ErrSeriesSet(err)
	}

	span.Set("query-aliases", aliases)

	qo := &queryOption{
		indexes: aliases,
		start:   start,
		end:     end,
		query:   query,
		conn:    i.connect,
	}
	fieldMap, physicalIndexes, err := i.fieldMapWithPhysicalIndexes(ctx, query.FieldAlias, aliases...)
	if err != nil {
		metadata.NewMessage(
			metadata.MsgQueryES,
			"字段查询异常: %v",
			err,
		).Warn(ctx)
		if metadata.IsStrictQueryFailures(ctx) {
			return storage.ErrSeriesSet(err)
		}
		return storage.EmptySeriesSet()
	}
	qo.physicalIndexes = physicalIndexes
	span.Set("field-map-length", len(fieldMap))

	var size int
	if query.Size > 0 && query.Size < i.maxSize {
		size = query.Size
	} else {
		size = i.maxSize
	}

	fact := newSeriesFormatFactory(ctx, query, fieldMap, qo.start, qo.end, unit, size)
	if query.Aggregates.TargetMethod() == function.Avg {
		fact.averageParts = make(function.AverageParts)
	}

	if len(query.Aggregates) == 0 {
		return storage.ErrSeriesSet(fmt.Errorf("aggregates is empty"))
	}

	return i.queryWithAgg(ctx, qo, fact)
}

// newSeriesFormatFactory 组装时序聚合查询的字段名转换：
// 出端把 ES 字段名换成别名再做格式转换，入端反向；aliasFreeEncode 只做格式转换、不认别名，
// 用于还原请求里写的维度名。这组不对称正是补键逻辑的前提，改动时需连同 agg_format_alias_test.go 一起看。
func newSeriesFormatFactory(
	ctx context.Context,
	query *metadata.Query,
	fieldMap metadata.FieldsMap,
	start, end time.Time,
	unit string,
	size int,
) *FormatFactory {
	encodeFunc := metadata.GetFieldFormat(ctx).EncodeFunc()
	decodeFunc := metadata.GetFieldFormat(ctx).DecodeFunc()

	reverseAlias := make(map[string]string, len(query.FieldAlias))
	for k, v := range query.FieldAlias {
		reverseAlias[v] = k
	}

	return NewFormatFactory(ctx).
		WithTransform(func(s string) string {
			// 别名替换
			ns := s
			if alias, ok := reverseAlias[ns]; ok {
				ns = alias
			}

			// 格式转换
			if encodeFunc != nil {
				ns = encodeFunc(ns)
			}
			return ns
		}, func(s string) string {
			ns := s
			// 格式转换
			if decodeFunc != nil {
				ns = decodeFunc(ns)
			}

			// 别名替换
			if alias, ok := query.FieldAlias[ns]; ok {
				ns = alias
			}
			return ns
		},
		).
		// PromQL 的 by 子句只做格式转换、不认别名（见 structured.QueryTs 生成语句处），
		// 出端若只留别名键，按原始字段名分组就会匹配不上而丢维度，这里补一份同口径的键。
		WithAliasFreeEncode(func(s string) string {
			if encodeFunc != nil {
				return encodeFunc(s)
			}
			return s
		}).
		WithIncludeValues(function.LabelMap(ctx, query)).
		WithIsReference(metadata.GetQueryParams(ctx).IsReference).
		WithQuery(query.Field, query.TimeField, start, end, unit, size).
		WithFieldMap(fieldMap).
		WithOrders(query.Orders)
}

func (i *Instance) QueryLabelNames(ctx context.Context, query *metadata.Query, start, end time.Time) ([]string, error) {
	var err error
	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-label-names")
	defer span.End(&err)

	fieldMap, err := i.QueryFieldMap(ctx, query, start, end)
	if err != nil {
		return nil, err
	}

	ignoreLabelNames := []string{query.TimeField.Name, FieldTime, metadata.KeyDocID, metadata.KeyIndex}
	allFieldNames := lo.Keys(fieldMap)

	filteredLabelNames := lo.Filter(allFieldNames, func(fieldName string, _ int) bool {
		return !fieldMap[fieldName].SearchOnly && !lo.Contains(ignoreLabelNames, fieldName)
	})

	sort.Strings(filteredLabelNames)

	span.Set("label-names-count", len(filteredLabelNames))
	return filteredLabelNames, nil
}

func (i *Instance) QueryLabelValues(ctx context.Context, query *metadata.Query, name string, start, end time.Time) ([]string, error) {
	var err error
	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-label-values")
	defer span.End(&err)

	labelValuesQuery := *query
	labelValuesQuery.AllConditions = cloneAllConditions(query.AllConditions)
	labelValuesQuery.Aggregates = query.Aggregates.Copy()

	aliases, err := i.getAlias(ctx, &labelValuesQuery, start, end)
	if err != nil {
		return nil, err
	}

	qo := &queryOption{
		indexes: aliases,
		start:   start,
		end:     end,
		query:   &labelValuesQuery,
		conn:    i.connect,
	}

	fieldMap, physicalIndexes, err := i.fieldMapWithPhysicalIndexes(ctx, labelValuesQuery.FieldAlias, aliases...)
	if err != nil {
		return nil, err
	}
	qo.physicalIndexes = physicalIndexes

	unit := metadata.GetQueryParams(ctx).TimeUnit
	// 根查询仍使用 size=0，枚举数量需要通过 terms.size 单独限制。
	size := effectiveQuerySize(labelValuesQuery.Size, i.maxSize)
	fact := NewFormatFactory(ctx).
		WithQuery(name, labelValuesQuery.TimeField, start, end, unit, size).
		WithFieldMap(fieldMap)

	// 枚举字段存在性需要与完整业务条件表达式相与，而不是新增 OR 分支。
	labelValuesQuery.AllConditions = metadata.MergeAllConditions(
		labelValuesQuery.AllConditions,
		metadata.AllConditions{{{
			DimensionName: name,
			Value:         []string{},
			Operator:      metadata.ConditionExisted,
		}}},
	)

	labelValuesQuery.Aggregates = append(labelValuesQuery.Aggregates, metadata.Aggregate{
		Name:       Cardinality,
		Field:      name,
		Dimensions: []string{name},
		Without:    true,
	})

	searchResult, err := i.esQuery(ctx, qo, fact)
	if err != nil {
		return nil, err
	}

	var labelValues []string
	if aggs := searchResult.Aggregations; aggs != nil {
		if terms, found := aggs.Terms(name); found {
			labelValues = lo.FilterMap(terms.Buckets, func(bucket *elastic.AggregationBucketKeyItem, _ int) (string, bool) {
				if bucket.Key == nil {
					return "", false
				}
				if keyStr, ok := bucket.Key.(string); ok && keyStr != "" {
					return keyStr, true
				}
				return "", false
			})
		}
	}

	sort.Strings(labelValues)

	span.Set("label-values-count", len(labelValues))
	return labelValues, nil
}

func (i *Instance) QuerySeries(ctx context.Context, query *metadata.Query, start, end time.Time) ([]map[string]string, error) {
	var err error
	ctx, span := trace.NewSpan(ctx, "elasticsearch-query-series")
	defer span.End(&err)

	// 先获取字段映射，用于过滤不可聚合的字段和构建查询条件
	fieldMap, err := i.QueryFieldMap(ctx, query, start, end)
	if err != nil {
		return nil, err
	}

	var aggLabelNames []string

	if len(query.Source) == 0 {
		err = fmt.Errorf("no source specified")
		return nil, err
	}

	// 用户指定了查询字段，直接使用，但仍需过滤不可聚合的字段
	for _, name := range query.Source {
		if fo := fieldMap.Field(name); fo.Existed() && !fo.IsAgg {
			continue
		}
		aggLabelNames = append(aggLabelNames, name)
	}

	if len(aggLabelNames) == 0 {
		return nil, nil
	}

	span.Set("agg-label-names", aggLabelNames)

	// 获取索引别名
	aliases, err := i.getAlias(ctx, query, start, end)
	if err != nil {
		return nil, err
	}

	// 构建 composite aggregation 的 sources（仅使用可聚合字段）
	sources := make([]elastic.CompositeAggregationValuesSource, 0, len(aggLabelNames))
	for _, name := range aggLabelNames {
		sources = append(sources, elastic.NewCompositeAggregationTermsValuesSource(name).Field(name).MissingBucket(true))
	}

	size := query.Size
	if size <= 0 {
		size = i.maxSize
	}

	compositeAgg := elastic.NewCompositeAggregation().Sources(sources...).Size(size)

	unit := metadata.GetQueryParams(ctx).TimeUnit
	fact := NewFormatFactory(ctx).
		WithQuery("", query.TimeField, start, end, unit, 0).
		WithFieldMap(fieldMap)

	filterQueries := make([]elastic.Query, 0)

	// 过滤条件
	filterQuery, err := fact.Query(query.AllConditions)
	if err != nil {
		return nil, err
	}
	if filterQuery != nil {
		filterQueries = append(filterQueries, filterQuery)
	}

	// 时间范围条件
	rangeQuery, err := fact.RangeQuery()
	if err != nil {
		return nil, err
	}
	filterQueries = append(filterQueries, rangeQuery)

	// querystring 条件
	if query.QueryString != "" {
		q := fact.ParserQueryString(ctx, query.QueryString, query.IsPrefix)
		if q != nil {
			filterQueries = append(filterQueries, q)
		}
	}

	source := elastic.NewSearchSource().Size(0)
	if len(filterQueries) > 0 {
		source.Query(elastic.NewBoolQuery().Filter(filterQueries...))
	}
	source.Aggregation("series", compositeAgg)

	// 获取 ES 客户端并执行查询
	cli, err := i.getClient(ctx, i.connect)
	if err != nil {
		return nil, err
	}
	defer cli.Stop()

	searchResult, err := cli.Search().Index(aliases...).SearchSource(source).Do(ctx)
	metric.TsDBRequestInc(ctx, metadata.ElasticsearchStorageType, withBackendStatus(err))
	if err != nil {
		return nil, withBackendStatus(err)
	}

	if searchResult.Aggregations == nil {
		return nil, nil
	}

	composite, found := searchResult.Aggregations.Composite("series")
	if !found || composite == nil {
		return nil, nil
	}

	series := make([]map[string]string, 0, len(composite.Buckets))
	for _, bucket := range composite.Buckets {
		seriesMap := make(map[string]string)
		for k, v := range bucket.Key {
			if v == nil {
				continue
			}
			seriesMap[k] = fmt.Sprintf("%v", v)
		}
		if len(seriesMap) > 0 {
			series = append(series, seriesMap)
		}
	}

	span.Set("series-count", len(series))
	return series, nil
}

func (i *Instance) InstanceType() string {
	return metadata.ElasticsearchStorageType
}
