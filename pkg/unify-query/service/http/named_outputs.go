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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	promPromql "github.com/prometheus/prometheus/promql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/downsample"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	uqPrometheus "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/prometheus"
)

// OutputState 表示单个命名输出的执行状态。
type OutputState string

const (
	OutputStateSuccess      OutputState = "SUCCESS"
	OutputStateSuccessEmpty OutputState = "SUCCESS_EMPTY"
	OutputStatePartial      OutputState = "PARTIAL"
	OutputStateError        OutputState = "ERROR"
)

// NamedOutputData 是 named_outputs/v1 的单个引用结果。
type NamedOutputData struct {
	// ReferenceName 对应请求 output_list 中的 reference_name。
	ReferenceName string `json:"reference_name" example:"A"`
	// State 取值为 SUCCESS、SUCCESS_EMPTY、PARTIAL 或 ERROR。
	State OutputState `json:"state" enums:"SUCCESS,SUCCESS_EMPTY,PARTIAL,ERROR" example:"SUCCESS"`
	// Tables 使用与旧 PromData.series 相同的序列结构。
	Tables []*TablesItem `json:"series"`
	// Status 保留本输出的路由或查询状态。
	Status *metadata.Status `json:"status,omitempty"`
	// IsPartial 表示本输出是否部分成功或失败。
	IsPartial bool `json:"is_partial"`
	// InvalidPoints 是被过滤的 NaN/Inf 点数。
	InvalidPoints int `json:"invalid_points"`
	// TruncatedDimensions 列出本输出里分组超出单次查询上限的维度，没有截断时不返回；截断不影响 status 和 is_partial。
	TruncatedDimensions []metadata.TruncatedDimension `json:"truncated_dimensions,omitempty"`
}

// NamedOutputsData 是显式请求 named_outputs/v1 时的响应。
type NamedOutputsData struct {
	// ContractVersion 固定为 named_outputs/v1。
	ContractVersion string `json:"contract_version" example:"named_outputs/v1" enums:"named_outputs/v1"`
	// Outputs 按请求 output_list 的顺序返回各引用结果。
	Outputs []NamedOutputData `json:"outputs"`
	// Status 聚合本次请求的部分成功或错误状态。
	Status *metadata.Status `json:"status,omitempty"`
	// IsPartial 任一输出为 PARTIAL/ERROR 时为 true。
	IsPartial bool `json:"is_partial"`
	// ResultTableID 是共享 QueryReference 的路由结果表并集。
	ResultTableID []string `json:"result_table_id"`
	TraceID       string   `json:"trace_id,omitempty"`
}

// QueryTsResponse 描述 /query/ts 的兼容响应：未指定 response_contract 时返回
// legacy PromData 字段；指定 named_outputs/v1 时返回 contract_version 和 outputs。
// Swagger 2.0 不支持 oneOf，因此这里用可选字段表达两种互斥形态。
type QueryTsResponse struct {
	// Series 是未指定 response_contract 时的旧单输出结果。
	Series []*TablesItem `json:"series,omitempty"`
	// ContractVersion 仅在 named_outputs/v1 响应中返回。
	ContractVersion string `json:"contract_version,omitempty" example:"named_outputs/v1" enums:"named_outputs/v1"`
	// Outputs 仅在 named_outputs/v1 响应中返回。
	Outputs       []NamedOutputData `json:"outputs,omitempty"`
	Status        *metadata.Status  `json:"status,omitempty"`
	TraceID       string            `json:"trace_id,omitempty"`
	IsPartial     bool              `json:"is_partial"`
	ResultTableID []string          `json:"result_table_id,omitempty"`
	// TruncatedDimensions 列出分组超出单次查询上限的维度，没有截断时不返回；named_outputs/v1 响应在各输出里返回；截断不影响 status 和 is_partial。
	TruncatedDimensions []metadata.TruncatedDimension `json:"truncated_dimensions,omitempty"`
}

