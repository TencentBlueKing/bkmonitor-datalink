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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func sampleShieldPublishReq(tenant, id string, expected int64, opID, reason string) PublishRequest {
	bindings := []FieldBinding{
		{Key: "name", Path: "title", Type: "text", Method: "path"},
	}
	return PublishRequest{
		SchemaVersion:   SchemaVersion,
		TenantID:        tenant,
		Kind:            KindShield,
		ID:              id,
		ExpectedVersion: expected,
		OperationID:     opID,
		Origin: &Origin{
			System:         "kac",
			PolicyType:     string(KindShield),
			PolicyID:       id,
			SnapshotID:     "snap-" + opID,
			SourceRevision: expected + 1,
		},
		Spec: PublishSpec{
			Policy: Policy{
				APIVersion: APIVersion,
				Kind:       KindShield,
				Metadata:   Metadata{ID: id, Name: "夜间维护", Enabled: BoolPtr(true)},
				Scope:      ScopeSpec{Space: "2"},
				Spec: PolicySpec{
					Timezone:  DefaultTimezone,
					TimeBasis: "ingested_at",
					Rules: []Rule{{
						ID: "r1",
						When: WhenSpec{
							Alert:    &AlertExpr{Field: "name", Op: OpEq, Value: "CPU 高负载", HasValue: true},
							Schedule: &ScheduleSpec{Windows: []ScheduleWindow{{Type: WindowDaily, StartTime: "00:00:00", EndTime: "06:00:00"}}},
						},
						Then: RuleThen{Shield: &ShieldThen{Decision: "shield", Reason: reason}},
					}},
				},
			},
			UpdatedAt:      time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
			FieldBindings:  bindings,
			BindingsDigest: ComputeBindingsDigest(bindings),
		},
	}
}

func TestServicePublishCASIdempotencyTombstoneAndCatalog(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore()).WithClock(func() time.Time {
		return time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	})

	// 1. 新建发布 version=1。
	req1 := sampleShieldPublishReq("t1", "night-maint", 0, "op-1", "维护期1")
	rel1, err := svc.Publish(ctx, req1)
	if err != nil {
		t.Fatalf("Publish v1 failed: %v", err)
	}
	if rel1.Version != 1 || rel1.Deleted {
		t.Fatalf("unexpected v1 release: %+v", rel1)
	}

	// 2. 相同 operation_id + 相同载荷重试 -> 幂等返回同一个 Release 1。
	rel1Retry, err := svc.Publish(ctx, req1)
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if rel1Retry.Version != 1 || rel1Retry.RequestDigest != rel1.RequestDigest {
		t.Fatalf("idempotent retry mismatch: got %+v", rel1Retry)
	}

	// 3. 相同 operation_id + 修改 reason -> 必须返回 ErrConflict。
	req1Tampered := sampleShieldPublishReq("t1", "night-maint", 0, "op-1", "被篡改原因")
	if _, err := svc.Publish(ctx, req1Tampered); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for tampered operation_id, got %v", err)
	}

	// 4. 错误 expected_version -> ErrConflict。
	reqBadCAS := sampleShieldPublishReq("t1", "night-maint", 0, "op-2", "维护期2")
	if _, err := svc.Publish(ctx, reqBadCAS); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for stale expected_version, got %v", err)
	}

	// 5. 正确 expected_version=1 发布 version=2。
	req2 := sampleShieldPublishReq("t1", "night-maint", 1, "op-2", "维护期2")
	rel2, err := svc.Publish(ctx, req2)
	if err != nil {
		t.Fatalf("Publish v2 failed: %v", err)
	}
	if rel2.Version != 2 {
		t.Fatalf("expected version 2, got %d", rel2.Version)
	}

	// 6. 历史 Release 1 依然不可变可读；跨租户读取被隔离。
	gotV1, err := svc.GetRelease(ctx, Scope{TenantID: "t1", Kind: KindShield}, "night-maint", 1)
	if err != nil || gotV1.Spec.Policy.Spec.Rules[0].Then.Shield.Reason != "维护期1" {
		t.Fatalf("historical release v1 corrupted: %+v err=%v", gotV1, err)
	}
	if _, err := svc.GetRelease(ctx, Scope{TenantID: "t2", Kind: KindShield}, "night-maint", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant GetRelease expected ErrNotFound, got %v", err)
	}

	// 7. 再发布一条策略用于游标分页与热目录测试。
	if _, err := svc.Publish(ctx, sampleShieldPublishReq("t1", "p-second", 0, "op-s1", "第二个屏蔽")); err != nil {
		t.Fatalf("Publish p-second failed: %v", err)
	}
	page1, err := svc.List(ctx, Scope{TenantID: "t1", Kind: KindShield}, "", 1)
	if err != nil || len(page1.Items) != 1 || page1.Items[0].ID != "night-maint" || page1.Next != "night-maint" {
		t.Fatalf("unexpected page1: %+v err=%v", page1, err)
	}
	page2, err := svc.List(ctx, Scope{TenantID: "t1", Kind: KindShield}, page1.Next, 10)
	if err != nil || len(page2.Items) != 1 || page2.Items[0].ID != "p-second" || page2.Next != "" {
		t.Fatalf("unexpected page2: %+v err=%v", page2, err)
	}

	// 8. Tombstone 删除 night-maint (version 2 -> 3)。
	delRel, err := svc.Delete(ctx, DeleteRequest{
		SchemaVersion:   SchemaVersion,
		TenantID:        "t1",
		Kind:            KindShield,
		ID:              "night-maint",
		ExpectedVersion: 2,
		OperationID:     "op-del-1",
	})
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if !delRel.Deleted || delRel.Version != 3 {
		t.Fatalf("unexpected tombstone release: %+v", delRel)
	}
	// 删除从未发布的记录返回 ErrNotFound。
	if _, err := svc.Delete(ctx, DeleteRequest{
		SchemaVersion:   SchemaVersion,
		TenantID:        "t1",
		Kind:            KindShield,
		ID:              "never-published",
		ExpectedVersion: 1,
		OperationID:     "op-del-missing",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for deleting non-existent policy, got %v", err)
	}

	// 9. 热目录仅返回未删除的生效 Release。
	cat, err := svc.ListActiveReleases(ctx, "t1", KindShield)
	if err != nil {
		t.Fatalf("ListActiveReleases failed: %v", err)
	}
	if len(cat.Releases) != 1 || cat.Releases[0].ID != "p-second" || !strings.HasPrefix(cat.Digest, "sha256:") {
		t.Fatalf("unexpected catalog: %+v", cat)
	}
}

