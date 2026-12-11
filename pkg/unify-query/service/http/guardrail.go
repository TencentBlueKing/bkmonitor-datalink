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
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/featureFlag"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

const (
	QueryGuardrailMaxBodyBytesConfigPath       = "http.query.max_body_bytes"
	QueryGuardrailMaxConditionValuesConfigPath = "http.query.max_condition_values"
	QueryGuardrailMaxLogBytesConfigPath        = "http.query.max_log_bytes"

	// 请求体与单条件值数护栏默认关闭（0 表示仅采集成本画像、不硬拒绝），避免在缺乏历史分布依据前误伤存量查询；
	// 完成历史分布校准或应急止血时可通过配置热开。日志/Span 截断（16 KB）不影响查询语义，默认开启。
	DefaultQueryGuardrailMaxBodyBytes       = 0
	DefaultQueryGuardrailMaxConditionValues = 0
	DefaultQueryGuardrailMaxLogBytes        = 16 * 1024
)

var checkQueryGuardrailBypass = featureFlag.GetQueryGuardrailBypassFeatureFlag

type queryGuardrailSettings struct {
	maxBodyBytes       int
	maxConditionValues int
	maxLogBytes        int
}

func defaultQueryGuardrailSettings() *queryGuardrailSettings {
	return &queryGuardrailSettings{
		maxBodyBytes:       DefaultQueryGuardrailMaxBodyBytes,
		maxConditionValues: DefaultQueryGuardrailMaxConditionValues,
		maxLogBytes:        DefaultQueryGuardrailMaxLogBytes,
	}
}

func getQueryGuardrailSettings() queryGuardrailSettings {
	settings := queryGuardrailSettingsSnapshot.Load()
	if settings == nil {
		settings = defaultQueryGuardrailSettings()
	}
	return *settings
}

func requestAPIPath(c *gin.Context) string {
	if c == nil {
		return "unknown"
	}
	if p := c.FullPath(); p != "" {
		return p
	}
	if c.Request != nil && c.Request.URL != nil && c.Request.URL.Path != "" {
		return c.Request.URL.Path
	}
	return "unknown"
}

// readBoundedRequestBody 读取 HTTP 请求体，记录请求体字节画像并执行物理上限护栏。
// 命中上限且未通过 featureFlag 豁免时直接返回 QueryLimitError；若已豁免则继续读完剩余字节。
func readBoundedRequestBody(ctx context.Context, c *gin.Context) ([]byte, error) {
	if c == nil || c.Request == nil || c.Request.Body == nil {
		return nil, io.EOF
	}
	settings := getQueryGuardrailSettings()
	apiPath := requestAPIPath(c)
	user := metadata.GetUser(ctx)

	if settings.maxBodyBytes <= 0 {
		raw, err := io.ReadAll(c.Request.Body)
		if err != nil {
			return nil, err
		}
		metric.QueryRequestBodyBytesObserve(ctx, apiPath, user.Source, len(raw))
		return raw, nil
	}

	limit := int64(settings.maxBodyBytes)
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		if checkQueryGuardrailBypass(ctx) {
			rest, restErr := io.ReadAll(c.Request.Body)
			if restErr != nil {
				return nil, restErr
			}
			raw = append(raw, rest...)
			metric.QueryRequestBodyBytesObserve(ctx, apiPath, user.Source, len(raw))
			return raw, nil
		}
		metric.QueryRequestBodyBytesObserve(ctx, apiPath, user.Source, len(raw))
		metric.QueryGuardrailRejectInc(ctx, apiPath, user.Source, "max_body_bytes")
		return nil, metadata.NewQueryLimitError(
			"max_body_bytes",
			fmt.Sprintf("query request body exceeds limit of %d bytes", settings.maxBodyBytes),
		)
	}

	metric.QueryRequestBodyBytesObserve(ctx, apiPath, user.Source, len(raw))
	return raw, nil
}

