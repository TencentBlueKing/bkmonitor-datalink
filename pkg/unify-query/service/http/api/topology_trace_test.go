// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/rawexec"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/middleware"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/proxy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	router "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

type topologyTraceWriter struct {
	*httptest.ResponseRecorder
	t          *testing.T
	recorder   *tracetest.SpanRecorder
	fail       bool
	shortWrite bool
}

func (w *topologyTraceWriter) Write(body []byte) (int, error) {
	for _, span := range w.recorder.Ended() {
		require.NotEqual(w.t, "handler-api-relation-v1beta3-topology", span.Name(), "root must remain open through write")
	}
	if w.shortWrite {
		return len(body) - 1, nil
	}
	if w.fail {
		return 0, errors.New("test writer failed")
	}
	return w.ResponseRecorder.Write(body)
}

func TestTopologyFullHTTPTraceLifecycle(t *testing.T) {
	log.InitTestLogger()
	for _, proxied := range []bool{false, true} {
		for _, test := range []struct {
			name, body   string
			writeFailure bool
			shortWrite   bool
		}{
			{name: "empty", body: `{"query_list":[]}`},
			{name: "item validation", body: `{"query_list":[{}]}`},
			{name: "decode rejection", body: `{"query_list":"invalid"}`},
			{name: "write failure", body: `{"query_list":[]}`, writeFailure: true},
			{name: "short write", body: `{"query_list":[]}`, writeFailure: true, shortWrite: true},
		} {
			t.Run(test.name+map[bool]string{false: "/direct", true: "/proxy"}[proxied], func(t *testing.T) {
				recorder := tracetest.NewSpanRecorder()
				provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
				old := otel.GetTracerProvider()
				otel.SetTracerProvider(provider)
				t.Cleanup(func() { otel.SetTracerProvider(old); require.NoError(t, provider.Shutdown(context.Background())) })
				w := &topologyTraceWriter{ResponseRecorder: httptest.NewRecorder(), t: t, recorder: recorder, fail: test.writeFailure, shortWrite: test.shortWrite}
				c, _ := gin.CreateTestContext(w)
				body := test.body
				if proxied {
					const route = "/test-full-topology-trace"
					if _, registered := metadata.GetHandler(route); !registered {
						metadata.AddHandler(route, HandlerAPIRelationV1Beta3Topology)
					}
					body = `{"path":"` + route + `","data":` + body + `}`
				}
				c.Request = httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(body))
				if proxied {
					proxy.HandleProxy(c)
				} else {
					HandlerAPIRelationV1Beta3Topology(c)
				}
				require.Len(t, recorder.Ended(), len(recorder.Started()), "all paths end all spans")
				spans := map[string]sdktrace.ReadOnlySpan{}
				byID := map[string]sdktrace.ReadOnlySpan{}
				for _, span := range recorder.Ended() {
					spans[span.Name()] = span
					byID[span.SpanContext().SpanID().String()] = span
				}
				for _, name := range []string{"handler-api-relation-v1beta3-topology", "timegraph-admission", "topology-read-request-body", "topology-decode-request", "http-response-encode-write", "http-response-encode", "http-response-write", "timegraph-release-admission"} {
					require.NotNil(t, spans[name], name)
				}
				root := spans["handler-api-relation-v1beta3-topology"]
				for _, span := range recorder.Ended() {
					require.Equal(t, root.SpanContext().TraceID(), span.SpanContext().TraceID(), span.Name())
					if span.Parent().IsValid() {
						parent := byID[span.Parent().SpanID().String()]
						require.NotNil(t, parent, span.Name())
						require.False(t, span.StartTime().Before(parent.StartTime()), span.Name())
						require.False(t, span.EndTime().After(parent.EndTime()), span.Name())
					}
				}
				if proxied {
					require.Equal(t, spans["handler-proxy"].SpanContext().SpanID(), root.Parent().SpanID())
					require.NotNil(t, spans["proxy-decode-request"])
				}
				if test.writeFailure {
					require.Equal(t, codes.Error, spans["http-response-encode-write"].Status().Code)
					require.Equal(t, codes.Error, root.Status().Code)
					if proxied {
						require.Equal(t, codes.Error, spans["handler-proxy"].Status().Code)
					}
				}
				if test.name == "item validation" {
					require.NotNil(t, spans["timegraph-encode-topology-item"])
				}
				require.Zero(t, topologyObservation(t, "cmdb_topology_admission_active", nil).GetGauge().GetValue())
			})
		}
	}
}

