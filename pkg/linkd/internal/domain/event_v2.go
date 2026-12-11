// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package domain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxRawOverridesCount = 512
	maxEnrichTraceBytes  = 1 << 20
	sourceFactDigestPref = "sha256:"
)

// RawFieldOverride 记录 Enrich 覆盖本体可检索字段前的原始值，支持无损还原。
// Existed 显式区分"原本不存在"与"原本存在且值为 null、空字符串、0 或 false"。
type RawFieldOverride struct {
	Path    string `json:"path"`
	Existed bool   `json:"existed"`
	Value   any    `json:"value,omitempty"`
}

// MarshalJSON 在 Existed=true 时始终输出 value 字段，防止空字符串、0、false 或 null 被 omitempty 吞掉。
func (o RawFieldOverride) MarshalJSON() ([]byte, error) {
	if !o.Existed {
		return json.Marshal(struct {
			Path    string `json:"path"`
			Existed bool   `json:"existed"`
		}{Path: o.Path, Existed: false})
	}
	return json.Marshal(struct {
		Path    string `json:"path"`
		Existed bool   `json:"existed"`
		Value   any    `json:"value"`
	}{Path: o.Path, Existed: true, Value: o.Value})
}

// UnmarshalJSON 使用 UseNumber 保留数值精度，避免大整数在还原时退化为科学计数法浮点。
func (o *RawFieldOverride) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var raw struct {
		Path    string `json:"path"`
		Existed bool   `json:"existed"`
		Value   any    `json:"value"`
	}
	if err := decoder.Decode(&raw); err != nil {
		return fmt.Errorf("decode raw field override: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return err
	}
	o.Path = raw.Path
	o.Existed = raw.Existed
	if raw.Existed {
		o.Value = raw.Value
	} else {
		o.Value = nil
	}
	return nil
}

// Clone 深拷贝原值记录中的动态字段。
func (o RawFieldOverride) Clone() RawFieldOverride {
	o.Value = cloneAny(o.Value)
	return o
}

// Validate 校验差分原值路径合法性，禁止覆盖不可变系统锚点。
func (o RawFieldOverride) Validate() error {
	if err := validateTextLength("raw_override.path", o.Path, 1, 256); err != nil {
		return err
	}
	if isImmutableAnchorPath(o.Path) {
		return fmt.Errorf("raw_override path %q targets immutable anchor", o.Path)
	}
	if !isSupportedOverridePath(o.Path) {
		return fmt.Errorf("raw_override path %q is not supported", o.Path)
	}
	if !o.Existed && o.Value != nil {
		return fmt.Errorf("raw_override path %q with existed=false must not carry value", o.Path)
	}
	return nil
}

// CloneRawOverrides 深拷贝原值覆盖切片。
func CloneRawOverrides(overrides []RawFieldOverride) []RawFieldOverride {
	if len(overrides) == 0 {
		return nil
	}
	cloned := make([]RawFieldOverride, len(overrides))
	for i, item := range overrides {
		cloned[i] = item.Clone()
	}
	return cloned
}

// ValidateRawOverrides 校验原值覆盖集合的数量与路径边界。
func ValidateRawOverrides(overrides []RawFieldOverride) error {
	if len(overrides) > maxRawOverridesCount {
		return fmt.Errorf("raw_overrides exceeds limit %d", maxRawOverridesCount)
	}
	for i, item := range overrides {
		if err := item.Validate(); err != nil {
			return fmt.Errorf("raw_overrides[%d]: %w", i, err)
		}
	}
	return nil
}

// EnrichTrace 记录 Linkd 2.0 丰富阶段的处理器与规则步骤诊断，存于 _source (enabled: false)。
type EnrichTrace struct {
	ReusedFromAlertID   string                    `json:"reused_from_alert_id,omitempty"`
	PrimarySeverity     string                    `json:"primary_severity,omitempty"`
	Processors          []EnrichProcessorTrace    `json:"processors,omitempty"`
	Rules               []EnrichRuleTrace         `json:"rules,omitempty"`
	EvaluationOverrides map[string]map[string]any `json:"evaluation_overrides,omitempty"`
}

// EnrichProcessorTrace 记录单个内置丰富处理器的执行摘要。
type EnrichProcessorTrace struct {
	Name         string       `json:"name"`
	Status       EnrichStatus `json:"status"`
	ChangedPaths []string     `json:"changed_paths,omitempty"`
	Error        string       `json:"error,omitempty"`
}

