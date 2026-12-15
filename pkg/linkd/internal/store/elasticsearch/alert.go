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
	"reflect"
	"strconv"
	"strings"

	"linkd/internal/domain"
	"linkd/internal/store"
)

// CreateAlert 使用租户与 AlertID 组成的稳定 _id 和 create-only API 创建活动 Alert。
// 生命周期调度器必须先持有 tenant/source/fingerprint lease；Elasticsearch 本身不提供 fingerprint 唯一约束。
func (r *Repository) CreateAlert(ctx context.Context, alert domain.Alert) (store.CreateAlertResult, error) {
	if err := contextError(ctx); err != nil {
		return store.CreateAlertResult{}, err
	}
	normalized, err := r.normalizeNewAlert(alert, false)
	if err != nil {
		return store.CreateAlertResult{}, err
	}
	active, err := r.FindActiveAlert(ctx, store.ActiveAlertKey{
		BKTenantID: normalized.BKTenantID, EventSourceID: normalized.EventSourceID,
		Fingerprint: normalized.Fingerprint,
	})
	if err == nil {
		if active.Alert.AlertID == normalized.AlertID && reflect.DeepEqual(active.Alert, normalized) {
			return store.CreateAlertResult{StoredAlert: active, Created: false}, nil
		}
		return store.CreateAlertResult{}, fmt.Errorf(
			"%w: active alert already exists for source %q and fingerprint %q",
			store.ErrIdentityConflict,
			normalized.EventSourceID,
			normalized.Fingerprint,
		)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.CreateAlertResult{}, err
	}
	return r.createAlertDocument(ctx, normalized, "wait_for")
}

// CreateAlertAfterActiveLookup 在调用方已经持有 fingerprint lease 并完成 Recent Alert/active 查询后创建 Alert。
// refresh=false 只取消搜索可见性等待；确定性 _id 和 create-only 仍保证同一 Alert 的幂等写入。
func (r *Repository) CreateAlertAfterActiveLookup(
	ctx context.Context,
	alert domain.Alert,
) (store.CreateAlertResult, error) {
	if err := contextError(ctx); err != nil {
		return store.CreateAlertResult{}, err
	}
	normalized, err := r.normalizeNewAlert(alert, true)
	if err != nil {
		return store.CreateAlertResult{}, err
	}
	return r.createAlertDocument(ctx, normalized, "false")
}

func (r *Repository) normalizeNewAlert(alert domain.Alert, stateOnly bool) (domain.Alert, error) {
	var normalized domain.Alert
	var err error
	if stateOnly {
		normalized, err = alert.NormalizeState()
	} else {
		normalized, err = alert.Normalize()
	}
	if err != nil {
		return domain.Alert{}, fmt.Errorf("%w: normalize alert: %w", store.ErrInvalidArgument, err)
	}
	if err := domain.ValidateAlertCreation(normalized); err != nil {
		return domain.Alert{}, fmt.Errorf("%w: %w", store.ErrInvalidArgument, err)
	}
	if err := validateBucketAlertIdentity(r.router, normalized); err != nil {
		return domain.Alert{}, fmt.Errorf("%w: %w", store.ErrInvalidArgument, err)
	}
	return normalized, nil
}

