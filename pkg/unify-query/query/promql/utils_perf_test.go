// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package promql

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMakeExpressionsSemanticsAndLinearPerformance(t *testing.T) {
	require.Equal(t, "", makeExpression(ConditionField{DimensionName: "ip", Operator: EqualOperator}))
	require.Equal(t, "", MakeAndConditions(nil))
	require.Equal(t, "", MakeOrExpression(nil))

	require.Equal(
		t,
		"((ip='192.0.2.1' or ip='192.0.2.2') or ip='192.0.2.3')",
		makeExpression(ConditionField{
			DimensionName: "ip",
			Operator:      EqualOperator,
			Value:         []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"},
		}),
	)

	require.Equal(
		t,
		"(path!~/a\\/b/ and path!~/c\\/d/)",
		makeExpression(ConditionField{
			DimensionName: "path",
			Operator:      NRegexpOperator,
			Value:         []string{"a/b", "c/d"},
		}),
	)

	require.Equal(
		t,
		"(a='1' and (b='2' and c='3'))",
		MakeAndConditions([]ConditionField{
			{DimensionName: "a", Operator: EqualOperator, Value: []string{"1"}},
			{DimensionName: "b", Operator: EqualOperator, Value: []string{"2"}},
			{DimensionName: "c", Operator: EqualOperator, Value: []string{"3"}},
		}),
	)

	require.Equal(
		t,
		"(a='1' or (b='2' or c='3'))",
		MakeOrExpression([][]ConditionField{
			{{DimensionName: "a", Operator: EqualOperator, Value: []string{"1"}}},
			{{DimensionName: "b", Operator: EqualOperator, Value: []string{"2"}}},
			{{DimensionName: "c", Operator: EqualOperator, Value: []string{"3"}}},
		}),
	)

	// 验证大规模值列表为线性时间，不会退化为 O(N^2) CPU 尖刺。
	const n = 20000
	values := make([]string, n)
	for i := 0; i < n; i++ {
		values[i] = fmt.Sprintf("192.0.2.%d", i%250+1)
	}
	start := time.Now()
	out := makeExpression(ConditionField{
		DimensionName: "bk_target_ip",
		Operator:      EqualOperator,
		Value:         values,
	})
	elapsed := time.Since(start)
	require.NotEmpty(t, out)
	require.Less(t, elapsed, time.Second, "makeExpression for %d values took %s", n, elapsed)
}