// EnrichRuleTrace 记录单条 AlertEnrichPolicy 规则的执行摘要。
type EnrichRuleTrace struct {
	RuleID       string            `json:"rule_id"`
	Stage        string            `json:"stage,omitempty"`
	Status       EnrichStatus      `json:"status"`
	ChangedPaths []string          `json:"changed_paths,omitempty"`
	Steps        []EnrichStepTrace `json:"steps,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// EnrichStepTrace 记录普通丰富规则中单个步骤的字段变更诊断。
type EnrichStepTrace struct {
	StepID     string       `json:"step_id"`
	Type       string       `json:"type"`
	Status     EnrichStatus `json:"status"`
	TargetPath string       `json:"target_path,omitempty"`
	Before     any          `json:"before,omitempty"`
	After      any          `json:"after,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// Clone 深拷贝丰富诊断轨迹。
func (t *EnrichTrace) Clone() *EnrichTrace {
	if t == nil {
		return nil
	}
	cloned := &EnrichTrace{
		ReusedFromAlertID: t.ReusedFromAlertID,
		PrimarySeverity:   t.PrimarySeverity,
	}
	if len(t.Processors) > 0 {
		cloned.Processors = make([]EnrichProcessorTrace, len(t.Processors))
		for i, p := range t.Processors {
			if len(p.ChangedPaths) > 0 {
				p.ChangedPaths = slices.Clone(p.ChangedPaths)
			} else {
				p.ChangedPaths = nil
			}
			cloned.Processors[i] = p
		}
	}
	if len(t.Rules) > 0 {
		cloned.Rules = make([]EnrichRuleTrace, len(t.Rules))
		for i, r := range t.Rules {
			if len(r.ChangedPaths) > 0 {
				r.ChangedPaths = slices.Clone(r.ChangedPaths)
			} else {
				r.ChangedPaths = nil
			}
			if len(r.Steps) > 0 {
				r.Steps = make([]EnrichStepTrace, len(r.Steps))
				for j, step := range t.Rules[i].Steps {
					step.Before = cloneAny(step.Before)
					step.After = cloneAny(step.After)
					r.Steps[j] = step
				}
			} else {
				r.Steps = nil
			}
			cloned.Rules[i] = r
		}
	}
	if len(t.EvaluationOverrides) > 0 {
		cloned.EvaluationOverrides = make(map[string]map[string]any, len(t.EvaluationOverrides))
		for sev, fields := range t.EvaluationOverrides {
			copied := make(map[string]any, len(fields))
			for k, v := range fields {
				copied[k] = cloneAny(v)
			}
			cloned.EvaluationOverrides[sev] = copied
		}
	}
	return cloned
}

// Validate 校验丰富诊断轨迹的基础约束与载荷预算。
func (t *EnrichTrace) Validate() error {
	if t == nil {
		return nil
	}
	if err := validateOptionalTextLength("enrich_trace.reused_from_alert_id", t.ReusedFromAlertID, EntityIDMaxBytes); err != nil {
		return err
	}
	if err := validateOptionalTextLength("enrich_trace.primary_severity", t.PrimarySeverity, 32); err != nil {
		return err
	}
	for i, p := range t.Processors {
		if err := validateTextLength("enrich_trace.processor.name", p.Name, 1, 128); err != nil {
			return fmt.Errorf("enrich_trace.processors[%d]: %w", i, err)
		}
		if p.Status != "" && !p.Status.Valid() {
			return fmt.Errorf("enrich_trace.processors[%d]: invalid status %q", i, p.Status)
		}
	}
	for i, r := range t.Rules {
		if err := validateTextLength("enrich_trace.rule.rule_id", r.RuleID, 1, 128); err != nil {
			return fmt.Errorf("enrich_trace.rules[%d]: %w", i, err)
		}
		if r.Status != "" && !r.Status.Valid() {
			return fmt.Errorf("enrich_trace.rules[%d]: invalid status %q", i, r.Status)
		}
		for j, s := range r.Steps {
			if err := validateTextLength("enrich_trace.step.step_id", s.StepID, 1, 128); err != nil {
				return fmt.Errorf("enrich_trace.rules[%d].steps[%d]: %w", i, j, err)
			}
			if s.Status != "" && !s.Status.Valid() {
				return fmt.Errorf("enrich_trace.rules[%d].steps[%d]: invalid status %q", i, j, s.Status)
			}
		}
	}
	encoded, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("marshal enrich_trace: %w", err)
	}
	if len(encoded) > maxEnrichTraceBytes {
		return fmt.Errorf("enrich_trace exceeds 1 MiB")
	}
	return nil
}

