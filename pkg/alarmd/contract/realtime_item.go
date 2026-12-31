// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package contract

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// RealtimeItemV2 is a realtime item as its Plan freezes it
// (EvaluationPlanV2.Realtime): the metric its points are and the conditions
// a point's series is judged by before it is filed under the Plan (016
// section 5). Whether the item's channel has taken effect is not here: it
// moves with every change of the table's clean rules, and is read from the
// channel record as each period closes, not frozen with the Plan.
type RealtimeItemV2 struct {
	// Item is which strategy item this is, as the channel record names the
	// items its clean rules cover (006 C4): whether it has taken effect is
	// looked up by it as a period closes (realtimeperiod.ChannelStates).
	Item   RealtimeItemKey `json:"item"`
	Metric string          `json:"metric"`
	// Conditions are groups the point's series passes when it passes any
	// one, and a group when it passes every condition of it: or between
	// groups, and within one (016 section 5.1). A condition with no values is dropped with its connector
	// as the item is compiled; a group left with none is refused there, as
	// the queried path refuses it (QUERY_CONDITION_EMPTY_GROUP). No groups is
	// every series.
	Conditions [][]RealtimeConditionV2 `json:"conditions,omitempty"`
	// Scope is the strategy's space's filter on the item's result table, as
	// the unified query applies it to the polled read of the same item
	// (016 B15): the space route's filters for the Plan's space and this
	// table. A point's series is in scope when it passes any one group, and a
	// group when its label equals the condition's one value for every
	// condition of it - or between groups, and within one; eq only, and a
	// missing label reads as the empty string. Normalized as it is compiled
	// (NormalizeRealtimeScope), so the Plan's revision moves with its meaning
	// and not with the order the route was written in. None - no filter, or a
	// strategy of the global business, whose polled read names no space - is
	// left out of the Plan, so a Plan without one keeps the revision it had.
	Scope [][]RealtimeConditionV2 `json:"scope,omitempty"`
}

// Field is the field of a row the item's metric is read from, and what a row read of it is named: a host basic
// table's wide row has a field of each metric by its name, read into a row of that name (realtimeinput.DecodeBasereport).
// The worker reads the fields its items name by it and the Leader judges by it whether a topic's schemas give an
// item's metric (REALTIME_FIELD_UNSUPPORTED), so the two name a field alike.
func (item RealtimeItemV2) Field() string { return item.Metric }

// RealtimeItemKey is a strategy item as the channel record's applied and
// refused items name it: its strategy, the item, and the item's query
// digest. An item whose query changed is another key until the table's
// rules are applied again with it, and so has not taken effect.
type RealtimeItemKey struct {
	StrategyID int64  `json:"strategy_id"`
	ItemID     int64  `json:"item_id"`
	QueryMD5   string `json:"query_md5"`
}

// RealtimeConditionV2 is one condition on a series' label: Key's value, the
// empty string when the series has no such label, judged by Method against
// Values.
type RealtimeConditionV2 struct {
	Key    string   `json:"key"`
	Method string   `json:"method"`
	Values []string `json:"values"`
}

// The methods a realtime condition is judged by, closed: the six the
// strategy page offers, in its own words (016 section 5.1). Any other is
// refused as the item is compiled (REALTIME_CONDITION_UNSUPPORTED).
const (
	// RealtimeConditionEq: the value equals one of Values exactly.
	RealtimeConditionEq = "eq"
	// RealtimeConditionNeq: the value equals none of Values.
	RealtimeConditionNeq = "neq"
	// RealtimeConditionInclude: the value matches the values joined by |,
	// as the polled read's req comes to (RealtimeConditionV2.Pattern): with
	// no anchor a substring, with ^ alone a prefix, with $ alone a suffix,
	// with both the whole value.
	RealtimeConditionInclude = "include"
	// RealtimeConditionExclude: the value does not match it.
	RealtimeConditionExclude = "exclude"
	// RealtimeConditionReg is RealtimeConditionInclude under its other name.
	RealtimeConditionReg = "reg"
	// RealtimeConditionNreg is RealtimeConditionExclude under its other name.
	RealtimeConditionNreg = "nreg"
)

// RealtimeConditionMethods is the closed set of the methods a realtime
// condition is judged by.
func RealtimeConditionMethods() []string {
	return []string{RealtimeConditionEq, RealtimeConditionNeq, RealtimeConditionInclude, RealtimeConditionExclude,
		RealtimeConditionReg, RealtimeConditionNreg}
}

// Validate reports why item is not a realtime part a Plan can be run with,
// nil when it is: its strategy item, a metric, and conditions that hold
// (ValidateRealtimeConditions), so a part frozen with one that does not is
// refused where the Plan is read rather than failing each point it is
// judged on.
func (item RealtimeItemV2) Validate() error {
	if item.Item.StrategyID <= 0 || item.Item.ItemID <= 0 || item.Item.QueryMD5 == "" {
		return errors.New("contract: a realtime item names its strategy, its item and its query digest")
	}
	if item.Metric == "" {
		return errors.New("contract: a realtime item names its metric")
	}
	if err := ValidateRealtimeScope(item.Scope); err != nil {
		return err
	}
	return ValidateRealtimeConditions(item.Conditions)
}