func TestTopologyDynamicValidation(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		types        []string
		ranged, want bool
		err          string
	}{
		{name: "ordinary"}, {name: "ordinary compact range", format: "compact-v1", ranged: true},
		{name: "trace", types: []string{"trace"}, want: true},
		{name: "snapshots", format: "snapshots", types: []string{"trace"}, want: true},
		{name: "range", types: []string{"trace"}, ranged: true, err: "topology_range"},
		{name: "compact", types: []string{"trace"}, format: "compact-v1", err: "snapshots"},
		{name: "unknown format", types: []string{"trace"}, format: "other", err: "snapshots"},
		{name: "unknown type", types: []string{"trace", "other"}, err: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := validateTopologyDynamic(cmdb.SharedTopologyQuery{Dynamic: tc.types, ResponseFormat: tc.format}, tc.ranged)
			require.Equal(t, tc.want, want)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

const traceTestEnd = 1750000000

type traceTestRouter struct {
	routes  map[influxdb.TraceAppKey]*influxdb.TraceAppRoute
	status  map[influxdb.TraceAppKey]influxdb.TraceRouteStatus
	details map[traceTableKey]*router.ResultTableDetail
	lookups []influxdb.TraceAppKey
	reads   []traceTableKey
}

func (r *traceTestRouter) LookupTraceApp(_ context.Context, app influxdb.TraceAppKey) (*influxdb.TraceAppRoute, influxdb.TraceRouteStatus) {
	r.lookups = append(r.lookups, app)
	return r.routes[app], r.status[app]
}
func (r *traceTestRouter) GetResultTableByTenant(_ context.Context, tenant, id string, ignore bool) *router.ResultTableDetail {
	if ignore {
		panic("unexpected ignoreKeyNotFound")
	}
	key := traceTableKey{tenant, id}
	r.reads = append(r.reads, key)
	return r.details[key]
}

type traceFixture struct {
	ctx            context.Context
	q              cmdb.SharedTopologyQuery
	s              cmdb.SharedTopologySnapshot
	r              *traceTestRouter
	e              traceEnricher
	caller, callee influxdb.TraceAppKey
}

func newTraceFixture(t *testing.T) *traceFixture {
	t.Helper()
	metadata.InitMetadata()
	ctx := metadata.WithQueryMetadata(metadata.InitHashID(context.Background()))
	metadata.SetUser(ctx, &metadata.User{TenantID: "tenant_a", SpaceUID: "bkcc__17"})
	a := influxdb.TraceAppKey{BkTenantID: "tenant_a", BkBizID: 17, AppName: "orders"}
	b := influxdb.TraceAppKey{BkTenantID: "tenant_b", BkBizID: 31, AppName: "shipping"}
	ctx = context.WithValue(ctx, metadata.JwtPayLoadKey, middleware.JwtPayLoad{"authorized_apm_apps": []any{"tenant_a:17:orders", map[string]any{"bk_tenant_id": "tenant_b", "bk_biz_id": float64(31), "app_name": "shipping"}}})
	r := &traceTestRouter{
		routes: map[influxdb.TraceAppKey]*influxdb.TraceAppRoute{
			a: {TableID: "apm_global.shared_trace", RouteTenant: "system", IsShared: true},
			b: {TableID: "apm_global.shared_trace", RouteTenant: "system", IsShared: true},
		},
		status: make(map[influxdb.TraceAppKey]influxdb.TraceRouteStatus),
		details: map[traceTableKey]*router.ResultTableDetail{
			{"system", "apm_global.shared_trace"}: {TableId: "apm_global.shared_trace", StorageId: 27, StorageType: "elasticsearch", DB: "shared_index", Measurement: "shared_index"},
		},
	}
	f := &traceFixture{ctx: ctx, q: cmdb.SharedTopologyQuery{SpaceUID: "bkcc__17", LookBackDelta: "1m", Dynamic: []string{"trace"}},
		s: cmdb.SharedTopologySnapshot{Timestamp: traceTestEnd * 1000, Nodes: []cmdb.SharedTopologyNode{
			{ID: 1, ResourceType: "apm_service", Dimensions: cmdb.Matcher{"apm_application_name": "orders", "apm_service_name": "orders-api"}},
			{ID: 2, ResourceType: "apm_service", Dimensions: cmdb.Matcher{"bk_biz_id": "31", "bk_tenant_id": "tenant_b", "apm_application_name": "shipping", "apm_service_name": "shipping-worker"}},
		}, Edges: []cmdb.SharedTopologyEdge{{Source: 2, Target: 1, Direction: "inbound", RelationType: "apm_service_to_apm_service"}}},
		r: r, e: defaultTraceEnricher, caller: a, callee: b}
	f.e.router = func() (traceRouter, error) { return r, nil }
	f.e.now = func() time.Time { return time.Unix(traceTestEnd, 0) }
	return f
}

func (f *traceFixture) run(b *traceQueryBudget) *cmdb.EdgeDynamicTrace {
	enrichSnapshotDynamicTrace(f.ctx, f.q, &f.s, b, f.e)
	return f.s.EdgeDynamic[0].Trace
}

type traceTestInstance struct {
	tsdb.Instance
	query func(*metadata.Query, time.Time, time.Time, chan<- map[string]any) (*metadata.ResultTableOption, error)
}

func (i traceTestInstance) QueryRawData(_ context.Context, q *metadata.Query, start, end time.Time, rows chan<- map[string]any) (int64, int64, *metadata.ResultTableOption, error) {
	opt, err := i.query(q, start, end, rows)
	return 0, 0, opt, err
}

func traceTestRow(id, span, parent, kind string) map[string]any {
	return map[string]any{"trace_id": id, "span_id": span, "parent_span_id": parent, "kind": kind}
}

func TestTopologyTraceCrossStorage(t *testing.T) {
	f := newTraceFixture(t)
	for _, app := range []influxdb.TraceAppKey{f.caller, f.callee} {
		for _, storage := range []struct {
			backend  string
			id       int64
			switched int64
			unit     string
		}{
			{"doris", 40, traceTestEnd - 100, "ms"}, {"elasticsearch", 16, traceTestEnd, "us"},
		} {
			table := "apm." + app.AppName + "_" + storage.backend
			source := &f.r.routes[app].Source
			source.HistoryLinkInfo = append(source.HistoryLinkInfo, router.TraceHistoryLink{
				TableID: table, RouteTenant: "tenant_a", SwitchedAt: storage.switched,
			})
			detail := &router.ResultTableDetail{TableId: table, StorageId: storage.id,
				StorageType: storage.backend, DB: "previous_index", Measurement: "previous_index"}
			detail.Options.TimeField.Unit = storage.unit
			f.r.details[traceTableKey{"tenant_a", table}] = detail
		}
	}
	conf := defaultTraceBudgetConfig()
	conf.TraceBatchSize = 1
	var mu sync.Mutex
	var reads []string
	instance := traceTestInstance{query: func(qry *metadata.Query, start, end time.Time, out chan<- map[string]any) (*metadata.ResultTableOption, error) {
		if qry.Size != conf.PageLimit || !qry.IsSearchAfter || !slices.Equal(qry.Orders, structured.OrderBy{"-end_time", "-trace_id", "-span_id"}.Orders()) {
			return nil, fmt.Errorf("invalid physical page: size %d, orders %v", qry.Size, qry.Orders)
		}
		if len(qry.AllConditions) != 1 {
			return nil, fmt.Errorf("conditions not conjoined: %v", qry.AllConditions)
		}
		fields := map[string][]string{}
		for _, field := range qry.AllConditions[0] {
			name := field.DimensionName
			if name == "start_time" {
				name += field.Operator
			} else if field.Operator != structured.ConditionEqual {
				return nil, fmt.Errorf("unexpected operator for %s: %s", name, field.Operator)
			}
			fields[name] = field.Value
		}
		caller := slices.Equal(fields["resource.service.name"], []string{"orders-api"})
		app := f.callee
		if caller {
			app = f.caller
		}
		if qry.StorageID == "27" && (!slices.Equal(fields["bk_biz_id"], []string{strconv.Itoa(app.BkBizID)}) || !slices.Equal(fields["app_name"], []string{app.AppName})) {
			return nil, fmt.Errorf("missing shared isolation: %v", fields)
		}
		if qry.StorageID != "27" && (fields["bk_biz_id"] != nil || fields["app_name"] != nil) {
			return nil, errors.New("unexpected shared filters on exclusive history")
		}
		startSec := int64(traceTestEnd - 61)
		if caller {
			startSec++
			scale := int64(1000000)
			if qry.StorageID == "40" {
				scale = 1000
			}
			if !slices.Equal(fields["kind"], []string{"3", "4"}) || !slices.Equal(fields["start_time"+structured.ConditionLte], []string{strconv.FormatInt(traceTestEnd*scale, 10)}) ||
				!slices.Equal(fields["start_time"+structured.ConditionGt], []string{strconv.FormatInt(startSec*scale, 10)}) {
				return nil, fmt.Errorf("incorrect caller conditions %v", fields)
			}
		} else if !slices.Equal(fields["resource.service.name"], []string{"shipping-worker"}) || !slices.Equal(fields["kind"], []string{"2", "5"}) || len(fields["trace_id"]) != 1 {
			return nil, fmt.Errorf("incorrect callee conditions %v", fields)
		}
		if start.Unix() != startSec || end.Unix() != traceTestEnd+60 {
			return nil, fmt.Errorf("window [%d,%d]", start.Unix(), end.Unix())
		}
		mu.Lock()
		reads = append(reads, qry.StorageID+":"+app.AppName)
		mu.Unlock()
		if qry.ResultTableOption != nil && len(qry.ResultTableOption.SearchAfter) > 0 {
			return nil, nil
		}
		if caller {
			switch qry.StorageID {
			case "40":
				out <- traceTestRow("t2", "p", "", "4")
			case "16":
				out <- traceTestRow("t1", "c", "", "3")
			case "27":
				out <- traceTestRow("t1", "c", "", "3")
			}
		} else if qry.StorageID == "27" || qry.StorageID == "16" {
			if fields["trace_id"][0] == "t1" {
				out <- traceTestRow("t1", "s", "c", "2")
				out <- traceTestRow("t1", "indirect", "s", "2")
				out <- traceTestRow("t1", "wrong-kind", "c", "5")
				out <- traceTestRow("t1", "", "c", "2")
			} else {
				out <- traceTestRow("t2", "k", "p", "5")
			}
		}
		return &metadata.ResultTableOption{SearchAfter: []any{"cursor"}}, nil
	}}
	f.e.resolve = func(_ context.Context, _ *metadata.Query) tsdb.Instance { return instance }
	f.e.read = func(exec *rawexec.Executor, ctx context.Context, q *structured.QueryTs) (*rawexec.PageResult, error) {
		page, err := exec.ExecutePage(ctx, q)
		if err != nil {
			t.Errorf("raw plan: %v", err)
		} else {
			for _, failure := range page.FailedTargets {
				t.Errorf("physical read: %v", failure.Err)
			}
		}
		return page, err
	}
	result := f.run(newTraceQueryBudget(conf))
	require.Equal(t, "complete", result.Status, "%+v", result)
	require.Equal(t, []cmdb.TraceMatch{
		{TraceID: "t1", SpanPairs: []cmdb.TraceSpanPair{{CallerSpanID: "c", CalleeSpanID: "s", CallMode: "sync"}}},
		{TraceID: "t2", SpanPairs: []cmdb.TraceSpanPair{{CallerSpanID: "p", CalleeSpanID: "k", CallMode: "async"}}},
	}, result.Matches)
	require.Equal(t, &cmdb.TraceBusinessWindow{StartExclusive: traceTestEnd - 60, EndInclusive: traceTestEnd}, result.BusinessWindowS)
	require.Equal(t, &cmdb.TraceRawWindows{Client: [2]int64{traceTestEnd - 60, traceTestEnd + 60}, Server: [2]int64{traceTestEnd - 61, traceTestEnd + 60}}, result.RawWindowsS)
	for _, id := range []string{"16", "27", "40"} {
		for _, app := range []string{"orders", "shipping"} {
			require.Contains(t, reads, id+":"+app)
		}
	}
	require.Equal(t, []influxdb.TraceAppKey{f.caller, f.callee}, f.r.lookups)
	for _, key := range []traceTableKey{{"tenant_a", "apm.orders_doris"}, {"tenant_a", "apm.shipping_elasticsearch"}, {"system", "apm_global.shared_trace"}} {
		require.Contains(t, f.r.reads, key)
	}
}

func TestTopologyTracePageAccounting(t *testing.T) {
	const target = "A"
	for _, tc := range []struct {
		name    string
		edit    func(*rawexec.PageResult)
		config  func(*traceBudgetConfig)
		reasons []string
		calls   int
	}{
		{name: "empty complete", calls: 1},
		{name: "partial shards", edit: func(p *rawexec.PageResult) { p.PartialShardTargets = []string{target} }, reasons: []string{"partial_es_shards"}, calls: 1},
		{name: "missing index", edit: func(p *rawexec.PageResult) {
			p.ExecutedTargets = nil
			p.ExhaustedTargets = nil
			p.SkippedTargets = []rawexec.TargetIssue{{TargetID: target, Reason: "missing_index_prefix"}}
		}, reasons: []string{"missing_index_prefix"}, calls: 1},
		{name: "target failed", edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.FailedTargets = []rawexec.TargetIssue{{TargetID: target, Reason: "target_query_failed", Err: errors.New("secret physical route")}}
		}, reasons: []string{"target_query_failed"}, calls: 1},
		{name: "offset", edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{{}}
			p.OffsetFallbackIDs = []string{target}
		}, reasons: []string{"pagination_unstable"}, calls: 1},
		{name: "no cursor", edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{{}}
		}, reasons: []string{"pagination_unstable"}, calls: 1},
		{name: "repeated cursor", edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{{}}
			p.TargetOptions[target] = &metadata.ResultTableOption{SearchAfter: []any{123, "t", "s"}}
		}, reasons: []string{"pagination_unstable"}, calls: 2},
		{name: "row budget", config: func(c *traceBudgetConfig) { c.MaxScanRows = 1 }, edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{{}}
			p.TargetOptions[target] = &metadata.ResultTableOption{SearchAfter: []any{123}}
		}, reasons: []string{"budget_exhausted"}, calls: 1},
		{name: "page budget", config: func(c *traceBudgetConfig) { c.MaxPagesPerTarget = 1 }, edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{{}}
			p.TargetOptions[target] = &metadata.ResultTableOption{SearchAfter: []any{123}}
		}, reasons: []string{"budget_exhausted"}, calls: 1},
		{name: "slot refused", config: func(c *traceBudgetConfig) { c.MaxInflight = 0 }, reasons: []string{"budget_exhausted"}, calls: 0},
		{name: "candidate budget", config: func(c *traceBudgetConfig) { c.MaxCandidateTraces = 0 }, edit: func(p *rawexec.PageResult) {
			p.ExhaustedTargets = nil
			p.RowsByTarget[target] = []map[string]any{traceTestRow("t1", "s", "", "3")}
			p.TargetOptions[target] = &metadata.ResultTableOption{SearchAfter: []any{123}}
		}, reasons: []string{"budget_exhausted"}, calls: 1},
		{name: "unaccounted target", edit: func(p *rawexec.PageResult) { p.ExecutedTargets = nil; p.ExhaustedTargets = nil }, reasons: []string{"target_query_failed"}, calls: 1},
		{name: "combined gaps", edit: func(p *rawexec.PageResult) {
			p.PartialShardTargets = []string{target, target}
			p.SkippedTargets = []rawexec.TargetIssue{{TargetID: "B"}}
		}, reasons: []string{"missing_index_prefix", "partial_es_shards"}, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTraceFixture(t)
			conf := defaultTraceBudgetConfig()
			if tc.config != nil {
				tc.config(&conf)
			}
			calls := 0
			f.e.read = func(exec *rawexec.Executor, ctx context.Context, q *structured.QueryTs) (*rawexec.PageResult, error) {
				p := &rawexec.PageResult{PlannedTargets: []rawexec.TargetInfo{{TargetID: target}}, ExecutedTargets: []string{target}, ExhaustedTargets: []string{target}, RowsByTarget: make(map[string][]map[string]any), TargetOptions: make(metadata.ResultTableOptions)}
				release, err := exec.AcquireSlot(ctx)
				if err != nil {
					p.ExecutedTargets = nil
					p.ExhaustedTargets = nil
					p.FailedTargets = []rawexec.TargetIssue{{TargetID: target, Reason: "budget_exhausted", Err: err}}
					return p, nil
				}
				defer release()
				calls++
				require.Equal(t, []string{"orders-api"}, q.QueryList[0].Conditions.FieldList[0].Value, "callee must never receive an empty candidate list")
				if tc.edit != nil {
					tc.edit(p)
				}
				return p, nil
			}
			r := f.run(newTraceQueryBudget(conf))
			status := "complete"
			if len(tc.reasons) > 0 {
				status = "partial"
			}
			require.Equal(t, status, r.Status)
			require.Equal(t, tc.reasons, r.PartialReasons)
			require.Equal(t, []cmdb.TraceMatch{}, r.Matches)
			require.Equal(t, tc.calls, calls)
		})
	}
}

func TestTopologyTraceUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		edit         func(*traceFixture)
		lookups      int
	}{
		{"no signed grant", "permission_denied", func(f *traceFixture) { f.ctx = context.WithValue(f.ctx, metadata.JwtPayLoadKey, map[string]any{}) }, 0},
		{"caller denied", "permission_denied", func(f *traceFixture) {
			f.ctx = context.WithValue(f.ctx, metadata.JwtPayLoadKey, map[string]any{"authorized_apm_apps": []string{"tenant_b:31:shipping"}})
		}, 0},
		{"callee denied", "permission_denied", func(f *traceFixture) {
			f.ctx = context.WithValue(f.ctx, metadata.JwtPayLoadKey, map[string]any{"authorized_apm_apps": []string{"tenant_a:17:orders"}})
		}, 0},
		{"peer has no business identity", "endpoint_identity_unresolved", func(f *traceFixture) {
			f.q.SpaceUID = "bkci__17"
			f.s.Nodes[0].Dimensions["bk_biz_id"] = "17"
			delete(f.s.Nodes[1].Dimensions, "bk_biz_id")
		}, 0},
		{"missing service", "endpoint_identity_unresolved", func(f *traceFixture) { delete(f.s.Nodes[1].Dimensions, "apm_service_name") }, 0},
		{"bad explicit business", "endpoint_identity_unresolved", func(f *traceFixture) { f.s.Nodes[1].Dimensions["bk_biz_id"] = "0" }, 0},
		{"route conflict", "trace_route_conflict", func(f *traceFixture) { f.r.status[f.callee] = influxdb.TraceRouteConflict }, 2},
		{"route missing", "trace_route_missing", func(f *traceFixture) { f.r.status[f.caller] = influxdb.TraceRouteMissing }, 1},
		{"missing table", "no_readable_storage", func(f *traceFixture) { clear(f.r.details) }, 1},
		{"bad time unit", "no_readable_storage", func(f *traceFixture) {
			for _, d := range f.r.details {
				d.Options.TimeField.Unit = "weeks"
			}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTraceFixture(t)
			tc.edit(f)
			f.e.read = func(*rawexec.Executor, context.Context, *structured.QueryTs) (*rawexec.PageResult, error) {
				t.Fatal("unexpected storage read")
				return nil, nil
			}
			r := f.run(newTraceQueryBudget(defaultTraceBudgetConfig()))
			require.Equal(t, "unavailable", r.Status)
			require.Equal(t, tc.reason, r.UnavailableReason)
			require.Equal(t, []cmdb.TraceMatch{}, r.Matches)
			require.Len(t, f.r.lookups, tc.lookups)
			wire, err := json.Marshal(r)
			require.NoError(t, err)
			for _, secret := range []string{"shipping", "orders", "tenant_a", "tenant_b", "shared_trace", "secret physical route", "t-secret"} {
				require.NotContains(t, string(wire), secret)
			}
		})
	}
}