type namedOutputSettings struct {
	MaxOutputs       int
	Timeout          time.Duration
	MaxSeries        int
	MaxPoints        int
	MaxCacheBytes    int64
	MaxResponseBytes int
}

func defaultNamedOutputSettings() namedOutputSettings {
	return namedOutputSettings{
		MaxOutputs:       4,
		Timeout:          30 * time.Second,
		MaxSeries:        10000,
		MaxPoints:        1000000,
		MaxCacheBytes:    64 * 1024 * 1024,
		MaxResponseBytes: 16 * 1024 * 1024,
	}
}

func getNamedOutputSettings() namedOutputSettings {
	settings := namedOutputSettingsSnapshot.Load()
	if settings == nil {
		return defaultNamedOutputSettings()
	}
	return *settings
}

type namedOutputExecutor func(context.Context, structured.QueryOutput) (any, bool, error)

type prefetchedNamedOutput struct {
	index   int
	ctx     context.Context
	result  any
	partial bool
	err     error
}

func prefetchOptionalNamedOutputs(
	ctx context.Context,
	query *structured.QueryTs,
	order []int,
	execute namedOutputExecutor,
) chan prefetchedNamedOutput {
	results := make(chan prefetchedNamedOutput, len(order))
	semaphore := make(chan struct{}, 2)
	for _, index := range order {
		go func(index int) {
			outputCtx := metadata.WithStatusScope(metadata.WithNamedOutputScope(ctx, index), index)
			result := prefetchedNamedOutput{index: index, ctx: outputCtx}
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				result.err = ctx.Err()
				results <- result
				return
			}
			if err := ctx.Err(); err != nil {
				result.err = err
				results <- result
				return
			}
			result.result, result.partial, result.err = execute(outputCtx, query.OutputList[index])
			results <- result
		}(index)
	}
	return results
}

func compileAndExecuteNamedOutput(
	ctx context.Context,
	compile func() (fmt.Stringer, error),
	execute func(context.Context, string) (any, bool, error),
) (any, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	expression, err := compile()
	if err != nil {
		return nil, false, err
	}
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	statement := expression.String()
	if err = ctx.Err(); err != nil {
		return nil, false, err
	}
	return execute(ctx, statement)
}

func recordNamedOutputState(ctx context.Context, state OutputState) {
	switch state {
	case OutputStateSuccess:
		metric.NamedOutputsOutputStateInc(ctx, metric.NamedOutputsOutputSuccess)
	case OutputStateSuccessEmpty:
		metric.NamedOutputsOutputStateInc(ctx, metric.NamedOutputsOutputSuccessEmpty)
	case OutputStatePartial:
		metric.NamedOutputsOutputStateInc(ctx, metric.NamedOutputsOutputPartial)
	case OutputStateError:
		metric.NamedOutputsOutputStateInc(ctx, metric.NamedOutputsOutputError)
	}
}

func namedOutputsValidationRejectReason(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "unsupported response_contract"):
		return metric.NamedOutputsRejectUnsupportedContract
	case strings.Contains(message, "output_list length"):
		return metric.NamedOutputsRejectOutputLimit
	default:
		return metric.NamedOutputsRejectValidation
	}
}

type namedOutputLimitError struct {
	name string
	max  int
}

func (e *namedOutputLimitError) Error() string {
	return fmt.Sprintf("named outputs exceed %s: %d", e.name, e.max)
}

type namedOutputBudget struct {
	settings        namedOutputSettings
	series          int
	points          int
	responsePayload int
}

func newNamedOutputBudget(settings namedOutputSettings) *namedOutputBudget {
	return &namedOutputBudget{settings: settings}
}

func (b *namedOutputBudget) reserveSeries(ctx context.Context, responsePayload int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.series++
	if b.settings.MaxSeries > 0 && b.series > b.settings.MaxSeries {
		return &namedOutputLimitError{name: "max_series", max: b.settings.MaxSeries}
	}
	return b.reserveResponsePayload(ctx, responsePayload)
}

