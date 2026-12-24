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
	"regexp"
	"strings"

	antlr "github.com/antlr4-go/antlr/v4"
	elastic "github.com/olivere/elastic/v7"
	"github.com/spf13/cast"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

type BaseNode struct {
	antlr.BaseParseTreeVisitor

	Option Option
}

func (n *BaseNode) MakeInitNode(node Node) Node {
	node.WithOption(n.Option)
	return node
}

func (n *BaseNode) WithOption(opt Option) Node {
	n.Option = opt
	return n
}

func (n *BaseNode) SetField(Node) {
}

func (n *BaseNode) String() string {
	return ""
}

func (n *BaseNode) DSL() ([]elastic.Query, []elastic.Query, []elastic.Query) {
	return nil, nil, nil
}

func (n *BaseNode) Error() error {
	return nil
}

// recordSQLError 记下渲染 SQL 时遇到的第一个错误。
func (n *BaseNode) recordSQLError(err error) {
	if err != nil && n.Option.sqlErr != nil && *n.Option.sqlErr == nil {
		*n.Option.sqlErr = err
	}
}

func (n *BaseNode) Next(next Node, ctx antlr.RuleNode) {
	next.WithOption(n.Option)
	for _, child := range ctx.GetChildren() {
		switch tree := child.(type) {
		case antlr.ParseTree:
			// log.Debugf(context.TODO(), `"ENTER","%T","%s"`, tree, tree.GetText())
			tree.Accept(next)
			// log.Debugf(context.TODO(), `"EXIT","%T","%s"`, tree, tree.GetText())
		}
	}
}

func MergeQuery(must []elastic.Query, should []elastic.Query, mustNot []elastic.Query) elastic.Query {
	must, should, mustNot = filterQuery(must, should, mustNot)
	if len(mustNot) == 0 && len(should) == 0 {
		if len(must) == 1 {
			return must[0]
		} else if len(must) == 0 {
			return nil
		}
	}

	return elastic.NewBoolQuery().Must(must...).Should(should...).MustNot(mustNot...)
}

func getErrorNode(s string) Node {
	return &ErrorNode{value: s}
}

var (
	boostPattern  = regexp.MustCompile(`^(.+)\^([\d\.]+)$`) // boostValue^boost
	rangePattern  = regexp.MustCompile(`^([\[{])(.+)TO(.+)([\]}])$`)
	regexpPattern = regexp.MustCompile(`^/(.+)/$`)
)

func extractBoost(s string) (baseValue string, boost string) {
	matches := boostPattern.FindStringSubmatch(s)

	if len(matches) == 3 {
		baseValue = matches[1]
		boost = matches[2]
	} else {
		baseValue = s
		boost = ""
	}
	return baseValue, boost
}

func extractRange(s string, boost string) (node Node, matched bool) {
	matches := rangePattern.FindStringSubmatch(s)

	// 完整匹配, 开始括号, : 起始值, 结束值, 结束括号
	matched = len(matches) == 5
	if matched {
		startBracket := matches[1] // [ 或 {
		startValue := matches[2]   // 起始值
		endValue := matches[3]     // 结束值
		endBracket := matches[4]   // ] 或 }

		node = &RangeNode{
			IsIncludeStart: startBracket == "[",
			IsIncludeEnd:   endBracket == "]",
			Boost:          boost,
		}

		startValue = strings.Trim(startValue, `"`)
		if startValue != "*" {
			rangeNode := node.(*RangeNode)
			rangeNode.Start = &StringNode{
				Value: startValue,
			}
		}

		endValue = strings.Trim(endValue, `"`)
		if endValue != "*" {
			rangeNode := node.(*RangeNode)
			rangeNode.End = &StringNode{
				Value: endValue,
			}
		}
	}
	return node, matched
}

