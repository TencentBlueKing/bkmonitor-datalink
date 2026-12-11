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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"linkd/internal/domain"
	"linkd/internal/onemodel"
)

const (
	maxAlertExprDepth   = 32
	maxAlertExprNodes   = 512
	maxSuppressionDur   = 30 * 24 * time.Hour
	minConvergenceDur   = 1 * time.Minute
	maxConvergenceDur   = 1440 * time.Minute
	maxHandlePriority   = 999
	maxDebounceThresh   = 10000
	maxPolicyRulesCount = 256
)

var validBindingTypes = map[string]struct{}{
	"text":    {},
	"number":  {},
	"date":    {},
	"boolean": {},
	"list":    {},
	"object":  {},
}

// CompileOptions 控制静态校验与编译时的字段绑定检查严格度。
type CompileOptions struct {
	FieldBindings         []FieldBinding
	BindingsDigest        string
	RequireFieldBindings  bool
	RequireBindingsDigest bool
}

// CompiledSummary 是随 Release 冻结的策略静态编译摘要。
type CompiledSummary struct {
	Kind             Kind     `json:"kind"`
	Space            string   `json:"space,omitempty"`
	Source           string   `json:"source,omitempty"`
	Enabled          bool     `json:"enabled"`
	Priority         int      `json:"priority,omitempty"`
	SchemeType       string   `json:"scheme_type,omitempty"`
	Action           string   `json:"action,omitempty"`
	RuleCount        int      `json:"rule_count"`
	ReferencedFields []string `json:"referenced_fields"`
	BindingsDigest   string   `json:"bindings_digest"`
	Digest           string   `json:"digest"`
}

// CompiledPolicy 是通过全部静态校验后的可执行不可变策略对象。
type CompiledPolicy struct {
	Policy           Policy
	Timezone         string
	Location         *time.Location
	TimeBasis        string
	FieldBindings    []FieldBinding
	BindingsMap      map[string]FieldBinding
	BindingsDigest   string
	ReferencedFields []string
	Summary          CompiledSummary
	Rules            []CompiledRule
}

// CompiledRule 保存单条规则的预编译谓词、正则、模板与强分型动作元数据。
type CompiledRule struct {
	Raw         Rule
	Target      *TargetSpec
	Alert       *CompiledAlertExpr
	Schedule    *CompiledSchedule
	Enrich      *CompiledEnrichThen
	Suppression *CompiledSuppressionThen
	Shield      *CompiledShieldThen
	Convergence *CompiledConvergenceThen
	Handle      *CompiledHandleThen
	OriginalIdx int
}

// CompiledEnrichThen 保存预编译后的 Enrich 执行计划。
type CompiledEnrichThen struct {
	Mode          EnrichMode
	Model         string
	InstanceMatch *InstanceMatchSpec
	Mappings      []CMDBMapping
	Steps         []CompiledTransformStep
}

// CompiledTransformStep 保存常规丰富步骤的预编译正则与纯大括号模板。
type CompiledTransformStep struct {
	Raw         TransformStep
	ValueTmpl   *CompiledTemplate
	Pattern     *regexp.Regexp
	ReplaceTmpl *CompiledTemplate
}

// CompiledSuppressionThen 保存预编译后的防抖窗口时长与阈值。
type CompiledSuppressionThen struct {
	Window    time.Duration
	Threshold int
}

// CompiledShieldThen 保存规范化后的屏蔽原因与去重标签。
type CompiledShieldThen struct {
	Reason  string
	AddTags []string
}

// CompiledConvergenceThen 保存预编译后的收敛方案及主/子条件树。
type CompiledConvergenceThen struct {
	Type         ConvergenceSchemeType
	Window       time.Duration
	PrimaryModel string
	PrimaryAlert *CompiledAlertExpr
	ChildAlert   *CompiledAlertExpr
	Targets      []CompiledCMDBTarget
	GroupBy      []string
}

// CompiledCMDBTarget 保存 CMDB 依赖收敛单条下游分支的预编译条件。
type CompiledCMDBTarget struct {
	Model  string
	AsstID string
	Alert  *CompiledAlertExpr
}

// CompiledHandleThen 保存告警处理动作及预编译模板。
type CompiledHandleThen struct {
	Raw        HandleThen
	RemarkTmpl *CompiledTemplate
	ParamTmpls map[string]*CompiledTemplate
}

