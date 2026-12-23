// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package victoriaMetrics

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/storage"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/bkapi"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/credential"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/featureFlag"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb/decoder"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

const (
	BkUserName    = "admin"
	PreferStorage = "vm"

	ContentType   = "Content-Type"
	Authorization = "X-Bkapi-Authorization"

	APISeries      = "series"
	APILabelNames  = "labels"
	APILabelValues = "label_values"
	APIQueryRange  = "query_range"
	APIQuery       = "query"

	OK = "00"

	VectorType = "vector"
	MatrixType = "matrix"

	// VM query_sync 的只读查询遇到已知连接错误时最多重试一次。
	vmConnectionRetryDelay = 25 * time.Millisecond
)

type Options struct {
	Address         string
	Headers         map[string]string
	BkData          *bkapi.BkDataAPI
	MaxConditionNum int
	Timeout         time.Duration
	Curl            curl.Curl

	InfluxCompatible bool
	UseNativeOr      bool
	ForceStorageName string
}

// Instance vm 查询实例
type Instance struct {
	tsdb.DefaultInstance

	ctx context.Context

	maxConditionNum int

	url     string
	headers map[string]string
	bkData  *bkapi.BkDataAPI

	influxCompatible bool
	useNativeOr      bool

	timeout time.Duration
	curl    curl.Curl

	forceStorageName string
}

func (i *Instance) getVMClusterName(clusterName string) string {
	// 如果配置了强制查询的 vm 集群，则取该集群
	if i.forceStorageName != "" {
		return i.forceStorageName
	}

	return clusterName
}

// countVmExpandConditions 统计 VmExpand 中所有标签匹配条件条目总数（忽略双引号字面量内的分隔符），
// 保持 metadata.VmExpand 结构体不变以兼容全部既有测试与序列化契约。
func countVmExpandConditions(vmExpand *metadata.VmExpand) int {
	if vmExpand == nil {
		return 0
	}
	total := 0
	for _, cond := range vmExpand.MetricFilterCondition {
		if strings.TrimSpace(cond) == "" {
			continue
		}
		inQuote := false
		escaped := false
		// 每个非空分支至少 1 个条件，引号外每遇到 ',' 或 " or " 计数 +1
		total++
		for idx := 0; idx < len(cond); idx++ {
			ch := cond[idx]
			if escaped {
				escaped = false
				continue
			}
			if inQuote {
				if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					inQuote = false
				}
				continue
			}
			switch ch {
			case '"':
				inQuote = true
			case ',':
				total++
			case ' ':
				if idx+4 <= len(cond) && cond[idx:idx+4] == " or " {
					total++
					idx += 3
				}
			}
		}
	}
	return total
}

var checkVMGuardrailBypass = featureFlag.GetQueryGuardrailBypassFeatureFlag

func (i *Instance) checkConditionNumLimit(ctx context.Context, conditionNum int) error {
	if i.maxConditionNum <= 0 || conditionNum <= i.maxConditionNum {
		return nil
	}
	if checkVMGuardrailBypass(ctx) {
		return nil
	}
	user := metadata.GetUser(ctx)
	metric.QueryGuardrailRejectInc(ctx, "vm", user.Source, "vm_max_condition_num")
	return metadata.NewQueryLimitError(
		"vm_max_condition_num",
		fmt.Sprintf("victoria metrics condition count %d exceeds limit %d", conditionNum, i.maxConditionNum),
	)
}

var _ tsdb.Instance = (*Instance)(nil)

func NewInstance(ctx context.Context, opt *Options) (*Instance, error) {
	if opt.Address == "" {
		return nil, fmt.Errorf("address is empty")
	}
	instance := &Instance{
		ctx:              ctx,
		maxConditionNum:  opt.MaxConditionNum,
		url:              opt.Address,
		headers:          opt.Headers,
		bkData:           opt.BkData,
		influxCompatible: opt.InfluxCompatible,
		useNativeOr:      opt.UseNativeOr,
		timeout:          opt.Timeout,
		curl:             opt.Curl,
		forceStorageName: opt.ForceStorageName,
	}
	return instance, nil
}

func (i *Instance) Check(ctx context.Context, q string, start, end time.Time, step time.Duration) string {
	var output strings.Builder

	vmExpand := metadata.GetExpand(ctx)
	if vmExpand == nil || len(vmExpand.ResultTableList) == 0 {
		output.WriteString(fmt.Sprintf("vm expand is empty with: %+v", vmExpand))
		return output.String()
	}

	output.WriteString(fmt.Sprintf("match: %s\n", q))

	output.WriteString(fmt.Sprintf("vm_expand: %+v", vmExpand))
	return output.String()
}

// GetRequestBody check 路径：从 ctx 读 GetExpand 与 GetCheckPreviewMetricQL，拼装 VmQueryCheckBody（不调用实际VM）
func (i *Instance) GetRequestBody(ctx context.Context) (any, error) {
	vmExpand := metadata.GetExpand(ctx)
	if vmExpand == nil || len(vmExpand.ResultTableList) == 0 {
		return nil, fmt.Errorf("vm expand is empty for check GetRequestBody")
	}
	metricql := metadata.GetCheckPreviewMetricQL(ctx)
	if metricql == "" {
		return nil, fmt.Errorf("check preview metricql not set in context")
	}
	return &tsdb.VmQueryCheckBody{
		StorageType:     metadata.VictoriaMetricsStorageType,
		MetricQL:        metricql,
		ResultTableList: append([]string(nil), vmExpand.ResultTableList...),
	}, nil
}

// QuerySeriesSet 给 PromEngine 提供查询接口
func (i *Instance) QuerySeriesSet(ctx context.Context, query *metadata.Query, start, end time.Time) storage.SeriesSet {
	return storage.EmptySeriesSet()
}

