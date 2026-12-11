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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"linkd/internal/domain"
)

// BuiltinFieldResolver 用于扩展 method=builtin 的只读派生字段求值。
type BuiltinFieldResolver func(key string, view *FieldView) (any, bool, error)

// FieldView 提供基于 field_bindings 的点分路径读写视图，严格区分缺失、null、""、0、false。
// 内部数据通过深拷贝隔离，写入操作会记录首次覆写前的原值至 RawOverrides。
type FieldView struct {
	data         map[string]any
	bindings     map[string]FieldBinding
	rawOverrides map[string]any
	existedRaw   map[string]bool
	builtin      BuiltinFieldResolver
	domainKind   string // "event" | "alert" | "map"
}

// NewMapFieldView 从任意 map[string]any 构造隔离的 FieldView。
func NewMapFieldView(data map[string]any, bindings []FieldBinding) *FieldView {
	copied, _ := deepCloneValue(data).(map[string]any)
	if copied == nil {
		copied = make(map[string]any)
	}
	return &FieldView{
		data:         copied,
		bindings:     indexBindings(bindings),
		rawOverrides: make(map[string]any),
		existedRaw:   make(map[string]bool),
		domainKind:   "map",
	}
}

// NewEventFieldView 从 domain.Event 构造只读/可丰富工作视图；severity 可选用于指定当前评估等级。
func NewEventFieldView(event *domain.Event, severity string, bindings []FieldBinding) *FieldView {
	m := make(map[string]any)
	if event != nil {
		m["bk_tenant_id"] = event.BKTenantID
		m["event_source_id"] = event.EventSourceID
		m["event_source_version"] = event.EventSourceVersion
		m["event_id"] = event.EventID
		m["fingerprint"] = event.Fingerprint
		m["title"] = event.Title
		m["content"] = event.Content
		m["subject_system"] = event.SubjectSystem
		m["subject_type"] = event.SubjectType
		m["subject_id"] = event.SubjectID
		m["subject_name"] = event.SubjectName
		if event.SubjectName != "" {
			m["object"] = event.SubjectName
		} else if event.SubjectID != "" {
			m["object"] = event.SubjectID
		}
		m["source_event_id"] = event.SourceEventID
		m["source_alert_id"] = event.SourceAlertID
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
		if severity != "" {
			m["severity"] = severity
		} else if len(event.Evaluations) > 0 {
			m["severity"] = event.Evaluations[0].Severity
		}
		if len(event.Dimensions) > 0 {
			dims := make(map[string]any, len(event.Dimensions))
			for k, v := range event.Dimensions {
				dims[k] = v
			}
			m["dimensions"] = dims
		}
		if len(event.Labels) > 0 {
			lbls := make(map[string]any, len(event.Labels))
			for k, v := range event.Labels {
				lbls[k] = v
			}
			m["labels"] = lbls
		}
		if len(event.ExtraData) > 0 {
			m["extra_data"] = decodeJSONObjectMap(event.ExtraData)
		}
	}
	v := NewMapFieldView(m, bindings)
	v.domainKind = "event"
	return v
}

