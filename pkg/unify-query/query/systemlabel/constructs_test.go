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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel/systemlabeltest"
)

// The data every construct of the matrix runs on, salted as the ingestion would: A and B by namespace and pod (so a
// pod's containers and the pod share one salt), C by node (another source: its salt differs from B's for the same
// pod), H by target. p3 in A and B was written before the label started (a row the ingestion leaves without it); in C
// the same pod has it.
var matrixData = []oracleSeries{
	{"ma", map[string]string{"ns": "n1", "pod": "p1", "container": "a"}, "5", "0+10x30"},
	{"ma", map[string]string{"ns": "n1", "pod": "p1", "container": "b"}, "5", "0+20x30"},
	{"ma", map[string]string{"ns": "n1", "pod": "p2", "container": "a"}, "6", "0+30x30"},
	{"ma", map[string]string{"ns": "n1", "pod": "p3", "container": "a"}, "", "0+5x30"},
	{"mb", map[string]string{"ns": "n1", "pod": "p1", "node": "x"}, "5", "2+1x30"},
	{"mb", map[string]string{"ns": "n1", "pod": "p2", "node": "y"}, "6", "4+2x30"},
	{"mb", map[string]string{"ns": "n1", "pod": "p3", "node": "x"}, "", "6+1x30"},
	{"mc", map[string]string{"ns": "n1", "pod": "p1", "node": "x"}, "31", "1+1x30"},
	{"mc", map[string]string{"ns": "n1", "pod": "p2", "node": "y"}, "32", "3+1x30"},
	{"mc", map[string]string{"ns": "n1", "pod": "p3", "node": "x"}, "31", "5x30"},
	{"mh_bucket", map[string]string{"target": "t1", "le": "0.1"}, "21", "0+1x30"},
	{"mh_bucket", map[string]string{"target": "t1", "le": "0.5"}, "21", "0+3x30"},
	{"mh_bucket", map[string]string{"target": "t1", "le": "+Inf"}, "21", "0+4x30"},
	{"mh_bucket", map[string]string{"target": "t2", "le": "0.1"}, "22", "0+2x30"},
	{"mh_bucket", map[string]string{"target": "t2", "le": "0.5"}, "22", "0+2x30"},
	{"mh_bucket", map[string]string{"target": "t2", "le": "+Inf"}, "22", "0+5x30"},
	{"mg_bucket", map[string]string{"target": "t1", "le": "0.1"}, "41", "0+2x30"},
	{"mg_bucket", map[string]string{"target": "t1", "le": "0.5"}, "41", "0+2x30"},
	{"mg_bucket", map[string]string{"target": "t1", "le": "+Inf"}, "41", "0+3x30"},
}

var matrixNames = map[string]string{
	systemlabeltest.A: "ma", systemlabeltest.B: "mb", systemlabeltest.C: "mc", systemlabeltest.H: "mh_bucket",
	systemlabeltest.G: "mg_bucket",
}

// The classes of a matrix cell.
const (
	cellUnchanged   = "unchanged"   // on and off give the same result
	cellChanged     = "changed"     // on differs from off, as designed (detail says how)
	cellIntercepted = "intercepted" // the query is refused or fails, on and off alike
)

// matrixCell is one cell of the matrix as the tests record it for the document.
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

// writeMatrixCells writes the cells to $SYSTEM_LABEL_MATRIX_OUT/<file> when the variable is set.
func writeMatrixCells(t *testing.T, file string, cells []matrixCell) {
	dir := os.Getenv("SYSTEM_LABEL_MATRIX_OUT")
	if dir == "" {
		return
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].Test < cells[j].Test })
	b, err := json.MarshalIndent(cells, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), b, 0o644))
}

// asQueryPathFor is the result path for an expression rewritten with res: strip unless explicit, merge only where
// equal labels show one entity.
func asQueryPathFor(m promql.Matrix, res Result) promql.Matrix {
	out := make(promql.Matrix, 0, len(m))
	salted := make([]bool, 0, len(m))
	for _, s := range m {
		ls, stripped := Labels(s.Metric.Map(), res.Explicit)
		out = append(out, promql.Series{Metric: ls, Points: s.Points})
		salted = append(salted, stripped)
	}
	out, _, _ = MergeMatrix(out, salted, !res.Relabels)
	return out
}

// rewriteActions names what the rewrite did, for a cell's detail.
func rewriteActions(res Result) string {
	var parts []string
	if res.WithoutAdded > 0 {
		parts = append(parts, "without 补 bk_salt")
	}
	if res.IgnoringAdded > 0 {
		parts = append(parts, "补 ignoring(bk_salt)")
	}
	if res.HistogramWrapped > 0 {
		parts = append(parts, "histogram_quantile 参数包 sum without(bk_salt)")
	}
	if res.Relabels {
		parts = append(parts, "同标签序列只接开盐前后不重叠的一对")
	}
	if len(parts) == 0 {
		return "语句不变"
	}
	return strings.Join(parts, "，")
}

func outcome(err string) string {
	if err != "" {
		return "报错"
	}
	return "返回结果"
}

type engineRun func(t *testing.T, test *promql.Test, qs string) (promql.Matrix, string)

func engineRange(t *testing.T, test *promql.Test, qs string) (promql.Matrix, string) {
	m, err := rangeQuery(t, test, qs, time.Unix(600, 0), time.Unix(1500, 0))
	if err != nil {
		return nil, err.Error()
	}
	return m, ""
}

