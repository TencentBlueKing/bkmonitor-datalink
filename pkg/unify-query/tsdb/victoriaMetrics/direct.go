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
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

// 所有入口共用已生成的 BKBase DSL，保留每个 API 原有的参数和 RT 顺序。
type vmDSL struct {
	API        string            `json:"api_type"`
	Params     map[string]any    `json:"api_params"`
	Cluster    string            `json:"cluster_name"`
	Biz        string            `json:"bk_biz_id"`
	Tables     []string          `json:"result_table_list"`
	Conditions map[string]string `json:"metric_filter_condition"`
	NativeOr   bool              `json:"use_native_or"`
	Influx     bool              `json:"influx_compatible"`
}

func (d vmDSL) storage(tenant string, expand *metadata.VmExpand) *redis.Storage {
	stores := tsdb.VMStorages()
	if d.Cluster != "" {
		return stores[[2]string{tenant, d.Cluster}]
	}
	if expand == nil {
		return nil
	}
	// 优先指定业务，其次业务 ID 字典序，同业务或全无业务时取首个 RT。
	var selected *redis.Storage
	best := ""
	for _, rt := range d.Tables {
		s := stores[[2]string{tenant, expand.RtDetailList[rt].StorageName}]
		if s == nil {
			return nil
		}
		if selected == nil {
			selected = s
		}
		if s.VMQuery.BizID == nil {
			continue
		}
		id := strconv.FormatInt(*s.VMQuery.BizID, 10)
		if best == "" || (best != d.Biz && (id == d.Biz || id < best)) {
			best, selected = id, s
		}
	}
	return selected
}

// 与 BKBase V4 使用相同的秒数阈值，未配置或解析失败时沿用其默认值。
func vmHistoryStartThreshold() int64 {
	seconds, err := strconv.ParseInt(os.Getenv("VM_HISTORY_START_THRESHOLD"), 10, 64)
	if err != nil {
		return 86400
	}
	return seconds
}

func (d vmDSL) host(q *redis.VMQuery, source string, now int64) string {
	host := q.CommonSelectHost
	if host == "" || d.Cluster != "" {
		host = q.SelectHost
	}
	if q.StrategySelectHost != "" && strings.Contains(strings.ToLower(source), "strategy:") {
		host = q.StrategySelectHost
	}
	if start, ok := d.Params["start"].(float64); ok && q.HistorySelectHost != "" && now-int64(start) > vmHistoryStartThreshold() {
		host = q.HistorySelectHost
	}
	return host
}

// 在选择器上展开引用，避免改写同名的标签、聚合维度或字符串参数。
// 每个 OR 分支都必须限定到已展开的 RT，无法保留作用域时交由 BKBase 处理。
func (d vmDSL) rewrite(input string) (string, bool) {
	expr, err := metricsql.Parse(input)
	if err != nil {
		return "", false
	}
	valid := true
	metricsql.VisitAll(expr, func(e metricsql.Expr) {
		m, ok := e.(*metricsql.MetricExpr)
		if !ok || !valid {
			return
		}
		if d.NativeOr && len(m.LabelFilterss) == 1 && len(m.LabelFilterss[0]) == 1 {
			f := m.LabelFilterss[0][0]
			if condition := d.Conditions[f.Value]; f.Label == "__name__" && !f.IsNegative && !f.IsRegexp && condition != "" {
				replacement, err := metricsql.Parse("{" + condition + "}")
				selector, ok := replacement.(*metricsql.MetricExpr)
				if err != nil || !ok {
					valid = false
					return
				}
				*m = *selector
			}
		}
		if len(m.LabelFilterss) == 0 {
			valid = false
			return
		}
		for _, group := range m.LabelFilterss {
			scoped := false
			for j := range group {
				f := &group[j]
				if f.Label == "result_table_id" && !f.IsNegative && !f.IsRegexp && slices.Contains(d.Tables, f.Value) {
					scoped = true
				}
				if d.Influx && f.IsRegexp {
					left, right := strings.HasPrefix(f.Value, "^"), strings.HasSuffix(f.Value, "$")
					if left && right {
						continue
					}
					f.Value = "(" + f.Value + ")"
					if !left {
						f.Value = ".*" + f.Value
					}
					if !right {
						f.Value += ".*"
					}
				}
			}
			if !scoped {
				valid = false
				return
			}
		}
	})
	return string(expr.AppendString(nil)), valid
}

type directRequest struct {
	address string
	form    url.Values
	storage *redis.Storage
	cluster *metadata.VmQueryCluster
}