// NewAlertFieldView 从 domain.Alert 构造 Alert 域字段视图。
func NewAlertFieldView(alert *domain.Alert, bindings []FieldBinding) *FieldView {
	m := make(map[string]any)
	if alert != nil {
		m["bk_tenant_id"] = alert.BKTenantID
		m["event_source_id"] = alert.EventSourceID
		m["event_source_version"] = alert.EventSourceVersion
		m["alert_id"] = alert.AlertID
		m["fingerprint"] = alert.Fingerprint
		m["title"] = alert.Title
		m["content"] = alert.Content
		m["severity"] = alert.Severity
		m["status"] = string(alert.Status)
		m["subject_system"] = alert.SubjectSystem
		m["subject_type"] = alert.SubjectType
		m["subject_id"] = alert.SubjectID
		m["subject_name"] = alert.SubjectName
		if alert.SubjectName != "" {
			m["object"] = alert.SubjectName
		} else if alert.SubjectID != "" {
			m["object"] = alert.SubjectID
		}
		m["source_event_id"] = alert.SourceEventID
		m["source_alert_id"] = alert.SourceAlertID
		if !alert.BeginAt.IsZero() {
			m["begin_at"] = alert.BeginAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.CreateAt.IsZero() {
			m["create_at"] = alert.CreateAt.UTC().Format(time.RFC3339Nano)
			m["ingested_at"] = alert.CreateAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.LastOccurredAt.IsZero() {
			m["last_occurred_at"] = alert.LastOccurredAt.UTC().Format(time.RFC3339Nano)
		}
		if !alert.UpdateAt.IsZero() {
			m["update_at"] = alert.UpdateAt.UTC().Format(time.RFC3339Nano)
		}
		if len(alert.Dimensions) > 0 {
			dims := make(map[string]any, len(alert.Dimensions))
			for k, v := range alert.Dimensions {
				dims[k] = v
			}
			m["dimensions"] = dims
		}
		if len(alert.Labels) > 0 {
			lbls := make(map[string]any, len(alert.Labels))
			for k, v := range alert.Labels {
				lbls[k] = v
			}
			m["labels"] = lbls
		}
		if len(alert.ExtraData) > 0 {
			m["extra_data"] = decodeJSONObjectMap(alert.ExtraData)
		}
	}
	v := NewMapFieldView(m, bindings)
	v.domainKind = "alert"
	return v
}

// WithBuiltinResolver 注入自定义 builtin 字段解析器。
func (v *FieldView) WithBuiltinResolver(fn BuiltinFieldResolver) *FieldView {
	if v != nil {
		v.builtin = fn
	}
	return v
}

// Clone 深拷贝当前 FieldView，保证试算或分支执行彼此隔离。
func (v *FieldView) Clone() *FieldView {
	if v == nil {
		return NewMapFieldView(nil, nil)
	}
	dataCopy, _ := deepCloneValue(v.data).(map[string]any)
	if dataCopy == nil {
		dataCopy = make(map[string]any)
	}
	bindingsCopy := make(map[string]FieldBinding, len(v.bindings))
	maps.Copy(bindingsCopy, v.bindings)
	rawCopy, _ := deepCloneValue(v.rawOverrides).(map[string]any)
	if rawCopy == nil {
		rawCopy = make(map[string]any)
	}
	existedCopy := make(map[string]bool, len(v.existedRaw))
	maps.Copy(existedCopy, v.existedRaw)
	return &FieldView{
		data:         dataCopy,
		bindings:     bindingsCopy,
		rawOverrides: rawCopy,
		existedRaw:   existedCopy,
		builtin:      v.builtin,
		domainKind:   v.domainKind,
	}
}

// Data 返回当前工作视图的深拷贝快照。
func (v *FieldView) Data() map[string]any {
	if v == nil {
		return map[string]any{}
	}
	copied, _ := deepCloneValue(v.data).(map[string]any)
	if copied == nil {
		return map[string]any{}
	}
	return copied
}

// RawOverrides 返回本次视图发生首次写入前被覆盖路径的原值快照。
func (v *FieldView) RawOverrides() map[string]any {
	if v == nil || len(v.rawOverrides) == 0 {
		return nil
	}
	copied, _ := deepCloneValue(v.rawOverrides).(map[string]any)
	return copied
}

// ResolvePath 解析字段键对应的物理路径与解析方法。
func (v *FieldView) ResolvePath(fieldKey string) (path string, method string, bound bool) {
	if v != nil && len(v.bindings) > 0 {
		b, ok := v.bindings[fieldKey]
		if ok {
			m := b.Method
			if m == "" {
				m = "path"
			}
			return normalizeFieldPath(b.Path), m, true
		}
		return "", "", false
	}
	return normalizeFieldPath(fieldKey), "path", true
}

// Get 按 field_bindings 读取字段值，严格区分缺失（exists=false）与显式 null（val=nil, exists=true）。
func (v *FieldView) Get(fieldKey string) (any, bool, error) {
	if v == nil {
		return nil, false, nil
	}
	if len(v.bindings) > 0 {
		b, ok := v.bindings[fieldKey]
		if !ok {
			return nil, false, nil
		}
		if b.Method == "builtin" {
			return v.resolveBuiltin(b.Key)
		}
		val, exists := v.GetPath(b.Path)
		return val, exists, nil
	}
	val, exists := v.GetPath(fieldKey)
	return val, exists, nil
}

// Lookup 适配 RenderTemplate 所需的 lookup 签名，缺失或出错均返回 (nil, false)。
func (v *FieldView) Lookup(fieldKey string) (any, bool) {
	val, exists, err := v.Get(fieldKey)
	if err != nil || !exists {
		return nil, false
	}
	return val, true
}

// Set 按 field_bindings 与 overwrite 规则写入目标字段，并在首次覆写时记录 raw_overrides。
// 当 overwrite=false 时，仅在目标缺失、为 nil 或为空字符串 "" 时写入，不覆写合法的 0 或 false。
func (v *FieldView) Set(fieldKey string, value any, overwrite bool) (changed bool, before any, existedBefore bool, err error) {
	if v == nil {
		return false, nil, false, fmt.Errorf("%w: nil field view", ErrInvalid)
	}
	path := normalizeFieldPath(fieldKey)
	if len(v.bindings) > 0 {
		b, ok := v.bindings[fieldKey]
		if !ok {
			return false, nil, false, fmt.Errorf("%w: field %q is not present in field_bindings", ErrInvalid, fieldKey)
		}
		if b.Method == "builtin" {
			return false, nil, false, fmt.Errorf("%w: builtin field %q is read-only", ErrInvalid, fieldKey)
		}
		if b.Writable != nil && !*b.Writable {
			return false, nil, false, fmt.Errorf("%w: field %q is not writable", ErrInvalid, fieldKey)
		}
		path = normalizeFieldPath(b.Path)
	}
	if isForbiddenWriteTarget(fieldKey, path) {
		return false, nil, false, fmt.Errorf("%w: system field %q (%s) is read-only", ErrInvalid, fieldKey, path)
	}
	before, existedBefore = v.GetPath(path)
	if !overwrite && !isEmptyForNoOverwrite(before, existedBefore) {
		return false, before, existedBefore, nil
	}
	// 记录该路径在被首次覆写前的原始值，避免后续多次改写丢失最初事实。
	if _, recorded := v.existedRaw[path]; !recorded {
		v.existedRaw[path] = existedBefore
		if existedBefore {
			v.rawOverrides[path] = deepCloneValue(before)
		}
	}
	if err := v.SetPath(path, deepCloneValue(value)); err != nil {
		return false, before, existedBefore, err
	}
	return true, before, existedBefore, nil
}

// isEmptyForNoOverwrite 实现规范约束：overwrite=false 仅对缺失/null/"" 生效，绝不覆写 0 或 false。
func isEmptyForNoOverwrite(val any, exists bool) bool {
	if !exists || val == nil {
		return true
	}
	if s, ok := val.(string); ok && s == "" {
		return true
	}
	return false
}

// GetPath 按点分路径读取值，严格区分键缺失与显式 null。
func (v *FieldView) GetPath(rawPath string) (any, bool) {
	if v == nil {
		return nil, false
	}
	p := normalizeFieldPath(rawPath)
	if p == "" {
		return nil, false
	}
	segments := strings.Split(p, ".")
	var cur any = v.data
	for _, seg := range segments {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[seg]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// SetPath 按点分路径写入值，必要时自动创建中间嵌套 map。
func (v *FieldView) SetPath(rawPath string, value any) error {
	if v == nil {
		return fmt.Errorf("%w: nil field view", ErrInvalid)
	}
	p := normalizeFieldPath(rawPath)
	if p == "" {
		return fmt.Errorf("%w: empty field path", ErrInvalid)
	}
	segments := strings.Split(p, ".")
	for _, seg := range segments {
		if seg == "" {
			return fmt.Errorf("%w: invalid empty segment in path %q", ErrInvalid, rawPath)
		}
	}
	if v.data == nil {
		v.data = make(map[string]any)
	}
	cur := v.data
	for i := 0; i < len(segments)-1; i++ {
		seg := segments[i]
		next, exists := cur[seg]
		if !exists || next == nil {
			child := make(map[string]any)
			cur[seg] = child
			cur = child
			continue
		}
		child, ok := next.(map[string]any)
		if !ok {
			return fmt.Errorf("%w: cannot traverse non-object segment %q in path %q", ErrInvalid, seg, rawPath)
		}
		cur = child
	}
	cur[segments[len(segments)-1]] = value
	return nil
}

func (v *FieldView) resolveBuiltin(key string) (any, bool, error) {
	if v.builtin != nil {
		return v.builtin(key, v)
	}
	switch key {
	case "item_id":
		if val, ok := v.GetPath("item_id"); ok {
			return val, true, nil
		}
		if val, ok := v.GetPath("fingerprint"); ok {
			return val, true, nil
		}
		return nil, false, nil
	case "alarm_time":
		if v.domainKind == "alert" {
			if val, ok := v.GetPath("begin_at"); ok {
				return val, true, nil
			}
		}
		if val, ok := v.GetPath("occurred_at"); ok {
			return val, true, nil
		}
		if val, ok := v.GetPath("begin_at"); ok {
			return val, true, nil
		}
		return nil, false, nil
	default:
		if val, ok := v.GetPath(key); ok {
			return val, true, nil
		}
		return nil, false, nil
	}
}

func indexBindings(bindings []FieldBinding) map[string]FieldBinding {
	if len(bindings) == 0 {
		return nil
	}
	out := make(map[string]FieldBinding, len(bindings))
	for _, b := range bindings {
		out[b.Key] = b
	}
	return out
}

func normalizeFieldPath(path string) string {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, "$.")
	return p
}

// ComputeBindingsDigest 对 field_bindings 执行确定性 JSON 编码并计算 "sha256:<hex>" 摘要。
// 保留数组顺序与字段类型，确保 KAC 与 Linkd 计算结果完全一致。
func ComputeBindingsDigest(bindings []FieldBinding) string {
	canonical := make([]map[string]any, 0, len(bindings))
	for _, b := range bindings {
		item := map[string]any{
			"key":    b.Key,
			"path":   b.Path,
			"type":   b.Type,
			"method": b.Method,
		}
		if b.Writable != nil {
			item["writable"] = *b.Writable
		}
		canonical = append(canonical, item)
	}
	raw, _ := marshalCanonicalJSON(canonical)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// marshalCanonicalJSON 按字典序稳定编码 JSON 对象键，不包含多余空白。
func marshalCanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, parsed); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case json.Number:
		buf.WriteString(x.String())
		return nil
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}
}

func decodeJSONObjectMap(obj domain.JSONObject) map[string]any {
	out := make(map[string]any, len(obj))
	for k, raw := range obj {
		var val any
		if err := decodeJSONValue(raw, &val); err == nil {
			out[k] = val
		}
	}
	return out
}

func deepCloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return nil
		}
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = deepCloneValue(val)
		}
		return cp
	case []any:
		if x == nil {
			return nil
		}
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = deepCloneValue(val)
		}
		return cp
	case []string:
		return slices.Clone(x)
	default:
		return v
	}
}

