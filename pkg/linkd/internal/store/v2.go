// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"linkd/internal/domain"
)

const (
	// CursorKindEventsV2 标识 SearchEventsV2 的游标类型。
	CursorKindEventsV2 = "events_v2"
	// CursorKindAlertsV2 标识 SearchAlertsV2 的游标类型。
	CursorKindAlertsV2 = "alerts_v2"
)

// V2Store 定义 Linkd 2.0 面向检索与字段所有权并发写入的扩展仓储接口。
// 保持为独立接口，避免破坏既有轻量 mock；Memory 与 Elasticsearch Repository 均完整实现本接口。
type V2Store interface {
	// SearchEventsV2 按租户、业务、时间范围、全文/短语、扩展字段、处理状态与关联告警分页直查 Event。
	SearchEventsV2(ctx context.Context, query EventSearchV2Query) (EventSearchV2Result, error)
	// SearchAlertsV2 按三维状态（status / response_state / disposal.status）、负责人、策略标签、全文/短语与扩展字段分页直查 Alert。
	SearchAlertsV2(ctx context.Context, query AlertSearchV2Query) (AlertSearchV2Result, error)
	// UpdateAlertDisposal 按字段所有权仅更新 Alert.disposal 与 update_at，绝不覆写 Lifecycle 字段。
	UpdateAlertDisposal(ctx context.Context, bkTenantID, alertID string, disposal domain.AlertDisposal) error
	// UpdateEventEnrichAndProcess 使用单次 CAS 合并写入丰富覆写后的本体字段、raw_overrides、enrich_trace、related_alert_ids 与 processing。
	// 支持正常合并终态提交与异常兜底的 Enrich 冻结（processing.state 保持 unprocessed）。
	UpdateEventEnrichAndProcess(ctx context.Context, event domain.Event, processing EventProcessing, expected VersionToken) (StoredEvent, error)
}

