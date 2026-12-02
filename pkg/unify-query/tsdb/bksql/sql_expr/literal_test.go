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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	antlr "github.com/antlr4-go/antlr/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/doris_parser/gen"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// literalDialect 是一种方言和它的存储解析字符串字面量的规则。计算平台的查询引擎不处理反斜杠转义，字面量原样交给存储：
// Doris、TSpider 按 MySQL 规则（反斜杠转义）；HDFS 经 Trino 按 ANSI 规则（反斜杠是普通字符），默认方言同样写法。
// native 是 UQ 直连 Doris：SQL 不经计算平台的查询引擎，Doris 直接按 MySQL 规则解析。
type literalDialect struct {
	expr   SQLExpr
	ansi   bool
	native bool
}

const nativeDoris = Doris + " native"

// literalDialects 是 BkSql 的四种方言，加上直连 Doris。
func literalDialects() map[string]literalDialect {
	fields := metadata.FieldsMap{
		"f": {FieldType: DorisTypeString},
	}
	native := NewSQLExpr(Doris).WithFieldsMap(fields)
	native.(*DorisSQLExpr).WithNativeDoris()
	return map[string]literalDialect{
		nativeDoris: {expr: native, native: true},
		Doris:       {expr: NewSQLExpr(Doris).WithFieldsMap(fields)},
		TSpider:     {expr: NewSQLExpr(TSpider).WithFieldsMap(fields)},
		"default":   {expr: NewSQLExpr("default"), ansi: true},
		HDFS:        {expr: NewSQLExpr(HDFS), ansi: true},
	}
}

// splitANSI 按 ANSI 规则切出 SQL 里的单引号字面量：两个单引号表示一个，反斜杠是普通字符。shape 是字面量之外的原文，
// 字面量处记作 <string>；literals 是还原后的值，按出现顺序。
func splitANSI(t *testing.T, sql string) (shape []string, literals []string) {
	t.Helper()
	runes := []rune(sql)
	var outside strings.Builder
	for i := 0; i < len(runes); i++ {
		if runes[i] != '\'' {
			outside.WriteRune(runes[i])
			continue
		}
		var literal strings.Builder
		closed := false
		for i++; i < len(runes); i++ {
			if runes[i] == '\'' {
				if i+1 < len(runes) && runes[i+1] == '\'' {
					literal.WriteRune('\'')
					i++
					continue
				}
				closed = true
				break
			}
			literal.WriteRune(runes[i])
		}
		require.True(t, closed, "unterminated literal in %s", sql)
		shape = append(shape, outside.String(), "<string>")
		outside.Reset()
		literals = append(literals, literal.String())
	}
	return append(shape, outside.String()), literals
}

// splitLiterals 按方言的规则切出 SQL 的形状和字符串字面量还原后的值。
func splitLiterals(t *testing.T, d literalDialect, sql string) (shape []string, literals []string) {
	t.Helper()
	if d.ansi {
		return splitANSI(t, sql)
	}
	tokens := lexSQL(t, sql)
	return shapeOf(tokens), literalsOf(t, tokens)
}

// stringValues 是写进字符串字面量的值：单引号、反斜杠、以反斜杠结尾、反斜杠接单引号、空格和关键字、LIKE 元字符、多字节字符。
var stringValues = []string{
	`it's`, `''`, `a\b`, `a\`, `\`, `\'`, `\\'`, `a\'b`, `a OR b`, `x AND y`, `%_`, `a\%`, `中文 值`, "tab\tnl\n",
}

type sqlToken struct {
	kind int
	text string
}

// lexSQL 用 Doris 的词法器（internal/doris_parser，取自 Apache Doris，字符串字面量按 MySQL 规则：反斜杠转义、
// 两个单引号表示一个）切出所有 token。词法器的关键字和指数记号只认大写，所以按 ASCII 转大写后切，token 文本从原串取。
func lexSQL(t *testing.T, sql string) []sqlToken {
	t.Helper()
	upper := []rune(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}, sql))
	original := []rune(sql)
	require.Len(t, upper, len(original))
	lexer := gen.NewDorisLexer(antlr.NewInputStream(string(upper)))
	lexer.RemoveErrorListeners()
	var tokens []sqlToken
	for _, token := range lexer.GetAllTokens() {
		if token.GetTokenType() == gen.DorisLexerWS {
			continue
		}
		tokens = append(tokens, sqlToken{kind: token.GetTokenType(), text: string(original[token.GetStart() : token.GetStop()+1])})
	}
	return tokens
}

