// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build vmoracle

package systemlabel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel/systemlabeltest"
)

// vmInstant runs an instant query; a vector or scalar result comes back as one point per series.
func vmInstant(t *testing.T, base, qs string, at time.Time) (promql.Matrix, string) {
	v := url.Values{}
	v.Set("query", qs)
	v.Set("time", strconv.FormatInt(at.Unix(), 10))
	v.Set("nocache", "1")
	resp, err := http.Get(base + "/api/v1/query?" + v.Encode())
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	if body.Status != "success" {
		return nil, body.Error
	}
	point := func(p [2]any) promql.Point {
		f, err := strconv.ParseFloat(p[1].(string), 64)
		require.NoError(t, err)
		return promql.Point{T: int64(p[0].(float64) * 1000), V: f}
	}
	var out promql.Matrix
	switch body.Data.ResultType {
	case "scalar":
		var p [2]any
		require.NoError(t, json.Unmarshal(body.Data.Result, &p))
		out = append(out, promql.Series{Points: []promql.Point{point(p)}})
	case "vector":
		var rs []struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		require.NoError(t, json.Unmarshal(body.Data.Result, &rs))
		for _, r := range rs {
			out = append(out, promql.Series{Metric: labels.FromMap(r.Metric), Points: []promql.Point{point(r.Value)}})
		}
	case "matrix":
		var rs []struct {
			Metric map[string]string `json:"metric"`
			Values [][2]any          `json:"values"`
		}
		require.NoError(t, json.Unmarshal(body.Data.Result, &rs))
		for _, r := range rs {
			s := promql.Series{Metric: labels.FromMap(r.Metric)}
			for _, p := range r.Values {
				s.Points = append(s.Points, point(p))
			}
			out = append(out, s)
		}
	}
	return out, ""
}

// The matrix on a real VM: every construct, instant and range, on a salted and an unsalted copy of the same data, with
// the same checks as on the embedded engine (classifyCell).
func TestVMConstructMatrix(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-3 * time.Hour)
	vmImport(t, base, "mplain", false, matrixData, t0)
	vmImport(t, base, "msalted", true, matrixData, t0)
	vmWaitFor(t, base, `count({ds="msalted"})`, t0.Add(10*time.Minute))
	start, end := t0.Add(10*time.Minute), t0.Add(25*time.Minute)

	run := map[string]func(t *testing.T, qs string) (promql.Matrix, string){
		"query": func(t *testing.T, qs string) (promql.Matrix, string) { return vmInstant(t, base, qs, end) },
		"query_range": func(t *testing.T, qs string) (promql.Matrix, string) {
			r := vmQueryRange(t, base, qs, start, end)
			return r.Matrix, r.Err
		},
	}
	var cells []matrixCell
	for _, iface := range []string{"query", "query_range"} {
		for _, c := range systemlabeltest.Constructs() {
			t.Run(c.Name+"/"+iface, func(t *testing.T) {
				in := func(ds string) func(qs string) (promql.Matrix, string) {
					return func(qs string) (promql.Matrix, string) {
						m, err := run[iface](t, inDataset(t, qs, ds))
						return dropDataset(m), err
					}
				}
				class, detail := classifyCell(t, c, in("mplain"), in("msalted"))
				expr, _ := c.Expand(matrixNames)
				cells = append(cells, matrixCell{Construct: c.Name, Kind: string(c.Kind), Expr: expr, Interface: iface,
					Storage: "victoria_metrics", Class: class, Detail: detail, Test: t.Name()})
			})
		}
	}
	writeMatrixCells(t, "vm.json", cells)
}

// overlapData: one entity switching from unsalted to salted with the old and the new series overlapping in time
// (o*: old to 20m, new from 15m) and the same switch without overlap (n*: old to 15m, new from 16m).
func overlapData() []oracleSeries {
	var out []oracleSeries
	for _, p := range []struct{ prefix, old, nw string }{
		{"o", "1+1x20", "_x15 16+1x15"},
		{"n", "1+1x15", "_x16 17+1x14"},
	} {
		for _, m := range []string{"a", "b", "y"} {
			out = append(out,
				oracleSeries{p.prefix + m, map[string]string{"pod": "p"}, "", p.old},
				oracleSeries{p.prefix + m, map[string]string{"pod": "p"}, "7", p.nw},
			)
		}
		// The many side of group_left: two containers of the pod, salted throughout.
		out = append(out,
			oracleSeries{p.prefix + "x", map[string]string{"pod": "p", "container": "c1"}, "7", "1x30"},
			oracleSeries{p.prefix + "x", map[string]string{"pod": "p", "container": "c2"}, "7", "2x30"},
		)
	}
	return out
}

