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
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// identityQueryTs is the shape of an alarm query: one metric, filters, an aggregation and a fixed step.
func identityQueryTs() *structured.QueryTs {
	return &structured.QueryTs{
		SpaceUid: "bkcc__2",
		QueryList: []*structured.Query{{
			FieldName:     "recv_data_bytes",
			ReferenceName: "a",
			TimeAggregation: structured.TimeAggregation{
				Function: "rate", Window: "1m",
			},
			AggregateMethodList: structured.AggregateMethodList{{Method: "sum", Dimensions: []string{"bcs_cluster_id"}}},
			Conditions: structured.Conditions{
				FieldList: []structured.ConditionField{
					{DimensionName: "bcs_cluster_id", Value: []string{"cluster-a", "cluster-b"}, Operator: structured.ConditionContains},
					{DimensionName: "module", Value: []string{"data"}, Operator: structured.ConditionContains},
				},
				ConditionList: []string{"and"},
			},
		}},
		MetricMerge: "a",
		Start:       "1700000000",
		End:         "1700001800",
		Step:        "60s",
	}
}

// The fingerprint names the query, not the window: moving or widening the time range keeps it, changing what
// is queried does not.
func TestQueryFingerprintIgnoresOnlyTheTimeRange(t *testing.T) {
	base := queryTsIdentity(identityQueryTs())
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{16}$`), base.Fingerprint)
	require.Equal(t, []string{"recv_data_bytes"}, base.Metrics)
	require.Empty(t, base.Tables)
	require.Equal(t, int64(1700000000), base.Start)
	require.Equal(t, int64(1700001800), base.End)
	require.Equal(t, "60s", base.Step)

	for name, change := range map[string]func(q *structured.QueryTs){
		"moved window":       func(q *structured.QueryTs) { q.Start, q.End = "1700086400", "1700088200" },
		"wider window":       func(q *structured.QueryTs) { q.Start = "1699990000" },
		"milliseconds":       func(q *structured.QueryTs) { q.Start, q.End = "1700000000000", "1700001800000" },
		"instant end only":   func(q *structured.QueryTs) { q.Start = "" },
		"same query rebuilt": func(q *structured.QueryTs) {},
	} {
		query := identityQueryTs()
		change(query)
		require.Equal(t, base.Fingerprint, queryTsIdentity(query).Fingerprint, name)
	}
	for name, change := range map[string]func(q *structured.QueryTs){
		"field":        func(q *structured.QueryTs) { q.QueryList[0].FieldName = "deliver_data_fail_num" },
		"filter":       func(q *structured.QueryTs) { q.QueryList[0].Conditions.FieldList[0].Value = []string{"cluster-a"} },
		"no filter":    func(q *structured.QueryTs) { q.QueryList[0].Conditions = structured.Conditions{} },
		"step":         func(q *structured.QueryTs) { q.Step = "30s" },
		"window":       func(q *structured.QueryTs) { q.QueryList[0].TimeAggregation.Window = "2m" },
		"dimensions":   func(q *structured.QueryTs) { q.QueryList[0].AggregateMethodList[0].Dimensions = nil },
		"expression":   func(q *structured.QueryTs) { q.MetricMerge = "a > 0" },
		"space":        func(q *structured.QueryTs) { q.SpaceUid = "bkcc__3" },
		"result table": func(q *structured.QueryTs) { q.QueryList[0].TableID = "system.cpu_summary" },
	} {
		query := identityQueryTs()
		change(query)
		require.NotEqual(t, base.Fingerprint, queryTsIdentity(query).Fingerprint, name)
	}

	promql := &structured.QueryPromQL{PromQL: `sum(rate(recv_data_bytes{module="data"}[1m]))`, Start: "1700000000", End: "1700001800", Step: "60s"}
	promqlIdentity := queryPromQLIdentity(promql)
	moved := *promql
	moved.Start, moved.End = "1700086400", "1700088200"
	require.Equal(t, promqlIdentity.Fingerprint, queryPromQLIdentity(&moved).Fingerprint)
	changed := *promql
	changed.PromQL = `sum(rate(recv_data_bytes{module="other"}[1m]))`
	require.NotEqual(t, promqlIdentity.Fingerprint, queryPromQLIdentity(&changed).Fingerprint)
	require.Equal(t, int64(1800), promqlIdentity.End-promqlIdentity.Start)
}

func TestQueryIdentityIsBounded(t *testing.T) {
	query := identityQueryTs()
	query.QueryList = nil
	long := strings.Repeat("m", 300)
	for _, name := range []string{"m1", "m2", "m1", "m3", "m4", long, "m5", "m6"} {
		query.QueryList = append(query.QueryList, &structured.Query{FieldName: name, TableID: structured.TableID("t." + name)})
	}
	query.QueryList = append(query.QueryList, nil, &structured.Query{})
	query.Step = strings.Repeat("9", 300)
	query.Start = "not-a-time"

	identity := queryTsIdentity(query)
	require.Equal(t, []string{"m1", "m2", "m3", "m4", long[:queryIdentityValueBytes], "+2"}, identity.Metrics)
	require.Len(t, identity.Tables, queryIdentityNames+1)
	require.Equal(t, "+2", identity.Tables[queryIdentityNames])
	require.Len(t, identity.Step, queryIdentityValueBytes)
	require.Zero(t, identity.Start, "an unparsable range is recorded as unknown")
	require.Zero(t, identity.End)

	// A multi-byte name is cut at a character boundary.
	require.Equal(t, strings.Repeat("指", 42), boundedIdentityValue(strings.Repeat("指", 100)))
	require.Nil(t, queryTsIdentity(nil))
	require.Nil(t, queryPromQLIdentity(nil))
}

type identityCapture struct {
	exporter *tracetest.InMemoryExporter
	logs     *bytes.Buffer
}

func captureQueryIdentity(t *testing.T) *identityCapture {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	logs := &bytes.Buffer{}
	previousLogger := log.DefaultLogger
	log.SetOutput(logs)
	log.InitTestLogger()
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
		log.DefaultLogger = previousLogger
		log.SetOutput(nil)
	})
	return &identityCapture{exporter: exporter, logs: logs}
}

// attributes returns the attributes of the one span named name, rendered as strings.
func (c *identityCapture) attributes(t *testing.T, name string) map[string]string {
	t.Helper()
	var found map[string]string
	for _, span := range c.exporter.GetSpans() {
		if span.Name != name {
			continue
		}
		require.Nil(t, found, "more than one %s span", name)
		found = map[string]string{}
		for _, kv := range span.Attributes {
			found[string(kv.Key)] = kv.Value.Emit()
		}
	}
	require.NotNil(t, found, "no %s span", name)
	return found
}

// failedLines returns every [query_failed] line, starting at the tag.
func (c *identityCapture) failedLines() []string {
	var lines []string
	for _, line := range strings.Split(c.logs.String(), "\n") {
		if i := strings.Index(line, queryFailedLogTag); i >= 0 {
			lines = append(lines, line[i:])
		}
	}
	return lines
}

func serveIdentityQuery(path string, handler gin.HandlerFunc, body string, header http.Header) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:test", SpaceUID: "bkcc__2", TenantID: "system", SkipSpace: "true"})
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	for name, values := range header {
		request.Header[name] = values
	}
	recorder := httptest.NewRecorder()
	engine := gin.New()
	engine.POST(path, handler)
	engine.ServeHTTP(recorder, request)
	return recorder
}

const (
	identitySamplesError = "error occured during search: cannot select more than -search.maxSamplesPerQuery=1000000000 samples; possible solutions: reduce time range for the query"
	identitySamplesRaw   = `{"result":false,"code":"1500999","message":"query failed in storage","errors":{"error":"` + identitySamplesError + `","query_id":"bkbase-query-1"}}`
)

// failVMQueries makes every VM query answer with the sample-limit refusal.
func failVMQueries(t *testing.T) {
	t.Helper()
	setupTwoVMResultTables(t)
	mock.Vm.SetFallback(func(string) (any, bool) { return identitySamplesRaw, true })
	t.Cleanup(func() { mock.Vm.SetFallback(nil) })
}

const identityVMQueryTs = `{"space_uid":"bkcc__2","query_list":[{"table_id":"coverage_a.__default__","field_name":"up","reference_name":"a"}],` +
	`"metric_merge":"a","start_time":"1700000000","end_time":"1700000060","step":"60s","not_time_align":true}`

// A query the storage refuses for its sample count leaves, on the handler span and in one log line, who asked,
// for what and over which window; the response is what it was before.
func TestFailedQueryRecordsItsIdentity(t *testing.T) {
	failVMQueries(t)
	capture := captureQueryIdentity(t)
	recorder := serveIdentityQuery("/query/ts", HandlerQueryTs, identityVMQueryTs, http.Header{
		"X-Alarmd-Strategy": {"4101,4102,+2"},
		"Authorization":     {"Bearer secret-token"},
		"Cookie":            {"session=secret-cookie"},
	})

	require.Equal(t, http.StatusBadRequest, recorder.Code)
	var errResp ErrResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &errResp))
	require.Equal(t, "查询异常 query failed in storage: "+identitySamplesError, errResp.Err, "the response keeps the backend's words")

	handler := capture.attributes(t, "handler-query-ts")
	fingerprint := handler["query-fingerprint"]
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{16}$`), fingerprint)
	for key, want := range map[string]string{
		"error.class":         metadata.FailureClassVMMaxSamples,
		"query-strategy":      "4101,4102,+2",
		"query-metrics":       `["up"]`,
		"query-tables":        `["coverage_a.__default__"]`,
		"query-start-unix":    "1700000000",
		"query-end-unix":      "1700000060",
		"query-range-seconds": "60",
		"query-step":          "60s",
	} {
		require.Equal(t, want, handler[key], key)
	}
	require.Contains(t, handler["request-header"], "4101,4102,+2")
	require.NotContains(t, handler["request-header"], "secret")

	vm := capture.attributes(t, "victoria-metrics-query-range")
	require.Equal(t, "1500999", vm["bkbase-code"])
	require.Equal(t, "bkbase-query-1", vm["bkbase-query-id"])

	lines := capture.failedLines()
	require.Len(t, lines, 1, capture.logs.String())
	require.Equal(t, "[query_failed] api=/query/ts source=username:test strategy=4101,4102,+2 space=bkcc__2 tenant=system"+
		" metrics=up tables=coverage_a.__default__ start=1700000000 end=1700000060 step=60s fp="+fingerprint+
		" status=400 class=vm_max_samples", lines[0])
	require.NotContains(t, lines[0], "secret")
	require.NotContains(t, lines[0], "maxSamplesPerQuery", "the error text is logged where it happened, not again")
}

