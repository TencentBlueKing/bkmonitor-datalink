// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sql_expr

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

func TestNormalizeDorisFieldName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "完整反引号标识符",
			input:    "`log`",
			expected: "log",
		},
		{
			name:     "前后空白",
			input:    " `serverIp` ",
			expected: "serverIp",
		},
		{
			name:     "对象访问不剥 root 反引号",
			input:    "`dimensions`['pipelineName']",
			expected: "`dimensions`['pipelineName']",
		},
		{
			name:     "包含内部反引号时保持原样",
			input:    "`a``b`",
			expected: "`a``b`",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, normalizeDorisFieldName(tt.input))
		})
	}
}

func TestDorisSQLExpr_ParserSearchAfter(t *testing.T) {
	expr := NewSQLExpr(Doris).
		WithInternalFields("dtEventTimeStamp", "gseIndex").
		WithFieldsMap(metadata.FieldsMap{
			"dtEventTimeStamp": {FieldType: DorisTypeBigInt},
			"level":            {FieldType: DorisTypeString},
			"gseIndex":         {FieldType: DorisTypeDouble},
			"enabled":          {FieldType: DorisTypeBoolean},
			"eventDate":        {FieldType: "DATEV2"},
			"eventTime":        {FieldType: "DATETIMEV2(6)"},
		})

	tests := []struct {
		name   string
		orders metadata.Orders
		values []any
		want   string
		err    string
	}{
		{
			name: "mixed order and scalar types",
			orders: metadata.Orders{
				{Name: FieldTime, Ast: false},
				{Name: "level", Ast: false},
				{Name: "gseIndex", Ast: true},
			},
			values: []any{json.Number("1743465646224"), "warning", 4281730.5},
			want:   "((`dtEventTimeStamp` < 1743465646224 OR `dtEventTimeStamp` IS NULL) OR (`dtEventTimeStamp` = 1743465646224 AND (`level` < 'warning' OR `level` IS NULL)) OR (`dtEventTimeStamp` = 1743465646224 AND `level` = 'warning' AND `gseIndex` > 4.2817305e+06))",
		},
		{
			name: "preserve large integer",
			orders: metadata.Orders{
				{Name: "dtEventTimeStamp", Ast: false},
			},
			values: []any{json.Number("11198970968214182562")},
			want:   "((`dtEventTimeStamp` < 11198970968214182562 OR `dtEventTimeStamp` IS NULL))",
		},
		{
			name: "boolean value",
			orders: metadata.Orders{
				{Name: "enabled", Ast: true},
			},
			values: []any{true},
			want:   "((`enabled` > TRUE))",
		},
		{
			name: "Doris V2 date values",
			orders: metadata.Orders{
				{Name: "eventDate", Ast: true},
				{Name: "eventTime", Ast: false},
			},
			values: []any{"2026-08-28", "2026-08-28 13:05:42.123456"},
			want:   "((`eventDate` > '2026-08-28') OR (`eventDate` = '2026-08-28' AND (`eventTime` < '2026-08-28 13:05:42.123456' OR `eventTime` IS NULL)))",
		},
		{
			name: "ascending null cursor includes non-null values",
			orders: metadata.Orders{
				{Name: "level", Ast: true},
			},
			values: []any{nil},
			want:   "((`level` IS NOT NULL))",
		},
		{
			name: "descending cursor includes trailing null values",
			orders: metadata.Orders{
				{Name: "level", Ast: false},
			},
			values: []any{"warning"},
			want:   "((`level` < 'warning' OR `level` IS NULL))",
		},
		{
			name: "descending null cursor has no following values",
			orders: metadata.Orders{
				{Name: "level", Ast: false},
			},
			values: []any{nil},
			want:   "FALSE",
		},
		{
			name: "null cursor preserves following sort fields",
			orders: metadata.Orders{
				{Name: "level", Ast: true},
				{Name: "gseIndex", Ast: true},
			},
			values: []any{nil, 7},
			want:   "((`level` IS NOT NULL) OR (`level` IS NULL AND `gseIndex` > 7))",
		},
		{
			name: "value count mismatch",
			orders: metadata.Orders{
				{Name: "level", Ast: true},
				{Name: "gseIndex", Ast: true},
			},
			values: []any{"info"},
			err:    "search_after values count 1 does not match order fields count 2",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := expr.ParserSearchAfter(test.orders, test.values)
			if test.err != "" {
				assert.EqualError(t, err, test.err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestDorisSQLExprDimTransformQuotedField(t *testing.T) {
	expr := NewSQLExpr(Doris).(*DorisSQLExpr)
	expr.WithFieldsMap(metadata.FieldsMap{
		"log": {FieldType: DorisTypeText},
	})

	field, as := expr.dimTransform("`log`")
	assert.Equal(t, "`log`", field)
	assert.Empty(t, as)
}

func TestDorisSQLExpr_ParserQueryString(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
		err   string
	}{
		{
			name:  "simple match",
			input: "name:test",
			want:  "`name` = 'test'",
		},
		{
			name:  "one word",
			input: "test",
			want:  "`log` MATCH_PHRASE 'test'",
			// err:   "doris 不支持全字段检索: test",
		},
		{
			name:  "complex nested query",
			input: "(a:1 AND (b:2 OR c:3)) OR NOT d:4",
			want:  "(`a` = '1' AND (`b` = '2' OR `c` = '3')) OR `d` != '4'",
		},
		{
			name:  "trailing operators ignored",
			input: "name:test AND OR",
			want:  "`name` = 'test' AND `log` MATCH_PHRASE 'OR'",
		},
		{
			name:  "empty input",
			input: "",
		},
		{
			name:  "OR expression with multiple terms",
			input: "a:1 OR b:2 OR c:3",
			want:  "`a` = '1' OR `b` = '2' OR `c` = '3'",
		},
		{
			name:  "mixed AND/OR with proper precedence",
			input: "a:1 AND b:2 OR c:3",
			want:  "`a` = '1' AND `b` = '2' OR `c` = '3'",
		},
		{
			name:  "exact match with quotes",
			input: "name:\"exact match\"",
			want:  "`name` = 'exact match'",
		},
		{
			name:  "numeric equality",
			input: "age:25",
			want:  "`age` = '25'",
		},
		{
			name:  "date range query",
			input: "timestamp:[2023-01-01 TO 2023-12-31]",
			want:  "`timestamp` >= '2023-01-01' AND `timestamp` <= '2023-12-31'",
		},
		{
			name:  "invalid field name",
			input: "123field:value",
			want:  "`123field` = 'value'",
		},
		{
			name:  "text filter",
			input: "text:value",
			want:  "`text` MATCH_PHRASE 'value'",
		},
		{
			name:  "object field",
			input: "__ext.container_name: value",
			want:  "CAST(__ext['container_name'] AS STRING) = 'value'",
		},
		{
			name:  "start",
			input: "a: >100",
			want:  "`a` > '100'",
		},
		{
			name:  "start-2",
			input: "a:>=100",
			want:  "`a` >= '100'",
		},
		{
			name:  "end",
			input: "a: <100",
			want:  "`a` < '100'",
		},
		{
			name:  "end-2",
			input: "a:<=100",
			want:  "`a` <= '100'",
		},
		{
			name:  "array string",
			input: `events.attributes.exception.type: "error"`,
			want:  "CAST(events['attributes']['exception.type'] AS TEXT ARRAY) = 'error'",
		},
	}

	ctx := metadata.InitHashID(context.Background())

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx = metadata.InitHashID(ctx)

			got, err := NewSQLExpr(Doris).WithFieldsMap(metadata.FieldsMap{
				"log": {
					FieldType:  DorisTypeText,
					IsAnalyzed: true,
				},
				"a": {
					FieldType: DorisTypeString,
				},
				"b": {
					FieldType: DorisTypeString,
				},
				"c": {
					FieldType: DorisTypeString,
				},
				"d": {
					FieldType: DorisTypeString,
				},
				"age": {
					FieldType: DorisTypeInt,
				},
				"timestamp": {
					FieldType: DorisTypeDate,
				},
				"123field": {
					FieldType: DorisTypeDate,
				},
				"name": {
					FieldType: DorisTypeString,
				},
				"text": {
					FieldType:  DorisTypeText,
					IsAnalyzed: true,
				},
				"__ext.container_name": {
					FieldType: DorisTypeString,
				},
				"events.attributes.exception.type": {
					FieldType: fmt.Sprintf(DorisTypeArray, DorisTypeText),
				},
			}).WithEncode(func(s string) string {
				return fmt.Sprintf("`%s`", s)
			}).ParserQueryString(ctx, tt.input)
			if err != nil {
				assert.Equal(t, tt.err, err.Error())
				return
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDorisSQLExpr_ParserAllConditions 单元测试
func TestDorisSQLExpr_ParserAllConditions(t *testing.T) {
	tests := []struct {
		name      string
		exprType  string
		condition metadata.AllConditions
		want      string
		wantErr   error
	}{
		{
			name: "doris test multi object field condition",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field.name",
						Value:         []string{"What's UP"},
						Operator:      metadata.ConditionEqual,
					},
					{
						DimensionName: "tag.city.town.age",
						Value:         []string{"test"},
						Operator:      metadata.ConditionNotEqual,
					},
				},
			},
			want: `CAST(object['field']['name'] AS STRING) = 'What''s UP' AND CAST(tag['city']['town']['age'] AS TINYINT) != 'test'`,
		},
		{
			name: "doris test object field condition",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"What's UP"},
						Operator:      metadata.ConditionContains,
					},
				},
				{
					{
						DimensionName: "object.field",
						Value:         []string{"What's UP"},
						Operator:      metadata.ConditionEqual,
					},
					{
						DimensionName: "tag",
						Value:         []string{"test"},
						Operator:      metadata.ConditionNotEqual,
					},
				},
			},
			want: "(CAST(object['field'] AS STRING) LIKE '%What''s UP%' OR CAST(object['field'] AS STRING) = 'What''s UP' AND `tag` != 'test')",
		},
		{
			name: "doris test object field condition",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"What's UP"},
						Operator:      metadata.ConditionEqual,
						IsPrefix:      true,
					},
					{
						DimensionName: "tag",
						Value:         []string{"test"},
						Operator:      metadata.ConditionNotEqual,
						IsSuffix:      true,
					},
				},
			},
			want: "CAST(object['field'] AS STRING) MATCH_PHRASE_PREFIX 'What''s UP' AND `tag` NOT MATCH_PHRASE_EDGE 'test'",
		},
		{
			name: "doris t8est text field wildcard use *",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"*partial*"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "CAST(object['field'] AS STRING) LIKE '%partial%'",
		},
		{
			name: "doris t8est text field wildcard use *",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"*pa*tial*"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "CAST(object['field'] AS STRING) LIKE '%pa%tial%'",
		},
		{
			name: "doris t8est text field wildcard use ?",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"*pa*tial?"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "CAST(object['field'] AS STRING) LIKE '%pa%tial_'",
		},
		{
			name: "doris t8est text field wildcard use ?",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "object.field",
						Value:         []string{"*pa\\*tial?"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "CAST(object['field'] AS STRING) LIKE '%pa\\\\*tial_'",
		},
		{
			name: "doris test OR condition",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "status",
						Value:         []string{"running"},
						Operator:      metadata.ConditionEqual,
					},
				},
				{
					{
						DimensionName: "code",
						Value:         []string{"500"},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "(`status` = 'running' OR `code` = '500')",
		},
		{
			name: "doris test numeric field without cast",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "cpu_usage",
						Value:         []string{"80"},
						Operator:      metadata.ConditionGt,
					},
				},
			},
			want: "`cpu_usage` > 80",
		},
		{
			name: "test IN operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "env",
						Value:         []string{"prod", "test"},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "`env` IN ('prod', 'test')",
		},
		{
			name: "test IN operator with wildcard and no *",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "env",
						Value:         []string{"prod", "test"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "(`env` LIKE 'prod' OR `env` LIKE 'test')",
		},
		{
			name: "doris test empty value",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "host",
						Value:         []string{},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "",
		},
		{
			name: "doris test invalid operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "time",
						Value:         []string{"2023"},
						Operator:      "unknown",
					},
				},
			},
			wantErr: fmt.Errorf("unknown operator unknown"),
		},
		{
			name: "doris array text eq",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "events.attributes.exception.type",
						Value:         []string{"errorString"},
						Operator:      "ne",
						IsWildcard:    false,
					},
				},
			},
			want: `ARRAY_CONTAINS(CAST(events['attributes']['exception.type'] AS TEXT ARRAY), 'errorString') != 1`,
		},
		{
			name: "doris 条件合并",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "lt",
					}, {
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "eq",
					}, {
						DimensionName: "iterationIndex",
						Value: []string{
							"11",
						},
						Operator: "lt",
					}, {
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "eq",
					}, {
						DimensionName: "iterationIndex",
						Value: []string{
							"11",
						},
						Operator: "eq",
					}, {
						DimensionName: "dtEventTimeStamp",
						Value: []string{
							"1760514288000",
						},
						Operator: "lt",
					}, {
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
			},
			want: "`serverIp` = '127.0.0.1' AND `path` = '/var/host/data/bcs/lib/docker/containers/npc/npc-json.log' AND CAST(__ext['container_id'] AS STRING) = 'npc' AND (`gseIndex` < 101010 OR `gseIndex` = '101010' AND `iterationIndex` < 11 OR `gseIndex` = '101010' AND `iterationIndex` = '11' AND `dtEventTimeStamp` < 1760514288000)",
		},
		{
			name: "unknown field in fieldsMap should use NULL = instead of NULL MATCH_PHRASE",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.labels.k8s_app",
						Value:         []string{"zonesvr", "scenesvr", "homesvr"},
						Operator:      metadata.ConditionContains,
					},
					{
						DimensionName: "loglevel",
						Value:         []string{"INFO", "WARN", "ERROR"},
						Operator:      metadata.ConditionContains,
					},
					{
						DimensionName: "__ext.io_kubernetes_pod_namespace",
						Value:         []string{"nrc-prod"},
						Operator:      metadata.ConditionContains,
					},
				},
			},
			// __ext.labels.k8s_app 和 __ext.io_kubernetes_pod_namespace 均不在 fieldsMap 中
			// key == metadata.Null，生成 NULL = 'xxx' 而不是 NULL MATCH_PHRASE 'xxx'
			want: "(NULL = 'zonesvr' OR NULL = 'scenesvr' OR NULL = 'homesvr') AND (`loglevel` MATCH_PHRASE 'INFO' OR `loglevel` MATCH_PHRASE 'WARN' OR `loglevel` MATCH_PHRASE 'ERROR') AND NULL = 'nrc-prod'",
		},
		{
			name: "none_exist_field_with_contains_operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.nonexist_field",
						Value:         []string{"test"},
						Operator:      metadata.ConditionContains,
					},
				},
			},
			// 字段不存在时，key == metadata.Null，应生成 NULL = 'test'
			want: "NULL = 'test'",
		},
		{
			name: "none_exist_field_with_isPrefix_contains_operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.nonexist_field",
						Value:         []string{"test"},
						Operator:      metadata.ConditionContains,
						IsPrefix:      true,
					},
				},
			},
			// 字段不存在时，key == metadata.Null，应生成 NULL = 'test*'
			want: "NULL = 'test*'",
		},
		{
			name: "none_exist_field_with_isSuffix_contains_operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.nonexist_field",
						Value:         []string{"test"},
						Operator:      metadata.ConditionContains,
						IsSuffix:      true,
					},
				},
			},
			// 字段不存在时，key == metadata.Null，应生成 NULL = '*test'
			want: "NULL = '*test'",
		},
		{
			name: "none_exist_field_with_not_contains_operator",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.nonexist_field",
						Value:         []string{"test"},
						Operator:      metadata.ConditionNotContains,
					},
				},
			},
			// 字段不存在时，key == metadata.Null，应生成 NULL != 'test'
			want: "NULL != 'test'",
		},
		{
			name: "none_exist_field_with_isPrefix_and_isAnalyzed_field",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "__ext.nonexist_field",
						Value:         []string{"test"},
						Operator:      metadata.ConditionContains,
						IsPrefix:      true,
					},
				},
			},
			// 字段不存在时，key == metadata.Null，应生成 NULL = 'test*'
			want: "NULL = 'test*'",
		},
		{
			name: "doris 条件合并 - 有个全都是公共条件",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "lt",
					}, {
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "eq",
					},
					{
						DimensionName: "iterationIndex",
						Value: []string{
							"11",
						},
						Operator: "lt",
					},
					{
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					},
					{
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					},
					{
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
				{
					{
						DimensionName: "gseIndex",
						Value: []string{
							"101010",
						},
						Operator: "eq",
					}, {
						DimensionName: "iterationIndex",
						Value: []string{
							"11",
						},
						Operator: "eq",
					}, {
						DimensionName: "dtEventTimeStamp",
						Value: []string{
							"1760514288000",
						},
						Operator: "lt",
					}, {
						DimensionName: "serverIp",
						Value: []string{
							"127.0.0.1",
						},
						Operator: "eq",
					}, {
						DimensionName: "path",
						Value: []string{
							"/var/host/data/bcs/lib/docker/containers/npc/npc-json.log",
						},
						Operator: "eq",
					}, {
						DimensionName: "__ext.container_id",
						Value: []string{
							"npc",
						},
						Operator: "eq",
					},
				},
			},
			want: "`serverIp` = '127.0.0.1' AND `path` = '/var/host/data/bcs/lib/docker/containers/npc/npc-json.log' AND CAST(__ext['container_id'] AS STRING) = 'npc'",
		},
		{
			name:     "TSpider 分词字段等于使用等号",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"error"},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "`message` = 'error'",
		},
		{
			name:     "TSpider 分词字段不等于使用不等号",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"debug"},
						Operator:      metadata.ConditionNotEqual,
					},
				},
			},
			want: "`message` != 'debug'",
		},
		{
			name:     "TSpider 分词字段包含使用等号组合",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "level",
						Value:         []string{"error", "warn"},
						Operator:      metadata.ConditionContains,
					},
				},
			},
			want: "(`level` = 'error' OR `level` = 'warn')",
		},
		{
			name:     "TSpider 分词字段前缀匹配使用等号",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"err"},
						Operator:      metadata.ConditionEqual,
						IsPrefix:      true,
					},
				},
			},
			want: "`message` = 'err'",
		},
		{
			name:     "TSpider 非分词字段仍使用等号",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "host",
						Value:         []string{"server1"},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "`host` = 'server1'",
		},
		{
			name:     "TSpider 分词字段通配包含使用 LIKE",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"*err*"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "`message` LIKE '%err%'",
		},
		{
			name:     "TSpider 分词字段通配不包含使用 NOT LIKE",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"*debug*"},
						Operator:      metadata.ConditionNotContains,
						IsWildcard:    true,
					},
				},
			},
			want: "`message` NOT LIKE '%debug%'",
		},
		{
			name:     "TSpider 分词字段非通配仍使用等号",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "message",
						Value:         []string{"error"},
						Operator:      metadata.ConditionEqual,
					},
				},
			},
			want: "`message` = 'error'",
		},
		{
			name:     "TSpider 非分词字段通配包含使用 LIKE",
			exprType: TSpider,
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "host",
						Value:         []string{"*srv*"},
						Operator:      metadata.ConditionContains,
						IsWildcard:    true,
					},
				},
			},
			want: "`host` LIKE '%srv%'",
		},
		{
			name: "doris 不分词字段 contains 按子串匹配并转义 LIKE 元字符",
			condition: metadata.AllConditions{
				{
					{
						DimensionName: "host",
						Value:         []string{"Go", `a_b%c\`},
						Operator:      metadata.ConditionContains,
					},
					{
						DimensionName: "host",
						Value:         []string{"Task"},
						Operator:      metadata.ConditionNotContains,
					},
				},
			},
			want: "(`host` LIKE '%Go%' OR `host` LIKE '%a\\\\_b\\\\%c\\\\\\\\%') AND `host` NOT LIKE '%Task%'",
		},
	}

	fieldsMap := metadata.FieldsMap{
		"object.field":                     {FieldType: DorisTypeString},
		"object.field.name":                {FieldType: DorisTypeString},
		"tag.city.town.age":                {FieldType: DorisTypeTinyInt},
		"events.attributes.exception.type": {FieldType: fmt.Sprintf(DorisTypeArray, DorisTypeText)},
		"events.timestamp":                 {FieldType: fmt.Sprintf(DorisTypeArray, DorisTypeBigInt)},
		"__ext.container_id":               {FieldType: DorisTypeString},
		"tag":                              {FieldType: DorisTypeString},
		"status":                           {FieldType: DorisTypeString},
		"env":                              {FieldType: DorisTypeString},
		"serverIp":                         {FieldType: DorisTypeString},
		"path":                             {FieldType: DorisTypeString},
		"gseIndex":                         {FieldType: DorisTypeInt},
		"dtEventTimeStamp":                 {FieldType: DorisTypeDate},
		"iterationIndex":                   {FieldType: DorisTypeInt},
		"code":                             {FieldType: DorisTypeInt},
		"cpu_usage":                        {FieldType: DorisTypeInt},
		"text":                             {FieldType: DorisTypeText, IsAnalyzed: true},
		"loglevel":                         {FieldType: DorisTypeText, IsAnalyzed: true},
		"message":                          {FieldType: DorisTypeText, IsAnalyzed: true},
		"level":                            {FieldType: DorisTypeText, IsAnalyzed: true},
		"host":                             {FieldType: DorisTypeString},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exprType := tt.exprType
			if exprType == "" {
				exprType = Doris
			}
			e := NewSQLExpr(exprType).WithFieldsMap(fieldsMap)
			if exprType == TSpider {
				e = e.WithEncode(func(s string) string {
					return "`" + s + "`"
				})
			}

			got, err := e.ParserAllConditions(tt.condition)
			if err != nil {
				assert.Equal(t, tt.wantErr, err)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDorisSQLExpr_ContainsUsesPhysicalFieldOption(t *testing.T) {
	fieldsMap := metadata.FieldsMap{
		"log":  {FieldType: DorisTypeText, IsAnalyzed: true},
		"host": {FieldType: DorisTypeString},
	}
	for name, c := range map[string]struct {
		field, op, want string
	}{
		"别名指向分词字段 contains":  {"message", metadata.ConditionContains, "`log` MATCH_PHRASE 'error'"},
		"别名指向分词字段 ncontains": {"message", metadata.ConditionNotContains, "`log` NOT MATCH_PHRASE 'error'"},
		"反引号分词字段 contains":   {"`log`", metadata.ConditionContains, "`log` MATCH_PHRASE 'error'"},
		"反引号分词字段 ncontains":  {"`log`", metadata.ConditionNotContains, "`log` NOT MATCH_PHRASE 'error'"},
		"别名指向不分词字段 contains": {"hostname", metadata.ConditionContains, "`host` LIKE '%error%'"},
		"反引号不分词字段 ncontains": {"`host`", metadata.ConditionNotContains, "`host` NOT LIKE '%error%'"},
	} {
		t.Run(name, func(t *testing.T) {
			e := NewSQLExpr(Doris).WithFieldsMap(fieldsMap).WithFieldAlias(metadata.FieldAlias{"message": "log", "hostname": "host"})
			got, err := e.ParserAllConditions(metadata.AllConditions{{{DimensionName: c.field, Value: []string{"error"}, Operator: c.op}}})
			assert.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

// TestDorisSQLExpr_ParserAggregatesAndOrders_ValueFieldIgnore 字段匹配时空/SelectIndex 应被忽略为 *，避免 COUNT(NULL) 导致 _value_ 恒为 0
func TestDorisSQLExpr_ParserAggregatesAndOrders_ValueFieldIgnore(t *testing.T) {
	fieldsMap := metadata.FieldsMap{
		"dtEventTimeStamp": {FieldType: DorisTypeBigInt},
		"log":              {FieldType: DorisTypeString},
	}
	encode := func(s string) string { return "`" + s + "`" }

	t.Run("valueField 为空时生成 COUNT(*) 而非 COUNT(NULL)", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", "").
			WithFieldsMap(fieldsMap).
			WithEncode(encode)
		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(
			nil,
			metadata.Aggregates{{Name: "count", Dimensions: []string{}}},
			metadata.Orders{},
		)
		assert.NoError(t, err)
		assert.NotEmpty(t, selectFields)
		valueExpr := ""
		for _, s := range selectFields {
			if strings.Contains(s, "AS `"+Value+"`") {
				valueExpr = s
				break
			}
		}
		assert.Equal(t, "COUNT(*) AS `"+Value+"`", valueExpr, "空 valueField 应使用 COUNT(*)")
		assert.NotContains(t, valueExpr, "COUNT(NULL)", "不得生成 COUNT(NULL)")
	})

	t.Run("valueField 为 SelectIndex(_index) 时生成 COUNT(*) 而非 COUNT(NULL)", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", SelectIndex).
			WithFieldsMap(fieldsMap).
			WithEncode(encode)
		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(
			nil,
			metadata.Aggregates{{Name: "count", Dimensions: []string{}}},
			metadata.Orders{},
		)
		assert.NoError(t, err)
		assert.NotEmpty(t, selectFields)
		valueExpr := ""
		for _, s := range selectFields {
			if strings.Contains(s, "AS `"+Value+"`") {
				valueExpr = s
				break
			}
		}
		assert.Equal(t, "COUNT(*) AS `"+Value+"`", valueExpr, "SelectIndex 应被忽略为 *，生成 COUNT(*)")
		assert.NotContains(t, valueExpr, "COUNT(NULL)", "不得生成 COUNT(NULL)")
	})

	t.Run("valueField 为 FieldTime(_time) 时使用内置时间字段替换", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", FieldTime).
			WithFieldsMap(fieldsMap).
			WithEncode(encode)
		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(
			nil,
			metadata.Aggregates{{Name: "count", Dimensions: []string{}}},
			metadata.Orders{},
		)
		assert.NoError(t, err)
		assert.NotEmpty(t, selectFields)
		valueExpr := ""
		for _, s := range selectFields {
			if strings.Contains(s, "AS `"+Value+"`") {
				valueExpr = s
				break
			}
		}
		assert.Equal(t, "COUNT(`dtEventTimeStamp`) AS `"+Value+"`", valueExpr, "FieldTime 应替换为内置时间字段")
		assert.NotContains(t, valueExpr, "COUNT(NULL)", "不得生成 COUNT(NULL)")
	})

	t.Run("valueField 为 SelectAll(*) 时生成 COUNT(*)", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", SelectAll).
			WithFieldsMap(fieldsMap).
			WithEncode(encode)
		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(
			nil,
			metadata.Aggregates{{Name: "count", Dimensions: []string{}}},
			metadata.Orders{},
		)
		assert.NoError(t, err)
		assert.NotEmpty(t, selectFields)
		valueExpr := ""
		for _, s := range selectFields {
			if strings.Contains(s, "AS `"+Value+"`") {
				valueExpr = s
				break
			}
		}
		assert.Equal(t, "COUNT(*) AS `"+Value+"`", valueExpr, "SelectAll 应生成 COUNT(*)")
	})

	t.Run("valueField 为真实存在字段时使用该字段聚合", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", "log").
			WithFieldsMap(fieldsMap).
			WithEncode(encode)
		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(
			nil,
			metadata.Aggregates{{Name: "count", Dimensions: []string{}}},
			metadata.Orders{},
		)
		assert.NoError(t, err)
		valueExpr := ""
		for _, s := range selectFields {
			if strings.Contains(s, "AS `"+Value+"`") {
				valueExpr = s
				break
			}
		}
		assert.Equal(t, "COUNT(`log`) AS `"+Value+"`", valueExpr)
	})
}

func TestDorisEventMissingStringGroup(t *testing.T) {
	expr := NewSQLExpr(Doris).WithInternalFields("dtEventTimeStamp", "tokens").
		WithFieldsMap(metadata.FieldsMap{
			"tokens": {FieldType: "BIGINT"}, "service": {FieldType: "varchar(128)"},
			"ext.team": {FieldType: "TEXT"}, "priority": {FieldType: "INT"},
		}).WithFieldAlias(metadata.FieldAlias{"app": "service"}).
		WithEncode(func(name string) string { return strings.ReplaceAll(name, ".", "_") })
	for _, method := range []string{"sum", "count", "min", "max", "avg"} {
		t.Run(method, func(t *testing.T) {
			agg := metadata.Aggregate{Name: method, MergeByTarget: true, Dimensions: []string{"app", "ext.team", "priority"}}
			selects, groups, orders, _, _, err := expr.ParserAggregatesAndOrders(nil, metadata.Aggregates{agg}, metadata.Orders{{Name: "app"}, {Name: "priority"}})
			require.NoError(t, err)
			require.Equal(t, "COALESCE(`service`, ' ') AS `app`", selects[0])
			require.Equal(t, "COALESCE(`service`, ' ')", groups[0])
			require.Contains(t, groups[1], "COALESCE(CAST(")
			require.Equal(t, groups[1]+" AS `ext_team`", selects[1])
			require.Equal(t, "`priority`", groups[2])
			require.Equal(t, []string{groups[0] + " DESC", "`priority` DESC"}, orders)

			agg.MergeByTarget = false
			_, groups, _, _, _, err = expr.ParserAggregatesAndOrders(nil, metadata.Aggregates{agg}, nil)
			require.NoError(t, err)
			require.NotContains(t, strings.Join(groups, ", "), "COALESCE")
		})
	}
}

func TestDorisEventAverageProjectionAndOrder(t *testing.T) {
	expr := NewSQLExpr(Doris).(*DorisSQLExpr).
		WithInternalFields("ts", "tokens").
		WithFieldsMap(metadata.FieldsMap{
			"tokens":           {FieldType: DorisTypeBigInt},
			"__bk_avg_count__": {FieldType: DorisTypeString},
		}).
		WithEncode(func(s string) string { return s })
	agg := metadata.Aggregate{Name: "avg", MergeByTarget: true, Dimensions: []string{"__bk_avg_count__"}}
	fields, _, order, _, _, err := expr.ParserAggregatesAndOrders(nil, metadata.Aggregates{agg}, metadata.Orders{{Name: FieldValue}})
	require.NoError(t, err)
	assert.Contains(t, fields, "COALESCE(`__bk_avg_count__`, ' ') AS `__bk_avg_count__`")
	assert.Contains(t, fields, "COUNT(`tokens`) AS `__bk_avg_count___`")
	assert.Contains(t, fields, "SUM(`tokens`) AS `_value_`")
	assert.Equal(t, []string{"AVG(`tokens`) DESC"}, order)
}

func TestDorisSQLExpr_ParserAggregatesAndOrders_ShardKeyTimeBucketFallback(t *testing.T) {
	encode := func(s string) string { return "`" + s + "`" }
	aggregates := metadata.Aggregates{{
		Name:   "count",
		Window: 24 * time.Minute,
	}}

	t.Run("use shard key when field exists", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr).
			WithInternalFields("dtEventTimeStamp", "dtEventTimeStamp").
			WithFieldsMap(metadata.FieldsMap{
				"dtEventTimeStamp": {FieldType: DorisTypeBigInt},
				ShardKey:           {FieldType: DorisTypeBigInt},
			}).
			WithEncode(encode)

		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(nil, aggregates, metadata.Orders{})
		assert.NoError(t, err)
		assert.Contains(t, strings.Join(selectFields, ", "), "FLOOR(__shard_key__ / 1000)")
	})

	t.Run("fall back to time field when shard key bucket is disabled", func(t *testing.T) {
		expr := NewSQLExpr(Doris).(*DorisSQLExpr)
		expr.WithInternalFields("dtEventTimeStamp", "dtEventTimeStamp").
			WithFieldsMap(metadata.FieldsMap{
				"dtEventTimeStamp": {FieldType: DorisTypeBigInt},
			}).
			WithEncode(encode)
		expr.WithShardKeyTimeBucket(false)

		selectFields, _, _, _, _, err := expr.ParserAggregatesAndOrders(nil, aggregates, metadata.Orders{})
		assert.NoError(t, err)

		sql := strings.Join(selectFields, ", ")
		assert.NotContains(t, sql, ShardKey)
		assert.Contains(t, sql, "FLOOR(dtEventTimeStamp + 0)")
	})
}

func TestDorisSQLExpr_ParserRangeTimeByUnit(t *testing.T) {
	start := time.Unix(1796608790, 0).UTC()
	end := time.Unix(1796608870, 0).UTC()
	for _, tc := range []struct {
		name string
		unit string
		want string
	}{
		{name: "default millisecond", unit: "", want: "`end_time` >= 1796608790000 AND `end_time` <= 1796608870000"},
		{name: "explicit millisecond", unit: "millisecond", want: "`end_time` >= 1796608790000 AND `end_time` <= 1796608870000"},
		{name: "second", unit: "second", want: "`end_time` >= 1796608790 AND `end_time` <= 1796608870"},
		{name: "microsecond", unit: "microsecond", want: "`end_time` >= 1796608790000000 AND `end_time` <= 1796608870000000"},
		{name: "nanosecond", unit: "nanosecond", want: "`end_time` >= 1796608790000000000 AND `end_time` <= 1796608870000000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expr := NewSQLExpr(Doris).(*DorisSQLExpr).WithTimeFieldUnit(tc.unit)
			assert.Equal(t, tc.want, expr.ParserRangeTime("end_time", start, end))
		})
	}
}