// decodeMySQLString 按 MySQL 手册的转义表还原一个单引号字面量：\0 \' \" \b \n \r \t \Z \\ 是转义，
// \% 和 \_ 保留反斜杠，其余 \x 是 x；两个单引号是一个。
func decodeMySQLString(t *testing.T, literal string) string {
	t.Helper()
	require.True(t, len(literal) >= 2 && literal[0] == '\'' && literal[len(literal)-1] == '\'', "not a single-quoted literal: %s", literal)
	body := []rune(literal[1 : len(literal)-1])
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case c == '\\':
			require.Less(t, i+1, len(body), "dangling backslash in %s", literal)
			i++
			switch e := body[i]; e {
			case '0':
				out.WriteRune(0)
			case 'b':
				out.WriteRune('\b')
			case 'n':
				out.WriteRune('\n')
			case 'r':
				out.WriteRune('\r')
			case 't':
				out.WriteRune('\t')
			case 'Z':
				out.WriteRune(26)
			case '%', '_':
				out.WriteRune('\\')
				out.WriteRune(e)
			default:
				out.WriteRune(e)
			}
		case c == '\'':
			require.True(t, i+1 < len(body) && body[i+1] == '\'', "lone quote inside %s", literal)
			i++
			out.WriteRune('\'')
		default:
			out.WriteRune(c)
		}
	}
	return out.String()
}

// literalsOf 是 token 里字符串字面量还原后的值，按出现顺序。
func literalsOf(t *testing.T, tokens []sqlToken) []string {
	t.Helper()
	var values []string
	for _, token := range tokens {
		if token.kind == gen.DorisLexerSTRING_LITERAL {
			values = append(values, decodeMySQLString(t, token.text))
		}
	}
	return values
}

// shapeOf 是去掉字符串字面量内容后的 token 序列：值只出现在字面量里时，任何值渲染出的形状都一样。
func shapeOf(tokens []sqlToken) []string {
	shape := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if token.kind == gen.DorisLexerSTRING_LITERAL {
			shape = append(shape, "<string>")
			continue
		}
		shape = append(shape, fmt.Sprintf("%d:%s", token.kind, strings.ToUpper(token.text)))
	}
	return shape
}

// rejectedValue 说明值里有反斜杠紧跟单引号：这类值经计算平台查询引擎重新输出后不能保持原值，UQ 具名报错、不渲染；
// 直连 Doris 不经查询引擎，照常渲染。
func rejectedValue(values ...string) bool {
	for _, v := range values {
		if strings.Contains(v, `\'`) {
			return true
		}
	}
	return false
}

// assertRejected 断言渲染被拒绝，报错带字段名。
func assertRejected(t *testing.T, err error, field string) {
	t.Helper()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backslash followed by a single quote")
	assert.Contains(t, err.Error(), "field "+field+" ")
}

func renderConditionErr(expr SQLExpr, operator string, values []string) (string, error) {
	return expr.ParserAllConditions(metadata.AllConditions{{{DimensionName: "f", Operator: operator, Value: values}}})
}

func renderCondition(t *testing.T, expr SQLExpr, operator string, values []string) string {
	t.Helper()
	sql, err := expr.ParserAllConditions(metadata.AllConditions{{{DimensionName: "f", Operator: operator, Value: values}}})
	require.NoError(t, err)
	return sql
}

// unescapeLikePattern 还原 LIKE 子串模式：去掉两头的 %，\x 是字面的 x；中间出现未转义的 % 或 _ 就不是字面匹配。
func unescapeLikePattern(t *testing.T, pattern string) string {
	t.Helper()
	require.True(t, strings.HasPrefix(pattern, "%") && strings.HasSuffix(pattern, "%") && len(pattern) >= 2, pattern)
	body := []rune(pattern[1 : len(pattern)-1])
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\\':
			require.Less(t, i+1, len(body), "dangling LIKE escape in %s", pattern)
			i++
			out.WriteRune(body[i])
		case '%', '_':
			t.Fatalf("unescaped LIKE wildcard in %s", pattern)
		default:
			out.WriteRune(body[i])
		}
	}
	return out.String()
}

