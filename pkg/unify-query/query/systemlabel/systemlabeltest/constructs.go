// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package systemlabeltest lists the PromQL constructs the system label handling is checked against, for the tests of
// every query path: the function table of the parser, every aggregation with and without grouping, the binary
// operations with their matching modifiers, subqueries, offset and @. Only tests import it.
package systemlabeltest

import (
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// The placeholder metrics a construct is written over. A: container level (ns, pod, container), several series per
// pod. B: pod level (ns, pod, node), the same salt key as A. C: pod level too, from another source, so its salt differs
// from B's for the same pod. H: histogram buckets (target, le). G: another histogram with the same labels as H, from
// another source.
const (
	A = "A"
	B = "B"
	C = "C"
	H = "H"
	G = "G"
)

// Kind groups the constructs in the matrix.
type Kind string

const (
	Function    Kind = "function"
	Aggregation Kind = "aggregation"
	Binary      Kind = "binary"
	Modifier    Kind = "modifier"
	Histogram   Kind = "histogram"
	Relabel     Kind = "relabel"
	Explicit    Kind = "explicit"
)

// Construct is one expression of the matrix.
type Construct struct {
	// Name is the stable id used in test names and the matrix document.
	Name string
	Kind Kind
	// Expr is written over the placeholder metrics.
	Expr string
	// Func is the parser function the construct exercises, for the coverage check of the function table.
	Func string
}

// Expand writes the construct over real metric names: each placeholder selector gets the name given for it.
func (c Construct) Expand(names map[string]string) (string, error) {
	expr, err := parser.ParseExpr(c.Expr)
	if err != nil {
		return "", fmt.Errorf("%s: %w", c.Name, err)
	}
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		vs, ok := node.(*parser.VectorSelector)
		if !ok {
			return nil
		}
		name, ok := names[vs.Name]
		if !ok {
			return nil
		}
		vs.Name = name
		for i, m := range vs.LabelMatchers {
			if m.Name == labels.MetricName && m.Type == labels.MatchEqual {
				vs.LabelMatchers[i] = labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, name)
			}
		}
		return nil
	})
	return expr.String(), nil
}

// special writes the functions whose arguments the generic rule cannot: the label functions, the scalar parameters
// with a meaning, and histogram_quantile, which needs buckets.
var special = map[string][]string{
	"absent":             {`absent(A)`, `absent(nonexistent_metric)`},
	"absent_over_time":   {`absent_over_time(A[5m])`, `absent_over_time(nonexistent_metric[5m])`},
	"clamp":              {`clamp(A, 1, 10)`},
	"clamp_max":          {`clamp_max(A, 10)`},
	"clamp_min":          {`clamp_min(A, 1)`},
	"histogram_fraction": {`histogram_fraction(0, 1, A)`},
	"histogram_quantile": {`histogram_quantile(0.5, H)`, `histogram_quantile(0.5, rate(H[5m]))`},
	"holt_winters":       {`holt_winters(A[5m], 0.5, 0.5)`},
	"label_join":         {`label_join(A, "joined", "-", "pod", "container")`},
	"label_replace":      {`label_replace(A, "short", "$1", "pod", "(.*)")`},
	"predict_linear":     {`predict_linear(A[5m], 60)`},
	"quantile_over_time": {`quantile_over_time(0.5, A[5m])`},
	"round":              {`round(A)`, `round(A, 5)`},
	"scalar":             {`scalar(sum(B))`},
	"vector":             {`vector(1)`},
}

