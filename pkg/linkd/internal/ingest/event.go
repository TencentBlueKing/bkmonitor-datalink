// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"linkd/internal/domain"
)

const (
	maxContentBytes     = 1 << 20
	maxFingerprintBytes = 128
	maxSourceNameBytes  = 256
	maxModelIDBytes     = 128
	maxModelInstIDBytes = 256
	maxSourceIDBytes    = 256
	maxSubjectSysBytes  = 32
	maxSubjectTypeBytes = 128
	maxSubjectIDBytes   = 256
	maxDisplayTextBytes = domain.DisplayTextMaxChars * 4
)

// reservedSystemFields 是由 EventFactory/Lifecycle/Enrich 独占的系统字段，
// 任何外部上报都不得提交这些字段，也不得被收纳进 extra_data。
var reservedSystemFields = map[string]struct{}{
	"event_source_version": {},
	"related_alert_ids":    {},
	"received_at":          {},
	"create_at":            {},
	"source_raw_data":      {},
	"merge_origin":         {},
	"enrich":               {},
	"enrich_status":        {},
	"enriched_at":          {},
	"raw_overrides":        {},
	"enrich_trace":         {},
}

// knownEventFields 是标准告警上报契约中的已定义顶层字段集合。
var knownEventFields = map[string]struct{}{
	"bk_tenant_id":    {},
	"event_source_id": {},
	"event_id":        {},
	"source_event_id": {},
	"alert_id":        {},
	"source_alert_id": {},
	"fingerprint":     {},
	"title":           {},
	"content":         {},
	"severity":        {},
	"action":          {},
	"action_reason":   {},
	"evaluations":     {},
	"occurred_at":     {},
	"produced_at":     {},
	"subject":         {},
	"subject_system":  {},
	"subject_type":    {},
	"subject_id":      {},
	"subject_name":    {},
	"dimensions":      {},
	"labels":          {},
	"values":          {},
	"source_name":     {},
	"bk_biz_id":       {},
	"model_id":        {},
	"model_inst_id":   {},
	"extra_data":      {},
}

// PreparedEvent 表示已通过完整校验、规范化并编码为 Kafka 标准载荷的事件。
type PreparedEvent struct {
	BKTenantID    string
	EventSourceID string
	Fingerprint   string
	SourceEventID string
	SourceAlertID string
	PartitionKey  string
	Payload       []byte
}

type kafkaStandardSubject struct {
	System string `json:"system,omitempty"`
	Type   string `json:"type,omitempty"`
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
}

// kafkaStandardPayload 是推送到 Kafka 的标准事件 JSON 格式，
// 与 internal/cleaner.StandardCleaner 的解码契约保持完全一致。
type kafkaStandardPayload struct {
	BKTenantID  string                   `json:"bk_tenant_id"`
	Fingerprint *string                  `json:"fingerprint,omitempty"`
	EventID     string                   `json:"event_id,omitempty"`
	AlertID     string                   `json:"alert_id,omitempty"`
	Title       string                   `json:"title"`
	Content     string                   `json:"content,omitempty"`
	Evaluations []domain.EventEvaluation `json:"evaluations"`
	Dimensions  domain.DimensionMap      `json:"dimensions,omitempty"`
	Values      domain.EventValues       `json:"values,omitempty"`
	Subject     *kafkaStandardSubject    `json:"subject,omitempty"`
	OccurredAt  *time.Time               `json:"occurred_at,omitempty"`
	ProducedAt  *time.Time               `json:"produced_at,omitempty"`
	Labels      domain.DimensionMap      `json:"labels,omitempty"`
	SourceName  string                   `json:"source_name,omitempty"`
	BKBizID     *int64                   `json:"bk_biz_id,omitempty"`
	ModelID     string                   `json:"model_id,omitempty"`
	ModelInstID string                   `json:"model_inst_id,omitempty"`
	ExtraData   domain.JSONObject        `json:"extra_data,omitempty"`
}