// EventSearchV2Query 定义 Linkd 2.0 面向直查的 Event 检索条件，按 occurred_at DESC, event_id DESC 稳定排序。
type EventSearchV2Query struct {
	BKTenantID       string                     `json:"bk_tenant_id"`
	BKBizID          *int64                     `json:"bk_biz_id,omitempty"`
	EventSourceIDs   []string                   `json:"event_source_ids,omitempty"`
	Severities       []string                   `json:"severities,omitempty"`
	Actions          []domain.EventAction       `json:"actions,omitempty"`
	ProcessingStates []domain.EventProcessState `json:"processing_states,omitempty"`
	RelatedAlertIDs  []string                   `json:"related_alert_ids,omitempty"`
	Fingerprint      string                     `json:"fingerprint,omitempty"`
	OccurredFrom     *time.Time                 `json:"occurred_from,omitempty"`
	OccurredTo       *time.Time                 `json:"occurred_to,omitempty"`
	ReceivedFrom     *time.Time                 `json:"received_from,omitempty"`
	ReceivedTo       *time.Time                 `json:"received_to,omitempty"`
	// Query 为全文或短语检索串，匹配 title/content/object/subject_name/model_name/strategy_name/item/metric_id/dimension_info。
	Query string `json:"query,omitempty"`
	// PhraseMatch 为 true 时执行整段短语匹配；为 false 时按空白切词做全词项短语交集匹配。
	PhraseMatch bool `json:"phrase_match,omitempty"`
	// ExtraDataFilters 按 extra_data.<key> 精确或值集合筛选（对应 ES flattened 字段）。
	ExtraDataFilters map[string][]string `json:"extra_data_filters,omitempty"`
	// DimensionFilters 按 dimensions.<key> 筛选。
	DimensionFilters map[string][]string `json:"dimension_filters,omitempty"`
	// LabelFilters 按 labels.<key> 筛选。
	LabelFilters map[string][]string `json:"label_filters,omitempty"`
	// SearchAfter 为上一页返回的稳定游标。
	SearchAfter string `json:"search_after,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

// EventSearchV2Result 返回 Event 2.0 检索结果与下一页 search_after 游标。
type EventSearchV2Result struct {
	Items           []StoredEvent `json:"items"`
	NextSearchAfter string        `json:"next_search_after,omitempty"`
}

// AlertSearchV2Query 定义 Linkd 2.0 面向告警中心直查的 Alert 检索条件，按 begin_at DESC, alert_id DESC 稳定排序。
type AlertSearchV2Query struct {
	BKTenantID       string                       `json:"bk_tenant_id"`
	BKBizID          *int64                       `json:"bk_biz_id,omitempty"`
	EventSourceIDs   []string                     `json:"event_source_ids,omitempty"`
	Severities       []string                     `json:"severities,omitempty"`
	Statuses         []domain.AlertStatus         `json:"statuses,omitempty"`
	ResponseStates   []domain.AlertResponseState  `json:"response_states,omitempty"`
	DisposalStatuses []domain.AlertDisposalStatus `json:"disposal_statuses,omitempty"`
	Assignees        []string                     `json:"assignees,omitempty"`
	PolicyTags       []string                     `json:"policy_tags,omitempty"`
	ModelID          string                       `json:"model_id,omitempty"`
	ModelInstID      string                       `json:"model_inst_id,omitempty"`
	StrategyID       string                       `json:"strategy_id,omitempty"`
	Fingerprint      string                       `json:"fingerprint,omitempty"`
	BeginFrom        *time.Time                   `json:"begin_from,omitempty"`
	BeginTo          *time.Time                   `json:"begin_to,omitempty"`
	UpdateFrom       *time.Time                   `json:"update_from,omitempty"`
	UpdateTo         *time.Time                   `json:"update_to,omitempty"`
	// Query 为全文或短语检索串，匹配 title/content/object/subject_name/model_name/strategy_name/item/metric_id/dimension_info/end_reason/shield.reason。
	Query            string              `json:"query,omitempty"`
	PhraseMatch      bool                `json:"phrase_match,omitempty"`
	ExtraDataFilters map[string][]string `json:"extra_data_filters,omitempty"`
	DimensionFilters map[string][]string `json:"dimension_filters,omitempty"`
	LabelFilters     map[string][]string `json:"label_filters,omitempty"`
	SearchAfter      string              `json:"search_after,omitempty"`
	Limit            int                 `json:"limit,omitempty"`
}

// AlertSearchV2Result 返回 Alert 2.0 检索结果与下一页 search_after 游标。
type AlertSearchV2Result struct {
	Items           []StoredAlert `json:"items"`
	NextSearchAfter string        `json:"next_search_after,omitempty"`
}

// V2SearchAfterCursor 是 SearchEventsV2 / SearchAlertsV2 在各后端间共用的稳定分页游标载体。
type V2SearchAfterCursor struct {
	Kind     string            `json:"k"`
	TenantID string            `json:"t"`
	TimeNS   int64             `json:"ts"`
	ID       string            `json:"id"`
	Sort     []json.RawMessage `json:"s,omitempty"`
}

// EncodeV2SearchAfterCursor 编码 V2 稳定分页游标。
func EncodeV2SearchAfterCursor(cursor V2SearchAfterCursor) (string, error) {
	if cursor.Kind == "" || cursor.TenantID == "" || cursor.ID == "" {
		return "", fmt.Errorf("%w: incomplete search_after cursor", ErrInvalidCursor)
	}
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode search_after cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// DecodeV2SearchAfterCursor 解码并核对 V2 分页游标的种类与租户作用域，防止跨租户复用游标。
func DecodeV2SearchAfterCursor(encoded, expectedKind, expectedTenant string) (V2SearchAfterCursor, error) {
	if encoded == "" {
		return V2SearchAfterCursor{}, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return V2SearchAfterCursor{}, fmt.Errorf("%w: decode search_after cursor: %w", ErrInvalidCursor, err)
	}
	var cursor V2SearchAfterCursor
	if err := json.Unmarshal(data, &cursor); err != nil {
		return V2SearchAfterCursor{}, fmt.Errorf("%w: unmarshal search_after cursor: %w", ErrInvalidCursor, err)
	}
	if cursor.Kind != expectedKind || cursor.TenantID != expectedTenant || cursor.ID == "" {
		return V2SearchAfterCursor{}, fmt.Errorf("%w: search_after cursor scope mismatch", ErrInvalidCursor)
	}
	return cursor, nil
}

// Normalize 校验并规范化 EventSearchV2Query，补全默认分页上限并统一时间为 UTC。
func (q EventSearchV2Query) Normalize() (EventSearchV2Query, error) {
	if err := domain.ValidateIdentityPart("bk_tenant_id", q.BKTenantID, 64); err != nil {
		return EventSearchV2Query{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if q.BKBizID != nil && *q.BKBizID < 0 {
		return EventSearchV2Query{}, fmt.Errorf("%w: bk_biz_id must not be negative", ErrInvalidArgument)
	}
	if q.Limit < 0 || q.Limit > MaxPageSize {
		return EventSearchV2Query{}, fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidArgument, MaxPageSize)
	}
	if q.Limit == 0 {
		q.Limit = DefaultPageSize
	}
	q.OccurredFrom, q.OccurredTo = normalizeTimeRangePtr(q.OccurredFrom, q.OccurredTo)
	if q.OccurredFrom != nil && q.OccurredTo != nil && q.OccurredTo.Before(*q.OccurredFrom) {
		return EventSearchV2Query{}, fmt.Errorf("%w: occurred_to must not precede occurred_from", ErrInvalidArgument)
	}
	q.ReceivedFrom, q.ReceivedTo = normalizeTimeRangePtr(q.ReceivedFrom, q.ReceivedTo)
	if q.ReceivedFrom != nil && q.ReceivedTo != nil && q.ReceivedTo.Before(*q.ReceivedFrom) {
		return EventSearchV2Query{}, fmt.Errorf("%w: received_to must not precede received_from", ErrInvalidArgument)
	}
	for _, action := range q.Actions {
		if !action.Valid() {
			return EventSearchV2Query{}, fmt.Errorf("%w: invalid action %q", ErrInvalidArgument, action)
		}
	}
	for _, state := range q.ProcessingStates {
		if !state.Valid() {
			return EventSearchV2Query{}, fmt.Errorf("%w: invalid processing state %q", ErrInvalidArgument, state)
		}
	}
	if err := validateMapFilters("extra_data_filters", q.ExtraDataFilters); err != nil {
		return EventSearchV2Query{}, err
	}
	if err := validateMapFilters("dimension_filters", q.DimensionFilters); err != nil {
		return EventSearchV2Query{}, err
	}
	if err := validateMapFilters("label_filters", q.LabelFilters); err != nil {
		return EventSearchV2Query{}, err
	}
	q.Query = strings.TrimSpace(q.Query)
	return q, nil
}

// Normalize 校验并规范化 AlertSearchV2Query，补全默认分页上限并统一时间为 UTC。
func (q AlertSearchV2Query) Normalize() (AlertSearchV2Query, error) {
	if err := domain.ValidateIdentityPart("bk_tenant_id", q.BKTenantID, 64); err != nil {
		return AlertSearchV2Query{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if q.BKBizID != nil && *q.BKBizID < 0 {
		return AlertSearchV2Query{}, fmt.Errorf("%w: bk_biz_id must not be negative", ErrInvalidArgument)
	}
	if q.Limit < 0 || q.Limit > MaxPageSize {
		return AlertSearchV2Query{}, fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidArgument, MaxPageSize)
	}
	if q.Limit == 0 {
		q.Limit = DefaultPageSize
	}
	q.BeginFrom, q.BeginTo = normalizeTimeRangePtr(q.BeginFrom, q.BeginTo)
	if q.BeginFrom != nil && q.BeginTo != nil && q.BeginTo.Before(*q.BeginFrom) {
		return AlertSearchV2Query{}, fmt.Errorf("%w: begin_to must not precede begin_from", ErrInvalidArgument)
	}
	q.UpdateFrom, q.UpdateTo = normalizeTimeRangePtr(q.UpdateFrom, q.UpdateTo)
	if q.UpdateFrom != nil && q.UpdateTo != nil && q.UpdateTo.Before(*q.UpdateFrom) {
		return AlertSearchV2Query{}, fmt.Errorf("%w: update_to must not precede update_from", ErrInvalidArgument)
	}
	for _, status := range q.Statuses {
		if !status.Valid() {
			return AlertSearchV2Query{}, fmt.Errorf("%w: invalid alert status %q", ErrInvalidArgument, status)
		}
	}
	for _, state := range q.ResponseStates {
		if !state.Valid() {
			return AlertSearchV2Query{}, fmt.Errorf("%w: invalid response_state %q", ErrInvalidArgument, state)
		}
	}
	for _, status := range q.DisposalStatuses {
		if !status.Valid() {
			return AlertSearchV2Query{}, fmt.Errorf("%w: invalid disposal status %q", ErrInvalidArgument, status)
		}
	}
	if err := validateMapFilters("extra_data_filters", q.ExtraDataFilters); err != nil {
		return AlertSearchV2Query{}, err
	}
	if err := validateMapFilters("dimension_filters", q.DimensionFilters); err != nil {
		return AlertSearchV2Query{}, err
	}
	if err := validateMapFilters("label_filters", q.LabelFilters); err != nil {
		return AlertSearchV2Query{}, err
	}
	q.Query = strings.TrimSpace(q.Query)
	return q, nil
}

func normalizeTimeRangePtr(from, to *time.Time) (*time.Time, *time.Time) {
	var normFrom, normTo *time.Time
	if from != nil && !from.IsZero() {
		v := from.Round(0).UTC()
		normFrom = &v
	}
	if to != nil && !to.IsZero() {
		v := to.Round(0).UTC()
		normTo = &v
	}
	return normFrom, normTo
}

func validateMapFilters(name string, filters map[string][]string) error {
	for key, values := range filters {
		if key == "" || len(key) > 256 || strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") || strings.Contains(key, "..") {
			return fmt.Errorf("%w: %s contains invalid key %q", ErrInvalidArgument, name, key)
		}
		if len(values) == 0 {
			return fmt.Errorf("%w: %s[%q] must not be empty", ErrInvalidArgument, name, key)
		}
	}
	return nil
}

// PrepareEventEnrichAndProcess 统一校验 Linkd 2.0 合并写（Enrich 覆盖本体 + processing 推进）的领域与仓储不变量。
// 必须在后端的单对象 CAS 边界内调用。
func PrepareEventEnrichAndProcess(current StoredEvent, event domain.Event, processing EventProcessing) (domain.Event, EventProcessing, error) {
	if current.Processing.State != domain.EventProcessStateUnprocessed {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: event %q is already terminal (%s)", ErrInvalidTransition, current.Event.EventID, current.Processing.State)
	}
	normalizedEvent, err := event.Normalize()
	if err != nil {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: normalize event: %w", ErrInvalidArgument, err)
	}
	normalizedProc, err := processing.Normalize()
	if err != nil {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if err := domain.ValidateEventEnrichAndProcessTransition(current.Event, normalizedEvent); err != nil {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: %w", ErrInvalidTransition, err)
	}
	if err := ValidatePolicyDecision(normalizedEvent, nil, normalizedProc.PolicyDecision); err != nil {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if normalizedProc.State == domain.EventProcessStateAccepted && len(normalizedEvent.RelatedAlertIDs) == 0 {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: accepted event requires related_alert_ids", ErrInvalidArgument)
	}
	if normalizedProc.State != domain.EventProcessStateAccepted && normalizedProc.State != domain.EventProcessStateSuppressed && len(normalizedEvent.RelatedAlertIDs) > 0 {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: only accepted or suppressed event may contain related_alert_ids", ErrInvalidArgument)
	}
	// 防止空写：若仍处于 unprocessed 状态，本次合并写必须至少冻结 Enrich 结果（非 pending）。
	if normalizedProc.State == domain.EventProcessStateUnprocessed && normalizedEvent.EnrichStatus == domain.EnrichStatusPending {
		return domain.Event{}, EventProcessing{}, fmt.Errorf("%w: unprocessed merge write must freeze completed enrichment", ErrInvalidTransition)
	}
	return normalizedEvent, normalizedProc, nil
}

// PrepareAlertDisposal 校验并规范化由 handle 进程写回的 AlertDisposal，补齐默认更新时间。
func PrepareAlertDisposal(disposal domain.AlertDisposal, now time.Time) (domain.AlertDisposal, error) {
	normalized, err := disposal.Normalize()
	if err != nil {
		return domain.AlertDisposal{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if normalized.UpdatedAt.IsZero() {
		normalized.UpdatedAt = now.Round(0).UTC()
	}
	return *normalized, nil
}

// SortedFilterKeys 返回稳定排序后的过滤键列表，保证生成的查询体确定性。
func SortedFilterKeys(filters map[string][]string) []string {
	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
