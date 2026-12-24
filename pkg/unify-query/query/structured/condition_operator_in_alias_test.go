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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	md "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
)

// 集合写法按字面量写，不引用被测代码里的常量。
const (
	opIn    = "in"
	opNotIn = "notin"
)

// setSemantics 按集合的意思给出条件选中的序列：in 是取值在集合里，notin 是不在；缺失的维度按空串算。
// 和 PromQL、InfluxQL 的语义无关，所以 VM 和 InfluxDB 两边用同一个预期。
func setSemantics(t *testing.T, operator string, values []string) []string {
	t.Helper()
	switch operator {
	case opIn:
		return selectSeries(func(v string) bool { return in(values, v) })
	case opNotIn:
		return selectSeries(func(v string) bool { return !in(values, v) })
	}
	t.Fatalf("no set semantics for %q", operator)
	return nil
}

// in、notin 单值和多值，在 VM 和 InfluxDB 上选中的序列都和集合语义一致。值里的 a.b 带正则元字符，
// axb 只差一个字符，用来区分按值精确匹配和按正则匹配。
func TestInAndNotInSelectBySetSemanticsOnVMAndInfluxDB(t *testing.T) {
	for _, operator := range []string{opIn, opNotIn} {
		for _, values := range [][]string{{"a.b"}, {"a", "a.b"}} {
			t.Run(fmt.Sprintf("%s %q", operator, values), func(t *testing.T) {
				want := setSemantics(t, operator, values)
				require.NotEmpty(t, want)
				require.Less(t, len(want), len(strictSeries))

				gotVM, selector := vmSelected(t, oneCondition(operator, values))
				assert.Equal(t, want, gotVM, "VM selector %s", selector)

				gotInflux, where := influxSelected(t, oneCondition(operator, values))
				assert.Equal(t, want, gotInflux, "InfluxQL where %s", where)
			})
		}
	}
}

// 3.9.4892 不校验算子，in 在这几条渲染路径上都被当成等于。下面的期望是在 3.9.4892 的代码上实跑这几个函数得到的输出：
// 单值 in 在每条路径上都查得对，多值 in 在 InfluxDB 上是多个等于取或，也对。这些输出要逐字保持。
func TestInKeepsTheRenderingThatWorkedBeforeOperatorChecks(t *testing.T) {
	selector, num, err := oneCondition(opIn, []string{"a.b"}).VMString("", "", false)
	require.NoError(t, err)
	assert.Equal(t, `k="a.b"`, string(selector))
	assert.Equal(t, 1, num)

	buffer, err := ConvertToPromBuffer(oneCondition(opIn, []string{"a.b"}))
	require.NoError(t, err)
	assert.Equal(t, `k='a.b'`, promql.MakeOrExpression(buffer))

	buffer, err = ConvertToPromBuffer(oneCondition(opIn, []string{"a", "a.b"}))
	require.NoError(t, err)
	assert.Equal(t, `(k='a' or k='a.b')`, promql.MakeOrExpression(buffer))

	conditions := Conditions{FieldList: []ConditionField{{DimensionName: strictKey, Operator: opIn, Value: []string{"a.b"}}}}
	matchers, _, err := conditions.ToProm()
	require.NoError(t, err)
	require.Len(t, matchers, 1)
	assert.Equal(t, `k="a.b"`, matchers[0].String())

	routeMatchers, err := oneCondition(opIn, []string{"a.b"}).ToPromMatchers(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, routeMatchers, 1)
	assert.Equal(t, `__bk_query_label_selector_k="a.b"`, routeMatchers[0].String())
}

// 多值 in 在 3.9.4892 的 VM 和 PromQL 路径上渲染成对正则文本的等于（k="^(a|a\\.b)$"），什么都选不中；
// 现在和多值 contains 一样是锚定的正则，选中集合里的值。
func TestMultiValueInMatchesTheSetOnVMAndPromQL(t *testing.T) {
	broken := `k="^(a|a\\.b)$"`
	selector, _, err := oneCondition(opIn, []string{"a", "a.b"}).VMString("", "", false)
	require.NoError(t, err)
	assert.NotEqual(t, broken, string(selector))
	assert.Equal(t, `k=~"^(a|a\\.b)$"`, string(selector))

	conditions := Conditions{FieldList: []ConditionField{{DimensionName: strictKey, Operator: opIn, Value: []string{"a", "a.b"}}}}
	matchers, _, err := conditions.ToProm()
	require.NoError(t, err)
	require.Len(t, matchers, 1)
	assert.Equal(t, `k=~"^(a|a\\.b)$"`, matchers[0].String())

	routeMatchers, err := oneCondition(opIn, []string{"a", "a.b"}).ToPromMatchers(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, routeMatchers, 1)
	assert.Equal(t, `__bk_query_label_selector_k=~"^(a|a\\.b)$"`, routeMatchers[0].String())
}