// PrepareEvent 对单条原始 JSON 事件对象执行严格校验、租户一致性检查、
// 扩展字段收纳、标准格式序列化与确定性分区键计算。
func PrepareEvent(
	raw json.RawMessage,
	route SourceRoute,
	requestTenantID string,
	cfg Config,
) (PreparedEvent, error) {
	cfg = cfg.WithDefaults()
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return PreparedEvent{}, fmt.Errorf("event must be a JSON object")
	}
	if err := validateJSONDocument(trimmed); err != nil {
		return PreparedEvent{}, err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return PreparedEvent{}, fmt.Errorf("decode event object: %w", err)
	}

	// 检查系统保留字段，防止外部载荷伪造内部系统状态。
	for key := range fields {
		if _, reserved := reservedSystemFields[key]; reserved {
			return PreparedEvent{}, fmt.Errorf("field %q is reserved and cannot be submitted", key)
		}
	}

	// 校验 event_source_id 一致性（若事件内显式携带）。
	eventSourceID, err := decodeOptionalString(fields, "event_source_id")
	if err != nil {
		return PreparedEvent{}, err
	}
	if eventSourceID != "" && eventSourceID != route.EventSourceID {
		return PreparedEvent{}, fmt.Errorf("event event_source_id %q does not match target %q", eventSourceID, route.EventSourceID)
	}

	// 解析并校验租户隔离边界：来源绑定租户具有最高权威，请求/事件中的显式租户不得与之冲突。
	eventTenantID, err := decodeOptionalString(fields, "bk_tenant_id")
	if err != nil {
		return PreparedEvent{}, err
	}
	tenantID, err := resolveTenantID(route.BKTenantID, requestTenantID, eventTenantID)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析显式 fingerprint（严格遵循 StandardCleaner 契约：若键存在则不得为 null/空串/超长）。
	fingerprintPtr, err := decodeOptionalFingerprint(fields)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析 event_id / source_event_id 与 alert_id / source_alert_id。
	sourceEventID, err := decodeAliasedString(fields, "event_id", "source_event_id", maxSourceIDBytes)
	if err != nil {
		return PreparedEvent{}, err
	}
	sourceAlertID, err := decodeAliasedString(fields, "alert_id", "source_alert_id", maxSourceIDBytes)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 校验 title（必填且不得为空白）与 content。
	title, err := decodeOptionalString(fields, "title")
	if err != nil {
		return PreparedEvent{}, err
	}
	if strings.TrimSpace(title) == "" {
		return PreparedEvent{}, fmt.Errorf("title must not be empty")
	}
	if len(title) > maxDisplayTextBytes {
		return PreparedEvent{}, fmt.Errorf("title length must not exceed %d bytes", maxDisplayTextBytes)
	}

	content, err := decodeOptionalString(fields, "content")
	if err != nil {
		return PreparedEvent{}, err
	}
	if len(content) > maxContentBytes {
		return PreparedEvent{}, fmt.Errorf("content length must not exceed %d bytes", maxContentBytes)
	}

	// 解析 evaluations 或顶层 severity/action/action_reason 简写。
	evaluations, err := decodeEvaluations(fields)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析时间字段（显式提供时必须为合法 RFC3339/RFC3339Nano 且非零）。
	occurredAt, err := decodeOptionalTimestamp(fields, "occurred_at")
	if err != nil {
		return PreparedEvent{}, err
	}
	producedAt, err := decodeOptionalTimestamp(fields, "produced_at")
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析 subject 对象及扁平 subject_* 字段。
	subject, err := decodeSubject(fields)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析 dimensions、labels、values。
	dimensions, err := decodeOptionalDimensionMap(fields, "dimensions")
	if err != nil {
		return PreparedEvent{}, err
	}
	labels, err := decodeOptionalDimensionMap(fields, "labels")
	if err != nil {
		return PreparedEvent{}, err
	}
	values, err := decodeOptionalValues(fields)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析可选标准业务/模型字段。
	sourceName, err := decodeOptionalBoundedString(fields, "source_name", maxSourceNameBytes)
	if err != nil {
		return PreparedEvent{}, err
	}
	bkBizID, err := decodeOptionalNonNegativeInt64(fields, "bk_biz_id")
	if err != nil {
		return PreparedEvent{}, err
	}
	modelID, err := decodeOptionalBoundedString(fields, "model_id", maxModelIDBytes)
	if err != nil {
		return PreparedEvent{}, err
	}
	modelInstID, err := decodeOptionalBoundedString(fields, "model_inst_id", maxModelInstIDBytes)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 解析并规范化 extra_data，按配置收纳顶层非保留自定义扩展字段。
	extraData, err := decodeAndCollectExtraData(fields, dimensions, cfg.CollectTopLevelExtraFields)
	if err != nil {
		return PreparedEvent{}, err
	}

	// 将标准可选业务/模型字段同步镜像到 extra_data（若存在冲突则拒绝），
	// 确保经由现有 StandardCleaner 后这些字段可直接出现在 Event.ExtraData 中。
	if err := mirrorStandardFieldToExtraData(extraData, "source_name", sourceName != "", sourceName); err != nil {
		return PreparedEvent{}, err
	}
	if err := mirrorStandardFieldToExtraData(extraData, "bk_biz_id", bkBizID != nil, derefInt64(bkBizID)); err != nil {
		return PreparedEvent{}, err
	}
	if err := mirrorStandardFieldToExtraData(extraData, "model_id", modelID != "", modelID); err != nil {
		return PreparedEvent{}, err
	}
	if err := mirrorStandardFieldToExtraData(extraData, "model_inst_id", modelInstID != "", modelInstID); err != nil {
		return PreparedEvent{}, err
	}

	if len(extraData) == 0 {
		extraData = nil
	}

	payloadStruct := kafkaStandardPayload{
		BKTenantID:  tenantID,
		Fingerprint: fingerprintPtr,
		EventID:     sourceEventID,
		AlertID:     sourceAlertID,
		Title:       title,
		Content:     content,
		Evaluations: evaluations,
		Dimensions:  dimensions,
		Values:      values,
		Subject:     subject,
		OccurredAt:  occurredAt,
		ProducedAt:  producedAt,
		Labels:      labels,
		SourceName:  sourceName,
		BKBizID:     bkBizID,
		ModelID:     modelID,
		ModelInstID: modelInstID,
		ExtraData:   extraData,
	}

	encoded, err := json.Marshal(payloadStruct)
	if err != nil {
		return PreparedEvent{}, fmt.Errorf("encode standard event payload: %w", err)
	}
	if len(encoded) > cfg.MaxEventBytes {
		return PreparedEvent{}, fmt.Errorf("encoded event payload (%d bytes) exceeds limit (%d bytes)", len(encoded), cfg.MaxEventBytes)
	}

	fingerprint := ""
	if fingerprintPtr != nil {
		fingerprint = *fingerprintPtr
	}
	partitionKey := computePartitionKey(tenantID, route.EventSourceID, fingerprint, sourceAlertID, subject, dimensions, title)

	return PreparedEvent{
		BKTenantID:    tenantID,
		EventSourceID: route.EventSourceID,
		Fingerprint:   fingerprint,
		SourceEventID: sourceEventID,
		SourceAlertID: sourceAlertID,
		PartitionKey:  partitionKey,
		Payload:       encoded,
	}, nil
}