// 每种方言、每个带值的算子：值只出现在一个完整的字符串字面量里，SQL 的形状和普通值相同，字面量还原后就是写进去的值。
func TestStringValuesStayInsideOneLiteral(t *testing.T) {
	for name, d := range literalDialects() {
		for _, operator := range []string{
			metadata.ConditionEqual, metadata.ConditionNotEqual, metadata.ConditionContains, metadata.ConditionNotContains,
			metadata.ConditionRegEqual, metadata.ConditionNotRegEqual,
		} {
			for _, multi := range []bool{false, true} {
				plain := []string{"v"}
				if multi {
					plain = []string{"v", "w"}
				}
				wantShape, _ := splitLiterals(t, d, renderCondition(t, d.expr, operator, plain))
				for _, value := range stringValues {
					values := []string{value}
					if multi {
						values = []string{value, "w"}
					}
					t.Run(fmt.Sprintf("%s %s %q", name, operator, values), func(t *testing.T) {
						if rejectedValue(values...) && !d.native {
							_, err := renderConditionErr(d.expr, operator, values)
							assertRejected(t, err, "f")
							return
						}
						sql := renderCondition(t, d.expr, operator, values)
						shape, literals := splitLiterals(t, d, sql)
						assert.Equal(t, wantShape, shape, "SQL %s", sql)
						switch {
						case operator == metadata.ConditionRegEqual || operator == metadata.ConditionNotRegEqual:
							assert.Equal(t, []string{strings.Join(values, "|")}, literals, "SQL %s", sql)
						case strings.Contains(sql, "LIKE"):
							got := make([]string, 0, len(literals))
							for _, literal := range literals {
								got = append(got, unescapeLikePattern(t, literal))
							}
							assert.Equal(t, values, got, "SQL %s", sql)
						default:
							assert.Equal(t, values, literals, "SQL %s", sql)
						}
					})
				}
			}
		}
	}
}

// 比较算子的值：严格的十进制有限数字写成数字字面量，其余写成一个字符串字面量。
func TestComparisonValuesAreNumbersOrOneStringLiteral(t *testing.T) {
	numbers := []string{"1", "-1", "+1.5", ".5", "1.", "1e3", "-2.5E-3", "007", "12345678901234567890"}
	strs := append([]string{"NaN", "Inf", "-Inf", "0x10", "", "1e999", "1_000", " 1", "1 ", "1e", "--1", "1.2.3",
		"2026-11-27 00:00:00", "abc"}, stringValues...)
	numberKinds := map[int]bool{gen.DorisLexerINTEGER_VALUE: true, gen.DorisLexerDECIMAL_VALUE: true, gen.DorisLexerEXPONENT_VALUE: true}
	for name, d := range literalDialects() {
		expr := d.expr
		for _, operator := range []string{metadata.ConditionGt, metadata.ConditionGte, metadata.ConditionLt, metadata.ConditionLte} {
			fieldTokens := 1 // `f`
			prefix := "`f` " + sqlComparison(operator) + " "
			if d.ansi {
				for _, value := range numbers {
					t.Run(fmt.Sprintf("%s %s number %q", name, operator, value), func(t *testing.T) {
						sql := renderCondition(t, expr, operator, []string{value})
						assert.Equal(t, prefix+value, sql)
					})
				}
				for _, value := range strs {
					t.Run(fmt.Sprintf("%s %s string %q", name, operator, value), func(t *testing.T) {
						if rejectedValue(value) {
							_, err := renderConditionErr(expr, operator, []string{value})
							assertRejected(t, err, "f")
							return
						}
						sql := renderCondition(t, expr, operator, []string{value})
						shape, literals := splitANSI(t, sql)
						assert.Equal(t, []string{prefix, "<string>", ""}, shape, "SQL %s", sql)
						assert.Equal(t, []string{value}, literals, "SQL %s", sql)
					})
				}
				continue
			}
			for _, value := range numbers {
				t.Run(fmt.Sprintf("%s %s number %q", name, operator, value), func(t *testing.T) {
					sql := renderCondition(t, expr, operator, []string{value})
					tokens := lexSQL(t, sql)
					rest := tokens[fieldTokens+1:] // 字段、比较符之后
					if rest[0].kind == gen.DorisLexerPLUS || rest[0].kind == gen.DorisLexerSUBTRACT {
						rest = rest[1:]
					}
					require.Len(t, rest, 1, "SQL %s", sql)
					assert.True(t, numberKinds[rest[0].kind], "SQL %s", sql)
					assert.Empty(t, literalsOf(t, tokens), "SQL %s", sql)
					assert.Equal(t, strings.TrimPrefix(value, "+"), strings.TrimPrefix(strings.TrimPrefix(sql, prefix), "+"))
				})
			}
			for _, value := range strs {
				t.Run(fmt.Sprintf("%s %s string %q", name, operator, value), func(t *testing.T) {
					if rejectedValue(value) && !d.native {
						_, err := renderConditionErr(expr, operator, []string{value})
						assertRejected(t, err, "f")
						return
					}
					sql := renderCondition(t, expr, operator, []string{value})
					tokens := lexSQL(t, sql)
					require.Len(t, tokens, fieldTokens+2, "SQL %s", sql)
					assert.Equal(t, gen.DorisLexerSTRING_LITERAL, tokens[fieldTokens+1].kind, "SQL %s", sql)
					assert.Equal(t, []string{value}, literalsOf(t, tokens), "SQL %s", sql)
				})
			}
		}
	}
}