// Compile 对 Policy 与可选的 field_bindings 执行完整静态校验与预编译。
func Compile(policy Policy, opts CompileOptions) (*CompiledPolicy, error) {
	var ic issueCollector

	if policy.APIVersion != APIVersion {
		ic.addf("/apiVersion", "invalid_api_version", "apiVersion must be %q, got %q", APIVersion, policy.APIVersion)
	}
	if !policy.Kind.Valid() {
		ic.addf("/kind", "invalid_kind", "unsupported policy kind %q", policy.Kind)
		return nil, ic.err()
	}

	validateMetadata(policy.Metadata, &ic)
	validateScope(policy.Kind, policy.Scope, &ic)
	tz, loc := validateTimezone(policy.Spec.Timezone, &ic)
	timeBasis := validateTimeBasis(policy.Kind, policy.Spec.TimeBasis, &ic)
	priority := validatePriority(policy.Kind, policy.Spec.Priority, &ic)

	bindingsMap, computedDigest := validateFieldBindings(opts, &ic)

	if len(policy.Spec.Rules) == 0 {
		ic.add("/spec/rules", "required", "spec.rules must contain at least one rule")
	} else if len(policy.Spec.Rules) > maxPolicyRulesCount {
		ic.addf("/spec/rules", "limit_exceeded", "spec.rules exceeds %d rules", maxPolicyRulesCount)
	}

	refFields := make(map[string]struct{})
	writeFields := make(map[string]string) // fieldKey -> json pointer path
	seenRuleIDs := make(map[string]struct{}, len(policy.Spec.Rules))
	seenEnrichRuleNames := make(map[string]struct{})

	compiledRules := make([]CompiledRule, 0, len(policy.Spec.Rules))
	var policySchemeType ConvergenceSchemeType
	var firstAction HandleAction

	for i, rule := range policy.Spec.Rules {
		rPath := fmt.Sprintf("/spec/rules/%d", i)
		if err := domain.ValidateIdentityPart("rule id", rule.ID, 80); err != nil {
			ic.add(rPath+"/id", "invalid_rule_id", err.Error())
		} else if _, dup := seenRuleIDs[rule.ID]; dup {
			ic.addf(rPath+"/id", "duplicate_rule_id", "duplicate rule id %q", rule.ID)
		} else {
			seenRuleIDs[rule.ID] = struct{}{}
		}

		cr := CompiledRule{
			Raw:         rule,
			OriginalIdx: i,
		}

		switch policy.Kind {
		case KindEnrich:
			compileEnrichRule(rule, rPath, bindingsMap, &cr, seenEnrichRuleNames, refFields, writeFields, &ic)
		case KindSuppression:
			compileSuppressionRule(rule, rPath, tz, &cr, refFields, &ic)
		case KindShield:
			compileShieldRule(rule, rPath, tz, &cr, refFields, &ic)
		case KindConvergence:
			compileConvergenceRule(rule, rPath, tz, &cr, &policySchemeType, refFields, &ic)
		case KindHandle:
			compileHandleRule(rule, rPath, tz, &cr, &firstAction, refFields, &ic)
		}
		compiledRules = append(compiledRules, cr)
	}

	// 校验所有引用的字段在 field_bindings 中均已声明，且写入目标合法可写。
	if len(bindingsMap) > 0 || opts.RequireFieldBindings {
		for field := range refFields {
			if _, ok := bindingsMap[field]; !ok {
				ic.addf("/field_bindings", "missing_field_binding", "referenced field %q is missing in field_bindings", field)
			}
		}
		for field, wPath := range writeFields {
			b, ok := bindingsMap[field]
			if !ok {
				ic.addf(wPath, "missing_field_binding", "target field %q is missing in field_bindings", field)
				continue
			}
			if b.Method == "builtin" {
				ic.addf(wPath, "readonly_field", "builtin field %q cannot be written", field)
			}
			if b.Writable != nil && !*b.Writable {
				ic.addf(wPath, "readonly_field", "field %q is marked non-writable in field_bindings", field)
			}
			if isForbiddenWriteTarget(field, normalizeFieldPath(b.Path)) {
				ic.addf(wPath, "readonly_system_field", "system field %q (%s) cannot be written", field, b.Path)
			}
		}
	}

	if err := ic.err(); err != nil {
		return nil, err
	}

	// AlertEnrichPolicy 固定按 cmdb 阶段优先、normal 阶段在后排序，组内保留配置原序。
	if policy.Kind == KindEnrich {
		slices.SortStableFunc(compiledRules, func(a, b CompiledRule) int {
			return enrichStageOrder(a.Raw.Stage) - enrichStageOrder(b.Raw.Stage)
		})
	}

	sortedRefs := make([]string, 0, len(refFields))
	for f := range refFields {
		sortedRefs = append(sortedRefs, f)
	}
	sort.Strings(sortedRefs)

	normalizedPolicy := policy
	normalizedPolicy.Spec.Timezone = tz
	normalizedPolicy.Spec.TimeBasis = timeBasis

	digest := computeCompiledDigest(normalizedPolicy, opts.FieldBindings, computedDigest)
	summary := CompiledSummary{
		Kind:             policy.Kind,
		Space:            policy.Scope.Space,
		Source:           policy.Scope.Source,
		Enabled:          policy.Metadata.IsEnabled(),
		Priority:         priority,
		SchemeType:       string(policySchemeType),
		Action:           string(firstAction),
		RuleCount:        len(compiledRules),
		ReferencedFields: sortedRefs,
		BindingsDigest:   computedDigest,
		Digest:           digest,
	}

	return &CompiledPolicy{
		Policy:           normalizedPolicy,
		Timezone:         tz,
		Location:         loc,
		TimeBasis:        timeBasis,
		FieldBindings:    slices.Clone(opts.FieldBindings),
		BindingsMap:      bindingsMap,
		BindingsDigest:   computedDigest,
		ReferencedFields: sortedRefs,
		Summary:          summary,
		Rules:            compiledRules,
	}, nil
}

// Validate 对策略执行只读静态校验并返回编译摘要。
func Validate(policy Policy, opts CompileOptions) (CompiledSummary, error) {
	compiled, err := Compile(policy, opts)
	if err != nil {
		return CompiledSummary{}, err
	}
	return compiled.Summary, nil
}

func enrichStageOrder(stage EnrichStage) int {
	if stage == EnrichStageCMDB {
		return 0
	}
	return 1
}

func validateMetadata(meta Metadata, ic *issueCollector) {
	if err := domain.ValidateIdentityPart("metadata.id", meta.ID, 80); err != nil {
		ic.add("/metadata/id", "invalid_id", err.Error())
	}
	name := strings.TrimSpace(meta.Name)
	nameLen := utf8.RuneCountInString(name)
	if nameLen < 1 || nameLen > 50 {
		ic.addf("/metadata/name", "invalid_name", "metadata.name must be 1..50 characters after trimming, got %d", nameLen)
	}
	if meta.Enabled == nil {
		ic.add("/metadata/enabled", "required", "metadata.enabled is required")
	}
	if utf8.RuneCountInString(meta.Description) > 1000 {
		ic.add("/metadata/description", "invalid_description", "metadata.description exceeds 1000 characters")
	}
	for k, v := range meta.Labels {
		if strings.TrimSpace(k) == "" || len(k) > 64 || len(v) > 256 {
			ic.addf("/metadata/labels/%s", "invalid_label", "invalid governance label key or value")
		}
	}
}

func validateScope(kind Kind, scope ScopeSpec, ic *issueCollector) {
	if kind == KindEnrich {
		if scope.Space != "" {
			ic.add("/scope/space", "forbidden_field", "AlertEnrichPolicy must use scope.source, not scope.space")
		}
		if err := domain.ValidateIdentityPart("scope.source", scope.Source, 32); err != nil {
			ic.add("/scope/source", "invalid_source", err.Error())
		}
		return
	}
	if scope.Source != "" {
		ic.add("/scope/source", "forbidden_field", fmt.Sprintf("%s must use scope.space, not scope.source", kind))
	}
	if err := validateSpaceCode(scope.Space); err != nil {
		ic.add("/scope/space", "invalid_space", err.Error())
	}
}

