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
	stdjson "encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jarcoal/httpmock"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb/decoder"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel/systemlabeltest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
)

// The data every store answers with, per reference of the matrix. Each series carries a bk_salt: in the stores other
// than VM it is the user's own dimension, which the switch must not touch.
var matrixRows = map[string][]map[string]string{
	"a": {{"ns": "n1", "pod": "p1", "container": "a", "bk_salt": "A"}, {"ns": "n1", "pod": "p2", "container": "a", "bk_salt": "B"}},
	"b": {{"ns": "n1", "pod": "p1", "node": "x", "bk_salt": "A"}, {"ns": "n1", "pod": "p2", "node": "y", "bk_salt": "B"}},
	"c": {{"ns": "n1", "pod": "p1", "node": "x", "bk_salt": "C"}, {"ns": "n1", "pod": "p2", "node": "y", "bk_salt": "D"}},
	"h": {{"target": "t1", "le": "0.5", "bk_salt": "A"}, {"target": "t1", "le": "+Inf", "bk_salt": "A"}},
	"g": {{"target": "t1", "le": "0.5", "bk_salt": "G"}, {"target": "t1", "le": "+Inf", "bk_salt": "G"}},
}

var matrixDims = []string{"bk_salt", "container", "le", "node", "ns", "pod", "target"}

var (
	matrixStart = time.Unix(1741060800, 0)
	matrixEnd   = matrixStart.Add(30 * time.Minute)
	// Points from 20 minutes before the window: offset, @ start() and subqueries read back that far.
	matrixFirst = matrixStart.Add(-20 * time.Minute)
)

func matrixPoints() []time.Time {
	var out []time.Time
	for ts := matrixFirst; !ts.After(matrixEnd); ts = ts.Add(time.Minute) {
		out = append(out, ts)
	}
	return out
}

// recorder keeps the requests a store received, to compare on against off.
type recorder struct {
	lock sync.Mutex
	reqs []string
}

func (r *recorder) add(s string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.reqs = append(r.reqs, s)
}

func (r *recorder) take() []string {
	r.lock.Lock()
	defer r.lock.Unlock()
	out := r.reqs
	r.reqs = nil
	sort.Strings(out)
	return out
}

// refOf finds which reference a store request is for by the field name it carries; a request naming none (a series or
// label listing) gets the rows of reference a.
func refOf(req string, fields map[string]string) string {
	best, bestLen := "a", 0
	for ref, field := range fields {
		if strings.Contains(req, field) && len(field) > bestLen {
			best, bestLen = ref, len(field)
		}
	}
	return best
}

type matrixStore struct {
	name   string
	ds     string
	table  string
	fields map[string]string
	// group: the reference queries aggregate by the data's dimensions (a store that returns labels only for them).
	group   bool
	vm      bool
	install func(t *testing.T, rec *recorder, fields map[string]string)
}

var sqlFields = map[string]string{"a": "salt_mx_a", "b": "salt_mx_b", "c": "salt_mx_c", "h": "salt_mx_h", "g": "salt_mx_g"}

func installInfluxDB(t *testing.T, rec *recorder, fields map[string]string) {
	mock.InfluxDB.SetFallback(func(q string) (any, bool) {
		rec.add(q)
		ref := refOf(q, fields)
		rows := make([]*decoder.Row, 0)
		for i, tags := range matrixRows[ref] {
			values := make([][]any, 0)
			for j, ts := range matrixPoints() {
				values = append(values, []any{ts.UnixNano(), float64((i + 1) * (j + 1))})
			}
			rows = append(rows, &decoder.Row{Name: fields[ref], Tags: tags, Columns: []string{influxdb.TimeColumnName, influxdb.ResultColumnName}, Values: values})
		}
		return &decoder.Response{Results: []decoder.Result{{Series: rows}}}, true
	})
	t.Cleanup(func() { mock.InfluxDB.SetFallback(nil) })
}

func sqlAnswer(list any, order []string) string {
	b, _ := stdjson.Marshal(map[string]any{"result": true, "message": "成功", "code": "00", "errors": nil,
		"data": map[string]any{"list": list, "select_fields_order": order, "totalRecords": 1}})
	return string(b)
}