func extractRegexp(s string, boost string) (node Node, matched bool) {
	matches := regexpPattern.FindStringSubmatch(s)

	// matches[0]: 完整匹配, matches[1]: 正则表达式内容
	matched = len(matches) == 2
	if matched {
		pattern := matches[1]

		node = &RegexpNode{
			Value: pattern,
			Boost: boost,
		}
	}
	return node, matched
}

// containsUnescapedStar 检查字符串是否包含未转义的 * 通配符
func containsUnescapedStar(s string) bool {
	unescaped := strings.ReplaceAll(s, `\*`, "")
	return strings.Contains(unescaped, "*")
}

func extractWildCard(s string, boost string) (node Node, matched bool) {
	// 检查通配符: 移除转义后的通配符
	unescapeStr := strings.ReplaceAll(s, `\*`, "")
	unescapeStr = strings.ReplaceAll(unescapeStr, `\?`, "")

	matched = strings.ContainsAny(unescapeStr, "*?")
	if matched {
		node = &WildCardNode{
			Value: s,
			Boost: boost,
		}
	}
	return node, matched
}

func parseTerm(s string) Node {
	baseValue, boost := extractBoost(s)

	rangeNode, rangeMatched := extractRange(baseValue, boost)
	if rangeMatched {
		return rangeNode
	}

	regexpNode, regexpMatched := extractRegexp(baseValue, boost)
	if regexpMatched {
		return regexpNode
	}

	wildCardNode, wildCardMatched := extractWildCard(baseValue, boost)
	if wildCardMatched {
		return wildCardNode
	}

	return &StringNode{
		Value: baseValue,
		Boost: boost,
	}
}

func filterQuery(must []elastic.Query, should []elastic.Query, mustNot []elastic.Query) ([]elastic.Query, []elastic.Query, []elastic.Query) {
	if len(should) == 1 && len(must) == 0 && len(mustNot) == 0 {
		must = append(must, should...)
		should = nil
	}

	return must, should, mustNot
}

func realStringValue(value string) any {
	// 判断是否是数字，如果是则返回数字
	res, err := cast.ToFloat64E(value)
	if err != nil {
		return value
	}
	return res
}

// ConditionNodeWalk 用于提取 LabelMap 候选条件。
// 这里必须只输出“全局必然正向约束”，否则后续 ES 聚合 terms.include 会被错误收窄。
func ConditionNodeWalk(node Node, fn func(key string, operator string, isWildcard bool, values ...string)) {
	conditionNodeWalk(node, false, fn)
}

// SelectedValuesWalk 对查询串里每个没有被取反的条件调用一次 fn，不管它是不是每个命中的文档都满足。
// equal 为假表示选中的取值列不出来（通配、正则、范围、比较、模糊、判断非空）。
func SelectedValuesWalk(node Node, fn func(field string, equal bool, values ...string)) {
	selectedValuesWalk(node, false, fn)
}

func selectedValuesWalk(node Node, reversed bool, fn func(field string, equal bool, values ...string)) {
	switch n := node.(type) {
	case *LogicNode:
		reversed = toggleReverse(reversed, n.reverseOp)
		for _, child := range n.Nodes {
			selectedValuesWalk(child, reversed, fn)
		}
	case *ConditionNode:
		reversed = toggleReverse(reversed, n.reverseOp)
		if v, ok := n.value.(*LogicNode); ok {
			v.SetField(n.field)
			selectedValuesWalk(v, reversed, fn)
			return
		}
		if n.value == nil || n.field == nil || reversed {
			return
		}
		label, ok := conditionNodeLabel(n, false)
		fn(n.field.String(), ok && label.isEqual, label.values...)
	}
}

func conditionNodeWalk(node Node, reversed bool, fn func(key string, operator string, isWildcard bool, values ...string)) {
	if node == nil {
		return
	}

	switch n := node.(type) {
	case *ConditionNode:
		conditionNodeWalkCondition(n, reversed, fn)
	case *LogicNode:
		conditionNodeWalkLogic(n, reversed, fn)
	}
}