// SelectPrimaryEvaluation 按 Linkd 2.0 确定性规则从多级别判定中选择主展示判定。
// 单等级直接返回；多等级优先取最高优先级（数值更小）的 triggered，否则取最高优先级的非 __ALL__ 判定。
func SelectPrimaryEvaluation(evaluations []EventEvaluation, priority map[string]int) (EventEvaluation, bool) {
	if len(evaluations) == 0 {
		return EventEvaluation{}, false
	}
	if len(evaluations) == 1 {
		return evaluations[0], true
	}
	rank := func(ev EventEvaluation) (int, int, int, string) {
		actionGroup := 1
		if ev.Action == EventActionTriggered {
			actionGroup = 0
		}
		allPenalty := 0
		if ev.Severity == SeverityAll {
			allPenalty = 1
		}
		prio := math.MaxInt
		if p, ok := priority[ev.Severity]; ok {
			prio = p
		}
		return actionGroup, allPenalty, prio, ev.Severity
	}
	best := evaluations[0]
	bestAction, bestAll, bestPrio, bestSev := rank(best)
	for _, candidate := range evaluations[1:] {
		cAction, cAll, cPrio, cSev := rank(candidate)
		if cAction != bestAction {
			if cAction < bestAction {
				best, bestAction, bestAll, bestPrio, bestSev = candidate, cAction, cAll, cPrio, cSev
			}
			continue
		}
		if cAll != bestAll {
			if cAll < bestAll {
				best, bestAction, bestAll, bestPrio, bestSev = candidate, cAction, cAll, cPrio, cSev
			}
			continue
		}
		if cPrio != bestPrio {
			if cPrio < bestPrio {
				best, bestAction, bestAll, bestPrio, bestSev = candidate, cAction, cAll, cPrio, cSev
			}
			continue
		}
		if cSev < bestSev {
			best, bestAction, bestAll, bestPrio, bestSev = candidate, cAction, cAll, cPrio, cSev
		}
	}
	return best, true
}

// ComputeSourceFactDigest 对 Event 规范化后的原始来源事实计算确定性 SHA-256 摘要（"sha256:<hex>"）。
// 摘要只覆盖不可变锚点与来源原始业务事实，不包含 Enrich 结果、RawOverrides、EnrichTrace 和 RelatedAlertIDs，
// 使 Cleaner 重投幂等核验彻底免疫 Enrich 对本体可检索字段的覆盖。
func (e Event) ComputeSourceFactDigest() string {
	h := sha256.New()
	writeIdentityPart(h, "linkd:event:source_fact:v2")
	writeIdentityPart(h, e.BKTenantID)
	writeInt64Part(h, e.BKBizID)
	writeIdentityPart(h, e.EventSourceID)
	writeInt64Part(h, e.EventSourceVersion)
	writeIdentityPart(h, e.SourceName)
	writeIdentityPart(h, e.EventID)
	writeIdentityPart(h, e.Fingerprint)
	writeIdentityPart(h, e.SourceEventID)
	writeIdentityPart(h, e.SourceAlertID)
	writeIdentityPart(h, e.Severity)
	writeIdentityPart(h, string(e.Action))
	writeIdentityPart(h, TruncateDisplayText(e.Title))
	writeIdentityPart(h, e.Content)
	writeIdentityPart(h, e.Object)
	writeIdentityPart(h, e.SubjectSystem)
	writeIdentityPart(h, e.SubjectType)
	writeIdentityPart(h, e.SubjectID)
	writeIdentityPart(h, TruncateDisplayText(e.SubjectName))
	writeIdentityPart(h, e.ModelID)
	writeIdentityPart(h, e.ModelInstID)
	writeIdentityPart(h, e.ModelName)
	writeIdentityPart(h, e.StrategyID)
	writeIdentityPart(h, e.StrategyName)
	writeIdentityPart(h, e.ItemID)
	writeIdentityPart(h, e.Item)
	writeIdentityPart(h, e.MetricID)
	writeIdentityPart(h, e.DimensionInfo)

	// 稳定时间锚点统一按 UTC 纳秒格式化，避免时区表示差异影响摘要。
	writeTimePart(h, e.OccurredAt)
	writeTimePart(h, e.ProducedAt)
	writeTimePart(h, e.ReceivedAt)
	writeTimePart(h, e.CreateAt)

	evals := slices.Clone(e.Evaluations)
	slices.SortFunc(evals, compareEvaluation)
	writeInt64Part(h, int64(len(evals)))
	for _, ev := range evals {
		writeIdentityPart(h, ev.Severity)
		writeIdentityPart(h, string(ev.Action))
		writeIdentityPart(h, ev.ActionReason)
	}

	writeDimensionMapPart(h, e.Dimensions)
	writeDimensionMapPart(h, e.Labels)
	writeEventValuesPart(h, e.Values)
	writeJSONObjectPart(h, e.ExtraData)
	writeJSONObjectPart(h, e.SourceRawData)

	if e.MergeOrigin != nil {
		raw, _ := json.Marshal(e.MergeOrigin)
		writeIdentityPart(h, "merge_origin")
		writeIdentityPart(h, string(raw))
	} else {
		writeIdentityPart(h, "no_merge_origin")
	}

	return sourceFactDigestPref + hex.EncodeToString(h.Sum(nil))
}