// spanSetStorageListDiff records request/response storageLists and any diff into the span.
// requestRtDetail maps vm_rt → RtDetail{TableID, StorageName}: vm_rt is the observation subject
// while StorageName (cluster name) is the comparison subject; TableID is carried as context.
// responseVMClusterList contains the storage cluster names returned by the VM API.
// missing: cluster names present in request but absent from response, with associated RTs and TableIDs.
// It returns the sorted missing cluster names only for proven mismatch, never for unknown coverage.
func spanSetStorageListDiff(span *trace.Span, requestRtDetail map[string]metadata.RtDetail, responseVMClusterList []string) []string {
	// Marshal request detail map as JSON for trace consumption.
	requestJSON := ""
	if len(requestRtDetail) > 0 {
		b, err := json.Marshal(requestRtDetail)
		if err != nil {
			requestJSON = fmt.Sprintf("%+v", requestRtDetail)
		} else {
			requestJSON = string(b)
		}
	}
	span.Set("query-storage-request", requestJSON)
	span.Set("query-storage-response", responseVMClusterList)

	// Build request cluster-name → {VmRtList, TableIDList} mapping
	type clusterRtInfo struct {
		VmRtList    []string
		TableIDList []string
	}
	unknownStorage := false
	reqClusterToInfo := make(map[string]*clusterRtInfo)
	for vmRt, detail := range requestRtDetail {
		if detail.StorageName == "" {
			unknownStorage = true
		} else {
			info, ok := reqClusterToInfo[detail.StorageName]
			if !ok {
				info = &clusterRtInfo{}
				reqClusterToInfo[detail.StorageName] = info
			}
			info.VmRtList = append(info.VmRtList, vmRt)
			if detail.TableID != "" {
				info.TableIDList = append(info.TableIDList, detail.TableID)
			}
		}
	}

	if len(requestRtDetail) == 0 {
		span.Set("query-storage-status", "match")
		return nil
	}

	if responseVMClusterList == nil {
		span.Set("query-storage-status", "unknown")
		span.Set("query-storage-reason", "empty_storage_cluster_list")
		return nil
	}

	respSet := make(map[string]struct{}, len(responseVMClusterList))
	for _, s := range responseVMClusterList {
		respSet[s] = struct{}{}
	}

	// Build missing with VmRtList and TableIDList
	type ClusterMissing struct {
		Cluster     string   `json:"cluster"`
		VmRtList    []string `json:"vm_rt_list"`
		TableIDList []string `json:"table_id_list"`
	}
	var missing []ClusterMissing
	for clusterName, info := range reqClusterToInfo {
		if _, ok := respSet[clusterName]; !ok {
			missing = append(missing, ClusterMissing{
				Cluster:     clusterName,
				VmRtList:    info.VmRtList,
				TableIDList: info.TableIDList,
			})
		}
	}
	sort.Slice(missing, func(i, j int) bool {
		return missing[i].Cluster < missing[j].Cluster
	})

	if len(missing) > 0 {
		span.Set("query-storage-status", "mismatch")
		b, err := json.Marshal(missing)
		if err != nil {
			span.Set("query-storage-missing", fmt.Sprintf("%+v", missing))
		} else {
			span.Set("query-storage-missing", string(b))
		}
	} else if unknownStorage {
		span.Set("query-storage-status", "unknown")
		span.Set("query-storage-reason", "unknown_request_storage")
	} else {
		span.Set("query-storage-status", "match")
	}
	names := make([]string, 0, len(missing))
	for _, item := range missing {
		names = append(names, item.Cluster)
	}
	return names
}

// storageCoverageReasonNames 是不完整原因里最多列出的缺失存储数，其余只记个数。
const storageCoverageReasonNames = 3

// storageCoverageReason 把缺失的存储写进覆盖原因：成功的读取只有它能指出是哪个存储没有出现在
// 响应里。原因前缀不变，按前缀分类的指标标签仍然有界。
//
// 覆盖原因只单独记录，不改变 partial 与 Status：partial 以 VM 后端明确返回的部分成功信号为准。缺失依据的是
// 元数据里的存储归属，归属可能滞后于实际放置；下游（如告警二次确认）会把 partial 当作整轮数据不可用。
func storageCoverageReason(missing []string) string {
	const reason = "vm_storage_coverage_mismatch"
	if len(missing) == 0 {
		return reason
	}
	names := missing
	if len(names) > storageCoverageReasonNames {
		names = append(append([]string(nil), names[:storageCoverageReasonNames]...), fmt.Sprintf("+%d", len(missing)-storageCoverageReasonNames))
	}
	return reason + ":" + strings.Join(names, ",")
}

func spanSetVmQueryClusterIfPresent(span *trace.Span, prefix string, v *metadata.VmQueryCluster) {
	if v == nil {
		return
	}
	key := fmt.Sprintf("%s-vm-query-cluster", prefix)
	b, err := json.Marshal(v)
	if err != nil {
		span.Set(key, fmt.Sprintf("%+v", v))
		return
	}
	span.Set(key, string(b))
}

