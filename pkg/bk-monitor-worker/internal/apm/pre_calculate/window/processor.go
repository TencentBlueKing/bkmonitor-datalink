// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package window

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	linq "github.com/ahmetb/go-linq/v3"
	mapset "github.com/deckarep/golang-set/v2"
	elasticsearch "github.com/elastic/go-elasticsearch/v7"
	"go.uber.org/zap"
	"golang.org/x/exp/slices"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type ProcessResult struct {
	BkTenantId            string                        `json:"bk_tenant_id"`
	BizId                 string                        `json:"biz_id"`
	BizName               string                        `json:"biz_name"`
	AppId                 string                        `json:"app_id"`
	AppName               string                        `json:"app_name"`
	TraceId               string                        `json:"trace_id"`
	HierarchyCount        int                           `json:"hierarchy_count"`
	ServiceCount          int                           `json:"service_count"`
	SpanCount             int                           `json:"span_count"`
	MinStartTime          int                           `json:"min_start_time"`
	MaxEndTime            int                           `json:"max_end_time"`
	TraceDuration         int                           `json:"trace_duration"`
	SpanMaxDuration       int                           `json:"span_max_duration"`
	SpanMinDuration       int                           `json:"span_min_duration"`
	RootService           string                        `json:"root_service"`
	RootServiceSpanId     string                        `json:"root_service_span_id"`
	RootServiceSpanName   string                        `json:"root_service_span_name"`
	RootServiceStatusCode *int                          `json:"root_service_status_code"`
	RootServiceCategory   string                        `json:"root_service_category"`
	RootServiceKind       int                           `json:"root_service_kind"`
	RootSpanId            string                        `json:"root_span_id"`
	RootSpanName          string                        `json:"root_span_name"`
	RootSpanService       string                        `json:"root_span_service"`
	RootSpanKind          int                           `json:"root_span_kind"`
	Error                 bool                          `json:"error"`
	ErrorCount            int                           `json:"error_count"`
	Time                  int64                         `json:"time"`
	CategoryStatistics    map[core.SpanCategory]int     `json:"category_statistics"`
	KindStatistics        map[core.SpanKindCategory]int `json:"kind_statistics"`
	Collections           map[string][]string           `json:"collections"`
}

type Processor struct {
	ctx context.Context

	dataId string
	config ProcessorOptions

	proxy               storage.Backend
	traceEsQueryLimiter *rate.Limiter

	// Metric discover
	metricProcessor *MetricProcessor

	logger   monitorLogger.Logger
	baseInfo core.BaseInfo

	traceEsOriginIndexName string
	indexCache             *traceIndexCache
	shared                 bool
}

type IndexResponse struct {
	Index string `json:"index"`
}

var (
	historySpanStringFields = []string{"trace_id", "span_id", "span_name", "parent_span_id"}
	historySpanNumberFields = []string{"start_time", "end_time", "elapsed_time", "kind"}
	// Elasticsearch matches these paths against the original source, including
	// literal dotted keys such as resource["service.name"].
	historySpanSourceFields = func() []string {
		fields := []string{"status.code", "bk_biz_id", "app_name"}
		fields = append(fields, historySpanStringFields...)
		fields = append(fields, historySpanNumberFields...)
		for _, field := range core.StandardFields {
			if field.Source == core.SourceAttributes || field.Source == core.SourceResource {
				fields = append(fields, field.FullKey)
			}
		}
		return fields
	}()
)

type invalidHistorySpanField string

func (field invalidHistorySpanField) Error() string {
	return "invalid type or missing field in ES span source: " + string(field)
}

