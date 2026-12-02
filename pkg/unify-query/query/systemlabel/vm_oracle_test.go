// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build vmoracle

// The same oracle as oracle_test.go, evaluated by a real single-node VictoriaMetrics: VM, not the embedded engine,
// evaluates the expression in production. Run with -tags vmoracle and VM_URL pointing at an empty instance.

package systemlabel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"
)

const vmDataset = "ds"

func vmURL(t *testing.T) string {
	u := os.Getenv("VM_URL")
	if u == "" {
		t.Skip("VM_URL not set")
	}
	return strings.TrimRight(u, "/")
}

// expand reads the promql test notation used by the oracle data: "a+bxN" (N+1 values), "axN" (N+1 copies of a),
// "_xN" (N missing samples), and plain numbers.
func expand(t *testing.T, notation string) []float64 {
	var out []float64
	for _, tok := range strings.Fields(notation) {
		if strings.HasPrefix(tok, "_x") {
			n, err := strconv.Atoi(tok[2:])
			require.NoError(t, err)
			for i := 0; i < n; i++ {
				out = append(out, math.NaN())
			}
			continue
		}
		if i := strings.LastIndex(tok, "x"); i > 0 {
			n, err := strconv.Atoi(tok[i+1:])
			require.NoError(t, err)
			head := tok[:i]
			start, step := head, "0"
			if j := strings.Index(head[1:], "+"); j >= 0 {
				start, step = head[:j+1], head[j+2:]
			}
			a, err := strconv.ParseFloat(start, 64)
			require.NoError(t, err)
			b, err := strconv.ParseFloat(step, 64)
			require.NoError(t, err)
			for k := 0; k <= n; k++ {
				out = append(out, a+float64(k)*b)
			}
			continue
		}
		v, err := strconv.ParseFloat(tok, 64)
		require.NoError(t, err)
		out = append(out, v)
	}
	return out
}

type vmImportLine struct {
	Metric     map[string]string `json:"metric"`
	Values     []float64         `json:"values"`
	Timestamps []int64           `json:"timestamps"`
}

func vmImport(t *testing.T, base string, dataset string, salted bool, data []oracleSeries, t0 time.Time) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for _, s := range data {
		m := map[string]string{"__name__": s.metric, vmDataset: dataset}
		for k, v := range s.labels {
			m[k] = v
		}
		if salted && s.salt != "" {
			m[Salt] = s.salt
		}
		line := vmImportLine{Metric: m}
		for i, v := range expand(t, s.values) {
			if math.IsNaN(v) {
				continue
			}
			line.Values = append(line.Values, v)
			line.Timestamps = append(line.Timestamps, t0.Add(time.Duration(i)*time.Minute).UnixMilli())
		}
		require.NoError(t, enc.Encode(line))
	}
	resp, err := http.Post(base+"/api/v1/import", "application/json", &body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Less(t, resp.StatusCode, 300)
}

func vmFlush(t *testing.T, base string) {
	resp, err := http.Get(base + "/internal/force_flush")
	require.NoError(t, err)
	_ = resp.Body.Close()
}

type vmQueryResult struct {
	Matrix          promql.Matrix
	SeriesFetched   int
	ExecutionMillis int
	Wall            time.Duration
	Err             string
}

func vmQueryRange(t *testing.T, base, qs string, start, end time.Time) vmQueryResult {
	return vmQueryRangeStep(t, base, qs, start, end, 60)
}

func vmQueryRangeStep(t *testing.T, base, qs string, start, end time.Time, stepSec int64) vmQueryResult {
	v := url.Values{}
	v.Set("query", qs)
	v.Set("start", strconv.FormatInt(start.Unix(), 10))
	v.Set("end", strconv.FormatInt(end.Unix(), 10))
	v.Set("step", strconv.FormatInt(stepSec, 10))
	v.Set("nocache", "1")
	began := time.Now()
	resp, err := http.Get(base + "/api/v1/query_range?" + v.Encode())
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	res := vmQueryResult{Wall: time.Since(began)}
	var body struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Values [][2]any          `json:"values"`
			} `json:"result"`
		} `json:"data"`
		Stats struct {
			SeriesFetched     string `json:"seriesFetched"`
			ExecutionTimeMsec int    `json:"executionTimeMsec"`
		} `json:"stats"`
	}
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	if body.Status != "success" {
		res.Err = body.Error
		return res
	}
	res.SeriesFetched, _ = strconv.Atoi(body.Stats.SeriesFetched)
	res.ExecutionMillis = body.Stats.ExecutionTimeMsec
	for _, r := range body.Data.Result {
		ls := make(labels.Labels, 0, len(r.Metric))
		for k, val := range r.Metric {
			ls = append(ls, labels.Label{Name: k, Value: val})
		}
		sort.Sort(ls)
		s := promql.Series{Metric: ls}
		for _, p := range r.Values {
			f, err := strconv.ParseFloat(p[1].(string), 64)
			require.NoError(t, err)
			s.Points = append(s.Points, promql.Point{T: int64(p[0].(float64) * 1000), V: f})
		}
		res.Matrix = append(res.Matrix, s)
	}
	return res
}