func sqlComparison(operator string) string {
	return map[string]string{
		metadata.ConditionGt: ">", metadata.ConditionGte: ">=", metadata.ConditionLt: "<", metadata.ConditionLte: "<=",
	}[operator]
}

// 应与修改前一致的写法逐字节对照：HDFS、默认方言的全部带引号写法（值里带反斜杠、单引号和 LIKE 元字符，覆盖等值、IN、
// LIKE、正则六个算子，单值多值，通配开关），以及四种方言的数字比较值。期望是修改前的提交在同一组输入上的实际输出
// （testdata/base_literals.json）。
func TestLiteralsMatchBase(t *testing.T) {
	raw, err := os.ReadFile("testdata/base_literals.json")
	require.NoError(t, err)
	var cases []struct {
		Dialect  string   `json:"dialect"`
		Operator string   `json:"operator"`
		Wildcard bool     `json:"wildcard"`
		Values   []string `json:"values"`
		SQL      string   `json:"sql"`
	}
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)
	dialects := literalDialects()
	for _, c := range cases {
		d, ok := dialects[c.Dialect]
		require.True(t, ok, c.Dialect)
		t.Run(fmt.Sprintf("%s %s wildcard=%v %q", c.Dialect, c.Operator, c.Wildcard, c.Values), func(t *testing.T) {
			got, err := d.expr.ParserAllConditions(metadata.AllConditions{{{
				DimensionName: "f", Operator: c.Operator, Value: c.Values, IsWildcard: c.Wildcard,
			}}})
			if rejectedValue(c.Values...) {
				// 修改前会渲染，现在具名报错
				assertRejected(t, err, "f")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.SQL, got)
		})
	}
}