func TestTopologyTraceMigrationWindows(t *testing.T) {
	const day = 86400
	for _, tc := range []struct {
		name       string
		start, end int64
		want       []string
		gaps       []string
	}{
		{"past", traceTestEnd - 3*day, traceTestEnd - day - 1801, []string{"past"}, []string{"retention_exceeded"}},
		{"overlap", traceTestEnd - day - 1800, traceTestEnd - day + 1800, []string{"past", "middle"}, nil},
		{"between", traceTestEnd - day + 1801, traceTestEnd - 1801, []string{"middle"}, nil},
		{"last switch", traceTestEnd + 1800, traceTestEnd + 1800, []string{"middle", "apm_global.shared_trace"}, nil},
		{"current", traceTestEnd + 1801, traceTestEnd + 2000, []string{"apm_global.shared_trace"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTraceFixture(t)
			f.r.routes[f.caller].Source.HistoryLinkInfo = []router.TraceHistoryLink{{TableID: "middle", RouteTenant: "tenant_a", SwitchedAt: traceTestEnd}, {TableID: "past", RouteTenant: "tenant_a", SwitchedAt: traceTestEnd - day, Retention: 2}, {TableID: "past", RouteTenant: "tenant_a", SwitchedAt: traceTestEnd - day, Retention: 2}}
			for _, name := range []string{"past", "middle"} {
				f.r.details[traceTableKey{"tenant_a", name}] = &router.ResultTableDetail{TableId: name, StorageType: "doris", StorageId: 40}
			}
			gaps := make(traceGaps)
			tables, err := traceTables(f.ctx, f.r, f.caller, [2]int64{tc.start, tc.end}, traceTestEnd, gaps)
			require.Empty(t, err)
			var ids []string
			for _, table := range tables {
				ids = append(ids, table.db.TableID)
			}
			require.Equal(t, tc.want, ids)
			require.Len(t, gaps, len(tc.gaps))
			for _, gap := range tc.gaps {
				require.Contains(t, gaps, gap)
			}
		})
	}
}