func installBkSQL(t *testing.T, rec *recorder, fields map[string]string) {
	schema := []map[string]any{
		{"Field": "thedate", "Type": "int", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "dtEventTime", "Type": "varchar(32)", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "dtEventTimeStamp", "Type": "bigint", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "localTime", "Type": "varchar(32)", "Null": "YES", "Key": "", "Default": nil, "Extra": ""},
	}
	for _, d := range matrixDims {
		schema = append(schema, map[string]any{"Field": d, "Type": "text", "Null": "YES", "Key": "", "Default": nil, "Extra": ""})
	}
	for _, f := range sqlFields {
		schema = append(schema, map[string]any{"Field": f, "Type": "double", "Null": "YES", "Key": "", "Default": nil, "Extra": ""})
	}
	schemaAnswer := sqlAnswer(schema, []string{"Field", "Type", "Null", "Key", "Default", "Extra"})
	// The shared mock has its own schema for the Doris table; this test's fields replace it for the test.
	dorisKey := "SHOW CREATE TABLE `2_bklog_bkunify_query_doris`.doris"
	old, hadOld := mock.BkSQL.Get(dorisKey)
	mock.BkSQL.Set(map[string]any{dorisKey: schemaAnswer})
	mock.BkSQL.SetFallback(func(sql string) (any, bool) {
		if strings.HasPrefix(sql, "SHOW CREATE TABLE") {
			return schemaAnswer, true
		}
		rec.add(sql)
		ref := refOf(sql, fields)
		list := make([]map[string]any, 0)
		for i, tags := range matrixRows[ref] {
			for j, ts := range matrixPoints() {
				row := map[string]any{"_value_": float64((i + 1) * (j + 1)), "_timestamp_": ts.UnixMilli()}
				for k, v := range tags {
					row[k] = v
				}
				list = append(list, row)
			}
		}
		return sqlAnswer(list, append(append([]string{}, matrixDims...), "_value_", "_timestamp_")), true
	})
	t.Cleanup(func() {
		mock.BkSQL.SetFallback(nil)
		if hadOld {
			mock.BkSQL.Set(map[string]any{dorisKey: old})
		}
	})
}

// esEcho answers an Elasticsearch search with buckets built from the reference's rows: each terms aggregation splits
// the rows by its field, each date histogram gives one bucket per minute of the data, each metric aggregation a value.
func esEcho(aggs map[string]any, rows []map[string]string) map[string]any {
	out := map[string]any{}
	for name, raw := range aggs {
		spec, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		sub, _ := spec["aggregations"].(map[string]any)
		if sub == nil {
			sub, _ = spec["aggs"].(map[string]any)
		}
		switch {
		case spec["terms"] != nil:
			terms, _ := spec["terms"].(map[string]any)
			field, _ := terms["field"].(string)
			missing, hasMissing := terms["missing"].(string)
			byValue := map[string][]map[string]string{}
			var keys []string
			for _, r := range rows {
				v, ok := r[field]
				if !ok {
					if !hasMissing {
						continue
					}
					v = missing
				}
				if _, seen := byValue[v]; !seen {
					keys = append(keys, v)
				}
				byValue[v] = append(byValue[v], r)
			}
			sort.Strings(keys)
			buckets := make([]any, 0, len(keys))
			for _, k := range keys {
				b := esEcho(sub, byValue[k])
				b["key"], b["doc_count"] = k, len(byValue[k])
				buckets = append(buckets, b)
			}
			out[name] = map[string]any{"buckets": buckets, "doc_count_error_upper_bound": 0, "sum_other_doc_count": 0}
		case spec["date_histogram"] != nil:
			buckets := make([]any, 0)
			for _, ts := range matrixPoints() {
				b := esEcho(sub, rows)
				b["key"], b["key_as_string"], b["doc_count"] = ts.UnixMilli(), strconv.FormatInt(ts.UnixMilli(), 10), len(rows)
				buckets = append(buckets, b)
			}
			out[name] = map[string]any{"buckets": buckets}
		case spec["nested"] != nil || spec["filter"] != nil || spec["reverse_nested"] != nil:
			b := esEcho(sub, rows)
			b["doc_count"] = len(rows)
			out[name] = b
		case spec["composite"] != nil:
			composite, _ := spec["composite"].(map[string]any)
			sources, _ := composite["sources"].([]any)
			var names []string
			fieldOf := map[string]string{}
			for _, src := range sources {
				for n, def := range src.(map[string]any) {
					names = append(names, n)
					if terms, ok := def.(map[string]any)["terms"].(map[string]any); ok {
						fieldOf[n], _ = terms["field"].(string)
					}
				}
			}
			seen := map[string]bool{}
			buckets := make([]any, 0)
			for _, r := range rows {
				key := map[string]any{}
				for _, n := range names {
					if v, ok := r[fieldOf[n]]; ok {
						key[n] = v
					} else {
						key[n] = nil
					}
				}
				b, _ := stdjson.Marshal(key)
				if seen[string(b)] {
					continue
				}
				seen[string(b)] = true
				buckets = append(buckets, map[string]any{"key": key, "doc_count": 1})
			}
			out[name] = map[string]any{"buckets": buckets}
		case spec["percentiles"] != nil:
			out[name] = map[string]any{"values": map[string]any{"50.0": float64(len(rows))}}
		default:
			out[name] = map[string]any{"value": float64(len(rows))}
		}
	}
	return out
}

