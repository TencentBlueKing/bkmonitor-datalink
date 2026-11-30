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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func labelCondition(field, op string, values ...string) ConditionField {
	return ConditionField{DimensionName: field, Operator: op, Value: values}
}

// 表标签条件在选表之前校验：只认 eq、ne、req、nreq；req、nreq 的值都要是合法正则（不看表上有没有这个标签）；
// 多个分组里不能有空组。`[]` 和 `[[]]` 表示不过滤；指定了 table_id / data_label 时条件不参与选表，不校验。
func TestValidateTableIDConditions(t *testing.T) {
	for name, c := range map[string]struct {
		tableID    TableID
		conditions AllConditions
		mentions   []string // 拒绝时错误里要出现的字段名、算子
	}{
		"nil":                    {conditions: nil},
		"no groups":              {conditions: AllConditions{}},
		"a single empty group":   {conditions: AllConditions{{}}},
		"the four operators":     {conditions: AllConditions{{labelCondition("a", "eq", "x"), labelCondition("b", "ne", "y"), labelCondition("c", "req", "x.*"), labelCondition("d", "nreq", "^y$")}}},
		"or groups, none empty":  {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {labelCondition("app", "req", "web|api")}}},
		"ignored beside a table": {tableID: "system.cpu_summary", conditions: AllConditions{{labelCondition("app", "contains", "shop")}, {}}},
		"ignored beside a label": {tableID: "apm", conditions: AllConditions{{labelCondition("region", "nreq", "[")}}},

		"req with an invalid regexp":   {conditions: AllConditions{{labelCondition("region", "req", "[")}}, mentions: []string{`"region"`, `"req"`, `"["`}},
		"nreq with an invalid regexp":  {conditions: AllConditions{{labelCondition("region", "nreq", "ok", "[")}}, mentions: []string{`"region"`, `"nreq"`, `"["`}},
		"contains":                     {conditions: AllConditions{{labelCondition("app", "contains", "shop")}}, mentions: []string{`"app"`, `"contains"`}},
		"ncontains":                    {conditions: AllConditions{{labelCondition("app", "ncontains", "shop")}}, mentions: []string{`"app"`, `"ncontains"`}},
		"gt":                           {conditions: AllConditions{{labelCondition("size", "gt", "1")}}, mentions: []string{`"size"`, `"gt"`}},
		"no operator":                  {conditions: AllConditions{{{}}}, mentions: []string{`op ""`}},
		"an empty group after a group": {conditions: AllConditions{{labelCondition("app", "eq", "shop")}, {}}, mentions: []string{"group 1 of 2"}},
		"an empty group first":         {conditions: AllConditions{{}, {labelCondition("app", "eq", "shop")}}, mentions: []string{"group 0 of 2"}},
		"two empty groups":             {conditions: AllConditions{{}, {}}, mentions: []string{"group 0 of 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateTableIDConditions(c.tableID, c.conditions)
			if c.mentions == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrInvalidTableIDConditions), err.Error())
			for _, mention := range c.mentions {
				require.Contains(t, err.Error(), mention)
			}
		})
	}
}