func writeInt64Part(h hash.Hash, value int64) {
	writeIdentityPart(h, strconv.FormatInt(value, 10))
}

func writeTimePart(h hash.Hash, value time.Time) {
	if value.IsZero() {
		writeIdentityPart(h, "")
		return
	}
	writeIdentityPart(h, normalizeTime(value).Format(time.RFC3339Nano))
}

func writeDimensionMapPart(h hash.Hash, m DimensionMap) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	writeInt64Part(h, int64(len(keys)))
	for _, k := range keys {
		writeIdentityPart(h, k)
		raw, err := m[k].MarshalJSON()
		if err != nil {
			writeIdentityPart(h, "")
		} else {
			writeIdentityPart(h, string(raw))
		}
	}
}

func writeEventValuesPart(h hash.Hash, values EventValues) {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	writeInt64Part(h, int64(len(keys)))
	for _, k := range keys {
		writeIdentityPart(h, k)
		writeIdentityPart(h, strconv.FormatFloat(values[k], 'g', -1, 64))
	}
}

func writeJSONObjectPart(h hash.Hash, obj JSONObject) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	writeInt64Part(h, int64(len(keys)))
	for _, k := range keys {
		writeIdentityPart(h, k)
		value, err := decodeJSONValue(obj[k])
		if err != nil {
			writeIdentityPart(h, string(bytes.TrimSpace(obj[k])))
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			writeIdentityPart(h, string(bytes.TrimSpace(obj[k])))
			continue
		}
		writeIdentityPart(h, string(encoded))
	}
}

// RestoreOriginal 基于本体字段与 RawOverrides 反向无损还原丰富前的原始 Event。
// 还原后的事件清空丰富产出（RawOverrides、EnrichTrace、EventEnrichment 重置为 pending），
// 保留不可变系统锚点与 SourceFactDigest，供历史 Dry-Run 试算与审计对比使用。
func (e Event) RestoreOriginal() (Event, error) {
	restored := e.Clone()
	if restored.Dimensions == nil {
		restored.Dimensions = DimensionMap{}
	}
	if restored.Labels == nil {
		restored.Labels = DimensionMap{}
	}
	if restored.Values == nil {
		restored.Values = EventValues{}
	}
	if restored.SourceRawData == nil {
		restored.SourceRawData = JSONObject{}
	}
	if restored.ExtraData == nil {
		restored.ExtraData = JSONObject{}
	}
	// 按逆序回滚，兼顾单路径单次记录与多步顺序记录两种写入习惯。
	for i := len(restored.RawOverrides) - 1; i >= 0; i-- {
		override := restored.RawOverrides[i]
		if err := applyRawFieldOverride(&restored, override); err != nil {
			return Event{}, fmt.Errorf("restore original event override[%d] (%s): %w", i, override.Path, err)
		}
	}
	restored.RawOverrides = nil
	restored.EnrichTrace = nil
	restored.EventEnrichment = EventEnrichment{EnrichStatus: EnrichStatusPending}
	restored.enrichViews = nil
	return restored, nil
}

