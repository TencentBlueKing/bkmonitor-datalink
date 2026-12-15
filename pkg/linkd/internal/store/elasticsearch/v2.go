// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
)

const disposalUpdateMaxAttempts = 3

var (
	eventV2SearchTextFields = []string{
		"title", "content", "object", "subject_name", "model_name",
		"strategy_name", "item", "metric_id", "dimension_info",
	}
	alertV2SearchTextFields = []string{
		"title", "content", "object", "subject_name", "model_name",
		"strategy_name", "item", "metric_id", "dimension_info", "end_reason", "shield.reason",
	}
)

var _ store.V2Store = (*Repository)(nil)

// SearchEventsV2 按 Linkd 2.0 面向直查的 Schema v4 索引检索 Event，按 occurred_at DESC, event_id DESC 分页。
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
		if len(cursor.Sort) != 2 {
			return store.EventSearchV2Result{}, fmt.Errorf("%w: event search_after requires 2 sort values", store.ErrInvalidCursor)
		}
	}
	targets, err := r.eventSearchV2Targets(ctx, q)
	if err != nil {
		return store.EventSearchV2Result{}, err
	}
	if len(targets) == 0 {
		return store.EventSearchV2Result{Items: []store.StoredEvent{}}, nil
	}

	filters := []any{
		map[string]any{"term": map[string]any{"bk_tenant_id": q.BKTenantID}},
	}
	if q.BKBizID != nil {
		filters = append(filters, map[string]any{"term": map[string]any{"bk_biz_id": *q.BKBizID}})
	}
	if len(q.EventSourceIDs) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"event_source_id": q.EventSourceIDs}})
	}
	if len(q.Severities) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"severity": q.Severities}})
	}
	if len(q.Actions) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"action": q.Actions}})
	}
	if len(q.ProcessingStates) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"processing.state": q.ProcessingStates}})
	}
	if len(q.RelatedAlertIDs) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"related_alert_ids": q.RelatedAlertIDs}})
	}
	if q.Fingerprint != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"fingerprint": q.Fingerprint}})
	}
	if rangeClause := buildDateRangeClause("occurred_at", q.OccurredFrom, q.OccurredTo); rangeClause != nil {
		filters = append(filters, rangeClause)
	}
	if rangeClause := buildDateRangeClause("received_at", q.ReceivedFrom, q.ReceivedTo); rangeClause != nil {
		filters = append(filters, rangeClause)
	}
	filters = appendFlattenedFilters(filters, "extra_data", q.ExtraDataFilters)
	filters = appendFlattenedFilters(filters, "dimensions", q.DimensionFilters)
	filters = appendFlattenedFilters(filters, "labels", q.LabelFilters)

	boolQuery := map[string]any{"filter": filters}
	if must := buildV2TextMustClauses(q.Query, q.PhraseMatch, eventV2SearchTextFields); len(must) > 0 {
		boolQuery["must"] = must
	}
	requestBody := map[string]any{
		"size":                q.Limit + 1,
		"track_total_hits":    false,
		"seq_no_primary_term": true,
		"query":               map[string]any{"bool": boolQuery},
		"sort": []any{
			map[string]any{"occurred_at": map[string]any{"order": "desc"}},
			map[string]any{"event_id": map[string]any{"order": "desc"}},
		},
	}
	if len(cursor.Sort) > 0 {
		requestBody["search_after"] = cursor.Sort
	}
	body, err := marshalRequest(requestBody)
	if err != nil {
		return store.EventSearchV2Result{}, err
	}
	var response searchResponse
	err = r.performV2Search(ctx, targets, q.Query != "", body, &response)
	if errors.Is(err, errNoSearchableV4Targets) {
		return store.EventSearchV2Result{Items: []store.StoredEvent{}}, nil
	}
	if err != nil {
		return store.EventSearchV2Result{}, classifySearchError("search events v2", err)
	}

	result := store.EventSearchV2Result{Items: make([]store.StoredEvent, 0, min(len(response.Hits.Hits), q.Limit))}
	seen := make(map[string]struct{}, q.Limit)
	var lastHit searchHit
	hasMore := false
	for _, hit := range response.Hits.Hits {
		if len(hit.Sort) != 2 {
			return store.EventSearchV2Result{}, fmt.Errorf("elasticsearch event v2 search returned invalid sort values")
		}
		stored, decodeErr := decodeEventHit(hit)
		if decodeErr != nil {
			return store.EventSearchV2Result{}, fmt.Errorf("decode event v2 search hit: %w", decodeErr)
		}
		if stored.Event.BKTenantID != q.BKTenantID {
			return store.EventSearchV2Result{}, fmt.Errorf("elasticsearch event v2 search returned unexpected tenant")
		}
		if _, dup := seen[stored.Event.EventID]; dup {
			continue
		}
		if len(result.Items) == q.Limit {
			hasMore = true
			break
		}
		seen[stored.Event.EventID] = struct{}{}
		result.Items = append(result.Items, stored)
		lastHit = hit
	}
	if hasMore && len(result.Items) > 0 {
		last := result.Items[len(result.Items)-1].Event
		result.NextSearchAfter, err = store.EncodeV2SearchAfterCursor(store.V2SearchAfterCursor{
			Kind:     store.CursorKindEventsV2,
			TenantID: q.BKTenantID,
			TimeNS:   last.OccurredAt.UnixNano(),
			ID:       last.EventID,
			Sort:     append([]json.RawMessage(nil), lastHit.Sort...),
		})
		if err != nil {
			return store.EventSearchV2Result{}, err
		}
	}
	return result, nil
}

