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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// 「条」是 3 个字节，后面跟着「件」的首字节：按字节截断切开多字节字符后的样子
const cutText = "条\xe4"

// 一批里有一个带非法字节的 Span 时，整批都要能到达接收端，其他 Span 的内容不变。
func TestSpansWithInvalidUTF8AreExportedWithTheirBatch(t *testing.T) {
	for _, protocol := range []string{"http", "grpc"} {
		for name, write := range map[string]func(oteltrace.Span){
			"attribute": func(s oteltrace.Span) { s.SetAttributes(attribute.String("query-body", cutText)) },
			"attribute slice": func(s oteltrace.Span) {
				s.SetAttributes(attribute.StringSlice("names", []string{"完整", cutText, cutText}))
			},
			"attribute key": func(s oteltrace.Span) { s.SetAttributes(attribute.String(cutText, "v")) },
			"status":        func(s oteltrace.Span) { s.SetStatus(codes.Error, cutText) },
			"error event":   func(s oteltrace.Span) { s.RecordError(errors.New(cutText)) },
			"event name":    func(s oteltrace.Span) { s.AddEvent(cutText) },
			"span name":     func(s oteltrace.Span) { s.SetName(cutText) },
		} {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				oldHost, oldPort := otlpHost, otlpPort
				t.Cleanup(func() { otlpHost, otlpPort = oldHost, oldPort })
				var output <-chan receivedTrace
				otlpHost, otlpPort, output = newTraceReceiver(t, protocol, nil)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				s := new(Service)
				client := s.newHTTPClient()
				if protocol == "grpc" {
					client = s.newGrpcClient()
				}
				exporter, err := otlptrace.New(ctx, client)
				require.NoError(t, err)
				provider, err := newTracerProvider(exporter, resource.Empty())
				require.NoError(t, err)

				tracer := provider.Tracer("t")
				_, before := tracer.Start(ctx, "before", oteltrace.WithAttributes(attribute.String("text", "条件 \uFFFD")))
				before.End()
				_, invalid := tracer.Start(ctx, "invalid")
				write(invalid)
				invalid.End()
				_, after := tracer.Start(ctx, "after", oteltrace.WithAttributes(attribute.Int("n", 7)))
				after.End()
				require.NoError(t, provider.Shutdown(ctx))

				spans := receivedSpans(t, output)
				require.Len(t, spans, 3)
				require.Equal(t, "before", spans[0].Name)
				require.Equal(t, "条件 \uFFFD", spans[0].Attributes[0].Value.GetStringValue())
				require.Equal(t, "after", spans[2].Name)
				require.Equal(t, int64(7), spans[2].Attributes[0].Value.GetIntValue())
				require.Contains(t, spans[1].String(), "条\uFFFD")
			})
		}
	}
}

func receivedSpans(t *testing.T, output <-chan receivedTrace) []*tracepb.Span {
	t.Helper()
	select {
	case result := <-output:
		return result.Request.ResourceSpans[0].ScopeSpans[0].Spans
	default:
		t.Fatal("the batch did not reach the receiver")
		return nil
	}
}

type batchRecorder struct {
	sdktrace.SpanExporter
	batch []sdktrace.ReadOnlySpan
}

func (r *batchRecorder) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	r.batch = spans
	return nil
}

// 传入的切片归 SDK 复用，属性归 Span 所有，都不能改；全部合法时原样交给下游。
func TestExportedSpansAreCopiedOnlyWhenTheyChange(t *testing.T) {
	attributes := []attribute.KeyValue{attribute.String("ok", "v"), attribute.String("bad", cutText)}
	events := []sdktrace.Event{{Name: "e", Attributes: attributes}}
	valid := tracetest.SpanStub{Name: "valid"}.Snapshot()
	invalid := tracetest.SpanStub{Name: "invalid", Attributes: attributes, Events: events}.Snapshot()
	recorder := new(batchRecorder)

	batch := []sdktrace.ReadOnlySpan{valid, invalid}
	require.NoError(t, validUTF8Exporter{recorder}.ExportSpans(context.Background(), batch))
	require.Equal(t, cutText, batch[1].Attributes()[1].Value.AsString())
	require.Equal(t, cutText, attributes[1].Value.AsString())
	require.Equal(t, cutText, events[0].Attributes[1].Value.AsString())
	require.Equal(t, "valid", recorder.batch[0].Name())
	require.Equal(t, "条\uFFFD", recorder.batch[1].Attributes()[1].Value.AsString())
	require.Equal(t, "条\uFFFD", recorder.batch[1].Events()[0].Attributes[1].Value.AsString())

	batch = []sdktrace.ReadOnlySpan{valid}
	require.NoError(t, validUTF8Exporter{recorder}.ExportSpans(context.Background(), batch))
	require.Same(t, &batch[0], &recorder.batch[0])
}