func conditionNodeWalkCondition(n *ConditionNode, reversed bool, fn func(key string, operator string, isWildcard bool, values ...string)) {
	if n.value == nil {
		return
	}

	reversed = toggleReverse(reversed, n.reverseOp)
	if v, ok := n.value.(*LogicNode); ok {
		v.SetField(n.field)
		conditionNodeWalkLogic(v, reversed, fn)
		return
	}

	label, ok := conditionNodeLabel(n, reversed)
	if !ok {
		return
	}
	fn(label.field, label.operator, label.isWildcard, label.values...)
}

func conditionNodeWalkLogic(n *LogicNode, reversed bool, fn func(key string, operator string, isWildcard bool, values ...string)) {
	reversed = toggleReverse(reversed, n.reverseOp)
	if reversed {
		// NOT 作用到复合表达式时，内部反转后的正向叶子可能只是可选分支。
		// 例如 NOT(a AND NOT b) 等价于 NOT a OR b，b 不能作为全局 include。
		// 只有单子节点可以安全继续向下传递 NOT 语义。
		if len(n.Nodes) == 1 {
			conditionNodeWalk(n.Nodes[0], reversed, fn)
		}
		return
	}

	if logicNodeIsConjunction(n) {
		for _, ln := range n.Nodes {
			conditionNodeWalk(ln, reversed, fn)
		}
		return
	}

	// 同字段 OR/隐式 OR 枚举可以安全作为该字段的 include 白名单。
	// 例如 level:("warn" "error") 说明所有命中文档的 level 都在这组值内。
	if labels, ok := sameFieldDisjunctionLabels(n); ok {
		for _, label := range labels {
			fn(label.field, label.operator, label.isWildcard, label.values...)
		}
		return
	}

	// 混合表达式中只提取实际会进入 must 的子句，保持与 LogicNode.DSL() 的执行语义一致。
	// 例如 +level:warn status:error 可以提取 level，但 +level:warn OR status:error 不能提取。
	conditionNodeWalkRequiredClauses(n, reversed, fn)
}

func conditionNodeWalkRequiredClauses(n *LogicNode, reversed bool, fn func(key string, operator string, isWildcard bool, values ...string)) {
	for i, node := range n.Nodes {
		if logicNodeConditionIsMust(n, i, node) {
			conditionNodeWalk(node, reversed, fn)
		}
	}
}

func logicNodeConditionIsMust(n *LogicNode, index int, node *ConditionNode) bool {
	logic := logicNodeConditionOperator(n, index)
	return logic == logicAnd || (logic == "" && (node.reverseOp || node.mustOp))
}

// logicNodeConditionOperator 对齐 LogicNode.DSL() 对第一个子句 operator 的特殊处理。
func logicNodeConditionOperator(n *LogicNode, index int) string {
	if index == 0 {
		if len(n.logics) > 0 {
			return n.logics[index]
		}
		return ""
	}
	return logicNodeOperator(n, index)
}

type conditionWalkLabel struct {
	field      string
	operator   string
	isWildcard bool
	// isEqual 表示条件就是字段等于 values；operator 不区分比较、模糊匹配和判断非空，不能用来判断。
	isEqual bool
	values  []string
}

func logicNodeIsConjunction(n *LogicNode) bool {
	for i := 1; i < len(n.Nodes); i++ {
		if logicNodeOperator(n, i) != logicAnd {
			return false
		}
	}
	return true
}

func logicNodeIsDisjunction(n *LogicNode) bool {
	if len(n.Nodes) <= 1 {
		return false
	}

	for i, node := range n.Nodes {
		if node.mustOp || node.reverseOp {
			return false
		}
		if i == 0 {
			continue
		}
		if !logicNodeOperatorIsDisjunction(n, i) {
			return false
		}
	}
	return true
}

func logicNodeOperatorIsDisjunction(n *LogicNode, index int) bool {
	switch logicNodeOperator(n, index) {
	case logicOR, "":
		return true
	default:
		return false
	}
}