func engineInstant(t *testing.T, test *promql.Test, qs string) (promql.Matrix, string) {
	q, err := test.QueryEngine().NewInstantQuery(test.Queryable(), nil, qs, time.Unix(1200, 0))
	if err != nil {
		return nil, err.Error()
	}
	defer q.Close()
	res := q.Exec(test.Context())
	if res.Err != nil {
		return nil, res.Err.Error()
	}
	var out promql.Matrix
	switch v := res.Value.(type) {
	case promql.Vector:
		for _, s := range v {
			out = append(out, promql.Series{Metric: s.Metric.Copy(), Points: []promql.Point{s.Point}})
		}
	case promql.Scalar:
		out = append(out, promql.Series{Points: []promql.Point{{T: v.T, V: v.V}}})
	case promql.Matrix:
		for _, s := range v {
			out = append(out, promql.Series{Metric: s.Metric.Copy(), Points: append([]promql.Point(nil), s.Points...)})
		}
	}
	return out, ""
}

// classifyCell runs one construct on both copies, on and off, and checks the invariants every cell holds:
//   - on unsalted data the rewritten expression gives exactly what the expression as written gives;
//   - on salted data, on gives what the expression as written gives on the unsalted copy (explicit uses aside: they
//     keep the label by design);
//   - a construct that fails on the unsalted copy fails on and off alike.
func classifyCell(t *testing.T, c systemlabeltest.Construct, plain, salted func(qs string) (promql.Matrix, string)) (string, string) {
	t.Helper()
	qs, err := c.Expand(matrixNames)
	require.NoError(t, err)
	expr, err := parser.ParseExpr(qs)
	require.NoError(t, err)
	rewritten, res := Rewrite(expr, nil)
	rqs := rewritten.String()

	want, wantErr := plain(qs)
	onPlain, onPlainErr := plain(rqs)
	off, offErr := salted(qs)
	on, onErr := salted(rqs)

	if wantErr != "" {
		if onPlainErr != "" && onErr != "" {
			return cellIntercepted, "开关开、关都报错：" + wantErr
		}
		// The expression as written fails without the label: the case was not usable before. Where the switch makes it
		// return a result instead, that is recorded; the reverse (usable before, failing now) fails the checks below.
		return cellChanged, fmt.Sprintf("无盐数据上原语句报错（%s）；开关开后无盐数据%s、带盐数据%s（%s）",
			wantErr, outcome(onPlainErr), outcome(onErr), rewriteActions(res))
	}
	require.Empty(t, onPlainErr, "rewritten %s", rqs)
	require.Equal(t, canonical(want), canonical(asQueryPathFor(onPlain, res)), "unsalted data: rewritten %s must equal %s", rqs, qs)

	if res.Explicit {
		require.Equal(t, qs, rqs, "an explicit use is left as written")
		require.Empty(t, onErr)
		return cellChanged, "显式用 bk_salt：语句不改写，结果保留 bk_salt"
	}
	require.Empty(t, onErr, "rewritten %s on salted data", rqs)
	require.Equal(t, canonical(want), canonical(asQueryPathFor(on, res)), "salted data: rewritten %s must equal %s on the unsalted copy", rqs, qs)

	if offErr == "" && strings.Join(canonical(off), "\n") == strings.Join(canonical(asQueryPathFor(on, res)), "\n") {
		return cellUnchanged, "结果不含 bk_salt，开、关相同（" + rewriteActions(res) + "）"
	}
	return cellChanged, "去盐后等于无盐数据上的原语句（" + rewriteActions(res) + "）"
}

// Every function of the parser's table is in the matrix.
func TestConstructsCoverTheFunctionTable(t *testing.T) {
	covered := map[string]bool{}
	for _, c := range systemlabeltest.Constructs() {
		covered[c.Func] = true
		_, err := c.Expand(matrixNames)
		require.NoError(t, err, c.Name)
	}
	for name := range parser.Functions {
		require.True(t, covered[name], "function %s has no construct", name)
	}
}

// The matrix on the embedded engine: every construct, instant and range, on a salted and an unsalted copy of the same
// data. VM evaluates in production (vm_matrix_test.go runs the same cells there); this runs in every gate.
func TestConstructMatrixEmbeddedEngine(t *testing.T) {
	plain := newOracleTest(t, oracleLoad(false, matrixData))
	salted := newOracleTest(t, oracleLoad(true, matrixData))
	var cells []matrixCell
	for _, iface := range []struct {
		name string
		run  engineRun
	}{{"query", engineInstant}, {"query_range", engineRange}} {
		for _, c := range systemlabeltest.Constructs() {
			name := c.Name + "/" + iface.name
			t.Run(name, func(t *testing.T) {
				class, detail := classifyCell(t, c,
					func(qs string) (promql.Matrix, string) { return iface.run(t, plain, qs) },
					func(qs string) (promql.Matrix, string) { return iface.run(t, salted, qs) })
				expr, _ := c.Expand(matrixNames)
				cells = append(cells, matrixCell{Construct: c.Name, Kind: string(c.Kind), Expr: expr, Interface: iface.name,
					Storage: "embedded", Class: class, Detail: detail, Test: t.Name()})
			})
		}
	}
	writeMatrixCells(t, "embedded.json", cells)
}
