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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

func TestOriginMessageUnmarshalBaseInfo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		wantBiz string
		wantApp string
	}{
		{
			name:    "with base info",
			message: `{"dataid":1573230,"items":[{"bk_biz_id":2,"app_name":"bkop"}]}`,
			wantBiz: "2",
			wantApp: "bkop",
		},
		{
			name:    "with negative biz id",
			message: `{"dataid":1573230,"items":[{"bk_biz_id":-111,"app_name":"space-app"}]}`,
			wantBiz: "-111",
			wantApp: "space-app",
		},
		{
			name:    "without base info",
			message: `{"dataid":1573230,"items":[{"trace_id":"trace-id"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var msg OriginMessage
			require.NoError(t, jsonx.Unmarshal([]byte(tc.message), &msg))
			require.Len(t, msg.Items, 1)

			span := ToStandardSpan(msg.Items[0])
			assert.Equal(t, tc.wantBiz, span.BkBizId)
			assert.Equal(t, tc.wantApp, span.AppName)
		})
	}
}

func TestToStandardSpanFromMappingBaseInfo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  map[string]any
		wantBiz string
		wantApp string
	}{
		{
			name: "with base info",
			fields: map[string]any{
				"bk_biz_id": "2",
				"app_name":  "testApp",
			},
			wantBiz: "2",
			wantApp: "testApp",
		},
		{
			name: "without base info",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span := ToStandardSpanFromMapping(mappingSpan(tc.fields))

			assert.Equal(t, tc.wantBiz, span.BkBizId)
			assert.Equal(t, tc.wantApp, span.AppName)
		})
	}
}

func TestStandardSpanPackedCollections(t *testing.T) {
	attributes := map[string]any{
		core.HttpMethodField.Key:         "",
		core.HttpStatusCodeField.Key:     float64(201),
		core.NetHostIpAttributeField.Key: "192.0.2.1",
		core.RpcServiceField.Key:         nil,
		"uncollected":                    "ignored",
	}
	resource := map[string]any{
		core.NetHostIpField.Key:   "",
		core.ServiceNameField.Key: "example",
	}
	span := ToStandardSpan(Span{SpanName: "request", Kind: 2, Attributes: attributes, Resource: resource})
	want := map[string]string{
		core.HttpMethodField.FullKey:         "",
		core.HttpStatusCodeField.FullKey:     "201",
		core.NetHostIpAttributeField.FullKey: "192.0.2.1",
		core.NetHostIpField.FullKey:          "",
		core.ServiceNameField.FullKey:        "example",
		core.KindField.FullKey:               "2",
		core.SpanNameField.FullKey:           "request",
	}
	assert.Equal(t, want, span.Collections.asMap())
	assert.Equal(t, "192.0.2.1", span.GetFieldValue(core.NetHostIpField, core.NetHostIpAttributeField))
	assert.Equal(t, "201", span.GetFieldValue(core.HttpMethodField, core.HttpStatusCodeField))
	category, present := inferCategory(span.Collections)
	assert.True(t, present)
	assert.Equal(t, core.CategoryHttp, category)

	historical := ToStandardSpanFromMapping(mappingSpan(map[string]any{
		"span_name":  "request",
		"kind":       float64(2),
		"attributes": attributes,
		"resource":   resource,
	}))
	want[core.RpcServiceField.FullKey] = ""
	assert.Equal(t, want, historical.Collections.asMap())
	assert.Empty(t, historical.GetFieldValue(core.RpcServiceField))
	aggregated := make(map[string][]string)
	collectCollections(aggregated, span.Collections)
	collectCollections(aggregated, historical.Collections)
	assert.Equal(t, []string{""}, aggregated[core.HttpMethodField.FullKey])
	assert.Equal(t, []string{"201"}, aggregated[core.HttpStatusCodeField.FullKey])
	assert.Equal(t, []string{""}, aggregated[core.RpcServiceField.FullKey])
}

func TestStandardSpanCollectionsCacheJSON(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]string
	}{
		{name: "null"},
		{name: "empty object", fields: map[string]string{}},
		{name: "old cache keys", fields: map[string]string{
			core.MessagingSystemField.FullKey:   "kafka",
			core.MessagingKafkaKeyField.FullKey: "",
			"resource.legacy":                   "<value>",
		}},
	}
	type legacySpan struct {
		BkBizId      string
		AppName      string
		TraceId      string
		SpanId       string
		SpanName     string
		ParentSpanId string
		StartTime    int
		EndTime      int
		ElapsedTime  int
		StatusCode   core.SpanStatusCode
		Kind         int
		Collections  map[string]string
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previous := []legacySpan{{
				BkBizId: "42", AppName: "application", TraceId: "trace", SpanId: "span",
				SpanName: "name", ParentSpanId: "parent", StartTime: 10, EndTime: 30, ElapsedTime: 20,
				StatusCode: core.StatusCodeError, Kind: int(core.KindServer), Collections: test.fields,
			}}
			data, err := jsonx.Marshal(previous)
			require.NoError(t, err)

			var spans []*StandardSpan
			require.NoError(t, jsonx.Unmarshal(data, &spans))
			cachedSpans, err := unmarshalSpanCache(data)
			require.NoError(t, err)
			assert.Equal(t, spans, cachedSpans)
			require.Len(t, spans, 1)
			assert.Equal(t, "span", spans[0].SpanId)
			assert.Equal(t, test.fields, spans[0].Collections.asMap())
			if test.name == "old cache keys" {
				category, present := inferCategory(spans[0].Collections)
				assert.True(t, present)
				assert.Equal(t, core.CategoryMessaging, category)
				legacyField := core.CommonField{Source: core.SourceResource, Key: "legacy"}
				assert.Equal(t, "<value>", spans[0].GetFieldValue(legacyField))
			}

			data, err = jsonx.Marshal(spans)
			require.NoError(t, err)
			var decodedByPrevious []legacySpan
			require.NoError(t, jsonx.Unmarshal(data, &decodedByPrevious))
			assert.Equal(t, previous, decodedByPrevious)

			bulk, err := marshalSpanCache([]Node{{StandardSpan: *cachedSpans[0]}})
			require.NoError(t, err)
			assert.JSONEq(t, string(data), string(bulk))
		})
	}
}

func TestStandardSpanCollectionLayout(t *testing.T) {
	keys := make(map[string]bool, len(core.StandardFields))
	for _, field := range core.StandardFields {
		assert.Equal(t, field.DisplayKey(), field.FullKey)
		assert.False(t, keys[field.FullKey], "duplicate standard field %s", field.FullKey)
		keys[field.FullKey] = true
	}
}

func mappingSpan(fields map[string]any) map[string]any {
	span := map[string]any{
		"trace_id":       "trace-id",
		"span_id":        "span-id",
		"span_name":      "span-name",
		"parent_span_id": "",
		"start_time":     float64(1),
		"end_time":       float64(2),
		"elapsed_time":   float64(1),
		"status": map[string]any{
			"code": float64(0),
		},
		"kind":       float64(1),
		"attributes": map[string]any{},
		"resource":   map[string]any{},
	}
	for key, value := range fields {
		span[key] = value
	}
	return span
}
