// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package systemlabel

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"
)

// The oracle is the same data without the label: a query on the unsalted copy is what the query has always returned,
// so the rewritten query on the salted copy, after the result path strips the label, must return exactly that.

type oracleSeries struct {
	metric string
	labels map[string]string
	salt   string // empty: the row never got the label
	values string // promql test notation, one sample per minute from 0
}

// Salt keys as the ingestion writes them: hosts by host id, containers by cluster+namespace+pod, custom reports by
// target. Two hosts share a salt value (buckets are shared), and node_up / app_up carry the same labels with different
// salts: a host metric and a custom report of the same target.
var oracleData = []oracleSeries{
	{"cpu", map[string]string{"bk_host_id": "1", "bk_target_ip": "host-1", "device": "cpu0"}, "11", "1+1x30"},
	{"cpu", map[string]string{"bk_host_id": "1", "bk_target_ip": "host-1", "device": "cpu1"}, "11", "2+2x30"},
	{"cpu", map[string]string{"bk_host_id": "2", "bk_target_ip": "host-2", "device": "cpu0"}, "40", "3+1x30"},
	{"cpu", map[string]string{"bk_host_id": "3", "bk_target_ip": "host-3", "device": "cpu0"}, "11", "5+3x30"},
	{"mem", map[string]string{"bk_host_id": "1", "bk_target_ip": "host-1"}, "11", "100+1x30"},
	{"mem", map[string]string{"bk_host_id": "2", "bk_target_ip": "host-2"}, "40", "200+1x30"},
	{"node_up", map[string]string{"bk_target_ip": "host-1"}, "11", "1x30"},
	{"node_up", map[string]string{"bk_target_ip": "host-2"}, "40", "1x30"},
	{"app_up", map[string]string{"bk_target_ip": "host-1"}, "77", "2x30"},
	{"app_up", map[string]string{"bk_target_ip": "host-9"}, "93", "2x30"},
	{"container_cpu", map[string]string{"cluster": "c1", "namespace": "n1", "pod": "p1", "container": "a"}, "5", "0+10x30"},
	{"container_cpu", map[string]string{"cluster": "c1", "namespace": "n1", "pod": "p1", "container": "b"}, "5", "0+20x30"},
	{"container_cpu", map[string]string{"cluster": "c1", "namespace": "n1", "pod": "p2", "container": "a"}, "6", "0+30x30"},
	{"req_bucket", map[string]string{"target": "t1", "le": "0.1"}, "21", "0+1x30"},
	{"req_bucket", map[string]string{"target": "t1", "le": "0.5"}, "21", "0+3x30"},
	{"req_bucket", map[string]string{"target": "t1", "le": "+Inf"}, "21", "0+4x30"},
	// A row with 64 dimensions is written without the label; it stays its own series.
	{"wide", map[string]string{"bk_target_ip": "host-1"}, "", "7x30"},
	{"wide", map[string]string{"bk_target_ip": "host-2"}, "40", "8x30"},
}

var oracleQueries = []struct {
	q string
	// changed: on salted data the unrewritten query gives a different result, so this row needs the rewrite.
	changed bool
}{
	{`sum by (bk_target_ip) (cpu)`, false},
	{`sum without (device) (cpu)`, false},
	{`sum without (bk_host_id, bk_target_ip, device) (cpu)`, true},
	{`sum without (bk_host_id, bk_target_ip) (cpu)`, true},
	{`avg without (bk_host_id, bk_target_ip, device) (cpu)`, true},
	{`count without (bk_host_id, bk_target_ip, device) (cpu)`, true},
	{`max without (bk_host_id, bk_target_ip, device) (cpu)`, true},
	{`topk without (bk_host_id, bk_target_ip) (1, cpu)`, true},
	{`bottomk without (bk_host_id, bk_target_ip, device) (1, cpu)`, true},
	{`quantile without (bk_host_id, bk_target_ip, device) (0.5, cpu)`, true},
	{`count_values without (bk_host_id, bk_target_ip, device) ("v", cpu)`, true},
	{`sum(cpu)`, false},
	{`topk(2, cpu)`, false},
	{`cpu`, false},
	{`rate(cpu[5m])`, false},
	{`cpu / on (bk_host_id, bk_target_ip) group_left mem`, false},
	{`mem / ignoring (device) group_right sum without (device) (cpu)`, false},
	{`node_up + app_up`, true},
	{`node_up and app_up`, true},
	{`node_up unless app_up`, true},
	{`node_up or app_up`, true},
	{`node_up > bool app_up`, true},
	{`app_up / on (bk_target_ip) node_up`, false},
	{`app_up * 2`, false},
	{`app_up / scalar(sum(node_up))`, false},
	{`sum without (pod, container) (rate(container_cpu[5m]))`, true},
	{`sum by (cluster) (rate(container_cpu[5m]))`, false},
	{`sum without (container) (rate(container_cpu[5m]))`, false},
	{`histogram_quantile(0.9, rate(req_bucket[5m]))`, false},
	{`histogram_quantile(0.9, sum by (le) (rate(req_bucket[5m])))`, false},
	{`sum without (device, d) (label_replace(cpu, "d", "$1", "device", "cpu(.*)"))`, false},
	{`sum without (bk_host_id, bk_target_ip, device, d) (label_replace(cpu, "d", "$1", "device", "cpu(.*)"))`, true},
	{`max_over_time(sum without (bk_host_id, bk_target_ip, device) (cpu)[10m:1m])`, true},
	{`absent(nonexistent)`, false},
	{`vector(1) + sum(cpu)`, false},
	{`wide`, false},
	{`sum without (bk_target_ip) (wide)`, true},
}