func (r *Repository) eventSearchV2Targets(ctx context.Context, q store.EventSearchV2Query) ([]string, error) {
	if q.ReceivedFrom != nil && q.ReceivedTo != nil {
		if err := validateDateNanos("received_from", *q.ReceivedFrom); err != nil {
			return nil, err
		}
		if err := validateDateNanos("received_to", *q.ReceivedTo); err != nil {
			return nil, err
		}
		targets, err := r.router.EventRangeTargets(ctx, *q.ReceivedFrom, *q.ReceivedTo)
		if err != nil {
			return nil, fmt.Errorf("route event v2 search: %w", err)
		}
		if len(targets) <= r.config.MaxReadTargets {
			if len(targets) == 0 {
				return nil, nil
			}
			return normalizeTargets(targets, r.config.MaxReadTargets)
		}
	}
	boundary := time.Now().UTC()
	if q.ReceivedTo != nil {
		boundary = *q.ReceivedTo
	}
	targets, err := r.router.EventScanTargets(ctx, boundary)
	if err != nil {
		return nil, fmt.Errorf("route event v2 scan targets: %w", err)
	}
	if len(targets) == 0 {
		return nil, nil
	}
	return normalizeTargets(targets, r.config.MaxReadTargets)
}

// SearchAlertsV2 按 Linkd 2.0 三维状态、负责人、策略标签、全文/短语和扩展字段直查 Alert（Active + History）。
// 使用 search_after 稳定分页并在读取层按 alert_id 折叠归档期双写副本，避免与 ES collapse 冲突。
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
		if len(cursor.Sort) != 2 {
			return store.AlertSearchV2Result{}, fmt.Errorf("%w: alert search_after requires 2 sort values", store.ErrInvalidCursor)
		}
	}
	terminalTargets, err := r.router.TerminalAlertTargets(ctx)
	if err != nil {
		return store.AlertSearchV2Result{}, fmt.Errorf("route terminal alert targets: %w", err)
	}
	activeTargets, err := r.router.ActiveAlertTargets(ctx)
	if err != nil {
		return store.AlertSearchV2Result{}, fmt.Errorf("route active alert targets: %w", err)
	}
	targets, err := normalizeTargets(append(terminalTargets, activeTargets...), r.config.MaxReadTargets)
	if err != nil {
		return store.AlertSearchV2Result{}, err
	}

	filters := []any{
		map[string]any{"term": map[string]any{"bk_tenant_id": q.BKTenantID}},
	}
	if q.BKBizID != nil {
		filters = append(filters, map[string]any{"term": map[string]any{"bk_biz_id": *q.BKBizID}})
	}
	if len(q.EventSourceIDs) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"event_source_id": q.EventSourceIDs}})
	}
	if len(q.Severities) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"severity": q.Severities}})
	}
	if len(q.Statuses) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"status": q.Statuses}})
	}
	if len(q.ResponseStates) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"response_state": q.ResponseStates}})
	}
	if len(q.DisposalStatuses) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"disposal.status": q.DisposalStatuses}})
	}
	if len(q.Assignees) > 0 {
		filters = append(filters, map[string]any{"terms": map[string]any{"disposal.assignees": q.Assignees}})
	}
	if len(q.PolicyTags) > 0 {
		filters = append(filters, buildPolicyTagFilterClause(q.PolicyTags))
	}
	if q.ModelID != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"model_id": q.ModelID}})
	}
	if q.ModelInstID != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"model_inst_id": q.ModelInstID}})
	}
	if q.StrategyID != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"strategy_id": q.StrategyID}})
	}
	if q.Fingerprint != "" {
		filters = append(filters, map[string]any{"term": map[string]any{"fingerprint": q.Fingerprint}})
	}
	if rangeClause := buildDateRangeClause("begin_at", q.BeginFrom, q.BeginTo); rangeClause != nil {
		filters = append(filters, rangeClause)
	}
	if rangeClause := buildDateRangeClause("update_at", q.UpdateFrom, q.UpdateTo); rangeClause != nil {
		filters = append(filters, rangeClause)
	}
	filters = appendFlattenedFilters(filters, "extra_data", q.ExtraDataFilters)
	filters = appendFlattenedFilters(filters, "dimensions", q.DimensionFilters)
	filters = appendFlattenedFilters(filters, "labels", q.LabelFilters)

	boolQuery := map[string]any{"filter": filters}
	if must := buildV2TextMustClauses(q.Query, q.PhraseMatch, alertV2SearchTextFields); len(must) > 0 {
		boolQuery["must"] = must
	}
	// 归档期同一告警可能短暂同时位于 active 与 history 索引；适当放大抓取窗口在内存中按 alert_id 去重。
	fetchSize := min(q.Limit*2+1, store.MaxPageSize*2+1)
	requestBody := map[string]any{
		"size":                fetchSize,
		"track_total_hits":    false,
		"seq_no_primary_term": true,
		"query":               map[string]any{"bool": boolQuery},
		"sort": []any{
			map[string]any{"begin_at": map[string]any{"order": "desc"}},
			map[string]any{"alert_id": map[string]any{"order": "desc"}},
		},
	}
	if len(cursor.Sort) > 0 {
		requestBody["search_after"] = cursor.Sort
	}
	body, err := marshalRequest(requestBody)
	if err != nil {
		return store.AlertSearchV2Result{}, err
	}
	var response searchResponse
	err = r.performV2Search(ctx, targets, q.Query != "", body, &response)
	if errors.Is(err, errNoSearchableV4Targets) {
		return store.AlertSearchV2Result{Items: []store.StoredAlert{}}, nil
	}
	if err != nil {
		return store.AlertSearchV2Result{}, classifySearchError("search alerts v2", err)
	}

	result := store.AlertSearchV2Result{Items: make([]store.StoredAlert, 0, min(len(response.Hits.Hits), q.Limit))}
	seen := make(map[string]struct{}, q.Limit)
	var lastHit searchHit
	hasMore := false
	for _, hit := range response.Hits.Hits {
		if len(hit.Sort) != 2 {
			return store.AlertSearchV2Result{}, fmt.Errorf("elasticsearch alert v2 search returned invalid sort values")
		}
		stored, decodeErr := decodeAlertHit(hit)
		if decodeErr != nil {
			return store.AlertSearchV2Result{}, fmt.Errorf("decode alert v2 search hit: %w", decodeErr)
		}
		if stored.Alert.BKTenantID != q.BKTenantID {
			return store.AlertSearchV2Result{}, fmt.Errorf("elasticsearch alert v2 search returned unexpected tenant")
		}
		if _, dup := seen[stored.Alert.AlertID]; dup {
			continue
		}
		if len(result.Items) == q.Limit {
			hasMore = true
			break
		}
		seen[stored.Alert.AlertID] = struct{}{}
		result.Items = append(result.Items, stored)
		lastHit = hit
	}
	if hasMore && len(result.Items) > 0 {
		last := result.Items[len(result.Items)-1].Alert
		result.NextSearchAfter, err = store.EncodeV2SearchAfterCursor(store.V2SearchAfterCursor{
			Kind:     store.CursorKindAlertsV2,
			TenantID: q.BKTenantID,
			TimeNS:   last.BeginAt.UnixNano(),
			ID:       last.AlertID,
			Sort:     append([]json.RawMessage(nil), lastHit.Sort...),
		})
		if err != nil {
			return store.AlertSearchV2Result{}, err
		}
	}
	return result, nil
}