func installElasticsearch(t *testing.T, rec *recorder, fields map[string]string) {
	props := map[string]any{"dtEventTimeStamp": map[string]any{"type": "date", "format": "epoch_millis"}}
	for _, d := range matrixDims {
		props[d] = map[string]any{"type": "keyword"}
	}
	for _, f := range fields {
		props[f] = map[string]any{"type": "double"}
	}
	mapping, _ := stdjson.Marshal(map[string]any{"es_index": map[string]any{"mappings": map[string]any{"properties": props}}})
	// The shared mock answers the index with its own mapping; keep it and put it back after the test.
	resp, err := http.Get(mock.EsUrl + "/es_index")
	require.NoError(t, err)
	original, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, path := range []string{"/es_index", "/es_index/_mapping/"} {
		httpmock.RegisterResponder(http.MethodGet, mock.EsUrl+path, httpmock.NewStringResponder(http.StatusOK, string(mapping)))
	}
	mock.Es.SetFallback(func(body string) (any, bool) {
		rec.add(body)
		var req map[string]any
		_ = stdjson.Unmarshal([]byte(body), &req)
		aggs, _ := req["aggregations"].(map[string]any)
		if aggs == nil {
			aggs, _ = req["aggs"].(map[string]any)
		}
		rows := matrixRows[refOf(body, fields)]
		answer := map[string]any{"took": 1, "timed_out": false,
			"_shards": map[string]any{"total": 1, "successful": 1, "skipped": 0, "failed": 0},
			"hits":    map[string]any{"total": map[string]any{"value": len(rows), "relation": "eq"}, "hits": []any{}}}
		if aggs != nil {
			answer["aggregations"] = esEcho(aggs, rows)
		}
		b, _ := stdjson.Marshal(answer)
		return string(b), true
	})
	t.Cleanup(func() {
		mock.Es.SetFallback(nil)
		for _, path := range []string{"/es_index", "/es_index/_mapping/"} {
			httpmock.RegisterResponder(http.MethodGet, mock.EsUrl+path, httpmock.NewStringResponder(http.StatusOK, string(original)))
		}
	})
}

// installVM answers every VM call with the same salted and unsalted series and records the statement sent.
func installVM(t *testing.T, rec *recorder, _ map[string]string) {
	series := func(instant bool) victoriaMetrics.Data {
		var out []victoriaMetrics.Series
		for i, m := range []victoriaMetrics.Metric{{"pod": "p1", "bk_salt": "5"}, {"pod": "p2"}} {
			s := victoriaMetrics.Series{Metric: m}
			if instant {
				s.Value = victoriaMetrics.Value{float64(matrixEnd.Unix()), strconv.Itoa(i + 1)}
			} else {
				s.Values = []victoriaMetrics.Value{{float64(matrixStart.Unix()), strconv.Itoa(i + 1)}}
			}
			out = append(out, s)
		}
		if instant {
			return victoriaMetrics.Data{ResultType: victoriaMetrics.VectorType, Result: out}
		}
		return victoriaMetrics.Data{ResultType: victoriaMetrics.MatrixType, Result: out}
	}
	mock.Vm.SetFallback(func(key string) (any, bool) {
		rec.add(key)
		var data any
		switch {
		case strings.HasPrefix(key, "query:"):
			data = series(true)
		case strings.HasPrefix(key, "query_range:"):
			data = series(false)
		case strings.HasPrefix(key, "series:"):
			data = []map[string]string{{"__name__": "m_value", "pod": "p1", "bk_salt": "5"}, {"__name__": "m_value", "pod": "p1", "bk_salt": "6"}, {"__name__": "m_value", "pod": "p2"}}
		case strings.HasPrefix(key, "labels:"):
			data = []string{"__name__", "bk_salt", "pod"}
		case strings.HasPrefix(key, "label_values:"):
			data = []string{"5", "6"}
		default:
			return nil, false
		}
		return mock.VmResponse{Result: true, Code: "00", Data: mock.Data{List: []mock.VmList{{Data: data}}}}, true
	})
	t.Cleanup(func() { mock.Vm.SetFallback(nil) })
}

