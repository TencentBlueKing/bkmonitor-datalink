// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"math"
	"strconv"
	"strings"
)

// PromQLTables is the result tables a PromQL expression's selectors read, <db>.<table> of a metric named
// [source:]<db>:<table>:<metric> the metric router reads, and whether that is every table it reads: a selector of
// another source reads none of the deployment's tables and adds none; one naming a data label, a database alone or no
// route at all, or an expression this cannot read, leaves the tables unknown (alarmd 016 section 5.7: such a Plan is
// held to every salt switchover of its tenant).
func PromQLTables(expression string) ([]string, bool) {
	selectors, ok := promQLSelectorMetrics(expression)
	if !ok || len(selectors) == 0 {
		return nil, false
	}
	var tables []string
	for _, name := range selectors {
		table, reads := promQLTableOf(name)
		if !reads {
			continue
		}
		if table == "" {
			return nil, false
		}
		tables = append(tables, table)
	}
	return tables, true
}

// promQLTableOf is the table a selector of the metric named reads, <db>.<table>: empty where its name says none - a
// data label, a database alone, no route at all - and false for a selector of another source, which reads none of the
// deployment's tables.
func promQLTableOf(name string) (string, bool) {
	switch promQLMetricRoute(name) {
	case promQLRouteOtherSource:
		return "", false
	case promQLRouteBare:
		return "", true
	}
	parts := strings.Split(name, ":")
	if _, isSource := promQLRouterSources[parts[0]]; len(parts) < 4 && !isSource {
		parts = append([]string{"bkmonitor"}, parts...)
	}
	if len(parts) != 4 {
		return "", true
	}
	return strings.ToLower(parts[1] + "." + parts[2]), true
}

// promQLDataLabelOf is the data label a selector of the metric named reads, lower case: the middle of
// bkmonitor:<data label>:<metric>, the one way a PromQL name says one; empty for any other name.
func promQLDataLabelOf(name string) string {
	parts := strings.Split(name, ":")
	if len(parts) != 3 || parts[0] != "bkmonitor" || promQLMetricRoute(name) != promQLRouteTable {
		return ""
	}
	return strings.ToLower(parts[1])
}

// PromQLRead is a selector of a PromQL expression as a salt switchover is judged against it: the table it reads, as
// PromQLTables names it, empty where its name says none, and how far its read reaches from the window the expression
// is evaluated over (Interval).
type PromQLRead struct {
	Table string
	// DataLabel is the data label it reads, lower case, where it names one rather than a table: a selector of a metric
	// named bkmonitor:<data label>:<metric>, or a query clause whose table id has no database. Empty otherwise.
	DataLabel string
	// extents are how its read reaches: the selector's own first, then each subquery around it, inside out.
	extents []promQLExtent
}

// promQLExtent is how a selector or a subquery reads from each time it is evaluated at, in milliseconds: from reach
// before that time to the time, both moved back by offset; or, where at is set, from the fixed time it says whatever
// the time outside.
type promQLExtent struct {
	reach, offset int64
	at            promQLAt
	atMillis      int64
}

// promQLAt is the fixed time an @ modifier evaluates at: none, a Unix time, the evaluation's start() or its end().
type promQLAt int

const (
	promQLAtNone promQLAt = iota
	promQLAtTime
	promQLAtStart
	promQLAtEnd
)

// promQLLookbackMillis is how far before a time a selector of no range reads a series' last sample: VM's default
// lookback.
const promQLLookbackMillis = 300_000

// Interval is the seconds the selector reads where its expression is evaluated at every time of [start, end]: from
// the outermost subquery in, each moves the times inside it back by its offset and reaches its range further back, or
// fixes them at its @ time, start() and end() being start and end; then the selector does the same with its own range,
// VM's lookback where it has none. The ends are widened to whole seconds.
func (read PromQLRead) Interval(start, end int64) (int64, int64) {
	queryStart, queryEnd := start*1000, end*1000
	from, to := queryStart, queryEnd
	for index := len(read.extents) - 1; index >= 0; index-- {
		extent := read.extents[index]
		switch extent.at {
		case promQLAtTime:
			from, to = extent.atMillis, extent.atMillis
		case promQLAtStart:
			from, to = queryStart, queryStart
		case promQLAtEnd:
			from, to = queryEnd, queryEnd
		}
		from, to = from-extent.offset-extent.reach, to-extent.offset
	}
	return floorSeconds(from), ceilSeconds(to)
}