func TestTopologyTraceStreaming(t *testing.T) {
	edge := cmdb.SharedTopologyEdge{Source: 1, Target: 2, RelationType: "apm_service_to_apm_service"}
	static := cmdb.SharedTopologyEdge{Source: 2, Target: 3, RelationType: "belongs_to"}
	frames := []cmdb.SharedTopologySnapshot{
		{Timestamp: 1, Edges: []cmdb.SharedTopologyEdge{edge, static}},
		{Timestamp: 2, Edges: []cmdb.SharedTopologyEdge{edge, static}},
		{Timestamp: 3, Edges: []cmdb.SharedTopologyEdge{edge, static}},
	}
	for i, id := range []string{"first", "second"} {
		frames[i].EdgeDynamic = map[int]*cmdb.EdgeDynamic{0: {Trace: &cmdb.EdgeDynamicTrace{Status: "complete", Matches: []cmdb.TraceMatch{{TraceID: id}}}}}
	}
	result := encodeTopologyItem(context.Background(), "snapshots", cmdb.SharedTopologyResult{PointCount: 3}, func(yield func(cmdb.SharedTopologySnapshot) error) error { return topologySnapshotSlice(frames)(yield) }, "")
	require.NoError(t, result.err)
	var item struct {
		Snapshots []struct{ Edges []json.RawMessage }
	}
	require.NoError(t, json.Unmarshal(bytes.Join(result.parts, nil), &item))
	require.Len(t, item.Snapshots, 3)
	expected, err := json.Marshal(static)
	require.NoError(t, err)
	for i, s := range item.Snapshots {
		require.Equal(t, string(expected), string(s.Edges[1]))
		var row struct{ Dynamic *cmdb.EdgeDynamic }
		require.NoError(t, json.Unmarshal(s.Edges[0], &row))
		if i == 2 {
			require.Nil(t, row.Dynamic)
			want, _ := json.Marshal(edge)
			require.Equal(t, string(want), string(s.Edges[0]))
		} else {
			require.Equal(t, frames[i].EdgeDynamic[0], row.Dynamic)
		}
	}
}