// vectorFormat converts an instant result. Unless keep is set, the system label is stripped from the series and
// samples left with the same labels are merged (see systemlabel.MergeVector). relabeled (Result.Relabels) means equal
// labels may belong to different entities: nothing is merged then, and a collision of two salted samples is reported
// as the expression's.
func (i *Instance) vectorFormat(ctx context.Context, resp *VmResponse, span *trace.Span, keep, relabeled bool) (result promql.Vector, err error) {
	_, formatSpan := trace.NewSpan(ctx, "victoria-metrics-vectorFormat")
	defer formatSpan.End(&err)
	defer func() { formatSpan.Set("output-series-count", len(result)) }()
	if !resp.Result || resp.Code != OK {
		spanSetBkBaseFailure(span, resp.Code, resp.Errors.QueryId)
		return nil, metadata.NewMessage(
			metadata.MsgQueryVictoriaMetrics,
			"查询异常 %s",
			resp.Message,
		).Error(ctx, responseError(resp))
	}

	prefix := "response-"
	span.Set(fmt.Sprintf("%s-list-num", prefix), len(resp.Data.List))
	span.Set(fmt.Sprintf("%s-cluster", prefix), resp.Data.Cluster)
	span.Set(fmt.Sprintf("%s-sql", prefix), resp.Data.SQL)
	span.Set(fmt.Sprintf("%s-device", prefix), resp.Data.Device)
	span.Set(fmt.Sprintf("%s-elapsed-time", prefix), resp.Data.BksqlCallElapsedTime)
	span.Set(fmt.Sprintf("%s-total-records", prefix), resp.Data.TotalRecords)
	span.Set(fmt.Sprintf("%s-result-table", prefix), resp.Data.ResultTableIds)
	span.Set(fmt.Sprintf("%s-bk-biz-ids", prefix), resp.Data.BkBizIDs)
	spanSetVmQueryClusterIfPresent(span, prefix, resp.Data.VmQueryCluster)

	if len(resp.Data.List) > 0 {
		data := resp.Data.List[0].Data
		seriesNum := 0

		vector := make(promql.Vector, 0, len(data.Result))
		salted := make([]bool, 0, len(data.Result))
		strippedAny := false
		for _, series := range data.Result {
			seriesLabels, stripped := systemlabel.Labels(series.Metric, keep)

			var point promql.Point
			if data.ResultType != VectorType {
				continue
			}

			nt, nv, err := series.Value.Point()
			if err != nil {
				_ = metadata.NewMessage(
					metadata.MsgQueryVictoriaMetrics,
					"查询异常",
				).Error(ctx, err)
				continue
			}
			point.T = nt
			point.V = nv
			vector = append(vector, promql.Sample{
				Metric: seriesLabels,
				Point:  point,
			})
			salted = append(salted, stripped)
			strippedAny = strippedAny || stripped

			seriesNum++
		}

		span.Set("resp-series-num", seriesNum)
		if strippedAny {
			metric.SystemLabelAdd(ctx, metric.SystemLabelStripped)
			var (
				merged     bool
				collisions int
			)
			if vector, merged, collisions = systemlabel.MergeVector(vector, salted, !relabeled); merged {
				metric.SystemLabelAdd(ctx, metric.SystemLabelMerged)
			}
			metric.SystemLabelAddN(ctx, collisionAction(relabeled), collisions)
		}
		return vector, nil
	}

	return nil, nil
}

// matrixFormat converts a range (or instant) result. Unless keep is set, the system label is stripped from the series
// and series left with the same labels are merged (see systemlabel.MergeMatrix). relabeled (Result.Relabels) means
// equal labels may belong to different entities: only a lone unsalted and salted pair that do not overlap in time is
// merged then, and a collision of two salted series is reported as the expression's.
func (i *Instance) matrixFormat(ctx context.Context, resp *VmResponse, span *trace.Span, keep, relabeled bool) (result promql.Matrix, partial bool, err error) {
	_, formatSpan := trace.NewSpan(ctx, "victoria-metrics-matrixFormat")
	defer formatSpan.End(&err)
	defer func() { formatSpan.Set("output-series-count", len(result)) }()
	if !resp.Result || resp.Code != OK {
		spanSetBkBaseFailure(span, resp.Code, resp.Errors.QueryId)
		return nil, false, metadata.NewMessage(
			metadata.MsgQueryVictoriaMetrics,
			"查询异常 %s",
			resp.Message,
		).Error(ctx, responseError(resp))
	}

	prefix := "vm-data"
	span.Set(fmt.Sprintf("%s-list-num", prefix), len(resp.Data.List))
	span.Set(fmt.Sprintf("%s-cluster", prefix), resp.Data.Cluster)
	span.Set(fmt.Sprintf("%s-sql", prefix), resp.Data.SQL)
	span.Set(fmt.Sprintf("%s-device", prefix), resp.Data.Device)
	span.Set(fmt.Sprintf("%s-elapsed-time", prefix), resp.Data.BksqlCallElapsedTime)
	span.Set(fmt.Sprintf("%s-timetaken", prefix), resp.Data.Timetaken)
	span.Set(fmt.Sprintf("%s-total-records", prefix), resp.Data.TotalRecords)
	span.Set(fmt.Sprintf("%s-result-table", prefix), resp.Data.ResultTableIds)
	span.Set(fmt.Sprintf("%s-bk-biz-ids", prefix), resp.Data.BkBizIDs)
	spanSetVmQueryClusterIfPresent(span, prefix, resp.Data.VmQueryCluster)

	if len(resp.Data.List) > 0 {
		data := resp.Data.List[0].Data
		seriesNum := 0
		pointNum := 0
		isPartial := resp.Data.List[0].IsPartial

		matrix := make(promql.Matrix, 0, len(data.Result))
		salted := make([]bool, 0, len(data.Result))
		strippedAny := false
		for _, series := range data.Result {
			seriesLabels, stripped := systemlabel.Labels(series.Metric, keep)

			points := make([]promql.Point, 0)
			if data.ResultType == VectorType {
				nt, nv, err := series.Value.Point()
				if err != nil {
					_ = metadata.NewMessage(
						metadata.MsgQueryVictoriaMetrics,
						"值格式解析异常",
					).Error(ctx, err)
					continue
				}
				points = append(points, promql.Point{
					T: nt,
					V: nv,
				})
			} else {
				for _, value := range series.Values {
					nt, nv, err := value.Point()
					if err != nil {
						_ = metadata.NewMessage(
							metadata.MsgQueryVictoriaMetrics,
							"值格式解析异常",
						).Error(ctx, err)
						continue
					}
					points = append(points, promql.Point{
						T: nt,
						V: nv,
					})
				}
			}
			matrix = append(matrix, promql.Series{
				Metric: seriesLabels,
				Points: points,
			})
			salted = append(salted, stripped)
			strippedAny = strippedAny || stripped

			seriesNum++
			pointNum += len(points)
		}

		span.Set("resp-series-num", seriesNum)
		span.Set("resp-point-num", pointNum)
		if strippedAny {
			metric.SystemLabelAdd(ctx, metric.SystemLabelStripped)
			var (
				merged     bool
				collisions int
			)
			if matrix, merged, collisions = systemlabel.MergeMatrix(matrix, salted, !relabeled); merged {
				metric.SystemLabelAdd(ctx, metric.SystemLabelMerged)
			}
			metric.SystemLabelAddN(ctx, collisionAction(relabeled), collisions)
		}
		return matrix, isPartial, nil
	}

	return nil, false, nil
}

