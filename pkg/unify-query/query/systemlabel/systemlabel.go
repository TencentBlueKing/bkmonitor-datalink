// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package systemlabel hides the system label Salt from queries that do not ask for it.
//
// The ingestion pipeline adds Salt to metric series: a bucket number derived from a subset of the series' own labels
// (its salt key), so a series keeps one Salt value and the series count does not change. Salt only changes a query's
// result where the query groups or matches on "all labels except some": there Salt becomes one more dimension, so a
// group splits or two operands stop matching. histogram_quantile is the third such place: it groups its buckets by all
// labels except le, so a vector mixing salted and unsalted buckets of one histogram splits it. Rewrite closes those
// places on the expression; the result paths strip Salt from the series they return. On data without Salt both are
// identities, so neither depends on whether an environment writes Salt yet. Where the package cannot tell that two
// series are one entity, it joins only the two halves the switch can cut one entity into, where they do not overlap in
// time, rather than guess.
package systemlabel

import (
	"slices"
	"sort"
	"strings"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// Salt is the label the ingestion pipeline writes for bucketed consumption and sliced queries.
const Salt = "bk_salt"

// Result tells what Rewrite did to one expression.
type Result struct {
	// Explicit is set when the expression itself groups, matches or relabels on Salt. Such an expression is left as
	// written and its result keeps Salt.
	Explicit bool
	// Off is set when the switch was off: the expression is left as written, so its result keeps Salt even if the
	// switch is turned on before the result comes back.
	Off bool
	// WithoutAdded counts the without groupings Salt was added to.
	WithoutAdded int
	// IgnoringAdded counts the vector matchings Salt was added to as an ignored label.
	IgnoringAdded int
	// HistogramWrapped counts the histogram_quantile arguments wrapped in sum without (Salt): arguments the rewrite
	// cannot show to be free of Salt.
	HistogramWrapped int
	// Relabels is set when the expression can make the labels of two different entities equal: label_replace,
	// label_join, group_left/group_right carrying labels over from the other side, or a selector that does not name a
	// single metric (two metrics meet once a function drops the name). Series with equal labels once Salt is stripped
	// are then not known to be one entity, so the result paths only join a lone unsalted and salted pair that do not
	// overlap in time, the switch's two halves of one entity (MergeMatrix).
	Relabels bool
}

// Rewrite adds Salt to every without grouping and to the ignored labels of every vector-to-vector binary operation that
// does not match with on(...), except an unmodified arithmetic or comparison with a side free of labels (labelsWithin),
// and wraps the bucket argument of histogram_quantile in sum without (Salt) unless it is free of Salt already
// (saltFree). conditions maps a reference to the VM filter condition the gateway puts in its place
// (VmExpand.MetricFilterCondition); nil reads the expression as written. It changes expr in place and returns it. An
// expression that uses Salt itself (see Explicit) is returned unchanged. Rewriting twice gives the same expression as
// rewriting once. With the switch off (Enabled) the expression is returned untouched with only Result.Off set.
func Rewrite(expr parser.Expr, conditions map[string]string) (parser.Expr, Result) {
	var res Result
	if !Enabled() {
		res.Off = true
		return expr, res
	}
	if expr == nil {
		return expr, res
	}
	if usesSalt(expr) {
		res.Explicit = true
		return expr, res
	}
	var histograms []*parser.Call
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.VectorSelector:
			if !namesOneMetric(n) {
				res.Relabels = true
			}
		case *parser.AggregateExpr:
			if n.Without && !slices.Contains(n.Grouping, Salt) {
				// Clip: the structured entry hands its Dimensions slice over as Grouping (structured/method.go), so
				// the backing array can belong to the caller; never write past its length. Slices the parser builds
				// are not shared.
				n.Grouping = append(slices.Clip(n.Grouping), Salt)
				res.WithoutAdded++
			}
		case *parser.Call:
			if n.Func != nil && (n.Func.Name == "label_replace" || n.Func.Name == "label_join") {
				res.Relabels = true
			}
			if n.Func != nil && n.Func.Name == "histogram_quantile" && len(n.Args) == 2 {
				histograms = append(histograms, n)
			}
		case *parser.BinaryExpr:
			if n.VectorMatching != nil && len(n.VectorMatching.Include) > 0 {
				res.Relabels = true
			}
			if n.LHS == nil || n.RHS == nil || n.LHS.Type() != parser.ValueTypeVector || n.RHS.Type() != parser.ValueTypeVector {
				return nil
			}
			if n.VectorMatching == nil {
				card := parser.CardOneToOne
				if n.Op.IsSetOperator() {
					card = parser.CardManyToMany
				}
				n.VectorMatching = &parser.VectorMatching{Card: card}
			}
			// VM takes a side without labels as a scalar in arithmetic and comparisons, but only when the operation
			// has no on/ignoring/group modifier (app/vmselect/promql/binary_op.go, adjustBinaryOpTags): adding
			// ignoring there would make a / sum(b) match nothing. Set operators (many-to-many) and modified operations
			// have no such path, so they get Salt as usual.
			if unmodified(n.VectorMatching) && (labelsWithin(n.LHS, conditions) || labelsWithin(n.RHS, conditions)) {
				return nil
			}
			if n.VectorMatching.On || slices.Contains(n.VectorMatching.MatchingLabels, Salt) {
				return nil
			}
			n.VectorMatching.MatchingLabels = append(slices.Clip(n.VectorMatching.MatchingLabels), Salt)
			res.IgnoringAdded++
		}
		return nil
	})
	// After the walk: saltFree reads the without groupings and ignored labels the walk has just added. Innermost first
	// (the walk lists a call before the calls inside it), so an outer call sees its inner one already wrapped.
	for i := len(histograms) - 1; i >= 0; i-- {
		call := histograms[i]
		if saltFree(call.Args[1]) {
			continue
		}
		call.Args[1] = &parser.AggregateExpr{Op: parser.SUM, Expr: call.Args[1], Grouping: []string{Salt}, Without: true}
		res.HistogramWrapped++
	}
	return expr, res
}