func validateSpaceCode(space string) error {
	if space == "" || len(space) > 64 {
		return fmt.Errorf("scope.space length must be 1..64 bytes")
	}
	if space == GlobalSpace {
		return nil
	}
	for i := 0; i < len(space); i++ {
		c := space[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == ':'
		if !ok {
			return fmt.Errorf("scope.space has invalid character in %q", space)
		}
	}
	return nil
}

func validateTimezone(raw string, ic *issueCollector) (string, *time.Location) {
	tz := strings.TrimSpace(raw)
	if tz == "" {
		tz = DefaultTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		ic.addf("/spec/timezone", "invalid_timezone", "invalid IANA timezone %q: %v", tz, err)
		return tz, nil
	}
	return tz, loc
}

func validateTimeBasis(kind Kind, raw string, ic *issueCollector) string {
	switch kind {
	case KindSuppression:
		if raw == "" {
			return "processed_at"
		}
		if raw != "processed_at" {
			ic.addf("/spec/timeBasis", "invalid_time_basis", "AlertSuppressionPolicy requires timeBasis 'processed_at', got %q", raw)
		}
		return raw
	case KindShield:
		if raw == "" {
			return "ingested_at"
		}
		if raw != "ingested_at" {
			ic.addf("/spec/timeBasis", "invalid_time_basis", "AlertShieldPolicy requires timeBasis 'ingested_at', got %q", raw)
		}
		return raw
	default:
		if raw != "" {
			ic.addf("/spec/timeBasis", "forbidden_field", "%s does not allow spec.timeBasis", kind)
		}
		return ""
	}
}

func validatePriority(kind Kind, p *int, ic *issueCollector) int {
	if kind == KindHandle {
		if p == nil {
			ic.add("/spec/priority", "required", "AlertHandlePolicy requires spec.priority (1..999)")
			return 0
		}
		if *p < 1 || *p > maxHandlePriority {
			ic.addf("/spec/priority", "out_of_range", "spec.priority must be between 1 and %d, got %d", maxHandlePriority, *p)
			return 0
		}
		return *p
	}
	if p != nil {
		ic.addf("/spec/priority", "forbidden_field", "%s does not allow spec.priority", kind)
	}
	return 0
}

func validateFieldBindings(opts CompileOptions, ic *issueCollector) (map[string]FieldBinding, string) {
	bindingsMap := make(map[string]FieldBinding, len(opts.FieldBindings))
	for i, b := range opts.FieldBindings {
		bPath := fmt.Sprintf("/field_bindings/%d", i)
		if !isValidFieldIdentifier(b.Key) {
			ic.addf(bPath+"/key", "invalid_binding_key", "invalid field binding key %q", b.Key)
			continue
		}
		if _, dup := bindingsMap[b.Key]; dup {
			ic.addf(bPath+"/key", "duplicate_binding_key", "duplicate field binding key %q", b.Key)
			continue
		}
		if _, ok := validBindingTypes[b.Type]; !ok {
			ic.addf(bPath+"/type", "invalid_binding_type", "unsupported binding type %q", b.Type)
		}
		switch b.Method {
		case "path":
			np := normalizeFieldPath(b.Path)
			if np == "" || len(np) > 256 || strings.HasPrefix(np, ".") || strings.HasSuffix(np, ".") || strings.Contains(np, "..") {
				ic.addf(bPath+"/path", "invalid_binding_path", "invalid binding path %q for method=path", b.Path)
			}
		case "builtin":
			if len(b.Path) > 256 {
				ic.add(bPath+"/path", "invalid_binding_path", "binding path exceeds 256 bytes")
			}
		default:
			ic.addf(bPath+"/method", "invalid_binding_method", "binding method must be 'path' or 'builtin', got %q", b.Method)
		}
		bindingsMap[b.Key] = b
	}

	computed := ComputeBindingsDigest(opts.FieldBindings)
	if opts.BindingsDigest != "" {
		if opts.BindingsDigest != computed {
			ic.addf("/bindings_digest", "bindings_digest_mismatch", "bindings_digest mismatch: expected %s", computed)
		}
	} else if opts.RequireBindingsDigest {
		ic.add("/bindings_digest", "required", "bindings_digest is required")
	}
	return bindingsMap, computed
}

func validateTargetSpec(target *TargetSpec, path string, ic *issueCollector) {
	if target == nil {
		return
	}
	if !validModelText(target.Model, 128) || strings.Contains(target.Model, "|") {
		ic.addf(path+"/model", "invalid_target_model", "target.model must be a valid non-empty model ID without '|'")
		return
	}
	if len(target.Selectors) == 0 {
		return
	}
	desc := onemodel.TargetDescriptor{
		SchemaVersion: 1,
		ModelID:       target.Model,
		Selectors:     target.Selectors,
	}
	if err := desc.Validate(); err != nil {
		ic.add(path+"/selectors", "invalid_target_selectors", err.Error())
	}
}

func validModelText(value string, limit int) bool {
	if value == "" || len(value) > limit {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return false
		}
	}
	return true
}

func compileAlertExpr(expr *AlertExpr, path string, allowPrimaryRef bool, refFields map[string]struct{}, ic *issueCollector) *CompiledAlertExpr {
	if expr == nil {
		return nil
	}
	nodeCount := 0
	return compileAlertExprRec(expr, path, allowPrimaryRef, 1, &nodeCount, refFields, ic)
}

