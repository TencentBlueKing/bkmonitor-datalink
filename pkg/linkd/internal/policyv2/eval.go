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
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// TriState 表示三值安全逻辑的求值结果：True、False、Unknown。
// 任何字段缺失、类型不匹配或外部依赖不可达必须返回 TriUnknown，且经否定操作不可翻转为 TriTrue。
type TriState uint8

const (
	TriFalse TriState = iota
	TriTrue
	TriUnknown
)

// String 返回三值状态的规范文本表示。
func (t TriState) String() string {
	switch t {
	case TriTrue:
		return "true"
	case TriFalse:
		return "false"
	default:
		return "unknown"
	}
}

// And 按 Kleene 三值逻辑计算合取：False 吸收 Unknown，True AND Unknown = Unknown。
func (t TriState) And(other TriState) TriState {
	if t == TriFalse || other == TriFalse {
		return TriFalse
	}
	if t == TriTrue && other == TriTrue {
		return TriTrue
	}
	return TriUnknown
}

// Or 按 Kleene 三值逻辑计算析取：True 吸收 Unknown，False OR Unknown = Unknown。
func (t TriState) Or(other TriState) TriState {
	if t == TriTrue || other == TriTrue {
		return TriTrue
	}
	if t == TriFalse && other == TriFalse {
		return TriFalse
	}
	return TriUnknown
}

// Not 按三值安全逻辑取反：Unknown 取反仍为 Unknown，绝不翻转为 True。
func (t TriState) Not() TriState {
	switch t {
	case TriTrue:
		return TriFalse
	case TriFalse:
		return TriTrue
	default:
		return TriUnknown
	}
}

// CompiledAlertExpr 是预编译后的告警字段条件逻辑树（含 RE2 正则与纯大括号模板缓存）。
type CompiledAlertExpr struct {
	all []*CompiledAlertExpr
	any []*CompiledAlertExpr
	not *CompiledAlertExpr

	field         string
	op            AlertOp
	value         any
	hasValue      bool
	values        []any
	regex         *regexp.Regexp
	primaryRef    string
	valueTemplate *CompiledTemplate
}

// EvaluateContext 携带单告警或双告警（主/子收敛）求值所需的字段视图。
type EvaluateContext struct {
	View    *FieldView
	Primary *FieldView
}

// Evaluate 在给定上下文中执行三值安全逻辑求值。
// 任意叶子出现字段缺失、类型不匹配、主告警引用缺失或 context 取消时返回 TriUnknown。
func (e *CompiledAlertExpr) Evaluate(ctx context.Context, evalCtx EvaluateContext) (TriState, string) {
	if e == nil {
		return TriTrue, ""
	}
	if err := ctx.Err(); err != nil {
		return TriUnknown, "context canceled"
	}
	if len(e.all) > 0 {
		res := TriTrue
		var unknownReason string
		for _, child := range e.all {
			s, reason := child.Evaluate(ctx, evalCtx)
			res = res.And(s)
			if s == TriUnknown && unknownReason == "" {
				unknownReason = reason
			}
			if res == TriFalse {
				return TriFalse, ""
			}
		}
		if res == TriUnknown {
			return TriUnknown, unknownReason
		}
		return res, ""
	}
	if len(e.any) > 0 {
		res := TriFalse
		var unknownReason string
		for _, child := range e.any {
			s, reason := child.Evaluate(ctx, evalCtx)
			res = res.Or(s)
			if s == TriUnknown && unknownReason == "" {
				unknownReason = reason
			}
			if res == TriTrue {
				return TriTrue, ""
			}
		}
		if res == TriUnknown {
			return TriUnknown, unknownReason
		}
		return res, ""
	}
	if e.not != nil {
		s, reason := e.not.Evaluate(ctx, evalCtx)
		if s == TriUnknown {
			return TriUnknown, reason
		}
		return s.Not(), ""
	}
	return e.evaluateLeaf(ctx, evalCtx)
}