// notin 在 3.9.4892 上被当成等于（VM 渲染成 k="a.b"，InfluxDB 渲染成 k='a.b'），选中的正好相反；
// 现在不再是那两个输出，选中的序列由 TestInAndNotInSelectBySetSemanticsOnVMAndInfluxDB 按集合语义判定。
func TestNotInIsNoLongerRenderedAsEqual(t *testing.T) {
	selector, _, err := oneCondition(opNotIn, []string{"a.b"}).VMString("", "", false)
	require.NoError(t, err)
	assert.NotEqual(t, `k="a.b"`, string(selector))
	assert.Equal(t, `k!="a.b"`, string(selector))

	buffer, err := ConvertToPromBuffer(oneCondition(opNotIn, []string{"a.b"}))
	require.NoError(t, err)
	assert.NotEqual(t, `k='a.b'`, promql.MakeOrExpression(buffer))
}

// 只有小写的 in、notin 是别名；大小写不对、带空格或其他拼法仍是不认识的算子，四条渲染路径都具名报错。
func TestNearAliasSpellingsAreStillRefused(t *testing.T) {
	for _, operator := range []string{"IN", "In", "not in", "nin", "not_in", "NOTIN", "in "} {
		for _, values := range [][]string{{"1"}, {"1", "2"}} {
			t.Run(fmt.Sprintf("%q %q", operator, values), func(t *testing.T) {
				_, _, err := oneCondition(operator, values).VMString("rt", "metric", false)
				requireUnsupported(t, err, operator, ConditionStorageVM)

				_, err = ConvertToPromBuffer(oneCondition(operator, values))
				requireUnsupported(t, err, operator, ConditionStorageInfluxDB)

				conditions := Conditions{FieldList: []ConditionField{{DimensionName: strictKey, Operator: operator, Value: values}}}
				_, _, err = conditions.ToProm()
				requireUnsupported(t, err, operator, ConditionStoragePromQL)

				_, err = oneCondition(operator, values).ToPromMatchers(context.Background(), nil)
				requireUnsupported(t, err, operator, ConditionStoragePromQL)
			})
		}
	}
}

// 整条查询：in、notin 落到 VM、InfluxDB 时照常生成查询，不计入不支持算子的计数；落到 ES、Doris 时条件原样交给
// 存储，别名不改写它们看到的算子。
func TestInAndNotInBuildQueriesWithoutRefusal(t *testing.T) {
	mock.Init()
	for operator, want := range map[string]string{opIn: `k="1"`, opNotIn: `k!="1"`} {
		t.Run(operator+" on VM", func(t *testing.T) {
			before := totalConditionOperatorUnsupported(t)
			metric, err := strictQuery(md.VictoriaMetricsStorageType, operator).ToQueryMetric(strictContext(), influxdb.SpaceUid, TsDBs{strictTsDBs()[md.VictoriaMetricsStorageType]})
			require.NoError(t, err)
			require.Len(t, metric.QueryList, 1)
			assert.Equal(t, md.VictoriaMetricsStorageType, metric.QueryList[0].StorageType)
			assert.Contains(t, string(metric.QueryList[0].VmCondition), want+", ")
			assert.Equal(t, before, totalConditionOperatorUnsupported(t))
		})
		t.Run(operator+" on InfluxDB", func(t *testing.T) {
			before := totalConditionOperatorUnsupported(t)
			metric, err := strictQuery(md.InfluxDBStorageType, operator).ToQueryMetric(strictContext(), influxdb.SpaceUid, TsDBs{strictTsDBs()[md.InfluxDBStorageType]})
			require.NoError(t, err)
			require.Len(t, metric.QueryList, 1)
			assert.Equal(t, md.InfluxDBStorageType, metric.QueryList[0].StorageType)
			assert.Equal(t, before, totalConditionOperatorUnsupported(t))
		})
		for _, storage := range []string{md.ElasticsearchStorageType, md.BkSqlStorageType} {
			t.Run(operator+" on "+storage, func(t *testing.T) {
				metric, err := strictQuery(storage, operator).ToQueryMetric(strictContext(), influxdb.SpaceUid, TsDBs{strictTsDBs()[storage]})
				require.NoError(t, err)
				require.Len(t, metric.QueryList, 1)
				assert.Equal(t, md.AllConditions{{{DimensionName: strictKey, Operator: operator, Value: []string{"1"}}}}, metric.QueryList[0].AllConditions)
			})
		}
	}

	// struct_to_promql 和 check 走 ToPromQL
	queryTs := &QueryTs{QueryList: []*Query{strictQuery(md.VictoriaMetricsStorageType, opIn)}, MetricMerge: "a"}
	promQL, err := queryTs.ToPromQL(strictContext())
	require.NoError(t, err)
	assert.Contains(t, promQL, `k="1"`)
}

// 选表剪枝和 3.9.4892 一样不拿 in、notin 排除候选表。
func TestInAndNotInDoNotPruneCandidateTables(t *testing.T) {
	for _, operator := range []string{opIn, opNotIn} {
		possible, err := oneCondition(operator, []string{"1"}).MayMatchLabel(strictKey, "2")
		require.NoError(t, err)
		assert.True(t, possible, operator)
		possible, err = oneCondition(operator, []string{"1"}).MayMatchLabel(strictKey, "1")
		require.NoError(t, err)
		assert.True(t, possible, operator)
	}
}