// namesOneMetric reports whether a selector names exactly one metric: by name or by an equality on __name__.
func namesOneMetric(vs *parser.VectorSelector) bool {
	if vs.Name != "" {
		return true
	}
	for _, m := range vs.LabelMatchers {
		if m.Name == labels.MetricName && m.Type == labels.MatchEqual {
			return true
		}
	}
	return false
}

// unmodified reports whether a one-to-one vector matching is written without on, ignoring or group_left/group_right:
// the parser gives a plain a / b such a matching with no labels.
func unmodified(m *parser.VectorMatching) bool {
	return !m.On && len(m.MatchingLabels) == 0 && len(m.Include) == 0 && m.Card == parser.CardOneToOne
}

// labelsWithin reports whether every label of the expression's result is one of names; with no names, whether the
// result has no labels at all. It answers false whenever it cannot tell, so a side that only turns out label-free at
// run time (without listing all its labels, label_replace emptying them) still gets ignoring and loses VM's scalar
// path. conditions is Rewrite's.
func labelsWithin(e parser.Expr, conditions map[string]string, names ...string) bool {
	switch n := e.(type) {
	case *parser.ParenExpr:
		return labelsWithin(n.Expr, conditions, names...)
	case *parser.UnaryExpr:
		return labelsWithin(n.Expr, conditions, names...)
	case *parser.StepInvariantExpr:
		return labelsWithin(n.Expr, conditions, names...)
	case *parser.SubqueryExpr:
		return labelsWithin(n.Expr, conditions, names...)
	case *parser.AggregateExpr:
		switch n.Op {
		case parser.TOPK, parser.BOTTOMK:
			return labelsWithin(n.Expr, conditions, names...)
		case parser.COUNT_VALUES:
			return false
		}
		if n.Without {
			return false
		}
		for _, g := range n.Grouping {
			if !slices.Contains(names, g) {
				return false
			}
		}
		return true
	case *parser.BinaryExpr:
		// Whatever the matching, the result's labels come from the two sides.
		return (n.LHS.Type() != parser.ValueTypeVector || labelsWithin(n.LHS, conditions, names...)) &&
			(n.RHS.Type() != parser.ValueTypeVector || labelsWithin(n.RHS, conditions, names...))
	case *parser.Call:
		if n.Func == nil {
			return false
		}
		switch n.Func.Name {
		case "vector":
			return true
		case "histogram_quantile":
			return len(n.Args) == 2 && labelsWithin(n.Args[1], conditions, append(slices.Clip(names), labels.BucketLabel)...)
		case "absent", "absent_over_time":
			got, ok := absentLabels(n, conditions)
			if !ok {
				return false
			}
			for _, name := range got {
				if !slices.Contains(names, name) {
					return false
				}
			}
			return true
		case "label_replace", "label_join":
			return false
		}
		// Every other function keeps (a subset of) its argument's labels.
		for _, arg := range n.Args {
			switch arg.Type() {
			case parser.ValueTypeVector, parser.ValueTypeMatrix:
				if !labelsWithin(arg, conditions, names...) {
					return false
				}
			}
		}
		return true
	}
	return false
}

