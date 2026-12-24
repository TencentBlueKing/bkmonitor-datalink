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
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The expected expressions are written by hand from the rule in the package comment, one row per construct: a without
// grouping or a vector-to-vector matching without on(...) gets the label; everything else is printed back unchanged.
func TestRewrite(t *testing.T) {
	cases := []struct {
		name, in, want             string
		without, ignoring, wrapped int
		explicit, relabels         bool
	}{
		// aggregations
		{name: "by keeps its grouping", in: `sum by (pod) (a)`, want: `sum by (pod) (a)`},
		{name: "without gets the label", in: `sum without (pod) (a)`, want: `sum without (pod, bk_salt) (a)`, without: 1},
		{name: "empty without", in: `sum without () (a)`, want: `sum without (bk_salt) (a)`, without: 1},
		{name: "no grouping", in: `sum(a)`, want: `sum(a)`},
		{name: "topk without", in: `topk without (pod) (3, a)`, want: `topk without (pod, bk_salt) (3, a)`, without: 1},
		{name: "bottomk without", in: `bottomk without (pod) (3, a)`, want: `bottomk without (pod, bk_salt) (3, a)`, without: 1},
		{name: "quantile without", in: `quantile without (pod) (0.9, a)`, want: `quantile without (pod, bk_salt) (0.9, a)`, without: 1},
		{name: "count_values without", in: `count_values without (pod) ("v", a)`, want: `count_values without (pod, bk_salt) ("v", a)`, without: 1},
		{name: "every aggregation op", in: `min without (x) (a) + max without (x) (a) + avg without (x) (a) + group without (x) (a) + stddev without (x) (a) + stdvar without (x) (a) + count without (x) (a)`,
			want:    `min without (x, bk_salt) (a) + ignoring (bk_salt) max without (x, bk_salt) (a) + ignoring (bk_salt) avg without (x, bk_salt) (a) + ignoring (bk_salt) group without (x, bk_salt) (a) + ignoring (bk_salt) stddev without (x, bk_salt) (a) + ignoring (bk_salt) stdvar without (x, bk_salt) (a) + ignoring (bk_salt) count without (x, bk_salt) (a)`,
			without: 7, ignoring: 6},
		// binary operations
		{name: "default matching", in: `a / b`, want: `a / ignoring (bk_salt) b`, ignoring: 1},
		{name: "comparison", in: `a > b`, want: `a > ignoring (bk_salt) b`, ignoring: 1},
		{name: "comparison bool", in: `a > bool b`, want: `a > bool ignoring (bk_salt) b`, ignoring: 1},
		{name: "ignoring list", in: `a / ignoring (pod) b`, want: `a / ignoring (pod, bk_salt) b`, ignoring: 1},
		{name: "on untouched", in: `a / on (pod) b`, want: `a / on (pod) b`},
		{name: "empty on untouched", in: `a / on () b`, want: `a / on () b`},
		{name: "group_left with ignoring", in: `a * ignoring (pod) group_left (x) b`, want: `a * ignoring (pod, bk_salt) group_left (x) b`, ignoring: 1, relabels: true},
		{name: "group_left with on", in: `a * on (pod) group_left (x) b`, want: `a * on (pod) group_left (x) b`, relabels: true},
		{name: "group_left carrying nothing", in: `a * on (pod) group_left b`, want: `a * on (pod) group_left () b`},
		{name: "and", in: `a and b`, want: `a and ignoring (bk_salt) b`, ignoring: 1},
		{name: "or", in: `a or b`, want: `a or ignoring (bk_salt) b`, ignoring: 1},
		{name: "unless", in: `a unless b`, want: `a unless ignoring (bk_salt) b`, ignoring: 1},
		{name: "scalar right", in: `a * 2`, want: `a * 2`},
		{name: "scalar left", in: `2 * a`, want: `2 * a`},
		{name: "scalar function", in: `a / scalar(b)`, want: `a / scalar(b)`},
		{name: "two scalars", in: `scalar(a) + 1`, want: `scalar(a) + 1`},
		// a side without labels: VM takes it as a scalar only without a matching modifier
		{name: "vector function", in: `vector(1) + a`, want: `vector(1) + a`},
		{name: "aggregation without grouping", in: `a / sum(b)`, want: `a / sum(b)`},
		{name: "label-free composition", in: `a / (sum(b) or vector(0)) > topk(1, max_over_time(sum(b)[5m:1m]) * 2)`, want: `a / (sum(b) or ignoring (bk_salt) vector(0)) > topk(1, max_over_time(sum(b)[5m:1m]) * 2)`, ignoring: 1},
		{name: "quantile over by le", in: `a > histogram_quantile(0.9, sum by (le) (rate(b[5m])))`, want: `a > histogram_quantile(0.9, sum by (le) (rate(b[5m])))`},
		{name: "aggregation by a label", in: `a / sum by (pod) (b)`, want: `a / ignoring (bk_salt) sum by (pod) (b)`, ignoring: 1},
		{name: "label-free side with ignoring", in: `a / ignoring (pod) sum(b)`, want: `a / ignoring (pod, bk_salt) sum(b)`, ignoring: 1},
		{name: "label-free side of a set operator", in: `a and sum(b)`, want: `a and ignoring (bk_salt) sum(b)`, ignoring: 1},
		// absent: VM copies the equality matchers, other than on the name, of a lone selector argument
		{name: "absent of a bare name", in: `a * absent(missing)`, want: `a * absent(missing)`},
		{name: "absent_over_time of a bare name", in: `a * absent_over_time(missing[5m])`, want: `a * absent_over_time(missing[5m])`},
		{name: "absent with an equality", in: `a * absent(x{pod="p"})`, want: `a * ignoring (bk_salt) absent(x{pod="p"})`, ignoring: 1},
		{name: "absent in parentheses", in: `a * absent((x{pod="p"}))`, want: `a * ignoring (bk_salt) absent((x{pod="p"}))`, ignoring: 1},
		{name: "absent of regexp and negative matchers", in: `a * absent(x{pod=~"p",job!="j"})`, want: `a * absent(x{job!="j",pod=~"p"})`},
		{name: "absent with offset", in: `a * absent(x{pod="p"} offset 5m)`, want: `a * absent(x{pod="p"} offset 5m)`},
		{name: "absent with @", in: `a * absent(x{pod="p"} @ 123)`, want: `a * absent(x{pod="p"} @ 123.000)`},
		{name: "absent with @ start()", in: `a * absent(x{pod="p"} @ start())`, want: `a * absent(x{pod="p"} @ start())`},
		{name: "absent of a function", in: `a * absent(rate(x{pod="p"}[5m]))`, want: `a * absent(rate(x{pod="p"}[5m]))`},
		{name: "absent_over_time with an equality and offset", in: `a * absent_over_time(x{pod="p"}[5m] offset 1m)`, want: `a * ignoring (bk_salt) absent_over_time(x{pod="p"}[5m] offset 1m)`, ignoring: 1},
		{name: "absent_over_time of a subquery", in: `a * absent_over_time(x{pod="p"}[5m:1m])`, want: `a * absent_over_time(x{pod="p"}[5m:1m])`},
		// functions
		{name: "rate", in: `rate(a[5m])`, want: `rate(a[5m])`},
		{name: "histogram_quantile", in: `histogram_quantile(0.9, rate(a[5m]))`, want: `histogram_quantile(0.9, sum without (bk_salt) (rate(a[5m])))`, wrapped: 1},
		{name: "histogram_quantile over by le", in: `histogram_quantile(0.9, sum by (le) (rate(a[5m])))`, want: `histogram_quantile(0.9, sum by (le) (rate(a[5m])))`},
		{name: "label_replace on other labels", in: `sum without (pod) (label_replace(a, "x", "$1", "pod", "(.*)"))`, want: `sum without (pod, bk_salt) (label_replace(a, "x", "$1", "pod", "(.*)"))`, without: 1, relabels: true},
		{name: "label_join on other labels", in: `label_join(a, "x", "-", "pod", "container")`, want: `label_join(a, "x", "-", "pod", "container")`, relabels: true},
		{name: "replacement text is not a label", in: `label_replace(a, "x", "bk_salt", "pod", "(.*)")`, want: `label_replace(a, "x", "bk_salt", "pod", "(.*)")`, relabels: true},
		{name: "absent", in: `absent(a)`, want: `absent(a)`},
		// nesting
		{name: "subquery", in: `max_over_time(sum without (pod) (a)[10m:1m])`, want: `max_over_time(sum without (pod, bk_salt) (a)[10m:1m])`, without: 1},
		{name: "nested binary", in: `(a + b) / sum without (pod) (c)`, want: `(a + ignoring (bk_salt) b) / ignoring (bk_salt) sum without (pod, bk_salt) (c)`, without: 1, ignoring: 2},
		{name: "already excluded by the user", in: `sum without (pod, bk_salt) (a) / ignoring (bk_salt) b`, want: `sum without (pod, bk_salt) (a) / ignoring (bk_salt) b`},
		// explicit uses keep the expression as written
		{name: "by the label", in: `sum by (bk_salt) (a) / sum without (pod) (b)`, want: `sum by (bk_salt) (a) / sum without (pod) (b)`, explicit: true},
		{name: "on the label", in: `a / on (bk_salt) b`, want: `a / on (bk_salt) b`, explicit: true},
		{name: "group_left carries the label", in: `a * on (pod) group_left (bk_salt) b`, want: `a * on (pod) group_left (bk_salt) b`, explicit: true},
		{name: "count_values names the label", in: `count_values("bk_salt", a)`, want: `count_values("bk_salt", a)`, explicit: true},
		{name: "label_replace writes the label", in: `label_replace(a, "bk_salt", "$1", "pod", "(.*)")`, want: `label_replace(a, "bk_salt", "$1", "pod", "(.*)")`, explicit: true},
		{name: "label_replace reads the label", in: `sum without (pod) (label_replace(a, "x", "$1", "bk_salt", "(.*)"))`, want: `sum without (pod) (label_replace(a, "x", "$1", "bk_salt", "(.*)"))`, explicit: true},
		{name: "label_join reads the label", in: `label_join(a, "x", "-", "pod", "bk_salt")`, want: `label_join(a, "x", "-", "pod", "bk_salt")`, explicit: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expr, err := parser.ParseExpr(c.in)
			require.NoError(t, err)
			out, res := Rewrite(expr, nil)
			assert.Equal(t, c.want, out.String())
			assert.Equal(t, Result{Explicit: c.explicit, WithoutAdded: c.without, IgnoringAdded: c.ignoring, HistogramWrapped: c.wrapped, Relabels: c.relabels}, res)

			// The rewritten expression is valid PromQL and rewriting it again changes nothing.
			reparsed, err := parser.ParseExpr(out.String())
			require.NoError(t, err)
			again, res2 := Rewrite(reparsed, nil)
			assert.Equal(t, c.want, again.String())
			assert.Equal(t, 0, res2.WithoutAdded)
			assert.Equal(t, 0, res2.IgnoringAdded)
			assert.Equal(t, 0, res2.HistogramWrapped)
			assert.Equal(t, c.explicit, res2.Explicit)
			assert.Equal(t, c.relabels, res2.Relabels)
		})
	}
}

