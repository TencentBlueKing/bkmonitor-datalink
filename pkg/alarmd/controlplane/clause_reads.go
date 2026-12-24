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
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// QueryClauseReads is every clause of a structured query that names a table, as a salt switchover is judged against
// it (alarmd 016 section 5.7), read as the query service reads it: each point of the window evaluated from the point
// back by the clause's selector window - the longest of its time aggregation's and its functions' windows that are no
// subquery, and every subquery's window beside it, as the service's selectorWindowDuration takes them - or by VM's
// lookback where that is longer, moved by its offset: back for an offset, forward where offset_forward says. A clause's
// table is <db>.<table> lowercased, empty where it names a data label, the query held to every table of its tenant.
// False is a clause whose offset or a window of which cannot be read.
func QueryClauseReads(clauses []execution.QueryClause) ([]PromQLRead, bool) {
	reads := make([]PromQLRead, 0, len(clauses))
	for _, clause := range clauses {
		if clause.TableID == "" {
			continue
		}
		window, ok := clauseWindowMillis(clause)
		if !ok {
			return nil, false
		}
		offset, ok := clauseOffsetMillis(clause)
		if !ok {
			return nil, false
		}
		table, label := "", strings.ToLower(clause.TableID)
		if strings.Contains(clause.TableID, ".") {
			table, label = label, ""
		}
		reads = append(reads, PromQLRead{Table: table, DataLabel: label,
			extents: []promQLExtent{{reach: max(window, promQLLookbackMillis), offset: offset}}})
	}
	return reads, true
}

// clauseWindowMillis is a clause's selector window: the longest window of its time aggregation and its functions that
// are no subquery, and the windows of those that are, added.
func clauseWindowMillis(clause execution.QueryClause) (int64, bool) {
	var matrix, subquery int64
	for _, function := range append([]execution.QueryFunction{clause.TimeAggregation}, clause.Functions...) {
		if function.Window == "" {
			continue
		}
		window, ok := promQLDurationMillis(function.Window)
		if !ok {
			return 0, false
		}
		if function.Subquery {
			subquery += window
		} else {
			matrix = max(matrix, window)
		}
	}
	return matrix + subquery, true
}

// clauseOffsetMillis is how far a clause's reads are moved back: its offset, negated where offset_forward says,
// a leading minus read as the query service reads it.
func clauseOffsetMillis(clause execution.QueryClause) (int64, bool) {
	if clause.Offset == "" {
		return 0, true
	}
	text, sign := clause.Offset, int64(1)
	if strings.HasPrefix(text, "-") {
		text, sign = text[1:], -1
	}
	offset, ok := promQLDurationMillis(text)
	if !ok {
		return 0, false
	}
	switch clause.OffsetForward {
	case "", "false":
	case "true":
		sign = -sign
	default:
		return 0, false
	}
	return sign * offset, true
}