func convertHistorySpans(body io.ReadCloser) (any, error) {
	var spans []*StandardSpan
	err := storage.VisitESSearchHits(body, func(source map[string]any) error {
		for _, key := range historySpanStringFields {
			if _, ok := source[key].(string); !ok {
				return invalidHistorySpanField(key)
			}
		}
		for _, key := range historySpanNumberFields {
			if _, ok := source[key].(float64); !ok {
				return invalidHistorySpanField(key)
			}
		}
		for _, key := range [...]string{"attributes", "resource"} {
			// Projection removes an object when none of its fields match.
			if _, exists := source[key]; !exists {
				source[key] = map[string]any(nil)
			}
			if _, ok := source[key].(map[string]any); !ok {
				return invalidHistorySpanField(key)
			}
		}
		status, _ := source["status"].(map[string]any)
		if _, ok := status["code"].(float64); !ok {
			return invalidHistorySpanField("status.code")
		}
		spans = append(spans, ToStandardSpanFromMapping(source))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return spans, nil
}

func (p *Processor) PreProcess(receiver chan<- storage.SaveRequest, event Event) {
	graph := event.Graph
	if p.config.infoReportEnabled {
		exist, err := p.proxy.Exist(storage.ExistRequest{Target: storage.BloomFilter, Key: event.TraceId})
		if err != nil {
			p.logger.Warnf(
				"Attempt to retrieve traceMeta from Bloom-filter failed, "+
					"this traceId: %s will be process as a new window. error: %s",
				event.TraceId, err,
			)
			metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryBloomFilterFailed)
		} else if exist {
			existSpans := p.listSpanFromStorage(event)
			p.revertToCollect(&event, existSpans)
		}
		graph = event.Graph
		graph.RefreshEdges()
		event.Graph = graph
		p.ToTraceInfo(receiver, event)
	}
	if p.config.metricReportEnabled {
		p.metricProcessor.ToMetrics(receiver, graph)
	}
}

func (p *Processor) revertToCollect(event *Event, exists []*StandardSpan) {
	for _, s := range exists {
		s.fromHistory = true
		event.Graph.AddNode(Node{StandardSpan: *s})
	}
}

func (p *Processor) listSpanFromStorage(event Event) []*StandardSpan {
	var spans []*StandardSpan

	if p.config.enabledInfoCache {
		// list span data from the cache
		infoKey := storage.CacheTraceInfoKey.Format(p.baseInfo.BkBizId, p.baseInfo.AppName, event.TraceId)
		data, err := p.proxy.Query(storage.QueryRequest{Target: storage.Cache, Data: infoKey})
		if err == nil && data != nil {
			var parseErr error
			spans, parseErr = unmarshalSpanCache(data.([]byte))
			if parseErr != nil {
				p.logger.Infof(
					"Cache spans whose traceId is %s was found in traceInfo(key: %s), "+
						"but failed to be parsed to span list. error: %s",
					event.TraceId, infoKey, parseErr,
				)
				metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryCacheResponseInvalid)
			} else {
				return spans
			}
		}
	}

	if !p.traceEsQueryLimiter.Allow() {
		logger.Debugf(
			"[NOTE] dataId: %s This es query exceeds the threshold %d. This request will be discarded.",
			p.dataId,
			p.config.traceEsQueryRate,
		)
		metrics.AddApmPreCalcRateLimitedCount(p.dataId, metrics.LimiterEs)
		return spans
	}

	index := p.getQueryIndexName()
	if index == "" {
		metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryEsFailed)
		return spans
	}
	must := []map[string]any{{"term": map[string]string{"trace_id": event.TraceId}}}
	if p.shared {
		must = append(must,
			map[string]any{"term": map[string]string{"bk_biz_id": p.baseInfo.BkBizId}},
			map[string]any{"term": map[string]string{"app_name": p.baseInfo.AppName}},
		)
	}
	historySpans, err := p.proxy.Query(storage.QueryRequest{
		Target: storage.TraceEs,
		Data: storage.EsQueryData{
			IndexName: index,
			Body: map[string]any{
				"query":   map[string]any{"bool": map[string]any{"must": must}},
				"size":    core.SpanMaxSize,
				"_source": historySpanSourceFields,
			},
			Converter: convertHistorySpans,
		},
	})
	if err != nil {
		var field invalidHistorySpanField
		if errors.As(err, &field) {
			p.logger.Errorf("The data structure in ES is inconsistent, this data will be ignored. traceId: %s. error: %s ", event.TraceId, err)
			metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryESResponseInvalid)
			return spans
		}
		p.logger.Errorf(
			"Data whose traceId: %s fails to be obtained from ES. "+
				"That data will be ignored, and result may be distorted. error: %s",
			event.TraceId, err,
		)
		metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryEsFailed)
		return spans
	}

	if historySpans == nil {
		// The trace does not exist in es. if it occurs frequently, the Bloom-Filter parameter may be set improperly.
		p.logger.Infof("The data with traceId: %s is empty from ES.", event.TraceId)
		metrics.RecordApmPreCalcOperateStorageFailedTotal(p.dataId, metrics.QueryEsReturnEmpty)
		return spans
	}
	esSpans := historySpans.([]*StandardSpan)
	if len(spans) == 0 {
		return esSpans
	}
	return append(spans, esSpans...)
}

// Sub-windows copy Processor by value but share one index refresh per application.
type traceIndexCache struct {
	mu          sync.Mutex
	name        string
	nextRefresh time.Time
}

