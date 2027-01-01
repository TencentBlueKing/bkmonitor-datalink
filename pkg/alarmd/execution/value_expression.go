// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"math"
	"strconv"
	"strings"
)

// ValueExpression is a metric merge of one reference, used once, and numbers,
// by arithmetic and comparisons: what it makes of a point of the reference is
// told from the point alone. The nil one is the reference itself.
type ValueExpression struct{ root *valueNode }

// valueNode is a number, the reference, or an operation on two nodes one of
// which, at most, has the reference in it.
type valueNode struct {
	operator    string
	reference   bool
	number      float64
	truth       bool
	left, right *valueNode
}

// ParseValueExpression reads expression as one over reference, and false for
// what is no such one: another name, the reference not there or there twice,
// a function, a selector, a matching or a set operator, or two numbers
// compared without bool, which is no expression.
//
// It binds as PromQL does: ^ first and from the right, then a sign, then
// * / %, then + -, then a comparison.
func ParseValueExpression(expression, reference string) (*ValueExpression, bool) {
	parser := &valueParser{text: expression, reference: reference}
	root, ok := parser.operations(0)
	if !ok || parser.references != 1 || parser.word() != "" {
		return nil, false
	}
	if root.reference {
		return nil, true
	}
	return &ValueExpression{root: root}, true
}

// Of is the point the expression makes of value, and false where it makes
// none: one a comparison leaves out, or no number.
func (expression *ValueExpression) Of(value float64) (float64, bool) {
	if expression != nil {
		value = expression.root.of(value)
	}
	return value, !math.IsNaN(value)
}

func (node *valueNode) of(value float64) float64 {
	switch {
	case node.reference:
		return value
	case node.operator == "":
		return node.number
	}
	left, right := node.left.of(value), node.right.of(value)
	switch node.operator {
	case "+":
		return left + right
	case "-":
		return left - right
	case "*":
		return left * right
	case "/":
		return left / right
	case "%":
		return math.Mod(left, right)
	case "^":
		return math.Pow(left, right)
	}
	// A comparison keeps the reference's side, whichever it is written on,
	// and has nothing to say of a point that is not there.
	kept := left
	if node.right.holds() {
		kept = right
	}
	if math.IsNaN(kept) {
		return kept
	}
	holds := map[string]bool{"==": left == right, "!=": left != right, "<": left < right, ">": left > right,
		"<=": left <= right, ">=": left >= right}[node.operator]
	switch {
	case node.truth && holds:
		return 1
	case node.truth:
		return 0
	case holds:
		return kept
	}
	return math.NaN()
}

// holds is whether the reference is in node.
func (node *valueNode) holds() bool {
	return node.reference || node.operator != "" && (node.left.holds() || node.right.holds())
}

// valueParser reads an expression a word at a time: an operator, a
// parenthesis, a number or a name.
type valueParser struct {
	text, reference string
	references      int
}

// valueOperators is how tightly each operator binds; a sign binds between
// the last two.
var valueOperators = map[string]int{"==": 1, "!=": 1, "<": 1, ">": 1, "<=": 1, ">=": 1, "+": 2, "-": 2, "*": 3, "/": 3, "%": 3, "^": 5}

const (
	valueComparison = 1
	valueSign       = 4
	valuePower      = 5
)

// word is the next one, not taken: empty at the end, and what starts with a
// character none does.
func (parser *valueParser) word() string {
	parser.text = strings.TrimLeft(parser.text, " \t\r\n")
	if parser.text == "" {
		return ""
	}
	if len(parser.text) > 1 && valueOperators[parser.text[:2]] > 0 {
		return parser.text[:2]
	}
	end := 0
	for end < len(parser.text) {
		c := parser.text[end]
		exponent := end > 0 && (c == '+' || c == '-') && (parser.text[end-1] == 'e' || parser.text[end-1] == 'E') &&
			(parser.text[0] == '.' || parser.text[0] >= '0' && parser.text[0] <= '9') && !strings.HasPrefix(strings.ToLower(parser.text), "0x")
		if c != '_' && c != '.' && c != ':' && !exponent && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			break
		}
		end++
	}
	return parser.text[:max(end, 1)]
}

func (parser *valueParser) take() string {
	word := parser.word()
	parser.text = parser.text[len(word):]
	return word
}

// operations reads operands joined by operators that bind at least as
// tightly as least.
func (parser *valueParser) operations(least int) (*valueNode, bool) {
	left, ok := parser.operand()
	for ok {
		operator := parser.word()
		binds := valueOperators[operator]
		if binds == 0 || binds < least {
			return left, true
		}
		parser.take()
		truth := binds == valueComparison && strings.EqualFold(parser.word(), "bool")
		if truth {
			parser.take()
		}
		next := binds + 1
		if binds == valuePower {
			next = binds
		}
		var right *valueNode
		if right, ok = parser.operations(next); !ok {
			break
		}
		if binds == valueComparison && !truth && !left.holds() && !right.holds() {
			return nil, false
		}
		left = &valueNode{operator: operator, truth: truth, left: left, right: right}
	}
	return nil, false
}

func (parser *valueParser) operand() (*valueNode, bool) {
	word := parser.take()
	switch word {
	case "(":
		inside, ok := parser.operations(0)
		return inside, ok && parser.take() == ")"
	case "+", "-":
		signed, ok := parser.operations(valueSign)
		if !ok || word == "+" {
			return signed, ok
		}
		// Of nought it is minus nought, where the storage has nought: what is
		// divided by it is infinite either way, and no answer.
		return &valueNode{operator: "*", left: &valueNode{number: -1}, right: signed}, true
	case parser.reference:
		parser.references++
		return &valueNode{reference: true}, true
	}
	number, err := strconv.ParseFloat(word, 64)
	if err != nil || strings.ContainsAny(word, "_pP") || !strings.ContainsAny(word[:1], ".0123456789") {
		return nil, false
	}
	return &valueNode{number: number}, true
}