func (r *Repository) createAlertDocument(
	ctx context.Context,
	normalized domain.Alert,
	refresh string,
) (store.CreateAlertResult, error) {
	route, err := r.router.AlertRoute(ctx, normalized.AlertID)
	if err != nil {
		return store.CreateAlertResult{}, fmt.Errorf("route alert %q: %w", normalized.AlertID, err)
	}
	route, err = normalizeRoute(route, r.config.MaxReadTargets)
	if err != nil {
		return store.CreateAlertResult{}, err
	}
	body, err := encodeAlertDocument(normalized)
	if err != nil {
		return store.CreateAlertResult{}, err
	}
	if len(body) > r.config.MaxDocumentBytes {
		return store.CreateAlertResult{}, fmt.Errorf(
			"%w: alert document exceeds %d bytes", store.ErrInvalidArgument, r.config.MaxDocumentBytes,
		)
	}
	documentID := alertDocumentID(normalized)
	query := url.Values{"refresh": []string{refresh}}
	if route.RequireAlias {
		query.Set("require_alias", "true")
	}
	var response indexResponse
	err = r.performJSON(
		ctx,
		http.MethodPut,
		"/"+route.WriteTarget+"/_create/"+documentID,
		query,
		body,
		&response,
	)
	if err == nil {
		stored, createErr := storedAlertFromIndexResponse(normalized, documentID, response)
		if createErr != nil {
			return store.CreateAlertResult{}, createErr
		}
		return store.CreateAlertResult{StoredAlert: stored, Created: true}, nil
	}
	if !isResponseStatus(err, http.StatusConflict) {
		return store.CreateAlertResult{}, fmt.Errorf("create alert %q: %w", normalized.AlertID, err)
	}
	existing, readErr := r.getAlertFromTarget(
		ctx, route.WriteTarget, normalized.BKTenantID, normalized.AlertID, documentID,
	)
	if readErr != nil {
		return store.CreateAlertResult{}, fmt.Errorf("read duplicate alert %q: %w", normalized.AlertID, readErr)
	}
	if !reflect.DeepEqual(existing.Alert, normalized) {
		return store.CreateAlertResult{}, fmt.Errorf(
			"%w: alert %q already contains different content", store.ErrIdentityConflict, normalized.AlertID,
		)
	}
	return store.CreateAlertResult{StoredAlert: existing, Created: false}, nil
}

// GetAlert 读取当前租户中的逻辑 Alert。
func (r *Repository) GetAlert(ctx context.Context, bkTenantID, alertID string) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	if err := validateIdentity(bkTenantID, "alert_id", alertID); err != nil {
		return store.StoredAlert{}, err
	}
	results, err := r.loadAlerts(ctx, bkTenantID, []string{alertID})
	if err != nil {
		return store.StoredAlert{}, err
	}
	stored, exists := results[alertID]
	if !exists {
		return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
	}
	return stored, nil
}

// GetAlertCurrent 使用确定性文档 ID 依次实时读取 Active 和对应 History 桶。
// 本方法供 Lifecycle 在 CAS 冲突后修复五秒 Recent Alert 缓存，不依赖 search refresh。
func (r *Repository) GetAlertCurrent(
	ctx context.Context,
	bkTenantID, alertID string,
) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	if err := validateIdentity(bkTenantID, "alert_id", alertID); err != nil {
		return store.StoredAlert{}, err
	}
	route, err := r.router.AlertRoute(ctx, alertID)
	if err != nil {
		return store.StoredAlert{}, fmt.Errorf("route alert %q: %w", alertID, err)
	}
	route, err = normalizeRoute(route, r.config.MaxReadTargets)
	if err != nil {
		return store.StoredAlert{}, err
	}
	documentID := documentID(bkTenantID, alertID)
	targets := append([]string{route.WriteTarget}, route.ReadTargets...)
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if _, exists := seen[target]; exists {
			continue
		}
		seen[target] = struct{}{}
		stored, readErr := r.getAlertFromTarget(ctx, target, bkTenantID, alertID, documentID)
		if readErr == nil {
			return stored, nil
		}
		if !errors.Is(readErr, store.ErrNotFound) {
			return store.StoredAlert{}, fmt.Errorf("read current alert %q: %w", alertID, readErr)
		}
	}
	if legacyHistory, ok := r.legacyAlertHistoryBucketTarget(alertID); ok {
		if _, exists := seen[legacyHistory]; !exists {
			stored, readErr := r.getAlertFromTarget(ctx, legacyHistory, bkTenantID, alertID, documentID)
			if readErr == nil {
				return stored, nil
			}
			if !errors.Is(readErr, store.ErrNotFound) {
				return store.StoredAlert{}, fmt.Errorf("read current alert %q: %w", alertID, readErr)
			}
		}
	}
	return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
}