// absentLabels returns the labels VM gives the result of absent or absent_over_time (getAbsentTimeseries): the equality
// filters, other than on the name, of a lone selector argument, read on the condition the gateway puts in place of a
// reference when conditions has one. VM takes absent(x offset d), absent(x @ t) and a subquery argument as no selector,
// and a condition of several alternatives (joined by or) as no filters; those results have no labels. ok is false when
// the condition does not parse.
func absentLabels(call *parser.Call, conditions map[string]string) (names []string, ok bool) {
	if len(call.Args) != 1 {
		return nil, false
	}
	arg := call.Args[0]
	for {
		p, isParen := arg.(*parser.ParenExpr)
		if !isParen {
			break
		}
		arg = p.Expr
	}
	var vs *parser.VectorSelector
	switch n := arg.(type) {
	case *parser.VectorSelector:
		if call.Func.Name == "absent" && n.OriginalOffset == 0 && n.Timestamp == nil && n.StartOrEnd == 0 {
			vs = n
		}
	case *parser.MatrixSelector:
		if call.Func.Name == "absent_over_time" {
			vs, _ = n.VectorSelector.(*parser.VectorSelector)
		}
	}
	if vs == nil {
		return nil, true
	}
	if c := conditions[referenceName(vs)]; c != "" {
		e, err := metricsql.Parse("{" + c + "}")
		me, isSelector := e.(*metricsql.MetricExpr)
		if err != nil || !isSelector {
			return nil, false
		}
		if len(me.LabelFilterss) != 1 {
			return nil, true
		}
		for _, f := range me.LabelFilterss[0] {
			if f.Label != labels.MetricName && !f.IsRegexp && !f.IsNegative {
				names = append(names, f.Label)
			}
		}
		return names, true
	}
	for _, m := range vs.LabelMatchers {
		if m.Name != labels.MetricName && m.Type == labels.MatchEqual {
			names = append(names, m.Name)
		}
	}
	return names, true
}

// referenceName is the reference a selector stands for, resolved as ToVmExpandForExpression does: its name, or the
// value of an equality or regular-expression match on __name__ (Query.IsRegexp).
func referenceName(vs *parser.VectorSelector) string {
	if vs.Name != "" {
		return vs.Name
	}
	for _, m := range vs.LabelMatchers {
		if m.Name == labels.MetricName && (m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp) {
			return m.Value
		}
	}
	return ""
}

// saltFree reports whether no series of the expression's result can carry Salt, read on the rewritten expression. It
// answers false whenever it cannot tell: a false only costs histogram_quantile an aggregation that is an identity on
// data without Salt.
func saltFree(e parser.Expr) bool {
	switch n := e.(type) {
	case *parser.NumberLiteral, *parser.StringLiteral:
		return true
	case *parser.ParenExpr:
		return saltFree(n.Expr)
	case *parser.UnaryExpr:
		return saltFree(n.Expr)
	case *parser.StepInvariantExpr:
		return saltFree(n.Expr)
	case *parser.SubqueryExpr:
		return saltFree(n.Expr)
	case *parser.AggregateExpr:
		switch n.Op {
		case parser.TOPK, parser.BOTTOMK:
			// They pick series and keep the input's labels.
			return saltFree(n.Expr)
		}
		if n.Without {
			return slices.Contains(n.Grouping, Salt)
		}
		return !slices.Contains(n.Grouping, Salt)
	case *parser.BinaryExpr:
		lv, rv := n.LHS.Type() == parser.ValueTypeVector, n.RHS.Type() == parser.ValueTypeVector
		switch {
		case !lv && !rv:
			return true
		case !rv:
			return saltFree(n.LHS)
		case !lv:
			return saltFree(n.RHS)
		}
		m := n.VectorMatching
		if m == nil {
			return false
		}
		switch n.Op {
		case parser.LAND, parser.LUNLESS:
			return saltFree(n.LHS)
		case parser.LOR:
			return saltFree(n.LHS) && saltFree(n.RHS)
		}
		switch m.Card {
		case parser.CardOneToOne:
			// The result keeps only the on labels, or drops the ignored ones. Without Salt ignored, one side is free of
			// labels (Rewrite) and VM gives the result the other side's labels.
			if m.On {
				return !slices.Contains(m.MatchingLabels, Salt)
			}
			return slices.Contains(m.MatchingLabels, Salt) || (saltFree(n.LHS) && saltFree(n.RHS))
		case parser.CardManyToOne:
			return saltFree(n.LHS) && !slices.Contains(m.Include, Salt)
		case parser.CardOneToMany:
			return saltFree(n.RHS) && !slices.Contains(m.Include, Salt)
		}
		return false
	case *parser.Call:
		if n.Func == nil {
			return false
		}
		switch n.Func.Name {
		case "absent", "absent_over_time":
			// The result's labels are the selector's equality matchers.
			for _, arg := range n.Args {
				found := false
				parser.Inspect(arg, func(node parser.Node, _ []parser.Node) error {
					if vs, ok := node.(*parser.VectorSelector); ok {
						for _, m := range vs.LabelMatchers {
							if m.Name == Salt {
								found = true
							}
						}
					}
					return nil
				})
				if found {
					return false
				}
			}
			return true
		}
		for _, arg := range n.Args {
			switch arg.Type() {
			case parser.ValueTypeVector, parser.ValueTypeMatrix:
				if !saltFree(arg) {
					return false
				}
			}
		}
		return true
	}
	return false
}