// systemReadOnlyFields 定义禁止 AlertEnrichPolicy 改写的系统身份、生命周期与保留字段黑名单。
var systemReadOnlyFields = map[string]struct{}{
	"bk_tenant_id":         {},
	"tenant_id":            {},
	"event_source_id":      {},
	"event_source_version": {},
	"source":               {},
	"source_id":            {},
	"source_name":          {},
	"source_event_id":      {},
	"source_alert_id":      {},
	"source_raw_data":      {},
	"event_id":             {},
	"alert_id":             {},
	"fingerprint":          {},
	"severity":             {},
	"level":                {},
	"evaluations":          {},
	"status":               {},
	"end_type":             {},
	"end_reason":           {},
	"end_at":               {},
	"begin_at":             {},
	"create_at":            {},
	"update_at":            {},
	"occurred_at":          {},
	"produced_at":          {},
	"received_at":          {},
	"ingested_at":          {},
	"last_occurred_at":     {},
	"revision":             {},
	"shield":               {},
	"merge":                {},
	"admission":            {},
	"policy_tags":          {},
	"related_alert_ids":    {},
	"trigger_event_id":     {},
	"latest_event_id":      {},
	"raw_overrides":        {},
	"enrich_trace":         {},
	"enrich_status":        {},
	"enrich_severity":      {},
	"dimensions":           {},
}

func isForbiddenWriteTarget(fieldKey, normalizedPath string) bool {
	if _, bad := systemReadOnlyFields[fieldKey]; bad {
		return true
	}
	if normalizedPath == "" {
		return false
	}
	if _, bad := systemReadOnlyFields[normalizedPath]; bad {
		return true
	}
	root := normalizedPath
	if idx := strings.IndexByte(normalizedPath, '.'); idx > 0 {
		root = normalizedPath[:idx]
	}
	_, badRoot := systemReadOnlyFields[root]
	return badRoot
}

// pathsOverlap 判断两个点分路径是否完全相同或存在父子嵌套重叠（例如 a 与 a.b）。
func pathsOverlap(a, b string) bool {
	na := normalizeFieldPath(a)
	nb := normalizeFieldPath(b)
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	return strings.HasPrefix(na, nb+".") || strings.HasPrefix(nb, na+".")
}