func applyRawFieldOverride(event *Event, override RawFieldOverride) error {
	if err := override.Validate(); err != nil {
		return err
	}
	switch override.Path {
	case "title":
		return restoreStringField(&event.Title, override)
	case "content":
		return restoreStringField(&event.Content, override)
	case "object":
		return restoreStringField(&event.Object, override)
	case "source_name":
		return restoreStringField(&event.SourceName, override)
	case "subject_system":
		return restoreStringField(&event.SubjectSystem, override)
	case "subject_type":
		return restoreStringField(&event.SubjectType, override)
	case "subject_id":
		return restoreStringField(&event.SubjectID, override)
	case "subject_name":
		return restoreStringField(&event.SubjectName, override)
	case "model_id":
		return restoreStringField(&event.ModelID, override)
	case "model_inst_id":
		return restoreStringField(&event.ModelInstID, override)
	case "model_name":
		return restoreStringField(&event.ModelName, override)
	case "strategy_id":
		return restoreStringField(&event.StrategyID, override)
	case "strategy_name":
		return restoreStringField(&event.StrategyName, override)
	case "item_id":
		return restoreStringField(&event.ItemID, override)
	case "item":
		return restoreStringField(&event.Item, override)
	case "metric_id":
		return restoreStringField(&event.MetricID, override)
	case "dimension_info":
		return restoreStringField(&event.DimensionInfo, override)
	case "severity":
		return restoreStringField(&event.Severity, override)
	case "action":
		var s string
		if err := restoreStringField(&s, override); err != nil {
			return err
		}
		event.Action = EventAction(s)
		return nil
	case "bk_biz_id":
		return restoreInt64Field(&event.BKBizID, override)
	case "dimensions":
		return restoreDimensionMap(&event.Dimensions, override)
	case "labels":
		return restoreDimensionMap(&event.Labels, override)
	case "extra_data":
		return restoreJSONObject(&event.ExtraData, override)
	}
	if key, ok := strings.CutPrefix(override.Path, "dimensions."); ok {
		return restoreDimensionEntry(event.Dimensions, key, override)
	}
	if key, ok := strings.CutPrefix(override.Path, "labels."); ok {
		return restoreDimensionEntry(event.Labels, key, override)
	}
	if subPath, ok := strings.CutPrefix(override.Path, "extra_data."); ok {
		return restoreExtraDataPath(event.ExtraData, subPath, override)
	}
	return fmt.Errorf("unsupported override path %q", override.Path)
}

func restoreStringField(dst *string, override RawFieldOverride) error {
	if !override.Existed || override.Value == nil {
		*dst = ""
		return nil
	}
	str, ok := override.Value.(string)
	if !ok {
		return fmt.Errorf("expected string value for %q, got %T", override.Path, override.Value)
	}
	*dst = str
	return nil
}

func restoreInt64Field(dst *int64, override RawFieldOverride) error {
	if !override.Existed || override.Value == nil {
		*dst = 0
		return nil
	}
	parsed, err := anyToInt64(override.Value)
	if err != nil {
		return fmt.Errorf("invalid int64 value for %q: %w", override.Path, err)
	}
	*dst = parsed
	return nil
}

func restoreDimensionMap(dst *DimensionMap, override RawFieldOverride) error {
	if !override.Existed || override.Value == nil {
		*dst = DimensionMap{}
		return nil
	}
	encoded, err := json.Marshal(override.Value)
	if err != nil {
		return err
	}
	var mapped DimensionMap
	if err := json.Unmarshal(encoded, &mapped); err != nil {
		return err
	}
	*dst = mapped.Normalize()
	return nil
}

func restoreJSONObject(dst *JSONObject, override RawFieldOverride) error {
	if !override.Existed || override.Value == nil {
		*dst = JSONObject{}
		return nil
	}
	encoded, err := json.Marshal(override.Value)
	if err != nil {
		return err
	}
	var obj JSONObject
	if err := json.Unmarshal(encoded, &obj); err != nil {
		return err
	}
	normalized, err := obj.Normalize()
	if err != nil {
		return err
	}
	*dst = normalized
	return nil
}

func restoreDimensionEntry(dst DimensionMap, key string, override RawFieldOverride) error {
	if key == "" {
		return fmt.Errorf("empty map key in %q", override.Path)
	}
	if !override.Existed {
		delete(dst, key)
		return nil
	}
	scalar, err := anyToScalar(override.Value)
	if err != nil {
		return fmt.Errorf("invalid scalar for %q: %w", override.Path, err)
	}
	dst[key] = scalar
	return nil
}

