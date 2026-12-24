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
	"fmt"
	"regexp"
	"strings"

	antlr "github.com/antlr4-go/antlr/v4"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/lucene_parser/gen"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

type Option struct {
	reverseFieldAlias map[string]string
	// sqlErr 记下 String() 渲染 SQL 时遇到的第一个错误，所有节点共用，由根节点的 Error() 返回
	sqlErr *error

	FieldsMap       metadata.FieldsMap
	FieldEncodeFunc func(string) string
	// NativeSQL 表示 SQL 由 UQ 直接交给存储执行，不经计算平台的查询引擎重新输出，值不做 CheckSQLStringValue 检查
	NativeSQL bool
}

// ParseLuceneWithVisitor 解析
func ParseLuceneWithVisitor(ctx context.Context, q string, opt Option) Node {
	defer func() {
		if r := recover(); r != nil {
			_ = metadata.NewMessage(
				metadata.MsgParserLucene,
				"Lucene 语法解析异常",
			).Error(ctx, fmt.Errorf("%v", r))
		}
	}()

	opt.reverseFieldAlias = make(map[string]string)
	opt.sqlErr = new(error)
	for k, v := range opt.FieldsMap {
		if v.AliasName != "" {
			opt.reverseFieldAlias[v.AliasName] = k
		}
	}

	if q == "" || q == "*" {
		return &StringNode{
			Value: "",
		}
	}

	q = convertSingleQuotes(q)

	is := antlr.NewInputStream(q)
	lexer := gen.NewLuceneLexer(is)

	lexerErrorListener := NewCustomErrorListener()

	lexer.RemoveErrorListeners()
	lexer.AddErrorListener(lexerErrorListener)

	tokens := antlr.NewCommonTokenStream(lexer, antlr.TokenDefaultChannel)
	parser := gen.NewLuceneParser(tokens)
	parserErrorListener := NewCustomErrorListener()
	parser.RemoveErrorListeners()
	parser.AddErrorListener(parserErrorListener)

	visitor := &LogicNode{}
	visitor.WithOption(opt)
	query := parser.TopLevelQuery()
	if lexerErrorListener.HasErrors() {
		return getErrorNode(lexerErrorListener.GetFirstError())
	}
	if parserErrorListener.HasErrors() {
		return getErrorNode(parserErrorListener.GetFirstError())
	}

	if query == nil {
		return getErrorNode(fmt.Sprintf("parse lucene query (%s) error: query is nil", q))
	}

	query.Accept(visitor)
	return visitor
}

// NormalizeQueryStringSyntax adapts UQ-compatible query syntax before it is
// delegated to a native query_string parser.
func NormalizeQueryStringSyntax(q string) string {
	normalizedQuery := convertSingleQuotes(q)
	lexer := gen.NewLuceneLexer(antlr.NewInputStream(normalizedQuery))
	lexerErrorListener := NewCustomErrorListener()
	lexer.RemoveErrorListeners()
	lexer.AddErrorListener(lexerErrorListener)

	tokens := antlr.NewCommonTokenStream(lexer, antlr.TokenDefaultChannel)
	parser := gen.NewLuceneParser(tokens)
	parserErrorListener := NewCustomErrorListener()
	parser.RemoveErrorListeners()
	parser.AddErrorListener(parserErrorListener)

	query := parser.TopLevelQuery()
	if lexerErrorListener.HasErrors() || parserErrorListener.HasErrors() || query == nil {
		return q
	}

	normalizer := &booleanOperatorNormalizer{
		BaseLuceneParserListener: &gen.BaseLuceneParserListener{},
		query:                    []rune(normalizedQuery),
	}
	antlr.ParseTreeWalkerDefault.Walk(normalizer, query)
	return strings.TrimRight(string(normalizer.query), " \t\n\r\u3000")
}

type booleanOperatorNormalizer struct {
	*gen.BaseLuceneParserListener
	query []rune
}

func (n *booleanOperatorNormalizer) EnterDisjQuery(ctx *gen.DisjQueryContext) {
	operators := ctx.AllOR()
	for i, operator := range operators {
		if i == len(operators)-1 && len(operators) == len(ctx.AllConjQuery()) {
			n.remove(operator.GetSymbol())
			continue
		}
		n.replace(operator.GetSymbol(), "OR")
	}
}

func (n *booleanOperatorNormalizer) EnterConjQuery(ctx *gen.ConjQueryContext) {
	operators := ctx.AllAND()
	for i, operator := range operators {
		if i == len(operators)-1 && len(operators) == len(ctx.AllModClause()) {
			n.remove(operator.GetSymbol())
			continue
		}
		n.replace(operator.GetSymbol(), "AND")
	}
}

func (n *booleanOperatorNormalizer) EnterModifier(ctx *gen.ModifierContext) {
	if operator := ctx.NOT(); operator != nil {
		n.replace(operator.GetSymbol(), "NOT")
	}
}

func (n *booleanOperatorNormalizer) replace(token antlr.Token, replacement string) {
	start, stop := token.GetStart(), token.GetStop()
	replacementRunes := []rune(replacement)
	if start < 0 || stop >= len(n.query) || stop-start+1 != len(replacementRunes) {
		return
	}
	copy(n.query[start:stop+1], replacementRunes)
}

func (n *booleanOperatorNormalizer) remove(token antlr.Token) {
	start, stop := token.GetStart(), token.GetStop()
	if start < 0 || stop >= len(n.query) {
		return
	}
	for i := start; i <= stop; i++ {
		n.query[i] = ' '
	}
}

// CustomErrorListener captures syntax errors during parsing
type CustomErrorListener struct {
	*antlr.DefaultErrorListener
	errors []string
}

func NewCustomErrorListener() *CustomErrorListener {
	return &CustomErrorListener{
		DefaultErrorListener: antlr.NewDefaultErrorListener(),
		errors:               make([]string, 0),
	}
}

func (c *CustomErrorListener) SyntaxError(recognizer antlr.Recognizer, offendingSymbol any, line, column int, msg string, e antlr.RecognitionException) {
	c.errors = append(c.errors, fmt.Sprintf("syntax error: %s", msg))
}

func (c *CustomErrorListener) HasErrors() bool {
	return len(c.errors) > 0
}

func (c *CustomErrorListener) GetFirstError() string {
	if len(c.errors) > 0 {
		return c.errors[0]
	}
	return ""
}

var singleQuotePattern = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'`)

// convertSingleQuotes converts single-quoted strings to double-quoted strings,
// preserving existing double-quoted strings. Internal escaping is adjusted:
// \' → ', " → \".
func convertSingleQuotes(q string) string {
	if !strings.ContainsRune(q, '\'') {
		return q
	}
	return singleQuotePattern.ReplaceAllStringFunc(q, func(m string) string {
		if m[0] == '"' {
			return m
		}
		inner := m[1 : len(m)-1]
		inner = strings.ReplaceAll(inner, `\'`, `'`)
		inner = strings.ReplaceAll(inner, `"`, `\"`)
		return `"` + inner + `"`
	})
}