func prepareDirect(ctx context.Context, sql, tenant, source string) (*directRequest, string) {
	var d vmDSL
	if json.Unmarshal([]byte(sql), &d) != nil {
		return nil, "invalid_dsl"
	}
	s := d.storage(tenant, metadata.GetExpand(ctx))
	if s == nil {
		return nil, "missing_storage"
	}
	host := d.host(s.VMQuery, source, time.Now().Unix())
	if host == "" || s.VMQuery.SelectPort <= 0 {
		return nil, "missing_endpoint"
	}
	key, path := "match[]", d.API
	switch d.API {
	case APIQuery, APIQueryRange:
		key = "query"
	case APILabelValues:
		label, _ := d.Params["label"].(string)
		if label == "" {
			return nil, "missing_label"
		}
		path = "label/" + url.PathEscape(label) + "/values"
	case APISeries, APILabelNames:
	default:
		return nil, "unsupported_api"
	}
	input, _ := d.Params[key].(string)
	query, ok := d.rewrite(input)
	if !ok {
		return nil, "unsupported_selector"
	}
	form := url.Values{}
	for k, v := range d.Params {
		if n, ok := v.(float64); ok {
			form.Set(k, strconv.FormatInt(int64(n), 10))
		} else {
			form.Set(k, fmt.Sprint(v))
		}
	}
	form.Set(key, query)
	address := "http://" + net.JoinHostPort(host, strconv.Itoa(s.VMQuery.SelectPort)) + "/select/0/prometheus/api/v1/" + path
	req := &directRequest{address: address, form: form, storage: s}
	if covered := s.VMQuery.CoverageByHost[host]; len(covered) > 0 {
		req.cluster = &metadata.VmQueryCluster{QueryCluster: host, StorageClusterList: covered}
	}
	return req, ""
}

var directClient = http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (r *directRequest) execute(ctx context.Context, answer vmAnswer, span *trace.Span) (err error) {
	started := time.Now()
	span.Set("query-address", r.address)
	defer func() {
		metric.TsDBRequestInc(ctx, metadata.VictoriaMetricsStorageType, err)
		metric.TsDBRequestSecond(ctx, time.Since(started), metadata.VictoriaMetricsStorageType, r.address)
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.address, strings.NewReader(r.form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(r.storage.Username, r.storage.Password)
	resp, err := directClient.Do(req)
	if err != nil {
		return curl.HandleClientError(ctx, metadata.MsgHttpCurl, r.address, err)
	}
	defer resp.Body.Close()
	first := time.Since(started)
	reader := io.Reader(resp.Body)
	limit := metadata.BackendResponseLimit(ctx)
	if limit > 0 {
		reader = io.LimitReader(reader, limit+1)
	}
	body, err := io.ReadAll(reader)
	metadata.RecordBackendRead(ctx, len(body), first)
	metric.TsDBRequestBytes(ctx, len(body), metadata.VictoriaMetricsStorageType)
	span.Set("response-size", len(body))
	if limit > 0 && int64(len(body)) > limit {
		metadata.MarkBackendResponseLimitExceeded(ctx)
		return &curl.ResponseBodyLimitError{Limit: limit}
	}
	if err != nil {
		return &metadata.BackendResponseError{Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &failure) != nil || failure.Error == "" {
			failure.Error = string(body)
		}
		cause := nativeFailure(failure.Error)
		return metadata.ErrorWithCauses(resp.Status+": "+cause.Error(), &metadata.BackendStatusError{Status: resp.StatusCode}, cause)
	}
	switch a := answer.(type) {
	case *VmResponse:
		a.Data.List, err = decodeNative[Data](body)
		a.Data.VmQueryCluster = r.cluster
		a.Result, a.Code = err == nil, OK
	case *VmSeriesResponse:
		a.Data.List, err = decodeNative[[]map[string]string](body)
		a.Data.VmQueryCluster = r.cluster
		a.Result, a.Code = err == nil, OK
	case *VmLableValuesResponse:
		a.Data.List, err = decodeNative[[]string](body)
		a.Data.VmQueryCluster = r.cluster
		a.Result, a.Code = err == nil, OK
	}
	return err
}

func decodeNative[T any](body []byte) ([]vmResult[T], error) {
	var result vmResult[T]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, &metadata.BackendResponseError{Err: err}
	}
	if result.Status == "" {
		return nil, &metadata.BackendResponseError{Err: fmt.Errorf("missing VM response status")}
	}
	if result.Status != "success" {
		return nil, nativeFailure(result.Error)
	}
	return []vmResult[T]{result}, nil
}

func nativeFailure(message string) error {
	if isSampleLimitExceeded(message) {
		return &metadata.BackendSampleLimitError{Message: message}
	}
	failure := &metadata.BackendBodyError{Code: "error", Message: message}
	switch reason := vmFailureWords.FindString(vmQuotedText.ReplaceAllString(message, "")); reason {
	case "timeout", "timed out":
		failure.Status = http.StatusGatewayTimeout
	case "":
	default:
		failure.Status = http.StatusBadGateway
	}
	return metadata.ErrorWithCauses("VM query failed: "+message, failure)
}
