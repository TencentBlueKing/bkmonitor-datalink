// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package structured

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func labelCondition(field, op string, values ...string) ConditionField {
	return ConditionField{DimensionName: field, Operator: op, Value: values}
}

// rejectedTotal 读 unify_query_table_id_conditions_rejected_total 在某个 reason 上的值（各版本标签相加）。
func rejectedTotal(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, family := range families {
		if family.GetName() != "unify_query_table_id_conditions_rejected_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					total += sample.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// 表标签条件在选表之前校验：只有 `[]` 表示不过滤，任何空组都拒绝；field_name 与值列表不能为空；只认 eq、ne、req、nreq；
// req、nreq 的值都要是合法正则（不看表上有没有这个标签）。指定了 table_id / data_label 时条件不参与选表，不校验。
// 每次拒绝按原因计数，分组下标从 1 开始。
func TestValidateTableIDConditions(t *testing.T) {
	for name, c := range map[string]struct {
		tableID    TableID
		conditions AllConditions
		reason     string   // 拒绝时的计数原因
		mentions   []string // 拒绝时错误里要出现的分组、字段名、算子
	}{
		"nil":                    {conditions: nil},
		"no groups":              {conditions: AllConditions{}},
		"the four operators":     {conditions: AllConditions{{labelCondition("a", "eq", "x"), labelCondition("b", "ne", "y"), labelCondition("c", "req", "x.*"), labelCondition("d", "nreq", "^y$")}}},
		"or groups, none empty":  {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {labelCondition("app", "req", "web|api")}}},
		"ignored beside a table": {tableID: "system.cpu_summary", conditions: AllConditions{{labelCondition("app", "contains", "shop")}, {}}},
		"ignored beside a label": {tableID: "apm", conditions: AllConditions{{}, {labelCondition("region", "nreq", "[")}}},

		"a single empty group":         {conditions: AllConditions{{}}, reason: "empty_group", mentions: []string{"group 1 of 1", "send []"}},
		"an empty group after a group": {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {}}, reason: "empty_group", mentions: []string{"group 2 of 2"}},
		"an empty group first":         {conditions: AllConditions{{}, {labelCondition("app", "eq", "shop")}}, reason: "empty_group", mentions: []string{"group 1 of 2"}},
		"no field name nor operator":   {conditions: AllConditions{{{}}}, reason: "empty_field", mentions: []string{"group 1", "no field_name"}},
		"no field name":                {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {labelCondition("", "ne", "x")}}, reason: "empty_field", mentions: []string{"group 2"}},
		"eq without values":            {conditions: AllConditions{{labelCondition("app", "eq")}}, reason: "empty_value", mentions: []string{`"app"`, `"eq"`, "no value"}},
		"nreq without values":          {conditions: AllConditions{{labelCondition("region", "nreq")}}, reason: "empty_value", mentions: []string{`"region"`, `"nreq"`}},
		"contains":                     {conditions: AllConditions{{labelCondition("app", "contains", "shop")}}, reason: "unsupported_op", mentions: []string{`"app"`, `"contains"`}},
		"ncontains":                    {conditions: AllConditions{{labelCondition("app", "ncontains", "shop")}}, reason: "unsupported_op", mentions: []string{`"ncontains"`}},
		"gt":                           {conditions: AllConditions{{labelCondition("size", "gt", "1")}}, reason: "unsupported_op", mentions: []string{`"size"`, `"gt"`}},
		"no operator":                  {conditions: AllConditions{{labelCondition("app", "", "shop")}}, reason: "unsupported_op", mentions: []string{`op ""`}},
		"req with an invalid regexp":   {conditions: AllConditions{{labelCondition("region", "req", "[")}}, reason: "invalid_regexp", mentions: []string{`"region"`, `"req"`, `"["`}},
		"nreq with an invalid regexp":  {conditions: AllConditions{{labelCondition("region", "nreq", "ok", "[")}}, reason: "invalid_regexp", mentions: []string{`"nreq"`, `"["`}},
		"an invalid regexp in group 2": {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {labelCondition("region", "req", "(")}}, reason: "invalid_regexp", mentions: []string{"group 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := 0.0
			if c.reason != "" {
				before = rejectedTotal(t, c.reason)
			}
			err := ValidateTableIDConditions(context.Background(), c.tableID, c.conditions)
			if c.reason == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrInvalidTableIDConditions), err.Error())
			for _, mention := range c.mentions {
				require.Contains(t, err.Error(), mention)
			}
			require.Equal(t, before+1, rejectedTotal(t, c.reason), "counted once under %s", c.reason)
		})
	}
}

// 选表之前就有副作用的入口用的前置校验，范围与 ToQueryMetric 一致：bkdata 不选表，预先给了 tsdb_map 的引用不选表。
func TestQueryTsValidateTableIDConditionsCoversWhatIsRouted(t *testing.T) {
	malformed := AllConditions{{labelCondition("app", "contains", "shop")}}
	for name, c := range map[string]struct {
		query    *QueryTs
		rejected bool
	}{
		"routed by labels": {query: &QueryTs{QueryList: []*Query{{ReferenceName: "a", TableIDConditions: malformed}}}, rejected: true},
		"bkdata":           {query: &QueryTs{QueryList: []*Query{{ReferenceName: "a", DataSource: BkData, TableIDConditions: malformed}}}},
		"tsdb_map given": {query: &QueryTs{
			QueryList: []*Query{{ReferenceName: "a", TableIDConditions: malformed}},
			TsDBMap:   map[string]TsDBs{"a": {{TableID: "given.__default__"}}},
		}},
		"the second query": {query: &QueryTs{QueryList: []*Query{
			{ReferenceName: "a", TableIDConditions: AllConditions{{labelCondition("app", "eq", "shop")}}},
			{ReferenceName: "b", TableIDConditions: AllConditions{{}}},
		}}, rejected: true},
	} {
		t.Run(name, func(t *testing.T) {
			err := c.query.ValidateTableIDConditions(context.Background())
			if c.rejected {
				require.True(t, errors.Is(err, ErrInvalidTableIDConditions), "%v", err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