func (e *CompiledAlertExpr) evaluateLeaf(ctx context.Context, evalCtx EvaluateContext) (TriState, string) {
	if evalCtx.View == nil {
		return TriUnknown, fmt.Sprintf("field %q unavailable: nil view", e.field)
	}
	actual, exists, err := evalCtx.View.Get(e.field)
	if err != nil {
		return TriUnknown, fmt.Sprintf("field %q read error", e.field)
	}
	if !exists {
		return TriUnknown, fmt.Sprintf("field %q is missing", e.field)
	}

	// 解析右值：固定值 / 主告警原类型引用 / 主告警模板渲染。
	var expected any
	var expectedList []any
	isList := false

	switch {
	case e.primaryRef != "":
		if evalCtx.Primary == nil {
			return TriUnknown, fmt.Sprintf("primary context missing for $primary.%s", e.primaryRef)
		}
		pv, pok, perr := evalCtx.Primary.Get(e.primaryRef)
		if perr != nil || !pok {
			return TriUnknown, fmt.Sprintf("primary field %q is missing", e.primaryRef)
		}
		if e.op == OpIn || e.op == OpNotIn {
			isList = true
			expectedList = toSliceForIn(pv)
		} else {
			expected = pv
		}
	case e.valueTemplate != nil:
		if evalCtx.Primary == nil {
			return TriUnknown, "primary context missing for valueTemplate"
		}
		rendered, rerr := e.valueTemplate.Render(func(name string) (any, bool) {
			key := strings.TrimPrefix(name, "primary.")
			return evalCtx.Primary.Lookup(key)
		})
		if rerr != nil {
			return TriUnknown, fmt.Sprintf("valueTemplate render failed: %v", rerr)
		}
		expected = rendered
	case e.op == OpIn || e.op == OpNotIn:
		isList = true
		expectedList = e.values
	default:
		expected = e.value
	}

	switch e.op {
	case OpEq:
		if strictValuesEqual(actual, expected) {
			return TriTrue, ""
		}
		return TriFalse, ""
	case OpNeq:
		if strictValuesEqual(actual, expected) {
			return TriFalse, ""
		}
		return TriTrue, ""
	case OpIn:
		if !isList {
			return TriUnknown, "in operator requires list values"
		}
		for _, item := range expectedList {
			if strictValuesEqual(actual, item) {
				return TriTrue, ""
			}
		}
		return TriFalse, ""
	case OpNotIn:
		if !isList {
			return TriUnknown, "not_in operator requires list values"
		}
		for _, item := range expectedList {
			if strictValuesEqual(actual, item) {
				return TriFalse, ""
			}
		}
		return TriTrue, ""
	case OpContains:
		as, okA := actual.(string)
		es, okE := expected.(string)
		if !okA || !okE {
			return TriUnknown, fmt.Sprintf("contains on field %q requires string values", e.field)
		}
		if strings.Contains(as, es) {
			return TriTrue, ""
		}
		return TriFalse, ""
	case OpNotContains:
		as, okA := actual.(string)
		es, okE := expected.(string)
		if !okA || !okE {
			return TriUnknown, fmt.Sprintf("not_contains on field %q requires string values", e.field)
		}
		if strings.Contains(as, es) {
			return TriFalse, ""
		}
		return TriTrue, ""
	case OpRegex:
		if err := ctx.Err(); err != nil {
			return TriUnknown, "context canceled"
		}
		as, ok := actual.(string)
		if !ok {
			return TriUnknown, fmt.Sprintf("regex on field %q requires string value", e.field)
		}
		if e.regex == nil {
			return TriUnknown, fmt.Sprintf("regex on field %q is not compiled", e.field)
		}
		if e.regex.MatchString(as) {
			return TriTrue, ""
		}
		return TriFalse, ""
	default:
		return TriUnknown, fmt.Sprintf("unsupported operator %q", e.op)
	}
}

func toSliceForIn(v any) []any {
	switch s := v.(type) {
	case []any:
		return s
	case []string:
		out := make([]any, len(s))
		for i, item := range s {
			out[i] = item
		}
		return out
	default:
		return []any{v}
	}
}

// strictValuesEqual 严格区分 null、""、0、false 与字符串数字，同时兼容 Go 不同数值表示。
func strictValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if ba, okA := a.(bool); okA {
		bb, okB := b.(bool)
		return okB && ba == bb
	}
	if _, okB := b.(bool); okB {
		return false
	}
	if sa, okA := a.(string); okA {
		sb, okB := b.(string)
		return okB && sa == sb
	}
	if _, okB := b.(string); okB {
		return false
	}
	if fa, okA := asStrictNumber(a); okA {
		fb, okB := asStrictNumber(b)
		return okB && fa == fb
	}
	return false
}

func asStrictNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float32:
		f := float64(n)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case json.Number:
		f, err := strconv.ParseFloat(n.String(), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// TargetMatchInput 携带目标匹配所需的租户、空间与对象实例身份。
type TargetMatchInput struct {
	TenantID   string
	Space      string
	ModelID    string
	InstanceID string
	EntityUID  string
}

// TargetResolver 抽象 OneModel 拓扑节点与动态分组的运行时成员判定端口。
type TargetResolver interface {
	MatchTarget(ctx context.Context, input TargetMatchInput, target *TargetSpec) (TriState, error)
}

// EvaluateTarget 执行 when.target 判定：model-only 与静态 instances 本地直接求值，
// topo_node / dynamic_group 委派给 TargetResolver；选择器取并集，依赖不可达返回 TriUnknown。
func EvaluateTarget(ctx context.Context, input TargetMatchInput, target *TargetSpec, resolver TargetResolver) (TriState, string) {
	if target == nil {
		return TriTrue, ""
	}
	if err := ctx.Err(); err != nil {
		return TriUnknown, "context canceled"
	}
	if input.ModelID == "" || input.ModelID != target.Model {
		return TriFalse, fmt.Sprintf("model %q does not match target model %q", input.ModelID, target.Model)
	}
	if len(target.Selectors) == 0 {
		return TriTrue, ""
	}

	entityUID := input.EntityUID
	if entityUID == "" && input.ModelID != "" && input.InstanceID != "" {
		entityUID = input.ModelID + "|" + input.InstanceID
	}

	hasDynamic := false
	for _, sel := range target.Selectors {
		if sel.Type == "instances" {
			for _, inst := range sel.Instances {
				if inst.ModelID == input.ModelID && (inst.InstanceID == input.InstanceID || (entityUID != "" && inst.EntityUID == entityUID)) {
					return TriTrue, ""
				}
			}
		} else {
			hasDynamic = true
		}
	}
	if !hasDynamic {
		return TriFalse, "instance not in target instances selectors"
	}
	if resolver == nil {
		return TriUnknown, "target resolver unavailable for topo_node/dynamic_group"
	}
	state, err := resolver.MatchTarget(ctx, input, target)
	if err != nil {
		return TriUnknown, fmt.Sprintf("target resolver error: %v", err)
	}
	if state == TriFalse {
		return TriFalse, "instance not matched by dynamic target selector"
	}
	return state, ""
}
