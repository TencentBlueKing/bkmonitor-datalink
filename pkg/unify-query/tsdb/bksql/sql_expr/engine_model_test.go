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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// 计算平台查询引擎的可执行模型。两个引擎都把 SQL 解析后重新输出：按标准写法读单引号字面量（两个单引号表示一个，
// 反斜杠是普通字符），再按各自的规则写回，交给存储；存储按自己的规则还原字面量（Doris、TSpider 按 MySQL 规则，
// HDFS、默认方言按 ANSI 规则）。

type queryEngine struct {
	name  string
	write func(value string) string // 写回一个字面量，含两侧引号
}

func queryEngines() []queryEngine {
	return []queryEngine{{name: "rust", write: rustEngineWrite}, {name: "java", write: javaEngineWrite}}
}

// rustEngineWrite 逐行移植 Rust 版查询引擎所用 sqlparser（BKBASE-Plugin/datafusion-sqlparser-rs）的 EscapeQuotedString，
// 引号为单引号。
func rustEngineWrite(value string) string {
	var out strings.Builder
	chars := []rune(value)
	previous := rune(0)
	for i := 0; i < len(chars); {
		ch := chars[i]
		if ch == '\'' {
			if previous == '\\' {
				out.WriteRune(ch)
				i++
				continue
			}
			i++
			if i < len(chars) && chars[i] == '\'' {
				out.WriteString("''")
				i++
			} else {
				out.WriteString("''")
			}
		} else {
			out.WriteRune(ch)
			i++
		}
		previous = ch
	}
	return "'" + out.String() + "'"
}