// computePartitionKey 保证同一租户、同一指纹（或同一来源告警身份）的事件始终路由到同一 Kafka 分区。
// 绝不使用当前时间、随机数或进程内序号作为兜底。
func computePartitionKey(
	bkTenantID, eventSourceID, fingerprint, sourceAlertID string,
	subject *kafkaStandardSubject,
	dimensions domain.DimensionMap,
	title string,
) string {
	if fingerprint != "" {
		return bkTenantID + ":" + fingerprint
	}
	if sourceAlertID != "" {
		return bkTenantID + ":" + sourceAlertID
	}
	h := sha256.New()
	writeHashPart(h, bkTenantID)
	writeHashPart(h, eventSourceID)
	if subject != nil {
		writeHashPart(h, subject.System)
		writeHashPart(h, subject.Type)
		writeHashPart(h, subject.ID)
		writeHashPart(h, subject.Name)
	}
	if len(dimensions) > 0 {
		keys := make([]string, 0, len(dimensions))
		for key := range dimensions {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			writeHashPart(h, key)
			raw, _ := dimensions[key].MarshalJSON()
			writeHashPart(h, string(raw))
		}
	}
	writeHashPart(h, title)
	sum := h.Sum(nil)
	return bkTenantID + ":auto:" + hex.EncodeToString(sum[:16])
}

func writeHashPart(w io.Writer, value string) {
	_, _ = fmt.Fprintf(w, "%d:%s;", len(value), value)
}

func resolveTenantID(routeTenant, requestTenant, eventTenant string) (string, error) {
	if requestTenant != "" && eventTenant != "" && requestTenant != eventTenant {
		return "", fmt.Errorf("bk_tenant_id mismatch between request (%q) and event (%q)", requestTenant, eventTenant)
	}
	provided := eventTenant
	if provided == "" {
		provided = requestTenant
	}
	if routeTenant != "" {
		if provided != "" && provided != routeTenant {
			return "", fmt.Errorf("bk_tenant_id %q does not match source tenant %q", provided, routeTenant)
		}
		if err := domain.ValidateIdentityPart("bk_tenant_id", routeTenant, 64); err != nil {
			return "", err
		}
		return routeTenant, nil
	}
	if provided == "" {
		return "", fmt.Errorf("bk_tenant_id is required")
	}
	if err := domain.ValidateIdentityPart("bk_tenant_id", provided, 64); err != nil {
		return "", err
	}
	return provided, nil
}