// UpdateAlertDisposal 按字段所有权仅局部更新 Alert.disposal 与 update_at，绝不覆写 Lifecycle 字段。
// 因 Lifecycle 与 Handle 并发写互不相交的字段，遇到 409 版本冲突时执行有界重试以吸收并发竞争。
func (r *Repository) UpdateAlertDisposal(ctx context.Context, bkTenantID, alertID string, disposal domain.AlertDisposal) error {
	return r.updateAlertDisposal(ctx, bkTenantID, alertID, disposal, "false")
}

// UpdateAlertDisposalVisible makes manual disposition visible to the existing detail search before replying.
func (r *Repository) UpdateAlertDisposalVisible(ctx context.Context, bkTenantID, alertID string, disposal domain.AlertDisposal) error {
	return r.updateAlertDisposal(ctx, bkTenantID, alertID, disposal, "wait_for")
}

func (r *Repository) updateAlertDisposal(ctx context.Context, bkTenantID, alertID string, disposal domain.AlertDisposal, refresh string) error {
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
	if err := validateDateNanos("disposal updated_at", prepared.UpdatedAt); err != nil {
		return err
	}
	for attempt := range disposalUpdateMaxAttempts {
		current, err := r.GetAlertCurrent(ctx, bkTenantID, alertID)
		if err != nil {
			return err
		}
		version, ok := decodeVersion(current.Version)
		if !ok {
			return fmt.Errorf("%w: alert %q has invalid version", store.ErrVersionConflict, alertID)
		}
		updateAt := prepared.UpdatedAt
		if updateAt.Before(current.Alert.UpdateAt) {
			updateAt = current.Alert.UpdateAt
		}
		body, err := marshalRequest(map[string]any{
			"script": map[string]any{
				// 整块替换 disposal 防止旧处置状态子键残留，同时完全不触碰 Lifecycle 所属字段。
				"source": "ctx._source.disposal = params.disposal; ctx._source.update_at = params.update_at",
				"params": map[string]any{
					"disposal":  prepared,
					"update_at": updateAt.Format(time.RFC3339Nano),
				},
			},
		})
		if err != nil {
			return err
		}
		if len(body) > r.config.MaxDocumentBytes {
			return fmt.Errorf("%w: alert disposal update exceeds %d bytes", store.ErrInvalidArgument, r.config.MaxDocumentBytes)
		}
		query := url.Values{
			"if_seq_no":       []string{strconv.FormatInt(version.SeqNo, 10)},
			"if_primary_term": []string{strconv.FormatInt(version.PrimaryTerm, 10)},
			"refresh":         []string{refresh},
		}
		var response indexResponse
		err = r.performJSON(ctx, http.MethodPost, "/"+version.Index+"/_update/"+version.DocumentID, query, body, &response)
		if err == nil {
			return nil
		}
		if isResponseStatus(err, http.StatusConflict) {
			if attempt+1 < disposalUpdateMaxAttempts {
				continue
			}
			return fmt.Errorf("%w: alert %q disposal update conflict", store.ErrVersionConflict, alertID)
		}
		if isResponseStatus(err, http.StatusNotFound) {
			return fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
		}
		return fmt.Errorf("update alert %q disposal: %w", alertID, err)
	}
	return fmt.Errorf("%w: alert %q disposal update conflict", store.ErrVersionConflict, alertID)
}