// collisionAction names a salted-series collision by whether the expression rewrote labels itself.
func collisionAction(relabeled bool) string {
	if relabeled {
		return metric.SystemLabelSaltedCollisionRelabel
	}
	return metric.SystemLabelSaltedCollision
}

// responseError 让即时查询和区间查询把同一种后端拒收归为同一类错误。
// resp.Message 已由调用方写在外层，错误详情只带 resp.Errors.Error（网关在这里给出上限与预估大小）。
func responseError(resp *VmResponse) error {
	if isResponseBodyTooLarge(resp.Message) || isResponseBodyTooLarge(resp.Errors.Error) {
		return &metadata.BackendResponseTooLargeError{Message: resp.Errors.Error}
	}
	if isSampleLimitExceeded(resp.Message) || isSampleLimitExceeded(resp.Errors.Error) {
		return &metadata.BackendSampleLimitError{Message: resp.Errors.Error}
	}
	return metadata.ErrorWithCauses(resp.Errors.Error, vmBodyFailure(resp))
}

// isSampleLimitExceeded 认 VictoriaMetrics 拒绝查询时报错里写出的参数名，BKBase 原样转回这段报错。
func isSampleLimitExceeded(message string) bool {
	return strings.Contains(message, "-search.maxSamplesPerQuery")
}

// spanSetBkBaseFailure 在查询 span 上记下 BKBase 对失败查询的应答码和它自己的查询 ID，用来到 BKBase 侧找到同一次查询。
func spanSetBkBaseFailure(span *trace.Span, code, queryID string) {
	if code != "" {
		span.Set("bkbase-code", code)
	}
	if queryID != "" {
		span.Set("bkbase-query-id", queryID)
	}
}

func isResponseBodyTooLarge(message string) bool {
	return strings.Contains(strings.ToLower(message), "response body size exceeds")
}

func (i *Instance) labelFormat(ctx context.Context, resp *VmLableValuesResponse, span *trace.Span) ([]string, error) {
	if !resp.Result || resp.Code != OK {
		spanSetBkBaseFailure(span, resp.Code, resp.Errors.QueryId)
	}
	if !resp.Result {
		return nil, metadata.ErrorWithCauses(fmt.Sprintf(
			"%s, %s, %s", resp.Message, resp.Errors.Error, resp.Errors.QueryId,
		), vmBodyFailure(resp))
	}
	if resp.Code != OK {
		err := metadata.NewMessage(
			metadata.MsgQueryVictoriaMetrics,
			"查询异常 %s, %s, %s",
			resp.Message, resp.Errors.Error, resp.Errors.QueryId,
		).Error(ctx, nil)
		return nil, metadata.ErrorWithCauses(err.Error(), vmBodyFailure(resp))
	}

	prefix := "vm-data"
	span.Set(fmt.Sprintf("%s-list-num", prefix), len(resp.Data.List))
	span.Set(fmt.Sprintf("%s-cluster", prefix), resp.Data.Cluster)
	span.Set(fmt.Sprintf("%s-sql", prefix), resp.Data.SQL)
	span.Set(fmt.Sprintf("%s-device", prefix), resp.Data.Device)
	span.Set(fmt.Sprintf("%s-elapsed-time", prefix), resp.Data.BksqlCallElapsedTime)
	span.Set(fmt.Sprintf("%s-total-records", prefix), resp.Data.TotalRecords)
	span.Set(fmt.Sprintf("%s-result-table", prefix), resp.Data.ResultTableIds)
	span.Set(fmt.Sprintf("%s-bk-biz-ids", prefix), resp.Data.BkBizIDs)
	spanSetVmQueryClusterIfPresent(span, prefix, resp.Data.VmQueryCluster)

	lbsMap := set.New[string]()
	for _, d := range resp.Data.List {
		for _, v := range d.Data {
			lbsMap.Add(v)
		}
	}

	lbl := lbsMap.ToArray()
	sort.Strings(lbl)
	return lbl, nil
}

func (i *Instance) seriesFormat(ctx context.Context, resp *VmSeriesResponse, span *trace.Span) ([]map[string]string, error) {
	if failure := vmBodyFailure(resp); failure != nil {
		spanSetBkBaseFailure(span, resp.Code, resp.Errors.QueryId)
		return nil, metadata.ErrorWithCauses(resp.Message, failure)
	}

	prefix := "vm-data"
	span.Set(fmt.Sprintf("%s-list-num", prefix), len(resp.Data.List))
	span.Set(fmt.Sprintf("%s-cluster", prefix), resp.Data.Cluster)
	span.Set(fmt.Sprintf("%s-sql", prefix), resp.Data.SQL)
	span.Set(fmt.Sprintf("%s-device", prefix), resp.Data.Device)
	span.Set(fmt.Sprintf("%s-elapsed-time", prefix), resp.Data.BksqlCallElapsedTime)
	span.Set(fmt.Sprintf("%s-total-records", prefix), resp.Data.TotalRecords)
	span.Set(fmt.Sprintf("%s-result-table", prefix), resp.Data.ResultTableIds)
	span.Set(fmt.Sprintf("%s-bk-biz-ids", prefix), resp.Data.BkBizIDs)
	spanSetVmQueryClusterIfPresent(span, prefix, resp.Data.VmQueryCluster)

	series := make([]map[string]string, 0)
	for _, d := range resp.Data.List {
		series = append(series, d.Data...)
	}

	return series, nil
}