func decodeOptionalFingerprint(fields map[string]json.RawMessage) (*string, error) {
	raw, exists := fields["fingerprint"]
	if !exists {
		return nil, nil
	}
	if isJSONNull(raw) {
		return nil, fmt.Errorf("fingerprint must be a non-empty string of at most %d bytes", maxFingerprintBytes)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" || len(value) > maxFingerprintBytes {
		return nil, fmt.Errorf("fingerprint must be a non-empty string of at most %d bytes", maxFingerprintBytes)
	}
	return &value, nil
}

func decodeOptionalString(fields map[string]json.RawMessage, name string) (string, error) {
	raw, exists := fields[name]
	if !exists || isJSONNull(raw) {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return value, nil
}

func decodeOptionalBoundedString(fields map[string]json.RawMessage, name string, maxBytes int) (string, error) {
	value, err := decodeOptionalString(fields, name)
	if err != nil {
		return "", err
	}
	if len(value) > maxBytes {
		return "", fmt.Errorf("%s length must not exceed %d bytes", name, maxBytes)
	}
	return value, nil
}

func decodeAliasedString(fields map[string]json.RawMessage, primary, alias string, maxBytes int) (string, error) {
	a, err := decodeOptionalBoundedString(fields, primary, maxBytes)
	if err != nil {
		return "", err
	}
	b, err := decodeOptionalBoundedString(fields, alias, maxBytes)
	if err != nil {
		return "", err
	}
	if a != "" && b != "" && a != b {
		return "", fmt.Errorf("%s and %s have conflicting values", primary, alias)
	}
	if a != "" {
		return a, nil
	}
	return b, nil
}

func decodeEvaluations(fields map[string]json.RawMessage) ([]domain.EventEvaluation, error) {
	topSeverity, err := decodeOptionalString(fields, "severity")
	if err != nil {
		return nil, err
	}
	topAction, err := decodeOptionalString(fields, "action")
	if err != nil {
		return nil, err
	}
	topReason, err := decodeOptionalString(fields, "action_reason")
	if err != nil {
		return nil, err
	}
	hasTopShorthand := topSeverity != "" || topAction != "" || topReason != ""

	rawEvals, hasEvals := fields["evaluations"]
	if hasEvals && !isJSONNull(rawEvals) {
		if hasTopShorthand {
			return nil, fmt.Errorf("cannot specify both evaluations and top-level severity/action")
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(rawEvals, &rawItems); err != nil {
			return nil, fmt.Errorf("evaluations must be a JSON array")
		}
		evaluations := make([]domain.EventEvaluation, 0, len(rawItems))
		for idx, item := range rawItems {
			var evalFields map[string]json.RawMessage
			if err := json.Unmarshal(item, &evalFields); err != nil {
				return nil, fmt.Errorf("evaluations[%d] must be a JSON object", idx)
			}
			for key := range evalFields {
				if key != "severity" && key != "action" && key != "action_reason" {
					return nil, fmt.Errorf("evaluations[%d] contains unknown field %q", idx, key)
				}
			}
			sev, err := decodeOptionalString(evalFields, "severity")
			if err != nil {
				return nil, fmt.Errorf("evaluations[%d]: %w", idx, err)
			}
			act, err := decodeOptionalString(evalFields, "action")
			if err != nil {
				return nil, fmt.Errorf("evaluations[%d]: %w", idx, err)
			}
			reason, err := decodeOptionalString(evalFields, "action_reason")
			if err != nil {
				return nil, fmt.Errorf("evaluations[%d]: %w", idx, err)
			}
			evaluations = append(evaluations, domain.EventEvaluation{
				Severity:     sev,
				Action:       domain.EventAction(act),
				ActionReason: reason,
			})
		}
		if err := domain.ValidateEvaluations(evaluations); err != nil {
			return nil, err
		}
		return evaluations, nil
	}

	if hasTopShorthand {
		evaluations := []domain.EventEvaluation{{
			Severity:     topSeverity,
			Action:       domain.EventAction(topAction),
			ActionReason: topReason,
		}}
		if err := domain.ValidateEvaluations(evaluations); err != nil {
			return nil, err
		}
		return evaluations, nil
	}

	return nil, fmt.Errorf("evaluations or top-level severity and action are required")
}

func decodeOptionalTimestamp(fields map[string]json.RawMessage, name string) (*time.Time, error) {
	raw, exists := fields[name]
	if !exists || isJSONNull(raw) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, fmt.Errorf("%s must be an RFC3339 timestamp string", name)
	}
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%s must not be empty", name)
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || parsed.IsZero() {
		return nil, fmt.Errorf("%s must be a valid RFC3339 timestamp", name)
	}
	utc := parsed.UTC()
	return &utc, nil
}

func decodeSubject(fields map[string]json.RawMessage) (*kafkaStandardSubject, error) {
	var nested kafkaStandardSubject
	if raw, exists := fields["subject"]; exists && !isJSONNull(raw) {
		var subFields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &subFields); err != nil {
			return nil, fmt.Errorf("subject must be a JSON object")
		}
		for key := range subFields {
			if key != "system" && key != "type" && key != "id" && key != "name" {
				return nil, fmt.Errorf("subject contains unknown field %q", key)
			}
		}
		var err error
		if nested.System, err = decodeOptionalString(subFields, "system"); err != nil {
			return nil, fmt.Errorf("subject.%w", err)
		}
		if nested.Type, err = decodeOptionalString(subFields, "type"); err != nil {
			return nil, fmt.Errorf("subject.%w", err)
		}
		if nested.ID, err = decodeOptionalString(subFields, "id"); err != nil {
			return nil, fmt.Errorf("subject.%w", err)
		}
		if nested.Name, err = decodeOptionalString(subFields, "name"); err != nil {
			return nil, fmt.Errorf("subject.%w", err)
		}
	}

	flatSystem, err := decodeOptionalString(fields, "subject_system")
	if err != nil {
		return nil, err
	}
	flatType, err := decodeOptionalString(fields, "subject_type")
	if err != nil {
		return nil, err
	}
	flatID, err := decodeOptionalString(fields, "subject_id")
	if err != nil {
		return nil, err
	}
	flatName, err := decodeOptionalString(fields, "subject_name")
	if err != nil {
		return nil, err
	}

	merged := kafkaStandardSubject{}
	if merged.System, err = mergeStringField("subject_system", nested.System, flatSystem, maxSubjectSysBytes); err != nil {
		return nil, err
	}
	if merged.Type, err = mergeStringField("subject_type", nested.Type, flatType, maxSubjectTypeBytes); err != nil {
		return nil, err
	}
	if merged.ID, err = mergeStringField("subject_id", nested.ID, flatID, maxSubjectIDBytes); err != nil {
		return nil, err
	}
	if merged.Name, err = mergeStringField("subject_name", nested.Name, flatName, maxDisplayTextBytes); err != nil {
		return nil, err
	}
	if merged == (kafkaStandardSubject{}) {
		return nil, nil
	}
	return &merged, nil
}