// absent of a reference reads the condition the gateway puts in its place: one alternative carries result_table_id, so
// the result has labels; several alternatives (or) give none.
func TestRewriteAbsentReadsReferenceConditions(t *testing.T) {
	single := map[string]string{"b": `result_table_id="rt", __name__="b_value"`}
	for _, c := range []struct {
		in         string
		conditions map[string]string
		want       string
	}{
		{`a * absent(b)`, single, `a * ignoring (bk_salt) absent(b)`},
		{`a * absent_over_time(b[5m])`, single, `a * ignoring (bk_salt) absent_over_time(b[5m])`},
		{`a * absent({__name__=~"b"})`, single, `a * ignoring (bk_salt) absent({__name__=~"b"})`},
		{`a * absent(b offset 5m)`, single, `a * absent(b offset 5m)`},
		{`a * absent(b)`, map[string]string{"b": `result_table_id="rt", __name__="b_value" or result_table_id="rt1", __name__="b_value"`}, `a * absent(b)`},
		{`a * absent(b)`, map[string]string{"b": `__name__="b_value", pod=~"p.*"`}, `a * absent(b)`},
		{`a * absent(b)`, map[string]string{"c": `result_table_id="rt", __name__="c_value"`}, `a * absent(b)`},
		{`a * absent(b)`, map[string]string{"b": `pod=`}, `a * ignoring (bk_salt) absent(b)`},
	} {
		t.Run(fmt.Sprintf("%s %v", c.in, c.conditions), func(t *testing.T) {
			expr, err := parser.ParseExpr(c.in)
			require.NoError(t, err)
			out, _ := Rewrite(expr, c.conditions)
			assert.Equal(t, c.want, out.String())
		})
	}
}