func oracleLoad(salted bool, data []oracleSeries) string {
	var b strings.Builder
	b.WriteString("load 1m\n")
	for _, s := range data {
		names := make([]string, 0, len(s.labels)+1)
		for k := range s.labels {
			names = append(names, k)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names)+1)
		for _, k := range names {
			parts = append(parts, fmt.Sprintf("%s=%q", k, s.labels[k]))
		}
		if salted && s.salt != "" {
			parts = append(parts, fmt.Sprintf("%s=%q", Salt, s.salt))
		}
		fmt.Fprintf(&b, "  %s{%s} %s\n", s.metric, strings.Join(parts, ","), s.values)
	}
	return b.String()
}

func newOracleTest(t *testing.T, load string) *promql.Test {
	test, err := promql.NewTest(t, load)
	require.NoError(t, err)
	require.NoError(t, test.Run())
	t.Cleanup(test.Close)
	return test
}

// rangeQuery runs qs over [start, end] every minute; an evaluation error comes back as the returned error.
func rangeQuery(t *testing.T, test *promql.Test, qs string, start, end time.Time) (promql.Matrix, error) {
	q, err := test.QueryEngine().NewRangeQuery(test.Queryable(), nil, qs, start, end, time.Minute)
	require.NoError(t, err)
	defer q.Close()
	res := q.Exec(test.Context())
	if res.Err != nil {
		return nil, res.Err
	}
	m, err := res.Matrix()
	require.NoError(t, err)
	// Close hands the point slices back to the engine's pool; copy them first.
	out := make(promql.Matrix, 0, len(m))
	for _, s := range m {
		out = append(out, promql.Series{Metric: s.Metric.Copy(), Points: append([]promql.Point(nil), s.Points...)})
	}
	return out, nil
}

// asQueryPath turns a result from the salted copy into what the query path returns: the VM result arrives as label
// maps, Labels strips the label unless the expression uses it, and MergeMatrix joins series left with the same labels.
func asQueryPath(m promql.Matrix, keep bool) promql.Matrix {
	out := make(promql.Matrix, 0, len(m))
	salted := make([]bool, 0, len(m))
	for _, s := range m {
		ls, stripped := Labels(s.Metric.Map(), keep)
		out = append(out, promql.Series{Metric: ls, Points: s.Points})
		salted = append(salted, stripped)
	}
	out, _, _ = MergeMatrix(out, salted, true)
	return out
}

func canonical(m promql.Matrix) []string {
	rows := make([]string, 0, len(m))
	for _, s := range m {
		points := make([]string, 0, len(s.Points))
		for _, p := range s.Points {
			v := p.V
			if math.Abs(v) < 1e-12 {
				v = 0
			}
			points = append(points, fmt.Sprintf("%d:%.9g", p.T, v))
		}
		rows = append(rows, s.Metric.String()+" "+strings.Join(points, ","))
	}
	sort.Strings(rows)
	return rows
}