func mergeStringField(name, nested, flat string, maxBytes int) (string, error) {
	if nested != "" && flat != "" && nested != flat {
		return "", fmt.Errorf("%s conflicts with nested subject field", name)
	}
	value := nested
	if value == "" {
		value = flat
	}
	if len(value) > maxBytes {
		return "", fmt.Errorf("%s length must not exceed %d bytes", name, maxBytes)
	}
	return value, nil
}

func decodeOptionalDimensionMap(fields map[string]json.RawMessage, name string) (domain.DimensionMap, error) {
	raw, exists := fields[name]
	if !exists || isJSONNull(raw) {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%s must be a JSON object", name)
	}
	var m domain.DimensionMap
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

func decodeOptionalValues(fields map[string]json.RawMessage) (domain.EventValues, error) {
	raw, exists := fields["values"]
	if !exists || isJSONNull(raw) {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("values must be a JSON object")
	}
	var values domain.EventValues
	if err := json.Unmarshal(trimmed, &values); err != nil {
		return nil, fmt.Errorf("values: %w", err)
	}
	if err := values.Validate(); err != nil {
		return nil, fmt.Errorf("values: %w", err)
	}
	if len(values) == 0 {
		return nil, nil
	}
	return values, nil
}

func decodeOptionalNonNegativeInt64(fields map[string]json.RawMessage, name string) (*int64, error) {
	raw, exists := fields[name]
	if !exists || isJSONNull(raw) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("%s must be a non-negative integer", name)
	}
	num, ok := token.(json.Number)
	if !ok {
		return nil, fmt.Errorf("%s must be a non-negative integer", name)
	}
	if err := requireDecoderEOF(decoder); err != nil {
		return nil, fmt.Errorf("%s must be a non-negative integer", name)
	}
	parsed, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil || parsed < 0 {
		return nil, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return &parsed, nil
}

func decodeAndCollectExtraData(
	fields map[string]json.RawMessage,
	dimensions domain.DimensionMap,
	collectUnknown bool,
) (domain.JSONObject, error) {
	extra := domain.JSONObject{}
	if raw, exists := fields["extra_data"]; exists && !isJSONNull(raw) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, fmt.Errorf("extra_data must be a JSON object")
		}
		var parsed domain.JSONObject
		if err := json.Unmarshal(trimmed, &parsed); err != nil {
			return nil, fmt.Errorf("extra_data: %w", err)
		}
		normalized, err := parsed.Normalize()
		if err != nil {
			return nil, fmt.Errorf("extra_data: %w", err)
		}
		extra = normalized
	}

	unknownKeys := make([]string, 0)
	for key := range fields {
		if _, known := knownEventFields[key]; !known {
			unknownKeys = append(unknownKeys, key)
		}
	}
	sort.Strings(unknownKeys)

	if len(unknownKeys) > 0 {
		if !collectUnknown {
			return nil, fmt.Errorf("unknown field %q", unknownKeys[0])
		}
		for _, key := range unknownKeys {
			if key == "" {
				return nil, fmt.Errorf("extra_data key must not be empty")
			}
			if _, exists := extra[key]; exists {
				return nil, fmt.Errorf("top-level custom field %q duplicates extra_data key", key)
			}
			extra[key] = append(json.RawMessage(nil), fields[key]...)
		}
		normalized, err := extra.Normalize()
		if err != nil {
			return nil, fmt.Errorf("extra_data: %w", err)
		}
		extra = normalized
	}

	if err := validateAdditionalDimensions(dimensions, extra); err != nil {
		return nil, err
	}
	return extra, nil
}