func TestTopologyDynamicBatchHTTP(t *testing.T) {
	useTopologyStreamTestEnvironment(t)
	for _, tc := range []struct {
		name, dynamicFormat string
		want                int
	}{
		{"instant snapshots", "snapshots", http.StatusOK},
		{"invalid compact item", "compact-v1", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := []cmdb.SharedTopologyQuery{
				{Timestamp: traceTestEnd, Sources: []cmdb.TopologySource{{SourceType: "apm_service", SourceInfo: cmdb.Matcher{"apm_application_name": "A", "apm_service_name": "a"}}}, Dynamic: []string{"trace"}, ResponseFormat: tc.dynamicFormat},
				{Timestamp: traceTestEnd, Sources: []cmdb.TopologySource{{SourceType: "apm_service", SourceInfo: cmdb.Matcher{"apm_application_name": "A", "apm_service_name": "a"}}}},
			}
			for i := range queries {
				queries[i].AllowedRelationTypes = []string{"unselected_relation"}
			}
			data, err := json.Marshal(cmdb.SharedTopologyRequest{QueryList: queries})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/relation/v1beta3/topology", bytes.NewReader(data))
			ctx := metadata.InitHashID(c.Request.Context())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkcc__17"})
			c.Request = c.Request.WithContext(ctx)
			HandlerAPIRelationV1Beta3Topology(c)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var batch struct {
				Data []struct {
					Code    int
					Message string
				}
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &batch))
			require.Len(t, batch.Data, 2)
			require.Equal(t, tc.want, batch.Data[0].Code, batch.Data[0].Message)
			require.Equal(t, http.StatusOK, batch.Data[1].Code, batch.Data[1].Message)
		})
	}
}

