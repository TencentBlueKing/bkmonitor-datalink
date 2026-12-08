// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v4"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/rawexec"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/middleware"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	router "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

type traceBudgetConfig struct {
	EndTimePadding, ClockSkew                                  time.Duration
	MaxInflight, MaxScanRows, MaxCandidateTraces, MaxSpanPairs int
	TraceBatchSize, PageLimit, MaxPagesPerTarget               int
}

var defaultTraceBudgetConfig = func() traceBudgetConfig {
	return traceBudgetConfig{
		EndTimePadding: time.Minute, ClockSkew: time.Second,
		MaxInflight: 8, MaxScanRows: 10000, MaxCandidateTraces: 1000, MaxSpanPairs: 2000,
		TraceBatchSize: 100, PageLimit: 150, MaxPagesPerTarget: 20,
	}
}

type traceQueryBudget struct {
	traceBudgetConfig
	slots                   chan struct{}
	mu                      sync.Mutex
	rows, candidates, pairs int            // remaining request-wide allowances
	pages                   map[string]int // physical read attempts per target, across both rounds and all items
}

func newTraceQueryBudget(c traceBudgetConfig) *traceQueryBudget {
	return &traceQueryBudget{
		traceBudgetConfig: c,
		slots:             make(chan struct{}, max(c.MaxInflight, 0)),
		rows:              c.MaxScanRows, candidates: c.MaxCandidateTraces, pairs: c.MaxSpanPairs,
		pages: make(map[string]int),
	}
}

var errTraceBudget = errors.New("budget_exhausted")

func (b *traceQueryBudget) AcquireSlot(ctx context.Context) (func(), error) {
	if cap(b.slots) == 0 {
		return nil, errTraceBudget
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case b.slots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-b.slots
			return nil, err
		}
		return func() { <-b.slots }, nil
	}
}

func (b *traceQueryBudget) take(counter *int, n int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if *counter < n {
		return false
	}
	*counter -= n
	return true
}

func (b *traceQueryBudget) ReserveRows(n int) bool { return b.take(&b.rows, n) }

func (b *traceQueryBudget) pageSize() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return min(b.PageLimit, b.rows)
}

// TraceAppAuthorizer checks VIEW_APM_APPLICATION for one exact tenant/business/application.
type TraceAppAuthorizer interface {
	CanViewAPMApplication(context.Context, influxdb.TraceAppKey) (bool, error)
}

// TopologyTraceAppAuthorizer can be set to an IAM implementation at service startup.
var TopologyTraceAppAuthorizer TraceAppAuthorizer = jwtTraceAppAuthorizer{}

type jwtTraceAppAuthorizer struct{}

func (jwtTraceAppAuthorizer) CanViewAPMApplication(ctx context.Context, app influxdb.TraceAppKey) (bool, error) {
	var claims map[string]any
	switch payload := ctx.Value(metadata.JwtPayLoadKey).(type) {
	case middleware.JwtPayLoad:
		claims = payload
	case jwt.MapClaims:
		claims = payload
	case map[string]any:
		claims = payload
	}
	match := func(entry any) bool {
		switch v := entry.(type) {
		case string:
			parts := strings.SplitN(v, ":", 3)
			return len(parts) == 3 && parts[0] == app.BkTenantID && parts[1] == strconv.Itoa(app.BkBizID) && parts[2] == app.AppName
		case map[string]any:
			tenant, _ := v["bk_tenant_id"].(string)
			name, _ := v["app_name"].(string)
			return tenant == app.BkTenantID && name == app.AppName && traceScalar(v["bk_biz_id"]) == strconv.Itoa(app.BkBizID)
		}
		return false
	}
	switch entries := claims["authorized_apm_apps"].(type) {
	case []string:
		for _, entry := range entries {
			if match(entry) {
				return true, nil
			}
		}
	case []any:
		return slices.ContainsFunc(entries, match), nil
	}
	return false, nil
}

