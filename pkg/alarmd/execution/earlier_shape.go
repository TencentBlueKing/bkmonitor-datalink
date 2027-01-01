// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// ElasticsearchGroupCap is the groups Elasticsearch is asked for at most at
// one level of a grouping (unify-query's EsMaxSize): the ones past it are not
// answered, and nothing says so.
const ElasticsearchGroupCap = 10000

// EarlierShape is what asking a query from earlier than its own range does
// to its answer, beside the points it adds.
type EarlierShape struct {
	// GroupCap is the groups past which the source leaves some out without
	// saying so, zero for a source that does not: asked for a longer range,
	// it holds the groups of all of it to the same number.
	GroupCap uint64
	// ZeroFilledGroups says a group with a point anywhere in the range is
	// answered with zeros everywhere else in it: one of zeros alone in a
	// round's own range is not in that round's own answer.
	ZeroFilledGroups bool
}

// ShapeAskedFromEarlier is a query's EarlierShape, and false for a query
// whose answer over its own range changes when it is asked from earlier: a
// PromQL expression that reads the range's ends or the time it is run at; and
// a query of an Elasticsearch source that is not one selection aggregated
// once, whose groups an answer does not say the number of. A query with named
// outputs is not either: its other outputs are not split.
func ShapeAskedFromEarlier(facts QueryPlanFacts) (EarlierShape, bool) {
	if facts.Provider == ProviderRealtime || facts.NamedOutputs != nil {
		return EarlierShape{}, false
	}
	if facts.PromQL != nil {
		return promQLAskedFromEarlier(facts.PromQL.Expression)
	}
	if !readsElasticsearch(facts) {
		return EarlierShape{}, true
	}
	if len(facts.QueryList) != 1 {
		return EarlierShape{}, false
	}
	clause := facts.QueryList[0]
	if facts.MetricMerge != "" && facts.MetricMerge != clause.ReferenceName || len(clause.Functions) > 1 {
		return EarlierShape{}, false
	}
	grouped := len(clause.Dimensions) > 0
	for _, function := range append(slices.Clone(clause.Functions), clause.TimeAggregation) {
		if function.Without || function.Subquery {
			return EarlierShape{}, false
		}
		grouped = grouped || len(function.Dimensions) > 0
	}
	method := clause.TimeAggregation.Method
	if method == "" && len(clause.Functions) == 1 {
		method = clause.Functions[0].Method
	}
	return elasticsearchShape(grouped, method), true
}

// ReadsQueryTime is whether a query's answer is of the time it is run at, not
// of its range: asked again it answers another question.
func ReadsQueryTime(facts QueryPlanFacts) bool {
	return facts.PromQL != nil && promQLNow.MatchString(promQLLiteral.ReplaceAllString(facts.PromQL.Expression, ""))
}

// elasticsearchShape is the shape of one selection of an Elasticsearch
// source aggregated once by method.
func elasticsearchShape(grouped bool, method string) EarlierShape {
	if !grouped {
		return EarlierShape{}
	}
	// A bucket of no document has no least, most or mean, and is not
	// answered; any other aggregation of none is a zero.
	unfilled := slices.Contains([]string{"min", "max", "avg", "mean"}, strings.TrimSuffix(method, "_over_time"))
	return EarlierShape{GroupCap: ElasticsearchGroupCap, ZeroFilledGroups: !unfilled}
}

func readsElasticsearch(facts QueryPlanFacts) bool {
	if len(facts.TSDBMap) > 0 {
		return true
	}
	for _, source := range facts.SourceSemantics {
		if slices.Contains(observability.TruncationSources, source) {
			return true
		}
	}
	return slices.ContainsFunc(facts.QueryList, func(clause QueryClause) bool {
		return clause.DataSource == "bklog" || clause.DataSource == "bkapm"
	})
}

var (
	promQLLiteral    = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`[^`]*`")
	promQLNameMatch  = regexp.MustCompile("__name__\\s*(=~|!=|!~|=)\\s*(\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`[^`]*`)")
	promQLRangeEnds  = regexp.MustCompile(`(?:^|[^A-Za-z0-9_:])(?:start|end|now)\s*\(`)
	promQLNow        = regexp.MustCompile(`(?:^|[^A-Za-z0-9_:])now\s*\(`)
	promQLIdentifier = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)
	promQLBraces     = regexp.MustCompile(`\{[^{}]*\}`)
	promQLSpaces     = regexp.MustCompile(`\s+`)
	// One selection of a range, a function over it and an aggregation of
	// that, times or over a number; whitespace, literals and matchers
	// removed.
	promQLOneSelection = regexp.MustCompile(`^(sum|min|max|avg)(?:by\(([A-Za-z0-9_,]*)\))?\((count|sum|min|max|avg)_over_time\([A-Za-z0-9_:]*(?:\{\})?\[[0-9a-z]+\](?:offset-?[0-9a-z]+)?\)\)(?:by\(([A-Za-z0-9_,]*)\))?(?:[*/]([0-9.]+(?:[eE][+-]?[0-9]+)?))?$`)
)

// promQLAskedFromEarlier is ShapeAskedFromEarlier for a PromQL expression.
func promQLAskedFromEarlier(expression string) (EarlierShape, bool) {
	elasticsearch := false
	for _, matched := range promQLNameMatch.FindAllStringSubmatch(expression, -1) {
		if matched[1] != "=" {
			// Which sources it reads is not known.
			return EarlierShape{}, false
		}
		elasticsearch = elasticsearch || namesElasticsearch(strings.Trim(matched[2], "\"'`"))
	}
	bare := promQLLiteral.ReplaceAllString(expression, "")
	if promQLRangeEnds.MatchString(bare) {
		return EarlierShape{}, false
	}
	for _, name := range promQLIdentifier.FindAllString(promQLBraces.ReplaceAllString(bare, ""), -1) {
		elasticsearch = elasticsearch || namesElasticsearch(name)
	}
	if !elasticsearch {
		return EarlierShape{}, true
	}
	one := promQLOneSelection.FindStringSubmatch(promQLSpaces.ReplaceAllString(promQLBraces.ReplaceAllString(bare, "{}"), ""))
	if one == nil || one[2] != "" && one[4] != "" {
		return EarlierShape{}, false
	}
	outer, inner := one[1], one[3]
	if outer != inner && !(outer == "sum" && inner == "count") {
		// An aggregation of another kind over the groups filled with zeros
		// answers what they make it.
		return EarlierShape{}, false
	}
	if one[5] != "" {
		if factor, err := strconv.ParseFloat(one[5], 64); err != nil || factor == 0 {
			return EarlierShape{}, false
		}
	}
	return elasticsearchShape(one[2]+one[4] != "", inner), true
}

// namesElasticsearch is whether a PromQL metric name reads a source answered
// through Elasticsearch: a log or an APM table by its source, or a custom
// event's by its table.
func namesElasticsearch(name string) bool {
	return strings.HasPrefix(name, "bklog:") || strings.HasPrefix(name, "bkapm:") || strings.Contains(name, "_bkmonitor_event_")
}