// GetInstanceType 获取实例类型
func (i *Instance) InstanceType() string {
	return metadata.VictoriaMetricsStorageType
}

// nocache 判定
// VictoriaMetrics may adjust the returned timestamps if the number of returned data points exceeds 50 - see the corresponding comment in the code for details.
// This behaviour can be disabled by passing -search.disableCache command-line flag to VictoriaMetrics. Another option is to pass nocache=1 query arg to /api/v1/query_range.
// 在一些场景下，如果 step 不能被 start 整除，会导致返回的数据跟我们的开始时间无法对其，所以需要增肌 no-cache=1 参数，避免性能消耗过大，只处理 1m 以上的
func (i *Instance) noCache(ctx context.Context, start, step int64) int {
	// 精确网格查询不能使用会调整采样点的缓存，即使步长不足一分钟。
	if metadata.IsExactTimeGrid(ctx) {
		return 1
	}
	if step <= 0 {
		return 0
	}
	if start%step > 0 && step > 60 {
		return 1
	}
	return 0
}

// vmQuery
func (i *Instance) vmQuery(
	ctx context.Context, sql string, data vmAnswer, span *trace.Span,
) error {
	var (
		cancel        context.CancelFunc
		startAnaylize time.Time

		err error
	)

	user := *metadata.GetUser(ctx)

	ctx, cancel = context.WithTimeout(ctx, i.timeout)
	defer cancel()

	params := make(map[string]string)
	params["sql"] = sql
	params["prefer_storage"] = PreferStorage

	// body 增加 bkdata auth 信息
	auth, headers, err := bkapi.QueryAuthForUser(ctx, i.bkData, user, i.headers)
	if err != nil {
		return err
	}
	for k, v := range auth {
		params[k] = v
	}

	body, err := json.Marshal(params)
	if err != nil {
		return err
	}

	startAnaylize = time.Now()

	span.Set("query-source", user.Source)
	span.Set("query-space-uid", user.SpaceUID)
	span.Set("query-username", user.Name)

	span.Set("query-address", credential.RedactURL(i.url))

	requestOptions := curl.Options{
		UrlPath:          i.url,
		Body:             body,
		Headers:          bkapi.QueryHeadersForUser(user, headers),
		MaxResponseBytes: metadata.BackendResponseLimit(ctx),
		Attempt:          1,
	}
	size, err := i.curl.Request(ctx, curl.Post, requestOptions, data)
	retryReason := vmQuerySyncRetryReason(err)
	if retryReason != "" && ctx.Err() != nil {
		err = ctx.Err()
	}
	if retryReason != "" && ctx.Err() == nil {
		// 触发重试的那次是传输失败，在这里计；重试的那次按最终结果在下面计。
		metric.TsDBRequestInc(ctx, i.InstanceType(), err)
		span.Set("query-sync-retry.reason", retryReason)
		span.Set("query-sync-retry.first-response-bytes", size)

		// 仍使用同一查询截止时间；等待可被取消，避免超时后额外发起请求。
		timer := time.NewTimer(vmConnectionRetryDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			span.Set("query-sync-retry.outcome", "canceled")
			metric.VMQuerySyncRetryInc(ctx, "canceled", retryReason)
			return metadata.NewMessage(metadata.MsgQueryVictoriaMetrics, "查询异常").Error(ctx, ctx.Err())
		case <-timer.C:
		}
		if ctx.Err() != nil {
			span.Set("query-sync-retry.outcome", "canceled")
			metric.VMQuerySyncRetryInc(ctx, "canceled", retryReason)
			return metadata.NewMessage(metadata.MsgQueryVictoriaMetrics, "查询异常").Error(ctx, ctx.Err())
		}

		metric.VMQuerySyncRetryInc(ctx, "attempted", retryReason)
		requestOptions.Attempt = 2
		span.Set("query-sync-retry.attempts", 2)
		size, err = i.curl.Request(ctx, curl.Post, requestOptions, data)
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		if err == nil {
			span.Set("query-sync-retry.outcome", "recovered")
			metric.VMQuerySyncRetryInc(ctx, "recovered", retryReason)
		} else if ctx.Err() != nil {
			span.Set("query-sync-retry.outcome", "canceled")
			metric.VMQuerySyncRetryInc(ctx, "canceled", retryReason)
		} else {
			span.Set("query-sync-retry.outcome", "failed")
			metric.VMQuerySyncRetryInc(ctx, "failed", retryReason)
		}
	}
	// 每次请求按最终结果计一次：HTTP 层成功时，再看应答体里有没有报失败。
	metric.TsDBRequestInc(ctx, i.InstanceType(), vmRequestResult(err, data))
	if err != nil {
		return metadata.NewMessage(
			metadata.MsgQueryVictoriaMetrics,
			"查询异常",
		).Error(ctx, err)
	}

	queryCost := time.Since(startAnaylize)

	span.Set("query-cost", queryCost)
	span.Set("response-size", size)

	metric.TsDBRequestSecond(
		ctx, queryCost, i.InstanceType(), i.url,
	)
	metric.TsDBRequestBytes(ctx, size, i.InstanceType())
	return nil
}

