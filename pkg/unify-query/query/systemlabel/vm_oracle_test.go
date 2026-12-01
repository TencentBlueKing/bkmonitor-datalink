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
	v := url.Values{}
	v.Set("query", qs)
	v.Set("start", strconv.FormatInt(start.Unix(), 10))
	v.Set("end", strconv.FormatInt(end.Unix(), 10))
	v.Set("step", "60")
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
			rewritten, res := Rewrite(expr)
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
	rewritten, _ := Rewrite(expr)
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
	rewritten, _ = Rewrite(expr)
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
