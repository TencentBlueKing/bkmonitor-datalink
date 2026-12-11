// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// templatePart 表示已解析纯大括号模板的一个字面段或变量引用段。
type templatePart struct {
	isVar bool
	text  string
}

// CompiledTemplate 是经过静态校验的纯大括号变量替换模板。
// 仅允许 {{field}} 与 {{primary.field}} 形式的简单字段引用，明确拒绝 Jinja 语法与函数调用。
type CompiledTemplate struct {
	raw   string
	parts []templatePart
	refs  []string
}

// Raw 返回模板原始文本。
func (t *CompiledTemplate) Raw() string {
	if t == nil {
		return ""
	}
	return t.raw
}

// Refs 返回模板中去重且保持首次出现顺序的变量名列表。
func (t *CompiledTemplate) Refs() []string {
	if t == nil {
		return nil
	}
	return slices.Clone(t.refs)
}

// HasVars 指示模板是否包含至少一个变量占位符。
func (t *CompiledTemplate) HasVars() bool {
	return t != nil && len(t.refs) > 0
}

// ParseTemplate 严格解析纯大括号模板，拒绝 {% %}、{# #}、函数调用、管道与非法占位符。
func ParseTemplate(tmpl string) (*CompiledTemplate, error) {
	if strings.Contains(tmpl, "{%") || strings.Contains(tmpl, "%}") {
		return nil, fmt.Errorf("%w: jinja statement syntax is forbidden in template", ErrInvalid)
	}
	if strings.Contains(tmpl, "{#") || strings.Contains(tmpl, "#}") {
		return nil, fmt.Errorf("%w: jinja comment syntax is forbidden in template", ErrInvalid)
	}

	var parts []templatePart
	var refs []string
	seen := make(map[string]struct{})

	i := 0
	for i < len(tmpl) {
		openIdx := strings.Index(tmpl[i:], "{{")
		if openIdx < 0 {
			rest := tmpl[i:]
			if strings.Contains(rest, "}}") {
				return nil, fmt.Errorf("%w: unmatched closing braces '}}' in template", ErrInvalid)
			}
			if rest != "" {
				parts = append(parts, templatePart{text: rest})
			}
			break
		}
		openAbs := i + openIdx
		literal := tmpl[i:openAbs]
		if strings.Contains(literal, "}}") {
			return nil, fmt.Errorf("%w: unmatched closing braces '}}' in template", ErrInvalid)
		}
		if literal != "" {
			parts = append(parts, templatePart{text: literal})
		}

		// 查找匹配的 "}}"，同时拒绝嵌套 "{{{" 或内部包含 "{{"。
		afterOpen := openAbs + 2
		closeIdx := strings.Index(tmpl[afterOpen:], "}}")
		if closeIdx < 0 {
			return nil, fmt.Errorf("%w: unclosed '{{' in template", ErrInvalid)
		}
		expr := tmpl[afterOpen : afterOpen+closeIdx]
		if strings.Contains(expr, "{{") || strings.Contains(expr, "{") || strings.Contains(expr, "}") {
			return nil, fmt.Errorf("%w: nested braces are forbidden in template placeholder %q", ErrInvalid, expr)
		}

		varName, err := validateTemplateVarExpr(expr)
		if err != nil {
			return nil, err
		}
		parts = append(parts, templatePart{isVar: true, text: varName})
		if _, ok := seen[varName]; !ok {
			seen[varName] = struct{}{}
			refs = append(refs, varName)
		}
		i = afterOpen + closeIdx + 2
	}

	return &CompiledTemplate{
		raw:   tmpl,
		parts: parts,
		refs:  refs,
	}, nil
}

// validateTemplateVarExpr 校验占位符内部仅包含合法字段引用，不允许空格表达式、管道或函数调用。
func validateTemplateVarExpr(expr string) (string, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty template placeholder '{{}}'", ErrInvalid)
	}
	if strings.ContainsAny(trimmed, " \t\r\n|()[]\"'`+-*/=!<>?:;,\\$") {
		return "", fmt.Errorf("%w: forbidden expression or function call in template placeholder %q", ErrInvalid, trimmed)
	}
	segments := strings.Split(trimmed, ".")
	if len(segments) > 2 {
		// 仅支持 {{field}} 或 {{primary.field}}，不允许任意链式属性调用。
		return "", fmt.Errorf("%w: template placeholder %q only supports '{{field}}' or '{{primary.field}}'", ErrInvalid, trimmed)
	}
	if len(segments) == 2 && segments[0] != "primary" {
		return "", fmt.Errorf("%w: template placeholder %q only supports 'primary.' prefix", ErrInvalid, trimmed)
	}
	fieldPart := segments[len(segments)-1]
	if !isValidFieldIdentifier(fieldPart) {
		return "", fmt.Errorf("%w: invalid field identifier %q in template", ErrInvalid, trimmed)
	}
	return trimmed, nil
}

func isValidFieldIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// Render 使用调用方提供的查找函数渲染模板。
// 若任一变量缺失或值为 nil，返回包裹 ErrTemplateVarMissing 的错误，避免静默渲染 "<nil>"。
func (t *CompiledTemplate) Render(lookup func(string) (any, bool)) (string, error) {
	if t == nil {
		return "", nil
	}
	if len(t.parts) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.Grow(len(t.raw))
	for _, part := range t.parts {
		if !part.isVar {
			b.WriteString(part.text)
			continue
		}
		if lookup == nil {
			return "", fmt.Errorf("%w: %s", ErrTemplateVarMissing, part.text)
		}
		val, ok := lookup(part.text)
		if !ok || val == nil {
			return "", fmt.Errorf("%w: %s", ErrTemplateVarMissing, part.text)
		}
		formatted, err := formatTemplateValue(val)
		if err != nil {
			return "", fmt.Errorf("format template variable %q: %w", part.text, err)
		}
		b.WriteString(formatted)
	}
	return b.String(), nil
}

// RenderTemplate 编译并渲染纯大括号模板；语法非法返回 ErrInvalid，变量缺失返回 ErrTemplateVarMissing。
func RenderTemplate(tmpl string, lookup func(string) (any, bool)) (string, error) {
	compiled, err := ParseTemplate(tmpl)
	if err != nil {
		return "", err
	}
	return compiled.Render(lookup)
}

func formatTemplateValue(val any) (string, error) {
	switch v := val.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.Itoa(v), nil
	case int8:
		return strconv.FormatInt(int64(v), 10), nil
	case int16:
		return strconv.FormatInt(int64(v), 10), nil
	case int32:
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case uint:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint8:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint16:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint32:
		return strconv.FormatUint(uint64(v), 10), nil
	case uint64:
		return strconv.FormatUint(v, 10), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case json.Number:
		return v.String(), nil
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(encoded), nil
	}
}