// The parser and UQ may build a grouping or matching list whose backing array is longer than the list; the rewrite
// must not write into the part another slice can see.
func TestRewriteDoesNotWriteIntoSharedSlices(t *testing.T) {
	backing := make([]string, 1, 4)
	backing[0] = "pod"
	shared := backing[:2]
	agg := &parser.AggregateExpr{Op: parser.SUM, Expr: &parser.VectorSelector{Name: "a"}, Grouping: backing, Without: true}
	Rewrite(agg, nil)
	assert.Equal(t, []string{"pod", Salt}, agg.Grouping)
	assert.Equal(t, "", shared[1], "the grouping's backing array is untouched")

	matching := make([]string, 1, 4)
	matching[0] = "pod"
	sharedMatching := matching[:2]
	bin := &parser.BinaryExpr{
		Op: parser.DIV, LHS: &parser.VectorSelector{Name: "a"}, RHS: &parser.VectorSelector{Name: "b"},
		VectorMatching: &parser.VectorMatching{Card: parser.CardOneToOne, MatchingLabels: matching},
	}
	Rewrite(bin, nil)
	assert.Equal(t, []string{"pod", Salt}, bin.VectorMatching.MatchingLabels)
	assert.Equal(t, "", sharedMatching[1], "the matching list's backing array is untouched")
}