func readBoundedQueryTs(
	ctx context.Context,
	c *gin.Context,
	policy tsDBMapPolicy,
	useNumber bool,
) (*structured.QueryTs, error) {
	raw, err := readBoundedRequestBody(ctx, c)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if useNumber {
		decoder.UseNumber()
	}
	return readQueryTs(ctx, c, policy, decoder)
}

func readBoundedQueryPromQL(ctx context.Context, c *gin.Context) (*structured.QueryPromQL, error) {
	raw, err := readBoundedRequestBody(ctx, c)
	if err != nil {
		return nil, err
	}
	queryPromQL := &structured.QueryPromQL{}
	if err = json.NewDecoder(bytes.NewReader(raw)).Decode(queryPromQL); err != nil {
		return nil, err
	}
	return queryPromQL, nil
}

// countRegexBranches 统计单个正则模式中未转义 '|' 分隔的分支数。
func countRegexBranches(pattern string) int {
	if pattern == "" {
		return 0
	}
	branches := 1
	escaped := false
	for i := 0; i < len(pattern); i++ {
		if escaped {
			escaped = false
			continue
		}
		if pattern[i] == '\\' {
			escaped = true
			continue
		}
		if pattern[i] == '|' {
			branches++
		}
	}
	return branches
}

func conditionFieldValueCount(field structured.ConditionField) int {
	count := len(field.Value)
	if field.Operator == structured.ConditionRegEqual || field.Operator == structured.ConditionNotRegEqual {
		for _, v := range field.Value {
			if branches := countRegexBranches(v); branches > count {
				count = branches
			}
		}
	}
	return count
}

func maxConditionValuesInQueryTs(queryTs *structured.QueryTs) (maxCount int, maxDim string) {
	if queryTs == nil {
		return 0, ""
	}
	checkField := func(f structured.ConditionField) {
		if c := conditionFieldValueCount(f); c > maxCount {
			maxCount = c
			maxDim = f.DimensionName
		}
	}
	for _, q := range queryTs.QueryList {
		if q == nil {
			continue
		}
		for _, f := range q.Conditions.FieldList {
			checkField(f)
		}
		for _, group := range q.TableIDConditions {
			for _, f := range group {
				checkField(f)
			}
		}
	}
	return maxCount, maxDim
}

// validateQueryTsGuardrail 记录单条件规模画像并在超限时拦截（支持 featureFlag 豁免）。
func validateQueryTsGuardrail(ctx context.Context, apiPath string, queryTs *structured.QueryTs) error {
	if queryTs == nil {
		return nil
	}
	settings := getQueryGuardrailSettings()
	user := metadata.GetUser(ctx)
	maxCount, maxDim := maxConditionValuesInQueryTs(queryTs)
	metric.QueryRequestMaxConditionValuesObserve(ctx, apiPath, user.Source, maxCount)

	if settings.maxConditionValues <= 0 || maxCount <= settings.maxConditionValues {
		return nil
	}
	if checkQueryGuardrailBypass(ctx) {
		return nil
	}
	metric.QueryGuardrailRejectInc(ctx, apiPath, user.Source, "max_condition_values")
	if maxDim != "" {
		return metadata.NewQueryLimitError(
			"max_condition_values",
			fmt.Sprintf("condition %q has %d values/branches, exceeding limit %d", maxDim, maxCount, settings.maxConditionValues),
		)
	}
	return metadata.NewQueryLimitError(
		"max_condition_values",
		fmt.Sprintf("condition has %d values/branches, exceeding limit %d", maxCount, settings.maxConditionValues),
	)
}

// truncateForLog 对超大请求日志与 Span 属性做长度截断摘要，保留完整字节数信息。
func truncateForLog(s string) string {
	maxBytes := getQueryGuardrailSettings().maxLogBytes
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return fmt.Sprintf("%s...(truncated, total=%d bytes)", s[:maxBytes], len(s))
}