func compileAlertExprRec(expr *AlertExpr, path string, allowPrimaryRef bool, depth int, nodeCount *int, refFields map[string]struct{}, ic *issueCollector) *CompiledAlertExpr {
	if expr == nil {
		ic.add(path, "invalid_expr", "alert expression node must not be nil")
		return nil
	}
	if depth > maxAlertExprDepth {
		ic.addf(path, "expr_too_deep", "alert expression nesting exceeds %d", maxAlertExprDepth)
		return nil
	}
	*nodeCount++
	if *nodeCount > maxAlertExprNodes {
		ic.addf(path, "expr_too_large", "alert expression exceeds %d nodes", maxAlertExprNodes)
		return nil
	}

	hasAll := expr.All != nil
	hasAny := expr.Any != nil
	hasNot := expr.Not != nil
	hasLeaf := expr.Field != "" || expr.Op != "" || expr.HasValue || expr.Value != nil || expr.HasValues || expr.Values != nil || expr.ValueRef != "" || expr.ValueTemplate != ""

	forms := 0
	if hasAll {
		forms++
	}
	if hasAny {
		forms++
	}
	if hasNot {
		forms++
	}
	if hasLeaf {
		forms++
	}
	if forms != 1 {
		ic.add(path, "invalid_expr_node", "alert expression node must be exactly one of all, any, not, or leaf predicate")
		return nil
	}

	if hasAll {
		if len(expr.All) == 0 {
			ic.add(path+"/all", "empty_combinator", "all must contain at least one child expression")
			return nil
		}
		children := make([]*CompiledAlertExpr, 0, len(expr.All))
		for i, c := range expr.All {
			children = append(children, compileAlertExprRec(c, fmt.Sprintf("%s/all/%d", path, i), allowPrimaryRef, depth+1, nodeCount, refFields, ic))
		}
		return &CompiledAlertExpr{all: children}
	}
	if hasAny {
		if len(expr.Any) == 0 {
			ic.add(path+"/any", "empty_combinator", "any must contain at least one child expression")
			return nil
		}
		children := make([]*CompiledAlertExpr, 0, len(expr.Any))
		for i, c := range expr.Any {
			children = append(children, compileAlertExprRec(c, fmt.Sprintf("%s/any/%d", path, i), allowPrimaryRef, depth+1, nodeCount, refFields, ic))
		}
		return &CompiledAlertExpr{any: children}
	}
	if hasNot {
		return &CompiledAlertExpr{
			not: compileAlertExprRec(expr.Not, path+"/not", allowPrimaryRef, depth+1, nodeCount, refFields, ic),
		}
	}

	// 叶子节点校验。
	if !isValidFieldIdentifier(expr.Field) {
		ic.addf(path+"/field", "invalid_field", "invalid field name %q", expr.Field)
	} else {
		refFields[expr.Field] = struct{}{}
	}
	if !expr.Op.Valid() {
		ic.addf(path+"/op", "invalid_operator", "unsupported operator %q", expr.Op)
		return nil
	}

	hasVal := expr.HasValue || expr.Value != nil
	hasVals := expr.HasValues || expr.Values != nil
	hasRef := expr.ValueRef != ""
	hasTmpl := expr.ValueTemplate != ""

	carriers := 0
	if hasVal {
		carriers++
	}
	if hasVals {
		carriers++
	}
	if hasRef {
		carriers++
	}
	if hasTmpl {
		carriers++
	}
	if carriers != 1 {
		ic.add(path, "invalid_value_carrier", "leaf predicate must set exactly one of value, values, valueRef, or valueTemplate")
		return nil
	}

	compiled := &CompiledAlertExpr{
		field:    expr.Field,
		op:       expr.Op,
		value:    expr.Value,
		hasValue: hasVal,
		values:   expr.Values,
	}

	if hasRef {
		if !allowPrimaryRef {
			ic.add(path+"/valueRef", "forbidden_primary_ref", "valueRef is only allowed in custom_dependency child.alert")
			return nil
		}
		if expr.Op == OpRegex {
			ic.add(path+"/valueRef", "incompatible_carrier", "regex operator does not support valueRef")
			return nil
		}
		if !strings.HasPrefix(expr.ValueRef, "$primary.") {
			ic.addf(path+"/valueRef", "invalid_primary_ref", "valueRef must start with '$primary.', got %q", expr.ValueRef)
			return nil
		}
		pField := strings.TrimPrefix(expr.ValueRef, "$primary.")
		if !isValidFieldIdentifier(pField) || pField == "primary" {
			ic.addf(path+"/valueRef", "invalid_primary_ref", "invalid primary field reference %q", expr.ValueRef)
			return nil
		}
		refFields[pField] = struct{}{}
		compiled.primaryRef = pField
		return compiled
	}

	if hasTmpl {
		if !allowPrimaryRef {
			ic.add(path+"/valueTemplate", "forbidden_value_template", "valueTemplate is only allowed in custom_dependency child.alert")
			return nil
		}
		if expr.Op == OpIn || expr.Op == OpNotIn || expr.Op == OpRegex {
			ic.addf(path+"/valueTemplate", "incompatible_carrier", "operator %q does not support valueTemplate", expr.Op)
			return nil
		}
		ct, err := ParseTemplate(expr.ValueTemplate)
		if err != nil {
			ic.add(path+"/valueTemplate", "invalid_template", err.Error())
			return nil
		}
		for _, ref := range ct.Refs() {
			if !strings.HasPrefix(ref, "primary.") {
				ic.addf(path+"/valueTemplate", "invalid_template_var", "valueTemplate variable %q must reference 'primary.<field>'", ref)
				continue
			}
			pField := strings.TrimPrefix(ref, "primary.")
			refFields[pField] = struct{}{}
		}
		compiled.valueTemplate = ct
		return compiled
	}

	switch expr.Op {
	case OpEq, OpNeq:
		if !hasVal {
			ic.addf(path, "incompatible_carrier", "operator %q requires scalar 'value'", expr.Op)
			return nil
		}
		if !isScalarValue(expr.Value) {
			ic.add(path+"/value", "invalid_value_type", "eq/neq value must be a scalar (string, number, boolean, or null)")
			return nil
		}
	case OpIn, OpNotIn:
		if !hasVals || len(expr.Values) == 0 {
			ic.addf(path+"/values", "invalid_values", "operator %q requires non-empty 'values' array", expr.Op)
			return nil
		}
		for idx, item := range expr.Values {
			if !isScalarValue(item) {
				ic.addf(fmt.Sprintf("%s/values/%d", path, idx), "invalid_value_type", "in/not_in element must be a scalar")
			}
		}
	case OpContains, OpNotContains:
		if !hasVal {
			ic.addf(path, "incompatible_carrier", "operator %q requires string 'value'", expr.Op)
			return nil
		}
		if _, ok := expr.Value.(string); !ok {
			ic.add(path+"/value", "invalid_value_type", "contains/not_contains value must be a string")
			return nil
		}
	case OpRegex:
		if !hasVal {
			ic.add(path, "incompatible_carrier", "regex operator requires string 'value'")
			return nil
		}
		pattern, ok := expr.Value.(string)
		if !ok || pattern == "" {
			ic.add(path+"/value", "invalid_regex", "regex value must be a non-empty string")
			return nil
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			ic.addf(path+"/value", "invalid_regex", "invalid Go RE2 regex %q: %v", pattern, err)
			return nil
		}
		compiled.regex = re
	}
	return compiled
}

func isScalarValue(v any) bool {
	if v == nil {
		return true
	}
	switch v.(type) {
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	default:
		return false
	}
}