func (b *namedOutputBudget) reservePoint(ctx context.Context, responsePayload int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.points++
	if b.settings.MaxPoints > 0 && b.points > b.settings.MaxPoints {
		return &namedOutputLimitError{name: "max_points", max: b.settings.MaxPoints}
	}
	return b.reserveResponsePayload(ctx, responsePayload)
}

func (b *namedOutputBudget) reserveResponsePayload(ctx context.Context, bytes int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.responsePayload += bytes
	if b.settings.MaxResponseBytes > 0 && b.responsePayload > b.settings.MaxResponseBytes {
		return &namedOutputLimitError{name: "max_response_bytes", max: b.settings.MaxResponseBytes}
	}
	return nil
}

func namedPointResponseBytes(point promPromql.Point) int {
	return len(strconv.FormatInt(point.T, 10)) + len(strconv.FormatFloat(point.V, 'g', -1, 64)) + 3
}

func namedMetricResponseBytes(metric labels.Labels) int {
	bytes := 0
	for _, label := range metric {
		bytes += len(label.Name) + len(label.Value) + 6
	}
	return bytes
}

func namedResultToPromData(
	result any,
	resultColumns []string,
	decodeFunc func(string) string,
	orderBy structured.OrderBy,
) (*PromData, int, int, int, error) {
	return namedResultToPromDataWithBudget(
		context.Background(), result, resultColumns, decodeFunc, orderBy, newNamedOutputBudget(namedOutputSettings{}),
	)
}

func namedResultToPromDataWithBudget(
	ctx context.Context,
	result any,
	resultColumns []string,
	decodeFunc func(string) string,
	orderBy structured.OrderBy,
	budget *namedOutputBudget,
) (*PromData, int, int, int, error) {
	tables := promql.NewTables()
	seriesCount := 0
	pointsCount := 0
	invalidPoints := 0

	switch value := result.(type) {
	case promPromql.Matrix:
		tableIndex := 0
		for _, series := range value {
			if err := budget.reserveSeries(ctx, namedMetricResponseBytes(series.Metric)); err != nil {
				return nil, seriesCount, pointsCount, invalidPoints, err
			}
			seriesCount++
			points := make([]promPromql.Point, 0, len(series.Points))
			for _, point := range series.Points {
				if point.H == nil && (math.IsInf(point.V, 0) || math.IsNaN(point.V)) {
					if err := budget.reservePoint(ctx, 0); err != nil {
						return nil, seriesCount, pointsCount, invalidPoints, err
					}
					invalidPoints++
					continue
				}
				if err := budget.reservePoint(ctx, namedPointResponseBytes(point)); err != nil {
					return nil, seriesCount, pointsCount, invalidPoints, err
				}
				points = append(points, point)
				pointsCount++
			}
			if len(points) == 0 {
				continue
			}
			series.Points = points
			tables.Add(promql.NewTable(tableIndex, series, decodeFunc))
			if err := ctx.Err(); err != nil {
				return nil, seriesCount, pointsCount, invalidPoints, err
			}
			tableIndex++
		}
	case promPromql.Vector:
		tableIndex := 0
		for _, sample := range value {
			if err := budget.reserveSeries(ctx, namedMetricResponseBytes(sample.Metric)); err != nil {
				return nil, seriesCount, pointsCount, invalidPoints, err
			}
			seriesCount++
			if sample.H == nil && (math.IsInf(sample.V, 0) || math.IsNaN(sample.V)) {
				if err := budget.reservePoint(ctx, 0); err != nil {
					return nil, seriesCount, pointsCount, invalidPoints, err
				}
				invalidPoints++
				continue
			}
			if err := budget.reservePoint(ctx, namedPointResponseBytes(sample.Point)); err != nil {
				return nil, seriesCount, pointsCount, invalidPoints, err
			}
			tables.Add(promql.NewTableWithSample(tableIndex, sample, decodeFunc))
			if err := ctx.Err(); err != nil {
				return nil, seriesCount, pointsCount, invalidPoints, err
			}
			tableIndex++
			pointsCount++
		}
	default:
		return nil, 0, 0, 0, fmt.Errorf("data type wrong: %T", result)
	}
	sortTablesByOrderBy(tables, orderBy)

	data := NewPromData(resultColumns)
	if err := ctx.Err(); err != nil {
		return nil, seriesCount, pointsCount, invalidPoints, err
	}
	if err := data.Fill(tables); err != nil {
		return nil, 0, 0, 0, err
	}
	return data, seriesCount, pointsCount, invalidPoints, nil
}