// UpdateEventEnrichAndProcess 使用单次 _seq_no/_primary_term CAS 合并写入丰富覆写后的本体字段、
// raw_overrides、enrich_trace、related_alert_ids 与 processing。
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
	version, ok := decodeVersion(expected)
	if !ok || version.DocumentID != documentID(event.BKTenantID, event.EventID) {
		return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrVersionConflict, event.EventID)
	}
	current, err := r.getEventFromTarget(ctx, version.Index, event.BKTenantID, event.EventID)
	if err != nil {
		return store.StoredEvent{}, err
	}
	if current.Version != expected {
		return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrVersionConflict, event.EventID)
	}
	updatedEvent, updatedProc, err := store.PrepareEventEnrichAndProcess(current, event, processing)
	if err != nil {
		return store.StoredEvent{}, err
	}
	body, err := encodeEventDocument(updatedEvent, updatedProc)
	if err != nil {
		return store.StoredEvent{}, err
	}
	if len(body) > r.config.MaxDocumentBytes {
		return store.StoredEvent{}, fmt.Errorf("%w: event document exceeds %d bytes", store.ErrInvalidArgument, r.config.MaxDocumentBytes)
	}
	query := url.Values{
		"if_seq_no":       []string{strconv.FormatInt(version.SeqNo, 10)},
		"if_primary_term": []string{strconv.FormatInt(version.PrimaryTerm, 10)},
		"refresh":         []string{"false"},
	}
	var response indexResponse
	err = r.performJSON(ctx, http.MethodPut, "/"+version.Index+"/_doc/"+version.DocumentID, query, body, &response)
	if err != nil {
		if isResponseStatus(err, http.StatusConflict) {
			return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrVersionConflict, event.EventID)
		}
		if isResponseStatus(err, http.StatusNotFound) {
			return store.StoredEvent{}, fmt.Errorf("%w: event %q", store.ErrNotFound, event.EventID)
		}
		return store.StoredEvent{}, fmt.Errorf("update event %q enrich and process: %w", event.EventID, err)
	}
	return storedEventFromIndexResponse(updatedEvent, updatedProc, version.DocumentID, response)
}