// The reference handler records the same identity; a request its validation rejects is classed other.
func TestFailedReferenceQueryRecordsItsIdentity(t *testing.T) {
	setupTwoVMResultTables(t)
	capture := captureQueryIdentity(t)
	body := `{"space_uid":"bkcc__2","query_list":[{"data_source":"bklog","field_name":"up","reference_name":"a"}],` +
		`"metric_merge":"a","start_time":"1700000000","end_time":"1700000300","step":"60s"}`
	recorder := serveIdentityQuery("/query/ts/reference", HandlerQueryReference, body, http.Header{"X-Alarmd-Strategy": {"4101"}})
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())

	handler := capture.attributes(t, "handler-query-reference")
	require.Equal(t, metadata.FailureClassOther, handler["error.class"])
	require.Equal(t, "4101", handler["query-strategy"])
	require.Equal(t, `["up"]`, handler["query-metrics"])
	require.NotContains(t, handler, "query-tables", "the request names no result table")
	require.Equal(t, "300", handler["query-range-seconds"])
	lines := capture.failedLines()
	require.Len(t, lines, 1)
	require.Equal(t, "[query_failed] api=/query/ts/reference source=username:test strategy=4101 space=bkcc__2 tenant=system"+
		" metrics=up tables=- start=1700000000 end=1700000300 step=60s fp="+handler["query-fingerprint"]+
		" status=400 class=other", lines[0])
}

