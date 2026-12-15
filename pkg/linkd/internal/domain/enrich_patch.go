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
	"encoding/json"
	"fmt"

	"linkd/internal/jsonpath"
)

// EnrichPatch 保存对 Alert 可丰富字段的已求值赋值，不包含可再次执行的表达式。
type EnrichPatch struct {
	Op          string          `json:"op"`
	Path        string          `json:"path"`
	Value       json.RawMessage `json:"value"`
	RuleID      string          `json:"rule_id,omitempty"`
	OperationID string          `json:"operation_id,omitempty"`
}

// NewEnrichPatch 编码输出值，显式 null 与遗漏 value 保持不同。
func NewEnrichPatch(path string, value any) (EnrichPatch, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return EnrichPatch{}, err
	}
	target, err := jsonpath.ParseTarget(path)
	if err != nil {
		return EnrichPatch{}, err
	}
	p := EnrichPatch{Op: "set", Path: target.String(), Value: data}
	return p, p.Validate()
}

// ValidateEnrichTarget 校验用户规则允许写入的路径；不允许父对象替换绕过字段保护。
func ValidateEnrichTarget(path string) error {
	t, err := jsonpath.ParseTarget(path)
	if err != nil {
		return err
	}
	return validateEnrichParts(t.Parts())
}

func validateEnrichParts(parts []any) error {
	if len(parts) == 0 {
		return fmt.Errorf("target must not replace root")
	}
	root, ok := parts[0].(string)
	if !ok {
		return fmt.Errorf("alert target must be an object field")
	}
	switch root {
	case "title", "content", "subject_name":
		if len(parts) != 1 {
			return fmt.Errorf("string field cannot have a child")
		}
	case "labels":
		if len(parts) != 2 {
			return fmt.Errorf("labels target must be a single scalar key")
		}
		if key, ok := parts[1].(string); !ok || key == "" {
			return fmt.Errorf("label key must be a string")
		}
	case "extra_data":
		if len(parts) < 2 {
			return fmt.Errorf("extra_data root cannot be replaced")
		}
	default:
		return fmt.Errorf("alert field %q cannot be enriched", root)
	}
	return nil
}

// Validate 检查补丁结构与目标值，不依赖 Alert 生命周期状态。
func (p EnrichPatch) Validate() error {
	_, _, err := p.decode()
	return err
}

// 回放复用检查时解析的目标和值，避免重复编译 JSONPath 和解码 JSON。
// 与运行期赋值不同，回放保留已有的文本内容和数字精度。
func (p EnrichPatch) decode() (jsonpath.Target, any, error) {
	if p.Op != "set" {
		return jsonpath.Target{}, nil, fmt.Errorf("unsupported enrich patch operation %q", p.Op)
	}
	target, err := jsonpath.ParseTarget(p.Path)
	if err != nil {
		return jsonpath.Target{}, nil, err
	}
	parts := target.Parts()
	if err := validateEnrichParts(parts); err != nil {
		return jsonpath.Target{}, nil, err
	}
	if len(p.Value) == 0 {
		return jsonpath.Target{}, nil, fmt.Errorf("patch value must be present JSON")
	}
	value, err := jsonpath.Native(p.Value)
	if err != nil {
		return jsonpath.Target{}, nil, err
	}
	switch parts[0] {
	case "title", "content", "subject_name":
		text, ok := value.(string)
		if !ok {
			return jsonpath.Target{}, nil, fmt.Errorf("text patch must be a string")
		}
		limit := 1 << 20
		if parts[0] != "content" {
			limit = DisplayTextMaxChars * 4
		}
		if len(text) > limit {
			return jsonpath.Target{}, nil, fmt.Errorf("text patch exceeds field limit")
		}
	case "labels":
		scalar, err := ScalarFromValue(value)
		if err != nil {
			return jsonpath.Target{}, nil, err
		}
		if err := (DimensionMap{parts[1].(string): scalar}).Validate(); err != nil {
			return jsonpath.Target{}, nil, err
		}
	}
	return target, value, nil
}

// AlertDocument 创建用于规则和预览的隔离 JSON 文档；历史丰富不作为新一轮输入。
func AlertDocument(alert Alert) (map[string]any, error) {
	data, err := json.Marshal(alert)
	if err != nil {
		return nil, err
	}
	var value map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	delete(value, "enrich")
	delete(value, "enrich_status")
	for _, key := range []string{"labels", "extra_data"} {
		if value[key] == nil {
			value[key] = map[string]any{}
		}
	}
	return value, nil
}

// ApplyEnrichPatches 原子应用一组补丁并返回副本，不修改输入树。
func ApplyEnrichPatches(original map[string]any, patches []EnrichPatch) (map[string]any, error) {
	if len(patches) > 4096 {
		return nil, fmt.Errorf("enrich patch count exceeded")
	}
	result := jsonpath.Clone(original).(map[string]any)
	for _, p := range patches {
		t, v, err := p.decode()
		if err != nil {
			return nil, err
		}
		if err := t.Set(result, v); err != nil {
			return nil, err
		}
	}
	if err := jsonpath.ValidateTree(result); err != nil {
		return nil, err
	}
	return result, nil
}

// EventDocument 返回来源事实与当前 evaluation 的隔离规则视图；不暴露旧丰富和处理关联。
// 自定义规则使用 $.evaluation.severity/action；补丁仍只能写可丰富字段。
func EventDocument(event Event, evaluation EventEvaluation) (map[string]any, error) {
	// 来源字段直接投影 Go 值；历史 enrich 和处理关联不进入规则输入。
	fields := map[string]any{
		"event_source_version": event.EventSourceVersion, "bk_tenant_id": event.BKTenantID, "event_source_id": event.EventSourceID,
		"event_id": event.EventID, "fingerprint": event.Fingerprint, "title": event.Title, "content": event.Content,
		"evaluations": event.Evaluations, "dimensions": event.Dimensions, "values": event.Values,
		"subject_system": event.SubjectSystem, "subject_type": event.SubjectType, "subject_id": event.SubjectID, "subject_name": event.SubjectName,
		"occurred_at": event.OccurredAt, "produced_at": event.ProducedAt, "received_at": event.ReceivedAt, "create_at": event.CreateAt,
		"source_event_id": event.SourceEventID, "source_alert_id": event.SourceAlertID, "labels": event.Labels,
		"evaluation": evaluationFields(evaluation),
	}
	if event.MergeOrigin != nil {
		fields["merge_origin"] = event.MergeOrigin
	}
	if len(event.SourceRawData) > 0 {
		fields["source_raw_data"] = event.SourceRawData
	}
	if len(event.ExtraData) > 0 {
		fields["extra_data"] = event.ExtraData
	}
	value, err := jsonpath.Native(fields)
	if err != nil {
		return nil, err
	}
	document := value.(map[string]any)
	for _, key := range []string{"labels", "extra_data"} {
		if document[key] == nil {
			document[key] = map[string]any{}
		}
	}
	return document, nil
}

func evaluationFields(evaluation EventEvaluation) map[string]any {
	return map[string]any{"severity": evaluation.Severity, "action": string(evaluation.Action), "action_reason": evaluation.ActionReason}
}