// DirectQueryRange 查询范围数据
func (i *Instance) DirectQueryRange(
	ctx context.Context, promqlStr string,
	start, end time.Time, step time.Duration,
) (promql.Matrix, bool, error) {
	var (
		vmExpand *metadata.VmExpand

		vmResp = &VmResponse{}
		err    error
	)

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-query-range")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	vmExpand = metadata.GetExpand(ctx)

	noCache := i.noCache(ctx, start.Unix(), int64(step.Seconds()))

	span.Set("query-start", start)
	span.Set("query-start-unix", start.Unix())
	span.Set("query-end", end)
	span.Set("query-end-unix", end.Unix())
	span.Set("query-step", step)
	span.Set("query-step-unix", step.Seconds())
	span.Set("query-no-cache", noCache)
	span.Set("query-match", promqlStr)

	if vmExpand == nil || len(vmExpand.ResultTableList) == 0 {
		return promql.Matrix{}, false, nil
	}
	if err = i.checkConditionNumLimit(ctx, countVmExpandConditions(vmExpand)); err != nil {
		return promql.Matrix{}, false, err
	}

	span.Set("vm-expand-cluster-name", vmExpand.ClusterName)

	rangeLeftTime := end.Sub(start)
	metric.TsDBRequestRangeMinute(ctx, rangeLeftTime, i.InstanceType())

	paramsQueryRange := &ParamsQueryRange{
		BkBizID:          metadata.GetBkBizID(ctx),
		InfluxCompatible: i.influxCompatible,
		APIType:          APIQueryRange,
		APIParams: struct {
			Query   string `json:"query"`
			Start   int64  `json:"start"`
			End     int64  `json:"end"`
			Step    int64  `json:"step"`
			NoCache int    `json:"nocache"`
		}{
			Query:   promqlStr,
			Start:   start.Unix(),
			End:     end.Unix(),
			Step:    int64(step.Seconds()),
			NoCache: noCache,
		},
		UseNativeOr:           i.useNativeOr,
		MetricFilterCondition: vmExpand.MetricFilterCondition,
		ResultTableList:       vmExpand.ResultTableList,
		ClusterName:           i.getVMClusterName(vmExpand.ClusterName),
	}

	span.Set("query-cluster-name", paramsQueryRange.ClusterName)

	sql, err := json.Marshal(paramsQueryRange)
	if err != nil {
		return nil, false, err
	}

	// Taken before the storage call: the query params live in a cache whose entries expire (a minute by default), and a
	// query running longer would read fresh, empty params afterwards.
	keepLabels, relabels := keepSystemLabels(ctx), metadata.GetQueryParams(ctx).SystemLabelRelabels
	err = i.vmQuery(ctx, string(sql), vmResp, span)
	if err != nil {
		return nil, false, err
	}

	result, isPartial, err := i.matrixFormat(ctx, vmResp, span, keepLabels, relabels)

	var responseVMClusterList []string
	if vmResp.Data.VmQueryCluster != nil {
		responseVMClusterList = vmResp.Data.VmQueryCluster.StorageClusterList
	}
	missing := spanSetStorageListDiff(span, vmExpand.RtDetailList, responseVMClusterList)
	if err == nil {
		isPartial = vmResp.queryPartial(ctx, isPartial)
		if len(missing) > 0 {
			metadata.AddStorageCoverageReason(ctx, storageCoverageReason(missing))
		}
	}

	return result, isPartial, err
}

// queryPartial combines the VM partial flag with BKBase's per-RT errors.
func (resp *VmResponse) queryPartial(ctx context.Context, partial bool) bool {
	rtErrors := resp.Data.ResultTableErrorMap
	if len(rtErrors) == 0 {
		return partial
	}
	const maxRTDetails = 3
	tables := slices.Sorted(maps.Keys(rtErrors))
	var reasons []string
	if existing := metadata.GetStatus(ctx); existing != nil && existing.Message != "" {
		reasons = append(reasons, existing.Message)
	}
	for _, rt := range tables[:min(len(tables), maxRTDetails)] {
		reasons = append(reasons, rt+": "+rtErrors[rt])
	}
	if omitted := len(tables) - maxRTDetails; omitted > 0 {
		reasons = append(reasons, fmt.Sprintf("+%d RT", omitted))
	}
	metadata.SetStatus(ctx, metadata.QueryTsPartial, strings.Join(reasons, "; "))
	return true
}

// DirectQuery keeps the legacy instant-query interface and intentionally drops
// the partial bit. Named outputs use DirectQueryWithPartial below.
func (i *Instance) DirectQuery(ctx context.Context, promqlStr string, end time.Time) (promql.Vector, error) {
	result, _, err := i.DirectQueryWithPartial(ctx, promqlStr, end)
	return result, err
}

// DirectQueryWithPartial exposes the VM instant response's partial bit without
// changing the existing tsdb.Instance contract.
func (i *Instance) DirectQueryWithPartial(
	ctx context.Context, promqlStr string,
	end time.Time,
) (promql.Vector, bool, error) {
	var (
		vmExpand *metadata.VmExpand

		vmResp = &VmResponse{}
		err    error
	)

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-query")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	vmExpand = metadata.GetExpand(ctx)

	span.Set("query-end", end)
	span.Set("query-end-unix", end.Unix())
	span.Set("query-match", promqlStr)

	if vmExpand == nil || len(vmExpand.ResultTableList) == 0 {
		return promql.Vector{}, false, nil
	}
	if err = i.checkConditionNumLimit(ctx, countVmExpandConditions(vmExpand)); err != nil {
		return promql.Vector{}, false, err
	}

	span.Set("vm-expand-cluster-name", vmExpand.ClusterName)

	paramsQuery := &ParamsQuery{
		BkBizID:          metadata.GetBkBizID(ctx),
		InfluxCompatible: i.influxCompatible,
		APIType:          APIQuery,
		APIParams: struct {
			Query   string `json:"query"`
			Time    int64  `json:"time"`
			Timeout int64  `json:"timeout"`
		}{
			Query:   promqlStr,
			Time:    end.Unix(),
			Timeout: int64(i.timeout.Seconds()),
		},
		UseNativeOr:           i.useNativeOr,
		MetricFilterCondition: vmExpand.MetricFilterCondition,
		ResultTableList:       vmExpand.ResultTableList,
		ClusterName:           i.getVMClusterName(vmExpand.ClusterName),
	}

	span.Set("query-cluster-name", paramsQuery.ClusterName)

	sql, err := json.Marshal(paramsQuery)
	if err != nil {
		return nil, false, err
	}

	// Taken before the storage call, as in DirectQueryRange.
	keepLabels, relabels := keepSystemLabels(ctx), metadata.GetQueryParams(ctx).SystemLabelRelabels
	err = i.vmQuery(ctx, string(sql), vmResp, span)
	if err != nil {
		return nil, false, err
	}

	result, err := i.vectorFormat(ctx, vmResp, span, keepLabels, relabels)
	isPartial := len(vmResp.Data.List) > 0 && vmResp.Data.List[0].IsPartial

	var responseVMClusterList []string
	if vmResp.Data.VmQueryCluster != nil {
		responseVMClusterList = vmResp.Data.VmQueryCluster.StorageClusterList
	}
	missing := spanSetStorageListDiff(span, vmExpand.RtDetailList, responseVMClusterList)
	if err == nil {
		isPartial = vmResp.queryPartial(ctx, isPartial)
		if len(missing) > 0 {
			metadata.AddStorageCoverageReason(ctx, storageCoverageReason(missing))
		}
	}

	return result, isPartial, err
}