// GetAlerts 按首次出现顺序批量读取 Alert 并单列缺失 ID。
func (r *Repository) GetAlerts(
	ctx context.Context,
	bkTenantID string,
	alertIDs []string,
) (store.AlertBatch, error) {
	if err := contextError(ctx); err != nil {
		return store.AlertBatch{}, err
	}
	ids, err := normalizeBatchIDs(bkTenantID, "alert_id", alertIDs)
	if err != nil {
		return store.AlertBatch{}, err
	}
	results, err := r.loadAlerts(ctx, bkTenantID, ids)
	if err != nil {
		return store.AlertBatch{}, err
	}
	batch := store.AlertBatch{Alerts: make([]store.StoredAlert, 0, len(results)), NotFound: make([]string, 0)}
	for _, alertID := range ids {
		if stored, ok := results[alertID]; ok {
			batch.Alerts = append(batch.Alerts, stored)
		} else {
			batch.NotFound = append(batch.NotFound, alertID)
		}
	}
	return batch, nil
}

// FindActiveAlert 按租户、来源和 fingerprint 查询唯一活动 Alert。
func (r *Repository) FindActiveAlert(
	ctx context.Context,
	key store.ActiveAlertKey,
) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	if key.BKTenantID == "" || len(key.BKTenantID) > maxIdentityBytes {
		return store.StoredAlert{}, fmt.Errorf("%w: bk_tenant_id is invalid", store.ErrInvalidArgument)
	}
	if key.EventSourceID == "" || len(key.EventSourceID) > maxIdentityBytes {
		return store.StoredAlert{}, fmt.Errorf("%w: event_source_id is invalid", store.ErrInvalidArgument)
	}
	if key.Fingerprint == "" || len(key.Fingerprint) > maxIdentityBytes {
		return store.StoredAlert{}, fmt.Errorf("%w: fingerprint is invalid", store.ErrInvalidArgument)
	}
	targets, err := r.router.ActiveAlertTargets(ctx)
	if err != nil {
		return store.StoredAlert{}, fmt.Errorf("route active alert search: %w", err)
	}
	targets, err = normalizeTargets(targets, r.config.MaxReadTargets)
	if err != nil {
		return store.StoredAlert{}, err
	}
	body, err := marshalRequest(map[string]any{
		"size":                2,
		"track_total_hits":    false,
		"seq_no_primary_term": true,
		"query": map[string]any{"bool": map[string]any{"filter": []any{
			map[string]any{"term": map[string]any{"bk_tenant_id": key.BKTenantID}},
			map[string]any{"term": map[string]any{"event_source_id": key.EventSourceID}},
			map[string]any{"term": map[string]any{"fingerprint": key.Fingerprint}},
			map[string]any{"term": map[string]any{"status": domain.AlertStatusActive}},
		}}},
	})
	if err != nil {
		return store.StoredAlert{}, err
	}
	var response searchResponse
	query := url.Values{"ignore_unavailable": []string{"true"}}
	if err := r.performJSON(
		ctx, http.MethodPost, "/"+joinTargets(targets)+"/_search", query, body, &response,
	); err != nil {
		return store.StoredAlert{}, fmt.Errorf("find active alert: %w", err)
	}
	switch len(response.Hits.Hits) {
	case 0:
		return store.StoredAlert{}, fmt.Errorf("%w: active alert", store.ErrNotFound)
	case 1:
		stored, decodeErr := decodeAlertHit(response.Hits.Hits[0])
		if decodeErr != nil {
			return store.StoredAlert{}, decodeErr
		}
		return stored, nil
	default:
		return store.StoredAlert{}, fmt.Errorf(
			"%w: multiple active alerts for source %q and fingerprint %q",
			store.ErrIdentityConflict,
			key.EventSourceID,
			key.Fingerprint,
		)
	}
}

