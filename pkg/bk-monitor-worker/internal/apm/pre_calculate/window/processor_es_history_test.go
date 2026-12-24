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
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

const historicalSpanHit = `{
	"_id":"history-1",
	"_source":{
		"trace_id":"example-trace", "span_id":"history-1", "span_name":"example-service", "parent_span_id":"",
		"start_time":1000000, "end_time":2000000, "elapsed_time":1000000, "kind":2, "status":{"code":1,"message":"unused error detail"},
		"resource":{"service.name":"example-service"}, "attributes":{"http.status_code":200, "db.statement":null},
		"bk_biz_id":"example-business", "app_name":"example-app",
		"events":[{"message":"synthetic event not used by APM metrics"}]
	}
}`

func TestConvertHistorySpans(t *testing.T) {
	// Exercise metadata before and after the array, including hits.total and
	// unknown objects. Legacy JSON number conversion and dotted keys must match.
	body := `{"timed_out":false,"hits":{"extra":{"value":[]},"hits":[` + historicalSpanHit +
		`],"total":{"value":1,"relation":"eq"}},"_shards":{"successful":1}}`

	var legacy storage.EsQueryResult
	if err := jsonx.Decode(strings.NewReader(body), &legacy); err != nil {
		t.Fatal(err)
	}
	want := []*StandardSpan{ToStandardSpanFromMapping(legacy.Hits.Hits[0].Source)}
	got, err := convertHistorySpans(io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("historical spans differ: got %#v, want %#v", got, want)
	}

	for _, response := range []string{`{"hits":null}`, `{"hits":{"hits":null}}`, `{"hits":{"hits":[]}}`} {
		got, err := convertHistorySpans(io.NopCloser(strings.NewReader(response)))
		if err != nil || len(got.([]*StandardSpan)) != 0 {
			t.Fatalf("expected empty result for %q, got %v, %v", response, got, err)
		}
	}

	// ES can omit both objects after projection. An omitted object should
	// produce the same result as an empty object in the original source.
	source := legacy.Hits.Hits[0].Source
	source["attributes"] = map[string]any{}
	source["resource"] = map[string]any{}
	want = []*StandardSpan{ToStandardSpanFromMapping(source)}
	delete(source, "attributes")
	delete(source, "resource")
	projected, err := jsonx.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	got, err = convertHistorySpans(io.NopCloser(strings.NewReader(string(projected))))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("omitted objects changed historical span: got %#v, %v, want %#v", got, err, want)
	}
}