// inDataset adds {ds="..."} to every selector so one VM holds both copies.
func inDataset(t *testing.T, qs, dataset string) string {
	expr, err := parser.ParseExpr(qs)
	require.NoError(t, err)
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			vs.LabelMatchers = append(vs.LabelMatchers, labels.MustNewMatcher(labels.MatchEqual, vmDataset, dataset))
		}
		return nil
	})
	return expr.String()
}

// dropDataset removes the dataset label, as if each copy were the only data.
func dropDataset(m promql.Matrix) promql.Matrix {
	out := make(promql.Matrix, 0, len(m))
	for _, s := range m {
		ls := make(labels.Labels, 0, len(s.Metric))
		for _, l := range s.Metric {
			if l.Name != vmDataset {
				ls = append(ls, l)
			}
		}
		out = append(out, promql.Series{Metric: ls, Points: s.Points})
	}
	return out
}

func vmCanonical(m promql.Matrix) []string {
	rows := make([]string, 0, len(m))
	for _, s := range m {
		points := make([]string, 0, len(s.Points))
		for _, p := range s.Points {
			v := p.V
			if math.Abs(v) < 1e-9 {
				v = 0
			}
			points = append(points, fmt.Sprintf("%d:%.6g", p.T, v))
		}
		rows = append(rows, s.Metric.String()+" "+strings.Join(points, ","))
	}
	sort.Strings(rows)
	return rows
}

func vmWaitFor(t *testing.T, base, qs string, at time.Time) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		vmFlush(t, base)
		if r := vmQueryRange(t, base, qs, at, at); r.Err == "" && len(r.Matrix) > 0 {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("VM did not return %s", qs)
}

func TestVMOracle(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-3 * time.Hour)
	vmImport(t, base, "plain", false, oracleData, t0)
	vmImport(t, base, "salted", true, oracleData, t0)
	vmWaitFor(t, base, `count({ds="salted"})`, t0.Add(10*time.Minute))
	start, end := t0.Add(5*time.Minute), t0.Add(30*time.Minute)

	for _, c := range oracleQueries {
		t.Run(c.q, func(t *testing.T) {
			want := vmQueryRange(t, base, inDataset(t, c.q, "plain"), start, end)
			require.Empty(t, want.Err)

			expr, err := parser.ParseExpr(c.q)
			require.NoError(t, err)
			rewritten, res := Rewrite(expr, nil)
			got := vmQueryRange(t, base, inDataset(t, rewritten.String(), "salted"), start, end)
			require.Empty(t, got.Err, "rewritten: %s", rewritten)
			require.Equal(t, vmCanonical(dropDataset(want.Matrix)), vmCanonical(asQueryPath(dropDataset(got.Matrix), res.Explicit)), "rewritten: %s", rewritten)

			raw := vmQueryRange(t, base, inDataset(t, c.q, "salted"), start, end)
			same := raw.Err == "" && strings.Join(vmCanonical(dropDataset(want.Matrix)), "\n") == strings.Join(vmCanonical(asQueryPath(dropDataset(raw.Matrix), false)), "\n")
			require.Equal(t, !c.changed, same, "unrewritten query on salted data, changed=%v err=%s", c.changed, raw.Err)
		})
	}
}

func TestVMSwitchMoment(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-2 * time.Hour)
	vmImport(t, base, "swplain", false, switchPlain, t0)
	vmImport(t, base, "swsalted", true, switchData, t0)
	vmWaitFor(t, base, `count({ds="swsalted"})`, t0.Add(20*time.Minute))
	start, end := t0, t0.Add(30*time.Minute)

	want := vmQueryRange(t, base, inDataset(t, `sw`, "swplain"), start, end)
	got := vmQueryRange(t, base, inDataset(t, `sw`, "swsalted"), start, end)
	require.Empty(t, want.Err)
	require.Empty(t, got.Err)
	require.Equal(t, vmCanonical(dropDataset(want.Matrix)), vmCanonical(asQueryPath(dropDataset(got.Matrix), false)), "raw series across the switch")

	expr, _ := parser.ParseExpr(`sum without (pod) (sw)`)
	rewritten, _ := Rewrite(expr, nil)
	want = vmQueryRange(t, base, inDataset(t, `sum without (pod) (sw)`, "swplain"), start, end)
	got = vmQueryRange(t, base, inDataset(t, rewritten.String(), "swsalted"), start, end)
	require.Empty(t, got.Err)
	wantPts := map[int64]float64{}
	for _, p := range dropDataset(want.Matrix)[0].Points {
		wantPts[p.T] = p.V
	}
	var off []string
	for _, s := range asQueryPath(dropDataset(got.Matrix), false) {
		for _, p := range s.Points {
			if w, ok := wantPts[p.T]; !ok || w != p.V {
				off = append(off, fmt.Sprintf("%dm:%g(want %g)", (p.T-t0.UnixMilli())/60000, p.V, w))
			}
		}
	}
	t.Logf("gauge sum differs from the unsalted copy at: %v", off)
	for _, o := range off {
		m, _ := strconv.Atoi(strings.SplitN(o, "m", 2)[0])
		require.True(t, m >= 16 && m <= 21, "deviation outside the switch window: %s", o)
	}

	expr, _ = parser.ParseExpr(`sw / sw2`)
	rewritten, _ = Rewrite(expr, nil)
	across := vmQueryRange(t, base, inDataset(t, rewritten.String(), "swsalted"), t0.Add(16*time.Minute), t0.Add(20*time.Minute))
	t.Logf("one-to-one binary operation across the switch: err=%q series=%d", across.Err, len(across.Matrix))
	after := vmQueryRange(t, base, inDataset(t, rewritten.String(), "swsalted"), t0.Add(22*time.Minute), end)
	wantAfter := vmQueryRange(t, base, inDataset(t, `sw / sw2`, "swplain"), t0.Add(22*time.Minute), end)
	require.Empty(t, after.Err)
	require.Equal(t, vmCanonical(dropDataset(wantAfter.Matrix)), vmCanonical(asQueryPath(dropDataset(after.Matrix), false)))
}