func TestOracleEmbeddedEngine(t *testing.T) {
	plain := newOracleTest(t, oracleLoad(false, oracleData))
	salted := newOracleTest(t, oracleLoad(true, oracleData))
	start, end := time.Unix(300, 0), time.Unix(1800, 0)

	for _, c := range oracleQueries {
		t.Run(c.q, func(t *testing.T) {
			want, err := rangeQuery(t, plain, c.q, start, end)
			require.NoError(t, err)

			expr, err := parser.ParseExpr(c.q)
			require.NoError(t, err)
			rewritten, res := Rewrite(expr, nil)
			require.False(t, res.Explicit)
			got, err := rangeQuery(t, salted, rewritten.String(), start, end)
			require.NoError(t, err)
			require.Equal(t, canonical(want), canonical(asQueryPath(got, res.Explicit)), "rewritten: %s", rewritten)

			// The other blade: without the rewrite, the rows marked changed come out different on salted data.
			raw, rawErr := rangeQuery(t, salted, c.q, start, end)
			same := rawErr == nil && strings.Join(canonical(want), "\n") == strings.Join(canonical(asQueryPath(raw, false)), "\n")
			require.Equal(t, !c.changed, same, "unrewritten query on salted data, changed=%v err=%v", c.changed, rawErr)
		})
	}
}

func TestOracleExplicitUse(t *testing.T) {
	salted := newOracleTest(t, oracleLoad(true, oracleData))
	start, end := time.Unix(300, 0), time.Unix(600, 0)
	qs := `sum by (bk_salt) (cpu)`
	expr, err := parser.ParseExpr(qs)
	require.NoError(t, err)
	rewritten, res := Rewrite(expr, nil)
	require.True(t, res.Explicit)
	got, err := rangeQuery(t, salted, rewritten.String(), start, end)
	require.NoError(t, err)
	out := asQueryPath(got, res.Explicit)
	values := map[string]bool{}
	for _, s := range out {
		values[s.Metric.Get(Salt)] = true
	}
	require.Equal(t, map[string]bool{"11": true, "40": true}, values)
}

// The switch: one entity unsalted up to 15m and salted from 16m. These record the one-time behaviour described in
// the design (section 8); they are not errors to fix.
var switchData = []oracleSeries{
	{"sw", map[string]string{"pod": "p"}, "", "0+1x15"},
	{"sw", map[string]string{"pod": "p"}, "9", "_x16 16+1x14"},
	{"sw2", map[string]string{"pod": "p"}, "", "1x15"},
	{"sw2", map[string]string{"pod": "p"}, "9", "_x16 1x14"},
}

var switchPlain = []oracleSeries{
	{"sw", map[string]string{"pod": "p"}, "", "0+1x30"},
	{"sw2", map[string]string{"pod": "p"}, "", "1x30"},
}

func TestOracleSwitchMoment(t *testing.T) {
	plain := newOracleTest(t, oracleLoad(false, switchPlain))
	salted := newOracleTest(t, oracleLoad(true, switchData))
	start, end := time.Unix(0, 0), time.Unix(1800, 0)

	// Raw series: the merge gives back the continuous series exactly.
	want, err := rangeQuery(t, plain, `sw`, start, end)
	require.NoError(t, err)
	got, err := rangeQuery(t, salted, `sw`, start, end)
	require.NoError(t, err)
	require.Equal(t, canonical(want), canonical(asQueryPath(got, false)))

	// A gauge aggregation counts the old series' last sample too while it is within the 5m lookback: 16m..20m.
	want, err = rangeQuery(t, plain, `sum without (pod) (sw)`, start, end)
	require.NoError(t, err)
	expr, _ := parser.ParseExpr(`sum without (pod) (sw)`)
	rewritten, _ := Rewrite(expr, nil)
	got, err = rangeQuery(t, salted, rewritten.String(), start, end)
	require.NoError(t, err)
	wantPts, gotPts := want[0].Points, asQueryPath(got, false)[0].Points
	require.Len(t, gotPts, len(wantPts))
	var off []int64
	for i := range wantPts {
		if gotPts[i].V != wantPts[i].V {
			require.Equal(t, wantPts[i].V+15, gotPts[i].V)
			off = append(off, gotPts[i].T/60000)
		}
	}
	require.Equal(t, []int64{16, 17, 18, 19, 20}, off)

	// A one-to-one binary operation sees both series on each side while the old one is in the lookback, and fails;
	// after that it returns the old result.
	expr, _ = parser.ParseExpr(`sw / sw2`)
	rewritten, _ = Rewrite(expr, nil)
	_, err = rangeQuery(t, salted, rewritten.String(), time.Unix(16*60, 0), time.Unix(20*60, 0))
	require.Error(t, err)
	require.Contains(t, err.Error(), "many-to-many matching not allowed")
	want, err = rangeQuery(t, plain, `sw / sw2`, time.Unix(21*60, 0), end)
	require.NoError(t, err)
	got, err = rangeQuery(t, salted, rewritten.String(), time.Unix(21*60, 0), end)
	require.NoError(t, err)
	require.Equal(t, canonical(want), canonical(asQueryPath(got, false)))
}
