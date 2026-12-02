// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package lucene_parser

import (
	"context"
	"strings"
	"testing"

	antlr "github.com/antlr4-go/antlr/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/doris_parser/gen"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// dorisLiterals 用 Doris 的词法器（字符串字面量按 MySQL 规则：反斜杠转义、两个单引号表示一个）切出 SQL 里的
// 字符串字面量，按 MySQL 手册的转义表还原（\% 和 \_ 保留反斜杠），并返回非空白 token 的个数。
func dorisLiterals(t *testing.T, sql string) ([]string, int) {
	t.Helper()
	lexer := gen.NewDorisLexer(antlr.NewInputStream(strings.ToUpper(sql)))
	lexer.RemoveErrorListeners()
	original := []rune(sql)
	var (
		literals []string
		count    int
	)
	for _, token := range lexer.GetAllTokens() {
		if token.GetTokenType() == gen.DorisLexerWS {
			continue
		}
		count++
		if token.GetTokenType() != gen.DorisLexerSTRING_LITERAL {
			continue
		}
		text := string(original[token.GetStart() : token.GetStop()+1])
		require.True(t, strings.HasPrefix(text, "'") && strings.HasSuffix(text, "'"), text)
		body := []rune(text[1 : len(text)-1])
		var out strings.Builder
		for i := 0; i < len(body); i++ {
			switch c := body[i]; {
			case c == '\\':
				require.Less(t, i+1, len(body), text)
				i++
				if body[i] == '%' || body[i] == '_' {
					out.WriteRune('\\')
				}
				out.WriteRune(body[i])
			case c == '\'':
				require.True(t, i+1 < len(body) && body[i+1] == '\'', text)
				i++
				out.WriteRune('\'')
			default:
				out.WriteRune(c)
			}
		}
		literals = append(literals, out.String())
	}
	return literals, count
}

// likeMatches 按 LIKE 的规则判断 s 是否匹配 pattern：% 任意串，_ 任意单个字符，\x 是字面的 x。
func likeMatches(pattern, s string) bool {
	p, v := []rune(pattern), []rune(s)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		if i == len(p) {
			return j == len(v)
		}
		switch p[i] {
		case '%':
			for k := j; k <= len(v); k++ {
				if match(i+1, k) {
					return true
				}
			}
			return false
		case '_':
			return j < len(v) && match(i+1, j+1)
		case '\\':
			if i+1 < len(p) {
				return j < len(v) && v[j] == p[i+1] && match(i+2, j+1)
			}
		}
		return j < len(v) && v[j] == p[i] && match(i+1, j+1)
	}
	return match(0, 0)
}

// query_string 的通配和正则值写进 Doris SQL 后仍是一个完整的字符串字面量，到达 LIKE、REGEXP 的是写法本来的意思：
// 通配里转义过的字符按字面匹配，正则里的反斜杠和单引号原样保留。
func TestQueryStringWildcardAndRegexpValuesReachTheirOperatorsAsWritten(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	fields := metadata.FieldsMap{"f": {FieldType: "keyword"}}
	for q, c := range map[string]struct {
		pattern     string
		matches     []string
		doesntMatch []string
	}{
		`f:a\\b*`:     {pattern: `a\\b%`, matches: []string{`a\b`, `a\bc`}, doesntMatch: []string{`ab`, `a\\b`}},
		`f:C\:\\win*`: {pattern: `C\:\\win%`, matches: []string{`C:\win`, `C:\windows`}, doesntMatch: []string{`C:win`, `C\:\win`}},
		`f:a*b`:       {pattern: `a%b`, matches: []string{`ab`, `axyb`}, doesntMatch: []string{`ba`}},
		`f:/a\.b/`:    {pattern: `a\.b`},
		`f:/\d+/`:     {pattern: `\d+`},
		`f:/it's/`:    {pattern: `it's`},
		`f:/a\\/`:     {pattern: `a\\`},
	} {
		t.Run(q, func(t *testing.T) {
			node := ParseLuceneWithVisitor(ctx, q, Option{FieldsMap: fields})
			require.NoError(t, node.Error())
			sql := node.String()
			literals, tokens := dorisLiterals(t, sql)
			require.Len(t, literals, 1, "SQL %s", sql)
			assert.Equal(t, 3, tokens, "SQL %s: field, operator, one literal", sql)
			assert.Equal(t, c.pattern, literals[0], "SQL %s", sql)
			for _, s := range c.matches {
				assert.True(t, likeMatches(literals[0], s), "%s should match %q", literals[0], s)
			}
			for _, s := range c.doesntMatch {
				assert.False(t, likeMatches(literals[0], s), "%s should not match %q", literals[0], s)
			}
		})
	}
}

// 写进 SQL 字面量的值里有反斜杠紧跟单引号时，渲染 SQL 具名报错：这类值经计算平台查询引擎重新输出后不能保持原值。
// 通配、正则保留写法里的反斜杠，词项、短语、范围的值先去掉 query_string 的转义再检查。ES 的 DSL 路径不渲染 SQL，不受影响；
// 直连 Doris（NativeSQL）不经查询引擎，照常渲染，字面量按 MySQL 规则还原后是写进去的值。
func TestQueryStringSQLRejectsBackslashQuoteValues(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	fields := metadata.FieldsMap{"f": {FieldType: "keyword"}}
	for q, native := range map[string][]string{
		`f:it\'s*`:        {`it\'s%`},    // 通配：值是 it\'s*
		`f:/a\'b/`:        {`a\'b`},      // 正则：值是 a\'b
		`f:a\\\'b`:        {`a\'b`},      // 词项：去掉转义后是 a\'b
		`f:[a\\\'b TO z]`: {`a\'b`, `z`}, // 范围的起点
	} {
		t.Run(q, func(t *testing.T) {
			node := ParseLuceneWithVisitor(ctx, q, Option{FieldsMap: fields})
			require.NoError(t, node.Error(), "the query itself parses; only SQL rendering refuses the value")
			sql := node.String()
			err := node.Error()
			require.Error(t, err, "SQL %s", sql)
			assert.Contains(t, err.Error(), "backslash followed by a single quote")
			assert.Contains(t, err.Error(), "field f ")

			// ES 的 DSL 路径照常
			esNode := ParseLuceneWithVisitor(ctx, q, Option{FieldsMap: fields})
			require.NoError(t, esNode.Error())
			must, should, mustNot := esNode.DSL()
			assert.NotEmpty(t, append(append(must, should...), mustNot...))

			nativeNode := ParseLuceneWithVisitor(ctx, q, Option{FieldsMap: fields, NativeSQL: true})
			nativeSQL := nativeNode.String()
			require.NoError(t, nativeNode.Error(), "SQL %s", nativeSQL)
			literals, _ := dorisLiterals(t, nativeSQL)
			assert.Equal(t, native, literals, "SQL %s", nativeSQL)
		})
	}
	for _, q := range []string{`f:it\\s*`, `f:/a\\b/`, `f:it's`, `f:/it's/`} {
		t.Run("accepted "+q, func(t *testing.T) {
			node := ParseLuceneWithVisitor(ctx, q, Option{FieldsMap: fields})
			sql := node.String()
			require.NoError(t, node.Error(), "SQL %s", sql)
		})
	}
}