// usesSalt reports whether the expression puts Salt into its output on purpose: grouping by it, matching on it, carrying
// it over in group_left/group_right, naming it in count_values, or reading or writing it in label_replace/label_join.
// Excluding Salt (without, ignoring) is not a use: the output loses Salt either way.
func usesSalt(expr parser.Expr) bool {
	found := false
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if found {
			return nil
		}
		switch n := node.(type) {
		case *parser.AggregateExpr:
			if !n.Without && slices.Contains(n.Grouping, Salt) {
				found = true
			}
			if n.Op == parser.COUNT_VALUES && stringArg(n.Param) == Salt {
				found = true
			}
		case *parser.BinaryExpr:
			if m := n.VectorMatching; m != nil {
				if (m.On && slices.Contains(m.MatchingLabels, Salt)) || slices.Contains(m.Include, Salt) {
					found = true
				}
			}
		case *parser.Call:
			if n.Func == nil {
				return nil
			}
			// label_replace(v, dst, replacement, src, regex) and label_join(v, dst, separator, src...): the label
			// arguments are dst and the sources, not the replacement or separator texts.
			var names parser.Expressions
			switch n.Func.Name {
			case "label_replace":
				if len(n.Args) == 5 {
					names = parser.Expressions{n.Args[1], n.Args[3]}
				}
			case "label_join":
				if len(n.Args) >= 3 {
					names = append(parser.Expressions{n.Args[1]}, n.Args[3:]...)
				}
			}
			for _, arg := range names {
				if stringArg(arg) == Salt {
					found = true
				}
			}
		}
		return nil
	})
	return found
}

func stringArg(e parser.Node) string {
	for {
		p, ok := e.(*parser.ParenExpr)
		if !ok {
			break
		}
		e = p.Expr
	}
	if s, ok := e.(*parser.StringLiteral); ok {
		return s.Val
	}
	return ""
}

// Labels builds sorted labels from a series' label map. With the switch on and keep unset, Salt is left out and
// stripped reports whether the map had it. Off, every label is kept; the sort only fixes the order, which the map gave
// at random before.
func Labels(m map[string]string, keep bool) (ls labels.Labels, stripped bool) {
	strip := Enabled() && !keep
	ls = make(labels.Labels, 0, len(m))
	for name, value := range m {
		if strip && name == Salt {
			stripped = true
			continue
		}
		ls = append(ls, labels.Label{Name: name, Value: value})
	}
	sort.Sort(ls)
	return ls, stripped
}

