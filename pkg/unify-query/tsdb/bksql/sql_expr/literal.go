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
	"math"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/lucene_parser"
)

// 计算平台的查询引擎解析 SQL 时不处理反斜杠转义，字符串字面量重新输出后交给存储，由存储按自己的规则解析：
//   - Doris、TSpider 按 MySQL 规则，反斜杠是转义符（bk-monitor 直连计算平台时也用 pymysql 的 escape_string），
//     所以先把反斜杠写成两个，再把单引号翻倍。只翻倍单引号时，以反斜杠结尾的值会把收尾的引号当成字面字符。
//   - HDFS 经 Trino 执行，按 ANSI 规则，反斜杠是普通字符，只翻倍单引号；默认方言的存储不确定，保持同样的写法。
//
// 写进单引号字面量的内容一律经 mysqlLiteralContent 或 ansiLiteralContent 转义；经计算平台时先按
// lucene_parser.CheckSQLStringValue 检查（query_string 那条用同一判据），UQ 直连 Doris（native）时不经查询引擎，不检查。
var mysqlStringEscaper = strings.NewReplacer(`\`, `\\`, `'`, `''`)

// mysqlLiteralContent 是 content 在 Doris、TSpider 单引号字面量里的写法，不含两侧引号。
func mysqlLiteralContent(field, content string, native bool) (string, error) {
	if !native {
		if err := lucene_parser.CheckSQLStringValue(field, content); err != nil {
			return "", err
		}
	}
	return mysqlStringEscaper.Replace(content), nil
}

// ansiLiteralContent 是 content 在 HDFS 和默认方言单引号字面量里的写法，不含两侧引号。
func ansiLiteralContent(field, content string) (string, error) {
	if err := lucene_parser.CheckSQLStringValue(field, content); err != nil {
		return "", err
	}
	return strings.ReplaceAll(content, "'", "''"), nil
}

// comparisonLiteral 是 gt、gte、lt、lte 右侧的字面量：值能严格解析成有限数字（可带符号、小数、指数）时
// 按数字字面量原样写，否则用方言的 content 写成字符串字面量，字符串和日期的比较照常可用。
func comparisonLiteral(field, s string, content func(field, s string) (string, error)) (string, error) {
	if isFiniteNumber(s) {
		return s, nil
	}
	c, err := content(field, s)
	if err != nil {
		return "", err
	}
	return "'" + c + "'", nil
}

// isFiniteNumber 判断 s 是不是十进制有限数字：不接受空串、NaN、Inf、十六进制、下划线分隔和超出 float64 范围的指数。
func isFiniteNumber(s string) bool {
	if !numberLiteralPattern.MatchString(s) {
		return false
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}