// The strategy header becomes a span attribute only when the request carries it, and a malformed value is never
// copied out.
func TestQueryStrategyAttribute(t *testing.T) {
	for _, test := range []struct {
		name   string
		header http.Header
		want   string
		absent bool
	}{
		{name: "absent", header: http.Header{}, absent: true},
		{name: "malformed", header: http.Header{"X-Alarmd-Strategy": {"4101;secret"}}, want: trace.InvalidHeaderValue},
		{name: "too long", header: http.Header{"X-Alarmd-Strategy": {strings.Repeat("1", 257)}}, want: trace.InvalidHeaderValue},
		{name: "only a count", header: http.Header{"X-Alarmd-Strategy": {"+120"}}, want: "+120"},
	} {
		t.Run(test.name, func(t *testing.T) {
			failVMQueries(t)
			capture := captureQueryIdentity(t)
			serveIdentityQuery("/query/ts", HandlerQueryTs, identityVMQueryTs, test.header)

			handler := capture.attributes(t, "handler-query-ts")
			lines := capture.failedLines()
			require.Len(t, lines, 1)
			if test.absent {
				require.NotContains(t, handler, "query-strategy")
				require.Contains(t, lines[0], " strategy=- ")
				return
			}
			require.Equal(t, test.want, handler["query-strategy"])
			require.Contains(t, lines[0], " strategy="+test.want+" ")
			require.NotContains(t, handler["request-header"], "secret")
			require.NotContains(t, lines[0], "secret")
			require.NotContains(t, lines[0], "111111")
		})
	}
}