// JSON raw rows and JWT claims can carry an integer as either a number or a string.
func traceScalar(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case json.Number:
		return v.String()
	case float64:
		if math.Abs(v) < 1<<53 && math.Trunc(v) == v {
			return strconv.FormatFloat(v, 'f', 0, 64)
		}
	}
	return ""
}

type traceEndpoint struct {
	app     influxdb.TraceAppKey
	service string
}

func resolveTraceEndpoint(node cmdb.SharedTopologyNode, tenant, space string) (traceEndpoint, bool) {
	dims := node.Dimensions
	if explicit, ok := dims["bk_tenant_id"]; ok {
		tenant = explicit
	}
	rawBiz, ok := dims["bk_biz_id"]
	if !ok {
		rawBiz, ok = strings.CutPrefix(space, "bkcc__")
		if !ok {
			return traceEndpoint{}, false
		}
	}
	biz, err := strconv.ParseUint(rawBiz, 10, strconv.IntSize-1)
	app, service := dims["apm_application_name"], dims["apm_service_name"]
	if err != nil || biz == 0 || strings.TrimSpace(tenant) == "" || strings.TrimSpace(app) == "" || strings.TrimSpace(service) == "" {
		return traceEndpoint{}, false
	}
	return traceEndpoint{app: influxdb.TraceAppKey{BkTenantID: tenant, BkBizID: int(biz), AppName: app}, service: service}, true
}

type traceRouter interface {
	LookupTraceApp(context.Context, influxdb.TraceAppKey) (*influxdb.TraceAppRoute, influxdb.TraceRouteStatus)
	GetResultTableByTenant(context.Context, string, string, bool) *router.ResultTableDetail
}

type tracePageReader func(*rawexec.Executor, context.Context, *structured.QueryTs) (*rawexec.PageResult, error)

type traceEnricher struct {
	router     func() (traceRouter, error)
	authorizer func() TraceAppAuthorizer
	read       tracePageReader
	resolve    rawexec.InstanceResolver
	now        func() time.Time
}

var defaultTraceEnricher = traceEnricher{
	router: func() (traceRouter, error) {
		r, err := influxdb.GetSpaceTsDbRouter()
		if r == nil {
			return nil, err
		}
		return r, err
	},
	authorizer: func() TraceAppAuthorizer { return TopologyTraceAppAuthorizer },
	read:       (*rawexec.Executor).ExecutePage,
	now:        time.Now,
}

func unavailableTrace(reason string) *cmdb.EdgeDynamicTrace {
	return &cmdb.EdgeDynamicTrace{Status: "unavailable", UnavailableReason: reason, EvidenceType: "direct_span_pair", Matches: []cmdb.TraceMatch{}}
}

func enrichSnapshotDynamicTrace(ctx context.Context, q cmdb.SharedTopologyQuery, s *cmdb.SharedTopologySnapshot, b *traceQueryBudget, e traceEnricher) {
	if ctx.Err() != nil {
		return
	}
	nodes := make(map[uint64]cmdb.SharedTopologyNode, len(s.Nodes))
	for _, n := range s.Nodes {
		nodes[n.ID] = n
	}
	tenant := "system"
	if user := metadata.GetUser(ctx); user != nil && user.TenantID != "" {
		tenant = user.TenantID
	}
	// Frames may share static model data. Keep dynamic annotations frame-owned.
	s.EdgeDynamic = maps.Clone(s.EdgeDynamic)
	for i, edge := range s.Edges {
		if ctx.Err() != nil {
			return
		}
		if edge.RelationType != "apm_service_to_apm_service" {
			continue
		}
		source, hasSource := nodes[edge.Source]
		target, hasTarget := nodes[edge.Target]
		if (hasSource && source.ResourceType != "apm_service") || (hasTarget && target.ResourceType != "apm_service") {
			continue
		}
		if edge.Direction == "inbound" {
			source, target = target, source
		}
		caller, aOK := resolveTraceEndpoint(source, tenant, q.SpaceUID)
		callee, bOK := resolveTraceEndpoint(target, tenant, q.SpaceUID)
		var result *cmdb.EdgeDynamicTrace
		if !aOK || !bOK {
			result = unavailableTrace("endpoint_identity_unresolved")
		} else {
			result = e.queryEdge(ctx, q, s.Timestamp, caller, callee, b)
		}
		if s.EdgeDynamic == nil {
			s.EdgeDynamic = make(map[int]*cmdb.EdgeDynamic)
		}
		s.EdgeDynamic[i] = &cmdb.EdgeDynamic{Trace: result}
	}
}

