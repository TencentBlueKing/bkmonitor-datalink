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
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cespare/xxhash/v2"
	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

const (
	// queryIdentityNames 是查询身份里指标名、结果表各保留的个数，多出的记作 "+N"。
	queryIdentityNames = 5
	// queryIdentityValueBytes 是查询身份里每个名字、步长保留的字节数。
	queryIdentityValueBytes = 128
	// queryFailedFieldBytes 是 [query_failed] 日志里每个取自请求的值保留的字节数。
	queryFailedFieldBytes = 64
	// queryFailedLineBytes 是一行 [query_failed] 日志的字节上限。按上面的截断，正常拼出的行到不了这个长度。
	queryFailedLineBytes = 2048

	queryFailedLogTag = "[query_failed]"
)

// queryTsIdentity 算出一次结构化查询的身份。起止时间不进指纹：同一条查询换个时间范围，指纹不变。
func queryTsIdentity(query *structured.QueryTs) *metadata.QueryIdentity {
	if query == nil {
		return nil
	}
	normalized := *query
	normalized.Start, normalized.End = "", ""
	identity := &metadata.QueryIdentity{
		Fingerprint: queryFingerprint(&normalized),
		Step:        boundedIdentityValue(query.Step),
	}
	identity.Start, identity.End = queryIdentityRange(query.Start, query.End)
	identity.Metrics, identity.Tables = queryTsTargets(query)
	return identity
}

// queryPromQLIdentity 算出一次 PromQL 查询的身份；指标名和结果表要等 PromQL 转成结构化查询后由 setQueryTargets 补上。
func queryPromQLIdentity(query *structured.QueryPromQL) *metadata.QueryIdentity {
	if query == nil {
		return nil
	}
	normalized := *query
	normalized.Start, normalized.End = "", ""
	identity := &metadata.QueryIdentity{
		Fingerprint: queryFingerprint(&normalized),
		Step:        boundedIdentityValue(query.Step),
	}
	identity.Start, identity.End = queryIdentityRange(query.Start, query.End)
	return identity
}

func queryFingerprint(normalized any) string {
	body, err := json.Marshal(normalized)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%016x", xxhash.Sum64(body))
}

// queryIdentityRange 用查询执行时同一套规则（function.QueryTimestamp）解析起止时间，解析失败时两者都为 0。
func queryIdentityRange(start, end string) (int64, int64) {
	_, startTime, endTime, err := function.QueryTimestamp(start, end)
	if err != nil {
		return 0, 0
	}
	return startTime.Unix(), endTime.Unix()
}

// queryTsTargets 返回请求里的指标名和结果表，按出现顺序去重，各最多 queryIdentityNames 个，多出的记作 "+N"。
func queryTsTargets(query *structured.QueryTs) (metrics, tables []string) {
	if query == nil {
		return nil, nil
	}
	var metricNames, tableIDs []string
	for _, q := range query.QueryList {
		if q == nil {
			continue
		}
		metricNames = append(metricNames, q.FieldName)
		tableIDs = append(tableIDs, string(q.TableID))
	}
	return boundedNames(metricNames), boundedNames(tableIDs)
}

func boundedNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	var kept []string
	more := 0
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if len(kept) == queryIdentityNames {
			more++
			continue
		}
		kept = append(kept, boundedIdentityValue(name))
	}
	if more > 0 {
		kept = append(kept, "+"+strconv.Itoa(more))
	}
	return kept
}

// boundedIdentityValue 把一个取自请求的值截到 queryIdentityValueBytes 字节以内，不切断多字节字符。
func boundedIdentityValue(value string) string {
	return truncateUTF8(strings.ToValidUTF8(value, "?"), queryIdentityValueBytes)
}

func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// setQueryIdentity 把查询身份写到 handler span 上，并挂到返回的 context 上；请求失败时 failed 据此打日志。
func setQueryIdentity(ctx context.Context, span *trace.Span, identity *metadata.QueryIdentity) context.Context {
	if identity == nil {
		return ctx
	}
	span.Set("query-fingerprint", identity.Fingerprint)
	setQueryTargets(span, identity)
	if identity.Start > 0 {
		span.Set("query-start-unix", identity.Start)
	}
	if identity.End > 0 {
		span.Set("query-end-unix", identity.End)
	}
	if identity.Start > 0 && identity.End >= identity.Start {
		span.Set("query-range-seconds", identity.End-identity.Start)
	}
	if identity.Step != "" {
		span.Set("query-step", identity.Step)
	}
	return metadata.WithQueryIdentity(ctx, identity)
}

