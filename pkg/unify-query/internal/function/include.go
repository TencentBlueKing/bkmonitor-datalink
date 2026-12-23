// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package function

import (
	"context"
	"slices"

	"github.com/samber/lo"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/lucene_parser"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// IncludeValues 返回查询条件把哪些字段限制为等于某几个值，以及是哪几个，给 ES 分组的 include 用。
// 数组字段靠 include 去掉没有被选中的值；但凡命中的文档会有取值不在里面的分组，这个字段就不返回，否则那个分组会丢。
// fieldName 把条件里的字段名换成 ES 的字段名，同一个字段写成别名和原名时算同一个。
func IncludeValues(ctx context.Context, qry *metadata.Query, fieldName func(string) string) map[string][]string {
	// selected 是各字段在条件和查询串里被选中的取值，open 是还选了列不出来的取值的字段。
	selected, open := make(map[string][]string), make(map[string]bool)
	add := func(name string, equal bool, values ...string) {
		field := fieldName(name)
		if !equal {
			open[field] = true
			return
		}
		selected[field] = lo.Union(selected[field], values)
	}

	// 分支之间是 OR：每个分支都限制了的字段，才算每个命中的文档都受限制。
	var limited []string
	for index, conditions := range qry.AllConditions {
		var fields []string
		for _, condition := range conditions {
			switch condition.Operator {
			case metadata.ConditionNotEqual, metadata.ConditionNotContains, metadata.ConditionNotRegEqual,
				metadata.ConditionExisted, metadata.ConditionNotExisted:
				// 没有选中任何取值。
				continue
			}
			// 空值也查没有这个字段的文档，它们自成一组，写不进 include。
			equal := condition.Operator == metadata.ConditionEqual && !condition.IsPrefix && !condition.IsWildcard &&
				!slices.Contains(condition.Value, "")
			add(condition.DimensionName, equal, condition.Value...)
			if equal {
				fields = append(fields, fieldName(condition.DimensionName))
			}
		}
		if index > 0 {
			fields = lo.Intersect(limited, fields)
		}
		limited = fields
	}

	// 查询串和条件之间是 AND，有一边限制了就算。
	if qry.QueryString != "" {
		if node := lucene_parser.ParseLuceneWithVisitor(ctx, qry.QueryString, lucene_parser.Option{}); node != nil && node.Error() == nil {
			lucene_parser.SelectedValuesWalk(node, add)
			// 比较、模糊匹配和判断非空也按等于给出，它们已经记在 open 里。
			lucene_parser.ConditionNodeWalk(node, func(name string, operator string, _ bool, _ ...string) {
				if operator == metadata.ConditionEqual {
					limited = append(limited, fieldName(name))
				}
			})
		}
	}

	included := make(map[string][]string, len(limited))
	for _, field := range limited {
		if !open[field] {
			included[field] = selected[field]
		}
	}
	return included
}