func compileEnrichRule(
	rule Rule,
	rPath string,
	bindingsMap map[string]FieldBinding,
	cr *CompiledRule,
	seenNames map[string]struct{},
	refFields map[string]struct{},
	writeFields map[string]string,
	ic *issueCollector,
) {
	name := strings.TrimSpace(rule.Name)
	nameLen := utf8.RuneCountInString(name)
	if nameLen < 1 || nameLen > 30 {
		ic.addf(rPath+"/name", "invalid_enrich_rule_name", "AlertEnrichPolicy rule name must be 1..30 characters, got %d", nameLen)
	} else if _, dup := seenNames[name]; dup {
		ic.addf(rPath+"/name", "duplicate_enrich_rule_name", "duplicate enrich rule name %q", name)
	} else {
		seenNames[name] = struct{}{}
	}

	if rule.When.Target != nil {
		ic.add(rPath+"/when/target", "forbidden_predicate", "AlertEnrichPolicy forbids when.target")
	}
	if rule.When.Schedule != nil {
		ic.add(rPath+"/when/schedule", "forbidden_predicate", "AlertEnrichPolicy forbids when.schedule")
	}
	if rule.When.Alert != nil {
		cr.Alert = compileAlertExpr(rule.When.Alert, rPath+"/when/alert", false, refFields, ic)
	}

	if rule.Then.Enrich == nil {
		ic.add(rPath+"/then", "required", "AlertEnrichPolicy rule requires enrich then")
		return
	}
	et := rule.Then.Enrich
	cet := &CompiledEnrichThen{
		Mode:          et.Mode,
		Model:         et.Model,
		InstanceMatch: et.InstanceMatch,
		Mappings:      slices.Clone(et.Mappings),
	}

	switch rule.Stage {
	case EnrichStageCMDB:
		if et.Mode != EnrichModeLookupCMDB {
			ic.addf(rPath+"/then/mode", "invalid_enrich_mode", "stage 'cmdb' requires mode 'lookup_cmdb', got %q", et.Mode)
		}
		if !validModelText(et.Model, 128) || strings.Contains(et.Model, "|") {
			ic.add(rPath+"/then/model", "invalid_model", "lookup_cmdb requires a valid model")
		}
		if len(et.Steps) > 0 {
			ic.add(rPath+"/then/steps", "forbidden_field", "lookup_cmdb does not allow steps")
		}
		if et.InstanceMatch != nil {
			validateInstanceMatch(et.InstanceMatch, rPath+"/then/instanceMatch", refFields, ic)
		}
		if len(et.Mappings) == 0 {
			ic.add(rPath+"/then/mappings", "required", "lookup_cmdb requires at least one mapping")
		}
		// 单个 lookup_cmdb 规则原子提交所有 mappings，禁止同步重复或父子路径重叠写。
		writtenPaths := make([]struct {
			field string
			path  string
		}, 0, len(et.Mappings))
		for j, m := range et.Mappings {
			mPath := fmt.Sprintf("%s/then/mappings/%d", rPath, j)
			if !isValidFieldIdentifier(m.TargetField) {
				ic.addf(mPath+"/targetField", "invalid_target_field", "invalid targetField %q", m.TargetField)
				continue
			}
			if strings.TrimSpace(m.ModelAttr) == "" {
				ic.add(mPath+"/modelAttr", "required", "modelAttr is required")
			}
			physPath := resolveTargetPath(m.TargetField, bindingsMap)
			if isForbiddenWriteTarget(m.TargetField, physPath) {
				ic.addf(mPath+"/targetField", "readonly_system_field", "system field %q cannot be written", m.TargetField)
			}
			for _, prev := range writtenPaths {
				if prev.field == m.TargetField || pathsOverlap(prev.path, physPath) {
					ic.addf(mPath+"/targetField", "write_target_conflict", "mapping target %q (%s) overlaps with %q (%s) in the same atomic step", m.TargetField, physPath, prev.field, prev.path)
					break
				}
			}
			writtenPaths = append(writtenPaths, struct {
				field string
				path  string
			}{field: m.TargetField, path: physPath})
			writeFields[m.TargetField] = mPath + "/targetField"
		}
	case EnrichStageNormal:
		if et.Mode != EnrichModeTransform {
			ic.addf(rPath+"/then/mode", "invalid_enrich_mode", "stage 'normal' requires mode 'transform', got %q", et.Mode)
		}
		if et.Model != "" || et.InstanceMatch != nil || len(et.Mappings) > 0 {
			ic.add(rPath+"/then", "forbidden_field", "transform mode does not allow model, instanceMatch, or mappings")
		}
		if len(et.Steps) == 0 {
			ic.add(rPath+"/then/steps", "required", "transform mode requires at least one step")
		}
		seenStepIDs := make(map[string]struct{}, len(et.Steps))
		cet.Steps = make([]CompiledTransformStep, 0, len(et.Steps))
		for j, step := range et.Steps {
			sPath := fmt.Sprintf("%s/then/steps/%d", rPath, j)
			if err := domain.ValidateIdentityPart("step id", step.ID, 80); err != nil {
				ic.add(sPath+"/id", "invalid_step_id", err.Error())
			} else if _, dup := seenStepIDs[step.ID]; dup {
				ic.addf(sPath+"/id", "duplicate_step_id", "duplicate step id %q", step.ID)
			} else {
				seenStepIDs[step.ID] = struct{}{}
			}
			if !isValidFieldIdentifier(step.TargetField) {
				ic.addf(sPath+"/targetField", "invalid_target_field", "invalid targetField %q", step.TargetField)
			} else {
				physPath := resolveTargetPath(step.TargetField, bindingsMap)
				if isForbiddenWriteTarget(step.TargetField, physPath) {
					ic.addf(sPath+"/targetField", "readonly_system_field", "system field %q cannot be written", step.TargetField)
				}
				writeFields[step.TargetField] = sPath + "/targetField"
			}

			cs := CompiledTransformStep{Raw: step}
			switch step.Type {
			case StepSet:
				if !step.HasValue && step.Value == nil {
					ic.add(sPath+"/value", "required", "set step requires value")
				}
				if step.SourceField != "" || step.Pattern != "" || step.Group != nil || step.Replacement != nil {
					ic.add(sPath, "forbidden_field", "set step forbids sourceField, pattern, group, and replacement")
				}
				if strVal, ok := step.Value.(string); ok {
					ct, err := ParseTemplate(strVal)
					if err != nil {
						ic.add(sPath+"/value", "invalid_template", err.Error())
					} else {
						for _, ref := range ct.Refs() {
							if strings.HasPrefix(ref, "primary.") {
								ic.addf(sPath+"/value", "forbidden_primary_ref", "enrich set template cannot reference %q", ref)
								continue
							}
							refFields[ref] = struct{}{}
						}
						cs.ValueTmpl = ct
					}
				}
			case StepExtract:
				if !isValidFieldIdentifier(step.SourceField) {
					ic.addf(sPath+"/sourceField", "invalid_source_field", "extract step requires valid sourceField")
				} else {
					refFields[step.SourceField] = struct{}{}
				}
				if step.HasValue || step.Value != nil || step.Replacement != nil {
					ic.add(sPath, "forbidden_field", "extract step forbids value and replacement")
				}
				if step.Pattern == "" {
					ic.add(sPath+"/pattern", "required", "extract step requires non-empty RE2 pattern")
				} else {
					re, err := regexp.Compile(step.Pattern)
					if err != nil {
						ic.addf(sPath+"/pattern", "invalid_regex", "invalid Go RE2 regex %q: %v", step.Pattern, err)
					} else {
						cs.Pattern = re
						grp := 0
						if step.Group != nil {
							grp = *step.Group
						}
						if grp < 0 || grp > re.NumSubexp() {
							ic.addf(sPath+"/group", "out_of_range", "extract group %d out of range 0..%d", grp, re.NumSubexp())
						}
					}
				}
			case StepReplace:
				if !isValidFieldIdentifier(step.SourceField) {
					ic.addf(sPath+"/sourceField", "invalid_source_field", "replace step requires valid sourceField")
				} else {
					refFields[step.SourceField] = struct{}{}
				}
				if step.HasValue || step.Value != nil || step.Group != nil {
					ic.add(sPath, "forbidden_field", "replace step forbids value and group")
				}
				if step.Pattern == "" {
					ic.add(sPath+"/pattern", "required", "replace step requires non-empty RE2 pattern")
				} else {
					re, err := regexp.Compile(step.Pattern)
					if err != nil {
						ic.addf(sPath+"/pattern", "invalid_regex", "invalid Go RE2 regex %q: %v", step.Pattern, err)
					} else {
						cs.Pattern = re
					}
				}
				if step.Replacement == nil {
					ic.add(sPath+"/replacement", "required", "replace step requires replacement string")
				} else {
					ct, err := ParseTemplate(*step.Replacement)
					if err != nil {
						ic.add(sPath+"/replacement", "invalid_template", err.Error())
					} else {
						for _, ref := range ct.Refs() {
							if strings.HasPrefix(ref, "primary.") {
								ic.addf(sPath+"/replacement", "forbidden_primary_ref", "enrich replace template cannot reference %q", ref)
								continue
							}
							refFields[ref] = struct{}{}
						}
						cs.ReplaceTmpl = ct
					}
				}
			default:
				ic.addf(sPath+"/type", "invalid_step_type", "unsupported transform step type %q", step.Type)
			}
			cet.Steps = append(cet.Steps, cs)
		}
	default:
		ic.addf(rPath+"/stage", "invalid_stage", "AlertEnrichPolicy rule stage must be 'cmdb' or 'normal', got %q", rule.Stage)
	}

	cr.Enrich = cet
}

func resolveTargetPath(fieldKey string, bindingsMap map[string]FieldBinding) string {
	if b, ok := bindingsMap[fieldKey]; ok && b.Path != "" {
		return normalizeFieldPath(b.Path)
	}
	return normalizeFieldPath(fieldKey)
}