type traceGaps map[string]struct{}

func (g traceGaps) add(reason string) { g[reason] = struct{}{} }

type traceTableKey struct{ tenant, id string }
type traceTable struct {
	db     *query.TsDBV2
	shared bool
	scale  int64 // timestamp units per second
}

func traceTimeScale(unit string) int64 {
	switch unit {
	case "s", "second", "seconds":
		return 1
	case "ms", "millisecond", "milliseconds":
		return 1000
	case "", "us", "µs", "microsecond", "microseconds":
		return 1000000
	case "ns", "nanosecond", "nanoseconds":
		return 1000000000
	}
	return 0
}

// Each history entry ends at its switch. Read both owners around a migration.
func traceTables(ctx context.Context, r traceRouter, app influxdb.TraceAppKey, window [2]int64, now int64, gaps traceGaps) ([]traceTable, string) {
	if ctx.Err() != nil {
		return nil, "query_cancelled"
	}
	route, status := r.LookupTraceApp(ctx, app)
	if status == influxdb.TraceRouteConflict {
		return nil, "trace_route_conflict"
	}
	if status != influxdb.TraceRouteOK || route == nil {
		return nil, "trace_route_missing"
	}
	history := slices.Clone(route.Source.HistoryLinkInfo)
	slices.SortStableFunc(history, func(a, b router.TraceHistoryLink) int { return cmp.Compare(a.SwitchedAt, b.SwitchedAt) })
	var keys []traceTableKey
	shared := make(map[traceTableKey]bool)
	include := func(id, tenant string, isShared bool, retention int) {
		if id == "" {
			gaps.add("missing_route")
			return
		}
		if retention > 0 && window[0] < now-int64(retention)*86400 {
			gaps.add("retention_exceeded")
		}
		key := traceTableKey{tenant, id}
		if _, ok := shared[key]; !ok {
			keys = append(keys, key)
		}
		shared[key] = shared[key] || isShared || strings.HasPrefix(id, "apm_global.shared_")
	}
	const overlap = 1800
	var since int64 = math.MinInt64
	for _, h := range history {
		if window[1] >= since && window[0] <= h.SwitchedAt+overlap {
			include(h.TableID, h.RouteTenant, h.IsShared, h.Retention)
		}
		since = h.SwitchedAt - overlap
	}
	if window[1] >= since {
		include(route.TableID, route.RouteTenant, route.IsShared, route.Source.Retention)
	}
	var tables []traceTable
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, "query_cancelled"
		}
		detail := r.GetResultTableByTenant(ctx, key.tenant, key.id, false)
		if detail == nil {
			gaps.add("missing_route")
			continue
		}
		db := structured.BuildTsDBFromResultTableDetail(key.id, detail)
		if db == nil || (db.StorageType == "" && len(db.StorageClusterRecords) == 0) {
			gaps.add("missing_route")
			continue
		}
		scale := traceTimeScale(db.TimeField.Unit)
		if scale == 0 {
			gaps.add("invalid_time_unit")
			continue
		}
		if window[0] < math.MinInt64/scale || window[1] > math.MaxInt64/scale {
			gaps.add("invalid_time_range")
			continue
		}
		if db.TimeField.Name == "" {
			db.TimeField.Name = "end_time"
		}
		if db.TimeField.Unit == "" {
			db.TimeField.Unit = "us"
		}
		tables = append(tables, traceTable{db, shared[key] || detail.IsShared, scale})
	}
	if len(tables) == 0 {
		return nil, "no_readable_storage"
	}
	return tables, ""
}