func TestRewriteBuiltExpressions(t *testing.T) {
	// UQ builds some nodes in code: a binary operation without VectorMatching gets one with the right cardinality.
	a := &parser.VectorSelector{Name: "a"}
	b := &parser.VectorSelector{Name: "b"}
	arith := &parser.BinaryExpr{Op: parser.DIV, LHS: a, RHS: b}
	out, res := Rewrite(arith, nil)
	assert.Equal(t, `a / ignoring (bk_salt) b`, out.String())
	assert.Equal(t, parser.CardOneToOne, arith.VectorMatching.Card)
	assert.Equal(t, 1, res.IgnoringAdded)

	set := &parser.BinaryExpr{Op: parser.LAND, LHS: a, RHS: b}
	Rewrite(set, nil)
	assert.Equal(t, parser.CardManyToMany, set.VectorMatching.Card)

	// A set operator has no scalar path in VM, so a side without labels does not spare it.
	total := &parser.AggregateExpr{Op: parser.SUM, Expr: b}
	out, _ = Rewrite(&parser.BinaryExpr{Op: parser.LUNLESS, LHS: a, RHS: total}, nil)
	assert.Equal(t, `a unless ignoring (bk_salt) sum(b)`, out.String())
	out, _ = Rewrite(&parser.BinaryExpr{Op: parser.DIV, LHS: a, RHS: total}, nil)
	assert.Equal(t, `a / sum(b)`, out.String())

	out, res = Rewrite(nil, nil)
	assert.Nil(t, out)
	assert.Equal(t, Result{}, res)
}

func TestLabels(t *testing.T) {
	m := map[string]string{"pod": "p1", Salt: "7", "namespace": "n"}
	ls, stripped := Labels(m, false)
	assert.True(t, stripped)
	assert.Equal(t, labels.FromStrings("namespace", "n", "pod", "p1"), ls)

	ls, stripped = Labels(m, true)
	assert.False(t, stripped)
	assert.Equal(t, labels.FromStrings("namespace", "n", "pod", "p1", Salt, "7"), ls)

	ls, stripped = Labels(map[string]string{"pod": "p1"}, false)
	assert.False(t, stripped)
	assert.Equal(t, labels.FromStrings("pod", "p1"), ls)
}