func TestTopologyTraceIndependentTargetCursors(t *testing.T) {
	f := newTraceFixture(t)
	b := newTraceQueryBudget(defaultTraceBudgetConfig())
	pending := map[string]int{"one": 1, "two": 2}
	var pages int
	f.e.read = func(exec *rawexec.Executor, ctx context.Context, q *structured.QueryTs) (*rawexec.PageResult, error) {
		pages++
		p := &rawexec.PageResult{RowsByTarget: make(map[string][]map[string]any), TargetOptions: make(metadata.ResultTableOptions)}
		for _, id := range []string{"one", "two"} {
			p.PlannedTargets = append(p.PlannedTargets, rawexec.TargetInfo{TargetID: id})
			if pages > 1 {
				opt := q.ResultTableOptions[id]
				if pending[id] < 0 {
					require.Nil(t, opt)
					p.ExhaustedTargets = append(p.ExhaustedTargets, id)
					continue
				}
				require.Equal(t, []any{id, pages - 1}, opt.SearchAfter)
			}
			release, err := exec.AcquireSlot(ctx)
			require.NoError(t, err)
			release()
			p.ExecutedTargets = append(p.ExecutedTargets, id)
			if pending[id] == 0 {
				p.ExhaustedTargets = append(p.ExhaustedTargets, id)
			} else {
				p.RowsByTarget[id] = []map[string]any{{}}
				p.TargetOptions[id] = &metadata.ResultTableOption{SearchAfter: []any{id, pages}}
			}
			pending[id]--
		}
		return p, nil
	}
	r := f.run(b)
	require.Equal(t, "complete", r.Status)
	require.Equal(t, 3, pages)
	require.Equal(t, b.MaxScanRows-3, b.rows)
}

func TestTopologyTraceBudgetAcrossItems(t *testing.T) {
	f := newTraceFixture(t)
	conf := defaultTraceBudgetConfig()
	conf.MaxPagesPerTarget = 1
	b := newTraceQueryBudget(conf)
	calls := 0
	f.e.resolve = func(context.Context, *metadata.Query) tsdb.Instance {
		calls++
		return traceTestInstance{query: func(*metadata.Query, time.Time, time.Time, chan<- map[string]any) (*metadata.ResultTableOption, error) {
			return nil, nil
		}}
	}
	require.Equal(t, "complete", f.run(b).Status)
	require.Equal(t, conf.MaxScanRows, b.rows)
	r := f.run(b)
	require.Equal(t, "partial", r.Status)
	require.Equal(t, []string{"budget_exhausted"}, r.PartialReasons)
	require.Equal(t, conf.MaxScanRows, b.rows)
	require.Equal(t, 1, calls)
	require.Equal(t, "complete", f.run(newTraceQueryBudget(conf)).Status)
}

