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
	"slices"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// validUTF8Exporter 上报前把 Span 里的非法字节替换成 U+FFFD。OTLP 的字符串字段只接受合法 UTF-8，
// 一处不合法，同一批 Span 会全部上报失败。来源有按字节截断切开的多字节字符，以及请求体、错误文本、
// User-Agent 和路径自带的非法字节；后几种由中间件和 RecordError 写入，只有在这里才能全部覆盖。
type validUTF8Exporter struct {
	sdktrace.SpanExporter
}

func (e validUTF8Exporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	// spans 归 SDK 复用，有要替换的才复制
	valid := spans
	for i, span := range spans {
		fixed := fixSpan(span)
		if fixed == nil {
			continue
		}
		if &valid[0] == &spans[0] {
			valid = slices.Clone(spans)
		}
		valid[i] = fixed
	}
	return e.SpanExporter.ExportSpans(ctx, valid)
}

type validUTF8Span struct {
	sdktrace.ReadOnlySpan
	name       string
	attributes []attribute.KeyValue
	events     []sdktrace.Event
	status     sdktrace.Status
}

func (s *validUTF8Span) Name() string                     { return s.name }
func (s *validUTF8Span) Attributes() []attribute.KeyValue { return s.attributes }
func (s *validUTF8Span) Events() []sdktrace.Event         { return s.events }
func (s *validUTF8Span) Status() sdktrace.Status          { return s.status }

// fixSpan 返回替换后的 Span，全部合法时返回 nil。
func fixSpan(span sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	status := span.Status()
	name, nameChanged := fixString(span.Name())
	description, statusChanged := fixString(status.Description)
	status.Description = description
	attributes, attributesChanged := fixAttributes(span.Attributes())
	events, eventsChanged := fixEvents(span.Events())
	if !nameChanged && !statusChanged && !attributesChanged && !eventsChanged {
		return nil
	}
	return &validUTF8Span{ReadOnlySpan: span, name: name, attributes: attributes, events: events, status: status}
}

func fixString(value string) (string, bool) {
	if utf8.ValidString(value) {
		return value, false
	}
	return strings.ToValidUTF8(value, string(utf8.RuneError)), true
}

func fixAttributes(attributes []attribute.KeyValue) ([]attribute.KeyValue, bool) {
	changed := false
	for i, kv := range attributes {
		key, keyChanged := fixString(string(kv.Key))
		value, valueChanged := fixValue(kv.Value)
		if !keyChanged && !valueChanged {
			continue
		}
		if !changed {
			attributes, changed = slices.Clone(attributes), true
		}
		attributes[i] = attribute.KeyValue{Key: attribute.Key(key), Value: value}
	}
	return attributes, changed
}

func fixValue(value attribute.Value) (attribute.Value, bool) {
	switch value.Type() {
	case attribute.STRING:
		if fixed, changed := fixString(value.AsString()); changed {
			return attribute.StringValue(fixed), true
		}
	case attribute.STRINGSLICE:
		values, changed := value.AsStringSlice(), false
		for i := range values {
			fixed, itemChanged := fixString(values[i])
			values[i], changed = fixed, changed || itemChanged
		}
		if changed {
			return attribute.StringSliceValue(values), true
		}
	}
	return value, false
}

func fixEvents(events []sdktrace.Event) ([]sdktrace.Event, bool) {
	changed := false
	for i, event := range events {
		name, nameChanged := fixString(event.Name)
		attributes, attributesChanged := fixAttributes(event.Attributes)
		if !nameChanged && !attributesChanged {
			continue
		}
		if !changed {
			events, changed = slices.Clone(events), true
		}
		events[i].Name, events[i].Attributes = name, attributes
	}
	return events, changed
}
