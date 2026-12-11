// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
)

var _ store.V2Store = (*Repository)(nil)

// SearchEventsV2 按 Linkd 2.0 检索语义过滤并按 occurred_at DESC, event_id DESC 分页返回 Event。
func (r *Repository) SearchEventsV2(ctx context.Context, query store.EventSearchV2Query) (store.EventSearchV2Result, error) {
	if err := contextError(ctx); err != nil {
		return store.EventSearchV2Result{}, err
	}
	q, err := query.Normalize()
	if err != nil {
		return store.EventSearchV2Result{}, err
	}
	var cursor store.V2SearchAfterCursor
	if q.SearchAfter != "" {
		cursor, err = store.DecodeV2SearchAfterCursor(q.SearchAfter, store.CursorKindEventsV2, q.BKTenantID)
		if err != nil {
			return store.EventSearchV2Result{}, err
		}
	}

	r.mu.RLock()
	matched := make([]eventEntry, 0)
	for key, entry := range r.events {
		if key.tenantID != q.BKTenantID {
			continue
		}
		if matchEventV2(entry, q) {
			matched = append(matched, entry)
		}
	}
	r.mu.RUnlock()

	sort.Slice(matched, func(i, j int) bool {
		left, right := matched[i].event, matched[j].event
		if left.OccurredAt.Equal(right.OccurredAt) {
			return left.EventID > right.EventID
		}
		return left.OccurredAt.After(right.OccurredAt)
	})

	start := 0
	if q.SearchAfter != "" {
		start = sort.Search(len(matched), func(i int) bool {
			ev := matched[i].event
			ts := ev.OccurredAt.UnixNano()
			return ts < cursor.TimeNS || (ts == cursor.TimeNS && ev.EventID < cursor.ID)
		})
	}
	end := min(start+q.Limit, len(matched))
	result := store.EventSearchV2Result{Items: make([]store.StoredEvent, 0, end-start)}
	for _, entry := range matched[start:end] {
		result.Items = append(result.Items, cloneStoredEvent(entry))
	}
	if end < len(matched) {
		last := matched[end-1].event
		result.NextSearchAfter, err = store.EncodeV2SearchAfterCursor(store.V2SearchAfterCursor{
			Kind:     store.CursorKindEventsV2,
			TenantID: q.BKTenantID,
			TimeNS:   last.OccurredAt.UnixNano(),
			ID:       last.EventID,
		})
		if err != nil {
			return store.EventSearchV2Result{}, err
		}
	}
	return result, nil
}

// SearchAlertsV2 按 Linkd 2.0 三维状态与扩展字段过滤，按 begin_at DESC, alert_id DESC 分页返回 Alert。
func (r *Repository) SearchAlertsV2(ctx context.Context, query store.AlertSearchV2Query) (store.AlertSearchV2Result, error) {
	if err := contextError(ctx); err != nil {
		return store.AlertSearchV2Result{}, err
	}
	q, err := query.Normalize()
	if err != nil {
		return store.AlertSearchV2Result{}, err
	}
	var cursor store.V2SearchAfterCursor
	if q.SearchAfter != "" {
		cursor, err = store.DecodeV2SearchAfterCursor(q.SearchAfter, store.CursorKindAlertsV2, q.BKTenantID)
		if err != nil {
			return store.AlertSearchV2Result{}, err
		}
	}

	r.mu.RLock()
	matched := make([]alertEntry, 0)
	for key, entry := range r.alerts {
		if key.tenantID != q.BKTenantID {
			continue
		}
		if matchAlertV2(entry.alert, q) {
			matched = append(matched, entry)
		}
	}
	r.mu.RUnlock()

	sort.Slice(matched, func(i, j int) bool {
		left, right := matched[i].alert, matched[j].alert
		if left.BeginAt.Equal(right.BeginAt) {
			return left.AlertID > right.AlertID
		}
		return left.BeginAt.After(right.BeginAt)
	})

	start := 0
	if q.SearchAfter != "" {
		start = sort.Search(len(matched), func(i int) bool {
			al := matched[i].alert
			ts := al.BeginAt.UnixNano()
			return ts < cursor.TimeNS || (ts == cursor.TimeNS && al.AlertID < cursor.ID)
		})
	}
	end := min(start+q.Limit, len(matched))
	result := store.AlertSearchV2Result{Items: make([]store.StoredAlert, 0, end-start)}
	for _, entry := range matched[start:end] {
		result.Items = append(result.Items, cloneStoredAlert(entry))
	}
	if end < len(matched) {
		last := matched[end-1].alert
		result.NextSearchAfter, err = store.EncodeV2SearchAfterCursor(store.V2SearchAfterCursor{
			Kind:     store.CursorKindAlertsV2,
			TenantID: q.BKTenantID,
			TimeNS:   last.BeginAt.UnixNano(),
			ID:       last.AlertID,
		})
		if err != nil {
			return store.AlertSearchV2Result{}, err
		}
	}
	return result, nil
}