func (i *Instance) QuerySeries(ctx context.Context, query *metadata.Query, start, end time.Time) (series []map[string]string, err error) {
	resp := &VmSeriesResponse{}

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-instance-query-series")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	span.Set("query-info", query)
	span.Set("query-start", start)
	span.Set("query-end", end)

	span.Set("query-storage-name", query.StorageName)

	if query.VmRt == "" {
		return series, err
	}
	if err = i.checkConditionNumLimit(ctx, query.VmConditionNum); err != nil {
		return nil, err
	}

	paramsQuery := &ParamsSeries{
		BkBizID:          metadata.GetBkBizID(ctx),
		InfluxCompatible: i.influxCompatible,
		APIType:          APISeries,
		APIParams: struct {
			Match string `json:"match[]"`
			Start int64  `json:"start"`
			End   int64  `json:"end"`
			Limit int    `json:"limit"`
		}{
			Match: query.VmCondition.ToMatch(),
			Start: start.Unix(),
			End:   end.Unix(),
			Limit: query.Size,
		},
		UseNativeOr:     i.useNativeOr,
		ResultTableList: []string{query.VmRt},
		ClusterName:     i.getVMClusterName(query.StorageName),
	}

	span.Set("params-cluster-name", paramsQuery.ClusterName)

	sql, err := json.Marshal(paramsQuery)
	if err != nil {
		return series, err
	}

	err = i.vmQuery(ctx, string(sql), resp, span)
	if err != nil {
		return series, err
	}

	series, err = i.seriesFormat(ctx, resp, span)
	// The system label is listed only when the request names it (query.Source carries the requested keys), and hidden
	// only for a table that has had a switchover.
	if listingMaySalt(query) && systemlabel.Hidden(systemlabel.Salt, slices.Contains(query.Source, systemlabel.Salt)) {
		for _, s := range series {
			delete(s, systemlabel.Salt)
		}
	}
	return series, err
}

func (i *Instance) QueryLabelNames(ctx context.Context, query *metadata.Query, start, end time.Time) ([]string, error) {
	var (
		resp = &VmLableValuesResponse{}
		err  error
	)

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-query")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	span.Set("query-info", query)
	span.Set("query-start", start)
	span.Set("query-end", end)

	span.Set("query-storage-name", query.StorageName)

	if query.VmRt == "" {
		return nil, nil
	}
	if err = i.checkConditionNumLimit(ctx, query.VmConditionNum); err != nil {
		return nil, err
	}

	paramsQuery := &ParamsSeries{
		BkBizID:          metadata.GetBkBizID(ctx),
		InfluxCompatible: i.influxCompatible,
		APIType:          APILabelNames,
		APIParams: struct {
			Match string `json:"match[]"`
			Start int64  `json:"start"`
			End   int64  `json:"end"`
			Limit int    `json:"limit"`
		}{
			Match: query.VmCondition.ToMatch(),
			Start: start.Unix(),
			End:   end.Unix(),
			Limit: query.Size,
		},
		ResultTableList: []string{query.VmRt},
		ClusterName:     i.getVMClusterName(query.StorageName),
	}

	span.Set("params-cluster-name", paramsQuery.ClusterName)

	sql, err := json.Marshal(paramsQuery)
	if err != nil {
		return nil, err
	}

	err = i.vmQuery(ctx, string(sql), resp, span)
	if err != nil {
		return nil, err
	}

	names, err := i.labelFormat(ctx, resp, span)
	if err != nil {
		return nil, err
	}
	// The system label is not a dimension users pick; it is listed only by asking for its values explicitly. A table
	// that never had a switchover lists its labels as they are.
	if !listingMaySalt(query) {
		return names, nil
	}
	return systemlabel.WithoutSalt(names), nil
}

// keepSystemLabels tells the result paths to leave the system label in: the request decided it away
// (QueryParams.SystemLabelActive unset) or its expression uses the label itself.
func keepSystemLabels(ctx context.Context) bool {
	params := metadata.GetQueryParams(ctx)
	return !params.SystemLabelActive || params.KeepSystemLabels
}

// listingMaySalt decides for a series or label listing of one table: the switch is on and the table has a salt
// switchover. The time range is not looked at: VictoriaMetrics answers these listings from per-day or, over more than
// 40 days, global indexes, which reach outside the range asked for.
func listingMaySalt(query *metadata.Query) bool {
	return systemlabel.Enabled() && len(query.SaltSwitchovers) > 0
}