// FindAlertEndedByEvent 查找由指定 Event 终止的唯一 Alert，用于恢复跨对象部分成功。
func (r *Repository) FindAlertEndedByEvent(
	ctx context.Context,
	bkTenantID, eventID string,
) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	if err := validateIdentity(bkTenantID, "event_id", eventID); err != nil {
		return store.StoredAlert{}, err
	}
	targets, err := r.router.TerminalAlertTargets(ctx)
	if err != nil {
		return store.StoredAlert{}, fmt.Errorf("route terminal alert search: %w", err)
	}
	targets, err = normalizeTargets(targets, r.config.MaxReadTargets)
	if err != nil {
		return store.StoredAlert{}, err
	}
	body, err := marshalRequest(map[string]any{
		"size":                2,
		"track_total_hits":    false,
		"seq_no_primary_term": true,
		"query": map[string]any{"bool": map[string]any{"filter": []any{
			map[string]any{"term": map[string]any{"bk_tenant_id": bkTenantID}},
			map[string]any{"term": map[string]any{"latest_event_id": eventID}},
			map[string]any{"terms": map[string]any{"end_type": []domain.AlertEndType{
				domain.AlertEndTypeSource, domain.AlertEndTypeSeverityUpgrade,
			}}},
		}}},
	})
	if err != nil {
		return store.StoredAlert{}, err
	}
	var response searchResponse
	query := url.Values{"ignore_unavailable": []string{"true"}}
	if err := r.performJSON(
		ctx, http.MethodPost, "/"+joinTargets(targets)+"/_search", query, body, &response,
	); err != nil {
		return store.StoredAlert{}, fmt.Errorf("find terminal alert for event %q: %w", eventID, err)
	}
	switch len(response.Hits.Hits) {
	case 0:
		return store.StoredAlert{}, fmt.Errorf("%w: terminal alert for event %q", store.ErrNotFound, eventID)
	case 1:
		return decodeAlertHit(response.Hits.Hits[0])
	default:
		first, decodeErr := decodeAlertHit(response.Hits.Hits[0])
		if decodeErr != nil {
			return store.StoredAlert{}, decodeErr
		}
		for _, hit := range response.Hits.Hits[1:] {
			candidate, candidateErr := decodeAlertHit(hit)
			if candidateErr != nil {
				return store.StoredAlert{}, candidateErr
			}
			if candidate.Alert.AlertID != first.Alert.AlertID {
				return store.StoredAlert{}, fmt.Errorf(
					"%w: multiple terminal alerts for event %q", store.ErrIdentityConflict, eventID,
				)
			}
		}
		return collapseAlertHits(response.Hits.Hits, bkTenantID, first.Alert.AlertID)
	}
}

// CompareAndSetAlert 使用 _seq_no/_primary_term 原地替换 Alert。
func (r *Repository) CompareAndSetAlert(
	ctx context.Context,
	bkTenantID, alertID string,
	expected store.VersionToken,
	replacement domain.Alert,
) (store.StoredAlert, error) {
	return r.compareAndSetAlert(ctx, bkTenantID, alertID, expected, replacement, "wait_for")
}

// CompareAndSetAlertAfterActiveLookup 在 Lifecycle 已通过 Recent Alert 完成裁决后执行不等待 refresh 的 CAS。
func (r *Repository) CompareAndSetAlertAfterActiveLookup(
	ctx context.Context,
	bkTenantID, alertID string,
	expected store.VersionToken,
	replacement domain.Alert,
) (store.StoredAlert, error) {
	return r.compareAndSetAlert(ctx, bkTenantID, alertID, expected, replacement, "false")
}

func (r *Repository) compareAndSetAlert(
	ctx context.Context,
	bkTenantID, alertID string,
	expected store.VersionToken,
	replacement domain.Alert,
	refresh string,
) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	if err := validateIdentity(bkTenantID, "alert_id", alertID); err != nil {
		return store.StoredAlert{}, err
	}
	if expected.IsZero() {
		return store.StoredAlert{}, fmt.Errorf("%w: expected alert version must not be empty", store.ErrInvalidArgument)
	}
	version, ok := decodeVersion(expected)
	if !ok {
		return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrVersionConflict, alertID)
	}
	current, err := r.getAlertFromTarget(ctx, version.Index, bkTenantID, alertID, version.DocumentID)
	if err != nil {
		return store.StoredAlert{}, err
	}
	if current.Version != expected {
		return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrVersionConflict, alertID)
	}
	return r.compareAndSetAlertFromSnapshot(ctx, current, replacement, refresh)
}