func restoreExtraDataPath(dst JSONObject, subPath string, override RawFieldOverride) error {
	parts := strings.Split(subPath, ".")
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("empty path segment in %q", override.Path)
		}
	}
	if len(parts) == 1 {
		key := parts[0]
		if !override.Existed {
			delete(dst, key)
			return nil
		}
		encoded, err := marshalCanonicalJSON(override.Value)
		if err != nil {
			return err
		}
		dst[key] = encoded
		return nil
	}
	rootKey := parts[0]
	var root map[string]any
	if raw, exists := dst[rootKey]; exists {
		decoded, err := decodeJSONValue(raw)
		if err != nil {
			return fmt.Errorf("decode extra_data.%s: %w", rootKey, err)
		}
		asMap, ok := decoded.(map[string]any)
		if !ok {
			if !override.Existed {
				return nil
			}
			asMap = map[string]any{}
		}
		root = asMap
	} else {
		if !override.Existed {
			return nil
		}
		root = map[string]any{}
	}
	if err := applyNestedMapOverride(root, parts[1:], override.Existed, override.Value); err != nil {
		return err
	}
	encoded, err := marshalCanonicalJSON(root)
	if err != nil {
		return err
	}
	dst[rootKey] = encoded
	return nil
}

func applyNestedMapOverride(current map[string]any, parts []string, existed bool, value any) error {
	if len(parts) == 1 {
		if !existed {
			delete(current, parts[0])
			return nil
		}
		current[parts[0]] = cloneAny(value)
		return nil
	}
	nextVal, exists := current[parts[0]]
	nextMap, ok := nextVal.(map[string]any)
	if !exists || !ok {
		if !existed {
			return nil
		}
		nextMap = map[string]any{}
		current[parts[0]] = nextMap
	}
	return applyNestedMapOverride(nextMap, parts[1:], existed, value)
}

func marshalCanonicalJSON(value any) (json.RawMessage, error) {
	if raw, ok := value.(json.RawMessage); ok {
		decoded, err := decodeJSONValue(raw)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(decoded)
		if err != nil {
			return nil, err
		}
		return encoded, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoded, err := decodeJSONValue(encoded)
	if err != nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

func anyToScalar(value any) (Scalar, error) {
	switch v := value.(type) {
	case Scalar:
		if !v.Valid() {
			return Scalar{}, fmt.Errorf("invalid scalar")
		}
		return v, nil
	case string:
		return NewStringScalar(v), nil
	case bool:
		return NewBoolScalar(v), nil
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return Scalar{}, err
		}
		return NewNumberScalar(f)
	case float64:
		return NewNumberScalar(v)
	case float32:
		return NewNumberScalar(float64(v))
	case int:
		return NewNumberScalar(float64(v))
	case int64:
		return NewNumberScalar(float64(v))
	case int32:
		return NewNumberScalar(float64(v))
	case uint64:
		return NewNumberScalar(float64(v))
	default:
		return Scalar{}, fmt.Errorf("unsupported scalar type %T", value)
	}
}

func anyToInt64(value any) (int64, error) {
	switch v := value.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("uint64 overflow")
		}
		return int64(v), nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i, nil
		}
		f, err := v.Float64()
		if err != nil || math.Trunc(f) != f {
			return 0, fmt.Errorf("non-integer number %q", v)
		}
		return int64(f), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("non-integer float %v", v)
		}
		return int64(v), nil
	default:
		return 0, fmt.Errorf("unsupported integer type %T", value)
	}
}

func cloneAny(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case json.RawMessage:
		return append(json.RawMessage(nil), v...)
	case []byte:
		return append([]byte(nil), v...)
	case []any:
		cloned := make([]any, len(v))
		for i := range v {
			cloned[i] = cloneAny(v[i])
		}
		return cloned
	case []string:
		return slices.Clone(v)
	case map[string]any:
		cloned := make(map[string]any, len(v))
		for k, elem := range v {
			cloned[k] = cloneAny(elem)
		}
		return cloned
	case JSONObject:
		return v.Clone()
	case DimensionMap:
		return v.Clone()
	default:
		return v
	}
}