// UpdateAlertDisposal 按字段所有权仅更新 Alert.disposal 与 update_at，不修改任何 Lifecycle 字段。
func (r *Repository) UpdateAlertDisposal(ctx context.Context, bkTenantID, alertID string, disposal domain.AlertDisposal) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateIdentity(bkTenantID, "alert_id", alertID); err != nil {
		return err
	}
	prepared, err := store.PrepareAlertDisposal(disposal, time.Now())
	if err != nil {
		return err
	}
	key := objectKey{tenantID: bkTenantID, objectID: alertID}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.alerts[key]
	if !ok {
		return fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
	}
	updated := entry.alert.Clone()
	updated.Disposal = prepared.Clone()
	if prepared.UpdatedAt.After(updated.UpdateAt) {
		updated.UpdateAt = prepared.UpdatedAt
	}
	r.alerts[key] = alertEntry{alert: updated, version: r.newVersionLocked()}
	return nil
}

// UpdateEventEnrichAndProcess 使用 CAS 合并写入丰富覆写后的本体字段、raw_overrides、enrich_trace、related_alert_ids 与 processing。
func (r *Repository) UpdateEventEnrichAndProcess(
	ctx context.Context,
	event domain.Event,
	processing store.EventProcessing,
	expected store.VersionToken,
) (store.StoredEvent, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredEvent{}, err
	}
	if err := validateIdentity(event.BKTenantID, "event_id", event.EventID); err != nil {
		return store.StoredEvent{}, err
	}
	if expected.IsZero() {
		return store.StoredEvent{}, fmt.Errorf("%w: expected event version must not be empty", store.ErrInvalidArgument)
	}
	key := objectKey{tenantID: event.BKTenantID, objectID: event.EventID}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.events[key]
	if !ok {
		return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrNotFound, event.EventID)
	}
	if entry.version != expected {
		return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrVersionConflict, event.EventID)
	}
	updatedEvent, updatedProc, err := store.PrepareEventEnrichAndProcess(cloneStoredEvent(entry), event, processing)
	if err != nil {
		return store.StoredEvent{}, err
	}
	next := eventEntry{
		event:      updatedEvent.Clone(),
		processing: updatedProc.Clone(),
		version:    r.newVersionLocked(),
	}
	r.events[key] = next
	return cloneStoredEvent(next), nil
}

func matchEventV2(entry eventEntry, q store.EventSearchV2Query) bool {
	ev := entry.event
	if q.BKBizID != nil && ev.BKBizID != *q.BKBizID {
		return false
	}
	if len(q.EventSourceIDs) > 0 && !slices.Contains(q.EventSourceIDs, ev.EventSourceID) {
		return false
	}
	if len(q.Severities) > 0 && !slices.Contains(q.Severities, ev.Severity) {
		return false
	}
	if len(q.Actions) > 0 && !slices.Contains(q.Actions, ev.Action) {
		return false
	}
	if len(q.ProcessingStates) > 0 && !slices.Contains(q.ProcessingStates, entry.processing.State) {
		return false
	}
	if len(q.RelatedAlertIDs) > 0 && !hasAnyOverlap(ev.RelatedAlertIDs, q.RelatedAlertIDs) {
		return false
	}
	if q.Fingerprint != "" && ev.Fingerprint != q.Fingerprint {
		return false
	}
	if !inTimeRange(ev.OccurredAt, q.OccurredFrom, q.OccurredTo) {
		return false
	}
	if !inTimeRange(ev.ReceivedAt, q.ReceivedFrom, q.ReceivedTo) {
		return false
	}
	if !matchTextQuery(q.Query, q.PhraseMatch,
		ev.Title, ev.Content, ev.Object, ev.SubjectName, ev.ModelName,
		ev.StrategyName, ev.Item, ev.MetricID, ev.DimensionInfo,
	) {
		return false
	}
	if !matchJSONObjectFilters(ev.ExtraData, q.ExtraDataFilters) {
		return false
	}
	if !matchDimensionMapFilters(ev.Dimensions, q.DimensionFilters) {
		return false
	}
	if !matchDimensionMapFilters(ev.Labels, q.LabelFilters) {
		return false
	}
	return true
}