func floorSeconds(millis int64) int64 {
	seconds := millis / 1000
	if millis%1000 < 0 {
		seconds--
	}
	return seconds
}

func ceilSeconds(millis int64) int64 {
	seconds := millis / 1000
	if millis%1000 > 0 {
		seconds++
	}
	return seconds
}

// PromQLReads is every selector of a PromQL expression that reads the deployment's tables, with the table it reads and
// how far its read reaches (alarmd 016 section 5.7: a switchover is judged against the seconds each selector reads); a
// selector of another source reads none and is left out. A range, a subquery, an offset or an @ applies to the selector
// or the parenthesis written just before it, a subquery to every selector inside. False is an expression this cannot
// read: no selector found, a parenthesis not closed, a duration or a time not read, or a modifier with nothing before
// it to modify.
func PromQLReads(expression string) ([]PromQLRead, bool) {
	type selectorRead struct {
		name    string
		extents []promQLExtent
	}
	var selectors []*selectorRead
	// open is the first selector of each parenthesis not yet closed.
	var open []int
	// The selectors a modifier written next applies to are those from last on, the selector or the parenthesis just
	// written; none where last is negative. lastSelector says it is one selector of no subquery yet, which a range may
	// follow.
	last, lastSelector := -1, false
	modify := func(apply func(*promQLExtent)) bool {
		if last < 0 {
			return false
		}
		for _, selector := range selectors[last:] {
			apply(&selector.extents[len(selector.extents)-1])
		}
		return true
	}
	add := func(name string) {
		selectors = append(selectors, &selectorRead{name: name, extents: []promQLExtent{{reach: promQLLookbackMillis}}})
		last, lastSelector = len(selectors)-1, true
	}
	s := expression
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '"' || c == '\'' || c == '`':
			end, ok := promQLStringEnd(s, i)
			if !ok {
				return nil, false
			}
			i, last = end, -1
		case c == '[':
			end := strings.IndexByte(s[i:], ']')
			if end < 0 || last < 0 {
				return nil, false
			}
			window, resolution, subquery := strings.Cut(s[i+1:i+end], ":")
			i += end + 1
			reach, ok := promQLDurationMillis(strings.TrimSpace(window))
			if !ok {
				return nil, false
			}
			if subquery {
				if step := strings.TrimSpace(resolution); step != "" {
					if _, ok := promQLDurationMillis(step); !ok {
						return nil, false
					}
				}
				for _, selector := range selectors[last:] {
					selector.extents = append(selector.extents, promQLExtent{reach: reach})
				}
			} else {
				if !lastSelector {
					return nil, false
				}
				selectors[last].extents[0].reach = reach
			}
			lastSelector = false
		case c == '(':
			open = append(open, len(selectors))
			i, last = i+1, -1
		case c == ')':
			if len(open) == 0 {
				return nil, false
			}
			last, lastSelector = open[len(open)-1], false
			open = open[:len(open)-1]
			i++
		case c == '@':
			at, atMillis, end, ok := promQLAtTimeOf(s, promQLSkipSpace(s, i+1))
			if !ok || !modify(func(extent *promQLExtent) { extent.at, extent.atMillis = at, atMillis }) {
				return nil, false
			}
			i = end
		case c == '{':
			name, end, ok := promQLMatcherName(s, i)
			if !ok {
				return nil, false
			}
			add(name)
			i = end
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			for i < len(s) && (promQLWordByte(s[i]) || s[i] == '.' ||
				(s[i] == '+' || s[i] == '-') && (s[i-1] == 'e' || s[i-1] == 'E')) {
				i++
			}
			last = -1
		case promQLWordByte(c):
			start := i
			for i < len(s) && promQLWordByte(s[i]) {
				i++
			}
			word := s[start:i]
			next := promQLSkipSpace(s, i)
			lower := strings.ToLower(word)
			switch {
			case lower == "offset":
				i = next
				sign := int64(1)
				if i < len(s) && (s[i] == '-' || s[i] == '+') {
					if s[i] == '-' {
						sign = -1
					}
					i = promQLSkipSpace(s, i+1)
				}
				begin := i
				for i < len(s) && (promQLWordByte(s[i]) || s[i] == '.') {
					i++
				}
				offset, ok := promQLDurationMillis(s[begin:i])
				if !ok || !modify(func(extent *promQLExtent) { extent.offset = sign * offset }) {
					return nil, false
				}
			case promQLLabelListModifiers[lower] && next < len(s) && s[next] == '(':
				end := strings.IndexByte(s[next:], ')')
				if end < 0 {
					return nil, false
				}
				i, last = next+end+1, -1
			case promQLKeywords[lower], next < len(s) && s[next] == '(', promQLFollowedByGrouping(s, next):
				// A keyword, a function or an aggregation: what follows is no modifier of what came before.
				last = -1
			default:
				if next < len(s) && s[next] == '{' {
					_, end, ok := promQLMatcherName(s, next)
					if !ok {
						return nil, false
					}
					i = end
				}
				add(word)
			}
		default:
			i, last = i+1, -1
		}
	}
	if len(open) != 0 || len(selectors) == 0 {
		return nil, false
	}
	reads := make([]PromQLRead, 0, len(selectors))
	for _, selector := range selectors {
		table, readsTables := promQLTableOf(selector.name)
		if readsTables {
			reads = append(reads, PromQLRead{Table: table, DataLabel: promQLDataLabelOf(selector.name), extents: selector.extents})
		}
	}
	return reads, true
}