func TestMergeMatrix(t *testing.T) {
	entity := labels.FromStrings("pod", "p1")
	other := labels.FromStrings("pod", "p2")
	// The entity before (unsalted, t=1..3) and after (salted, t=3..5) the switch; t=3 is in both, the salted wins.
	m := promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}, {T: 2, V: 2}, {T: 3, V: 30}}},
		{Metric: other, Points: []promql.Point{{T: 1, V: 9}}},
		{Metric: entity, Points: []promql.Point{{T: 3, V: 3}, {T: 4, V: 4}, {T: 5, V: 5}}},
	}
	out, merged, collisions := MergeMatrix(m, []bool{false, false, true}, true)
	require.True(t, merged)
	assert.Equal(t, 0, collisions, "an unsalted series and a salted one are the switch, not a collision")
	assert.Equal(t, promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}, {T: 2, V: 2}, {T: 3, V: 3}, {T: 4, V: 4}, {T: 5, V: 5}}},
		{Metric: other, Points: []promql.Point{{T: 1, V: 9}}},
	}, out)

	// The salted one wins whichever comes first.
	m = promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 3, V: 3}}},
		{Metric: entity, Points: []promql.Point{{T: 3, V: 30}}},
	}
	out, merged, collisions = MergeMatrix(m, []bool{true, false}, true)
	require.True(t, merged)
	assert.Equal(t, 0, collisions)
	assert.Equal(t, []promql.Point{{T: 3, V: 3}}, out[0].Points)

	// Two salted series with the same labels (an expression that split on the label without saying so) stay apart.
	m = promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: entity, Points: []promql.Point{{T: 1, V: 2}}},
	}
	out, merged, collisions = MergeMatrix(m, []bool{true, true}, true)
	assert.False(t, merged)
	assert.Equal(t, 1, collisions, "two salted series with the same labels are counted")
	assert.Equal(t, m, out)

	// Two such pairs count two.
	m = promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: other, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: entity, Points: []promql.Point{{T: 1, V: 2}}},
		{Metric: other, Points: []promql.Point{{T: 1, V: 2}}},
	}
	out, merged, collisions = MergeMatrix(m, []bool{true, true, true, true}, true)
	assert.False(t, merged)
	assert.Equal(t, 2, collisions)
	assert.Equal(t, m, out)

	// An unsalted series pairs with one salted series only; a second salted one stays apart.
	m = promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: entity, Points: []promql.Point{{T: 2, V: 2}}},
		{Metric: entity, Points: []promql.Point{{T: 2, V: 3}}},
	}
	out, merged, collisions = MergeMatrix(m, []bool{false, true, true}, true)
	require.True(t, merged)
	assert.Equal(t, 1, collisions)
	assert.Equal(t, promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}, {T: 2, V: 2}}},
		{Metric: entity, Points: []promql.Point{{T: 2, V: 3}}},
	}, out)

	// Distinct labels are never merged, salted or not (an entity whose row was too wide to be salted is its own).
	m = promql.Matrix{
		{Metric: entity, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: other, Points: []promql.Point{{T: 1, V: 2}}},
	}
	out, merged, collisions = MergeMatrix(m, []bool{true, false}, true)
	assert.False(t, merged)
	assert.Equal(t, 0, collisions)
	assert.Equal(t, m, out)
}

// Series left with equal labels that the pairing does not cover join the way VM joins such series: at most two shared
// timestamps, not both of two points or fewer, the newer series winning a shared timestamp.
func TestMergeMatrixJoinsWhereVMWould(t *testing.T) {
	entity := labels.FromStrings("pod", "p1")
	other := labels.FromStrings("pod", "p2")
	run := func(from, to int64, v float64) []promql.Point {
		var ps []promql.Point
		for ts := from; ts <= to; ts++ {
			ps = append(ps, promql.Point{T: ts, V: v})
		}
		return ps
	}

	// The salt key changed at t=5: the old key's series ends there, the new key's starts there. One entity.
	m := promql.Matrix{
		{Metric: entity, Points: run(5, 9, 2)},
		{Metric: other, Points: run(1, 9, 9)},
		{Metric: entity, Points: run(1, 5, 1)},
	}
	out, merged, collisions := MergeMatrix(m, []bool{true, true, true}, true)
	require.True(t, merged)
	assert.Equal(t, 1, collisions, "still counted")
	assert.Equal(t, promql.Matrix{
		{Metric: entity, Points: append(run(1, 4, 1), run(5, 9, 2)...)},
		{Metric: other, Points: run(1, 9, 9)},
	}, out)

	// Side by side (an expression that split on the label without saying so): apart.
	m = promql.Matrix{{Metric: entity, Points: run(1, 9, 1)}, {Metric: entity, Points: run(1, 9, 2)}}
	out, merged, collisions = MergeMatrix(m, []bool{true, true}, true)
	assert.False(t, merged)
	assert.Equal(t, 1, collisions)
	assert.Equal(t, m, out)

	// An expression that rewrote labels: the switch's two series join when they share at most two timestamps, the
	// salted one winning them; three shared timestamps keep them apart.
	m = promql.Matrix{{Metric: entity, Points: run(1, 5, 1)}, {Metric: entity, Points: run(4, 9, 2)}}
	out, merged, _ = MergeMatrix(m, []bool{false, true}, false)
	require.True(t, merged)
	assert.Equal(t, promql.Matrix{{Metric: entity, Points: append(run(1, 3, 1), run(4, 9, 2)...)}}, out)
	m = promql.Matrix{{Metric: entity, Points: run(1, 6, 1)}, {Metric: entity, Points: run(4, 9, 2)}}
	out, merged, _ = MergeMatrix(m, []bool{false, true}, false)
	assert.False(t, merged)
	assert.Equal(t, m, out)

	// Under such an expression two salted series one after the other can be two entities given one name (a rolling
	// update folded into its workload): apart, as is any group beyond one unsalted and one salted series.
	m = promql.Matrix{{Metric: entity, Points: run(1, 5, 1)}, {Metric: entity, Points: run(6, 9, 2)}}
	out, merged, collisions = MergeMatrix(m, []bool{true, true}, false)
	assert.False(t, merged)
	assert.Equal(t, 1, collisions)
	assert.Equal(t, m, out)
	m = promql.Matrix{{Metric: entity, Points: run(1, 3, 1)}, {Metric: entity, Points: run(4, 6, 2)}, {Metric: entity, Points: run(7, 9, 3)}}
	out, merged, _ = MergeMatrix(m, []bool{false, true, true}, false)
	assert.False(t, merged)
	assert.Equal(t, m, out)

	// Series the label was not stripped from are VM's own: left as they are.
	m = promql.Matrix{{Metric: entity, Points: run(1, 5, 1)}, {Metric: entity, Points: run(6, 9, 2)}, {Metric: other, Points: run(1, 2, 3)}}
	out, merged, _ = MergeMatrix(m, []bool{false, false, true}, false)
	assert.False(t, merged)
	assert.Equal(t, m, out)
}