func buildDateRangeClause(field string, from, to *time.Time) map[string]any {
	if from == nil && to == nil {
		return nil
	}
	bounds := map[string]any{}
	if from != nil {
		bounds["gte"] = from.Format(time.RFC3339Nano)
	}
	if to != nil {
		bounds["lte"] = to.Format(time.RFC3339Nano)
	}
	return map[string]any{"range": map[string]any{field: bounds}}
}

func appendFlattenedFilters(filters []any, prefix string, entries map[string][]string) []any {
	for _, key := range store.SortedFilterKeys(entries) {
		values := entries[key]
		field := prefix + "." + key
		if len(values) == 1 {
			filters = append(filters, map[string]any{"term": map[string]any{field: values[0]}})
		} else {
			filters = append(filters, map[string]any{"terms": map[string]any{field: values}})
		}
	}
	return filters
}

// buildV2TextMustClauses 配合 split_by_whitespace_analyzer 构造短语匹配子句。
// 因分词器按单字符切分，使用 multi_match(type=phrase) 保证子串顺序精确匹配并避免单字符误命中。
func buildV2TextMustClauses(query string, phrase bool, fields []string) []any {
	if query == "" {
		return nil
	}
	if phrase {
		return []any{
			map[string]any{
				"multi_match": map[string]any{
					"query":  query,
					"fields": fields,
					"type":   "phrase",
				},
			},
		}
	}
	tokens := strings.Fields(query)
	must := make([]any, 0, len(tokens))
	for _, token := range tokens {
		must = append(must, map[string]any{
			"multi_match": map[string]any{
				"query":  token,
				"fields": fields,
				"type":   "phrase",
			},
		})
	}
	return must
}

