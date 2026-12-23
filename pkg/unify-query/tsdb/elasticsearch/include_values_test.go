// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// terms 的 include 只能在它不会排除任何命中文档自己的分组时使用。
// 每个用例的 want 按「命中的文档，host 可能取哪些值」推出：能列全的写出这些值，列不全的为 nil。
// host 可以是数组：一个文档命中时，条件和查询串里选过的每个 host 取值都可能在它里面，都要留下。
func TestIncludeValuesKeepTheGroupsOfEveryHit(t *testing.T) {
	eq := func(name string, values ...string) metadata.ConditionField {
		return metadata.ConditionField{DimensionName: name, Value: values, Operator: metadata.ConditionEqual}
	}
	with := func(condition metadata.ConditionField, edit func(*metadata.ConditionField)) metadata.ConditionField {
		edit(&condition)
		return condition
	}
	keyword := metadata.FieldsMap{"host": {FieldType: KeyWord}, "level": {FieldType: KeyWord}}

	for _, tc := range []struct {
		name       string
		conditions metadata.AllConditions
		query      string
		alias      metadata.FieldAlias
		fields     metadata.FieldsMap
		want       []any
	}{
		{name: "没有条件"},
		{name: "一个分支限制 host", conditions: metadata.AllConditions{{eq("host", "a", "b"), eq("level", "error")}}, want: []any{"a", "b"}},
		{name: "每个分支都限制 host", conditions: metadata.AllConditions{{eq("host", "a")}, {eq("host", "b", "a"), eq("level", "error")}}, want: []any{"a", "b"}},
		{name: "有一个分支不限制 host", conditions: metadata.AllConditions{{eq("host", "a")}, {eq("level", "error")}}},
		{name: "有一个分支没有条件", conditions: metadata.AllConditions{{eq("host", "a")}, {}}},
		{name: "有一个分支排除 host", conditions: metadata.AllConditions{{eq("host", "a")}, {{DimensionName: "host", Value: []string{"b"}, Operator: metadata.ConditionNotEqual}}}},
		{name: "有一个分支用正则", conditions: metadata.AllConditions{{eq("host", "a")}, {{DimensionName: "host", Value: []string{"b.*"}, Operator: metadata.ConditionRegEqual}}}},
		{name: "同一分支里等于和正则都有", conditions: metadata.AllConditions{{eq("host", "a"), {DimensionName: "host", Value: []string{"a.*"}, Operator: metadata.ConditionRegEqual}}}},
		{name: "同一分支里等于和不等于都有", conditions: metadata.AllConditions{{eq("host", "a"), {DimensionName: "host", Value: []string{"b"}, Operator: metadata.ConditionNotEqual}}}, want: []any{"a"}},
		{name: "同一分支里等于和存在都有", conditions: metadata.AllConditions{{eq("host", "a"), {DimensionName: "host", Value: []string{""}, Operator: metadata.ConditionExisted}}}, want: []any{"a"}},
		{name: "有一个分支只要求存在", conditions: metadata.AllConditions{{eq("host", "a")}, {{DimensionName: "host", Value: []string{""}, Operator: metadata.ConditionExisted}}}},
		{name: "同一分支里等于和包含都有", conditions: metadata.AllConditions{{eq("host", "a"), {DimensionName: "host", Value: []string{"b"}, Operator: metadata.ConditionContains}}}},
		{name: "同一分支里等于和大于都有", conditions: metadata.AllConditions{{eq("host", "a"), {DimensionName: "host", Value: []string{"a"}, Operator: metadata.ConditionGt}}}},
		{name: "前缀", conditions: metadata.AllConditions{{with(eq("host", "web"), func(c *metadata.ConditionField) { c.IsPrefix = true })}}},
		{name: "通配", conditions: metadata.AllConditions{{with(eq("host", "web*"), func(c *metadata.ConditionField) { c.IsWildcard = true })}}},
		{name: "取值里有空", conditions: metadata.AllConditions{{eq("host", "", "a")}}},
		{name: "只有空", conditions: metadata.AllConditions{{eq("host", "")}}},

		{name: "查询串限制 host", query: `host:a AND level:error`, want: []any{"a"}},
		{name: "查询串里 host 列出几个值", query: `host:(a OR "b") AND level:error`, want: []any{"a", "b"}},
		{name: "查询串的另一个分支不限制 host", query: `host:a OR level:error`},
		{name: "查询串里有一个值是通配", query: `host:(a OR web*)`},
		{name: "查询串里有一个值是正则", query: `host:a OR host:/web.*/`},
		{name: "查询串里有一个值是空", query: `host:a OR host:""`},
		{name: "查询串不等于", query: `host:!=a`},
		{name: "查询串大于等于", query: `host:>=a`},
		{name: "查询串里有一个值带比较", query: `host:a OR host:>b`},
		{name: "查询串模糊匹配", query: `host:web~1`},
		{name: "查询串取反", query: `NOT host:a`},
		{name: "查询串解析不了", query: `host:a AND (level:error`},
		{name: "查询串里等于和范围都有", query: `host:a AND host:[a TO c]`},
		{name: "查询串里等于和取反都有", query: `host:a AND NOT host:b`, want: []any{"a"}},

		{name: "条件限制不住而查询串限制得住", conditions: metadata.AllConditions{{eq("host", "a")}, {eq("level", "error")}}, query: `host:b`, want: []any{"a", "b"}},
		{name: "条件限制不住而查询串只有取反", conditions: metadata.AllConditions{{eq("host", "a")}, {eq("level", "error")}}, query: `NOT host:b`},
		{name: "查询串限制不住而条件限制得住", conditions: metadata.AllConditions{{eq("host", "a")}}, query: `host:b OR level:error`, want: []any{"a", "b"}},
		{name: "条件限制得住而查询串还选了通配", conditions: metadata.AllConditions{{eq("host", "a")}}, query: `host:(b OR web*)`},
		{name: "条件限制得住而查询串在别的分支选了正则", conditions: metadata.AllConditions{{eq("host", "a")}}, query: `level:error OR (host:/b.*/ AND level:warn)`},
		{name: "查询串限制得住而条件有一个分支选了前缀", conditions: metadata.AllConditions{{with(eq("host", "web"), func(c *metadata.ConditionField) { c.IsPrefix = true })}, {eq("level", "error")}}, query: `host:a`},
		{name: "条件限制得住而查询串取反两次", conditions: metadata.AllConditions{{eq("host", "a")}}, query: `NOT (level:error AND NOT host:b)`, want: []any{"a", "b"}},
		{name: "条件限制得住而查询串解析不了", conditions: metadata.AllConditions{{eq("host", "a")}}, query: `level:error AND (`, want: []any{"a"}},
		{name: "两边都限制", conditions: metadata.AllConditions{{eq("host", "a", "b")}}, query: `host:b OR host:c`, want: []any{"a", "b", "c"}},

		{name: "一个分支写别名一个写原名", alias: metadata.FieldAlias{"alias": "host"}, conditions: metadata.AllConditions{{eq("alias", "a")}, {eq("host", "b")}}, want: []any{"a", "b"}},
		{name: "没有字段类型", conditions: metadata.AllConditions{{eq("host", "a")}}, fields: metadata.FieldsMap{}, want: []any{"a"}},
		{name: "字段表里没有这个字段", conditions: metadata.AllConditions{{eq("host", "a")}}, fields: metadata.FieldsMap{"level": {FieldType: KeyWord}}, want: []any{"a"}},
		{name: "数值字段", conditions: metadata.AllConditions{{eq("host", "200")}}, fields: metadata.FieldsMap{"host": {FieldType: Long}}, want: []any{"200"}},
		{name: "字段归一化取值", conditions: metadata.AllConditions{{eq("host", "A")}}, fields: metadata.FieldsMap{"host": {FieldType: KeyWord, WildcardCase: metadata.WildcardFieldNormalization}}},
		{name: "部分索引归一化取值", conditions: metadata.AllConditions{{eq("host", "A")}}, fields: metadata.FieldsMap{"host": {FieldType: KeyWord,
			WildcardIndexGroups: map[metadata.WildcardCase][]string{metadata.WildcardFieldNormalization: {"b"}}}}},
		{name: "固定值字段", conditions: metadata.AllConditions{{eq("host", "a*")}}, fields: metadata.FieldsMap{"host": {FieldType: "constant_keyword"}}},
		{name: "布尔字段", conditions: metadata.AllConditions{{eq("host", "true")}}, fields: metadata.FieldsMap{"host": {FieldType: "boolean"}}, want: []any{"true"}},
		{name: "日期字段", query: `host:"2024-01-01"`, fields: metadata.FieldsMap{"host": {FieldType: Date}}},
		{name: "浮点字段", conditions: metadata.AllConditions{{eq("host", "0.1")}}, fields: metadata.FieldsMap{"host": {FieldType: "float"}}},
		{name: "IP 字段", conditions: metadata.AllConditions{{eq("host", "192.0.2.0/24")}}, fields: metadata.FieldsMap{"host": {FieldType: "ip"}}},
		{name: "各索引类型不同", conditions: metadata.AllConditions{{eq("host", "200")}}, fields: metadata.FieldsMap{"host": {FieldType: Long, HasMixedTypes: true}}},
		{name: "分词字段", conditions: metadata.AllConditions{{eq("host", "a b")}}, fields: metadata.FieldsMap{"host": {FieldType: Text, IsAnalyzed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := metadata.InitHashID(context.Background())
			fields := tc.fields
			if fields == nil {
				fields = keyword
			}
			query := &metadata.Query{
				Field: "value", AllConditions: tc.conditions, QueryString: tc.query, FieldAlias: tc.alias,
				Aggregates: metadata.Aggregates{{Name: Count, Dimensions: []string{"host"}}},
			}
			factory := newSeriesFormatFactory(ctx, query, fields, time.Unix(0, 0), time.Unix(60, 0), "millisecond", 10)
			_, aggregation, err := factory.EsAgg(query.Aggregates)
			require.NoError(t, err)
			source, err := aggregation.Source()
			require.NoError(t, err)
			encoded, err := json.Marshal(source)
			require.NoError(t, err)
			var got struct {
				Terms struct {
					Include []any `json:"include"`
				} `json:"terms"`
			}
			require.NoError(t, json.Unmarshal(encoded, &got))
			require.Equal(t, tc.want, got.Terms.Include, "%s", encoded)
		})
	}
}