// A PromQL query gets its fingerprint from the request and its metrics once the PromQL is parsed.
func TestFailedPromQLQueryRecordsItsIdentity(t *testing.T) {
	failVMQueries(t)
	capture := captureQueryIdentity(t)
	body := `{"promql":"sum(rate(bkmonitor:coverage_a:__default__:up[1m]))","start":"1700000000","end":"1700000600","step":"60s"}`
	recorder := serveIdentityQuery("/query/ts/promql", HandlerQueryPromQL, body, http.Header{"X-Alarmd-Strategy": {"4101"}})
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())

	handler := capture.attributes(t, "handler-query-promql")
	require.Equal(t, metadata.FailureClassVMMaxSamples, handler["error.class"])
	require.Equal(t, `["up"]`, handler["query-metrics"])
	require.Equal(t, `["coverage_a.__default__"]`, handler["query-tables"])
	require.Equal(t, "600", handler["query-range-seconds"])
	lines := capture.failedLines()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], " strategy=4101 ")
	require.Contains(t, lines[0], " metrics=up tables=coverage_a.__default__ start=1700000000 end=1700000600 step=60s fp="+handler["query-fingerprint"]+" ")
}

// A request that never parses has no identity: it still fails once, with a bounded line and no panic.
func TestUnparsedQueryFailsWithoutIdentity(t *testing.T) {
	for _, test := range []struct {
		path    string
		handler gin.HandlerFunc
		span    string
	}{
		{"/query/ts", HandlerQueryTs, "handler-query-ts"},
		{"/query/ts/promql", HandlerQueryPromQL, "handler-query-promql"},
		{"/query/ts/reference", HandlerQueryReference, "handler-query-reference"},
	} {
		t.Run(test.path, func(t *testing.T) {
			setupTwoVMResultTables(t)
			capture := captureQueryIdentity(t)
			recorder := serveIdentityQuery(test.path, test.handler, `{"query_list": [`, http.Header{"Cookie": {"session=secret-cookie"}})
			require.Equal(t, http.StatusBadRequest, recorder.Code)

			handler := capture.attributes(t, test.span)
			require.Equal(t, metadata.FailureClassOther, handler["error.class"])
			require.NotContains(t, handler, "query-fingerprint")
			lines := capture.failedLines()
			require.Len(t, lines, 1)
			require.Equal(t, "[query_failed] api="+test.path+" source=username:test strategy=- space=bkcc__2 tenant=system"+
				" metrics=- tables=- start=- end=- step=- fp=- status=400 class=other", lines[0])
		})
	}
}

