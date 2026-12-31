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
	"slices"
	"strconv"
	"strings"
)

// HighestInParts is a query for the series highest at each time that can be
// asked for a part of its series at a time: the highest of all of them are
// among the highest of each part, whatever the parts.
type HighestInParts struct {
	// Keep is how many series the query has at a time.
	Keep int
	// Dimensions are what the series ranked are grouped by that a part can be
	// cut on (SliceableDimensions).
	Dimensions []string
	// Reference is the ranked series' name in the metric merge, what each
	// part is asked for alone, and Outside what the merge makes of them,
	// which is done once the highest of all are known: a sign turns their
	// order, a comparison leaves out some a rank was taken by.
	Reference string
	Outside   *ValueExpression
}

// HighestInPartsOf is facts' query as one asked in parts, and false for any
// other: one selection, grouped and then ranked with no grouping as the last
// it does, with numbers around it alone.
func HighestInPartsOf(facts QueryPlanFacts) (HighestInParts, bool) {
	if len(facts.QueryList) != 1 || facts.NamedOutputs != nil {
		return HighestInParts{}, false
	}
	clause := facts.QueryList[0]
	last := len(clause.Functions) - 1
	if last < 1 || !slices.ContainsFunc(clause.Functions[:last], func(function QueryFunction) bool {
		return crossSeriesFunctions[strings.ToLower(function.Method)] && len(function.Dimensions) > 0
	}) {
		return HighestInParts{}, false
	}
	rank := clause.Functions[last]
	if strings.ToLower(rank.Method) != "topk" || len(rank.Dimensions) != 0 || rank.Without || rank.Window != "" || rank.Subquery ||
		len(rank.Arguments) != 1 || rank.Arguments[0].Kind != QueryScalarNumber {
		return HighestInParts{}, false
	}
	keep, err := strconv.Atoi(rank.Arguments[0].NumberValue)
	if err != nil || keep < 1 {
		return HighestInParts{}, false
	}
	parts := HighestInParts{Keep: keep, Reference: clause.ReferenceName}
	if facts.MetricMerge != "" {
		var alone bool
		if parts.Outside, alone = ParseValueExpression(facts.MetricMerge, clause.ReferenceName); !alone {
			return HighestInParts{}, false
		}
	}
	// What is ranked is cut as a query for it alone would be.
	ranked := facts
	clause.Functions = clause.Functions[:last:last]
	ranked.QueryList, ranked.MetricMerge = []QueryClause{clause}, clause.ReferenceName
	if parts.Dimensions, err = SliceableDimensions(ranked); err != nil {
		return HighestInParts{}, false
	}
	return parts, true
}