func matchAlertV2(al domain.Alert, q store.AlertSearchV2Query) bool {
	if q.BKBizID != nil && al.BKBizID != *q.BKBizID {
		return false
	}
	if len(q.EventSourceIDs) > 0 && !slices.Contains(q.EventSourceIDs, al.EventSourceID) {
		return false
	}
	if len(q.Severities) > 0 && !slices.Contains(q.Severities, al.Severity) {
		return false
	}
	if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, al.Status) {
		return false
	}
	if len(q.ResponseStates) > 0 && !slices.Contains(q.ResponseStates, al.ResponseState) {
		return false
	}
	if len(q.DisposalStatuses) > 0 {
		if al.Disposal == nil || !slices.Contains(q.DisposalStatuses, al.Disposal.Status) {
			return false
		}
	}
	if len(q.Assignees) > 0 {
		if al.Disposal == nil || !hasAnyOverlap(al.Disposal.Assignees, q.Assignees) {
			return false
		}
	}
	if len(q.PolicyTags) > 0 && !matchAlertPolicyTags(al, q.PolicyTags) {
		return false
	}
	if q.ModelID != "" && al.ModelID != q.ModelID {
		return false
	}
	if q.ModelInstID != "" && al.ModelInstID != q.ModelInstID {
		return false
	}
	if q.StrategyID != "" && al.StrategyID != q.StrategyID {
		return false
	}
	if q.Fingerprint != "" && al.Fingerprint != q.Fingerprint {
		return false
	}
	if !inTimeRange(al.BeginAt, q.BeginFrom, q.BeginTo) {
		return false
	}
	if !inTimeRange(al.UpdateAt, q.UpdateFrom, q.UpdateTo) {
		return false
	}
	if !matchTextQuery(q.Query, q.PhraseMatch,
		al.Title, al.Content, al.Object, al.SubjectName, al.ModelName,
		al.StrategyName, al.Item, al.MetricID, al.DimensionInfo, al.EndReason, al.Shield.Reason,
	) {
		return false
	}
	if !matchJSONObjectFilters(al.ExtraData, q.ExtraDataFilters) {
		return false
	}
	if !matchDimensionMapFilters(al.Dimensions, q.DimensionFilters) {
		return false
	}
	if !matchDimensionMapFilters(al.Labels, q.LabelFilters) {
		return false
	}
	return true
}

func matchAlertPolicyTags(al domain.Alert, wanted []string) bool {
	if hasAnyOverlap(al.PolicyTagKeys, wanted) {
		return true
	}
	for _, id := range al.PolicyTags {
		if slices.Contains(wanted, strconv.FormatInt(id, 10)) {
			return true
		}
	}
	return false
}

func hasAnyOverlap(values, wanted []string) bool {
	for _, value := range values {
		if slices.Contains(wanted, value) {
			return true
		}
	}
	return false
}

func inTimeRange(value time.Time, from, to *time.Time) bool {
	if from != nil && value.Before(*from) {
		return false
	}
	if to != nil && value.After(*to) {
		return false
	}
	return true
}

func matchTextQuery(query string, phrase bool, fields ...string) bool {
	if query == "" {
		return true
	}
	lowered := make([]string, len(fields))
	for i, field := range fields {
		lowered[i] = strings.ToLower(field)
	}
	containsInAny := func(needle string) bool {
		needle = strings.ToLower(needle)
		for _, field := range lowered {
			if strings.Contains(field, needle) {
				return true
			}
		}
		return false
	}
	if phrase {
		return containsInAny(query)
	}
	for _, token := range strings.Fields(query) {
		if !containsInAny(token) {
			return false
		}
	}
	return true
}

func matchDimensionMapFilters(m domain.DimensionMap, filters map[string][]string) bool {
	for key, wanted := range filters {
		scalar, ok := m[key]
		if !ok {
			return false
		}
		str := scalarToString(scalar)
		if !slices.Contains(wanted, str) {
			return false
		}
	}
	return true
}

func scalarToString(s domain.Scalar) string {
	switch s.Kind() {
	case domain.ScalarKindString:
		v, _ := s.StringValue()
		return v
	case domain.ScalarKindBool:
		v, _ := s.BoolValue()
		return strconv.FormatBool(v)
	case domain.ScalarKindNumber:
		v, _ := s.NumberValue()
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return ""
	}
}

func matchJSONObjectFilters(obj domain.JSONObject, filters map[string][]string) bool {
	for path, wanted := range filters {
		parts := strings.Split(path, ".")
		raw, ok := obj[parts[0]]
		if !ok {
			return false
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return false
		}
		target, found := lookupNestedAny(value, parts[1:])
		if !found || !matchFlattenedValue(target, wanted) {
			return false
		}
	}
	return true
}

func lookupNestedAny(current any, parts []string) (any, bool) {
	if len(parts) == 0 {
		return current, true
	}
	asMap, ok := current.(map[string]any)
	if !ok {
		return nil, false
	}
	next, exists := asMap[parts[0]]
	if !exists {
		return nil, false
	}
	return lookupNestedAny(next, parts[1:])
}

func matchFlattenedValue(value any, wanted []string) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return slices.Contains(wanted, v)
	case bool:
		return slices.Contains(wanted, strconv.FormatBool(v))
	case json.Number:
		return slices.Contains(wanted, v.String())
	case float64:
		return slices.Contains(wanted, strconv.FormatFloat(v, 'f', -1, 64))
	case []any:
		for _, elem := range v {
			if matchFlattenedValue(elem, wanted) {
				return true
			}
		}
		return false
	default:
		return false
	}
}