type overlapMeasure struct {
	Query  string `json:"query"`
	Sent   string `json:"sent"`
	Window string `json:"window"`
	Error  string `json:"error,omitempty"`
	Series int    `json:"series"`
}

// The switch window, measured on a real VM (recorded, not asserted): where the old unsalted and the new salted series
// of one entity overlap in time, does a binary operation (ignoring the label) or the one side of group_left fail with
// duplicate series, or does VM merge them, and over which query windows.
func TestVMSwitchOverlapMeasure(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-2 * time.Hour)
	vmImport(t, base, "ovl", true, overlapData(), t0)
	vmWaitFor(t, base, `count({ds="ovl"})`, t0.Add(20*time.Minute))

	windows := []struct {
		name       string
		start, end time.Duration
	}{
		{"0-30m（跨切换）", 0, 30 * time.Minute},
		{"0-12m（切换前）", 0, 12 * time.Minute},
		{"14-16m（含 2 个重叠步）", 14 * time.Minute, 16 * time.Minute},
		{"15-17m（含 3 个重叠步）", 15 * time.Minute, 17 * time.Minute},
		{"17-20m（含 4 个重叠步）", 17 * time.Minute, 20 * time.Minute},
		{"21-30m（旧序列最后一点之后）", 21 * time.Minute, 30 * time.Minute},
		{"26-30m", 26 * time.Minute, 30 * time.Minute},
	}
	var out []overlapMeasure
	for _, prefix := range []string{"o", "n"} {
		for _, q := range []string{prefix + "a / " + prefix + "b", prefix + "x * on (pod) group_left " + prefix + "y", prefix + "a"} {
			expr, err := parser.ParseExpr(q)
			require.NoError(t, err)
			rewritten, _ := Rewrite(expr, nil)
			sent := inDataset(t, rewritten.String(), "ovl")
			for _, w := range windows {
				r := vmQueryRange(t, base, sent, t0.Add(w.start), t0.Add(w.end))
				m := overlapMeasure{Query: q, Sent: rewritten.String(), Window: w.name, Error: r.Err, Series: len(r.Matrix)}
				out = append(out, m)
				t.Logf("%s | %s | %s | err=%q series=%d", q, rewritten, w.name, r.Err, len(r.Matrix))
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Query < out[j].Query })
	if dir := os.Getenv("SYSTEM_LABEL_MATRIX_OUT"); dir != "" {
		b, err := json.MarshalIndent(out, "", " ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "switch_overlap.json"), b, 0o644))
	}
}

// The absent review's case on a real VM: VM gives absent's result the equality filters of its selector and takes a
// label-free side as a scalar. Each query runs as written on the plain copy, and rewritten on both copies, with the
// references a (pod p), c (no other label) and m (missing) replaced the way the gateway does it; all three give the same
// non-empty result. ds stands in for result_table_id: one alternative carries it, two alternatives (or) carry nothing.
func TestVMReviewAbsentCase(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-time.Hour)
	data := []oracleSeries{
		{"ab", map[string]string{"pod": "p"}, "7", "7x30"},
		{"ac", map[string]string{}, "7", "7x30"},
	}
	vmImport(t, base, "abplain", false, data, t0)
	vmImport(t, base, "absalted", true, data, t0)
	vmWaitFor(t, base, `count({ds="absalted"})`, t0.Add(10*time.Minute))
	at := t0.Add(20 * time.Minute)

	refs := func(missing string) func(ds string) map[string]string {
		return func(ds string) map[string]string {
			c := map[string]string{"a": `__name__="ab", ds="` + ds + `"`, "c": `__name__="ac", ds="` + ds + `"`}
			if missing != "" {
				c["m"] = strings.ReplaceAll(missing, "DS", ds)
			}
			return c
		}
	}
	send := func(qs string, conditions map[string]string) string {
		for ref, c := range conditions {
			qs = regexp.MustCompile(`\b`+ref+`\b`).ReplaceAllString(qs, "{"+c+"}")
		}
		return qs
	}
	values := func(qs string) []float64 {
		m, err := vmInstant(t, base, qs, at)
		require.Empty(t, err, qs)
		var out []float64
		for _, s := range m {
			out = append(out, s.Points[0].V)
		}
		sort.Float64s(out)
		return out
	}
	for _, c := range []struct {
		expr       string
		conditions func(ds string) map[string]string
		ignoring   bool
	}{
		{`a * absent(ab_missing)`, refs(""), false},
		{`a * absent_over_time(ab_missing[5m])`, refs(""), false},
		{`a * absent(ab_missing{ds="DS",pod="p"})`, refs(""), true},
		{`c * absent(m)`, refs(`__name__="ab_missing", ds="DS"`), true},
		{`c * absent_over_time(m[5m])`, refs(`__name__="ab_missing", ds="DS"`), true},
		{`a * absent(m)`, refs(`__name__="ab_missing", ds="DS" or __name__="ab_missing", ds="none"`), false},
		{`c * absent(m)`, refs(`__name__="ab_missing", ds="DS" or __name__="ab_missing", ds="none"`), false},
	} {
		t.Run(c.expr+" "+c.conditions("DS")["m"], func(t *testing.T) {
			at := func(ds string) string { return strings.ReplaceAll(c.expr, "DS", ds) }
			want := values(send(at("abplain"), c.conditions("abplain")))
			require.Equal(t, []float64{7}, want, "as written, plain")
			for _, ds := range []string{"abplain", "absalted"} {
				expr, err := parser.ParseExpr(at(ds))
				require.NoError(t, err)
				rewritten, res := Rewrite(expr, c.conditions(ds))
				require.Equal(t, c.ignoring, res.IgnoringAdded > 0, rewritten.String())
				sent := send(rewritten.String(), c.conditions(ds))
				require.Equal(t, want, values(sent), "rewritten on %s: %s", ds, sent)
			}
		})
	}
}