func marshalNamedResponse(ctx context.Context, response *NamedOutputsData) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return encoded, nil
}

func ensureNamedResponseWithinLimit(ctx context.Context, response *NamedOutputsData, maxBytes int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if maxBytes <= 0 {
		return nil
	}
	encoded, err := marshalNamedResponse(ctx, response)
	if err != nil {
		return err
	}
	if len(encoded) > maxBytes {
		return &namedOutputLimitError{name: "max_response_bytes", max: maxBytes}
	}
	return nil
}

func marshalNamedResponseWithinLimit(response *NamedOutputsData, maxBytes int) ([]byte, error) {
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && len(encoded) > maxBytes {
		return nil, &namedOutputLimitError{name: "max_response_bytes", max: maxBytes}
	}
	return encoded, nil
}

func namedOutputOrder(query *structured.QueryTs) []int {
	order := make([]int, 0, len(query.OutputList))
	for index := range query.OutputList {
		if query.OutputList[index].ReferenceName == query.LegacyOutputRef {
			order = append(order, index)
			break
		}
	}
	for index := range query.OutputList {
		if query.OutputList[index].ReferenceName != query.LegacyOutputRef {
			order = append(order, index)
		}
	}
	return order
}

func markNamedOutputsRemainingError(
	ctx context.Context,
	response *NamedOutputsData,
	executionOrder []int,
	from int,
	cause error,
) {
	for _, index := range executionOrder[from:] {
		status := &metadata.Status{Code: "ERROR", Message: cause.Error()}
		response.Outputs[index].Status = status
		response.Outputs[index].IsPartial = true
		recordNamedOutputState(ctx, OutputStateError)
	}
	response.IsPartial = true
	response.Status = &metadata.Status{Code: "ERROR", Message: cause.Error()}
}

func executeNamedOutputsWith(
	ctx context.Context,
	query *structured.QueryTs,
	settings namedOutputSettings,
	routeInfo []metadata.RouteInfo,
	traceID string,
	execute namedOutputExecutor,
) (*NamedOutputsData, error) {
	return executeNamedOutputsWithRoutes(ctx, query, settings, func() []metadata.RouteInfo { return routeInfo }, traceID, execute)
}

func executeNamedOutputsWithRoutes(
	ctx context.Context,
	query *structured.QueryTs,
	settings namedOutputSettings,
	routeInfo func() []metadata.RouteInfo,
	traceID string,
	execute namedOutputExecutor,
) (*NamedOutputsData, error) {
	return executeNamedOutputsWithRoutesMode(ctx, query, settings, routeInfo, traceID, execute, false)
}