func validateInstanceMatch(spec *InstanceMatchSpec, path string, refFields map[string]struct{}, ic *issueCollector) {
	if len(spec.All) == 0 && len(spec.Any) == 0 {
		ic.add(path, "empty_instance_match", "instanceMatch must define non-empty all or any")
		return
	}
	if len(spec.All) > 0 && len(spec.Any) > 0 {
		ic.add(path, "ambiguous_instance_match", "instanceMatch cannot set both all and any")
		return
	}
	validateConds := func(conds []InstanceMatchCond, listPath string) {
		for i, c := range conds {
			cPath := fmt.Sprintf("%s/%d", listPath, i)
			if !isValidFieldIdentifier(c.AlertField) {
				ic.addf(cPath+"/alertField", "invalid_field", "invalid alertField %q", c.AlertField)
			} else {
				refFields[c.AlertField] = struct{}{}
			}
			if !c.Op.Valid() {
				ic.addf(cPath+"/op", "invalid_operator", "unsupported instanceMatch operator %q", c.Op)
			}
			if strings.TrimSpace(c.ModelAttr) == "" {
				ic.add(cPath+"/modelAttr", "required", "modelAttr is required")
			}
		}
	}
	validateConds(spec.All, path+"/all")
	validateConds(spec.Any, path+"/any")
}

func compileSuppressionRule(rule Rule, rPath, tz string, cr *CompiledRule, refFields map[string]struct{}, ic *issueCollector) {
	if rule.Stage != "" {
		ic.add(rPath+"/stage", "forbidden_field", "AlertSuppressionPolicy rule does not allow stage")
	}
	if rule.When.Target == nil && rule.When.Alert == nil {
		ic.add(rPath+"/when", "empty_scope_guard", "when.target and when.alert cannot both be empty")
	}
	validateTargetSpec(rule.When.Target, rPath+"/when/target", ic)
	cr.Target = rule.When.Target
	if rule.When.Alert != nil {
		cr.Alert = compileAlertExpr(rule.When.Alert, rPath+"/when/alert", false, refFields, ic)
	}
	cr.Schedule = compileScheduleCollect(rule.When.Schedule, tz, rPath+"/when/schedule", ic)

	if rule.Then.Suppression == nil {
		ic.add(rPath+"/then", "required", "AlertSuppressionPolicy requires suppression then")
		return
	}
	st := rule.Then.Suppression
	if st.Decision != "debounce" {
		ic.addf(rPath+"/then/decision", "invalid_decision", "AlertSuppressionPolicy decision must be 'debounce', got %q", st.Decision)
	}
	if st.Debounce == nil {
		ic.add(rPath+"/then/debounce", "required", "debounce configuration is required")
		return
	}
	dur, err := parseDurationSpec(st.Debounce.Window)
	if err != nil {
		ic.add(rPath+"/then/debounce/window", "invalid_window", err.Error())
	} else if dur > maxSuppressionDur {
		ic.addf(rPath+"/then/debounce/window", "window_exceeds_limit", "debounce window must be <= 30 days, got %s", dur)
	}
	if st.Debounce.Threshold < 1 || st.Debounce.Threshold > maxDebounceThresh {
		ic.addf(rPath+"/then/debounce/threshold", "out_of_range", "debounce threshold must be 1..%d, got %d", maxDebounceThresh, st.Debounce.Threshold)
	}
	cr.Suppression = &CompiledSuppressionThen{
		Window:    dur,
		Threshold: st.Debounce.Threshold,
	}
}

func compileShieldRule(rule Rule, rPath, tz string, cr *CompiledRule, refFields map[string]struct{}, ic *issueCollector) {
	if rule.Stage != "" {
		ic.add(rPath+"/stage", "forbidden_field", "AlertShieldPolicy rule does not allow stage")
	}
	if rule.When.Target == nil && rule.When.Alert == nil {
		ic.add(rPath+"/when", "empty_scope_guard", "when.target and when.alert cannot both be empty")
	}
	validateTargetSpec(rule.When.Target, rPath+"/when/target", ic)
	cr.Target = rule.When.Target
	if rule.When.Alert != nil {
		cr.Alert = compileAlertExpr(rule.When.Alert, rPath+"/when/alert", false, refFields, ic)
	}
	cr.Schedule = compileScheduleCollect(rule.When.Schedule, tz, rPath+"/when/schedule", ic)

	if rule.Then.Shield == nil {
		ic.add(rPath+"/then", "required", "AlertShieldPolicy requires shield then")
		return
	}
	sh := rule.Then.Shield
	if sh.Decision != "shield" {
		ic.addf(rPath+"/then/decision", "invalid_decision", "AlertShieldPolicy decision must be 'shield', got %q", sh.Decision)
	}
	reason := strings.TrimSpace(sh.Reason)
	reasonLen := utf8.RuneCountInString(reason)
	if reasonLen < 1 || reasonLen > 500 {
		ic.addf(rPath+"/then/reason", "invalid_reason", "shield reason must be 1..500 characters after trimming, got %d", reasonLen)
	}
	tags := make([]string, 0, len(sh.AddTags))
	seenTags := make(map[string]struct{}, len(sh.AddTags))
	for j, tag := range sh.AddTags {
		t := strings.TrimSpace(tag)
		if t == "" || len(t) > 128 {
			ic.addf(fmt.Sprintf("%s/then/addTags/%d", rPath, j), "invalid_tag", "addTags element must be 1..128 bytes")
			continue
		}
		if _, dup := seenTags[t]; !dup {
			seenTags[t] = struct{}{}
			tags = append(tags, t)
		}
	}
	cr.Shield = &CompiledShieldThen{
		Reason:  reason,
		AddTags: tags,
	}
}