func TestMergeVector(t *testing.T) {
	entity := labels.FromStrings("pod", "p1")
	other := labels.FromStrings("pod", "p2")
	v := promql.Vector{
		{Metric: entity, Point: promql.Point{T: 5, V: 30}},
		{Metric: other, Point: promql.Point{T: 5, V: 9}},
		{Metric: entity, Point: promql.Point{T: 5, V: 3}},
	}
	out, merged, collisions := MergeVector(v, []bool{false, false, true}, true)
	require.True(t, merged)
	assert.Equal(t, 0, collisions)
	assert.Equal(t, promql.Vector{
		{Metric: entity, Point: promql.Point{T: 5, V: 3}},
		{Metric: other, Point: promql.Point{T: 5, V: 9}},
	}, out)

	v = promql.Vector{
		{Metric: entity, Point: promql.Point{T: 5, V: 3}},
		{Metric: other, Point: promql.Point{T: 5, V: 9}},
	}
	out, merged, collisions = MergeVector(v, []bool{true, false}, true)
	assert.False(t, merged)
	assert.Equal(t, 0, collisions)
	assert.Equal(t, v, out)

	v = promql.Vector{
		{Metric: entity, Point: promql.Point{T: 5, V: 3}},
		{Metric: entity, Point: promql.Point{T: 5, V: 4}},
	}
	out, merged, collisions = MergeVector(v, []bool{true, true}, true)
	assert.False(t, merged)
	assert.Equal(t, 1, collisions)
	assert.Equal(t, v, out)
}

func TestWithoutSalt(t *testing.T) {
	assert.Equal(t, []string{"__name__", "namespace"}, WithoutSalt([]string{"__name__", Salt, "namespace"}))
	assert.Equal(t, []string{"pod"}, WithoutSalt([]string{"pod"}))
	assert.Empty(t, WithoutSalt(nil))
}

// BenchmarkRewrite rewrites the 37 oracle queries per op; parsing is outside the timer.
func BenchmarkRewrite(b *testing.B) {
	b.ReportAllocs()
	exprs := make([]parser.Expr, len(oracleQueries))
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j, c := range oracleQueries {
			e, err := parser.ParseExpr(c.q)
			if err != nil {
				b.Fatal(err)
			}
			exprs[j] = e
		}
		b.StartTimer()
		for _, e := range exprs {
			Rewrite(e, nil)
		}
	}
}