func TestTopologyTraceRetainsPairsOnGaps(t *testing.T) {
	f := newTraceFixture(t)
	f.r.routes[f.callee].Source.HistoryLinkInfo = []router.TraceHistoryLink{{TableID: "missing_history", RouteTenant: "tenant_b", SwitchedAt: traceTestEnd, Retention: 1}}
	f.e.now = func() time.Time { return time.Unix(traceTestEnd+86400, 0) }
	f.e.resolve = func(_ context.Context, _ *metadata.Query) tsdb.Instance {
		return traceTestInstance{query: func(q *metadata.Query, start, _ time.Time, out chan<- map[string]any) (*metadata.ResultTableOption, error) {
			if q.ResultTableOption != nil && len(q.ResultTableOption.SearchAfter) > 0 {
				return nil, nil
			}
			if start.Unix() == traceTestEnd-60 {
				out <- traceTestRow("tx", "parent", "", "3")
			} else {
				for _, id := range []string{"s1", "s2"} {
					out <- traceTestRow("tx", id, "parent", "2")
				}
			}
			return &metadata.ResultTableOption{SearchAfter: []any{1}}, nil
		}}
	}
	conf := defaultTraceBudgetConfig()
	conf.MaxSpanPairs = 1
	r := f.run(newTraceQueryBudget(conf))
	require.Equal(t, "partial", r.Status)
	require.Equal(t, []string{"budget_exhausted", "missing_route", "retention_exceeded"}, r.PartialReasons)
	require.Equal(t, []cmdb.TraceMatch{{TraceID: "tx", SpanPairs: []cmdb.TraceSpanPair{{CallerSpanID: "parent", CalleeSpanID: "s1", CallMode: "sync"}}}}, r.Matches)
}

func TestTopologyTraceCancellation(t *testing.T) {
	cfg := defaultTraceBudgetConfig()
	cfg.MaxInflight = 1
	b := newTraceQueryBudget(cfg)
	release, err := b.AcquireSlot(context.Background())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = b.AcquireSlot(ctx)
	require.ErrorIs(t, err, context.Canceled)
	release()
	f := newTraceFixture(t)
	enrichSnapshotDynamicTrace(ctx, f.q, &f.s, b, f.e)
	require.Empty(t, f.r.lookups)
}

type traceTestIAM func(context.Context, influxdb.TraceAppKey) (bool, error)

func (a traceTestIAM) CanViewAPMApplication(ctx context.Context, app influxdb.TraceAppKey) (bool, error) {
	return a(ctx, app)
}

func TestTopologyTraceExternalIAM(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		status  string
	}{
		{"allowed", nil, "complete"},
		{"IAM error", errors.New("private IAM backend detail"), "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTraceFixture(t)
			f.q.LookBackDelta = ""
			f.ctx = context.WithValue(f.ctx, metadata.JwtPayLoadKey, map[string]any{})
			metadata.SetUser(f.ctx, &metadata.User{SpaceUID: f.q.SpaceUID})
			f.caller.BkTenantID = "system"
			f.r.routes[f.caller] = f.r.routes[f.callee]
			// Use the default (outbound) orientation and include unrelated edges.
			f.s.Edges[0].Source, f.s.Edges[0].Target = 1, 2
			f.s.Edges[0].Direction = ""
			f.s.Nodes = append(f.s.Nodes, cmdb.SharedTopologyNode{ID: 3, ResourceType: "host"})
			f.s.Edges = append(f.s.Edges, cmdb.SharedTopologyEdge{Source: 3, Target: 2, RelationType: "apm_service_to_apm_service"}, cmdb.SharedTopologyEdge{Source: 1, Target: 2, RelationType: "other"})
			var checked []influxdb.TraceAppKey
			f.e.authorizer = func() TraceAppAuthorizer {
				return traceTestIAM(func(_ context.Context, app influxdb.TraceAppKey) (bool, error) {
					checked = append(checked, app)
					if app == f.callee {
						return true, tc.failure
					}
					return true, nil
				})
			}
			f.e.resolve = func(context.Context, *metadata.Query) tsdb.Instance {
				return traceTestInstance{query: func(*metadata.Query, time.Time, time.Time, chan<- map[string]any) (*metadata.ResultTableOption, error) {
					return nil, nil
				}}
			}
			conf := defaultTraceBudgetConfig()
			conf.EndTimePadding = 2 * time.Minute
			conf.ClockSkew = 3 * time.Second
			r := f.run(newTraceQueryBudget(conf))
			require.Len(t, f.s.EdgeDynamic, 1)
			require.Equal(t, []influxdb.TraceAppKey{f.caller, f.callee}, checked)
			require.Equal(t, tc.status, r.Status)
			if tc.failure != nil {
				require.Equal(t, "permission_denied", r.UnavailableReason)
				require.Empty(t, f.r.lookups)
			} else {
				require.Equal(t, int64(traceTestEnd-86400), r.BusinessWindowS.StartExclusive)
				require.Equal(t, [2]int64{traceTestEnd - 86400 - 3, traceTestEnd + 120}, r.RawWindowsS.Server)
			}
		})
	}
}