func compileConvergenceRule(
	rule Rule,
	rPath, tz string,
	cr *CompiledRule,
	policySchemeType *ConvergenceSchemeType,
	refFields map[string]struct{},
	ic *issueCollector,
) {
	if rule.Stage != "" {
		ic.add(rPath+"/stage", "forbidden_field", "AlertConvergencePolicy rule does not allow stage")
	}
	validateTargetSpec(rule.When.Target, rPath+"/when/target", ic)
	cr.Target = rule.When.Target
	if rule.When.Alert != nil {
		cr.Alert = compileAlertExpr(rule.When.Alert, rPath+"/when/alert", false, refFields, ic)
	}
	cr.Schedule = compileScheduleCollect(rule.When.Schedule, tz, rPath+"/when/schedule", ic)

	if rule.Then.Convergence == nil {
		ic.add(rPath+"/then", "required", "AlertConvergencePolicy requires convergence then")
		return
	}
	ct := rule.Then.Convergence
	if ct.Decision != "converge" {
		ic.addf(rPath+"/then/decision", "invalid_decision", "AlertConvergencePolicy decision must be 'converge', got %q", ct.Decision)
	}
	if ct.Scheme == nil {
		ic.add(rPath+"/then/scheme", "required", "convergence scheme is required")
		return
	}
	sc := ct.Scheme
	dur, err := parseDurationSpec(sc.Window)
	if err != nil {
		ic.add(rPath+"/then/scheme/window", "invalid_window", err.Error())
	} else if dur < minConvergenceDur || dur > maxConvergenceDur {
		ic.addf(rPath+"/then/scheme/window", "window_out_of_range", "convergence window must be between 1m and 1440m, got %s", dur)
	}

	if *policySchemeType == "" {
		*policySchemeType = sc.Type
	} else if *policySchemeType != sc.Type {
		ic.addf(rPath+"/then/scheme/type", "mixed_scheme_type", "a single AlertConvergencePolicy must use only one scheme.type (expected %q, got %q)", *policySchemeType, sc.Type)
	}

	compiled := &CompiledConvergenceThen{
		Type:   sc.Type,
		Window: dur,
	}

	switch sc.Type {
	case SchemeCustomDependency:
		if len(sc.Targets) > 0 || len(sc.GroupBy) > 0 {
			ic.add(rPath+"/then/scheme", "forbidden_field", "custom_dependency forbids targets and groupBy")
		}
		if sc.Primary == nil || sc.Primary.Alert == nil {
			ic.add(rPath+"/then/scheme/primary/alert", "required", "custom_dependency requires primary.alert")
		} else {
			if sc.Primary.Model != "" {
				ic.add(rPath+"/then/scheme/primary/model", "forbidden_field", "custom_dependency does not use primary.model")
			}
			compiled.PrimaryAlert = compileAlertExpr(sc.Primary.Alert, rPath+"/then/scheme/primary/alert", false, refFields, ic)
		}
		if sc.Child == nil || sc.Child.Alert == nil {
			ic.add(rPath+"/then/scheme/child/alert", "required", "custom_dependency requires child.alert")
		} else {
			compiled.ChildAlert = compileAlertExpr(sc.Child.Alert, rPath+"/then/scheme/child/alert", true, refFields, ic)
		}
	case SchemeCMDBDependency:
		if sc.Child != nil || len(sc.GroupBy) > 0 {
			ic.add(rPath+"/then/scheme", "forbidden_field", "cmdb_dependency forbids child and groupBy")
		}
		if sc.Primary == nil {
			ic.add(rPath+"/then/scheme/primary", "required", "cmdb_dependency requires primary")
		} else {
			if !validModelText(sc.Primary.Model, 128) || strings.Contains(sc.Primary.Model, "|") {
				ic.add(rPath+"/then/scheme/primary/model", "invalid_model", "cmdb_dependency requires valid primary.model")
			}
			compiled.PrimaryModel = sc.Primary.Model
			if sc.Primary.Alert == nil {
				ic.add(rPath+"/then/scheme/primary/alert", "required", "cmdb_dependency requires primary.alert")
			} else {
				compiled.PrimaryAlert = compileAlertExpr(sc.Primary.Alert, rPath+"/then/scheme/primary/alert", false, refFields, ic)
			}
		}
		if len(sc.Targets) == 0 {
			ic.add(rPath+"/then/scheme/targets", "required", "cmdb_dependency requires at least one target branch")
		}
		compiled.Targets = make([]CompiledCMDBTarget, 0, len(sc.Targets))
		for j, tgt := range sc.Targets {
			tPath := fmt.Sprintf("%s/then/scheme/targets/%d", rPath, j)
			if !validModelText(tgt.Model, 128) || strings.Contains(tgt.Model, "|") {
				ic.add(tPath+"/model", "invalid_model", "target model is required and must be valid")
			}
			asstID := strings.TrimSpace(tgt.Relation.AsstID)
			if asstID == "" || len(asstID) > 128 {
				ic.add(tPath+"/relation/asstId", "required", "target relation.asstId must be 1..128 bytes")
			}
			if tgt.Alert == nil {
				ic.add(tPath+"/alert", "required", "cmdb_dependency target requires non-empty alert condition")
			}
			compiled.Targets = append(compiled.Targets, CompiledCMDBTarget{
				Model:  tgt.Model,
				AsstID: asstID,
				Alert:  compileAlertExpr(tgt.Alert, tPath+"/alert", false, refFields, ic),
			})
		}
	case SchemeAggregate:
		if sc.Primary != nil || sc.Child != nil || len(sc.Targets) > 0 {
			ic.add(rPath+"/then/scheme", "forbidden_field", "aggregate forbids primary, child, and targets")
		}
		if rule.When.Target == nil && rule.When.Alert == nil {
			ic.add(rPath+"/when", "empty_scope_guard", "aggregate scheme requires at least one of when.target or when.alert")
		}
		if len(sc.GroupBy) == 0 {
			ic.add(rPath+"/then/scheme/groupBy", "required", "aggregate scheme requires non-empty groupBy")
		}
		seenGroup := make(map[string]struct{}, len(sc.GroupBy))
		for j, gf := range sc.GroupBy {
			gPath := fmt.Sprintf("%s/then/scheme/groupBy/%d", rPath, j)
			if !isValidFieldIdentifier(gf) {
				ic.addf(gPath, "invalid_field", "invalid groupBy field %q", gf)
				continue
			}
			if _, dup := seenGroup[gf]; dup {
				ic.addf(gPath, "duplicate_group_by", "duplicate groupBy field %q", gf)
				continue
			}
			seenGroup[gf] = struct{}{}
			refFields[gf] = struct{}{}
		}
		compiled.GroupBy = slices.Clone(sc.GroupBy)
	default:
		ic.addf(rPath+"/then/scheme/type", "invalid_scheme_type", "unsupported convergence scheme type %q", sc.Type)
	}

	cr.Convergence = compiled
}