// MergeMatrix merges a series that had the label with one that did not and has the same labels once it is stripped:
// the same entity before and after the label started being written. salted[i] tells whether matrix[i] had the label.
// The merged series has the union of the timestamps; at a timestamp both have, the salted one wins. With sameEntity
// unset (Result.Relabels) equal labels do not show one entity, and this pairing is skipped. Series still sharing labels
// with a salted one are then joined where they do not overlap in time, by the rule VM joins series with equal labels
// (joinNonOverlapping): that rejoins one entity cut in two by a change of salt key, and keeps series that run side by
// side apart (an expression that split on the label without saying so: merging would pick one group's numbers
// silently). With sameEntity unset only a lone unsalted and salted pair is joined that way, the two halves the switch
// cuts one entity into: two salted series can be two entities one after the other that the expression gave one name
// (a rolling update folded into its workload), and they stay apart. Series with distinct labels are untouched,
// including entities whose rows never get the label. The order of first appearance is kept; merged reports whether
// anything was merged. collisions counts
// the salted series whose labels equal an earlier salted series' once stripped (k-1 for k such series). The label is
// derived from the series' own dimensions, so unless the expression rewrote labels (Result.Relabels: label_replace,
// label_join, group_left/group_right include) this is a defect where the label is written, or a change of salt key;
// the caller reports the two cases apart.
func MergeMatrix(matrix promql.Matrix, salted []bool, sameEntity bool) (out promql.Matrix, merged bool, collisions int) {
	groups, collisions := pairUp(len(matrix), func(i int) labels.Labels { return matrix[i].Metric }, salted)
	if sameEntity && len(groups) < len(matrix) {
		paired := make(promql.Matrix, 0, len(groups))
		pairedSalted := make([]bool, 0, len(groups))
		for _, g := range groups {
			paired = append(paired, mergeSeries(matrix, g, salted))
			pairedSalted = append(pairedSalted, slices.ContainsFunc(g, func(i int) bool { return salted[i] }))
		}
		matrix, salted, merged = paired, pairedSalted, true
	}
	matrix, joined := joinNonOverlapping(matrix, salted, sameEntity)
	return matrix, merged || joined, collisions
}

// joinNonOverlapping joins series with equal labels, at least one of them salted, the way VM joins series that end up
// with equal labels (app/vmselect/promql/binary_op.go, mergeNonOverlappingTimeseries): a series joins only if it
// shares at most two timestamps with the ones joined so far (staleness adds a few at a series' end) and they are not
// both two points or fewer (an instant result cannot show it; counted on the returned points, so this joins less often
// than VM, which counts the steps of the range). The unsalted series go first, the label being only ever started, and
// the salted ones by their last timestamp: at a shared timestamp a salted series wins over an unsalted one and a later
// one over an earlier one. A series that cannot join stays as it is. With sameEntity unset only groups of one unsalted
// and one salted series are joined (see MergeMatrix).
func joinNonOverlapping(matrix promql.Matrix, salted []bool, sameEntity bool) (promql.Matrix, bool) {
	groups := make([][]int, 0, len(matrix))
	byHash := make(map[uint64][]int, len(matrix))
	for i, s := range matrix {
		h := s.Metric.Hash()
		gi := slices.IndexFunc(byHash[h], func(gi int) bool { return labels.Equal(matrix[groups[gi][0]].Metric, s.Metric) })
		if gi < 0 {
			byHash[h] = append(byHash[h], len(groups))
			groups = append(groups, []int{i})
			continue
		}
		groups[byHash[h][gi]] = append(groups[byHash[h][gi]], i)
	}
	if len(groups) == len(matrix) {
		return matrix, false
	}
	last := func(i int) int64 {
		if ps := matrix[i].Points; len(ps) > 0 {
			return ps[len(ps)-1].T
		}
		return 0
	}
	into := make(map[int][]int, len(groups)) // first index of a joined set -> the indexes joined into it
	for _, g := range groups {
		if len(g) == 1 || !slices.ContainsFunc(g, func(i int) bool { return salted[i] }) {
			continue
		}
		if !sameEntity && (len(g) != 2 || salted[g[0]] == salted[g[1]]) {
			continue
		}
		g = slices.Clone(g)
		sort.SliceStable(g, func(a, b int) bool {
			if salted[g[a]] != salted[g[b]] {
				return !salted[g[a]]
			}
			return last(g[a]) < last(g[b])
		})
		set, seen := g[:1], make(map[int64]bool, len(matrix[g[0]].Points))
		for _, p := range matrix[g[0]].Points {
			seen[p.T] = true
		}
		for _, i := range g[1:] {
			shared := 0
			for _, p := range matrix[i].Points {
				if seen[p.T] {
					shared++
				}
			}
			if shared > 2 || (len(matrix[i].Points) <= 2 && len(seen) <= 2) {
				continue
			}
			set = append(set, i)
			for _, p := range matrix[i].Points {
				seen[p.T] = true
			}
		}
		if len(set) > 1 {
			into[slices.Min(set)] = set
		}
	}
	if len(into) == 0 {
		return matrix, false
	}
	joined := make(map[int]bool)
	for _, set := range into {
		for _, i := range set {
			joined[i] = true
		}
	}
	out := make(promql.Matrix, 0, len(matrix))
	for i, s := range matrix {
		if set, ok := into[i]; ok {
			out = append(out, mergeSeries(matrix, set, nil))
		} else if !joined[i] {
			out = append(out, s)
		}
	}
	return out, true
}