// promQLDurationMillis reads a PromQL duration - units y, w, d, h, m, s and ms, written largest first, or a number of
// seconds - in milliseconds, rounded up.
func promQLDurationMillis(text string) (int64, bool) {
	if text == "" {
		return 0, false
	}
	if text[0] >= '0' && text[0] <= '9' || text[0] == '.' {
		if seconds, err := strconv.ParseFloat(text, 64); err == nil {
			if math.IsInf(seconds, 0) || math.IsNaN(seconds) || seconds < 0 || seconds > 1e12 {
				return 0, false
			}
			return int64(math.Ceil(seconds * 1000)), true
		}
	}
	units := []struct {
		unit   string
		millis int64
	}{{"y", 365 * 86_400_000}, {"w", 7 * 86_400_000}, {"d", 86_400_000}, {"h", 3_600_000}, {"ms", 1}, {"m", 60_000}, {"s", 1000}}
	var total int64
	for text != "" {
		digits := 0
		for digits < len(text) && text[digits] >= '0' && text[digits] <= '9' {
			digits++
		}
		count, err := strconv.ParseInt(text[:digits], 10, 64)
		if digits == 0 || err != nil || count > 1e12 {
			return 0, false
		}
		text = text[digits:]
		matched := false
		for _, unit := range units {
			if strings.HasPrefix(text, unit.unit) {
				total += count * unit.millis
				text, matched = text[len(unit.unit):], true
				break
			}
		}
		if !matched || total > 1e15 {
			return 0, false
		}
	}
	return total, true
}

// promQLAtTimeOf reads the time of an @ modifier at i: a Unix time in seconds, start() or end(); and the index after.
func promQLAtTimeOf(s string, i int) (promQLAt, int64, int, bool) {
	for _, fixed := range []struct {
		word string
		at   promQLAt
	}{{"start", promQLAtStart}, {"end", promQLAtEnd}} {
		if len(s) >= i+len(fixed.word) && strings.EqualFold(s[i:i+len(fixed.word)], fixed.word) {
			j := promQLSkipSpace(s, i+len(fixed.word))
			if j < len(s) && s[j] == '(' {
				if k := promQLSkipSpace(s, j+1); k < len(s) && s[k] == ')' {
					return fixed.at, 0, k + 1, true
				}
			}
			return promQLAtNone, 0, 0, false
		}
	}
	j := i
	if j < len(s) && (s[j] == '-' || s[j] == '+') {
		j++
	}
	for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.' || s[j] == 'e' || s[j] == 'E' ||
		(s[j] == '+' || s[j] == '-') && (s[j-1] == 'e' || s[j-1] == 'E')) {
		j++
	}
	seconds, err := strconv.ParseFloat(s[i:j], 64)
	if err != nil || math.IsInf(seconds, 0) || math.IsNaN(seconds) || math.Abs(seconds) > 1e12 {
		return promQLAtNone, 0, 0, false
	}
	return promQLAtTime, int64(math.Round(seconds * 1000)), j, true
}