// NormalizeRealtimeScope is a space route's filters for one table as the
// unified query reads them, in the one form the Plan carries: in each group
// a key whose value is empty is dropped; a group left with no key is
// dropped, never read as matching everything; the keys of a group are
// sorted; a group that repeats another is dropped; the groups are sorted.
// No group left is no filter, nil. The order the filters were written in,
// and a group written twice, change nothing a point is judged by, and
// nothing of the result.
func NormalizeRealtimeScope(filters []map[string]string) [][]RealtimeConditionV2 {
	seen := map[string]struct{}{}
	type keyed struct {
		text  string
		group []RealtimeConditionV2
	}
	var groups []keyed
	for _, filter := range filters {
		keys := make([]string, 0, len(filter))
		for key, value := range filter {
			if value != "" {
				keys = append(keys, key)
			}
		}
		if len(keys) == 0 {
			continue
		}
		slices.Sort(keys)
		group := make([]RealtimeConditionV2, len(keys))
		parts := make([]string, len(keys))
		for index, key := range keys {
			group[index] = RealtimeConditionV2{Key: key, Method: RealtimeConditionEq, Values: []string{filter[key]}}
			parts[index] = fmt.Sprintf("%q=%q", key, filter[key])
		}
		text := strings.Join(parts, ",")
		if _, repeated := seen[text]; repeated {
			continue
		}
		seen[text] = struct{}{}
		groups = append(groups, keyed{text: text, group: group})
	}
	if len(groups) == 0 {
		return nil
	}
	slices.SortFunc(groups, func(a, b keyed) int { return strings.Compare(a.text, b.text) })
	scope := make([][]RealtimeConditionV2, len(groups))
	for index, entry := range groups {
		scope[index] = entry.group
	}
	return scope
}

// ValidateRealtimeScope reports why groups are not a scope as
// NormalizeRealtimeScope writes one, nil when they are: every group holding
// a condition at least, each an eq on its label with one value that is not
// empty, the labels of a group sorted and not repeated, and the groups
// sorted and not repeated. A Plan whose scope another writer left in any
// other form would read the same filter under another revision.
func ValidateRealtimeScope(groups [][]RealtimeConditionV2) error {
	if len(groups) == 0 {
		return nil
	}
	filters := make([]map[string]string, len(groups))
	for index, group := range groups {
		if len(group) == 0 {
			return errors.New("contract: a realtime scope group holds a condition at least")
		}
		filters[index] = make(map[string]string, len(group))
		for _, condition := range group {
			if condition.Key == "" || condition.Method != RealtimeConditionEq || len(condition.Values) != 1 || condition.Values[0] == "" {
				return errors.New("contract: a realtime scope condition is an eq on its label with one value")
			}
			filters[index][condition.Key] = condition.Values[0]
		}
	}
	normalized := NormalizeRealtimeScope(filters)
	if len(normalized) != len(groups) {
		return errors.New("contract: a realtime scope repeats a group, or a label within one")
	}
	for index := range groups {
		if !slices.EqualFunc(groups[index], normalized[index], func(a, b RealtimeConditionV2) bool {
			return a.Key == b.Key && a.Method == b.Method && slices.Equal(a.Values, b.Values)
		}) {
			return errors.New("contract: a realtime scope is not in its normal order (NormalizeRealtimeScope)")
		}
	}
	return nil
}

// ValidateRealtimeConditions reports why groups are not condition groups a
// point's series can be judged by, nil when they are: every group holding a
// condition at least, and every condition naming its label, one of the six
// methods and its values - a regular expression's compiled as the match it
// is judged by (Pattern). No group is every series.
func ValidateRealtimeConditions(groups [][]RealtimeConditionV2) error {
	for _, group := range groups {
		if len(group) == 0 {
			return errors.New("contract: a realtime condition group holds a condition at least")
		}
		for _, condition := range group {
			if condition.Key == "" || len(condition.Values) == 0 {
				return errors.New("contract: a realtime condition names its label and its values")
			}
			if !slices.Contains(RealtimeConditionMethods(), condition.Method) {
				return fmt.Errorf("contract: realtime condition method %q is not one of %v", condition.Method, RealtimeConditionMethods())
			}
			if _, err := condition.Pattern(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Pattern is the expression a regular-expression condition (include,
// exclude, reg, nreg) is judged by: the one the polled read of the same item
// comes to. The polled read sends the condition as req or nreq with its
// values as written; UQ joins them by | (query/structured/condition_field.go,
// ContainsToPromReg), and the computing platform's PromQL service rewrites
// the joined text by its anchors - its first character ^ and its last $, as
// written (bkpromqlapi InfluxRegexOptimizer): both, kept; ^ alone, (x).*; $
// alone, .*(x); neither, .*(x).* - before VictoriaMetrics matches it whole,
// ^(?:x)$. With no anchor it is a substring. Nil for a condition judged by
// equality.
func (condition RealtimeConditionV2) Pattern() (*regexp.Regexp, error) {
	switch condition.Method {
	case RealtimeConditionInclude, RealtimeConditionExclude, RealtimeConditionReg, RealtimeConditionNreg:
	default:
		return nil, nil
	}
	expression := strings.Join(condition.Values, "|")
	start, end := strings.HasPrefix(expression, "^"), strings.HasSuffix(expression, "$")
	switch {
	case start && end:
	case start:
		expression = "(" + expression + ").*"
	case end:
		expression = ".*(" + expression + ")"
	default:
		expression = ".*(" + expression + ").*"
	}
	pattern, err := regexp.Compile("^(?:" + expression + ")$")
	if err != nil {
		return nil, fmt.Errorf("contract: realtime condition on %q is not a regular expression: %w", condition.Key, err)
	}
	return pattern, nil
}