func (i *Instance) QueryLabelValues(ctx context.Context, query *metadata.Query, name string, start, end time.Time) (res []string, err error) {
	resp := &VmResponse{}

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-instance-label-values")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	span.Set("query-info", query)
	span.Set("query-name", name)
	span.Set("query-start", start)
	span.Set("query-end", end)

	if query.VmRt == "" {
		return nil, nil
	}
	if err = i.checkConditionNumLimit(ctx, query.VmConditionNum); err != nil {
		return nil, err
	}

	// 如果使用 end - start 作为 step，查询的时候会多查一个step的数据量，所以这里需要减少点数
	left := end.Sub(start)

	span.Set("query-left", left.String())

	if left.Hours() < 24 {
		step := int64(left.Seconds()) / 10
		if step < 60 {
			step = 60
		}
		span.Set("query-step", step)

		queryString := query.VmCondition.ToMatch()
		queryString = fmt.Sprintf(`count(%s) by (%s)`, queryString, name)
		if query.Size > 0 {
			queryString = fmt.Sprintf(`topk(%d, %s)`, query.Size, queryString)
		}

		span.Set("query-storage-name", query.StorageName)

		paramsQueryRange := &ParamsQueryRange{
			BkBizID:          metadata.GetBkBizID(ctx),
			InfluxCompatible: i.influxCompatible,
			APIType:          APIQueryRange,
			APIParams: struct {
				Query   string `json:"query"`
				Start   int64  `json:"start"`
				End     int64  `json:"end"`
				Step    int64  `json:"step"`
				NoCache int    `json:"nocache"`
			}{
				Query: queryString,
				Start: start.Unix(),
				End:   end.Unix(),
				Step:  step,
			},
			ResultTableList: []string{query.VmRt},
			ClusterName:     i.getVMClusterName(query.StorageName),
		}

		span.Set("params-cluster-name", paramsQueryRange.ClusterName)

		sql, err := json.Marshal(paramsQueryRange)
		if err != nil {
			return nil, err
		}

		err = i.vmQuery(ctx, string(sql), resp, span)
		if err == nil {
			// count(...) by (name): the only label is the requested one, the system label included when asked for.
			series, _, err := i.matrixFormat(ctx, resp, span, true, false)
			if err == nil {
				lbsMap := set.New[string]()
				for _, s := range series {
					for _, l := range s.Metric {
						if l.Name == name {
							lbsMap.Add(l.Value)
						}
					}
				}

				return lbsMap.ToArray(), nil
			}
		}
	}

	// 如果 tag values 超过 24h 或者报错的话，则跳转到 DirectLabelValues 查询
	matcher, _ := labels.NewMatcher(labels.MatchEqual, labels.MetricName, metadata.DefaultReferenceName)

	// 构建新的 ctx 进行缓存写入，避免影响原查询，因为会有多个查询并发
	// 浅拷贝 User 避免 SetUser 修改原指针（HashID 字段会被原地改写），防止并发场景下的 data race
	origUser := metadata.GetUser(ctx)
	clonedUser := new(metadata.User)
	*clonedUser = *origUser
	ctx = metadata.InitHashID(ctx)
	metadata.SetUser(ctx, clonedUser)
	metadata.SetExpand(ctx, query.VMExpand())

	return i.DirectLabelValues(ctx, name, start, end, query.Size, matcher)
}

func (i *Instance) DirectLabelNames(ctx context.Context, start, end time.Time, matchers ...*labels.Matcher) ([]string, error) {
	// TODO implement me
	panic("implement me")
}

func (i *Instance) DirectLabelValues(ctx context.Context, name string, start, end time.Time, limit int, matchers ...*labels.Matcher) (list []string, err error) {
	var (
		vmExpand *metadata.VmExpand
		resp     = &VmLableValuesResponse{}
	)

	ctx, span := trace.NewSpan(ctx, "victoria-metrics-instance-direct-label-values")
	defer span.End(&err)
	span.Set("query-bk-biz-id", metadata.GetBkBizID(ctx))

	vmExpand = metadata.GetExpand(ctx)
	if vmExpand == nil {
		return list, err
	}
	if err = i.checkConditionNumLimit(ctx, countVmExpandConditions(vmExpand)); err != nil {
		return nil, err
	}

	metricName := function.MatcherToMetricName(matchers...)
	if metricName == "" {
		return list, err
	}

	var match strings.Builder
	if filter, ok := vmExpand.MetricFilterCondition[metricName]; ok {
		match.WriteString("{")
		match.WriteString(filter)
		match.WriteString("}")
	}

	if match.Len() == 0 {
		return list, err
	}

	paramsQuery := &ParamsLabelValues{
		BkBizID:          metadata.GetBkBizID(ctx),
		InfluxCompatible: i.influxCompatible,
		APIType:          APILabelValues,
		APIParams: struct {
			Label string `json:"label"`
			Match string `json:"match[]"`
			Start int64  `json:"start"`
			End   int64  `json:"end"`
			Limit int    `json:"limit"`
		}{
			Label: name,
			Match: match.String(),
			Limit: limit,
		},
		ResultTableList: vmExpand.ResultTableList,
		ClusterName:     i.getVMClusterName(vmExpand.ClusterName),
	}

	span.Set("query-label", name)
	span.Set("query-match", match.String())
	span.Set("query-limit", limit)
	span.Set("query-rt-list", vmExpand.ResultTableList)
	span.Set("query-start", start)
	span.Set("query-end", end)
	span.Set("query-cluster-name", paramsQuery.ClusterName)

	if start.Unix() > 0 {
		paramsQuery.APIParams.Start = start.Unix()
	}
	if end.Unix() > 0 {
		paramsQuery.APIParams.End = end.Unix()
	}

	sql, err := json.Marshal(paramsQuery)
	if err != nil {
		return list, err
	}

	err = i.vmQuery(ctx, string(sql), resp, span)
	if err != nil {
		return list, err
	}

	result, err := i.labelFormat(ctx, resp, span)

	var responseVMClusterList []string
	if resp != nil && resp.Data.VmQueryCluster != nil {
		responseVMClusterList = resp.Data.VmQueryCluster.StorageClusterList
	}
	spanSetStorageListDiff(span, vmExpand.RtDetailList, responseVMClusterList)

	return result, err
}

func (i *Instance) QueryExemplar(ctx context.Context, fields []string, query *metadata.Query, start, end time.Time, matchers ...*labels.Matcher) (*decoder.Response, error) {
	panic("implement me")
}