func isImmutableAnchorPath(path string) bool {
	switch path {
	case "bk_tenant_id", "event_id", "event_source_id", "event_source_version",
		"fingerprint", "occurred_at", "produced_at", "received_at", "create_at",
		"source_event_id", "source_alert_id", "source_fact_digest", "source_raw_data",
		"evaluations", "values", "merge_origin":
		return true
	}
	return strings.HasPrefix(path, "source_raw_data.") || strings.HasPrefix(path, "evaluations.") || strings.HasPrefix(path, "values.")
}

func isSupportedOverridePath(path string) bool {
	switch path {
	case "title", "content", "object", "source_name", "bk_biz_id",
		"subject_system", "subject_type", "subject_id", "subject_name",
		"model_id", "model_inst_id", "model_name",
		"strategy_id", "strategy_name", "item_id", "item", "metric_id", "dimension_info",
		"severity", "action", "dimensions", "labels", "extra_data":
		return true
	}
	if key, ok := strings.CutPrefix(path, "dimensions."); ok {
		return key != ""
	}
	if key, ok := strings.CutPrefix(path, "labels."); ok {
		return key != ""
	}
	if subPath, ok := strings.CutPrefix(path, "extra_data."); ok {
		if subPath == "" {
			return false
		}
		for _, part := range strings.Split(subPath, ".") {
			if part == "" {
				return false
			}
		}
		return true
	}
	return false
}

func validateV2CommonFields(
	bkBizID int64,
	sourceName, object, modelID, modelInstID, modelName string,
	strategyID, strategyName, itemID, item, metricID, dimensionInfo string,
) error {
	if bkBizID < 0 {
		return fmt.Errorf("bk_biz_id must not be negative")
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"source_name", sourceName, 256},
		{"object", object, DisplayTextMaxChars * 4},
		{"model_id", modelID, 128},
		{"model_inst_id", modelInstID, 256},
		{"model_name", modelName, DisplayTextMaxChars * 4},
		{"strategy_id", strategyID, 256},
		{"strategy_name", strategyName, DisplayTextMaxChars * 4},
		{"item_id", itemID, 256},
		{"item", item, DisplayTextMaxChars * 4},
		{"metric_id", metricID, 65536},
		{"dimension_info", dimensionInfo, 65536},
	} {
		if err := validateOptionalTextLength(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	return nil
}

// ValidateEventEnrichAndProcessTransition 校验 Linkd 2.0 合并写入（Enrich 覆盖本体 + processing 推进）的不变量。
// 不可变系统锚点永远禁止修改；若 current 已经完成 Enrich，则仅允许推进 processing 与 related_alert_ids。
func ValidateEventEnrichAndProcessTransition(current, next Event) error {
	if err := current.ValidateIdentity(); err != nil {
		return fmt.Errorf("current event: %w", err)
	}
	if err := next.Validate(); err != nil {
		return fmt.Errorf("next event: %w", err)
	}
	if current.BKTenantID != next.BKTenantID ||
		current.EventID != next.EventID ||
		current.EventSourceID != next.EventSourceID ||
		current.EventSourceVersion != next.EventSourceVersion ||
		current.Fingerprint != next.Fingerprint ||
		!current.OccurredAt.Equal(next.OccurredAt) ||
		!current.ProducedAt.Equal(next.ProducedAt) ||
		!current.ReceivedAt.Equal(next.ReceivedAt) ||
		!current.CreateAt.Equal(next.CreateAt) ||
		current.SourceEventID != next.SourceEventID ||
		current.SourceAlertID != next.SourceAlertID ||
		current.SourceFactDigest != next.SourceFactDigest {
		return fmt.Errorf("event enrich and process update must preserve immutable anchors")
	}
	if len(current.RelatedAlertIDs) > 0 && !slices.Equal(current.RelatedAlertIDs, next.RelatedAlertIDs) {
		return fmt.Errorf("event related_alert_ids are immutable after association")
	}
	if current.EnrichStatus != "" && current.EnrichStatus != EnrichStatusPending {
		if next.EnrichStatus != current.EnrichStatus ||
			next.EnrichConfigDigest != current.EnrichConfigDigest ||
			next.EnrichPolicyID != current.EnrichPolicyID ||
			next.EnrichPolicyVersion != current.EnrichPolicyVersion {
			return fmt.Errorf("event enrichment is immutable after completion")
		}
	}
	return nil
}