var matrixStores = []matrixStore{
	{name: "influxdb", table: influxdb.ResultTableInfluxDB, install: installInfluxDB, fields: map[string]string{
		"a": "kube_pod_info", "b": "kube_node_info", "c": "kube_node_status_condition", "h": "kubelet_cluster_request_total",
		"g": "merltrics_rest_request_status_200_count"}},
	// A computing platform table queried by its own name (the TSpider dialect).
	{name: "bksql", ds: structured.BkData, table: "2_saltmatrix", install: installBkSQL, fields: sqlFields},
	{name: "doris", ds: structured.BkLog, table: influxdb.ResultTableDoris, install: installBkSQL, fields: sqlFields},
	{name: "elasticsearch", ds: structured.BkLog, table: influxdb.ResultTableEs, install: installElasticsearch, fields: sqlFields, group: true},
	{name: "victoria_metrics", table: influxdb.ResultTableVM, install: installVM, vm: true, fields: map[string]string{
		"a": "container_cpu_usage_seconds_total", "b": "kube_pod_info", "c": "kubelet_info", "h": "node_with_pod_relation",
		"g": "container_info_relation"}},
}

// matrixQuery writes the construct's expression over the store's references, with only the references it uses.
func matrixQuery(t *testing.T, s matrixStore, expr string, instant bool) *structured.QueryTs {
	t.Helper()
	parsed, err := parser.ParseExpr(expr)
	require.NoError(t, err)
	used := map[string]bool{}
	parser.Inspect(parsed, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			used[vs.Name] = true
		}
		return nil
	})
	q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, MetricMerge: expr, Instant: instant, Step: "60s",
		Start: strconv.FormatInt(matrixStart.Unix(), 10), End: strconv.FormatInt(matrixEnd.Unix(), 10)}
	for _, ref := range []string{"a", "b", "c", "h", "g"} {
		if !used[ref] {
			continue
		}
		query := &structured.Query{DataSource: s.ds, TableID: structured.TableID(s.table), FieldName: s.fields[ref], ReferenceName: ref}
		if s.group {
			query.TimeAggregation = structured.TimeAggregation{Function: structured.CountOT, Window: "60s"}
			query.AggregateMethodList = structured.AggregateMethodList{{Method: structured.SUM, Dimensions: matrixDims}}
		}
		q.QueryList = append(q.QueryList, query)
	}
	return q
}

// runMatrix sends the query to a handler and returns the body without the per-request trace id. The series come in
// no fixed order from the engine (two runs of the same request, switch off, differ in order), so they are sorted by
// content and their positional names dropped.
func runMatrix(t *testing.T, handler func(*gin.Context), q *structured.QueryTs) string {
	t.Helper()
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
	body, err := stdjson.Marshal(q)
	require.NoError(t, err)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
	w := &Writer{}
	handler(&gin.Context{Request: req, Writer: w})
	var resp map[string]any
	if err := stdjson.Unmarshal([]byte(w.body()), &resp); err != nil {
		return w.body()
	}
	delete(resp, "trace_id")
	if series, ok := resp["series"].([]any); ok {
		keyed := make([]string, 0, len(series))
		for _, s := range series {
			if m, ok := s.(map[string]any); ok {
				delete(m, "name")
			}
			b, _ := stdjson.Marshal(s)
			keyed = append(keyed, string(b))
		}
		sort.Strings(keyed)
		sorted := make([]any, 0, len(keyed))
		for _, k := range keyed {
			var v any
			_ = stdjson.Unmarshal([]byte(k), &v)
			sorted = append(sorted, v)
		}
		resp["series"] = sorted
	}
	out, _ := stdjson.Marshal(resp)
	return string(out)
}

type matrixCell struct {
	Construct string `json:"construct"`
	Kind      string `json:"kind"`
	Expr      string `json:"expr"`
	Interface string `json:"interface"`
	Storage   string `json:"storage"`
	Class     string `json:"class"`
	Detail    string `json:"detail"`
	Test      string `json:"test"`
}