func logicNodeOperator(n *LogicNode, index int) string {
	if index <= 0 || index-1 >= len(n.logics) {
		return ""
	}
	return n.logics[index-1]
}

func sameFieldDisjunctionLabels(n *LogicNode) ([]conditionWalkLabel, bool) {
	if !logicNodeIsDisjunction(n) {
		return nil, false
	}

	labels := make([]conditionWalkLabel, 0, len(n.Nodes))
	var (
		field    string
		hasField bool
	)
	for _, node := range n.Nodes {
		label, ok := positiveLeafLabel(node)
		if !ok {
			return nil, false
		}
		if !hasField {
			field = label.field
			hasField = true
		} else if field != label.field {
			return nil, false
		}
		labels = append(labels, label)
	}

	return labels, true
}

func positiveLeafLabel(n *ConditionNode) (conditionWalkLabel, bool) {
	if n.value == nil || n.reverseOp {
		return conditionWalkLabel{}, false
	}

	if v, ok := n.value.(*LogicNode); ok {
		v.SetField(n.field)
		if len(v.Nodes) != 1 || v.reverseOp {
			return conditionWalkLabel{}, false
		}
		return positiveLeafLabel(v.Nodes[0])
	}

	return conditionNodeLabel(n, false)
}

func conditionNodeLabel(n *ConditionNode, reversed bool) (conditionWalkLabel, bool) {
	var (
		field      string
		op         string
		isWildcard bool
		isEqual    bool
	)
	if n.field != nil {
		field = n.field.String()
	}
	if n.op != nil {
		op = n.op.String()
	}

	value := n.value.String()

	switch n.value.(type) {
	case *WildCardNode:
		op = metadata.ConditionContains
		isWildcard = true
		value = normalizeWildcardConditionValue(value)
	case *RegexpNode:
		op = metadata.ConditionRegEqual
	case *StringNode:
		value = normalizeStringConditionValue(value, n.isQuoted)
		// field:"" 查的是字段存在，不是等于空串。
		isEqual = op == "" && n.fuzziness == "" && value != ""
		op = metadata.ConditionEqual
	default:
		return conditionWalkLabel{}, false
	}

	if reversed {
		op = reverseConditionOperator(op)
	}

	return conditionWalkLabel{
		field:      field,
		operator:   op,
		isWildcard: isWildcard,
		isEqual:    isEqual,
		values:     []string{value},
	}, true
}

func toggleReverse(reversed, current bool) bool {
	return reversed != current
}

func reverseConditionOperator(op string) string {
	switch op {
	case metadata.ConditionEqual:
		return metadata.ConditionNotEqual
	case metadata.ConditionNotEqual:
		return metadata.ConditionEqual
	case metadata.ConditionContains:
		return metadata.ConditionNotContains
	case metadata.ConditionNotContains:
		return metadata.ConditionContains
	case metadata.ConditionRegEqual:
		return metadata.ConditionNotRegEqual
	case metadata.ConditionNotRegEqual:
		return metadata.ConditionRegEqual
	default:
		return op
	}
}

func normalizeStringConditionValue(value string, isQuoted bool) string {
	chars := []rune(value)
	var builder strings.Builder
	for i := 0; i < len(chars); i++ {
		if chars[i] == '\\' && i+1 < len(chars) {
			builder.WriteRune(chars[i+1])
			i++
			continue
		}
		builder.WriteRune(chars[i])
	}
	value = builder.String()
	if isQuoted {
		value = strings.Trim(value, `"`)
	}
	return value
}

func normalizeWildcardConditionValue(value string) string {
	chars := []rune(value)
	var builder strings.Builder
	for i := 0; i < len(chars); i++ {
		if chars[i] == '\\' && i+1 < len(chars) {
			next := chars[i+1]
			switch next {
			case '*', '?', '\\':
				builder.WriteRune('\\')
				builder.WriteRune(next)
			default:
				builder.WriteRune(next)
			}
			i++
			continue
		}
		builder.WriteRune(chars[i])
	}
	return builder.String()
}