// The review's case on a real VM: one target's three buckets growing 5, 15 and 20 a minute, salt 21; the finite
// buckets' rates as they are and the +Inf bucket's aggregated, put together with or. Without the label P50 is
// 0.1 + 0.4 * (10 - 5) / (15 - 5) = 0.3. With it, the rewrite gives 0.3 too; adding only ignoring, without summing
// the argument, splits the buckets by the label and gives another number.
func TestVMReviewHistogramCase(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-time.Hour)
	data := []oracleSeries{
		{"rv_bucket", map[string]string{"target": "t1", "le": "0.1"}, "21", "0+5x30"},
		{"rv_bucket", map[string]string{"target": "t1", "le": "0.5"}, "21", "0+15x30"},
		{"rv_bucket", map[string]string{"target": "t1", "le": "+Inf"}, "21", "0+20x30"},
	}
	vmImport(t, base, "rvplain", false, data, t0)
	vmImport(t, base, "rvsalted", true, data, t0)
	vmWaitFor(t, base, `count({ds="rvsalted"})`, t0.Add(10*time.Minute))
	at := t0.Add(20 * time.Minute)
	// by (target, le, ds): ds is the test's dataset label, the same on every series of a copy.
	q := `histogram_quantile(0.5, rate(rv_bucket{le!="+Inf"}[5m]) or sum by (target, le, ds) (rate(rv_bucket{le="+Inf"}[5m])))`
	value := func(qs, ds string) []float64 {
		m, err := vmInstant(t, base, inDataset(t, qs, ds), at)
		require.Empty(t, err)
		var out []float64
		for _, s := range m {
			out = append(out, s.Points[0].V)
		}
		sort.Float64s(out)
		return out
	}
	plain := value(q, "rvplain")
	t.Logf("without the label: %v", plain)
	require.InDeltaSlice(t, []float64{0.3}, plain, 1e-9, "without the label")

	expr, err := parser.ParseExpr(q)
	require.NoError(t, err)
	rewritten, res := Rewrite(expr, nil)
	require.Equal(t, 1, res.HistogramWrapped)
	got := value(rewritten.String(), "rvsalted")
	t.Logf("rewritten, with the label: %v (%s)", got, rewritten)
	require.InDeltaSlice(t, []float64{0.3}, got, 1e-9, "rewritten, with the label: %s", rewritten)

	unwrapped := `histogram_quantile(0.5, rate(rv_bucket{le!="+Inf"}[5m]) or ignoring (bk_salt) sum by (target, le, ds) (rate(rv_bucket{le="+Inf"}[5m])))`
	before := value(unwrapped, "rvsalted")
	t.Logf("only ignoring added, with the label: %v", before)
	require.NotEqual(t, plain, before, "the case the wrap fixes")
}
