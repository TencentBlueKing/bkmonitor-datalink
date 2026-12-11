// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cleaner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"linkd/internal/config"
	"linkd/internal/domain"
)

// RawEventMessage 是传输适配器交给来源 Cleaner 的只读原始告警信封。
type RawEventMessage struct {
	RecordID      string
	BKTenantID    string
	EventSourceID string
	ReceivedAt    time.Time
	Payload       []byte
	Headers       map[string][]byte
}

// EventDraft 是来源 Cleaner 从 payload 中提取的来源事实。
// 来源、Event ID、fingerprint、标准 severity、接收时间和原始 payload
// 由 EventFactory 统一生成或保存。BKTenantID 由 Standard payload 提供，
// EventSource.related_tenant_id 可在 EventFactory 中覆盖它。
type EventDraft struct {
	Fingerprint   *string
	BKTenantID    string
	BKBizID       int64
	SourceName    string
	Title         string
	Content       string
	Object        string
	Evaluations   []domain.EventEvaluation
	Dimensions    domain.DimensionMap
	DimensionInfo string
	Values        domain.EventValues
	SubjectSystem string
	SubjectType   string
	SubjectID     string
	SubjectName   string
	ModelID       string
	ModelInstID   string
	ModelName     string
	StrategyID    string
	StrategyName  string
	ItemID        string
	Item          string
	MetricID      string
	OccurredAt    time.Time
	ProducedAt    time.Time
	SourceEventID string
	SourceAlertID string
	Labels        domain.DimensionMap
	ExtraData     domain.JSONObject
}

// SourceCleaner 把一种来源 payload 确定性投影为 EventDraft。
type SourceCleaner interface {
	Clean(ctx context.Context, message RawEventMessage) (EventDraft, error)
}

type standardSubject struct {
	System string `json:"system"`
	Type   string `json:"type"`
	ID     string `json:"id"`
	Name   string `json:"name"`
}

type standardPayload struct {
	Fingerprint   *string                  `json:"fingerprint"`
	BKTenantID    string                   `json:"bk_tenant_id"`
	BKBizID       int64                    `json:"bk_biz_id"`
	SourceName    string                   `json:"source_name"`
	EventID       string                   `json:"event_id"`
	AlertID       string                   `json:"alert_id"`
	SourceEventID string                   `json:"source_event_id"`
	SourceAlertID string                   `json:"source_alert_id"`
	Title         string                   `json:"title"`
	Content       string                   `json:"content"`
	Object        string                   `json:"object"`
	Evaluations   []domain.EventEvaluation `json:"evaluations"`
	Dimensions    domain.DimensionMap      `json:"dimensions"`
	DimensionInfo string                   `json:"dimension_info"`
	Values        domain.EventValues       `json:"values"`
	Subject       standardSubject          `json:"subject"`
	ModelID       string                   `json:"model_id"`
	ModelInstID   string                   `json:"model_inst_id"`
	ModelName     string                   `json:"model_name"`
	StrategyID    string                   `json:"strategy_id"`
	StrategyName  string                   `json:"strategy_name"`
	ItemID        string                   `json:"item_id"`
	Item          string                   `json:"item"`
	MetricID      string                   `json:"metric_id"`
	OccurredAt    time.Time                `json:"occurred_at"`
	ProducedAt    time.Time                `json:"produced_at"`
	Labels        domain.DimensionMap      `json:"labels"`
	ExtraData     domain.JSONObject        `json:"extra_data"`
}

// StandardCleaner 解析 Linkd 标准事件 payload，并把来源字段投影为 EventDraft。
// 未知字段只由 EventFactory 保存在 SourceRawData 中，不进入 EventDraft。
type StandardCleaner struct{ Rules []config.SourceCleaning }

