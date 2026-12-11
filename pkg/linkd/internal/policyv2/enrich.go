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
	"fmt"
)

// CMDBMatchFilter 描述 CMDB 实例定位单条属性过滤条件。
type CMDBMatchFilter struct {
	ModelAttr string  `json:"model_attr"`
	Op        AlertOp `json:"op"`
	Value     any     `json:"value"`
	Combine   string  `json:"combine"` // all | any
}

// CMDBInstance 表示从 OneModel/CMDB 查得的单个实例及其属性映射。
type CMDBInstance struct {
	ModelID    string         `json:"model_id"`
	InstanceID string         `json:"model_inst_id"`
	EntityUID  string         `json:"entity_uid"`
	Attributes map[string]any `json:"attributes"`
}

// CMDBLookup 抽象 CMDB 实例只读查询端口，用于 lookup_cmdb 丰富与 cmdb_dependency 依赖解析。
type CMDBLookup interface {
	LookupInstances(ctx context.Context, tenantID, modelID string, filters []CMDBMatchFilter) ([]CMDBInstance, error)
}

// StaticCMDBLookup 是基于内存夹具的 CMDB 查询实现，供离线单测与 enrich_debug 试算使用。
type StaticCMDBLookup struct {
	Instances []CMDBInstance
}

// LookupInstances 按 model 与过滤条件筛选内存实例列表。
func (s *StaticCMDBLookup) LookupInstances(_ context.Context, _, modelID string, filters []CMDBMatchFilter) ([]CMDBInstance, error) {
	if s == nil {
		return nil, nil
	}
	out := make([]CMDBInstance, 0)
	for _, inst := range s.Instances {
		if inst.ModelID != modelID {
			continue
		}
		if matchCMDBInstance(inst, filters) {
			out = append(out, inst)
		}
	}
	return out, nil
}

func matchCMDBInstance(inst CMDBInstance, filters []CMDBMatchFilter) bool {
	if len(filters) == 0 {
		return true
	}
	isAny := filters[0].Combine == "any"
	for _, f := range filters {
		attrVal, ok := inst.Attributes[f.ModelAttr]
		matched := false
		if ok {
			switch f.Op {
			case OpEq:
				matched = strictValuesEqual(attrVal, f.Value)
			case OpNeq:
				matched = !strictValuesEqual(attrVal, f.Value)
			case OpContains:
				as, okA := attrVal.(string)
				es, okE := f.Value.(string)
				matched = okA && okE && containsString(as, es)
			case OpNotContains:
				as, okA := attrVal.(string)
				es, okE := f.Value.(string)
				matched = okA && okE && !containsString(as, es)
			case OpIn:
				for _, item := range toSliceForIn(f.Value) {
					if strictValuesEqual(attrVal, item) {
						matched = true
						break
					}
				}
			}
		}
		if isAny && matched {
			return true
		}
		if !isAny && !matched {
			return false
		}
	}
	return !isAny
}