// setQueryTargets 写查询身份里的指标名和结果表，没有的不写。
func setQueryTargets(span *trace.Span, identity *metadata.QueryIdentity) {
	if len(identity.Metrics) > 0 {
		span.Set("query-metrics", identity.Metrics)
	}
	if len(identity.Tables) > 0 {
		span.Set("query-tables", identity.Tables)
	}
}

// setQueryStrategy 在 handler span 上记下 alarmd 查询所属的策略；请求没带这个头时不写。
func setQueryStrategy(span *trace.Span, header http.Header) {
	if strategy, ok := queryStrategy(header); ok {
		span.Set("query-strategy", strategy)
	}
}

// queryStrategy 返回校验过的 X-Alarmd-Strategy：形状不对或超长时为 trace.InvalidHeaderValue。
func queryStrategy(header http.Header) (string, bool) {
	values := header.Values(trace.AlarmdStrategyHeader)
	if len(values) == 0 {
		return "", false
	}
	return trace.AlarmdStrategy(values[0]), true
}

// logQueryFailed 为一个失败请求打一行 [query_failed]：谁查的、查什么、哪段时间、怎么失败的。
// 不带请求头原文和报错原文（报错已由各层自己记下），每个值都截断，整行有上限。
func logQueryFailed(ctx context.Context, c *gin.Context, status int, class string) {
	log.Errorf(ctx, "%s", queryFailedLine(ctx, c, status, class))
}

func queryFailedLine(ctx context.Context, c *gin.Context, status int, class string) string {
	user := metadata.GetUser(ctx)
	strategy := "-"
	if c != nil && c.Request != nil {
		if value, ok := queryStrategy(c.Request.Header); ok {
			strategy = value
		}
	}
	identity := metadata.QueryIdentityFrom(ctx)
	if identity == nil {
		identity = &metadata.QueryIdentity{}
	}

	var line strings.Builder
	line.WriteString(queryFailedLogTag)
	field := func(key, value string) {
		line.WriteString(" ")
		line.WriteString(key)
		line.WriteString("=")
		line.WriteString(value)
	}
	field("api", queryFailedValue(requestAPIPath(c)))
	field("source", queryFailedValue(user.Key))
	field("strategy", strategy)
	field("space", queryFailedValue(user.SpaceUID))
	field("tenant", queryFailedValue(user.TenantID))
	field("metrics", queryFailedList(identity.Metrics))
	field("tables", queryFailedList(identity.Tables))
	field("start", queryFailedUnix(identity.Start))
	field("end", queryFailedUnix(identity.End))
	field("step", queryFailedValue(identity.Step))
	field("fp", queryFailedValue(identity.Fingerprint))
	field("status", strconv.Itoa(status))
	field("class", class)
	return truncateUTF8(line.String(), queryFailedLineBytes)
}

// queryFailedValue 把一个取自请求的值写成日志里的一个字段值：空值写 "-"，空白、"="、","
// 和不可打印字符换成 "_"，超过 queryFailedFieldBytes 字节的截断并以 "..." 结尾。
func queryFailedValue(value string) string {
	if value == "" {
		return "-"
	}
	value = strings.Map(func(r rune) rune {
		if r == '=' || r == ',' || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(value, "_"))
	if len(value) > queryFailedFieldBytes {
		value = truncateUTF8(value, queryFailedFieldBytes-3) + "..."
	}
	return value
}

func queryFailedList(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	shown := make([]string, len(values))
	for i, value := range values {
		shown[i] = queryFailedValue(value)
	}
	return strings.Join(shown, ",")
}

func queryFailedUnix(value int64) string {
	if value <= 0 {
		return "-"
	}
	return strconv.FormatInt(value, 10)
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