// 每种方言渲染出的 SQL 原文，期望按存储的字面量规则手写：Doris、TSpider 按 MySQL 规则（反斜杠写成两个、单引号翻倍，
// LIKE 子串模式先做 LIKE 转义再做字面量转义）；HDFS（Trino）和默认方言按 ANSI 规则（只翻倍单引号）；比较值是数字时原样写。
func TestDialectLiteralRendering(t *testing.T) {
	type kase struct {
		operator string
		wildcard bool
		values   []string
		want     string
	}
	cases := map[string][]kase{
		nativeDoris: {
			{metadata.ConditionNotEqual, false, []string{`\'`}, "`f` != '\\\\'''"},
			{metadata.ConditionEqual, false, []string{`a\'b`, "w"}, "`f` IN ('a\\\\''b', 'w')"},
			{metadata.ConditionContains, true, []string{`it\'s*`}, "`f` LIKE 'it\\\\''s%'"},
			{metadata.ConditionGte, false, []string{`abc\`}, "`f` >= 'abc\\\\'"},
		},
		Doris: {
			{metadata.ConditionEqual, false, []string{`a\b`}, "`f` = 'a\\\\b'"},
			{metadata.ConditionEqual, false, []string{`a\`, `it's`}, "`f` IN ('a\\\\', 'it''s')"},
			{metadata.ConditionNotEqual, false, []string{`\`}, "`f` != '\\\\'"},
			{metadata.ConditionNotEqual, false, []string{`a\b`, "w"}, "`f` NOT IN ('a\\\\b', 'w')"},
			{metadata.ConditionContains, false, []string{`50%_\`}, "`f` LIKE '%50\\\\%\\\\_\\\\\\\\%'"},
			{metadata.ConditionNotContains, false, []string{`a'b`}, "`f` NOT LIKE '%a''b%'"},
			{metadata.ConditionRegEqual, false, []string{`^\d+$`, "x"}, "`f` REGEXP '^\\\\d+$|x'"},
			{metadata.ConditionNotRegEqual, false, []string{`a\b`}, "`f` NOT REGEXP 'a\\\\b'"},
			{metadata.ConditionGt, false, []string{"1.5"}, "`f` > 1.5"},
			{metadata.ConditionGte, false, []string{`abc\`}, "`f` >= 'abc\\\\'"},
			{metadata.ConditionLte, false, []string{"2026-12-01"}, "`f` <= '2026-12-01'"},
		},
		TSpider: {
			{metadata.ConditionEqual, false, []string{`a\b`}, "`f` = 'a\\\\b'"},
			{metadata.ConditionContains, false, []string{`a\b`, "w"}, "(`f` = 'a\\\\b' OR `f` = 'w')"},
			{metadata.ConditionNotContains, false, []string{`it's`}, "`f` != 'it''s'"},
			{metadata.ConditionNotEqual, false, []string{`a\`, "w"}, "`f` NOT IN ('a\\\\', 'w')"},
			{metadata.ConditionRegEqual, false, []string{`^\d+$`}, "`f` REGEXP '^\\\\d+$'"},
			{metadata.ConditionLt, false, []string{"-2"}, "`f` < -2"},
			{metadata.ConditionGt, false, []string{`it's`}, "`f` > 'it''s'"},
		},
		HDFS: {
			{metadata.ConditionEqual, false, []string{`a\b`}, "`f` = 'a\\b'"},
			{metadata.ConditionEqual, false, []string{`a\`, `it's`}, "`f` IN ('a\\', 'it''s')"},
			{metadata.ConditionNotEqual, false, []string{`\`}, "`f` != '\\'"},
			{metadata.ConditionContains, true, []string{`a\b`}, "`f` LIKE '%a\\b%'"},
			{metadata.ConditionRegEqual, false, []string{`^\d+$`, "x"}, "regexp_like(CAST(`f` AS VARCHAR), '^\\d+$|x')"},
			{metadata.ConditionNotRegEqual, false, []string{`a\b`}, "NOT regexp_like(CAST(`f` AS VARCHAR), 'a\\b')"},
			{metadata.ConditionGt, false, []string{"1.5"}, "`f` > 1.5"},
			{metadata.ConditionGte, false, []string{`abc\`}, "`f` >= 'abc\\'"},
			{metadata.ConditionLte, false, []string{`it's`}, "`f` <= 'it''s'"},
		},
		"default": {
			{metadata.ConditionEqual, false, []string{`a\b`}, "`f` = 'a\\b'"},
			{metadata.ConditionNotEqual, false, []string{`a\`, "w"}, "`f` NOT IN ('a\\', 'w')"},
			{metadata.ConditionNotContains, true, []string{`it's`}, "`f` NOT LIKE '%it''s%'"},
			{metadata.ConditionRegEqual, false, []string{`^\d+$`}, "`f` REGEXP '^\\d+$'"},
			{metadata.ConditionNotRegEqual, false, []string{`a\b`, "x"}, "`f` NOT REGEXP 'a\\b|x'"},
			{metadata.ConditionLt, false, []string{"007"}, "`f` < 007"},
			{metadata.ConditionGt, false, []string{`a\`}, "`f` > 'a\\'"},
		},
	}
	dialects := literalDialects()
	for name, list := range cases {
		d := dialects[name]
		for _, c := range list {
			t.Run(fmt.Sprintf("%s %s %q", name, c.operator, c.values), func(t *testing.T) {
				got, err := d.expr.ParserAllConditions(metadata.AllConditions{{{
					DimensionName: "f", Operator: c.operator, Value: c.values, IsWildcard: c.wildcard,
				}}})
				require.NoError(t, err)
				assert.Equal(t, c.want, got)
			})
		}
	}
}

// 默认方言的字段名写在反引号里：名字带反引号时具名报错，不渲染。
func TestDefaultDialectRefusesBacktickFieldNames(t *testing.T) {
	for _, key := range []string{"default", HDFS} {
		_, err := NewSQLExpr(key).ParserAllConditions(metadata.AllConditions{{{DimensionName: "a`b", Operator: metadata.ConditionEqual, Value: []string{"v"}}}})
		require.Error(t, err, key)
		assert.Contains(t, err.Error(), "backtick")

		got, err := NewSQLExpr(key).ParserAllConditions(metadata.AllConditions{{{DimensionName: "ab", Operator: metadata.ConditionEqual, Value: []string{"v"}}}})
		require.NoError(t, err, key)
		assert.Equal(t, "`ab` = 'v'", got)
	}
}

// isFiniteNumber 的边界：只认十进制有限数字。
func TestIsFiniteNumber(t *testing.T) {
	for value, want := range map[string]bool{
		"0": true, "-0": true, "+3": true, "1.": true, ".1": true, "1e-3": true, "1E+3": true, "1.5e3": true,
		"": false, ".": false, "e3": false, "1e": false, "NaN": false, "nan": false, "Inf": false, "+Inf": false,
		"Infinity": false, "0x1p3": false, "0x10": false, "1_0": false, " 1": false, "1 ": false, "1e400": false,
		"--1": false, "1,0": false, "١": false,
	} {
		assert.Equal(t, want, isFiniteNumber(value), "%q", value)
	}
}