func buildPolicyTagFilterClause(tags []string) map[string]any {
	var numeric []int64
	for _, tag := range tags {
		if id, err := strconv.ParseInt(tag, 10, 64); err == nil && id > 0 {
			numeric = append(numeric, id)
		}
	}
	if len(numeric) == 0 {
		return map[string]any{"terms": map[string]any{"policy_tag_keys": tags}}
	}
	return map[string]any{
		"bool": map[string]any{
			"minimum_should_match": 1,
			"should": []any{
				map[string]any{"terms": map[string]any{"policy_tag_keys": tags}},
				map[string]any{"terms": map[string]any{"policy_tags": numeric}},
			},
		},
	}
}

var errNoSearchableV4Targets = errors.New("no searchable v4 elasticsearch targets")

// performV2Search 执行 Linkd 2.0 检索；在 v3/v4 混合过渡期若全文检索命中旧 v3 桶的 index=false 字段，
// 自动按 _mapping 元数据筛出 schema_version>=4 的物理索引重试，避免混合只读历史桶导致关键词搜索报 400。
func (r *Repository) performV2Search(
	ctx context.Context,
	targets []string,
	hasTextQuery bool,
	body []byte,
	response *searchResponse,
) error {
	query := url.Values{
		"ignore_unavailable":           {"true"},
		"allow_partial_search_results": {"false"},
	}
	err := r.performJSON(ctx, http.MethodPost, "/"+joinTargets(targets)+"/_search", query, body, response)
	if err == nil || !hasTextQuery || !isUnindexedFieldSearchError(err) {
		return err
	}
	searchable, filterErr := r.filterSearchableV4Targets(ctx, targets)
	if filterErr != nil {
		return err
	}
	if len(searchable) == 0 {
		return errNoSearchableV4Targets
	}
	return r.performJSON(ctx, http.MethodPost, "/"+joinTargets(searchable)+"/_search", query, body, response)
}

func isUnindexedFieldSearchError(err error) bool {
	var respErr *responseError
	if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusBadRequest {
		return false
	}
	if strings.Contains(strings.ToLower(respErr.Reason), "is not indexed") {
		return true
	}
	for _, cause := range respErr.Causes {
		if strings.Contains(strings.ToLower(cause), "is not indexed") {
			return true
		}
	}
	return false
}

func (r *Repository) filterSearchableV4Targets(ctx context.Context, targets []string) ([]string, error) {
	var mappings map[string]struct {
		Mappings struct {
			Metadata schemaMetadata `json:"_meta"`
		} `json:"mappings"`
	}
	err := r.performJSON(ctx, http.MethodGet, "/"+joinTargets(targets)+"/_mapping", url.Values{
		"ignore_unavailable": {"true"},
	}, nil, &mappings)
	if isResponseStatus(err, http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	searchable := make([]string, 0, len(mappings))
	for index, item := range mappings {
		if item.Mappings.Metadata.SchemaVersion >= currentSchemaVersion {
			searchable = append(searchable, index)
		}
	}
	sort.Strings(searchable)
	return searchable, nil
}

func classifySearchError(operation string, err error) error {
	var rejected *responseError
	if errors.As(err, &rejected) {
		rejected.Reason = ""
		rejected.Causes = nil
		if rejected.StatusCode == http.StatusBadRequest {
			return fmt.Errorf("%w: %s rejected: %w", store.ErrInvalidArgument, operation, err)
		}
	}
	return fmt.Errorf("%s: %w", operation, err)
}