func newTraceRawQuery(space string, table traceTable, endpoint traceEndpoint, business cmdb.TraceBusinessWindow, window [2]int64, ids []string) *structured.QueryTs {
	const ref = "a"
	q := &structured.Query{TableID: structured.TableID(table.db.TableID), ReferenceName: ref}
	add := func(field, op string, values ...string) {
		q.Conditions.Append(structured.ConditionField{DimensionName: field, Operator: op, Value: values}, structured.ConditionAnd)
	}
	add("resource.service.name", structured.ConditionEqual, endpoint.service)
	if ids == nil {
		add("kind", structured.ConditionEqual, "3", "4")
		add("start_time", structured.ConditionGt, strconv.FormatInt(business.StartExclusive*table.scale, 10))
		add("start_time", structured.ConditionLte, strconv.FormatInt(business.EndInclusive*table.scale, 10))
	} else {
		add("kind", structured.ConditionEqual, "2", "5")
		add("trace_id", structured.ConditionEqual, ids...)
	}
	if table.shared {
		add("bk_biz_id", structured.ConditionEqual, strconv.Itoa(endpoint.app.BkBizID))
		add("app_name", structured.ConditionEqual, endpoint.app.AppName)
	}
	return &structured.QueryTs{
		SpaceUid: space, QueryList: []*structured.Query{q}, TsDBMap: map[string]structured.TsDBs{ref: {table.db}},
		Start: strconv.FormatInt(window[0], 10), End: strconv.FormatInt(window[1], 10),
		OrderBy: structured.OrderBy{"-end_time", "-trace_id", "-span_id"}, IsSearchAfter: true,
	}
}

// readPage reserves a full page for each physical read before it starts. Empty
// and short successful pages return their unused allowance after all readers join.
func (b *traceQueryBudget) readPage(ctx context.Context, q *structured.QueryTs, e traceEnricher) (*rawexec.PageResult, error) {
	limit := b.pageSize()
	if limit <= 0 {
		return nil, errTraceBudget
	}
	q.Limit, q.QueryList[0].Limit = limit, limit
	executor := rawexec.NewExecutor()
	executor.AcquireSlot = func(ctx context.Context) (func(), error) {
		release, err := b.AcquireSlot(ctx)
		if err != nil {
			return nil, err
		}
		if !b.ReserveRows(limit) {
			release()
			return nil, errTraceBudget
		}
		return release, nil
	}
	// AcquireSlot has no target ID. The resolver is the first point that has it,
	// after planning and immediately before the physical read.
	resolve := executor.ResolveInstance
	if e.resolve != nil {
		resolve = e.resolve
	}
	denied := make(map[string]bool)
	executor.ResolveInstance = func(ctx context.Context, physical *metadata.Query) tsdb.Instance {
		id := physical.TableUUID()
		b.mu.Lock()
		if ctx.Err() != nil || b.pages[id] >= b.MaxPagesPerTarget {
			denied[id] = true
			b.rows += limit
			b.mu.Unlock()
			return nil
		}
		b.pages[id]++
		b.mu.Unlock()
		return resolve(ctx, physical)
	}
	result, err := e.read(executor, ctx, q)
	if err != nil || result == nil {
		return result, err
	}
	failed := make(map[string]bool, len(result.FailedTargets))
	for i, f := range result.FailedTargets {
		if denied[f.TargetID] {
			result.FailedTargets[i].Reason = "budget_exhausted"
		}
		failed[f.TargetID] = true
	}
	unused := 0
	for _, id := range result.ExecutedTargets {
		if !failed[id] {
			unused += limit - len(result.RowsByTarget[id])
		}
	}
	b.mu.Lock()
	b.rows += unused
	b.mu.Unlock()
	return result, nil
}

