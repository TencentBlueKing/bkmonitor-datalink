// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package trace

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
)

const (
	TracerName = "bk-monitorv3/unify-query"
)

type Span struct {
	name string
	span oteltrace.Span
}

// NewSpan 新建一个 span
func NewSpan(ctx context.Context, name string) (context.Context, *Span) {
	var span oteltrace.Span
	// 向trace context中添加trace
	tracer := otel.Tracer(TracerName)
	ctx, span = tracer.Start(ctx, name)

	return ctx, &Span{
		name: name,
		span: span,
	}
}

// SpanFromContext 返回 ctx 中当前的 span，用于在不新建 span 的函数里打点；
// 没有链路时 Set 不产生任何效果。
func SpanFromContext(ctx context.Context) *Span {
	return &Span{span: oteltrace.SpanFromContext(ctx)}
}

// TraceID 获取 traceid
func (s *Span) TraceID() string {
	if s.span == nil {
		return ""
	}

	traceID := s.span.SpanContext().TraceID()
	if !traceID.IsValid() {
		return ""
	}

	return traceID.String()
}

// TraceIDFromContext 从 ctx 提取 trace id，无有效链路时返回空字符串
func TraceIDFromContext(ctx context.Context) string {
	traceID := oteltrace.SpanFromContext(ctx).SpanContext().TraceID()
	if !traceID.IsValid() {
		return ""
	}
	return traceID.String()
}

// Set attribute 打点
func (s *Span) Set(key string, value any) {
	if s.span == nil {
		return
	}
	if isHeaderAttribute(key) {
		value = redactHeaders(value)
	}
	var attr attribute.KeyValue
	switch value.(type) {
	case bool:
		attr = attribute.Bool(key, value.(bool))
	case int:
		attr = attribute.Int(key, value.(int))
	case int64:
		attr = attribute.Int64(key, value.(int64))
	case []int64:
		attr = attribute.Int64Slice(key, value.([]int64))
	case float64:
		attr = attribute.Float64(key, value.(float64))
	case []float64:
		attr = attribute.Float64Slice(key, value.([]float64))
	case []byte:
		attr = attribute.String(key, string(value.([]byte)))
	case string:
		attr = attribute.String(key, value.(string))
	case []string:
		attr = attribute.StringSlice(key, value.([]string))
	case time.Time:
		location, err := time.LoadLocation("Asia/Shanghai")
		if err != nil {
			return
		}
		t := value.(time.Time)
		attr = attribute.String(key, t.In(location).Format("2006-01-02 15:04:05"))
	case time.Duration:
		attr = attribute.String(key, value.(time.Duration).String())
	default:
		attr = attribute.String(key, fmt.Sprintf("%+v", value))
	}

	s.span.SetAttributes(attr)
}

func isHeaderAttribute(key string) bool {
	switch key {
	case "request-header", "handler-headers", "headers", "query-headers", "http-request":
		return true
	default:
		return false
	}
}

const (
	// AlarmdStrategyHeader names the strategies an alarmd query evaluates. It is diagnostic only: nothing routes
	// or authorizes by it.
	AlarmdStrategyHeader = "X-Alarmd-Strategy"
	// InvalidHeaderValue replaces a diagnostic header value that does not have its documented shape.
	InvalidHeaderValue = "[INVALID]"

	redactedHeaderValue = "[REDACTED]"
	// maxAlarmdStrategyBytes is the length alarmd caps the header at.
	maxAlarmdStrategyBytes = 256
)

// alarmdStrategyValue is a comma-separated list of strategy IDs, optionally followed by +N for N more strategies
// that did not fit, or only +N.
var alarmdStrategyValue = regexp.MustCompile(`^(\d+(,\d+)*(,\+\d+)?|\+\d+)$`)

// AlarmdStrategy returns value when it is a strategy list of at most 256 bytes, and InvalidHeaderValue otherwise.
func AlarmdStrategy(value string) string {
	if len(value) > maxAlarmdStrategyBytes || !alarmdStrategyValue.MatchString(value) {
		return InvalidHeaderValue
	}
	return value
}

// diagnosticHeader reports whether a header's values may be kept in traces and logs, and returns how one value is
// shown. Authorization and session headers can arrive through both inbound and backend request attributes, so every
// header not listed here is redacted.
func diagnosticHeader(name string) (func(string) string, bool) {
	switch strings.ToLower(name) {
	case "accept", "accept-encoding", "content-length", "content-type", "traceparent", "user-agent", "x-bk-scope-space-uid", "bk-query-source":
		return func(value string) string { return value }, true
	case "x-alarmd-strategy":
		return AlarmdStrategy, true
	default:
		return nil, false
	}
}

// RedactHeaders returns a separate header map suitable for diagnostics.
// Unknown headers keep their names but never expose their values.
func RedactHeaders(headers http.Header) http.Header {
	redacted := make(http.Header, len(headers))
	for name, values := range headers {
		show, ok := diagnosticHeader(name)
		if !ok {
			redacted[name] = []string{redactedHeaderValue}
			continue
		}
		var shown []string
		for _, value := range values {
			shown = append(shown, show(value))
		}
		redacted[name] = shown
	}
	return redacted
}

func redactHeaders(value any) any {
	switch headers := value.(type) {
	case http.Header:
		return RedactHeaders(headers)
	case map[string]string:
		redacted := make(map[string]string, len(headers))
		for name, value := range headers {
			if show, ok := diagnosticHeader(name); ok {
				redacted[name] = show(value)
			} else {
				redacted[name] = redactedHeaderValue
			}
		}
		return redacted
	default:
		return value
	}
}

// End span end 增加错误异常判断
func (s *Span) End(errPoint *error) {
	if *errPoint != nil {
		s.span.SetStatus(codes.Error, fmt.Sprintf("%v", *errPoint))
		s.span.RecordError(*errPoint)
	}
	s.span.End()
}
