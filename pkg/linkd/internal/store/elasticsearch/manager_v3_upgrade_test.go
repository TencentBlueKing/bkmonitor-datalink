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
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
)

type v3UpgradeTransport struct {
	mu            sync.Mutex
	templates     map[string]int
	indices       map[string]schemaMetadata
	aliases       map[string]map[string]bool
	settings      map[string]map[string]string
	properties    map[string]map[string]any
	docs          map[string]map[string]json.RawMessage
	bulkCalls     int
	refreshCalls  int
	onAliasSwitch func()
}

func newV3UpgradeTransport() *v3UpgradeTransport {
	return &v3UpgradeTransport{
		templates:  map[string]int{},
		indices:    map[string]schemaMetadata{},
		aliases:    map[string]map[string]bool{},
		settings:   map[string]map[string]string{},
		properties: map[string]map[string]any{},
		docs:       map[string]map[string]json.RawMessage{},
	}
}

func (t *v3UpgradeTransport) Perform(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	path := request.URL.Path
	switch {
	case request.Method == http.MethodPut && strings.HasPrefix(path, "/_index_template/"):
		name := strings.TrimPrefix(path, "/_index_template/")
		t.templates[name]++
		return managerJSONResponse(http.StatusOK, `{"acknowledged":true}`), nil
	case request.Method == http.MethodPut && strings.Count(strings.TrimPrefix(path, "/"), "/") == 0:
		index := strings.TrimPrefix(path, "/")
		if _, exists := t.indices[index]; exists {
			return managerJSONResponse(http.StatusBadRequest, `{"error":{"type":"resource_already_exists_exception","reason":"exists"}}`), nil
		}
		var body struct {
			Mappings struct {
				Metadata schemaMetadata `json:"_meta"`
			} `json:"mappings"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		t.indices[index] = body.Mappings.Metadata
		if t.docs[index] == nil {
			t.docs[index] = map[string]json.RawMessage{}
		}
		return managerJSONResponse(http.StatusOK, `{"acknowledged":true}`), nil
	case request.Method == http.MethodGet && strings.HasSuffix(path, "/_mapping"):
		index := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/_mapping")
		metadata, exists := t.indices[index]
		if !exists {
			return managerJSONResponse(http.StatusNotFound, `{"error":{"type":"index_not_found_exception","reason":"missing"}}`), nil
		}
		props := eventProperties()
		switch metadata.Entity {
		case entityAlert, entityAlertHistory:
			props = alertProperties()
		case entityAlertLog:
			props = alertLogProperties()
		}
		if existing, ok := t.properties[index]; ok {
			props = existing
		}
		data, _ := json.Marshal(map[string]any{index: map[string]any{"mappings": map[string]any{"_meta": metadata, "properties": props}}})
		return managerBytesResponse(http.StatusOK, data), nil
	case request.Method == http.MethodPut && strings.HasSuffix(path, "/_settings"):
		index := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/_settings")
		var body struct {
			Index struct {
				RefreshInterval string `json:"refresh_interval"`
				Durability      string `json:"translog.durability"`
			} `json:"index"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		if t.settings[index] == nil {
			t.settings[index] = map[string]string{}
		}
		if body.Index.RefreshInterval != "" {
			t.settings[index]["refresh_interval"] = body.Index.RefreshInterval
		}
		if body.Index.Durability != "" {
			t.settings[index]["translog.durability"] = body.Index.Durability
		}
		return managerJSONResponse(http.StatusOK, `{"acknowledged":true}`), nil
	case request.Method == http.MethodGet && strings.Contains(path, "/_settings/"):
		index := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/_settings/index.refresh_interval")
		value := t.settings[index]["refresh_interval"]
		data, _ := json.Marshal(map[string]any{index: map[string]any{"settings": map[string]any{"index": map[string]any{"refresh_interval": value}}}})
		return managerBytesResponse(http.StatusOK, data), nil
	case request.Method == http.MethodPost && strings.HasSuffix(path, "/_refresh"):
		t.refreshCalls++
		return managerJSONResponse(http.StatusOK, `{"_shards":{"total":1,"successful":1,"failed":0}}`), nil
	case request.Method == http.MethodGet && strings.HasPrefix(path, "/_alias/"):
		alias := strings.TrimPrefix(path, "/_alias/")
		members := t.aliases[alias]
		if len(members) == 0 {
			return managerJSONResponse(http.StatusNotFound, `{"error":{"type":"alias_not_found_exception","reason":"missing"}}`), nil
		}
		response := make(map[string]any, len(members))
		for index, write := range members {
			response[index] = map[string]any{"aliases": map[string]any{alias: map[string]any{"is_write_index": write}}}
		}
		data, _ := json.Marshal(response)
		return managerBytesResponse(http.StatusOK, data), nil
	case request.Method == http.MethodPost && path == "/_aliases":
		var body struct {
			Actions []map[string]map[string]any `json:"actions"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		for _, action := range body.Actions {
			if add := action["add"]; add != nil {
				alias, index := add["alias"].(string), add["index"].(string)
				if t.aliases[alias] == nil {
					t.aliases[alias] = map[string]bool{}
				}
				write, _ := add["is_write_index"].(bool)
				t.aliases[alias][index] = write
			}
			if remove := action["remove"]; remove != nil {
				delete(t.aliases[remove["alias"].(string)], remove["index"].(string))
			}
		}
		if t.onAliasSwitch != nil {
			cb := t.onAliasSwitch
			t.onAliasSwitch = nil
			cb()
		}
		return managerJSONResponse(http.StatusOK, `{"acknowledged":true}`), nil
	case request.Method == http.MethodPost && strings.HasSuffix(path, "/_search"):
		index := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/_search")
		var body struct {
			Size        int      `json:"size"`
			SearchAfter []string `json:"search_after"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		type row struct {
			id      string
			alertID string
			source  json.RawMessage
		}
		var rows []row
		for id, raw := range t.docs[index] {
			var doc struct {
				AlertID string `json:"alert_id"`
			}
			_ = json.Unmarshal(raw, &doc)
			if len(body.SearchAfter) > 0 && doc.AlertID <= body.SearchAfter[0] {
				continue
			}
			rows = append(rows, row{id: id, alertID: doc.AlertID, source: raw})
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].alertID < rows[j].alertID })
		if body.Size > 0 && len(rows) > body.Size {
			rows = rows[:body.Size]
		}
		hits := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			hits = append(hits, map[string]any{
				"_index": index, "_id": r.id, "_source": r.source, "sort": []string{r.alertID},
			})
		}
		data, _ := json.Marshal(map[string]any{"hits": map[string]any{"hits": hits}})
		return managerBytesResponse(http.StatusOK, data), nil
	case request.Method == http.MethodPost && path == "/_bulk":
		t.bulkCalls++
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		items := make([]map[string]any, 0, len(lines)/2)
		for i := 0; i < len(lines); i += 2 {
			var meta map[string]map[string]string
			if err := json.Unmarshal([]byte(lines[i]), &meta); err != nil {
				return nil, err
			}
			src := json.RawMessage(lines[i+1])
			if entry, ok := meta["index"]; ok {
				dest, id := entry["_index"], entry["_id"]
				if t.docs[dest] == nil {
					t.docs[dest] = map[string]json.RawMessage{}
				}
				t.docs[dest][id] = append(json.RawMessage(nil), src...)
				items = append(items, map[string]any{"index": map[string]any{"_index": dest, "_id": id, "status": http.StatusCreated}})
				continue
			}
			if entry, ok := meta["create"]; ok {
				dest, id := entry["_index"], entry["_id"]
				if t.docs[dest] == nil {
					t.docs[dest] = map[string]json.RawMessage{}
				}
				if _, exists := t.docs[dest][id]; exists {
					items = append(items, map[string]any{"create": map[string]any{"_index": dest, "_id": id, "status": http.StatusConflict}})
				} else {
					t.docs[dest][id] = append(json.RawMessage(nil), src...)
					items = append(items, map[string]any{"create": map[string]any{"_index": dest, "_id": id, "status": http.StatusCreated}})
				}
			}
		}
		data, _ := json.Marshal(map[string]any{"items": items})
		return managerBytesResponse(http.StatusOK, data), nil
	default:
		return managerJSONResponse(http.StatusBadRequest, `{"error":{"type":"unexpected_request","reason":"`+request.Method+` `+path+`"}}`), nil
	}
}