// histogram_quantile groups its buckets by every label but le: a bucket argument that can carry the label is summed
// without it first; one shown to be free of it is left alone.
func TestRewriteHistogramQuantile(t *testing.T) {
	for _, c := range []struct {
		in, want string
		wrapped  int
	}{
		{`histogram_quantile(0.5, h)`, `histogram_quantile(0.5, sum without (bk_salt) (h))`, 1},
		{`histogram_quantile(0.5, rate(h[5m]))`, `histogram_quantile(0.5, sum without (bk_salt) (rate(h[5m])))`, 1},
		{`histogram_quantile(0.5, sum by (le) (rate(h[5m])))`, `histogram_quantile(0.5, sum by (le) (rate(h[5m])))`, 0},
		{`histogram_quantile(0.5, sum without (target) (rate(h[5m])))`, `histogram_quantile(0.5, sum without (target, bk_salt) (rate(h[5m])))`, 0},
		{`histogram_quantile(0.5, h{le!="+Inf"} or sum by (target, le) (h{le="+Inf"}))`,
			`histogram_quantile(0.5, sum without (bk_salt) (h{le!="+Inf"} or ignoring (bk_salt) sum by (target, le) (h{le="+Inf"})))`, 1},
		{`histogram_quantile(0.5, sum by (le) (h) or sum by (le) (g))`, `histogram_quantile(0.5, sum by (le) (h) or ignoring (bk_salt) sum by (le) (g))`, 0},
		{`histogram_quantile(0.5, h * on (target) group_left g)`, `histogram_quantile(0.5, sum without (bk_salt) (h * on (target) group_left () g))`, 1},
		{`histogram_quantile(0.5, sum by (le) (h) * 2)`, `histogram_quantile(0.5, sum by (le) (h) * 2)`, 0},
		{`histogram_quantile(0.5, h / g)`, `histogram_quantile(0.5, h / ignoring (bk_salt) g)`, 0},
		{`histogram_quantile(0.5, h / on (target, le) g)`, `histogram_quantile(0.5, h / on (target, le) g)`, 0},
		{`histogram_quantile(0.5, h and g)`, `histogram_quantile(0.5, sum without (bk_salt) (h and ignoring (bk_salt) g))`, 1},
		{`histogram_quantile(0.5, sum by (le) (h) unless g)`, `histogram_quantile(0.5, sum by (le) (h) unless ignoring (bk_salt) g)`, 0},
		{`histogram_quantile(0.5, topk(3, h))`, `histogram_quantile(0.5, sum without (bk_salt) (topk(3, h)))`, 1},
		{`histogram_quantile(0.5, topk(3, sum by (le) (h)))`, `histogram_quantile(0.5, topk(3, sum by (le) (h)))`, 0},
		{`histogram_quantile(0.5, label_replace(sum by (le) (h), "a", "b", "", ""))`, `histogram_quantile(0.5, label_replace(sum by (le) (h), "a", "b", "", ""))`, 0},
		{`histogram_quantile(0.5, max_over_time(sum by (le) (h)[5m:1m]))`, `histogram_quantile(0.5, max_over_time(sum by (le) (h)[5m:1m]))`, 0},
		{`histogram_quantile(0.5, max_over_time(h[5m]))`, `histogram_quantile(0.5, sum without (bk_salt) (max_over_time(h[5m])))`, 1},
		{`histogram_quantile(0.5, absent(h))`, `histogram_quantile(0.5, absent(h))`, 0},
		{`histogram_quantile(0.5, absent(h{bk_salt="3"}))`, `histogram_quantile(0.5, sum without (bk_salt) (absent(h{bk_salt="3"})))`, 1},
		{`histogram_quantile(0.5, vector(1))`, `histogram_quantile(0.5, vector(1))`, 0},
		{`histogram_quantile(0.5, -h)`, `histogram_quantile(0.5, sum without (bk_salt) (-h))`, 1},
		{`histogram_quantile(0.5, (sum by (le) (h)))`, `histogram_quantile(0.5, (sum by (le) (h)))`, 0},
		{`histogram_quantile(0.5, g * on (target) group_right h)`, `histogram_quantile(0.5, sum without (bk_salt) (g * on (target) group_right () h))`, 1},
		{`histogram_quantile(0.5, sum by (le) (h) * on (le) group_left (x) g)`, `histogram_quantile(0.5, sum by (le) (h) * on (le) group_left (x) g)`, 0},
		{`histogram_quantile(scalar(sum(x)), h)`, `histogram_quantile(scalar(sum(x)), sum without (bk_salt) (h))`, 1},
		{`histogram_quantile(0.5, histogram_quantile(0.5, h))`, `histogram_quantile(0.5, histogram_quantile(0.5, sum without (bk_salt) (h)))`, 1},
	} {
		expr, err := parser.ParseExpr(c.in)
		require.NoError(t, err, c.in)
		got, res := Rewrite(expr, nil)
		assert.Equal(t, c.want, got.String(), c.in)
		assert.Equal(t, c.wrapped, res.HistogramWrapped, c.in)

		// Idempotent: a second rewrite changes nothing more.
		again, err := parser.ParseExpr(got.String())
		require.NoError(t, err)
		twice, res2 := Rewrite(again, nil)
		assert.Equal(t, c.want, twice.String(), "twice: %s", c.in)
		assert.Zero(t, res2.HistogramWrapped, "twice: %s", c.in)
	}

	// Explicit: left as written, nothing wrapped.
	expr, err := parser.ParseExpr(`histogram_quantile(0.5, sum by (le, bk_salt) (h))`)
	require.NoError(t, err)
	got, res := Rewrite(expr, nil)
	assert.Equal(t, `histogram_quantile(0.5, sum by (le, bk_salt) (h))`, got.String())
	assert.True(t, res.Explicit)
	assert.Zero(t, res.HistogramWrapped)
}