func TestConvertHistorySpansRejectsPartialResults(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantField  invalidHistorySpanField
	}{
		{name: "truncated response after valid hit", body: `{"hits":{"hits":[` + historicalSpanHit + `]}`},
		{name: "invalid response metadata", body: `{"hits":{"hits":[` + historicalSpanHit + `],"total":{"value":"not a number"}}}`},
		{name: "invalid second hit", body: `{"hits":{"hits":[` + historicalSpanHit + `,{"_source":{"trace_id":null}}]}}`, wantField: "trace_id"},
		{name: "wrong hits shape", body: `{"hits":{"hits":{}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := convertHistorySpans(io.NopCloser(strings.NewReader(tc.body)))
			if err == nil || got != nil {
				t.Fatalf("expected error and all-or-nothing result, got %v, %v", got, err)
			}
			var field invalidHistorySpanField
			if errors.As(err, &field) != (tc.wantField != "") || field != tc.wantField {
				t.Fatalf("expected invalid source field %q, got %v", tc.wantField, err)
			}
		})
	}
}

func TestListSpanFromStorageProjectsESSources(t *testing.T) {
	backend := storage.NewMockBackend(gomock.NewController(t))
	backend.EXPECT().Query(gomock.Any()).DoAndReturn(func(query storage.QueryRequest) (any, error) {
		if query.Target != storage.TraceEs {
			t.Fatalf("query target = %v, want %v", query.Target, storage.TraceEs)
		}
		data := query.Data.(storage.EsQueryData)
		if data.IndexName != "example-index" || data.Body["size"] != core.SpanMaxSize {
			t.Fatalf("incorrect ES index or size: %+v", data)
		}
		traceFilter := data.Body["query"].(map[string]any)["bool"].(map[string]any)["must"].([]map[string]any)
		if len(traceFilter) != 1 || traceFilter[0]["term"].(map[string]string)["trace_id"] != "example-trace" {
			t.Fatalf("incorrect ES query: %v", traceFilter)
		}
		var hit storage.EsQueryHitItem
		if err := jsonx.Unmarshal([]byte(historicalSpanHit), &hit); err != nil {
			t.Fatal(err)
		}
		// Emulate ES's match of a path against literal dotted source keys.
		projected := make(map[string]any)
		for _, key := range data.Body["_source"].([]string) {
			object, field, nested := strings.Cut(key, ".")
			if !nested {
				projected[key] = hit.Source[key]
				continue
			}
			source, ok := hit.Source[object].(map[string]any)
			if !ok {
				continue
			}
			value, ok := source[field]
			if !ok {
				continue
			}
			fields, ok := projected[object].(map[string]any)
			if !ok {
				fields = make(map[string]any)
				projected[object] = fields
			}
			fields[field] = value
		}
		if !reflect.DeepEqual(projected["status"], map[string]any{"code": float64(1)}) {
			t.Fatalf("expected only status.code, got %v", projected["status"])
		}
		if _, found := projected["events"]; found {
			t.Fatal("ES request still projects unused events")
		}
		body, err := jsonx.Marshal(map[string]any{"hits": map[string]any{
			"hits": []any{map[string]any{"_source": projected}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return data.Converter(io.NopCloser(strings.NewReader(string(body))))
	})
	processor := Processor{
		proxy:               backend,
		traceEsQueryLimiter: rate.NewLimiter(rate.Inf, 1),
		traceEsIndexName:    "example-index",
		indexNameLastUpdate: time.Now(),
	}
	got := processor.listSpanFromStorage(Event{CollectTrace: CollectTrace{TraceId: "example-trace"}})
	if len(got) != 1 || got[0].SpanId != "history-1" || got[0].StatusCode != 1 ||
		got[0].GetFieldValue(core.ServiceNameField) != "example-service" ||
		got[0].GetFieldValue(core.HttpStatusCodeField) != "200" {
		t.Fatalf("unexpected historical spans: %v", got)
	}
}

func TestListSpanFromStorageKeepsPartialCacheOnESFallback(t *testing.T) {
	cache := []byte(`[{"SpanId":"cache-only"},null,{"SpanId":"cache-damaged","Kind":"invalid"}]`)
	cached, err := unmarshalSpanCache(cache)
	if err == nil || len(cached) == 0 || cached[0] == nil || cached[0].SpanId != "cache-only" {
		t.Fatalf("fixture must produce an error and recover its first Span, got %v, %v", cached, err)
	}

	for _, tc := range []struct {
		name     string
		history  []*StandardSpan
		queryErr error
		limited  bool
	}{
		{name: "ES hit", history: []*StandardSpan{{SpanId: "history-only"}}},
		{name: "empty ES response"},
		{name: "ES failure", queryErr: errors.New("ES unavailable")},
		{name: "ES rate limited", limited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := storage.NewMockBackend(gomock.NewController(t))
			cacheCall := backend.EXPECT().Query(gomock.Any()).DoAndReturn(func(req storage.QueryRequest) (any, error) {
				if req.Target != storage.Cache {
					t.Fatalf("first query target = %v, want cache", req.Target)
				}
				return cache, nil
			})
			limiter := rate.NewLimiter(rate.Inf, 1)
			if tc.limited {
				limiter = rate.NewLimiter(0, 0)
			} else {
				backend.EXPECT().Query(gomock.Any()).After(cacheCall).DoAndReturn(func(req storage.QueryRequest) (any, error) {
					if req.Target != storage.TraceEs {
						t.Fatalf("fallback query target = %v, want Trace ES", req.Target)
					}
					return tc.history, tc.queryErr
				})
			}
			processor := Processor{
				config:              ProcessorOptions{enabledInfoCache: true},
				proxy:               backend,
				logger:              logger,
				traceEsQueryLimiter: limiter,
				traceEsIndexName:    "example-index",
				indexNameLastUpdate: time.Now(),
			}
			event := Event{CollectTrace: CollectTrace{TraceId: "example-trace"}}
			got := processor.listSpanFromStorage(event)
			want := append(cached[:len(cached):len(cached)], tc.history...)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("want %d Spans in cache then ES order, got %d: %v", len(want), len(got), got)
			}
			processor.revertToCollect(&event, got)
			if len(event.Graph.Nodes) != len(want) || event.Graph.Nodes[0].SpanId != "cache-only" {
				t.Fatalf("unexpected recovered Trace graph: %+v", event.Graph.Nodes)
			}
		})
	}
}