func (p *Processor) getQueryIndexName() string {
	cache := p.indexCache
	cache.mu.Lock()
	defer cache.mu.Unlock()

	if time.Now().Before(cache.nextRefresh) {
		return cache.name
	}
	index, err := p.latestTraceIndex()
	if err != nil {
		// Keep the last concrete index during transient discovery failures.
		cache.nextRefresh = time.Now().Add(time.Minute)
		logger.Warnf("Cannot refresh trace index for dataId %s, prefix %s: %v", p.dataId, p.traceEsOriginIndexName, err)
	} else {
		cache.name = index
		cache.nextRefresh = time.Now().Add(24 * time.Hour)
	}
	return cache.name
}

func (p *Processor) latestTraceIndex() (string, error) {
	prefix := p.traceEsOriginIndexName
	if prefix == "" {
		return "", errors.New("missing trace index prefix")
	}
	client := p.proxy.GetClient(storage.TraceEs).(*elasticsearch.Client)
	pattern := prefix + "_*_*"
	response, err := client.Cat.Indices(
		client.Cat.Indices.WithIndex(pattern, "v2_"+pattern),
		client.Cat.Indices.WithFormat("json"),
		client.Cat.Indices.WithContext(p.ctx),
	)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.IsError() {
		return "", fmt.Errorf("cat indices returned HTTP %d", response.StatusCode)
	}
	var indices []IndexResponse
	if err := jsonx.Decode(response.Body, &indices); err != nil {
		return "", err
	}
	return latestTraceIndexName(prefix, indices)
}

func latestTraceIndexName(prefix string, indices []IndexResponse) (string, error) {
	// Physical indices follow the configured result table, including for shared applications.
	re := regexp.MustCompile(`^(?:v2_)?` + regexp.QuoteMeta(prefix) + `_(\d{8})_(\d+)$`)
	var latest, date string
	var sequence int
	for _, info := range indices {
		m := re.FindStringSubmatch(info.Index)
		if m == nil {
			continue
		}
		if _, err := time.Parse("20060102", m[1]); err != nil {
			continue
		}
		n, err := strconv.Atoi(m[2])
		if err == nil && (m[1] > date || (m[1] == date && n > sequence)) {
			latest, date, sequence = info.Index, m[1], n
		}
	}
	if latest == "" {
		return "", fmt.Errorf("no matching trace index among %d candidates", len(indices))
	}
	return latest, nil
}

