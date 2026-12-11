// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package pipelinev2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/policyv2"
)

// buildEventFieldView 从 domain.Event 构造覆盖全部 Linkd 2.0 顶层字段、解包后的 dimensions/labels
// 及 decoded extra_data 的策略工作视图。
func buildEventFieldView(event *domain.Event, severity string, bindings []policyv2.FieldBinding) *policyv2.FieldView {
	m := make(map[string]any, 32)
	if event != nil {
		m["bk_tenant_id"] = event.BKTenantID
		m["bk_biz_id"] = event.BKBizID
		m["space"] = strconv.FormatInt(event.BKBizID, 10)
		m["event_source_id"] = event.EventSourceID
		m["event_source_version"] = event.EventSourceVersion
		m["source_name"] = event.SourceName
		m["event_id"] = event.EventID
		m["fingerprint"] = event.Fingerprint
		m["title"] = event.Title
		m["content"] = event.Content
		if event.Object != "" {
			m["object"] = event.Object
		} else if event.SubjectName != "" {
			m["object"] = event.SubjectName
		} else if event.SubjectID != "" {
			m["object"] = event.SubjectID
		}
		m["subject_system"] = event.SubjectSystem
		subjectType := event.SubjectType
		if subjectType == "" && event.ModelID != "" {
			subjectType = event.ModelID
		}
		subjectID := event.SubjectID
		if subjectID == "" && event.ModelInstID != "" {
			subjectID = event.ModelInstID
		}
		m["subject_type"] = subjectType
		m["subject_id"] = subjectID
		m["subject_name"] = event.SubjectName
		modelID := event.ModelID
		if modelID == "" {
			modelID = event.SubjectType
		}
		modelInstID := event.ModelInstID
		if modelInstID == "" {
			modelInstID = event.SubjectID
		}
		m["model_id"] = modelID
		m["model_inst_id"] = modelInstID
		m["model_name"] = event.ModelName
		m["strategy_id"] = event.StrategyID
		m["strategy_name"] = event.StrategyName
		m["item_id"] = event.ItemID
		m["item"] = event.Item
		m["metric_id"] = event.MetricID
		m["dimension_info"] = event.DimensionInfo
		m["source_event_id"] = event.SourceEventID
		m["source_alert_id"] = event.SourceAlertID

		if severity != "" {
			m["severity"] = severity
		} else if event.Severity != "" {
			m["severity"] = event.Severity
		} else if len(event.Evaluations) > 0 {
			m["severity"] = event.Evaluations[0].Severity
		}
		if event.Action != "" {
			m["action"] = string(event.Action)
		}
		if !event.OccurredAt.IsZero() {
			m["occurred_at"] = event.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
		if !event.ProducedAt.IsZero() {
			m["produced_at"] = event.ProducedAt.UTC().Format(time.RFC3339Nano)
		}
		if !event.ReceivedAt.IsZero() {
			m["received_at"] = event.ReceivedAt.UTC().Format(time.RFC3339Nano)
		}
		if !event.CreateAt.IsZero() {
			m["create_at"] = event.CreateAt.UTC().Format(time.RFC3339Nano)
		}
		if len(event.Dimensions) > 0 {
			m["dimensions"] = unpackDimensionMap(event.Dimensions)
		}
		if len(event.Labels) > 0 {
			m["labels"] = unpackDimensionMap(event.Labels)
		}
		if len(event.ExtraData) > 0 {
			m["extra_data"] = decodeJSONObject(event.ExtraData)
		}
	}
	return policyv2.NewMapFieldView(m, bindings)
}

// buildAlertFieldView 从 domain.Alert 构造包含全部 2.0 字段、IngestedAt 与解码扩展字段的策略工作视图。
func buildAlertFieldView(alert *domain.Alert, bindings []policyv2.FieldBinding) *policyv2.FieldView {
	m := make(map[string]any, 36)
	if alert != nil {
		m["bk_tenant_id"] = alert.BKTenantID
		m["bk_biz_id"] = alert.BKBizID
		m["space"] = strconv.FormatInt(alert.BKBizID, 10)
		m["event_source_id"] = alert.EventSourceID
		m["event_source_version"] = alert.EventSourceVersion
		m["source_name"] = alert.SourceName
		m["alert_id"] = alert.AlertID
		m["fingerprint"] = alert.Fingerprint
		m["title"] = alert.Title
		m["content"] = alert.Content
		m["severity"] = alert.Severity
		m["status"] = string(alert.Status)
		m["response_state"] = string(alert.ResponseState)
		if alert.Object != "" {
			m["object"] = alert.Object
		} else if alert.SubjectName != "" {
			m["object"] = alert.SubjectName
		} else if alert.SubjectID != "" {
			m["object"] = alert.SubjectID
		}
		m["subject_system"] = alert.SubjectSystem
		m["subject_type"] = alert.SubjectType
		m["subject_id"] = alert.SubjectID
		m["subject_name"] = alert.SubjectName
		m["model_id"] = alertModelID(*alert)
		m["model_inst_id"] = alertModelInstID(*alert)
		m["model_name"] = alert.ModelName
		m["strategy_id"] = alert.StrategyID
		m["strategy_name"] = alert.StrategyName
		m["item_id"] = alert.ItemID
		m["item"] = alert.Item
		m["metric_id"] = alert.MetricID
		m["dimension_info"] = alert.DimensionInfo
		m["source_event_id"] = alert.SourceEventID
		m["source_alert_id"] = alert.SourceAlertID
		if !alert.BeginAt.IsZero() {
			m["begin_at"] = alert.BeginAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.CreateAt.IsZero() {
			m["create_at"] = alert.CreateAt.UTC().Format(time.RFC3339Nano)
		}
		ingestedAt := alert.IngestedAt
		if ingestedAt.IsZero() {
			ingestedAt = alert.CreateAt
		}
		if !ingestedAt.IsZero() {
			m["ingested_at"] = ingestedAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.LastOccurredAt.IsZero() {
			m["last_occurred_at"] = alert.LastOccurredAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.UpdateAt.IsZero() {
			m["update_at"] = alert.UpdateAt.UTC().Format(time.RFC3339Nano)
		}
		if len(alert.Dimensions) > 0 {
			m["dimensions"] = unpackDimensionMap(alert.Dimensions)
		}
		if len(alert.Labels) > 0 {
			m["labels"] = unpackDimensionMap(alert.Labels)
		}
		if len(alert.ExtraData) > 0 {
			m["extra_data"] = decodeJSONObject(alert.ExtraData)
		}
	}
	return policyv2.NewMapFieldView(m, bindings)
}

// buildHandleAlertViewFieldView 从 handle.AlertView 构造策略求值视图，供 HandlePolicyEvaluator 复用。
func buildHandleAlertViewFieldView(alert handle.AlertView, bindings []policyv2.FieldBinding) *policyv2.FieldView {
	space := strings.TrimSpace(alert.Space)
	if space == "" {
		space = strconv.FormatInt(alert.BKBizID, 10)
	}
	m := map[string]any{
		"bk_tenant_id":    alert.BKTenantID,
		"alert_id":        alert.AlertID,
		"bk_biz_id":       alert.BKBizID,
		"space":           space,
		"status":          alert.Status,
		"response_state":  alert.ResponseState,
		"severity":        alert.Severity,
		"title":           alert.Title,
		"content":         alert.Content,
		"object":          alert.Object,
		"model_id":        alert.ModelID,
		"model_inst_id":   alert.ModelInstID,
		"subject_type":    alert.ModelID,
		"subject_id":      alert.ModelInstID,
		"source_name":     alert.SourceName,
		"event_source_id": alert.EventSourceID,
	}
	if !alert.UpdatedAt.IsZero() {
		m["update_at"] = alert.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	if len(alert.Dimensions) > 0 {
		m["dimensions"] = alert.Dimensions
	}
	if len(alert.Labels) > 0 {
		m["labels"] = alert.Labels
	}
	if len(alert.ExtraData) > 0 {
		m["extra_data"] = alert.ExtraData
	}
	return policyv2.NewMapFieldView(m, bindings)
}

func unpackDimensionMap(src domain.DimensionMap) map[string]any {
	out := make(map[string]any, len(src))
	for k, scalar := range src {
		if v, err := scalar.JSONValue(); err == nil {
			out[k] = v
		}
	}
	return out
}

func decodeJSONObject(obj domain.JSONObject) map[string]any {
	out := make(map[string]any, len(obj))
	for k, raw := range obj {
		if v, err := decodeJSONRaw(raw); err == nil {
			out[k] = v
		}
	}
	return out
}

func decodeJSONRaw(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	return val, nil
}

func alertModelID(a domain.Alert) string {
	if a.ModelID != "" {
		return a.ModelID
	}
	return a.SubjectType
}

func alertModelInstID(a domain.Alert) string {
	if a.ModelInstID != "" {
		return a.ModelInstID
	}
	return a.SubjectID
}

func eventModelID(e domain.Event) string {
	if e.ModelID != "" {
		return e.ModelID
	}
	return e.SubjectType
}

func eventModelInstID(e domain.Event) string {
	if e.ModelInstID != "" {
		return e.ModelInstID
	}
	return e.SubjectID
}

// applyEnrichResultToEvent 将 policyv2.ExecuteEnrich 的变更应用回 domain.Event 本体与 extra_data，
// 并生成与 Event.RestoreOriginal() 100% 兼容的无损 RawOverrides。
func applyEnrichResultToEvent(event *domain.Event, res policyv2.EnrichResult) error {
	orig := event.Clone()
	if event.Labels == nil {
		event.Labels = domain.DimensionMap{}
	}
	if event.ExtraData == nil {
		event.ExtraData = domain.JSONObject{}
	}

	origExtra := decodeJSONObject(orig.ExtraData)
	seenOverride := make(map[string]struct{})
	overrides := make([]domain.RawFieldOverride, 0)

	recordOverride := func(path string, existed bool, value any) {
		if _, dup := seenOverride[path]; dup {
			return
		}
		seenOverride[path] = struct{}{}
		ov := domain.RawFieldOverride{
			Path:    path,
			Existed: existed,
		}
		if existed {
			ov.Value = value
		}
		overrides = append(overrides, ov)
	}

	// 1. 同步 CMDB 规则写入的身份字段（policyv2.ExecuteEnrich 将唯一实例写入 subject_type/subject_id）。
	if st, ok := res.FinalView["subject_type"].(string); ok && st != "" && st != orig.SubjectType {
		recordOverride("subject_type", orig.SubjectType != "", orig.SubjectType)
		event.SubjectType = st
		if orig.ModelID != st {
			recordOverride("model_id", orig.ModelID != "", orig.ModelID)
			event.ModelID = st
		}
	}
	if sid, ok := res.FinalView["subject_id"].(string); ok && sid != "" && sid != orig.SubjectID {
		recordOverride("subject_id", orig.SubjectID != "", orig.SubjectID)
		event.SubjectID = sid
		if orig.ModelInstID != sid {
			recordOverride("model_inst_id", orig.ModelInstID != "", orig.ModelInstID)
			event.ModelInstID = sid
		}
	}

	// 2. 按规则补丁顺序将所有已发生变更的字段写回 Event 本体，并按首次修改前原值记录 RawOverrides。
	for _, rule := range res.Rules {
		for _, patch := range rule.Patches {
			if !patch.Changed {
				continue
			}
			physPath := normalizeWritableEventPath(patch.Path)
			if physPath == "" {
				continue
			}
			if err := applyEnrichFieldPatch(event, &orig, origExtra, physPath, patch.After, recordOverride); err != nil {
				return fmt.Errorf("apply enrich patch %q: %w", physPath, err)
			}
		}
	}

	if len(overrides) > 0 {
		event.RawOverrides = overrides
	}
	return nil
}

// normalizeWritableEventPath 将丰富输出路径归一化为 Event.RestoreOriginal 支持的物理路径。
// 非标准顶层字段统一落入 extra_data.<path>，避免污染不可变锚点或违反 RawOverrides 路径白名单。
func normalizeWritableEventPath(raw string) string {
	p := strings.TrimPrefix(strings.TrimSpace(raw), "$.")
	if p == "" {
		return ""
	}
	switch p {
	case "title", "content", "object", "bk_biz_id",
		"subject_system", "subject_type", "subject_id", "subject_name",
		"model_id", "model_inst_id", "model_name",
		"strategy_id", "strategy_name", "item_id", "item", "metric_id", "dimension_info":
		return p
	}
	if strings.HasPrefix(p, "labels.") || strings.HasPrefix(p, "extra_data.") {
		return p
	}
	if p == "labels" || p == "extra_data" {
		return p
	}
	// 保护不可变系统锚点，绝不允许覆写。
	switch p {
	case "bk_tenant_id", "event_id", "event_source_id", "event_source_version",
		"fingerprint", "occurred_at", "produced_at", "received_at", "create_at",
		"source_event_id", "source_alert_id", "source_fact_digest", "source_raw_data",
		"source_name", "evaluations", "values", "merge_origin", "dimensions", "severity", "action":
		return ""
	}
	if strings.HasPrefix(p, "dimensions.") || strings.HasPrefix(p, "values.") ||
		strings.HasPrefix(p, "source_raw_data.") || strings.HasPrefix(p, "evaluations.") {
		return ""
	}
	return "extra_data." + p
}

func applyEnrichFieldPatch(
	dst *domain.Event,
	orig *domain.Event,
	origExtra map[string]any,
	path string,
	newVal any,
	recordOverride func(path string, existed bool, value any),
) error {
	setStr := func(target *string, origVal string) {
		val := anyToString(newVal)
		recordOverride(path, origVal != "", origVal)
		*target = val
	}

	switch path {
	case "title":
		setStr(&dst.Title, orig.Title)
		return nil
	case "content":
		setStr(&dst.Content, orig.Content)
		return nil
	case "object":
		setStr(&dst.Object, orig.Object)
		return nil
	case "subject_system":
		setStr(&dst.SubjectSystem, orig.SubjectSystem)
		return nil
	case "subject_type":
		setStr(&dst.SubjectType, orig.SubjectType)
		if dst.ModelID == "" || dst.ModelID == orig.ModelID {
			recordOverride("model_id", orig.ModelID != "", orig.ModelID)
			dst.ModelID = dst.SubjectType
		}
		return nil
	case "subject_id":
		setStr(&dst.SubjectID, orig.SubjectID)
		if dst.ModelInstID == "" || dst.ModelInstID == orig.ModelInstID {
			recordOverride("model_inst_id", orig.ModelInstID != "", orig.ModelInstID)
			dst.ModelInstID = dst.SubjectID
		}
		return nil
	case "subject_name":
		setStr(&dst.SubjectName, orig.SubjectName)
		return nil
	case "model_id":
		setStr(&dst.ModelID, orig.ModelID)
		return nil
	case "model_inst_id":
		setStr(&dst.ModelInstID, orig.ModelInstID)
		return nil
	case "model_name":
		setStr(&dst.ModelName, orig.ModelName)
		return nil
	case "strategy_id":
		setStr(&dst.StrategyID, orig.StrategyID)
		return nil
	case "strategy_name":
		setStr(&dst.StrategyName, orig.StrategyName)
		return nil
	case "item_id":
		setStr(&dst.ItemID, orig.ItemID)
		return nil
	case "item":
		setStr(&dst.Item, orig.Item)
		return nil
	case "metric_id":
		setStr(&dst.MetricID, orig.MetricID)
		return nil
	case "dimension_info":
		setStr(&dst.DimensionInfo, orig.DimensionInfo)
		return nil
	case "bk_biz_id":
		parsed, err := anyToInt64Strict(newVal)
		if err != nil {
			return err
		}
		recordOverride("bk_biz_id", orig.BKBizID != 0, orig.BKBizID)
		dst.BKBizID = parsed
		return nil
	}

	if labelKey, ok := strings.CutPrefix(path, "labels."); ok && labelKey != "" {
		scalar, err := anyToDomainScalar(newVal)
		if err != nil {
			return err
		}
		if origScalar, exists := orig.Labels[labelKey]; exists {
			origVal, _ := origScalar.JSONValue()
			recordOverride(path, true, origVal)
		} else {
			recordOverride(path, false, nil)
		}
		dst.Labels[labelKey] = scalar
		return nil
	}

	if subPath, ok := strings.CutPrefix(path, "extra_data."); ok && subPath != "" {
		parts := strings.Split(subPath, ".")
		rootKey := parts[0]
		if _, rootExisted := origExtra[rootKey]; !rootExisted {
			// 若整个顶层 extra_data 键原本不存在，记录顶层 existed=false，保证 RestoreOriginal 完整清理中间空对象。
			recordOverride("extra_data."+rootKey, false, nil)
		} else {
			origVal, existed := lookupNestedMap(origExtra, parts)
			recordOverride(path, existed, origVal)
		}
		return setExtraDataPath(dst.ExtraData, parts, newVal)
	}
	return nil
}

func setExtraDataPath(extra domain.JSONObject, parts []string, value any) error {
	if len(parts) == 0 {
		return nil
	}
	if len(parts) == 1 {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		extra[parts[0]] = encoded
		return nil
	}
	rootKey := parts[0]
	var root map[string]any
	if raw, exists := extra[rootKey]; exists {
		decoded, err := decodeJSONRaw(raw)
		if err == nil {
			if m, ok := decoded.(map[string]any); ok {
				root = m
			}
		}
	}
	if root == nil {
		root = make(map[string]any)
	}
	cur := root
	for i := 1; i < len(parts)-1; i++ {
		seg := parts[i]
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[seg] = next
		}
		cur = next
	}
	cur[parts[len(parts)-1]] = value
	encoded, err := json.Marshal(root)
	if err != nil {
		return err
	}
	extra[rootKey] = encoded
	return nil
}

func lookupNestedMap(m map[string]any, parts []string) (any, bool) {
	var cur any = m
	for _, p := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := obj[p]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func anyToInt64Strict(v any) (int64, error) {
	switch n := v.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, fmt.Errorf("non-integer float %v", n)
		}
		return int64(n), nil
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
		f, err := n.Float64()
		if err != nil || math.Trunc(f) != f {
			return 0, fmt.Errorf("non-integer number %q", n)
		}
		return int64(f), nil
	case string:
		return strconv.ParseInt(strings.TrimSpace(n), 10, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to int64", v)
	}
}

func anyToDomainScalar(v any) (domain.Scalar, error) {
	switch x := v.(type) {
	case string:
		return domain.NewStringScalar(x), nil
	case bool:
		return domain.NewBoolScalar(x), nil
	case int:
		return domain.NewNumberScalar(float64(x))
	case int64:
		return domain.NewNumberScalar(float64(x))
	case float64:
		return domain.NewNumberScalar(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return domain.Scalar{}, err
		}
		return domain.NewNumberScalar(f)
	default:
		return domain.NewStringScalar(fmt.Sprint(v)), nil
	}
}

func mergeUniqueStringSlices(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return out
}
