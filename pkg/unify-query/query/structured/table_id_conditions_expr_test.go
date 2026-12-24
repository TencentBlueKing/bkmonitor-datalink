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

	"github.com/stretchr/testify/require"
)

// 表标签条件只用于选表：执行和预览用的表达式里不写 __bk_query_label_selector_*，
// 只有结构体与 PromQL 互转（KeepTableIDConditions）才写回；多组 OR 写不进单条 PromQL，只在互转时报错。
func TestQueryTs_ToPromExpr_TableIDConditionsOnlyRoute(t *testing.T) {
	single := AllConditions{{{DimensionName: "apm_application_name", Value: []string{"shop"}, Operator: ConditionEqual}}}
	orGroups := AllConditions{
		{{DimensionName: "apm_application_name", Value: []string{"shop"}, Operator: ConditionEqual}},
		{{DimensionName: "apm_application_name", Value: []string{"web"}, Operator: ConditionEqual}},
	}
	newQueryTs := func(conditions AllConditions) *QueryTs {
		return &QueryTs{
			QueryList: []*Query{{
				FieldName:         "flow",
				ReferenceName:     "a",
				TableIDConditions: conditions,
				TimeAggregation:   TimeAggregation{Function: "count_over_time", Window: "5m"},
			}},
			MetricMerge: "a",
		}
	}

	for name, c := range map[string]struct {
		conditions AllConditions
		option     *PromExprOption
		want       string
		wantErr    bool
	}{
		"execution without option":       {single, nil, `count_over_time(a[5m])`, false},
		"execution through the engine":   {single, &PromExprOption{IgnoreTimeAggregationEnable: true}, `count_over_time(a[5m])`, false},
		"execution with or groups":       {orGroups, &PromExprOption{}, `count_over_time(a[5m])`, false},
		"conversion keeps the condition": {single, &PromExprOption{KeepTableIDConditions: true}, `count_over_time(a{__bk_query_label_selector_apm_application_name="shop"}[5m])`, false},
		"conversion rejects or groups":   {orGroups, &PromExprOption{KeepTableIDConditions: true}, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			expr, err := newQueryTs(c.conditions).ToPromExpr(context.Background(), c.option)
			if c.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.want, expr.String())
		})
	}

	t.Run("named output expression", func(t *testing.T) {
		expr, err := newQueryTs(single).ToPromExprFor(context.Background(), "a", &PromExprOption{})
		require.NoError(t, err)
		require.Equal(t, `count_over_time(a[5m])`, expr.String())
		// 命名输出路径在选项的副本上工作：副本保留调用方给的互转开关。
		expr, err = newQueryTs(single).ToPromExprFor(context.Background(), "a", &PromExprOption{KeepTableIDConditions: true})
		require.NoError(t, err)
		require.Equal(t, `count_over_time(a{__bk_query_label_selector_apm_application_name="shop"}[5m])`, expr.String())
	})

	// 互转与执行用同一个校验：修复前 contains 被写成 =、gt 和空算子也写成 =，与执行路径的结论相反。
	for name, conditions := range map[string]AllConditions{
		"contains":             {{{DimensionName: "apm_application_name", Value: []string{"shop"}, Operator: ConditionContains}}},
		"gt":                   {{{DimensionName: "apm_application_name", Value: []string{"shop"}, Operator: "gt"}}},
		"no operator":          {{{DimensionName: "apm_application_name", Value: []string{"shop"}}}},
		"a single empty group": {{}},
	} {
		t.Run("struct to promql rejects "+name, func(t *testing.T) {
			_, err := newQueryTs(conditions).ToPromQL(context.Background())
			require.True(t, errors.Is(err, ErrInvalidTableIDConditions), "%v", err)
		})
	}

	t.Run("struct to promql keeps the condition", func(t *testing.T) {
		promQL, err := newQueryTs(single).ToPromQL(context.Background())
		require.NoError(t, err)
		require.Equal(t, `count_over_time(bkmonitor:flow{__bk_query_label_selector_apm_application_name="shop"}[5m])`, promQL)
	})
}