// CompareAndSetAlertFromSnapshot 复用已读 Alert 校验变更，直接使用其 ES 版本条件写入。
// Operator commands may wait for search visibility before returning to the web client.
func (r *Repository) CompareAndSetAlertFromSnapshot(ctx context.Context, current store.StoredAlert, replacement domain.Alert) (store.StoredAlert, error) {
	return r.compareAndSetAlertFromSnapshot(ctx, current, replacement, alertRefreshMode(ctx))
}

func alertRefreshMode(ctx context.Context) string {
	if store.RequiresSearchVisibility(ctx) {
		return "wait_for"
	}
	return "false"
}

func (r *Repository) compareAndSetAlertFromSnapshot(ctx context.Context, current store.StoredAlert, replacement domain.Alert, refresh string) (store.StoredAlert, error) {
	if err := contextError(ctx); err != nil {
		return store.StoredAlert{}, err
	}
	version, err := alertSnapshotVersion(current)
	if err != nil {
		return store.StoredAlert{}, err
	}
	alertID := current.Alert.AlertID
	normalized, err := domain.PrepareAlertReplacementFromSnapshot(current.Alert, replacement)
	if err != nil {
		return store.StoredAlert{}, fmt.Errorf("%w: alert %q: %w", store.ErrInvalidTransition, alertID, err)
	}
	body, err := encodeAlertDocument(normalized)
	if err != nil {
		return store.StoredAlert{}, err
	}
	if len(body) > r.config.MaxDocumentBytes {
		return store.StoredAlert{}, fmt.Errorf(
			"%w: alert document exceeds %d bytes", store.ErrInvalidArgument, r.config.MaxDocumentBytes,
		)
	}
	query := url.Values{
		"if_seq_no":       []string{strconv.FormatInt(version.SeqNo, 10)},
		"if_primary_term": []string{strconv.FormatInt(version.PrimaryTerm, 10)},
		"refresh":         []string{refresh},
	}
	var response indexResponse
	err = r.performJSON(
		ctx, http.MethodPut, "/"+version.Index+"/_doc/"+version.DocumentID, query, body, &response,
	)
	if err != nil {
		if isResponseStatus(err, http.StatusConflict) {
			return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrVersionConflict, alertID)
		}
		if isResponseStatus(err, http.StatusNotFound) {
			return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
		}
		return store.StoredAlert{}, fmt.Errorf("update alert %q: %w", alertID, err)
	}
	return storedAlertFromIndexResponse(normalized, version.DocumentID, response)
}