func executeNamedOutputsWithRoutesMode(
	ctx context.Context,
	query *structured.QueryTs,
	settings namedOutputSettings,
	routeInfo func() []metadata.RouteInfo,
	traceID string,
	execute namedOutputExecutor,
	parallelOptional bool,
) (*NamedOutputsData, error) {
	response := &NamedOutputsData{
		ContractVersion: structured.NamedOutputsV1,
		Outputs:         make([]NamedOutputData, len(query.OutputList)),
		ResultTableID:   resultTableIDFromRouteInfo(routeInfo()),
		TraceID:         traceID,
	}
	for index, output := range query.OutputList {
		response.Outputs[index] = NamedOutputData{
			ReferenceName: output.ReferenceName,
			State:         OutputStateError,
			Tables:        make([]*TablesItem, 0),
		}
	}
	if err := ensureNamedResponseWithinLimit(ctx, response, settings.MaxResponseBytes); err != nil {
		return nil, err
	}

	budget := newNamedOutputBudget(settings)
	successCount := 0
	deadlineConverged := false
	executionOrder := namedOutputOrder(query)
	var prefetched chan prefetchedNamedOutput
	pendingPrefetch := 0
	var cancelPrefetch context.CancelFunc
	drainPrefetch := func() {
		if cancelPrefetch != nil {
			cancelPrefetch()
			cancelPrefetch = nil
		}
		for pendingPrefetch > 0 {
			output := <-prefetched
			pendingPrefetch--
			if owned, ok := output.result.(*ownedQueryResult); ok && owned.release != nil {
				owned.release()
			}
		}
	}
	defer drainPrefetch()
	for position := range executionOrder {
		if parallelOptional && position == 1 && ctx.Err() == nil {
			prefetchCtx, cancel := context.WithCancel(ctx)
			// drainPrefetch cancels it first on every exit; the defer only makes
			// that visible where the context is created. Cancelling twice is a no-op.
			defer cancel()
			cancelPrefetch = cancel
			prefetched = prefetchOptionalNamedOutputs(prefetchCtx, query, executionOrder[1:], execute)
			pendingPrefetch = len(executionOrder) - 1
		}
		index := executionOrder[position]
		if err := ctx.Err(); err != nil {
			markNamedOutputsRemainingError(ctx, response, executionOrder, position, err)
			deadlineConverged = true
			break
		}

		var outputCtx context.Context
		var result any
		var isPartial bool
		var executeErr error
		if prefetched != nil && position > 0 {
			outputResult := <-prefetched
			pendingPrefetch--
			for next := position; next < len(executionOrder); next++ {
				if executionOrder[next] == outputResult.index {
					executionOrder[position], executionOrder[next] = executionOrder[next], executionOrder[position]
					break
				}
			}
			index = outputResult.index
			outputCtx, result, isPartial, executeErr = outputResult.ctx, outputResult.result, outputResult.partial, outputResult.err
		} else {
			// Serial outputs also own mutable routing metadata. Status isolation
			// alone would leave their VM expansion in the parent request.
			outputCtx = metadata.WithStatusScope(metadata.WithNamedOutputScope(ctx, index), index)
			result, isPartial, executeErr = execute(outputCtx, query.OutputList[index])
		}
		output := query.OutputList[index]
		if executeErr != nil {
			if owned, ok := result.(*ownedQueryResult); ok && owned.release != nil {
				owned.release()
			}
			if err := ctx.Err(); err != nil {
				markNamedOutputsRemainingError(ctx, response, executionOrder, position, err)
				deadlineConverged = true
				break
			}
			var selectorLimit *uqPrometheus.SelectorCacheLimitError
			if errors.As(executeErr, &selectorLimit) {
				recordNamedOutputState(ctx, OutputStateError)
				return nil, executeErr
			}
			response.Outputs[index].Status = &metadata.Status{Code: "ERROR", Message: executeErr.Error()}
			response.Outputs[index].IsPartial = true
			response.IsPartial = true
			response.Status = response.Outputs[index].Status
			recordNamedOutputState(ctx, OutputStateError)
			if err := ensureNamedResponseWithinLimit(ctx, response, settings.MaxResponseBytes); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if position+1 < len(executionOrder) {
						markNamedOutputsRemainingError(ctx, response, executionOrder, position+1, ctxErr)
					}
					deadlineConverged = true
					break
				}
				return nil, err
			}
			continue
		}

		var releaseResult func()
		if owned, ok := result.(*ownedQueryResult); ok {
			result = owned.value
			releaseResult = owned.release
		}
		data, _, outputPoints, invalidPoints, convertErr := func() (*PromData, int, int, int, error) {
			if releaseResult != nil {
				defer releaseResult()
			}
			return namedResultToPromDataWithBudget(
				outputCtx,
				result,
				query.ResultColumns,
				metadata.GetFieldFormat(outputCtx).DecodeFunc(),
				query.OrderBy,
				budget,
			)
		}()
		if convertErr != nil {
			if err := ctx.Err(); err != nil {
				markNamedOutputsRemainingError(ctx, response, executionOrder, position, err)
				deadlineConverged = true
				break
			}
			if _, isLimit := convertErr.(*namedOutputLimitError); isLimit {
				recordNamedOutputState(ctx, OutputStateError)
				return nil, convertErr
			}
			response.Outputs[index].Status = &metadata.Status{Code: "ERROR", Message: convertErr.Error()}
			response.Outputs[index].IsPartial = true
			response.IsPartial = true
			response.Status = response.Outputs[index].Status
			recordNamedOutputState(ctx, OutputStateError)
			if err := ensureNamedResponseWithinLimit(ctx, response, settings.MaxResponseBytes); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if position+1 < len(executionOrder) {
						markNamedOutputsRemainingError(ctx, response, executionOrder, position+1, ctxErr)
					}
					deadlineConverged = true
					break
				}
				return nil, err
			}
			continue
		}

		if ok, factor, downSampleErr := downsample.CheckDownSampleRange(
			metadata.GetQueryParams(outputCtx).Step.String(),
			query.DownSampleRange,
		); ok && downSampleErr == nil {
			data.Downsample(factor)
			if err := ctx.Err(); err != nil {
				markNamedOutputsRemainingError(ctx, response, executionOrder, position, err)
				deadlineConverged = true
				break
			}
		}

		status := metadata.GetStatus(outputCtx)
		state := OutputStateSuccess
		if outputPoints == 0 {
			state = OutputStateSuccessEmpty
		}
		if isPartial || status != nil {
			state = OutputStatePartial
			isPartial = true
			response.IsPartial = true
			if response.Status == nil {
				response.Status = status
			}
		}
		response.Outputs[index] = NamedOutputData{
			ReferenceName: output.ReferenceName,
			State:         state,
			Tables:        data.Tables,
			Status:        status,
			IsPartial:     isPartial,
			InvalidPoints: invalidPoints,

			TruncatedDimensions: metadata.GetTruncatedDimensions(outputCtx),
		}
		recordNamedOutputState(ctx, state)
		successCount++
		if err := ensureNamedResponseWithinLimit(ctx, response, settings.MaxResponseBytes); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && position+1 < len(executionOrder) {
				markNamedOutputsRemainingError(ctx, response, executionOrder, position+1, ctxErr)
				deadlineConverged = true
				break
			}
			return nil, err
		}
	}
	drainPrefetch()

	if successCount == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("all named outputs failed")
	}
	response.ResultTableID = resultTableIDFromRouteInfo(routeInfo())
	var encoded []byte
	var err error
	if deadlineConverged {
		encoded, err = marshalNamedResponseWithinLimit(response, settings.MaxResponseBytes)
	} else {
		if err = ensureNamedResponseWithinLimit(ctx, response, settings.MaxResponseBytes); err == nil {
			encoded, err = marshalNamedResponse(ctx, response)
		}
	}
	if err != nil {
		return nil, err
	}
	seriesCount := 0
	pointsCount := 0
	for _, output := range response.Outputs {
		seriesCount += len(output.Tables)
		for _, table := range output.Tables {
			pointsCount += len(table.Values)
		}
	}
	metric.NamedOutputsResultSizeObserve(ctx, seriesCount, pointsCount)
	metric.NamedOutputsResponseBytesObserve(ctx, len(encoded))
	if !deadlineConverged {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return response, nil
}