// A page may contain independent successes, failures and exhausted targets.
// Only targets with a new search_after cursor may participate in the next page.
func nextTracePage(page *rawexec.PageResult, previous metadata.ResultTableOptions, gaps traceGaps) metadata.ResultTableOptions {
	stop := make(map[string]bool)
	for _, issue := range page.SkippedTargets {
		gaps.add("missing_index_prefix")
		stop[issue.TargetID] = true
	}
	for _, issue := range page.FailedTargets {
		if issue.Reason == "budget_exhausted" {
			gaps.add("budget_exhausted")
		} else {
			gaps.add("target_query_failed")
		}
		stop[issue.TargetID] = true
	}
	if len(page.PartialShardTargets) > 0 {
		gaps.add("partial_es_shards")
	}
	for _, id := range page.OffsetFallbackIDs {
		gaps.add("pagination_unstable")
		stop[id] = true
	}
	for _, id := range page.ExhaustedTargets {
		if len(page.RowsByTarget[id]) == 0 {
			stop[id] = true
		}
	}
	next := make(metadata.ResultTableOptions)
	planned := make(map[string]bool, len(page.PlannedTargets))
	for _, target := range page.PlannedTargets {
		id := target.TargetID
		planned[id] = true
		if stop[id] || (previous != nil && previous[id] == nil) {
			continue
		}
		if len(page.RowsByTarget[id]) == 0 {
			gaps.add("target_query_failed")
			continue
		}
		opt := page.TargetOptions.GetOption(id)
		if opt == nil || len(opt.SearchAfter) == 0 || (previous[id] != nil && reflect.DeepEqual(opt.SearchAfter, previous[id].SearchAfter)) {
			gaps.add("pagination_unstable")
			continue
		}
		next.SetOption(id, opt.Clone())
	}
	if len(planned) == 0 {
		gaps.add("missing_route")
	}
	for id := range previous {
		if !planned[id] {
			gaps.add("target_query_failed")
		}
	}
	return next
}

func (e traceEnricher) scan(ctx context.Context, q *structured.QueryTs, b *traceQueryBudget, gaps traceGaps, visit func(map[string]any) bool) bool {
	for pageNo := 0; pageNo < b.MaxPagesPerTarget; pageNo++ {
		if ctx.Err() != nil {
			gaps.add("query_cancelled")
			return false
		}
		page, err := b.readPage(ctx, q, e)
		if ctx.Err() != nil {
			gaps.add("query_cancelled")
			return false
		}
		if errors.Is(err, errTraceBudget) {
			gaps.add("budget_exhausted")
			return false
		}
		if err != nil || page == nil {
			gaps.add("target_query_failed")
			return true
		}
		next := nextTracePage(page, q.ResultTableOptions, gaps)
		// Stable target order also makes a budget-truncated result reproducible.
		for _, id := range slices.Sorted(maps.Keys(page.RowsByTarget)) {
			for _, row := range page.RowsByTarget[id] {
				if ctx.Err() != nil {
					gaps.add("query_cancelled")
					return false
				}
				if !visit(row) {
					gaps.add("budget_exhausted")
					return false
				}
			}
		}
		if len(next) == 0 {
			return true
		}
		q.ResultTableOptions = next
	}
	gaps.add("budget_exhausted")
	return true // another table has its own pagination sequence
}