// validateAdditionalDimensions 复用与 StandardCleaner 一致的规则：
// extra_data.additional_dimensions 必须为合法扁平标量对象，且不能与顶层 dimensions 重名。
func validateAdditionalDimensions(dimensions domain.DimensionMap, extraData domain.JSONObject) error {
	raw, exists := extraData["additional_dimensions"]
	if !exists {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("extra_data.additional_dimensions must be a JSON object")
	}
	var additional domain.DimensionMap
	if err := json.Unmarshal(trimmed, &additional); err != nil {
		return fmt.Errorf("extra_data.additional_dimensions: %w", err)
	}
	if err := additional.Validate(); err != nil {
		return fmt.Errorf("extra_data.additional_dimensions: %w", err)
	}
	for key := range additional {
		if _, duplicate := dimensions[key]; duplicate {
			return fmt.Errorf("dimensions and extra_data.additional_dimensions duplicate key %q", key)
		}
	}
	return nil
}

func mirrorStandardFieldToExtraData(extra domain.JSONObject, key string, present bool, value any) error {
	if !present {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode %s: %w", key, err)
	}
	if existing, exists := extra[key]; exists {
		if !bytes.Equal(existing, encoded) {
			return fmt.Errorf("%s conflicts with extra_data.%s", key, key)
		}
		return nil
	}
	extra[key] = encoded
	return nil
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// validateJSONDocument 严格校验 UTF-8、单值 JSON、无重复对象键与无尾随数据。
func validateJSONDocument(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("request payload must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := validateJSONToken(decoder); err != nil {
		return err
	}
	return requireDecoderEOF(decoder)
}

func validateJSONToken(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("decode JSON: %w", err)
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return fmt.Errorf("decode JSON key: %w", err)
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("JSON object key must be a string")
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("JSON object contains duplicate key %q", key)
			}
			seen[key] = struct{}{}
			if err := validateJSONToken(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("decode JSON object closing delimiter: %w", err)
		}
		if closing != json.Delim('}') {
			return fmt.Errorf("invalid JSON object closing delimiter")
		}
		return nil
	case '[':
		for decoder.More() {
			if err := validateJSONToken(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("decode JSON array closing delimiter: %w", err)
		}
		if closing != json.Delim(']') {
			return fmt.Errorf("invalid JSON array closing delimiter")
		}
		return nil
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func requireDecoderEOF(decoder *json.Decoder) error {
	_, err := decoder.Token()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("payload contains trailing JSON data")
	}
	return fmt.Errorf("decode trailing JSON data: %w", err)
}