// mergeSeries puts the series g together under the first one's labels: the union of their timestamps, where a later
// series in g wins a shared timestamp; with salted given, a salted series wins over an unsalted one.
func mergeSeries(matrix promql.Matrix, g []int, salted []bool) promql.Series {
	if len(g) == 1 {
		return matrix[g[0]]
	}
	order := slices.Clone(g)
	if salted != nil {
		sort.SliceStable(order, func(a, b int) bool { return !salted[order[a]] && salted[order[b]] })
	}
	points := make(map[int64]promql.Point)
	for _, i := range order {
		for _, p := range matrix[i].Points {
			points[p.T] = p
		}
	}
	ps := make([]promql.Point, 0, len(points))
	for _, p := range points {
		ps = append(ps, p)
	}
	sort.Slice(ps, func(a, b int) bool { return ps[a].T < ps[b].T })
	return promql.Series{Metric: matrix[slices.Min(g)].Metric, Points: ps}
}

// MergeVector is MergeMatrix for an instant result: of an unsalted and a salted sample with the same labels, the salted
// one is kept. collisions and sameEntity are as in MergeMatrix.
func MergeVector(vector promql.Vector, salted []bool, sameEntity bool) (out promql.Vector, merged bool, collisions int) {
	groups, collisions := pairUp(len(vector), func(i int) labels.Labels { return vector[i].Metric }, salted)
	if !sameEntity || len(groups) == len(vector) {
		return vector, false, collisions
	}
	out = make(promql.Vector, 0, len(groups))
	for _, g := range groups {
		keep := g[0]
		if len(g) == 2 && salted[g[1]] {
			keep = g[1]
		}
		out = append(out, vector[keep])
	}
	return out, true, collisions
}

// pairUp groups indexes 0..n-1 in order of first appearance: an index joins an earlier group with the same labels that
// holds one index of the other kind (salted or not) and nothing else; otherwise it starts its own group. collisions
// counts the salted indexes whose labels equal an earlier salted index's.
func pairUp(n int, labelsOf func(int) labels.Labels, salted []bool) (groups [][]int, collisions int) {
	byHash := make(map[uint64][]int, n)
	saltedByHash := make(map[uint64][]int, n)
	groups = make([][]int, 0, n)
	for i := 0; i < n; i++ {
		ls := labelsOf(i)
		h := ls.Hash()
		if salted[i] {
			for _, j := range saltedByHash[h] {
				if labels.Equal(labelsOf(j), ls) {
					collisions++
					break
				}
			}
			saltedByHash[h] = append(saltedByHash[h], i)
		}
		joined := false
		for _, gi := range byHash[h] {
			g := groups[gi]
			if len(g) == 1 && salted[g[0]] != salted[i] && labels.Equal(labelsOf(g[0]), ls) {
				groups[gi] = append(g, i)
				joined = true
				break
			}
		}
		if !joined {
			byHash[h] = append(byHash[h], len(groups))
			groups = append(groups, []int{i})
		}
	}
	return groups, collisions
}

// WithoutSalt drops Salt from a list of label names.
func WithoutSalt(names []string) []string {
	if !Enabled() {
		return names
	}
	return slices.DeleteFunc(names, func(name string) bool { return name == Salt })
}

// SpansMetrics reports whether a VM metric filter condition can select more than one metric: a regular expression or a
// negative match on the metric name, or alternatives (joined by or, one per table) naming different metrics. Such a
// reference makes Result.Relabels true, as a selector without a single metric name does.
func SpansMetrics(conditions map[string]string) bool {
	for _, c := range conditions {
		if strings.Contains(c, labels.MetricName+"=~") || strings.Contains(c, labels.MetricName+"!~") ||
			strings.Contains(c, labels.MetricName+"!=") {
			return true
		}
		var name string
		for i, part := range strings.Split(c, labels.MetricName+`="`)[1:] {
			part, _, _ = strings.Cut(part, `"`)
			if i > 0 && part != name {
				return true
			}
			name = part
		}
	}
	return false
}

// Hidden tells whether a series listing leaves the label name out: Salt, unless the request names it. Always false with
// the switch off.
func Hidden(name string, named bool) bool {
	return Enabled() && name == Salt && !named
}