func (e traceEnricher) queryEdge(ctx context.Context, q cmdb.SharedTopologyQuery, timestamp int64, caller, callee traceEndpoint, b *traceQueryBudget) *cmdb.EdgeDynamicTrace {
	auth := e.authorizer()
	if auth == nil {
		return unavailableTrace("permission_denied")
	}
	for _, app := range []influxdb.TraceAppKey{caller.app, callee.app} {
		if ctx.Err() != nil {
			return unavailableTrace("query_cancelled")
		}
		allowed, err := auth.CanViewAPMApplication(ctx, app)
		if err != nil || !allowed {
			return unavailableTrace("permission_denied")
		}
	}
	if ctx.Err() != nil {
		return unavailableTrace("query_cancelled")
	}
	r, err := e.router()
	if err != nil || r == nil {
		return unavailableTrace("trace_route_missing")
	}
	lookback := 24 * time.Hour
	if q.LookBackDelta != "" {
		lookback, err = time.ParseDuration(q.LookBackDelta)
		if err != nil || lookback <= 0 {
			return unavailableTrace("invalid_look_back_delta")
		}
	}
	end := timestamp / 1000
	business := cmdb.TraceBusinessWindow{StartExclusive: end - int64(lookback/time.Second), EndInclusive: end}
	padding := int64(b.EndTimePadding / time.Second)
	windows := cmdb.TraceRawWindows{
		Client: [2]int64{business.StartExclusive, end + padding},
		Server: [2]int64{business.StartExclusive - int64(b.ClockSkew/time.Second), end + padding},
	}
	gaps := make(traceGaps)
	now := e.now().Unix()
	clientTables, reason := traceTables(ctx, r, caller.app, windows.Client, now, gaps)
	if reason != "" {
		return unavailableTrace(reason)
	}
	serverTables, reason := traceTables(ctx, r, callee.app, windows.Server, now, gaps)
	if reason != "" {
		return unavailableTrace(reason)
	}

	// Trace IDs are only candidates. Evidence requires an exact parent span ID
	// and compatible client/server or producer/consumer kinds.
	parents := make(map[string]map[string]string)
	addCaller := func(row map[string]any) bool {
		id, _ := row["trace_id"].(string)
		span, _ := row["span_id"].(string)
		kind := traceScalar(row["kind"])
		if id == "" || span == "" || (kind != "3" && kind != "4") {
			return true
		}
		if parents[id] == nil {
			if !b.take(&b.candidates, 1) {
				return false
			}
			parents[id] = make(map[string]string)
		}
		parents[id][span] = kind
		return true
	}
	for _, table := range clientTables {
		if !e.scan(ctx, newTraceRawQuery(q.SpaceUID, table, caller, business, windows.Client, nil), b, gaps, addCaller) {
			break
		}
	}

	type pairKey struct{ trace, parent, child string }
	pairs := make(map[pairKey]string)
	addCallee := func(row map[string]any) bool {
		id, _ := row["trace_id"].(string)
		parent, _ := row["parent_span_id"].(string)
		span, _ := row["span_id"].(string)
		if id == "" || parent == "" || span == "" {
			return true
		}
		callerKind, calleeKind := parents[id][parent], traceScalar(row["kind"])
		var mode string
		switch {
		case callerKind == "3" && calleeKind == "2":
			mode = "sync"
		case callerKind == "4" && calleeKind == "5":
			mode = "async"
		default:
			return true
		}
		key := pairKey{id, parent, span}
		if _, seen := pairs[key]; !seen {
			if !b.take(&b.pairs, 1) {
				return false
			}
			pairs[key] = mode
		}
		return true
	}
	if len(parents) > 0 {
		if b.TraceBatchSize <= 0 {
			gaps.add("budget_exhausted")
		} else {
		batches:
			for ids := range slices.Chunk(slices.Sorted(maps.Keys(parents)), b.TraceBatchSize) {
				for _, table := range serverTables {
					if !e.scan(ctx, newTraceRawQuery(q.SpaceUID, table, callee, business, windows.Server, ids), b, gaps, addCallee) {
						break batches
					}
				}
			}
		}
	}
	result := &cmdb.EdgeDynamicTrace{
		Status: "complete", EvidenceType: "direct_span_pair", BusinessWindowS: &business, RawWindowsS: &windows,
		CoverageEndPaddingS: padding, Matches: []cmdb.TraceMatch{},
	}
	for _, key := range slices.SortedFunc(maps.Keys(pairs), func(a, b pairKey) int {
		return cmp.Or(cmp.Compare(a.trace, b.trace), cmp.Compare(a.parent, b.parent), cmp.Compare(a.child, b.child))
	}) {
		last := len(result.Matches) - 1
		if last < 0 || result.Matches[last].TraceID != key.trace {
			result.Matches = append(result.Matches, cmdb.TraceMatch{TraceID: key.trace})
			last++
		}
		match := &result.Matches[last]
		match.SpanPairs = append(match.SpanPairs, cmdb.TraceSpanPair{CallerSpanID: key.parent, CalleeSpanID: key.child, CallMode: pairs[key]})
	}
	if len(gaps) > 0 {
		result.Status = "partial"
		result.PartialReasons = slices.Sorted(maps.Keys(gaps))
	}
	return result
}