func (r *Repository) loadAlerts(
	ctx context.Context,
	bkTenantID string,
	alertIDs []string,
) (map[string]store.StoredAlert, error) {
	headers := make([]map[string]any, len(alertIDs))
	bodies := make([]map[string]any, len(alertIDs))
	for index, alertID := range alertIDs {
		route, err := r.router.AlertRoute(ctx, alertID)
		if err != nil {
			return nil, fmt.Errorf("route alert %q: %w", alertID, err)
		}
		route, err = normalizeRoute(route, r.config.MaxReadTargets)
		if err != nil {
			return nil, err
		}
		headers[index] = map[string]any{"index": route.ReadTargets, "ignore_unavailable": true}
		bodies[index] = map[string]any{
			"size": 3, "track_total_hits": false, "seq_no_primary_term": true,
			"query": map[string]any{"bool": map[string]any{"filter": []any{
				map[string]any{"term": map[string]any{"bk_tenant_id": bkTenantID}},
				map[string]any{"term": map[string]any{"alert_id": alertID}},
			}}},
		}
	}
	responses, err := r.multiSearch(ctx, headers, bodies)
	if err != nil {
		return nil, fmt.Errorf("batch search alerts: %w", err)
	}
	results := make(map[string]store.StoredAlert, len(alertIDs))
	var missed []string
	for index, hits := range responses {
		alertID := alertIDs[index] //nolint:gosec // response count is validated by multiSearch.
		switch len(hits) {
		case 0:
			missed = append(missed, alertID)
			continue
		default:
			stored, decodeErr := collapseAlertHits(hits, bkTenantID, alertID)
			if decodeErr != nil {
				return nil, decodeErr
			}
			results[alertID] = stored
		}
	}
	if len(missed) > 0 {
		if err := r.loadLegacyAlerts(ctx, bkTenantID, missed, results); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func (r *Repository) legacyAlertHistoryBucketTarget(alertID string) (string, bool) {
	bucketRouter, ok := r.router.(*BucketRouter)
	if !ok {
		return "", false
	}
	return bucketRouter.legacyAlertHistoryBucketIndex(alertID)
}

func (r *Repository) loadLegacyAlerts(
	ctx context.Context,
	bkTenantID string,
	alertIDs []string,
	results map[string]store.StoredAlert,
) error {
	bucketRouter, ok := r.router.(*BucketRouter)
	if !ok {
		return nil
	}
	var lookupIDs []string
	var headers []map[string]any
	var bodies []map[string]any
	for _, alertID := range alertIDs {
		legacyIndex, valid := bucketRouter.legacyAlertHistoryBucketIndex(alertID)
		if !valid {
			continue
		}
		lookupIDs = append(lookupIDs, alertID)
		headers = append(headers, map[string]any{"index": []string{legacyIndex}, "ignore_unavailable": true})
		bodies = append(bodies, map[string]any{
			"size": 3, "track_total_hits": false, "seq_no_primary_term": true,
			"query": map[string]any{"bool": map[string]any{"filter": []any{
				map[string]any{"term": map[string]any{"bk_tenant_id": bkTenantID}},
				map[string]any{"term": map[string]any{"alert_id": alertID}},
			}}},
		})
	}
	if len(lookupIDs) == 0 {
		return nil
	}
	responses, err := r.multiSearch(ctx, headers, bodies)
	if err != nil {
		return fmt.Errorf("batch search legacy alerts: %w", err)
	}
	if len(responses) != len(lookupIDs) {
		return fmt.Errorf("elasticsearch legacy alert multi-search returned %d responses for %d IDs", len(responses), len(lookupIDs))
	}
	for index, hits := range responses {
		if len(hits) == 0 {
			continue
		}
		alertID := lookupIDs[index]
		stored, decodeErr := collapseAlertHits(hits, bkTenantID, alertID)
		if decodeErr != nil {
			return decodeErr
		}
		results[alertID] = stored
	}
	return nil
}

func (r *Repository) getAlertFromTarget(
	ctx context.Context,
	target, bkTenantID, alertID, elasticsearchID string,
) (store.StoredAlert, error) {
	var response getResponse
	err := r.performJSON(
		ctx,
		http.MethodGet,
		"/"+target+"/_doc/"+elasticsearchID,
		url.Values{"realtime": []string{"true"}},
		nil,
		&response,
	)
	if err != nil {
		if isResponseStatus(err, http.StatusNotFound) {
			return store.StoredAlert{}, fmt.Errorf("%w: alert %q", store.ErrNotFound, alertID)
		}
		return store.StoredAlert{}, err
	}
	stored, err := decodeAlertHit(response.hit())
	if err != nil {
		return store.StoredAlert{}, err
	}
	if stored.Alert.BKTenantID != bkTenantID || stored.Alert.AlertID != alertID {
		return store.StoredAlert{}, fmt.Errorf("elasticsearch alert GET returned an unexpected identity")
	}
	return stored, nil
}

func collapseAlertHits(hits []searchHit, bkTenantID, alertID string) (store.StoredAlert, error) {
	var selected store.StoredAlert
	for _, hit := range hits {
		stored, err := decodeAlertHit(hit)
		if err != nil {
			return store.StoredAlert{}, err
		}
		if stored.Alert.BKTenantID != bkTenantID || stored.Alert.AlertID != alertID {
			return store.StoredAlert{}, fmt.Errorf("elasticsearch alert search returned an unexpected identity")
		}
		if selected.Alert.AlertID == "" {
			selected = stored
			continue
		}
		if !reflect.DeepEqual(selected.Alert, stored.Alert) {
			return store.StoredAlert{}, fmt.Errorf(
				"%w: alert %q exists with different content in multiple elasticsearch indices",
				store.ErrIdentityConflict, alertID,
			)
		}
	}
	return selected, nil
}

func storedAlertFromIndexResponse(
	alert domain.Alert,
	documentID string,
	response indexResponse,
) (store.StoredAlert, error) {
	if response.ID != documentID || response.Index == "" {
		return store.StoredAlert{}, fmt.Errorf("elasticsearch alert write returned an unexpected identity")
	}
	version, err := encodeVersion(versionPayload{
		Index: response.Index, DocumentID: response.ID, SeqNo: response.SeqNo, PrimaryTerm: response.PrimaryTerm,
	})
	if err != nil {
		return store.StoredAlert{}, err
	}
	return store.StoredAlert{Alert: alert.Clone(), Version: version}, nil
}

var _ store.AlertStore = (*Repository)(nil)

// GetAlertsCurrent 使用一次 _mget 读取活动/历史位置，按路由优先级选择当前文档。
func (r *Repository) GetAlertsCurrent(ctx context.Context, tenant string, ids []string) (store.AlertBatch, error) {
	return r.getAlertsCurrent(ctx, tenant, ids, "")
}

// GetAlertIdentities 只读取锁作用域和来源发布版本，结果不能作为完整业务快照参与 CAS。
// 优先批读写目标，仅为缺失项查询其他位置，避免同一活动文档按不同 alias 重复读取。
func (r *Repository) GetAlertIdentities(ctx context.Context, tenant string, ids []string) (store.AlertBatch, error) {
	return r.getAlertsCurrent(ctx, tenant, ids, "identity")
}

// GetAlertCloseStates 返回用于条件关闭的状态快照，不读取正文或 Enrich。
func (r *Repository) GetAlertCloseStates(ctx context.Context, tenant string, ids []string) (store.AlertBatch, error) {
	return r.getAlertsCurrent(ctx, tenant, ids, "close")
}

// GetAlertCloseProjectionStates 只读取同步关闭投影需要的终态事实，返回值不能用于业务裁决或 CAS。
func (r *Repository) GetAlertCloseProjectionStates(ctx context.Context, tenant string, ids []string) (store.AlertBatch, error) {
	return r.getAlertsCurrent(ctx, tenant, ids, "projection")
}

func (r *Repository) getAlertsCurrent(ctx context.Context, tenant string, ids []string, mode string) (store.AlertBatch, error) {
	docs := []map[string]string{}
	positions := []string{}
	fallback := make(map[string][]string, len(ids))
	for _, id := range ids {
		route, err := r.router.AlertRoute(ctx, id)
		if err != nil {
			return store.AlertBatch{}, err
		}
		seen := map[string]bool{}
		for _, index := range append([]string{route.WriteTarget}, route.ReadTargets...) {
			if seen[index] {
				continue
			}
			seen[index] = true
			if mode != "" && index != route.WriteTarget {
				fallback[id] = append(fallback[id], index)
				continue
			}
			docs = append(docs, map[string]string{"_index": index, "_id": documentID(tenant, id)})
			positions = append(positions, id)
		}
	}
	selected, err := r.readCurrentAlertDocuments(ctx, tenant, docs, positions, mode)
	if err != nil {
		return store.AlertBatch{}, err
	}
	// 已在写目标找到的文档不再访问读 alias 或历史桶；缺失项仍沿用原路由优先级。
	if mode != "" {
		docs, positions = nil, nil
		for _, id := range ids {
			if _, found := selected[id]; found {
				continue
			}
			for _, index := range fallback[id] {
				docs = append(docs, map[string]string{"_index": index, "_id": documentID(tenant, id)})
				positions = append(positions, id)
			}
		}
		additional, err := r.readCurrentAlertDocuments(ctx, tenant, docs, positions, mode)
		if err != nil {
			return store.AlertBatch{}, err
		}
		for id, row := range additional {
			selected[id] = row
		}
	}
	// 升级过渡期，若同周历史写 alias 已切至 -v4 桶，未命中项再补查旧 v3 历史物理桶。
	if bucketRouter, ok := r.router.(*BucketRouter); ok {
		docs, positions = nil, nil
		for _, id := range ids {
			if _, found := selected[id]; found {
				continue
			}
			if legacyHistory, valid := bucketRouter.legacyAlertHistoryBucketIndex(id); valid {
				docs = append(docs, map[string]string{"_index": legacyHistory, "_id": documentID(tenant, id)})
				positions = append(positions, id)
			}
		}
		additional, err := r.readCurrentAlertDocuments(ctx, tenant, docs, positions, mode)
		if err != nil {
			return store.AlertBatch{}, err
		}
		for id, row := range additional {
			selected[id] = row
		}
	}
	result := store.AlertBatch{}
	for _, id := range ids {
		if row, ok := selected[id]; ok {
			result.Alerts = append(result.Alerts, row)
		} else {
			result.NotFound = append(result.NotFound, id)
		}
	}
	return result, nil
}

func (r *Repository) readCurrentAlertDocuments(ctx context.Context, tenant string, docs []map[string]string, positions []string, mode string) (map[string]store.StoredAlert, error) {
	selected := map[string]store.StoredAlert{}
	if len(docs) == 0 {
		return selected, nil
	}
	body, err := marshalRequest(map[string]any{"docs": docs})
	if err != nil {
		return nil, err
	}
	var response struct {
		Docs []getResponse `json:"docs"`
	}
	query := url.Values{"realtime": {"true"}}
	fields := ""
	switch mode {
	case "identity":
		fields = "bk_tenant_id,alert_id,event_source_id,event_source_version,fingerprint"
	case "projection":
		fields = "bk_tenant_id,alert_id,status,end_at,end_type,end_reason,end_operation"
	case "close":
		fields = "revision,bk_tenant_id,alert_id,event_source_id,event_source_version,fingerprint,severity,dimensions,labels,extra_data.evaluation_family,subject_system,subject_type,subject_id,source_alert_id,shield,merge,policy_change,merge_change,merge_work,admission,policy_tags,status,latest_event_id,last_occurred_at,update_at,trigger_event_id,begin_at,create_at,end_at,end_type,end_reason,end_operation,enrich_status"
	}
	if fields != "" {
		// _mget 的逐文档 source 过滤在大批次中重复构造字段匹配器。
		// 在响应编码时统一过滤，保持相同窄字段及实时版本，避免这段重复开销。
		paths := "docs._index,docs._id,docs._seq_no,docs._primary_term,docs.found,docs.error"
		for _, field := range strings.Split(fields, ",") {
			paths += ",docs._source." + field
		}
		query.Set("filter_path", paths)
	}
	if err = r.performJSON(ctx, http.MethodPost, "/_mget", query, body, &response); err != nil {
		return nil, err
	}
	for i, doc := range response.Docs {
		if !doc.Found {
			continue
		}
		var row store.StoredAlert
		switch mode {
		case "identity", "projection":
			err = json.Unmarshal(doc.Source, &row.Alert)
		case "close":
			row, err = decodeAlertStateHit(doc.hit())
		default:
			row, err = decodeAlertHit(doc.hit())
		}
		if err != nil {
			return nil, err
		}
		id := positions[i]
		if row.Alert.BKTenantID != tenant {
			return nil, store.ErrNotFound
		}
		if _, ok := selected[id]; !ok {
			selected[id] = row
		}
	}
	return selected, nil
}