func TestServiceConcurrentCASPublish(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore())
	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := 0
	conflicts := 0

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := sampleShieldPublishReq("t1", "race-policy", 0, fmt.Sprintf("op-%d", idx), fmt.Sprintf("reason-%d", idx))
			_, err := svc.Publish(ctx, req)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, ErrConflict):
				conflicts++
			default:
				t.Errorf("unexpected error from worker %d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if succeeded != 1 || conflicts != workers-1 {
		t.Fatalf("expected exactly 1 success and %d conflicts, got succeeded=%d conflicts=%d", workers-1, succeeded, conflicts)
	}
}

// fakeESServer 模拟 Elasticsearch 8.x 单对象 _index_template、_doc（create/if_seq_no/if_primary_term）与 _search。
type fakeESServer struct {
	mu           sync.Mutex
	templates    map[string]bool
	indices      map[string]map[string]fakeESDoc
	failNextList bool
}

type fakeESDoc struct {
	seq     int64
	term    int64
	id      string
	payload json.RawMessage
}

func newFakeESServer() *fakeESServer {
	return &fakeESServer{
		templates: make(map[string]bool),
		indices:   make(map[string]map[string]fakeESDoc),
	}
}

func (s *fakeESServer) Perform(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	s.serveHTTP(rec, req)
	return rec.Result(), nil
}

func (s *fakeESServer) Close() {}