func writeHandlerCells(t *testing.T, file string, cells []matrixCell) {
	dir := os.Getenv("SYSTEM_LABEL_MATRIX_OUT")
	if dir == "" {
		return
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].Test < cells[j].Test })
	b, err := stdjson.MarshalIndent(cells, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), b, 0o644))
}

func describeBody(body string) string {
	var resp struct {
		Series []struct {
			GroupKeys []string `json:"group_keys"`
		} `json:"series"`
		Status *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"status"`
		Error string `json:"error"`
	}
	_ = stdjson.Unmarshal([]byte(body), &resp)
	salted := 0
	for _, s := range resp.Series {
		for _, k := range s.GroupKeys {
			if k == systemlabel.Salt {
				salted++
			}
		}
	}
	if len(resp.Series) == 0 {
		msg := resp.Error
		if resp.Status != nil && resp.Status.Message != "" {
			msg = resp.Status.Message
		}
		if len(msg) > 120 {
			msg = msg[:120]
		}
		if msg != "" {
			return "无结果：" + msg
		}
		return "无结果"
	}
	return fmt.Sprintf("%d 条序列，其中 %d 条带 bk_salt", len(resp.Series), salted)
}

// The matrix through the HTTP handlers: every construct, the interfaces taking an expression (instant, range,
// reference), every store. Off and on run the same request on the same data. Stores other than VM must answer byte
// for byte the same, and receive the same requests: the switch has no code on their path. VM is checked here for the
// path only (the statement sent is the rewrite of the one sent off); its results are checked on a real VM
// (query/systemlabel vm_matrix_test.go).
func TestSystemLabelMatrixHandlers(t *testing.T) {
	mock.Init()
	promql.MockEngine()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	var cells []matrixCell
	interfaces := []struct {
		name    string
		handler func(*gin.Context)
		instant bool
	}{{"query", HandlerQueryTs, true}, {"query_range", HandlerQueryTs, false}, {"reference", HandlerQueryReference, false}}

	for _, store := range matrixStores {
		t.Run(store.name, func(t *testing.T) {
			rec := &recorder{}
			store.install(t, rec, store.fields)

			// The store answers with data carrying bk_salt: the plain reference returns it, switch off.
			if !store.vm {
				switchSystemLabel(t, false)
				body := runMatrix(t, HandlerQueryTs, matrixQuery(t, store, "a", false))
				require.Contains(t, body, `"bk_salt"`, "the store's data carries the label: %s\nrequests: %q", body, rec.take())
			}

			for _, c := range systemlabeltest.Constructs() {
				expr, err := c.Expand(map[string]string{systemlabeltest.A: "a", systemlabeltest.B: "b", systemlabeltest.C: "c",
					systemlabeltest.H: "h", systemlabeltest.G: "g"})
				require.NoError(t, err)
				for _, iface := range interfaces {
					t.Run(c.Name+"/"+iface.name, func(t *testing.T) {
						switchSystemLabel(t, false)
						off := runMatrix(t, iface.handler, matrixQuery(t, store, expr, iface.instant))
						offReqs := rec.take()
						switchSystemLabel(t, true)
						on := runMatrix(t, iface.handler, matrixQuery(t, store, expr, iface.instant))
						onReqs := rec.take()

						cell := matrixCell{Construct: c.Name, Kind: string(c.Kind), Expr: expr, Interface: iface.name,
							Storage: store.name, Test: t.Name()}
						if !store.vm || iface.name == "reference" {
							require.Equal(t, offReqs, onReqs, "the store receives the same requests")
							require.Equal(t, off, on, "the same answer, byte for byte")
							cell.Class, cell.Detail = "unchanged", "开、关逐字节相同（"+describeBody(on)+"）"
							if store.vm {
								cell.Detail = "reference 走 UQ 引擎，VM 在引擎路径上不返回数据；开、关逐字节相同（" + describeBody(on) + "）"
							}
							cells = append(cells, cell)
							return
						}
						// VM: the statement sent on is the rewrite of the one sent off.
						require.Equal(t, len(offReqs), len(onReqs))
						rewrites := 0
						for i := range offReqs {
							prefix := offReqs[i][:strings.Index(offReqs[i], ":")+1]
							offStmt, onStmt := statementOf(offReqs[i]), statementOf(onReqs[i])
							offExpr, err := parser.ParseExpr(offStmt)
							require.NoError(t, err, offStmt)
							want, _ := systemlabel.Rewrite(offExpr, nil)
							require.Equal(t, prefix+want.String(), prefix+onStmt, "sent on: the rewrite of %s", offStmt)
							if onStmt != offStmt {
								rewrites++
							}
						}
						if len(offReqs) == 0 {
							require.Equal(t, off, on)
							cell.Class, cell.Detail = "unchanged", "开、关逐字节相同（"+describeBody(on)+"）"
						} else if c.Kind == systemlabeltest.Explicit {
							require.Equal(t, offReqs, onReqs, "an explicit use is sent as written")
							require.Contains(t, on, `"bk_salt"`, "an explicit use keeps the label")
							cell.Class, cell.Detail = "changed", "显式用 bk_salt：语句不改写，结果保留 bk_salt"
						} else {
							require.NotContains(t, on, `"bk_salt"`, "on: the label is stripped")
							cell.Class = "changed"
							cell.Detail = fmt.Sprintf("发往 VM 的语句为改写结果（%d 条语句改写），结果去掉 bk_salt；结果正确性见真 VM 矩阵", rewrites)
						}
						cells = append(cells, cell)
					})
				}
			}
		})
	}
	writeHandlerCells(t, "handlers.json", cells)
}

// statementOf takes the statement out of a recorded VM mock key: query_range:<start><end><step><statement> or
// query:<time><statement>, the numbers written without separators. The times have ten digits; the step is 60.
func statementOf(key string) string {
	if strings.HasPrefix(key, "query_range:") {
		return strings.TrimPrefix(key[len("query_range:")+20:], "60")
	}
	return key[len("query:")+10:]
}

// The interfaces that take no expression, per store: series (with and without naming keys), tag keys (label names)
// and tag values (label values). Stores other than VM answer the same off and on. VM hides the label from names and
// from a series listing that does not name it, and lists it where asked for.
func TestSystemLabelMatrixInfoAPIs(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	apis := []struct {
		name    string
		handler func(*gin.Context)
		keys    []string
	}{
		{"series", HandlerSeries, nil},
		{"series-named", HandlerSeries, []string{"pod", "bk_salt"}},
		{"labels", HandlerTagKeys, nil},
		{"label_values/bk_salt", HandlerTagValues, []string{"bk_salt"}},
		{"label_values/pod", HandlerTagValues, []string{"pod"}},
	}
	var cells []matrixCell
	for _, store := range matrixStores {
		t.Run(store.name, func(t *testing.T) {
			rec := &recorder{}
			store.install(t, rec, store.fields)
			for _, api := range apis {
				t.Run(api.name, func(t *testing.T) {
					run := func(on bool) string {
						switchSystemLabel(t, on)
						c := metadata.InitHashID(context.Background())
						metadata.SetUser(c, &metadata.User{SpaceUID: influxdb.SpaceUid})
						body, _ := stdjson.Marshal(&Params{DataSource: store.ds, TableID: structured.TableID(store.table),
							Metric: store.fields["a"], Keys: api.keys, Limit: 100,
							Start: strconv.FormatInt(matrixStart.Unix(), 10), End: strconv.FormatInt(matrixEnd.Unix(), 10)})
						req, _ := http.NewRequestWithContext(c, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
						w := &Writer{}
						api.handler(&gin.Context{Request: req, Writer: w})
						var resp any
						if err := stdjson.Unmarshal([]byte(w.body()), &resp); err != nil {
							return w.body()
						}
						if m, ok := resp.(map[string]any); ok {
							delete(m, "trace_id")
						}
						out, _ := stdjson.Marshal(resp)
						return string(out)
					}
					off, on := run(false), run(true)
					offReqs, onReqs := rec.take(), rec.take()
					_ = onReqs
					cell := matrixCell{Construct: "info/" + api.name, Kind: "info", Interface: api.name, Storage: store.name, Test: t.Name()}
					short := func(s string) string {
						if len(s) > 160 {
							return s[:160] + "…"
						}
						return s
					}
					switch {
					case off == on:
						cell.Class, cell.Detail = "unchanged", "开、关逐字节相同："+short(on)
					case !store.vm:
						require.Equal(t, off, on, "a store other than VM answers the same, requests %q", offReqs)
					default:
						require.Contains(t, off, `bk_salt`)
						require.NotContains(t, on, `bk_salt`, "on: VM hides the label it was not asked for")
						cell.Class, cell.Detail = "changed", "VM 结果去掉 bk_salt：关 "+short(off)+"；开 "+short(on)
					}
					cells = append(cells, cell)
				})
			}
		})
	}
	writeHandlerCells(t, "info.json", cells)
}