// TestVMSaltFilterCost measures what a slice filter on the label costs against the unfiltered query and whether VM
// fetches only the matching series (it uses the index).
func TestVMSaltFilterCost(t *testing.T) {
	base := vmURL(t)
	const n = 20000
	t0 := time.Now().Truncate(time.Minute).Add(-90 * time.Minute)
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for i := 0; i < n; i++ {
		line := vmImportLine{Metric: map[string]string{
			"__name__": "big", "inst": fmt.Sprintf("i%05d", i), Salt: strconv.Itoa(i % 128),
		}}
		for k := 0; k <= 30; k++ {
			line.Values = append(line.Values, float64(k))
			line.Timestamps = append(line.Timestamps, t0.Add(time.Duration(k)*time.Minute).UnixMilli())
		}
		require.NoError(t, enc.Encode(line))
	}
	resp, err := http.Post(base+"/api/v1/import", "application/json", &body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	vmWaitFor(t, base, `count(big)`, t0.Add(10*time.Minute))

	slice := make([]string, 32)
	for i := range slice {
		slice[i] = strconv.Itoa(i)
	}
	cases := []struct{ name, q string }{
		{"unfiltered", `count(big)`},
		{"anchored 32 values", fmt.Sprintf(`count(big{bk_salt=~"^(%s)$"})`, strings.Join(slice, "|"))},
		{"plain 32 values", fmt.Sprintf(`count(big{bk_salt=~"%s"})`, strings.Join(slice, "|"))},
		{"one value", `count(big{bk_salt="5"})`},
	}
	start, end := t0.Add(5*time.Minute), t0.Add(30*time.Minute)
	for _, c := range cases {
		var best vmQueryResult
		for run := 0; run < 5; run++ {
			r := vmQueryRange(t, base, c.q, start, end)
			require.Empty(t, r.Err)
			if run == 0 || r.Wall < best.Wall {
				best = r
			}
		}
		count := 0.0
		if len(best.Matrix) > 0 && len(best.Matrix[0].Points) > 0 {
			count = best.Matrix[0].Points[0].V
		}
		t.Logf("%-20s count=%v seriesFetched=%d executionTimeMsec=%d bestWall=%s", c.name, count, best.SeriesFetched, best.ExecutionMillis, best.Wall)
		inSlice, salt5 := 0, 0
		for i := 0; i < n; i++ {
			if i%128 < 32 {
				inSlice++
			}
			if i%128 == 5 {
				salt5++
			}
		}
		switch c.name {
		case "anchored 32 values", "plain 32 values":
			require.Equal(t, float64(inSlice), count)
			if best.SeriesFetched > 0 {
				require.Equal(t, inSlice, best.SeriesFetched, "VM fetched only the series in the slice")
			}
		case "one value":
			require.Equal(t, float64(salt5), count)
		}
	}
}

// switchMatrixLines builds one entity across the switch, sampled every minute from three hours before it to seven
// days and three hours after it (so day-over-day and week-over-week reads cross it too): a counter mc, a gauge mg, and
// a 64-dimension gauge mw that never gets the label. The plain copy holds the same values as single unsalted series.
func switchMatrixLines(dataset string, salted bool, t0 time.Time) []vmImportLine {
	const before = 180
	const total = before + 7*1440 + 180
	counter := func(m int) float64 { return float64(60 * m) }
	gauge := func(m int) float64 { return 100 + 10*math.Sin(float64(m)/7) }
	wide := func(m int) float64 { return 50 + 5*math.Cos(float64(m)/5) }
	series := func(name string, labels map[string]string, salt string, from, to int, f func(int) float64) vmImportLine {
		m := map[string]string{"__name__": name, vmDataset: dataset}
		for k, v := range labels {
			m[k] = v
		}
		if salt != "" {
			m[Salt] = salt
		}
		line := vmImportLine{Metric: m}
		for i := from; i <= to; i++ {
			line.Values = append(line.Values, f(i))
			line.Timestamps = append(line.Timestamps, t0.Add(time.Duration(i)*time.Minute).UnixMilli())
		}
		return line
	}
	pod := map[string]string{"pod": "p"}
	dims := map[string]string{}
	for i := 0; i < 64; i++ {
		dims[fmt.Sprintf("d%02d", i)] = fmt.Sprintf("v%02d", i)
	}
	lines := []vmImportLine{series("mw", dims, "", 0, total, wide)}
	if !salted {
		return append(lines, series("mc", pod, "", 0, total, counter), series("mg", pod, "", 0, total, gauge))
	}
	return append(lines,
		series("mc", pod, "", 0, before-1, counter), series("mc", pod, "9", before, total, counter),
		series("mg", pod, "", 0, before-1, gauge), series("mg", pod, "9", before, total, gauge))
}

func vmImportLines(t *testing.T, base string, lines []vmImportLine) {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	for _, l := range lines {
		require.NoError(t, enc.Encode(l))
	}
	resp, err := http.Post(base+"/api/v1/import", "application/json", &body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Less(t, resp.StatusCode, 300)
}

type switchDeviation struct {
	MinRatio, MaxRatio float64 // got/want over the differing points (0 for a missing point)
	Points             int     // differing or missing points from the reference time on
	First, Last        int     // minutes after the reference time of the first and last differing point (-1: none)
}

func compareFrom(want, got promql.Matrix, refMs int64) switchDeviation {
	d := switchDeviation{First: -1, Last: -1}
	idx := map[string]map[int64]float64{}
	for _, s := range got {
		m := map[int64]float64{}
		for _, p := range s.Points {
			m[p.T] = p.V
		}
		idx[s.Metric.String()] = m
	}
	for _, s := range want {
		g := idx[s.Metric.String()]
		for _, p := range s.Points {
			if p.T < refMs {
				continue
			}
			v, ok := g[p.T]
			if ok && (p.V == v || (p.V != 0 && math.Abs(v-p.V)/math.Abs(p.V) < 1e-9)) {
				continue
			}
			ratio := 0.0
			if ok && p.V != 0 {
				ratio = v / p.V
			}
			if d.Points == 0 || ratio < d.MinRatio {
				d.MinRatio = ratio
			}
			if d.Points == 0 || ratio > d.MaxRatio {
				d.MaxRatio = ratio
			}
			d.Points++
			at := int((p.T - refMs) / 60000)
			if d.First < 0 {
				d.First = at
			}
			d.Last = at
		}
	}
	return d
}

var additiveRollups = map[string]bool{"increase": true, "sum_over_time": true, "count_over_time": true}

// switchTerm renders one function over one selector, as written (fix=false) or with the candidate fix: prefer the
// salted series and fall back to the unsalted one, the same offset on both sides; additive rollups add the two sides
// instead (the old and the new series do not overlap in time). fn "" is a bare instant selector.
func switchTerm(fn, metric, w, offset string, fix bool) string {
	off := ""
	if offset != "" {
		off = " offset " + offset
	}
	sel := func(m string) string {
		if fn == "" {
			return m + off
		}
		return fmt.Sprintf("%s(%s[%s]%s)", fn, m, w, off)
	}
	if !fix {
		return sel(metric)
	}
	salted, plain := sel(metric+`{bk_salt!=""}`), sel(metric+`{bk_salt=""}`)
	if additiveRollups[fn] {
		return fmt.Sprintf(`(%s + ignoring (bk_salt) %s or ignoring (bk_salt) %s or ignoring (bk_salt) %s)`, salted, plain, salted, plain)
	}
	return fmt.Sprintf(`(%s or ignoring (bk_salt) %s)`, salted, plain)
}

type switchCase struct {
	Group, Fn, Metric, Window, Offset, Shape string
	StepSec                                  int64
	Ref                                      time.Duration // reference time after the switch: the offset
	From, To                                 time.Duration // query range around the reference time
}

func switchCases() []switchCase {
	var cs []switchCase
	add := func(c switchCase) { cs = append(cs, c) }
	// The function x window matrix, both as a group sum and as raw series through the query path's merge.
	for _, f := range []struct{ fn, metric string }{
		{"rate", "mc"}, {"increase", "mc"}, {"avg_over_time", "mg"}, {"max_over_time", "mg"},
		{"rate", "mw"}, {"avg_over_time", "mw"},
	} {
		for _, w := range []string{"1m", "5m", "1h"} {
			for _, shape := range []string{"sum_by", "raw"} {
				add(switchCase{Group: "matrix", Fn: f.fn, Metric: f.metric, Window: w, Shape: shape, StepSec: 60,
					From: -10 * time.Minute, To: 130 * time.Minute})
			}
		}
	}
	// History reads whose window crosses the switch: day over day (1d, 7d), the previous period (window = period),
	// and the host-restart reads 10 and 25 minutes back.
	for _, o := range []struct {
		offset string
		d      time.Duration
	}{{"1d", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}} {
		for _, f := range []struct{ fn, metric string }{{"rate", "mc"}, {"increase", "mc"}, {"avg_over_time", "mg"}, {"max_over_time", "mg"}} {
			for _, w := range []string{"5m", "1h"} {
				add(switchCase{Group: "offset", Fn: f.fn, Metric: f.metric, Window: w, Offset: o.offset, Shape: "sum_by",
					StepSec: 60, Ref: o.d, From: -10 * time.Minute, To: 130 * time.Minute})
			}
		}
	}
	for _, f := range []struct{ fn, metric string }{{"rate", "mc"}, {"increase", "mc"}, {"avg_over_time", "mg"}} {
		add(switchCase{Group: "offset", Fn: f.fn, Metric: f.metric, Window: "1h", Offset: "1h", Shape: "sum_by",
			StepSec: 60, Ref: time.Hour, From: -10 * time.Minute, To: 130 * time.Minute})
	}
	for _, o := range []struct {
		offset string
		d      time.Duration
	}{{"10m", 10 * time.Minute}, {"25m", 25 * time.Minute}} {
		add(switchCase{Group: "offset", Fn: "", Metric: "mg", Offset: o.offset, Shape: "sum_by", StepSec: 60, Ref: o.d,
			From: -10 * time.Minute, To: 130 * time.Minute})
		add(switchCase{Group: "offset", Fn: "rate", Metric: "mc", Window: "5m", Offset: o.offset, Shape: "sum_by",
			StepSec: 60, Ref: o.d, From: -10 * time.Minute, To: 130 * time.Minute})
	}
	// Dashboards: range queries whose step and window both cross the switch.
	for _, step := range []int64{60, 300, 3600} {
		for _, w := range []string{"1m", "5m", "1h"} {
			for _, f := range []struct{ fn, metric string }{{"rate", "mc"}, {"avg_over_time", "mg"}} {
				add(switchCase{Group: "dashboard", Fn: f.fn, Metric: f.metric, Window: w, Shape: "sum_by", StepSec: step,
					From: -2 * time.Hour, To: 4 * time.Hour})
			}
		}
	}
	// The bare instant gauge, as before.
	add(switchCase{Group: "matrix", Fn: "", Metric: "mg", Shape: "sum_by", StepSec: 60, From: -10 * time.Minute, To: 130 * time.Minute})
	return cs
}

// TestVMSwitchMatrix records, per function, window, offset and step, how far the result drifts from the unsalted copy
// once the switch is in the read window and for how long, without and with the candidate fix, and what vmselect read.
func TestVMSwitchMatrix(t *testing.T) {
	base := vmURL(t)
	switchAt := time.Now().Add(-7*24*time.Hour - 3*time.Hour - 30*time.Minute).Truncate(time.Hour)
	t0 := switchAt.Add(-180 * time.Minute)
	vmImportLines(t, base, switchMatrixLines("mxplain", false, t0))
	vmImportLines(t, base, switchMatrixLines("mxsalted", true, t0))
	vmWaitFor(t, base, `count({ds="mxsalted"})`, switchAt.Add(time.Hour))

	var out *os.File
	if p := os.Getenv("VM_MATRIX_OUT"); p != "" {
		f, err := os.Create(p)
		require.NoError(t, err)
		defer f.Close()
		out = f
	}
	for _, c := range switchCases() {
		wrap := func(inner string) string {
			if c.Shape == "sum_by" {
				return "sum by (pod) (" + inner + ")"
			}
			return inner
		}
		plainQ := wrap(switchTerm(c.Fn, c.Metric, c.Window, c.Offset, false))
		fixQ := wrap(switchTerm(c.Fn, c.Metric, c.Window, c.Offset, true))
		ref := switchAt.Add(c.Ref)
		start, end := ref.Add(c.From), ref.Add(c.To)
		want := vmQueryRangeStep(t, base, inDataset(t, plainQ, "mxplain"), start, end, c.StepSec)
		require.Empty(t, want.Err, plainQ)
		require.NotEmpty(t, want.Matrix, plainQ)
		nofix := vmQueryRangeStep(t, base, inDataset(t, plainQ, "mxsalted"), start, end, c.StepSec)
		require.Empty(t, nofix.Err, plainQ)
		fix := vmQueryRangeStep(t, base, inDataset(t, fixQ, "mxsalted"), start, end, c.StepSec)
		require.Empty(t, fix.Err, fixQ)
		w0 := dropDataset(want.Matrix)
		dn := compareFrom(w0, asQueryPath(dropDataset(nofix.Matrix), false), ref.UnixMilli())
		df := compareFrom(w0, asQueryPath(dropDataset(fix.Matrix), false), ref.UnixMilli())
		t.Logf("%s %s step=%ds nofix=%+v fix=%+v fetched %d->%d ms %d->%d", c.Group, plainQ, c.StepSec, dn, df,
			nofix.SeriesFetched, fix.SeriesFetched, nofix.ExecutionMillis, fix.ExecutionMillis)
		if out != nil {
			b, _ := json.Marshal(map[string]any{
				"case": c, "query": plainQ, "nofix": dn, "fix": df,
				"nofix_series_fetched": nofix.SeriesFetched, "nofix_ms": nofix.ExecutionMillis,
				"fix_series_fetched": fix.SeriesFetched, "fix_ms": fix.ExecutionMillis,
			})
			_, _ = out.Write(append(b, '\n'))
		}
	}
}

// overlapLines builds a counter oc and a gauge og sampled every interval, where a restarted consumer re-reads the last
// 60 s: the unsalted series stops at the switch, and the salted one starts 60 s earlier with the same timestamps and
// values, so the two overlap for 60 s. The plain copy holds the same values once, unsalted.
func overlapLines(dataset string, salted bool, switchAt time.Time, interval, overlap time.Duration) []vmImportLine {
	from, to := switchAt.Add(-3*time.Hour), switchAt.Add(3*time.Hour)
	counter := func(t time.Time) float64 { return float64(t.Sub(from) / time.Second) }
	gauge := func(t time.Time) float64 { return 100 + 10*math.Sin(float64(t.Sub(from)/time.Minute)/7) }
	series := func(name, salt string, a, b time.Time, f func(time.Time) float64) vmImportLine {
		m := map[string]string{"__name__": name, vmDataset: dataset, "pod": "p"}
		if salt != "" {
			m[Salt] = salt
		}
		line := vmImportLine{Metric: m}
		for t := a; t.Before(b); t = t.Add(interval) {
			line.Values = append(line.Values, f(t))
			line.Timestamps = append(line.Timestamps, t.UnixMilli())
		}
		return line
	}
	var lines []vmImportLine
	for _, x := range []struct {
		name string
		f    func(time.Time) float64
	}{{"oc", counter}, {"og", gauge}} {
		if !salted {
			lines = append(lines, series(x.name, "", from, to, x.f))
			continue
		}
		lines = append(lines, series(x.name, "", from, switchAt, x.f), series(x.name, "9", switchAt.Add(-overlap), to, x.f))
	}
	return lines
}

// overlapTerm renders fn over metric[w] in one of the forms under test.
func overlapTerm(form, fn, metric, w string) string {
	salted, plain := metric+`{bk_salt!=""}`, metric+`{bk_salt=""}`
	f := func(sel string) string { return fmt.Sprintf("%s(%s[%s])", fn, sel, w) }
	switch form {
	case "nofix":
		return f(metric)
	case "prefer":
		return fmt.Sprintf(`(%s or ignoring (bk_salt) %s)`, f(salted), f(plain))
	case "add":
		return fmt.Sprintf(`(%s + ignoring (bk_salt) %s or ignoring (bk_salt) %s or ignoring (bk_salt) %s)`, f(salted), f(plain), f(salted), f(plain))
	case "lastprev":
		// the last salted sample minus the last unsalted sample before the window, while the window still holds
		// unsalted samples; otherwise whichever side the window holds
		return fmt.Sprintf(`((last_over_time(%s[%s]) - ignoring (bk_salt) last_over_time(%s[%s] offset %s) and ignoring (bk_salt) count_over_time(%s[%s])) or ignoring (bk_salt) %s or ignoring (bk_salt) %s)`,
			salted, w, plain, w, w, plain, w, f(salted), f(plain))
	}
	panic(form)
}

// TestVMSwitchOverlap records the drift when the unsalted and the salted series overlap for 60 s with identical
// timestamps (a restarted consumer re-reading), per function, window, sample interval and fix form.
func TestVMSwitchOverlap(t *testing.T) {
	base := vmURL(t)
	switchAt := time.Now().Add(-4 * time.Hour).Truncate(time.Hour)
	var out *os.File
	if p := os.Getenv("VM_OVERLAP_OUT"); p != "" {
		f, err := os.Create(p)
		require.NoError(t, err)
		defer f.Close()
		out = f
	}
	for _, v := range []struct{ iv, overlap time.Duration }{
		{60 * time.Second, 60 * time.Second}, {15 * time.Second, 60 * time.Second},
		{60 * time.Second, 0}, {15 * time.Second, 0},
	} {
		iv := v.iv
		plainDS := fmt.Sprintf("ovplain%d_%d", iv/time.Second, v.overlap/time.Second)
		saltedDS := fmt.Sprintf("ovsalted%d_%d", iv/time.Second, v.overlap/time.Second)
		vmImportLines(t, base, overlapLines(plainDS, false, switchAt, iv, v.overlap))
		vmImportLines(t, base, overlapLines(saltedDS, true, switchAt, iv, v.overlap))
		vmWaitFor(t, base, fmt.Sprintf(`count({ds=%q})`, saltedDS), switchAt.Add(time.Hour))
		ref := switchAt.Add(-v.overlap)
		start, end := ref.Add(-10*time.Minute), ref.Add(130*time.Minute)
		for _, c := range []struct{ fn, metric string }{{"rate", "oc"}, {"increase", "oc"}, {"sum_over_time", "og"}} {
			for _, w := range []string{"1m", "5m", "1h"} {
				for _, shape := range []string{"sum_by", "raw"} {
					wrap := func(inner string) string {
						if shape == "sum_by" {
							return "sum by (pod) (" + inner + ")"
						}
						return inner
					}
					plainQ := wrap(overlapTerm("nofix", c.fn, c.metric, w))
					want := vmQueryRangeStep(t, base, inDataset(t, plainQ, plainDS), start, end, 60)
					require.Empty(t, want.Err, plainQ)
					require.NotEmpty(t, want.Matrix, plainQ)
					w0 := dropDataset(want.Matrix)
					forms := []string{"nofix", "prefer", "add"}
					if c.fn == "increase" {
						forms = append(forms, "lastprev")
					}
					row := map[string]any{"interval_s": int(iv / time.Second), "overlap_s": int(v.overlap / time.Second), "fn": c.fn, "window": w, "shape": shape, "query": plainQ}
					for _, form := range forms {
						q := wrap(overlapTerm(form, c.fn, c.metric, w))
						got := vmQueryRangeStep(t, base, inDataset(t, q, saltedDS), start, end, 60)
						require.Empty(t, got.Err, q)
						d := compareFrom(w0, asQueryPath(dropDataset(got.Matrix), false), ref.UnixMilli())
						t.Logf("overlap iv=%s %s form=%s %+v fetched %d ms %d", iv, plainQ, form, d, got.SeriesFetched, got.ExecutionMillis)
						row[form] = d
						row[form+"_series_fetched"] = got.SeriesFetched
					}
					if out != nil {
						b, _ := json.Marshal(row)
						_, _ = out.Write(append(b, '\n'))
					}
				}
			}
		}
	}
}

// scaledOracleData replicates the oracle rows n times without the label. Entity values get a replica suffix, so
// joins such as on (bk_host_id, bk_target_ip) stay one to one inside each replica, and every value is shifted by
// k*1e-4 so that topk, bottomk and the like have no ties to break differently between two runs.
func scaledOracleData(n int) []oracleSeries {
	entity := map[string]bool{"bk_host_id": true, "bk_target_ip": true, "cluster": true, "pod": true, "target": true}
	out := make([]oracleSeries, 0, n*len(oracleData))
	for k := 0; k < n; k++ {
		for _, s := range oracleData {
			ls := make(map[string]string, len(s.labels))
			for name, v := range s.labels {
				if entity[name] {
					v = fmt.Sprintf("%s-%d", v, k)
				}
				ls[name] = v
			}
			out = append(out, oracleSeries{metric: s.metric, labels: ls, values: shiftNotation(s.values, float64(k)*1e-4)})
		}
	}
	return out
}

// matrixDiff compares two VM results series by series and point by point, values within a relative 1e-9: VM sums
// many series in parallel, so an aggregate over thousands of them can differ in the last digits between two runs.
func matrixDiff(a, b promql.Matrix) string {
	index := func(m promql.Matrix) map[string][]promql.Point {
		out := make(map[string][]promql.Point, len(m))
		for _, s := range m {
			out[s.Metric.String()] = s.Points
		}
		return out
	}
	ia, ib := index(a), index(b)
	if len(ia) != len(ib) {
		return fmt.Sprintf("%d series against %d", len(ia), len(ib))
	}
	for name, pa := range ia {
		pb, ok := ib[name]
		if !ok || len(pa) != len(pb) {
			return "series " + name + " missing or of another length"
		}
		for i := range pa {
			x, y := pa[i].V, pb[i].V
			if pa[i].T != pb[i].T || (x != y && math.Abs(x-y) > 1e-9*math.Max(math.Abs(x), math.Abs(y))) {
				return fmt.Sprintf("series %s at %d: %v against %v", name, pa[i].T, x, y)
			}
		}
	}
	return ""
}

// shiftNotation adds d to the first value of a promql test notation such as "1+1x30" or "7x30".
func shiftNotation(n string, d float64) string {
	i := strings.IndexAny(n, "+x")
	v, err := strconv.ParseFloat(n[:i], 64)
	if err != nil {
		panic(n)
	}
	return strconv.FormatFloat(v+d, 'f', -1, 64) + n[i:]
}

func median(ds []time.Duration) time.Duration {
	c := append([]time.Duration(nil), ds...)
	sort.Slice(c, func(i, j int) bool { return c[i] < c[j] })
	return c[len(c)/2]
}

// TestVMRewriteCostOnUnsaltedData runs the oracle queries as written and as rewritten on data without the label,
// alternating the two per round, and compares the medians: what the rewrite costs where it changes nothing.
func TestVMRewriteCostOnUnsaltedData(t *testing.T) {
	base := vmURL(t)
	replicas := 1112 // 18 rows each: 20016 series
	if v := os.Getenv("VM_COST_REPLICAS"); v != "" {
		replicas, _ = strconv.Atoi(v)
	}
	rounds := 15
	if v := os.Getenv("VM_COST_ROUNDS"); v != "" {
		rounds, _ = strconv.Atoi(v)
	}
	t0 := time.Now().Truncate(time.Minute).Add(-3 * time.Hour)
	data := scaledOracleData(replicas)
	for i := 0; i < len(data); i += 2000 {
		j := min(i+2000, len(data))
		vmImport(t, base, "costplain", false, data[i:j], t0)
	}
	vmWaitFor(t, base, `count({ds="costplain"})`, t0.Add(10*time.Minute))
	start, end := t0.Add(5*time.Minute), t0.Add(30*time.Minute)

	type pair struct{ orig, rewritten string }
	var qs []pair
	for _, c := range oracleQueries {
		expr, err := parser.ParseExpr(c.q)
		require.NoError(t, err)
		rewritten, _ := Rewrite(expr, nil)
		qs = append(qs, pair{inDataset(t, c.q, "costplain"), inDataset(t, rewritten.String(), "costplain")})
	}
	// one warm-up pass so the first round does not pay for cold index pages
	for _, q := range qs {
		vmQueryRange(t, base, q.orig, start, end)
		vmQueryRange(t, base, q.rewritten, start, end)
	}
	origWall := make([][]time.Duration, len(qs))
	rewWall := make([][]time.Duration, len(qs))
	for r := 0; r < rounds; r++ {
		for i, q := range qs {
			first, second := q.orig, q.rewritten
			if r%2 == 1 {
				first, second = second, first
			}
			a := vmQueryRange(t, base, first, start, end)
			b := vmQueryRange(t, base, second, start, end)
			require.Empty(t, a.Err, first)
			require.Empty(t, b.Err, second)
			if r%2 == 1 {
				a, b = b, a
			}
			require.Empty(t, matrixDiff(a.Matrix, b.Matrix), "results differ on unsalted data: %s", q.orig)
			origWall[i] = append(origWall[i], a.Wall)
			rewWall[i] = append(rewWall[i], b.Wall)
		}
	}
	var origTotal, rewTotal time.Duration
	maxRatio, maxAt := 0.0, ""
	for i, c := range oracleQueries {
		mo, mr := median(origWall[i]), median(rewWall[i])
		origTotal += mo
		rewTotal += mr
		ratio := float64(mr) / float64(mo)
		if ratio > maxRatio {
			maxRatio, maxAt = ratio, c.q
		}
		t.Logf("cost %-100s orig %8s rewritten %8s ratio %.3f", c.q, mo, mr, ratio)
	}
	t.Logf("cost total series=%d rounds=%d queries=%d orig=%s rewritten=%s ratio=%.3f max=%.3f (%s)",
		len(data), rounds, len(qs), origTotal, rewTotal, float64(rewTotal)/float64(origTotal), maxRatio, maxAt)
}

// TestVMCandidateFixCost compares what the candidate fix makes vmselect read on a large, fully salted metric.
func TestVMCandidateFixCost(t *testing.T) {
	base := vmURL(t)
	const n = 20000
	t0 := time.Now().Truncate(time.Minute).Add(-90 * time.Minute)
	lines := make([]vmImportLine, 0, n)
	for i := 0; i < n; i++ {
		line := vmImportLine{Metric: map[string]string{"__name__": "bigc", "inst": fmt.Sprintf("i%05d", i), Salt: strconv.Itoa(i % 128)}}
		for k := 0; k <= 30; k++ {
			line.Values = append(line.Values, float64(60*k))
			line.Timestamps = append(line.Timestamps, t0.Add(time.Duration(k)*time.Minute).UnixMilli())
		}
		lines = append(lines, line)
	}
	vmImportLines(t, base, lines)
	vmWaitFor(t, base, `count(bigc)`, t0.Add(10*time.Minute))
	start, end := t0.Add(5*time.Minute), t0.Add(30*time.Minute)
	for _, c := range []struct{ name, q string }{
		{"nofix", `sum(rate(bigc[5m]))`},
		{"fix", `sum(` + switchTerm("rate", "bigc", "5m", "", true) + `)`},
		{"nofix increase", `sum(increase(bigc[5m]))`},
		{"fix increase", `sum(` + switchTerm("increase", "bigc", "5m", "", true) + `)`},
		{"nofix offset 10m", `sum(rate(bigc[5m] offset 10m))`},
		{"fix offset 10m", `sum(` + switchTerm("rate", "bigc", "5m", "10m", true) + `)`},
		{"fix lastprev", `sum(` + overlapTerm("lastprev", "increase", "bigc", "5m") + `)`},
	} {
		var best vmQueryResult
		for run := 0; run < 5; run++ {
			r := vmQueryRange(t, base, c.q, start, end)
			require.Empty(t, r.Err, c.q)
			if run == 0 || r.Wall < best.Wall {
				best = r
			}
		}
		t.Logf("%-15s seriesFetched=%d executionTimeMsec=%d bestWall=%s", c.name, best.SeriesFetched, best.ExecutionMillis, best.Wall)
	}
}