func (c StandardCleaner) Clean(ctx context.Context, message RawEventMessage) (EventDraft, error) {
	if err := ctx.Err(); err != nil {
		return EventDraft{}, err
	}
	if err := validateJSONObject(message.Payload); err != nil {
		return EventDraft{}, err
	}
	// 显式指纹是输入合同，不能因来源过滤而吞掉非法身份。
	var identity struct {
		Fingerprint json.RawMessage `json:"fingerprint"`
	}
	if err := json.Unmarshal(message.Payload, &identity); err != nil {
		return EventDraft{}, err
	}
	if len(identity.Fingerprint) > 0 {
		var fingerprint string
		if err := json.Unmarshal(identity.Fingerprint, &fingerprint); err != nil || len(fingerprint) == 0 || len(fingerprint) > 128 {
			return EventDraft{}, fmt.Errorf("standard fingerprint must be a non-empty string of at most 128 bytes")
		}
	}
	cleaned, err := c.applyRules(ctx, message)
	if err != nil {
		return EventDraft{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(cleaned))
	var payload standardPayload
	if err := decoder.Decode(&payload); err != nil {
		return EventDraft{}, fmt.Errorf("decode standard payload: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return EventDraft{}, err
	}
	if len(payload.Evaluations) == 0 || len(payload.Evaluations) > domain.MaxEventEvaluations {
		return EventDraft{}, fmt.Errorf("standard evaluations must contain between 1 and %d items", domain.MaxEventEvaluations)
	}
	for _, evaluation := range payload.Evaluations {
		if !evaluation.Action.Valid() {
			return EventDraft{}, fmt.Errorf("standard evaluation action is invalid")
		}
	}
	if err := payload.Dimensions.Validate(); err != nil {
		return EventDraft{}, fmt.Errorf("standard dimensions: %w", err)
	}
	if err := payload.Labels.Validate(); err != nil {
		return EventDraft{}, fmt.Errorf("standard labels: %w", err)
	}
	if err := validateAdditionalDimensions(payload.Dimensions, payload.ExtraData); err != nil {
		return EventDraft{}, err
	}
	sourceEventID := payload.SourceEventID
	if sourceEventID == "" {
		sourceEventID = payload.EventID
	}
	sourceAlertID := payload.SourceAlertID
	if sourceAlertID == "" {
		sourceAlertID = payload.AlertID
	}
	return EventDraft{
		Fingerprint:   payload.Fingerprint,
		BKTenantID:    payload.BKTenantID,
		BKBizID:       payload.BKBizID,
		SourceName:    payload.SourceName,
		Title:         payload.Title,
		Content:       payload.Content,
		Object:        payload.Object,
		Evaluations:   append([]domain.EventEvaluation(nil), payload.Evaluations...),
		Dimensions:    payload.Dimensions.Clone(),
		DimensionInfo: payload.DimensionInfo,
		SubjectSystem: payload.Subject.System,
		SubjectType:   payload.Subject.Type,
		SubjectID:     payload.Subject.ID,
		SubjectName:   payload.Subject.Name,
		ModelID:       payload.ModelID,
		ModelInstID:   payload.ModelInstID,
		ModelName:     payload.ModelName,
		StrategyID:    payload.StrategyID,
		StrategyName:  payload.StrategyName,
		ItemID:        payload.ItemID,
		Item:          payload.Item,
		MetricID:      payload.MetricID,
		OccurredAt:    payload.OccurredAt,
		ProducedAt:    payload.ProducedAt,
		SourceEventID: sourceEventID,
		SourceAlertID: sourceAlertID,
		Labels:        payload.Labels.Clone(),
		ExtraData:     payload.ExtraData.Clone(),
		Values:        payload.Values.Clone(),
	}, nil
}

func validateAdditionalDimensions(dimensions domain.DimensionMap, extraData domain.JSONObject) error {
	raw, exists := extraData["additional_dimensions"]
	if !exists {
		return nil
	}
	if err := validateJSONObject(raw); err != nil {
		return fmt.Errorf("standard extra_data.additional_dimensions: %w", err)
	}
	var additional domain.DimensionMap
	if err := json.Unmarshal(raw, &additional); err != nil {
		return fmt.Errorf("standard extra_data.additional_dimensions: %w", err)
	}
	if err := additional.Validate(); err != nil {
		return fmt.Errorf("standard extra_data.additional_dimensions: %w", err)
	}
	for key := range additional {
		if _, exists := dimensions[key]; exists {
			return fmt.Errorf("standard dimensions and extra_data.additional_dimensions duplicate key %q", key)
		}
	}
	return nil
}

func validateJSONObject(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("decode source JSON: %w", err)
	}
	if token != json.Delim('{') {
		return fmt.Errorf("source payload must be a JSON object")
	}
	if err := validateObjectBody(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("source payload contains trailing JSON data")
		}
		return fmt.Errorf("decode trailing source JSON: %w", err)
	}
	return nil
}

func validateJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		return validateObjectBody(decoder)
	case '[':
		for decoder.More() {
			if err := validateJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim(']') {
			return fmt.Errorf("invalid JSON array closing delimiter")
		}
		return nil
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func validateObjectBody(decoder *json.Decoder) error {
	seen := make(map[string]struct{})
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return fmt.Errorf("JSON object key must be a string")
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("source payload contains duplicate key %q", key)
		}
		seen[key] = struct{}{}
		if err := validateJSONValue(decoder); err != nil {
			return err
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return err
	}
	if closing != json.Delim('}') {
		return fmt.Errorf("invalid JSON object closing delimiter")
	}
	return nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if err == nil {
		return fmt.Errorf("source payload contains trailing JSON data")
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("decode trailing source JSON: %w", err)
	}
	return nil
}

var _ SourceCleaner = StandardCleaner{}