// javaEngineWrite 是 Java 版查询引擎的写回（Calcite 1.21 标准字面量；值含非 ASCII 字符时走 u& 分支）。
func javaEngineWrite(value string) string {
	for _, r := range value {
		if r > 127 {
			return "'" + value + "'"
		}
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

var errUnterminatedLiteral = errors.New("unterminated string literal")

// throughEngine 把 SQL 里每个单引号字面量按标准写法读出、按引擎的规则写回；反引号里的标识符原样保留。
func throughEngine(sql string, write func(string) string) (string, error) {
	chars := []rune(sql)
	var out strings.Builder
	for i := 0; i < len(chars); i++ {
		switch chars[i] {
		case '`':
			j := i + 1
			for j < len(chars) && chars[j] != '`' {
				j++
			}
			if j >= len(chars) {
				return "", errors.New("unterminated identifier")
			}
			out.WriteString(string(chars[i : j+1]))
			i = j
		case '\'':
			var value strings.Builder
			closed := false
			for i++; i < len(chars); i++ {
				if chars[i] == '\'' {
					if i+1 < len(chars) && chars[i+1] == '\'' {
						value.WriteRune('\'')
						i++
						continue
					}
					closed = true
					break
				}
				value.WriteRune(chars[i])
			}
			if !closed {
				return "", errUnterminatedLiteral
			}
			out.WriteString(write(value.String()))
		default:
			out.WriteRune(chars[i])
		}
	}
	return out.String(), nil
}

// storageSplit 按存储的规则切出 SQL 的形状（字面量之外的原文，字面量处记作 <string>）和还原后的字面量。
// MySQL 规则按 MySQL 手册的转义表：\0 \' \" \b \n \r \t \Z \\ 是转义，\% 和 \_ 保留反斜杠，其余 \x 是 x；两个单引号是一个。
// ANSI 规则只有两个单引号表示一个。
func storageSplit(ansi bool, sql string) (shape []string, literals []string, err error) {
	chars := []rune(sql)
	var outside strings.Builder
	for i := 0; i < len(chars); i++ {
		switch chars[i] {
		case '`':
			j := i + 1
			for j < len(chars) && chars[j] != '`' {
				j++
			}
			if j >= len(chars) {
				return nil, nil, errors.New("unterminated identifier")
			}
			outside.WriteString(string(chars[i : j+1]))
			i = j
		case '\'':
			var literal strings.Builder
			closed := false
			for i++; i < len(chars); i++ {
				c := chars[i]
				if c == '\\' && !ansi {
					if i+1 >= len(chars) {
						return nil, nil, errUnterminatedLiteral
					}
					i++
					switch e := chars[i]; e {
					case '0':
						literal.WriteRune(0)
					case 'b':
						literal.WriteRune('\b')
					case 'n':
						literal.WriteRune('\n')
					case 'r':
						literal.WriteRune('\r')
					case 't':
						literal.WriteRune('\t')
					case 'Z':
						literal.WriteRune(26)
					case '%', '_':
						literal.WriteRune('\\')
						literal.WriteRune(e)
					default:
						literal.WriteRune(e)
					}
					continue
				}
				if c == '\'' {
					if i+1 < len(chars) && chars[i+1] == '\'' {
						literal.WriteRune('\'')
						i++
						continue
					}
					closed = true
					break
				}
				literal.WriteRune(c)
			}
			if !closed {
				return nil, nil, errUnterminatedLiteral
			}
			shape = append(shape, outside.String(), "<string>")
			outside.Reset()
			literals = append(literals, literal.String())
		default:
			outside.WriteRune(chars[i])
		}
	}
	return append(shape, outside.String()), literals, nil
}

// engineValueClasses 是经查询引擎往返的值类。
var engineValueClasses = []string{
	"v",     // 普通值
	`it's`,  // 单引号
	`a''b`,  // 连续两个单引号
	`a\b`,   // 反斜杠
	`a\`,    // 结尾反斜杠
	`a\'b`,  // 反斜杠紧跟单引号
	`a\\'b`, // 两个反斜杠再接单引号
	"中文",    // 多字节字符
	"中'文",   // 多字节字符加单引号
}

// knownPlatformDefect 是计算平台查询引擎自身写回不能保持原值的值类：它们不是 UQ 的写法问题，UQ 照常渲染。
func knownPlatformDefect(engine, value string) string {
	switch {
	case engine == "java" && strings.ContainsRune(value, '\'') && strings.IndexFunc(value, func(r rune) bool { return r > 127 }) >= 0:
		return "已知计算平台缺陷（Java 引擎）：同时含非 ASCII 字符和单引号的值写回后不能保持原值"
	case engine == "rust" && strings.Contains(value, "''"):
		return "已知计算平台缺陷（Rust 引擎）：含连续两个单引号的值写回后不能保持原值"
	}
	return ""
}

// engineEntry 是一个把值写进单引号字面量的入口。
type engineEntry struct {
	name    string
	render  func(values []string) (string, error)
	multi   bool                      // 入口带第二个值 w
	expect  func(v []string) []string // 字面量还原后应得的值；nil 时只断言经引擎往返不变
	accepts func(v string) bool       // 值能否用这个入口表达；nil 表示都能
}

func conditionEntry(expr SQLExpr, field, operator string, wildcard bool) func([]string) (string, error) {
	return func(values []string) (string, error) {
		return expr.ParserAllConditions(metadata.AllConditions{{{DimensionName: field, Operator: operator, Value: values, IsWildcard: wildcard}}})
	}
}

func identity(v []string) []string { return v }
func joined(v []string) []string   { return []string{strings.Join(v, "|")} }

// likeSubstrings 是 LIKE 子串模式按 LIKE 规则还原后的值。
func likeSubstrings(literals []string) []string {
	out := make([]string, 0, len(literals))
	for _, l := range literals {
		if len(l) < 2 || !strings.HasPrefix(l, "%") || !strings.HasSuffix(l, "%") {
			out = append(out, "<not a substring pattern: "+l+">")
			continue
		}
		body := []rune(l[1 : len(l)-1])
		var b strings.Builder
		for i := 0; i < len(body); i++ {
			if body[i] == '\\' && i+1 < len(body) {
				i++
			}
			b.WriteRune(body[i])
		}
		out = append(out, b.String())
	}
	return out
}

func mysqlEntries(expr SQLExpr) []engineEntry {
	ctx := metadata.InitHashID(context.Background())
	return []engineEntry{
		{name: "eq", render: conditionEntry(expr, "f", metadata.ConditionEqual, false), expect: identity},
		{name: "eq multi", render: conditionEntry(expr, "f", metadata.ConditionEqual, false), multi: true, expect: identity},
		{name: "ne", render: conditionEntry(expr, "f", metadata.ConditionNotEqual, false), expect: identity},
		{name: "ne multi", render: conditionEntry(expr, "f", metadata.ConditionNotEqual, false), multi: true, expect: identity},
		{name: "contains", render: conditionEntry(expr, "f", metadata.ConditionContains, false)},
		{name: "ncontains multi", render: conditionEntry(expr, "f", metadata.ConditionNotContains, false), multi: true},
		{name: "req multi", render: conditionEntry(expr, "f", metadata.ConditionRegEqual, false), multi: true, expect: joined},
		{name: "nreq", render: conditionEntry(expr, "f", metadata.ConditionNotRegEqual, false), expect: joined},
		{name: "eq wildcard", render: conditionEntry(expr, "f", metadata.ConditionEqual, true)},
		{name: "gt", render: conditionEntry(expr, "f", metadata.ConditionGt, false), expect: identity},
		{name: "array contains", render: conditionEntry(expr, "arr", metadata.ConditionEqual, false), expect: identity},
		{name: "array not contains", render: conditionEntry(expr, "arr", metadata.ConditionNotEqual, false), expect: identity},
		{name: "array gt", render: conditionEntry(expr, "arr", metadata.ConditionGt, false), expect: identity},
		{name: "array req multi", render: conditionEntry(expr, "arr", metadata.ConditionRegEqual, false), multi: true, expect: joined},
		{name: "array eq wildcard", render: conditionEntry(expr, "arr", metadata.ConditionEqual, true)},
		{
			name: "search after",
			render: func(values []string) (string, error) {
				return expr.ParserSearchAfter(metadata.Orders{{Name: "f", Ast: true}}, []any{values[0]})
			},
			expect: identity,
		},
		{
			// query_string 的正则值原样写进 REGEXP。正则写法里不能以反斜杠结尾；连续两个单引号会先被 query_string
			// 自身的单引号写法改写，这两类不经这个入口
			name: "query_string regexp",
			render: func(values []string) (string, error) {
				return expr.ParserQueryString(ctx, "f:/"+values[0]+"/")
			},
			expect:  identity,
			accepts: func(v string) bool { return !strings.HasSuffix(v, `\`) && !strings.Contains(v, "''") },
		},
	}
}

func ansiEntries(expr SQLExpr) []engineEntry {
	return []engineEntry{
		{name: "eq", render: conditionEntry(expr, "f", metadata.ConditionEqual, false), expect: identity},
		{name: "eq multi", render: conditionEntry(expr, "f", metadata.ConditionEqual, false), multi: true, expect: identity},
		{name: "ne multi", render: conditionEntry(expr, "f", metadata.ConditionNotEqual, false), multi: true, expect: identity},
		{name: "contains", render: conditionEntry(expr, "f", metadata.ConditionContains, false), expect: identity},
		{name: "ncontains", render: conditionEntry(expr, "f", metadata.ConditionNotContains, false), expect: identity},
		{name: "req multi", render: conditionEntry(expr, "f", metadata.ConditionRegEqual, false), multi: true, expect: joined},
		{name: "nreq", render: conditionEntry(expr, "f", metadata.ConditionNotRegEqual, false), expect: joined},
		{
			name: "eq wildcard", render: conditionEntry(expr, "f", metadata.ConditionEqual, true),
			expect: func(v []string) []string { return []string{"%" + v[0] + "%"} },
		},
		{
			name: "ne wildcard multi", render: conditionEntry(expr, "f", metadata.ConditionNotEqual, true), multi: true,
			expect: func(v []string) []string { return []string{"%" + v[0] + "%", "%" + v[1] + "%"} },
		},
		{name: "gt", render: conditionEntry(expr, "f", metadata.ConditionGt, false), expect: identity},
	}
}

func engineDialects() map[string]struct {
	ansi    bool
	entries []engineEntry
} {
	fields := metadata.FieldsMap{
		"f":   {FieldType: DorisTypeString},
		"arr": {FieldType: "ARRAY<STRING>"},
	}
	return map[string]struct {
		ansi    bool
		entries []engineEntry
	}{
		Doris:     {entries: mysqlEntries(NewSQLExpr(Doris).WithFieldsMap(fields))},
		TSpider:   {entries: mysqlEntries(NewSQLExpr(TSpider).WithFieldsMap(fields))},
		HDFS:      {ansi: true, entries: ansiEntries(NewSQLExpr(HDFS))},
		"default": {ansi: true, entries: ansiEntries(NewSQLExpr("default"))},
	}
}

// 四种方言 × 每个写进单引号字面量的入口 × 一组值类：经任一查询引擎重新输出、再经存储还原后，要么 UQ 已经具名报错，
// 要么只切出与普通值相同形状的字面量，而且等于 UQ 写进去的值（能直接对照原值的入口再与原值比）。
// 例外只有 knownPlatformDefect 列出的计算平台缺陷，单独断言它们确实不能保持原值。
func TestLiteralsSurviveQueryEngines(t *testing.T) {
	for name, d := range engineDialects() {
		for _, entry := range d.entries {
			valuesOf := func(v string) []string {
				if entry.multi {
					return []string{v, "w"}
				}
				return []string{v}
			}
			plainSQL, err := entry.render(valuesOf("v"))
			require.NoError(t, err, "%s %s", name, entry.name)
			plainShape, _, err := storageSplit(d.ansi, plainSQL)
			require.NoError(t, err, "%s %s: %s", name, entry.name, plainSQL)

			for _, value := range engineValueClasses {
				if entry.accepts != nil && !entry.accepts(value) {
					continue
				}
				values := valuesOf(value)
				t.Run(fmt.Sprintf("%s %s %q", name, entry.name, value), func(t *testing.T) {
					sql, err := entry.render(values)
					if rejectedValue(values...) {
						field := "f"
						if strings.HasPrefix(entry.name, "array") {
							field = "arr"
						}
						assertRejected(t, err, field)
						return
					}
					require.NoError(t, err)

					shape, literals, err := storageSplit(d.ansi, sql)
					require.NoError(t, err, "SQL %s", sql)
					assert.Equal(t, plainShape, shape, "SQL %s", sql)
					switch {
					case entry.expect != nil:
						assert.Equal(t, entry.expect(values), literals, "SQL %s", sql)
					case strings.Contains(entry.name, "contains") && strings.Contains(sql, "LIKE"):
						assert.Equal(t, values, likeSubstrings(literals), "SQL %s", sql)
					case strings.Contains(entry.name, "contains"):
						assert.Equal(t, values, literals, "SQL %s", sql)
					}

					for _, engine := range queryEngines() {
						sent, err := throughEngine(sql, engine.write)
						require.NoError(t, err, "%s engine reads SQL %s", engine.name, sql)
						gotShape, got, splitErr := storageSplit(d.ansi, sent)

						if defect := knownPlatformDefect(engine.name, value); defect != "" {
							// 例外：计算平台缺陷，UQ 照常渲染；这里断言它确实没能保持原值，缺陷修好后这条会提醒更新
							assert.False(t, splitErr == nil && assert.ObjectsAreEqual(shape, gotShape) && assert.ObjectsAreEqual(literals, got),
								"%s: %s engine now keeps %q, SQL %s", defect, engine.name, value, sent)
							continue
						}
						require.NoError(t, splitErr, "%s engine sends %s", engine.name, sent)
						assert.Equal(t, shape, gotShape, "%s engine sends %s", engine.name, sent)
						assert.Equal(t, literals, got, "%s engine sends %s", engine.name, sent)
					}
				})
			}
		}
	}
}

// 引擎模型自身的几个固定点：普通值、单引号、反斜杠、多字节字符经两个引擎写回后读回来是原值；另外几类写回结果按源码固定。
func TestQueryEngineModels(t *testing.T) {
	read := func(literal string) (string, error) {
		_, lits, err := storageSplit(true, literal)
		if err != nil {
			return "", err
		}
		require.Len(t, lits, 1)
		return lits[0], nil
	}
	for _, engine := range queryEngines() {
		for _, v := range []string{"v", "it's", `a\b`, `a\`, "中文"} {
			got, err := read(engine.write(v))
			require.NoError(t, err)
			assert.Equal(t, v, got, "%s %q", engine.name, v)
		}
	}
	assert.Equal(t, `'a\'b'`, rustEngineWrite(`a\'b`))
	assert.Equal(t, `'a''b'`, rustEngineWrite(`a''b`))
	assert.Equal(t, `'it''s'`, javaEngineWrite("it's"))
	assert.Equal(t, `'中'文'`, javaEngineWrite("中'文"))
}