func compileHandleRule(
	rule Rule,
	rPath, tz string,
	cr *CompiledRule,
	firstAction *HandleAction,
	refFields map[string]struct{},
	ic *issueCollector,
) {
	if rule.Stage != "" {
		ic.add(rPath+"/stage", "forbidden_field", "AlertHandlePolicy rule does not allow stage")
	}
	if rule.When.Target == nil && rule.When.Alert == nil {
		ic.add(rPath+"/when", "empty_scope_guard", "when.target and when.alert cannot both be empty")
	}
	validateTargetSpec(rule.When.Target, rPath+"/when/target", ic)
	cr.Target = rule.When.Target
	if rule.When.Alert != nil {
		cr.Alert = compileAlertExpr(rule.When.Alert, rPath+"/when/alert", false, refFields, ic)
	}
	cr.Schedule = compileScheduleCollect(rule.When.Schedule, tz, rPath+"/when/schedule", ic)

	if rule.Then.Handle == nil {
		ic.add(rPath+"/then", "required", "AlertHandlePolicy requires handle then")
		return
	}
	ht := *rule.Then.Handle
	if *firstAction == "" {
		*firstAction = ht.Action
	}

	// 校验预留的 preSteps 扩展位。
	seenPre := make(map[string]struct{}, len(ht.PreSteps))
	for j, ps := range ht.PreSteps {
		psPath := fmt.Sprintf("%s/then/preSteps/%d", rPath, j)
		if err := domain.ValidateIdentityPart("preStep id", ps.ID, 80); err != nil {
			ic.add(psPath+"/id", "invalid_prestep_id", err.Error())
		} else if _, dup := seenPre[ps.ID]; dup {
			ic.addf(psPath+"/id", "duplicate_prestep_id", "duplicate preStep id %q", ps.ID)
		} else {
			seenPre[ps.ID] = struct{}{}
		}
		if strings.TrimSpace(ps.Type) == "" {
			ic.add(psPath+"/type", "required", "preStep.type is required")
		}
	}

	ch := &CompiledHandleThen{
		Raw:        ht,
		ParamTmpls: make(map[string]*CompiledTemplate),
	}

	switch ht.Action {
	case ActionAutoClose:
		if ht.Assignees != nil || ht.Remark != "" || ht.TicketSystemID != "" || ht.TicketFlowID != "" || ht.HealFlowID != "" || ht.NeedApproval != nil || ht.Approvers != nil || ht.RetryTimes != nil || ht.CloseAlertOnFinish != nil || len(ht.Params) > 0 {
			ic.add(rPath+"/then", "forbidden_action_field", "auto_close only allows action, preSteps, reason, and notify")
		}
		if utf8.RuneCountInString(strings.TrimSpace(ht.Reason)) > 500 {
			ic.add(rPath+"/then/reason", "invalid_reason", "auto_close reason exceeds 500 characters")
		}
	case ActionDispatch:
		if ht.Reason != "" || ht.TicketSystemID != "" || ht.TicketFlowID != "" || ht.HealFlowID != "" || ht.NeedApproval != nil || ht.Approvers != nil || ht.RetryTimes != nil || ht.CloseAlertOnFinish != nil || len(ht.Params) > 0 {
			ic.add(rPath+"/then", "forbidden_action_field", "dispatch only allows action, preSteps, assignees, remark, and notify")
		}
		if ht.Remark != "" {
			ct, err := ParseTemplate(ht.Remark)
			if err != nil {
				ic.add(rPath+"/then/remark", "invalid_template", err.Error())
			} else {
				for _, ref := range ct.Refs() {
					if strings.HasPrefix(ref, "primary.") {
						ic.addf(rPath+"/then/remark", "forbidden_primary_ref", "handle remark cannot reference %q", ref)
						continue
					}
					refFields[ref] = struct{}{}
				}
				ch.RemarkTmpl = ct
			}
		}
	case ActionCreateTicket:
		if ht.Reason != "" || ht.Assignees != nil || ht.Remark != "" || ht.HealFlowID != "" || ht.NeedApproval != nil || ht.Approvers != nil || ht.RetryTimes != nil {
			ic.add(rPath+"/then", "forbidden_action_field", "create_ticket only allows action, preSteps, ticketSystemId, ticketFlowId, closeAlertOnFinish, params, and notify")
		}
		if strings.TrimSpace(ht.TicketSystemID) == "" {
			ic.add(rPath+"/then/ticketSystemId", "required", "create_ticket requires ticketSystemId")
		}
		if strings.TrimSpace(ht.TicketFlowID) == "" {
			ic.add(rPath+"/then/ticketFlowId", "required", "create_ticket requires ticketFlowId")
		}
		compileHandleParams(ht.Params, rPath+"/then/params", ch.ParamTmpls, refFields, ic)
	case ActionAutoHeal:
		if ht.Reason != "" || ht.Assignees != nil || ht.Remark != "" || ht.TicketSystemID != "" || ht.TicketFlowID != "" {
			ic.add(rPath+"/then", "forbidden_action_field", "auto_heal only allows action, preSteps, healFlowId, needApproval, approvers, retryTimes, closeAlertOnFinish, params, and notify")
		}
		if strings.TrimSpace(ht.HealFlowID) == "" {
			ic.add(rPath+"/then/healFlowId", "required", "auto_heal requires healFlowId")
		}
		if ht.NeedApproval != nil && *ht.NeedApproval && ht.Approvers.Empty() {
			ic.add(rPath+"/then/approvers", "required", "auto_heal with needApproval=true requires non-empty approvers")
		}
		if ht.RetryTimes != nil && (*ht.RetryTimes < 0 || *ht.RetryTimes > 100) {
			ic.addf(rPath+"/then/retryTimes", "out_of_range", "retryTimes must be 0..100, got %d", *ht.RetryTimes)
		}
		compileHandleParams(ht.Params, rPath+"/then/params", ch.ParamTmpls, refFields, ic)
	default:
		ic.addf(rPath+"/then/action", "invalid_action", "unsupported handle action %q", ht.Action)
	}

	if ht.Notify != nil {
		validateHandleNotify(ht.Notify, rPath+"/then/notify", ic)
	}
	cr.Handle = ch
}

func compileHandleParams(params map[string]any, basePath string, out map[string]*CompiledTemplate, refFields map[string]struct{}, ic *issueCollector) {
	for k, v := range params {
		s, ok := v.(string)
		if !ok {
			continue
		}
		ct, err := ParseTemplate(s)
		if err != nil {
			ic.add(basePath+"/"+k, "invalid_template", err.Error())
			continue
		}
		for _, ref := range ct.Refs() {
			if strings.HasPrefix(ref, "primary.") {
				ic.addf(basePath+"/"+k, "forbidden_primary_ref", "handle param %q cannot reference %q", k, ref)
				continue
			}
			refFields[ref] = struct{}{}
		}
		if ct.HasVars() {
			out[k] = ct
		}
	}
}

func validateHandleNotify(n *HandleNotify, path string, ic *issueCollector) {
	if n.DelaySeconds != nil && *n.DelaySeconds < 0 {
		ic.add(path+"/delaySeconds", "out_of_range", "delaySeconds must be >= 0")
	}
	if n.NotResponseRemindMinutes != nil && *n.NotResponseRemindMinutes < 0 {
		ic.add(path+"/notResponseRemindMinutes", "out_of_range", "notResponseRemindMinutes must be >= 0")
	}
	if n.NotCloseRemindMinutes != nil && *n.NotCloseRemindMinutes < 0 {
		ic.add(path+"/notCloseRemindMinutes", "out_of_range", "notCloseRemindMinutes must be >= 0")
	}
	for i, r := range n.Robots {
		rPath := fmt.Sprintf("%s/robots/%d", path, i)
		if strings.TrimSpace(r.Channel) == "" {
			ic.add(rPath+"/channel", "required", "robot.channel is required")
		}
		if strings.TrimSpace(r.RobotID) == "" {
			ic.add(rPath+"/robotId", "required", "robot.robotId is required")
		}
	}
	if n.Upgrade != nil {
		if n.Upgrade.AfterMinutes <= 0 {
			ic.add(path+"/upgrade/afterMinutes", "out_of_range", "upgrade.afterMinutes must be > 0")
		}
		if n.Upgrade.Assignees.Empty() {
			ic.add(path+"/upgrade/assignees", "required", "upgrade.assignees must not be empty")
		}
	}
}

func parseDurationSpec(d DurationSpec) (time.Duration, error) {
	if d.Value < 1 {
		return 0, fmt.Errorf("window.value must be >= 1, got %d", d.Value)
	}
	switch d.Unit {
	case "second":
		return time.Duration(d.Value) * time.Second, nil
	case "minute":
		return time.Duration(d.Value) * time.Minute, nil
	case "hour":
		return time.Duration(d.Value) * time.Hour, nil
	default:
		return 0, fmt.Errorf("window.unit must be second, minute, or hour, got %q", d.Unit)
	}
}

func computeCompiledDigest(policy Policy, bindings []FieldBinding, bindingsDigest string) string {
	payload := map[string]any{
		"policy":          policy,
		"field_bindings":  bindings,
		"bindings_digest": bindingsDigest,
	}
	raw, _ := marshalCanonicalJSON(payload)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}