func (s *fakeESServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	path := r.URL.Path
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.HasPrefix(path, "/_index_template/") && r.Method == http.MethodPut {
		s.templates[strings.TrimPrefix(path, "/_index_template/")] = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"acknowledged":true}`))
		return
	}

	trimmed := strings.TrimPrefix(path, "/")
	parts := strings.Split(trimmed, "/")
	index := parts[0]

	// 创建索引 PUT /<index>
	if len(parts) == 1 && r.Method == http.MethodPut {
		if _, exists := s.indices[index]; exists {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"resource_already_exists_exception"}}`))
			return
		}
		s.indices[index] = make(map[string]fakeESDoc)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"acknowledged":true}`))
		return
	}

	// 单文档 GET/PUT /<index>/_doc/<id>
	if len(parts) == 3 && parts[1] == "_doc" {
		docID, _ := url.PathUnescape(parts[2])
		col := s.indices[index]
		if col == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			doc, ok := col[docID]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"_seq_no":       doc.seq,
				"_primary_term": doc.term,
				"_source":       map[string]any{"id": doc.id, "payload": doc.payload},
			})
			return
		}
		if r.Method == http.MethodPut {
			var docBody struct {
				ID      string          `json:"id"`
				Payload json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal(body, &docBody); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			q := r.URL.Query()
			existing, exists := col[docID]
			if q.Get("op_type") == "create" {
				if exists {
					w.WriteHeader(http.StatusConflict)
					return
				}
				col[docID] = fakeESDoc{seq: 1, term: 1, id: docBody.ID, payload: docBody.Payload}
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"result":"created"}`))
				return
			}
			wantSeq, _ := strconv.ParseInt(q.Get("if_seq_no"), 10, 64)
			wantTerm, _ := strconv.ParseInt(q.Get("if_primary_term"), 10, 64)
			if !exists || existing.seq != wantSeq || existing.term != wantTerm {
				w.WriteHeader(http.StatusConflict)
				return
			}
			col[docID] = fakeESDoc{seq: existing.seq + 1, term: 1, id: docBody.ID, payload: docBody.Payload}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"result":"updated"}`))
			return
		}
	}

	// 搜索 POST /<index>/_search
	if len(parts) == 2 && parts[1] == "_search" && r.Method == http.MethodPost {
		if s.failNextList {
			s.failNextList = false
			_ = json.NewEncoder(w).Encode(map[string]any{
				"timed_out": false,
				"_shards":   map[string]any{"failed": 1},
				"hits":      map[string]any{"hits": []any{}},
			})
			return
		}
		var req struct {
			Size  int `json:"size"`
			Query struct {
				Bool struct {
					Filter []map[string]any `json:"filter"`
				} `json:"bool"`
			} `json:"query"`
		}
		_ = json.Unmarshal(body, &req)
		var prefix, after string
		for _, f := range req.Query.Bool.Filter {
			if p, ok := f["prefix"].(map[string]any); ok {
				prefix, _ = p["id"].(string)
			}
			if rg, ok := f["range"].(map[string]any); ok {
				if idr, ok := rg["id"].(map[string]any); ok {
					after, _ = idr["gt"].(string)
				}
			}
		}
		col := s.indices[index]
		keys := make([]string, 0, len(col))
		for k := range col {
			if strings.HasPrefix(k, prefix) && (after == "" || k > after) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if req.Size > 0 && len(keys) > req.Size {
			keys = keys[:req.Size]
		}
		hits := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			hits = append(hits, map[string]any{
				"_source": map[string]any{"id": col[k].id, "payload": col[k].payload},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"timed_out": false,
			"_shards":   map[string]any{"failed": 0},
			"hits":      map[string]any{"hits": hits},
		})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestESStoreFullPublishFlowAndIdempotentSchema(t *testing.T) {
	srv := newFakeESServer()

	ctx := context.Background()
	store := NewESStoreWithTransport(srv, "testlinkd", 1, 0)
	defer func() { _ = store.Close() }()

	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema failed: %v", err)
	}
	// 再次调用 EnsureSchema 应幂等处理 resource_already_exists_exception。
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("idempotent EnsureSchema failed: %v", err)
	}

	if got := store.IndexName(CollectionRecords); got != "testlinkd-policies-v2-records" {
		t.Fatalf("unexpected records index name: %q", got)
	}
	if got := store.IndexName(CollectionReleases); got != "testlinkd-policies-v2-releases" {
		t.Fatalf("unexpected releases index name: %q", got)
	}
	if got := store.IndexName(CollectionOps); got != "testlinkd-policies-v2-ops" {
		t.Fatalf("unexpected ops index name: %q", got)
	}

	svc := NewService(store)
	rel1, err := svc.Publish(ctx, sampleShieldPublishReq("t1", "es-p1", 0, "es-op-1", "ES 首次发布"))
	if err != nil || rel1.Version != 1 {
		t.Fatalf("ES Publish v1 failed: rel=%+v err=%v", rel1, err)
	}
	rel2, err := svc.Publish(ctx, sampleShieldPublishReq("t1", "es-p1", 1, "es-op-2", "ES 二次发布"))
	if err != nil || rel2.Version != 2 {
		t.Fatalf("ES Publish v2 failed: rel=%+v err=%v", rel2, err)
	}
	// 过期 CAS 必须返回 ErrConflict。
	if _, err := svc.Publish(ctx, sampleShieldPublishReq("t1", "es-p1", 1, "es-op-3", "过期版本")); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale ES CAS, got %v", err)
	}
	cat, err := svc.ListActiveReleases(ctx, "t1")
	if err != nil || len(cat.Releases) != 1 || cat.Releases[0].Version != 2 {
		t.Fatalf("ES ListActiveReleases unexpected: %+v err=%v", cat, err)
	}
	// 部分分片失败时 List 必须整体返回 ErrUnavailable，禁止返回不完整列表。
	srv.mu.Lock()
	srv.failNextList = true
	srv.mu.Unlock()
	if _, err := svc.List(ctx, Scope{TenantID: "t1", Kind: KindShield}, "", 10); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on partial ES shard failure, got %v", err)
	}
}