func containsString(s, sub string) bool {
	if sub == "" {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// FieldPatch 记录丰富执行过程中单个字段的变更前后值与存在性标记。
type FieldPatch struct {
	Field         string `json:"field"`
	Path          string `json:"path"`
	ExistedBefore bool   `json:"existed_before"`
	Before        any    `json:"before,omitempty"`
	After         any    `json:"after,omitempty"`
	Changed       bool   `json:"changed"`
}

// EnrichStepTrace 记录单条常规丰富步骤的执行状态与字段补丁。
type EnrichStepTrace struct {
	StepID string      `json:"step_id"`
	Type   string      `json:"type"`
	Status string      `json:"status"` // succeeded | skipped | failed
	Reason string      `json:"reason,omitempty"`
	Patch  *FieldPatch `json:"patch,omitempty"`
}

// EnrichRuleTrace 记录单条丰富规则的执行轨迹。
type EnrichRuleTrace struct {
	RuleID  string            `json:"rule_id"`
	Name    string            `json:"name"`
	Stage   EnrichStage       `json:"stage"`
	Matched bool              `json:"matched"`
	Status  string            `json:"status"` // succeeded | skipped | failed
	Reason  string            `json:"reason,omitempty"`
	Patches []FieldPatch      `json:"patches,omitempty"`
	Steps   []EnrichStepTrace `json:"steps,omitempty"`
}

// EnrichResult 汇总一次告警丰富执行的逐规则轨迹、最终工作视图及原始覆盖记录。
type EnrichResult struct {
	Rules        []EnrichRuleTrace `json:"rules"`
	FinalView    map[string]any    `json:"final_view"`
	RawOverrides map[string]any    `json:"raw_overrides,omitempty"`
}

// ExecuteEnrich 在隔离的 FieldView 副本上按 cmdb -> normal 固定顺序执行告警丰富策略。
// 单条规则或单步失败不回滚前序已提交补丁；CMDB 阶段仅在定位到唯一实例时原子提交身份与属性。
func ExecuteEnrich(ctx context.Context, tenantID string, compiled *CompiledPolicy, input *FieldView, cmdb CMDBLookup) (EnrichResult, error) {
	if compiled == nil || compiled.Policy.Kind != KindEnrich {
		return EnrichResult{}, fmt.Errorf("%w: compiled policy must be AlertEnrichPolicy", ErrInvalid)
	}
	view := input.Clone()
	result := EnrichResult{
		Rules: make([]EnrichRuleTrace, 0, len(compiled.Rules)),
	}

	for _, rule := range compiled.Rules {
		if err := ctx.Err(); err != nil {
			return EnrichResult{}, err
		}
		trace := EnrichRuleTrace{
			RuleID: rule.Raw.ID,
			Name:   rule.Raw.Name,
			Stage:  rule.Raw.Stage,
		}
		if !rule.Raw.IsEnabled() {
			trace.Status = "skipped"
			trace.Reason = "rule disabled"
			result.Rules = append(result.Rules, trace)
			continue
		}

		// 规则入口仅判定一次 when.alert，不因规则内部补丁改写而重入。
		if rule.Alert != nil {
			state, reason := rule.Alert.Evaluate(ctx, EvaluateContext{View: view})
			if state != TriTrue {
				trace.Matched = false
				trace.Status = "skipped"
				if state == TriUnknown {
					trace.Reason = "when.alert unknown: " + reason
				} else {
					trace.Reason = "when.alert not matched"
				}
				result.Rules = append(result.Rules, trace)
				continue
			}
		}
		trace.Matched = true

		switch rule.Raw.Stage {
		case EnrichStageCMDB:
			executeCMDBRule(ctx, tenantID, rule, view, cmdb, &trace)
		case EnrichStageNormal:
			executeNormalRule(rule, view, &trace)
		default:
			trace.Status = "failed"
			trace.Reason = "unsupported enrich stage"
		}
		result.Rules = append(result.Rules, trace)
	}

	result.FinalView = view.Data()
	result.RawOverrides = view.RawOverrides()
	return result, nil
}

func executeCMDBRule(ctx context.Context, tenantID string, rule CompiledRule, view *FieldView, cmdb CMDBLookup, trace *EnrichRuleTrace) {
	et := rule.Enrich
	if et == nil {
		trace.Status = "failed"
		trace.Reason = "missing compiled enrich then"
		return
	}
	if cmdb == nil {
		trace.Status = "failed"
		trace.Reason = "cmdb lookup dependency unavailable"
		return
	}

	// 若原始告警已绑定不同模型，直接跳过该 CMDB 方案。
	if curModel, ok := view.GetPath("subject_type"); ok {
		if ms, isStr := curModel.(string); isStr && ms != "" && ms != et.Model {
			trace.Matched = false
			trace.Status = "skipped"
			trace.Reason = fmt.Sprintf("existing model %q does not match %q", ms, et.Model)
			return
		}
	}

	filters, ok, reason := buildCMDBFilters(et.InstanceMatch, view)
	if !ok {
		trace.Status = "skipped"
		trace.Reason = reason
		return
	}
	instances, err := cmdb.LookupInstances(ctx, tenantID, et.Model, filters)
	if err != nil {
		trace.Status = "failed"
		trace.Reason = fmt.Sprintf("cmdb lookup error: %v", err)
		return
	}
	// CMDB 丰富核心不变量：仅当定位到唯一实例时原子提交身份与属性，未定位或多于 1 个不提交半套结果。
	if len(instances) != 1 {
		trace.Status = "failed"
		if len(instances) == 0 {
			trace.Reason = "cmdb lookup matched 0 instances"
		} else {
			trace.Reason = fmt.Sprintf("cmdb lookup ambiguous: matched %d instances", len(instances))
		}
		return
	}

	inst := instances[0]
	// 在临时克隆视图上预演全部写入，校验全部通过后再原子提交到工作视图。
	staged := view.Clone()
	patches := make([]FieldPatch, 0, len(et.Mappings))
	for _, m := range et.Mappings {
		attrVal, exists := inst.Attributes[m.ModelAttr]
		if !exists {
			continue
		}
		changed, before, existedBefore, err := staged.Set(m.TargetField, attrVal, m.Overwrite)
		if err != nil {
			trace.Status = "failed"
			trace.Reason = fmt.Sprintf("mapping to %q failed: %v", m.TargetField, err)
			return
		}
		physPath, _, _ := staged.ResolvePath(m.TargetField)
		after, _ := staged.GetPath(physPath)
		patches = append(patches, FieldPatch{
			Field:         m.TargetField,
			Path:          physPath,
			ExistedBefore: existedBefore,
			Before:        before,
			After:         after,
			Changed:       changed,
		})
	}
	// 全部写入无错，提交身份与属性到主工作视图。
	if inst.ModelID != "" {
		_ = view.SetPath("subject_type", inst.ModelID)
	}
	if inst.InstanceID != "" {
		_ = view.SetPath("subject_id", inst.InstanceID)
	}
	for _, m := range et.Mappings {
		attrVal, exists := inst.Attributes[m.ModelAttr]
		if !exists {
			continue
		}
		_, _, _, _ = view.Set(m.TargetField, attrVal, m.Overwrite)
	}

	trace.Status = "succeeded"
	trace.Patches = patches
}

func buildCMDBFilters(spec *InstanceMatchSpec, view *FieldView) ([]CMDBMatchFilter, bool, string) {
	if spec == nil {
		return nil, true, ""
	}
	combine := "all"
	conds := spec.All
	if len(spec.Any) > 0 {
		combine = "any"
		conds = spec.Any
	}
	filters := make([]CMDBMatchFilter, 0, len(conds))
	for _, c := range conds {
		val, exists, err := view.Get(c.AlertField)
		if err != nil || !exists || val == nil {
			return nil, false, fmt.Sprintf("instanceMatch field %q missing", c.AlertField)
		}
		filters = append(filters, CMDBMatchFilter{
			ModelAttr: c.ModelAttr,
			Op:        c.Op,
			Value:     val,
			Combine:   combine,
		})
	}
	return filters, true, ""
}

func executeNormalRule(rule CompiledRule, view *FieldView, trace *EnrichRuleTrace) {
	et := rule.Enrich
	if et == nil {
		trace.Status = "failed"
		trace.Reason = "missing compiled enrich then"
		return
	}
	trace.Steps = make([]EnrichStepTrace, 0, len(et.Steps))
	anyFailed := false
	anySucceeded := false

	for _, step := range et.Steps {
		st := EnrichStepTrace{
			StepID: step.Raw.ID,
			Type:   string(step.Raw.Type),
		}
		var newVal any
		switch step.Raw.Type {
		case StepSet:
			if step.ValueTmpl != nil && step.ValueTmpl.HasVars() {
				rendered, err := step.ValueTmpl.Render(view.Lookup)
				if err != nil {
					st.Status = "failed"
					st.Reason = err.Error()
					anyFailed = true
					trace.Steps = append(trace.Steps, st)
					continue
				}
				newVal = rendered
			} else {
				newVal = step.Raw.Value
			}
		case StepExtract:
			srcVal, exists, err := view.Get(step.Raw.SourceField)
			if err != nil || !exists {
				st.Status = "skipped"
				st.Reason = fmt.Sprintf("sourceField %q missing", step.Raw.SourceField)
				trace.Steps = append(trace.Steps, st)
				continue
			}
			srcStr, ok := srcVal.(string)
			if !ok {
				st.Status = "failed"
				st.Reason = fmt.Sprintf("sourceField %q is not string", step.Raw.SourceField)
				anyFailed = true
				trace.Steps = append(trace.Steps, st)
				continue
			}
			matches := step.Pattern.FindStringSubmatch(srcStr)
			grp := 0
			if step.Raw.Group != nil {
				grp = *step.Raw.Group
			}
			if len(matches) <= grp {
				st.Status = "skipped"
				st.Reason = "regex pattern did not match"
				trace.Steps = append(trace.Steps, st)
				continue
			}
			newVal = matches[grp]
		case StepReplace:
			srcVal, exists, err := view.Get(step.Raw.SourceField)
			if err != nil || !exists {
				st.Status = "skipped"
				st.Reason = fmt.Sprintf("sourceField %q missing", step.Raw.SourceField)
				trace.Steps = append(trace.Steps, st)
				continue
			}
			srcStr, ok := srcVal.(string)
			if !ok {
				st.Status = "failed"
				st.Reason = fmt.Sprintf("sourceField %q is not string", step.Raw.SourceField)
				anyFailed = true
				trace.Steps = append(trace.Steps, st)
				continue
			}
			rep := ""
			if step.Raw.Replacement != nil {
				rep = *step.Raw.Replacement
			}
			if step.ReplaceTmpl != nil && step.ReplaceTmpl.HasVars() {
				rendered, err := step.ReplaceTmpl.Render(view.Lookup)
				if err != nil {
					st.Status = "failed"
					st.Reason = err.Error()
					anyFailed = true
					trace.Steps = append(trace.Steps, st)
					continue
				}
				rep = rendered
			}
			newVal = step.Pattern.ReplaceAllString(srcStr, rep)
		}

		changed, before, existedBefore, err := view.Set(step.Raw.TargetField, newVal, step.Raw.Overwrite)
		if err != nil {
			st.Status = "failed"
			st.Reason = err.Error()
			anyFailed = true
			trace.Steps = append(trace.Steps, st)
			continue
		}
		physPath, _, _ := view.ResolvePath(step.Raw.TargetField)
		after, _ := view.GetPath(physPath)
		patch := FieldPatch{
			Field:         step.Raw.TargetField,
			Path:          physPath,
			ExistedBefore: existedBefore,
			Before:        before,
			After:         after,
			Changed:       changed,
		}
		st.Status = "succeeded"
		if !changed && !step.Raw.Overwrite {
			st.Reason = "preserved existing non-empty value (overwrite=false)"
		}
		st.Patch = &patch
		trace.Steps = append(trace.Steps, st)
		trace.Patches = append(trace.Patches, patch)
		anySucceeded = true
	}

	switch {
	case anySucceeded:
		trace.Status = "succeeded"
	case anyFailed:
		trace.Status = "failed"
	default:
		trace.Status = "skipped"
	}
}