// Relabels: whatever can make the labels of different entities equal.
func TestRewriteRelabels(t *testing.T) {
	for _, c := range []struct {
		q        string
		relabels bool
	}{
		{`rate(a[5m])`, false},
		{`{__name__="a", pod="p"}`, false},
		{`rate({__name__=~"a|b"}[5m])`, true},
		{`{__name__!="a", pod="p"}`, true},
		{`{pod="p"}`, true},
		{`label_replace(a, "pod", "w", "", "")`, true},
		{`label_join(a, "x", "-", "pod")`, true},
		{`a * on (pod) group_left (node) b`, true},
		{`a * on (pod) group_left b`, false},
		{`sum by (pod) (a)`, false},
	} {
		expr, err := parser.ParseExpr(c.q)
		require.NoError(t, err, c.q)
		_, res := Rewrite(expr, nil)
		assert.Equal(t, c.relabels, res.Relabels, c.q)
	}
}

func TestSpansMetrics(t *testing.T) {
	assert.False(t, SpansMetrics(map[string]string{"a": `__name__="a_value", result_table_id="rt"`}))
	assert.True(t, SpansMetrics(map[string]string{"a": `__name__="a_value"`, "b": `result_table_id="rt", __name__=~"b_.*"`}))
	assert.True(t, SpansMetrics(map[string]string{"a": `__name__!~"x"`}))
	assert.True(t, SpansMetrics(map[string]string{"a": `__name__!="x"`}))
	assert.False(t, SpansMetrics(map[string]string{"a": `__name__="a_value", result_table_id="rt" or __name__="a_value", result_table_id="rt1"`}))
	assert.True(t, SpansMetrics(map[string]string{"a": `__name__="a_value", result_table_id="rt" or __name__="b_value", result_table_id="rt1"`}))
	assert.False(t, SpansMetrics(nil))
}

// Labels the expression may have made equal for different entities stay apart: the merge is only for one entity
// before and after the label started.
func TestMergeLeavesUnknownEntitiesApart(t *testing.T) {
	w := labels.FromStrings("pod", "w")
	m := promql.Matrix{
		{Metric: w, Points: []promql.Point{{T: 1, V: 1}}},
		{Metric: w, Points: []promql.Point{{T: 1, V: 2}}},
	}
	out, merged, collisions := MergeMatrix(m, []bool{false, true}, false)
	assert.False(t, merged)
	assert.Zero(t, collisions)
	assert.Equal(t, m, out)

	v := promql.Vector{{Metric: w, Point: promql.Point{T: 1, V: 1}}, {Metric: w, Point: promql.Point{T: 1, V: 2}}}
	outV, merged, _ := MergeVector(v, []bool{false, true}, false)
	assert.False(t, merged)
	assert.Equal(t, v, outV)

	// Two salted series colliding are still counted.
	_, _, collisions = MergeMatrix(promql.Matrix{{Metric: w}, {Metric: w}}, []bool{true, true}, false)
	assert.Equal(t, 1, collisions)
}

// Kept - the request decided Salt away or its expression uses it - the labels come sorted too and Salt stays: the sort
// only fixes the order the map gave at random.
func TestLabelsSortedWhenKept(t *testing.T) {
	m := map[string]string{"pod": "p1", Salt: "7", "namespace": "n", "a": "1", "z": "2"}
	for i := 0; i < 20; i++ {
		ls, stripped := Labels(m, true)
		assert.False(t, stripped)
		assert.Equal(t, labels.FromMap(m), ls)
	}
}