func (p *Processor) ToTraceInfo(receiver chan<- storage.SaveRequest, event Event) {
	nodeDegrees := event.Graph.NodeDepths()

	services := mapset.NewSet[string]()
	var startTimes []int
	var endTimes []int
	var duration []int
	var errorCount int
	categoryStatistics := initCategoryStatistics()
	kindCategoryStatistics := initKindCategoryStatistics()
	collections := make(map[string][]string, len(core.StandardFields))

	for _, span := range event.Graph.Nodes {
		if svrName := span.GetFieldValue(core.ServiceNameField); svrName != "" {
			services.Add(svrName)
		}

		startTimes = append(startTimes, span.StartTime)
		endTimes = append(endTimes, span.EndTime)
		duration = append(duration, span.EndTime-span.StartTime)
		if span.StatusCode == core.StatusCodeError {
			errorCount++
		}
		processCategoryStatistics(span.Collections, categoryStatistics)
		processKindCategoryStatistics(span.Kind, kindCategoryStatistics)
		collectCollections(collections, span.Collections)
		metrics.RecordHandleTraceDelta(p.dataId, span.StartTime)
	}

	sort.Ints(startTimes)
	sort.Ints(endTimes)
	sort.Ints(duration)

	// Root Span
	var rootSpan Node
	if len(nodeDegrees) != 0 {
		sort.Slice(nodeDegrees, sortNode(nodeDegrees))
		rootSpan = nodeDegrees[0].Node
	} else {
		rootSpan = Node{StandardSpan: StandardSpan{}}
	}

	// Root Service Span
	var calledKindSpans []NodeDegree
	linq.From(nodeDegrees).Where(func(i any) bool {
		item := i.(NodeDegree)
		return core.SpanKind(item.Node.Kind).IsCalledKind()
	}).ToSlice(&calledKindSpans)
	sort.Slice(calledKindSpans, sortNode(calledKindSpans))
	var rootServiceSpan Node
	var rSc string
	var rootServiceName string
	if len(calledKindSpans) != 0 {
		rootServiceSpan = calledKindSpans[0].Node
		rootServiceCategory, _ := inferCategory(rootServiceSpan.Collections)
		rSc = string(rootServiceCategory)
		rootServiceName = rootServiceSpan.GetFieldValue(core.ServiceNameField)
	} else {
		rootServiceSpan = Node{StandardSpan: StandardSpan{}}
	}
	// status code of trace originates from http/rpc
	var statusCodeOptional int
	foundStatusCode := false
	if v := rootServiceSpan.GetFieldValue(core.HttpStatusCodeField); v != "" {
		vI, _ := strconv.Atoi(v)
		statusCodeOptional = vI
		foundStatusCode = true
	} else if v = rootServiceSpan.GetFieldValue(core.RpcGrpcStatusCode); v != "" {
		vI, _ := strconv.Atoi(v)
		statusCodeOptional = vI
		foundStatusCode = true
	}

	res := ProcessResult{
		BkTenantId:          p.baseInfo.BkTenantId,
		BizId:               p.baseInfo.BkBizId,
		BizName:             p.baseInfo.BkBizName,
		AppId:               p.baseInfo.AppId,
		AppName:             p.baseInfo.AppName,
		TraceId:             event.TraceId,
		HierarchyCount:      event.Graph.LongestPath() + 1,
		ServiceCount:        len(services.ToSlice()),
		SpanCount:           event.Graph.Length(),
		MinStartTime:        startTimes[0],
		MaxEndTime:          endTimes[len(endTimes)-1],
		TraceDuration:       endTimes[len(endTimes)-1] - startTimes[0],
		SpanMaxDuration:     duration[len(duration)-1],
		SpanMinDuration:     duration[0],
		RootService:         rootServiceName,
		RootServiceSpanId:   rootServiceSpan.SpanId,
		RootServiceSpanName: rootServiceSpan.SpanName,
		RootServiceCategory: rSc,
		RootServiceKind:     rootServiceSpan.Kind,
		RootSpanId:          rootSpan.SpanId,
		RootSpanName:        rootSpan.SpanName,
		RootSpanService:     rootSpan.GetFieldValue(core.ServiceNameField),
		RootSpanKind:        rootSpan.Kind,
		Error:               errorCount != 0,
		ErrorCount:          errorCount,
		Time:                time.Now().UnixNano() / 1e3,
		CategoryStatistics:  categoryStatistics,
		KindStatistics:      kindCategoryStatistics,
		Collections:         collections,
	}
	if foundStatusCode {
		// determine statusCode additionally so that this field can support <null> value in json
		res.RootServiceStatusCode = &statusCodeOptional
	}

	p.sendStorageRequests(receiver, res, event)
}

func (p *Processor) sendStorageRequests(receiver chan<- storage.SaveRequest, result ProcessResult, event Event) {
	if p.config.enabledInfoCache {
		spanBytes, _ := marshalSpanCache(event.Graph.Nodes)
		receiver <- storage.SaveRequest{
			Target: storage.Cache,
			Data: storage.CacheStorageData{
				DataId: p.dataId,
				Key:    storage.CacheTraceInfoKey.Format(p.baseInfo.BkBizId, p.baseInfo.AppName, event.TraceId),
				Value:  spanBytes,
				Ttl:    storage.CacheTraceInfoKey.Ttl,
			},
		}
	}

	receiver <- storage.SaveRequest{
		Target: storage.BloomFilter,
		Data: storage.BloomStorageData{
			DataId: p.dataId,
			Key:    event.TraceId,
		},
	}

	resultBytes, _ := jsonx.Marshal(result)
	receiver <- storage.SaveRequest{
		Target: storage.SaveEs,
		Data: storage.EsStorageData{
			DataId:     p.dataId,
			DocumentId: result.TraceId,
			Value:      resultBytes,
		},
	}
}

func sortNode(nodeDegrees []NodeDegree) func(a, b int) bool {
	return func(a, b int) bool {
		aItem := nodeDegrees[a]
		bItem := nodeDegrees[b]

		if aItem.Degree != bItem.Degree {
			return aItem.Degree < bItem.Degree
		}
		return aItem.Node.StartTime < bItem.Node.StartTime
	}
}

func initCategoryStatistics() map[core.SpanCategory]int {
	return map[core.SpanCategory]int{
		core.CategoryHttp:         0,
		core.CategoryRpc:          0,
		core.CategoryDb:           0,
		core.CategoryMessaging:    0,
		core.CategoryAsyncBackend: 0,
		core.CategoryOther:        0,
	}
}

func inferCategory(collections spanCollections) (core.SpanCategory, bool) {
	for _, predicate := range core.CategoryPredicateFields {
		if len(predicate.OptionFields) != 0 && !hasAnySpanField(collections, predicate.OptionFields) {
			continue
		}
		if hasAnySpanField(collections, predicate.AnyFields) {
			return predicate.Category, true
		}
	}
	return "", false
}