func TestManagerSmoothUpgradeFromV3ToV4(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	transport := newV3UpgradeTransport()
	router, err := newBucketRouter("linkd", BucketConfig{
		EventBucketDays: 7, AlertHistoryBucketDays: 7, AlertLogBucketDays: 7,
		MaxFutureSkew: 5 * time.Minute, ActiveAlertRefreshInterval: 5 * time.Second,
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	repo, err := New(transport, router, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := newManager(repo, router, ManagerConfig{
		PrecreatePastBuckets: 1, PrecreateFutureBuckets: 1, MaxBucketsPerEntity: 512,
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	// 1. 预置 PT 风格的存量 v3 拓扑：1 个 active 索引 + 窗口内外各时间桶（events / alert-history / alert-logs）。
	legacyActive := router.activeAlertIndex()
	transport.indices[legacyActive] = schemaMetadata{ManagedBy: managedByLinkd, Entity: entityAlert, Role: "active", SchemaVersion: 3}
	transport.aliases[router.activeAlertWriteAlias()] = map[string]bool{legacyActive: true}
	transport.aliases[router.activeAlertAlias()] = map[string]bool{legacyActive: false}
	transport.aliases[router.alertReadAlias()] = map[string]bool{legacyActive: false}
	transport.docs[legacyActive] = map[string]json.RawMessage{
		"tenant-1:a1": json.RawMessage(`{"alert_id":"a1","bk_tenant_id":"tenant-1","title":"old-v3-a1"}`),
		"tenant-1:a2": json.RawMessage(`{"alert_id":"a2","bk_tenant_id":"tenant-1","title":"old-v3-a2"}`),
	}
	// 模拟滚动升级期间在原子切换 alias 瞬间：新索引已被写入更新版 a1，旧索引额外新增一条 a3。
	upgradedActive := router.activeAlertUpgradeIndex()
	transport.onAliasSwitch = func() {
		transport.docs[upgradedActive]["tenant-1:a1"] = json.RawMessage(`{"alert_id":"a1","bk_tenant_id":"tenant-1","title":"updated-on-v4"}`)
		transport.docs[legacyActive]["tenant-1:a3"] = json.RawMessage(`{"alert_id":"a3","bk_tenant_id":"tenant-1","title":"late-on-v3"}`)
	}

	weeks := []time.Time{
		time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC),  // 窗口外历史桶
		time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),  // 窗口内过去桶
		time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), // 当前周桶
		time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), // 未来预创建桶
	}
	transport.aliases[router.eventReadAlias()] = map[string]bool{}
	transport.aliases[router.alertHistoryReadAlias()] = map[string]bool{}
	transport.aliases[router.alertLogReadAlias()] = map[string]bool{}
	for _, w := range weeks {
		eIdx := router.eventIndex(w)
		transport.indices[eIdx] = schemaMetadata{ManagedBy: managedByLinkd, Entity: entityEvent, Role: "bucket", SchemaVersion: 3, BucketDays: 7, BucketStart: w.Format(time.RFC3339), BucketEnd: w.AddDate(0, 0, 7).Format(time.RFC3339)}
		transport.aliases[router.eventReadAlias()][eIdx] = false
		transport.aliases[router.eventWriteAlias(w)] = map[string]bool{eIdx: true}

		hIdx := router.alertHistoryIndex(w)
		transport.indices[hIdx] = schemaMetadata{ManagedBy: managedByLinkd, Entity: entityAlertHistory, Role: "history", SchemaVersion: 3, BucketDays: 7, BucketStart: w.Format(time.RFC3339), BucketEnd: w.AddDate(0, 0, 7).Format(time.RFC3339)}
		transport.aliases[router.alertHistoryReadAlias()][hIdx] = false
		transport.aliases[router.alertReadAlias()][hIdx] = false
		transport.aliases[router.alertHistoryWriteAlias(w)] = map[string]bool{hIdx: true}

		lIdx := router.alertLogIndex(w)
		transport.indices[lIdx] = schemaMetadata{ManagedBy: managedByLinkd, Entity: entityAlertLog, Role: "bucket", SchemaVersion: 3, BucketDays: 7, BucketStart: w.Format(time.RFC3339), BucketEnd: w.AddDate(0, 0, 7).Format(time.RFC3339)}
		transport.aliases[router.alertLogReadAlias()][lIdx] = false
		transport.aliases[router.alertLogWriteAlias(w)] = map[string]bool{lIdx: true}
	}

	// 2. 执行平滑升级对账（等同 linkd storage migrate）。
	if err := manager.ReconcileSchemaAndActive(context.Background()); err != nil {
		t.Fatalf("ReconcileSchemaAndActive() error = %v", err)
	}
	if err := manager.ReconcileBuckets(context.Background()); err != nil {
		t.Fatalf("ReconcileBuckets() error = %v", err)
	}
	if err := manager.VerifyReady(context.Background()); err != nil {
		t.Fatalf("VerifyReady() error = %v", err)
	}

	// 3. 验证 Active 索引蓝绿迁移：全量复制 + 补差不覆写 + 原子切 alias + 保留旧物理索引。
	if got := transport.indices[upgradedActive]; got.SchemaVersion != currentSchemaVersion {
		t.Fatalf("upgraded active metadata = %+v", got)
	}
	if _, exists := transport.indices[legacyActive]; !exists {
		t.Fatal("legacy active index was unexpectedly deleted")
	}
	if !transport.aliases[router.activeAlertWriteAlias()][upgradedActive] || len(transport.aliases[router.activeAlertWriteAlias()]) != 1 {
		t.Fatalf("alerts-write = %#v", transport.aliases[router.activeAlertWriteAlias()])
	}
	if _, ok := transport.aliases[router.activeAlertAlias()][upgradedActive]; !ok || len(transport.aliases[router.activeAlertAlias()]) != 1 {
		t.Fatalf("alerts-active = %#v", transport.aliases[router.activeAlertAlias()])
	}
	if _, hasOld := transport.aliases[router.alertReadAlias()][legacyActive]; hasOld {
		t.Fatalf("legacy active still attached to alerts read alias: %#v", transport.aliases[router.alertReadAlias()])
	}
	if _, hasNew := transport.aliases[router.alertReadAlias()][upgradedActive]; !hasNew {
		t.Fatalf("upgraded active missing from alerts read alias: %#v", transport.aliases[router.alertReadAlias()])
	}
	if string(transport.docs[upgradedActive]["tenant-1:a1"]) != `{"alert_id":"a1","bk_tenant_id":"tenant-1","title":"updated-on-v4"}` {
		t.Fatalf("delta sync overwrote v4 update: %s", transport.docs[upgradedActive]["tenant-1:a1"])
	}
	if _, ok := transport.docs[upgradedActive]["tenant-1:a2"]; !ok {
		t.Fatal("missing migrated doc a2")
	}
	if _, ok := transport.docs[upgradedActive]["tenant-1:a3"]; !ok {
		t.Fatal("missing delta synced doc a3")
	}

	// 4. 验证 Event 桶：窗口内切换 -v4 写桶、旧桶保留在读 alias；窗口外老桶不额外建空 -v4 桶。
	if _, created := transport.indices[router.eventUpgradeIndex(weeks[0])]; created {
		t.Fatal("unexpected upgraded event bucket created outside precreate window")
	}
	for _, w := range weeks[1:] {
		wantWrite := router.eventUpgradeIndex(w)
		if !transport.aliases[router.eventWriteAlias(w)][wantWrite] || len(transport.aliases[router.eventWriteAlias(w)]) != 1 {
			t.Fatalf("event write alias %s = %#v, want %s", router.eventWriteAlias(w), transport.aliases[router.eventWriteAlias(w)], wantWrite)
		}
		if _, ok := transport.aliases[router.eventReadAlias()][router.eventIndex(w)]; !ok {
			t.Fatalf("legacy event bucket %s dropped from read alias", router.eventIndex(w))
		}
		if _, ok := transport.aliases[router.eventReadAlias()][wantWrite]; !ok {
			t.Fatalf("upgraded event bucket %s missing from read alias", wantWrite)
		}
	}

	// 5. 验证 AlertHistory 桶：包括窗口外历史周在内的所有既有 v3 桶均切出 -v4 写桶承接历史归档，旧桶保留在读 alias。
	for _, w := range weeks {
		wantWrite := router.alertHistoryUpgradeIndex(w)
		if !transport.aliases[router.alertHistoryWriteAlias(w)][wantWrite] || len(transport.aliases[router.alertHistoryWriteAlias(w)]) != 1 {
			t.Fatalf("history write alias %s = %#v, want %s", router.alertHistoryWriteAlias(w), transport.aliases[router.alertHistoryWriteAlias(w)], wantWrite)
		}
		if _, ok := transport.aliases[router.alertHistoryReadAlias()][router.alertHistoryIndex(w)]; !ok {
			t.Fatalf("legacy history bucket %s dropped from read alias", router.alertHistoryIndex(w))
		}
		if _, ok := transport.aliases[router.alertHistoryReadAlias()][wantWrite]; !ok {
			t.Fatalf("upgraded history bucket %s missing from read alias", wantWrite)
		}
		if _, ok := transport.aliases[router.alertReadAlias()][wantWrite]; !ok {
			t.Fatalf("upgraded history bucket %s missing from alerts alias", wantWrite)
		}
	}

	// 6. 验证 AlertLog 桶：v3 直接复用不拆分。
	for _, w := range weeks {
		if !transport.aliases[router.alertLogWriteAlias(w)][router.alertLogIndex(w)] {
			t.Fatalf("alert log write alias changed unexpectedly: %#v", transport.aliases[router.alertLogWriteAlias(w)])
		}
	}

	// 7. 验证幂等重跑：不再触发 bulk 文档搬运，也不额外创建索引。
	bulkBefore := transport.bulkCalls
	indicesBefore := len(transport.indices)
	if err := manager.ReconcileSchemaAndActive(context.Background()); err != nil {
		t.Fatalf("second ReconcileSchemaAndActive() error = %v", err)
	}
	if err := manager.ReconcileBuckets(context.Background()); err != nil {
		t.Fatalf("second ReconcileBuckets() error = %v", err)
	}
	if transport.bulkCalls != bulkBefore || len(transport.indices) != indicesBefore {
		t.Fatalf("reconcile not idempotent: bulk %d->%d indices %d->%d", bulkBefore, transport.bulkCalls, indicesBefore, len(transport.indices))
	}

	// 8. 验证 VerifyReady 校验的是升级后的 active 索引 refresh_interval。
	transport.settings[upgradedActive]["refresh_interval"] = "1s"
	if err := manager.VerifyReady(context.Background()); err == nil || !strings.Contains(err.Error(), "must be 5s") {
		t.Fatalf("VerifyReady() after changing upgraded active refresh = %v", err)
	}
}

func TestManagerPreflightRejectsIncompatibleActiveBeforeTouchingTemplates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		meta schemaMetadata
	}{
		{"unsupported_v2", schemaMetadata{ManagedBy: managedByLinkd, Entity: entityAlert, Role: "active", SchemaVersion: 2}},
		{"foreign_owner", schemaMetadata{ManagedBy: "other", Entity: entityAlert, Role: "active", SchemaVersion: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := newV3UpgradeTransport()
			router, err := NewBucketRouter("linkd-preflight", BucketConfig{
				EventBucketDays: 7, AlertHistoryBucketDays: 7, AlertLogBucketDays: 7, ActiveAlertRefreshInterval: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			transport.indices[router.activeAlertIndex()] = tc.meta
			repo, err := New(transport, router, DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			manager, err := NewManager(repo, router, ManagerConfig{PrecreatePastBuckets: 1, PrecreateFutureBuckets: 1, MaxBucketsPerEntity: 512})
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.ReconcileSchemaAndActive(context.Background()); err == nil {
				t.Fatal("expected preflight error")
			}
			if len(transport.templates) != 0 {
				t.Fatalf("templates were overwritten before preflight failed: %#v", transport.templates)
			}
		})
	}
}

func TestRepositoryFallsBackToLegacyBucketForSingleAndBatchLookups(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	router, err := newBucketRouter("linkd-fallback", BucketConfig{
		EventBucketDays: 7, AlertHistoryBucketDays: 7, AlertLogBucketDays: 7,
		MaxFutureSkew: 5 * time.Minute, ActiveAlertRefreshInterval: 5 * time.Second,
	}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	eventID, err := domain.GenerateEventID("tenant-1", "source-1", "ev-1", now)
	if err != nil {
		t.Fatal(err)
	}
	event := eventForIDTest(t, eventID, now)
	alertID, err := domain.GenerateAlertID(event, now)
	if err != nil {
		t.Fatal(err)
	}
	event.RelatedAlertIDs = []string{alertID}
	endAt := now.Add(time.Minute)
	alert := domain.Alert{
		Revision: 1, EventSourceVersion: 1, AlertID: alertID, BKTenantID: "tenant-1", EventSourceID: "source-1",
		Fingerprint: "fp", Severity: "warning", Dimensions: domain.DimensionMap{}, Labels: domain.DimensionMap{},
		ExtraData: domain.JSONObject{}, Status: domain.AlertStatusRecovered, LatestEventID: eventID,
		LastOccurredAt: endAt, UpdateAt: endAt, TriggerEventID: eventID, BeginAt: now, CreateAt: now,
		EndAt: &endAt, EndType: domain.AlertEndTypeSource, EnrichStatus: domain.EnrichStatusSucceeded, Enrich: succeededEnrich(),
	}
	eventSource, err := encodeEventDocument(event, store.EventProcessing{State: domain.EventProcessStateAccepted, Outcome: "created", ProcessedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	alertSource, err := encodeAlertDocument(alert)
	if err != nil {
		t.Fatal(err)
	}

	legacyEventIdx := router.eventIndex(now)
	legacyHistoryIdx := router.alertHistoryIndex(now)
	eventDocID := documentID("tenant-1", eventID)
	alertDocID := documentID("tenant-1", alertID)

	transport := transportFunc(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/"+legacyEventIdx+"/_doc/"+eventDocID:
			return jsonResponse(t, map[string]any{
				"_index": legacyEventIdx, "_id": eventDocID, "_seq_no": 1, "_primary_term": 1, "found": true, "_source": json.RawMessage(eventSource),
			}), nil
		case request.Method == http.MethodGet && request.URL.Path == "/"+legacyHistoryIdx+"/_doc/"+alertDocID:
			return jsonResponse(t, map[string]any{
				"_index": legacyHistoryIdx, "_id": alertDocID, "_seq_no": 2, "_primary_term": 1, "found": true, "_source": json.RawMessage(alertSource),
			}), nil
		case request.Method == http.MethodGet:
			return managerJSONResponse(http.StatusNotFound, `{"found":false}`), nil
		case request.Method == http.MethodPost && request.URL.Path == "/_mget":
			var body struct {
				Docs []struct {
					Index string `json:"_index"`
					ID    string `json:"_id"`
				} `json:"docs"`
			}
			_ = json.NewDecoder(request.Body).Decode(&body)
			docs := make([]map[string]any, 0, len(body.Docs))
			for _, d := range body.Docs {
				if d.Index == legacyHistoryIdx && d.ID == alertDocID {
					docs = append(docs, map[string]any{
						"_index": legacyHistoryIdx, "_id": alertDocID, "_seq_no": 2, "_primary_term": 1, "found": true, "_source": json.RawMessage(alertSource),
					})
				} else {
					docs = append(docs, map[string]any{"_index": d.Index, "_id": d.ID, "found": false})
				}
			}
			return jsonResponse(t, map[string]any{"docs": docs}), nil
		case request.Method == http.MethodPost && request.URL.Path == "/_msearch":
			raw, _ := io.ReadAll(request.Body)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			responses := make([]map[string]any, 0, len(lines)/2)
			for i := 0; i < len(lines); i += 2 {
				var header struct {
					Index []string `json:"index"`
				}
				_ = json.Unmarshal([]byte(lines[i]), &header)
				switch {
				case len(header.Index) == 1 && header.Index[0] == legacyEventIdx:
					responses = append(responses, map[string]any{"status": 200, "hits": map[string]any{"hits": []map[string]any{
						{"_index": legacyEventIdx, "_id": eventDocID, "_seq_no": 1, "_primary_term": 1, "_source": json.RawMessage(eventSource)},
					}}})
				case len(header.Index) == 1 && header.Index[0] == legacyHistoryIdx:
					responses = append(responses, map[string]any{"status": 200, "hits": map[string]any{"hits": []map[string]any{
						{"_index": legacyHistoryIdx, "_id": alertDocID, "_seq_no": 2, "_primary_term": 1, "_source": json.RawMessage(alertSource)},
					}}})
				default:
					responses = append(responses, map[string]any{"status": 200, "hits": map[string]any{"hits": []any{}}})
				}
			}
			return jsonResponse(t, map[string]any{"responses": responses}), nil
		default:
			return managerJSONResponse(http.StatusBadRequest, `{"error":{"type":"unexpected","reason":"unexpected"}}`), nil
		}
	})

	repo, err := New(transport, router, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := repo.GetEvent(context.Background(), "tenant-1", eventID); err != nil || got.Event.EventID != eventID {
		t.Fatalf("GetEvent fallback = %+v, %v", got, err)
	}
	if got, err := repo.GetLifecycleEvent(context.Background(), "tenant-1", eventID); err != nil || got.Event.EventID != eventID {
		t.Fatalf("GetLifecycleEvent fallback = %+v, %v", got, err)
	}
	if batch, err := repo.GetEvents(context.Background(), "tenant-1", []string{eventID}); err != nil || len(batch.Events) != 1 || batch.Events[0].Event.EventID != eventID {
		t.Fatalf("GetEvents fallback = %+v, %v", batch, err)
	}
	if got, err := repo.GetAlertCurrent(context.Background(), "tenant-1", alertID); err != nil || got.Alert.AlertID != alertID {
		t.Fatalf("GetAlertCurrent fallback = %+v, %v", got, err)
	}
	if batch, err := repo.GetAlertsCurrent(context.Background(), "tenant-1", []string{alertID}); err != nil || len(batch.Alerts) != 1 || batch.Alerts[0].Alert.AlertID != alertID {
		t.Fatalf("GetAlertsCurrent fallback = %+v, %v", batch, err)
	}
	if got, err := repo.GetAlert(context.Background(), "tenant-1", alertID); err != nil || got.Alert.AlertID != alertID {
		t.Fatalf("GetAlert fallback = %+v, %v", got, err)
	}
	rangeTargets, err := router.EventRangeTargets(context.Background(), now, now)
	if err != nil || len(rangeTargets) != 2 || rangeTargets[0] != router.eventWriteAlias(now) || rangeTargets[1] != legacyEventIdx {
		t.Fatalf("EventRangeTargets = %#v, %v", rangeTargets, err)
	}
}

func TestManagerRejectsCorruptedUpgradedBucketNameOrMetadata(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		index string
		meta  schemaMetadata
	}{
		{
			name:  "upgraded_bucket_with_v3_metadata",
			index: "linkd-corrupt-events-20261214-v4",
			meta:  schemaMetadata{ManagedBy: managedByLinkd, Entity: entityEvent, Role: "bucket", SchemaVersion: 3, BucketDays: 7, BucketStart: "2026-12-14T00:00:00Z", BucketEnd: "2026-12-21T00:00:00Z"},
		},
		{
			name:  "invalid_suffix_v5",
			index: "linkd-corrupt-events-20261214-v5",
			meta:  schemaMetadata{ManagedBy: managedByLinkd, Entity: entityEvent, Role: "bucket", SchemaVersion: 4, BucketDays: 7, BucketStart: "2026-12-14T00:00:00Z", BucketEnd: "2026-12-21T00:00:00Z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := newV3UpgradeTransport()
			router, err := newBucketRouter("linkd-corrupt", BucketConfig{
				EventBucketDays: 7, AlertHistoryBucketDays: 7, AlertLogBucketDays: 7,
				ActiveAlertRefreshInterval: 5 * time.Second,
			}, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			transport.indices[tc.index] = tc.meta
			transport.aliases[router.eventReadAlias()] = map[string]bool{tc.index: false}
			repo, err := New(transport, router, DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			manager, err := newManager(repo, router, ManagerConfig{PrecreatePastBuckets: 1, PrecreateFutureBuckets: 1, MaxBucketsPerEntity: 512}, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.ReconcileBuckets(context.Background()); err == nil {
				t.Fatalf("case %s: expected error for corrupted bucket %q", tc.name, tc.index)
			}
		})
	}
}