// A successful query keeps its identity on the span and logs no failure.
func TestSuccessfulQueryLogsNoFailure(t *testing.T) {
	setupTwoVMResultTables(t)
	raw := `{"result":true,"code":"00","data":{"vm_query_cluster":{"storage_cluster_list":["storage-a"]},"list":[{"status":"success","isPartial":false,"data":` +
		`{"resultType":"matrix","result":[{"metric":{"service":"api"},"values":[[1700000000,"7"],[1700000060,"8"]]}]}}]}}`
	mock.Vm.SetFallback(func(string) (any, bool) { return raw, true })
	t.Cleanup(func() { mock.Vm.SetFallback(nil) })
	capture := captureQueryIdentity(t)
	recorder := serveIdentityQuery("/query/ts", HandlerQueryTs, identityVMQueryTs, http.Header{"X-Alarmd-Strategy": {"4101"}})
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	handler := capture.attributes(t, "handler-query-ts")
	require.NotContains(t, handler, "error.class")
	require.Regexp(t, regexp.MustCompile(`^[0-9a-f]{16}$`), handler["query-fingerprint"])
	require.Equal(t, "4101", handler["query-strategy"])
	require.Empty(t, capture.failedLines())
}

// Every value taken from the request is cut and stripped of separators, so a line cannot be split or forged.
func TestQueryFailedLineIsBounded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:" + strings.Repeat("x", 500) + " class=other\nnext", SpaceUID: "bkcc__2 fp=0", TenantID: "t=1"})
	names := []string{strings.Repeat("a", 500), "b c", "d=e", "f,g", "h\ni", "j", "k"}
	ctx = metadata.WithQueryIdentity(ctx, &metadata.QueryIdentity{
		Fingerprint: "0123456789abcdef",
		Metrics:     boundedNames(names),
		Tables:      boundedNames(names),
		Start:       1700000000,
		End:         1700000060,
		Step:        strings.Repeat("s", 500),
	})
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/query/ts", nil).WithContext(ctx)
	c.Request.Header.Set(trace.AlarmdStrategyHeader, strings.Repeat("1,", 127)+"+9")

	line := queryFailedLine(ctx, c, http.StatusBadRequest, metadata.FailureClassOther)
	require.LessOrEqual(t, len(line), queryFailedLineBytes)
	require.NotContains(t, line, "\n")
	require.Equal(t, 13, strings.Count(line, "="), line)
	require.True(t, strings.HasSuffix(line, " status=400 class=other"), line)
	require.Contains(t, line, " metrics="+strings.Repeat("a", queryFailedFieldBytes-3)+"...,b_c,d_e,f_g,h_i,+2 ")
	for _, field := range strings.Fields(line)[1:] {
		key, value, ok := strings.Cut(field, "=")
		require.True(t, ok, field)
		if key == "strategy" || key == "metrics" || key == "tables" {
			continue
		}
		require.LessOrEqual(t, len(value), queryFailedFieldBytes, field)
	}
}

// The identity costs one more marshal of the request; this measures it beside the marshal the handler already does
// for the query-body attribute.
func BenchmarkQueryTsIdentity(b *testing.B) {
	query := identityQueryTs()
	b.Run("identity", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = queryTsIdentity(query)
		}
	})
	b.Run("existing-body-marshal", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = json.Marshal(query)
		}
	})
}