func hasAnySpanField(collections spanCollections, fields []core.CommonField) bool {
	for _, field := range fields {
		if _, exists := collections.fieldValue(field); exists {
			return true
		}
	}
	return false
}

func processCategoryStatistics(collections spanCollections, s map[core.SpanCategory]int) {
	category, match := inferCategory(collections)
	if match {
		s[category]++
	}
}

func initKindCategoryStatistics() map[core.SpanKindCategory]int {
	return map[core.SpanKindCategory]int{
		core.KindCategoryUnspecified: 0,
		core.KindCategoryInterval:    0,
		core.KindCategorySync:        0,
		core.KindCategoryAsync:       0,
	}
}

func processKindCategoryStatistics(kind int, s map[core.SpanKindCategory]int) {
	k := core.SpanKind(kind).ToKindCategory()
	if k != "" {
		s[k]++
	}
}

func collectCollections(collections map[string][]string, spanFields spanCollections) {
	for k, v := range spanFields.entries {
		items, exist := collections[k]
		if exist {
			if !slices.Contains(items, v) {
				items = append(items, v)
			}
		} else {
			items = []string{v}
		}
		collections[k] = items
	}
}

type ProcessorOptions struct {
	enabledInfoCache                  bool
	traceEsQueryRate                  int
	metricReportEnabled               bool
	infoReportEnabled                 bool
	metricLayer4ReportEnabled         bool
	dynamicRelationFlowReportEnabled  bool
	podInstanceErrorFlowReportEnabled bool // pod <-> pod , 错误流上报开关
	podApmErrorFlowReportEnabled      bool // pod <-> apm_service , 错误流上报开关
	podSystemErrorFlowReportEnabled   bool // pod <-> system , 错误流上报开关
}

type ProcessorOption func(*ProcessorOptions)

// EnabledTraceInfoCache Whether to enable Storing the latest trace data into cache.
// If this is enabled, the query frequency of elasticsearch is reduced.
func EnabledTraceInfoCache(b bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.enabledInfoCache = b
	}
}

// TraceEsQueryRate To prevent too many es queries caused by bloom-filter,
// each dataId needs to set a threshold for the maximum number of requests in a minute. default is 20
func TraceEsQueryRate(r int) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.traceEsQueryRate = r
	}
}

// TraceMetricsReportEnabled enable the metrics report
func TraceMetricsReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.metricReportEnabled = e
	}
}

// TraceInfoReportEnabled enable the trace info report
func TraceInfoReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.infoReportEnabled = e
	}
}

func TraceMetricsLayer4ReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.metricLayer4ReportEnabled = e
	}
}

func DynamicRelationFlowReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.dynamicRelationFlowReportEnabled = e
	}
}

func PodInstanceErrorFlowReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.podInstanceErrorFlowReportEnabled = e
	}
}

func PodApmErrorFlowReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.podApmErrorFlowReportEnabled = e
	}
}

func PodSystemErrorFlowReportEnabled(e bool) ProcessorOption {
	return func(options *ProcessorOptions) {
		options.podSystemErrorFlowReportEnabled = e
	}
}

func NewProcessor(ctx context.Context, dataId string, baseInfo core.BaseInfo, storageProxy *storage.Proxy, options ...ProcessorOption) Processor {
	opts := ProcessorOptions{}
	for _, setter := range options {
		setter(&opts)
	}

	limiter := rate.NewLimiter(rate.Every(time.Minute/time.Duration(opts.traceEsQueryRate)), opts.traceEsQueryRate)
	logger.Infof(
		"[NewProcessor] es query limiter, dataId: %s rate: %d metricReport: %t",
		dataId, opts.traceEsQueryRate, opts.metricReportEnabled,
	)
	traceEsConfig := core.GetMetadataCenter().GetTraceEsConfig(dataId)

	return Processor{
		ctx:                 ctx,
		dataId:              dataId,
		config:              opts,
		proxy:               storageProxy,
		traceEsQueryLimiter: limiter,
		logger: monitorLogger.With(
			zap.String("location", "processor"),
			zap.String("dataId", dataId),
			zap.String("bkBizId", baseInfo.BkBizId),
			zap.String("appName", baseInfo.AppName),
		),
		metricProcessor:        newMetricProcessor(ctx, dataId, baseInfo, opts),
		baseInfo:               baseInfo,
		shared:                 core.GetMetadataCenter().IsShared(dataId),
		indexCache:             &traceIndexCache{},
		traceEsOriginIndexName: strings.TrimSuffix(traceEsConfig.IndexName, "*"),
	}
}