// functions writes every function of the parser's table: the special cases above, otherwise a vector argument is A, a
// range argument A[5m] and a scalar 1. Functions whose arguments are all optional get the call without them too.
func functions() []Construct {
	names := make([]string, 0, len(parser.Functions))
	for name := range parser.Functions {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []Construct
	for _, name := range names {
		f := parser.Functions[name]
		exprs := special[name]
		if exprs == nil {
			args := make([]string, 0, len(f.ArgTypes))
			for _, t := range f.ArgTypes {
				switch t {
				case parser.ValueTypeVector:
					args = append(args, A)
				case parser.ValueTypeMatrix:
					args = append(args, A+"[5m]")
				case parser.ValueTypeScalar:
					args = append(args, "1")
				case parser.ValueTypeString:
					args = append(args, `"x"`)
				}
			}
			// Variadic -1 or a count: the trailing arguments are optional. An optional only argument is called both ways.
			if f.Variadic != 0 && len(f.ArgTypes) == 1 {
				exprs = append(exprs, name+"()")
			}
			exprs = append(exprs, name+"("+strings.Join(args, ", ")+")")
		}
		for i, e := range exprs {
			id := "fn/" + name
			if len(exprs) > 1 {
				id = fmt.Sprintf("%s#%d", id, i+1)
			}
			out = append(out, Construct{Name: id, Kind: Function, Expr: e, Func: name})
		}
	}
	return out
}

func aggregations() []Construct {
	type op struct{ name, param string }
	ops := []op{{"sum", ""}, {"avg", ""}, {"count", ""}, {"min", ""}, {"max", ""}, {"group", ""}, {"stddev", ""},
		{"stdvar", ""}, {"topk", "2, "}, {"bottomk", "2, "}, {"count_values", `"value", `}, {"quantile", "0.5, "}}
	groupings := []struct{ id, text string }{{"none", ""}, {"by", " by (pod)"}, {"without", " without (container)"}}
	var out []Construct
	for _, o := range ops {
		for _, g := range groupings {
			out = append(out, Construct{
				Name: "agg/" + o.name + "/" + g.id,
				Kind: Aggregation,
				Expr: fmt.Sprintf("%s%s (%s%s)", o.name, g.text, o.param, A),
			})
		}
	}
	return out
}

func binaries() []Construct {
	var out []Construct
	add := func(id, expr string) { out = append(out, Construct{Name: "bin/" + id, Kind: Binary, Expr: expr}) }
	for _, op := range []string{"+", "-", "*", "/", "%", "^", "atan2"} {
		add("arith/"+op, fmt.Sprintf("B %s C", op))
	}
	for _, op := range []string{"==", "!=", ">", "<", ">=", "<="} {
		add("cmp/"+op, fmt.Sprintf("B %s C", op))
		add("cmp-bool/"+op, fmt.Sprintf("B %s bool C", op))
	}
	for _, op := range []string{"and", "or", "unless"} {
		add("set/"+op, fmt.Sprintf("B %s C", op))
		add("set-on/"+op, fmt.Sprintf("B %s on (pod) C", op))
		add("set-ignoring/"+op, fmt.Sprintf("B %s ignoring (node) C", op))
	}
	add("match/on", "B / on (ns, pod) C")
	add("match/ignoring", "B / ignoring (node) C")
	add("group_left/on", "A * on (ns, pod) group_left B")
	add("group_left/on-include", "A * on (ns, pod) group_left (node) B")
	add("group_left/ignoring", "A * ignoring (container) group_left sum without (node) (B)")
	add("group_right/on", "B * on (ns, pod) group_right A")
	add("group_right/on-include", "B * on (ns, pod) group_right (node) A")
	add("scalar/vector-scalar", "A * 2")
	add("scalar/scalar-vector", "2 - A")
	add("scalar/filter", "A > 1")
	add("scalar/bool", "A > bool 1")
	add("scalar/scalar-fn", "scalar(sum(B)) * A")
	add("scalar/scalar-scalar", "1 + 2")
	// A side without labels: VM takes it as a scalar, which the embedded engine does not.
	add("label-free/vector", "vector(1) + A")
	add("label-free/sum", "A / sum(B)")
	add("unary/minus", "-A")
	add("aggregated/one-side", "B / ignoring (node) sum without (node) (C)")
	return out
}

func modifiers() []Construct {
	var out []Construct
	add := func(id, expr string) { out = append(out, Construct{Name: "mod/" + id, Kind: Modifier, Expr: expr}) }
	add("subquery", "max_over_time(A[10m:1m])")
	add("subquery-rate", "max_over_time(rate(A[5m])[10m:1m])")
	add("subquery-aggregated", "max_over_time(sum without (container) (A)[10m:1m])")
	add("offset", "A offset 5m")
	add("offset-range", "rate(A[5m] offset 5m)")
	add("at-end", "A @ end()")
	add("at-start-range", "rate(A[5m] @ start())")
	return out
}

func histograms() []Construct {
	var out []Construct
	add := func(id, expr string) { out = append(out, Construct{Name: "hist/" + id, Kind: Histogram, Expr: expr}) }
	add("by-le", "histogram_quantile(0.5, sum by (le) (rate(H[5m])))")
	add("without-target", "histogram_quantile(0.5, sum without (target) (rate(H[5m])))")
	// The review's case: the finite buckets as they are, the +Inf bucket aggregated, put together with or.
	add("mixed-or", `histogram_quantile(0.5, H{le!="+Inf"} or sum by (target, le) (H{le="+Inf"}))`)
	add("mixed-or-rate", `histogram_quantile(0.5, rate(H{le!="+Inf"}[5m]) or sum by (target, le) (rate(H{le="+Inf"}[5m])))`)
	add("group_left", "histogram_quantile(0.5, H * on (target) group_left sum by (target) (H))")
	add("topk", "histogram_quantile(0.5, topk(10, H))")
	// Two metrics' buckets with the same labels: or keeps the first's.
	add("or-two-metrics", "histogram_quantile(0.5, H or G)")
	return out
}

func relabels() []Construct {
	var out []Construct
	add := func(id, expr string) { out = append(out, Construct{Name: "relabel/" + id, Kind: Relabel, Expr: expr}) }
	// Every pod folded into one name: series of different pods meet once the salt is stripped.
	add("fold-pods", `label_replace(B, "pod", "w", "", "")`)
	add("fold-pods-aggregated", `sum without (node) (label_replace(B, "pod", "w", "", ""))`)
	return out
}

func explicit() []Construct {
	var out []Construct
	add := func(id, expr string) {
		out = append(out, Construct{Name: "explicit/" + id, Kind: Explicit, Expr: expr})
	}
	add("by", "sum by (bk_salt) (A)")
	add("on", "B / on (ns, pod, bk_salt) C")
	add("label_replace", `label_replace(A, "s", "$1", "bk_salt", "(.*)")`)
	return out
}

// Constructs is the whole list, in a fixed order.
func Constructs() []Construct {
	var out []Construct
	for _, part := range [][]Construct{functions(), aggregations(), binaries(), modifiers(), histograms(), relabels(), explicit()} {
		out = append(out, part...)
	}
	return out
}
