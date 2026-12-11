// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/handle"
	handlestorage "linkd/internal/handle/storage"
	"linkd/internal/ingest"
	"linkd/internal/internaltoken"
	"linkd/internal/policyv2"
	"linkd/internal/store"
	"linkd/internal/store/memory"
)

type fakeHandleAlertStore struct {
	mu     sync.Mutex
	alerts map[string]handle.AlertView
}

func newFakeHandleAlertStore(items ...handle.AlertView) *fakeHandleAlertStore {
	s := &fakeHandleAlertStore{alerts: make(map[string]handle.AlertView, len(items))}
	for _, item := range items {
		s.alerts[item.BKTenantID+":"+item.AlertID] = item
	}
	return s
}

func (s *fakeHandleAlertStore) GetAlertView(_ context.Context, tenantID, alertID string) (handle.AlertView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.alerts[tenantID+":"+alertID]
	if !ok {
		return handle.AlertView{}, handle.ErrNotFound
	}
	return item, nil
}

func (s *fakeHandleAlertStore) UpdateAlertDisposal(_ context.Context, tenantID, alertID string, disposal handle.AlertDisposal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenantID + ":" + alertID
	item, ok := s.alerts[key]
	if !ok {
		return handle.ErrNotFound
	}
	copied := disposal
	item.Disposal = &copied
	s.alerts[key] = item
	return nil
}

type fakeHandleCloser struct{}

func (fakeHandleCloser) CloseAlert(_ context.Context, _ handle.CloseAlertCommand) error { return nil }

type fakeHandleExecutor struct{}

func (fakeHandleExecutor) Execute(_ context.Context, _ handle.ActionExecuteRequest) (handle.ActionExecuteResponse, error) {
	return handle.ActionExecuteResponse{
		Outcome: handle.OutcomeAccepted,
		ExternalRef: &handle.ExternalTaskRef{
			Provider:   "itsm",
			ExternalID: "INC-V2-001",
			Status:     "running",
		},
	}, nil
}

type fakeHandleEvaluator struct {
	rules []handle.MatchedHandleRule
}

func (f fakeHandleEvaluator) Evaluate(_ context.Context, _ handle.TriggerRequest, _ handle.AlertView) ([]handle.MatchedHandleRule, error) {
	return f.rules, nil
}

type headerCallbackVerifier struct {
	secret string
}

func (v headerCallbackVerifier) Verify(r *http.Request, _ []byte) error {
	if r.Header.Get("X-Callback-Secret") != v.secret {
		return errors.New("invalid callback signature")
	}
	return nil
}

func buildFullV2ControlPlane(t *testing.T) (http.Handler, *memory.Repository, *ingest.MemoryPublisher) {
	t.Helper()
	ctx := t.Context()

	// 1. Policy v2
	policyService := policyv2.NewService(policyv2.NewMemoryStore())
	policyHandler := policyv2.NewHandler(policyService, nil)

	// 2. Ingest v2
	resolver, err := ingest.NewMemorySourceResolver(
		ingest.SourceRoute{
			EventSourceID: "src_auth",
			BKTenantID:    "tenant-a",
			Enabled:       true,
			Topic:         "linkd_auth_events",
			Token:         "source-token-123",
		},
		ingest.SourceRoute{
			EventSourceID:  "src_anon",
			BKTenantID:     "tenant-a",
			Enabled:        true,
			Topic:          "linkd_anon_events",
			AllowAnonymous: true,
		},
	)
	if err != nil {
		t.Fatalf("NewMemorySourceResolver: %v", err)
	}
	publisher := ingest.NewMemoryPublisher()
	ingestService, err := ingest.NewService(resolver, publisher, ingest.Config{}, nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	ingestHandler, err := ingest.NewHandler(ingestService)
	if err != nil {
		t.Fatalf("ingest.NewHandler: %v", err)
	}

	// 3. Handle v2
	handleStore := handlestorage.NewMemoryStore()
	fakeAlerts := newFakeHandleAlertStore(
		handle.AlertView{
			BKTenantID: "tenant-a",
			AlertID:    "alert-op-1",
			Status:     "active",
			Title:      "CPU High",
			Disposal:   &handle.AlertDisposal{Status: handle.DisposalStatusUnassigned},
		},
		handle.AlertView{
			BKTenantID: "tenant-a",
			AlertID:    "alert-cb-1",
			Status:     "active",
			Title:      "Ticket Alert",
		},
	)
	orch, err := handle.NewOrchestrator(handle.OrchestratorDependencies{
		Store:   handleStore,
		Alerts:  fakeAlerts,
		Updater: fakeAlerts,
		Evaluator: fakeHandleEvaluator{rules: []handle.MatchedHandleRule{{
			PolicyID:           "pol-ticket",
			RuleID:             "r1",
			Priority:           10,
			Action:             handle.ActionCreateTicket,
			CloseAlertOnFinish: true,
		}}},
		Closer:   fakeHandleCloser{},
		Executor: fakeHandleExecutor{},
	})
	if err != nil {
		t.Fatalf("handle.NewOrchestrator: %v", err)
	}
	if _, err := orch.HandleTrigger(ctx, handle.TriggerRequest{
		BKTenantID: "tenant-a",
		AlertID:    "alert-cb-1",
		ActionID:   "act-cb-1",
	}); err != nil {
		t.Fatalf("HandleTrigger: %v", err)
	}
	tk, err := internaltoken.New("admin-secret", nil)
	if err != nil {
		t.Fatalf("internaltoken.New: %v", err)
	}
	handleHandler, err := handle.NewHTTPHandler(orch, handle.HTTPHandlerOptions{
		InternalTokens:   tk,
		CallbackVerifier: headerCallbackVerifier{secret: "cb-secret-xyz"},
	})
	if err != nil {
		t.Fatalf("handle.NewHTTPHandler: %v", err)
	}

	// 4. Repository (implements store.V2Store)
	repo := memory.New()

	api := &API{
		Config: config.DispatchConfig{
			JWT:         config.JWTConfig{SecretKey: "admin-secret", Username: "admin"},
			WorkerToken: "worker-token-secret",
		},
		PolicyV2Handler: policyHandler,
		IngestHandler:   ingestHandler,
		HandleHandler:   handleHandler,
		Repository:      repo,
	}
	return api.Handler(), repo, publisher
}

func TestControlPlaneV2PoliciesRoutesAndAuth(t *testing.T) {
	t.Parallel()
	handler, _, _ := buildFullV2ControlPlane(t)
	ctx := t.Context()

	bindings := []policyv2.FieldBinding{
		{Key: "severity", Path: "severity", Type: "text", Method: "path"},
	}
	policyDoc := map[string]any{
		"apiVersion": "kac.kingeye.io/v1alpha1",
		"kind":       "AlertShieldPolicy",
		"metadata": map[string]any{
			"id":      "shield-night",
			"name":    "夜间维护屏蔽",
			"enabled": true,
		},
		"scope": map[string]any{"space": "2"},
		"spec": map[string]any{
			"timezone":  "Asia/Shanghai",
			"timeBasis": "ingested_at",
			"rules": []any{
				map[string]any{
					"id": "r-maint",
					"when": map[string]any{
						"alert": map[string]any{
							"all": []any{
								map[string]any{"field": "severity", "op": "in", "values": []string{"warning", "info"}},
							},
						},
						"schedule": map[string]any{
							"windows": []any{
								map[string]any{"type": "daily", "startTime": "01:00:00", "endTime": "05:00:00"},
							},
						},
					},
					"then": map[string]any{
						"decision": "shield",
						"reason":   "例行维护",
					},
				},
			},
		},
	}
	putBody, err := json.Marshal(map[string]any{
		"schema_version":   2,
		"bk_tenant_id":     "tenant-a",
		"expected_version": 0,
		"operation_id":     "op-pub-1",
		"origin": map[string]any{
			"system":      "kac",
			"policy_type": "AlertShieldPolicy",
			"policy_id":   "shield-night",
			"snapshot_id": "snap-1",
		},
		"spec": map[string]any{
			"policy":          policyDoc,
			"updated_at":      time.Now().UTC().Format(time.RFC3339),
			"field_bindings":  bindings,
			"bindings_digest": policyv2.ComputeBindingsDigest(bindings),
		},
	})
	if err != nil {
		t.Fatalf("marshal publish request: %v", err)
	}

	// 1. 匿名调用管理接口 -> 401
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v2/policies/AlertShieldPolicy/shield-night", bytes.NewReader(putBody))
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("PUT policy without JWT status = %d, want 401", recUnauth.Code)
	}

	// 2. 管理 JWT 发布策略 -> 200/202
	recPut := httptest.NewRecorder()
	reqPut := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v2/policies/AlertShieldPolicy/shield-night", bytes.NewReader(putBody))
	reqPut.Header.Set("Internal-Token", testJWT(t, "admin-secret"))
	handler.ServeHTTP(recPut, reqPut)
	if recPut.Code != http.StatusOK && recPut.Code != http.StatusAccepted {
		t.Fatalf("PUT policy with JWT status = %d body=%s", recPut.Code, recPut.Body.String())
	}

	// 3. 读取策略 Record
	recGet := httptest.NewRecorder()
	reqGet := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v2/policies/AlertShieldPolicy/shield-night?bk_tenant_id=tenant-a", nil)
	reqGet.Header.Set("Internal-Token", testJWT(t, "admin-secret"))
	handler.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET policy status = %d body=%s", recGet.Code, recGet.Body.String())
	}

	// 4. 内部热目录接口必须校验 WorkerToken，不能用管理 JWT 替代
	recCatJWT := httptest.NewRecorder()
	reqCatJWT := httptest.NewRequestWithContext(ctx, http.MethodGet, "/internal/v2/policy-catalog?bk_tenant_id=tenant-a", nil)
	reqCatJWT.Header.Set("Internal-Token", testJWT(t, "admin-secret"))
	handler.ServeHTTP(recCatJWT, reqCatJWT)
	if recCatJWT.Code != http.StatusUnauthorized {
		t.Fatalf("GET /internal/v2/policy-catalog with JWT status = %d, want 401", recCatJWT.Code)
	}

	recCatWorker := httptest.NewRecorder()
	reqCatWorker := httptest.NewRequestWithContext(ctx, http.MethodGet, "/internal/v2/policy-catalog?bk_tenant_id=tenant-a", nil)
	reqCatWorker.Header.Set("Authorization", "Bearer worker-token-secret")
	handler.ServeHTTP(recCatWorker, reqCatWorker)
	if recCatWorker.Code != http.StatusOK {
		t.Fatalf("GET /internal/v2/policy-catalog with WorkerToken status = %d body=%s", recCatWorker.Code, recCatWorker.Body.String())
	}
	if !strings.Contains(recCatWorker.Body.String(), "shield-night") {
		t.Fatalf("catalog response missing published policy: %s", recCatWorker.Body.String())
	}
}

func TestControlPlaneV2IngestAuthBoundary(t *testing.T) {
	t.Parallel()
	handler, _, publisher := buildFullV2ControlPlane(t)
	ctx := t.Context()

	eventBody := `{
		"event_source_id": "src_auth",
		"title": "CPU High",
		"severity": "critical",
		"action": "triggered",
		"fingerprint": "fp-1",
		"extra_data": {"region": "ap-shanghai"}
	}`

	// 1. 不带管理 JWT，仅携带来源 Token -> 202 Accepted（不被管理 JWT 误拦）
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/ingest/events", strings.NewReader(eventBody))
	reqAuth.Header.Set("Authorization", "Bearer source-token-123")
	handler.ServeHTTP(recAuth, reqAuth)
	if recAuth.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v2/ingest/events status = %d body=%s", recAuth.Code, recAuth.Body.String())
	}

	// 2. 错误来源 Token -> 401（由 ingest.Handler 自身拒绝）
	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/event-sources/src_auth/events", strings.NewReader(`{"title":"CPU High","severity":"critical","action":"triggered"}`))
	reqBad.Header.Set("X-Source-Token", "wrong-token")
	handler.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v2/event-sources/src_auth/events with wrong token status = %d, want 401", recBad.Code)
	}

	// 3. 匿名来源不带任何 Token -> 202 Accepted
	recAnon := httptest.NewRecorder()
	reqAnon := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/event-sources/src_anon/events", strings.NewReader(`{"title":"Disk Full","severity":"warning","action":"triggered"}`))
	handler.ServeHTTP(recAnon, reqAnon)
	if recAnon.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v2/event-sources/src_anon/events status = %d body=%s", recAnon.Code, recAnon.Body.String())
	}

	if got := len(publisher.Messages()); got != 2 {
		t.Fatalf("published record count = %d, want 2", got)
	}
}

func TestControlPlaneV2HandleRoutesAndAuth(t *testing.T) {
	t.Parallel()
	handler, _, _ := buildFullV2ControlPlane(t)
	ctx := t.Context()

	opBody, _ := json.Marshal(handle.DispositionOperationRequest{
		BKTenantID:  "tenant-a",
		AlertID:     "alert-op-1",
		OperationID: "op-claim-1",
		Action:      handle.ManualActionClaim,
		Operator:    "alice",
	})

	// 1. /internal/handle/disposition-operation：WorkerToken 不应通过，必须走管理 JWT
	recWorker := httptest.NewRecorder()
	reqWorker := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/disposition-operation", bytes.NewReader(opBody))
	reqWorker.Header.Set("Authorization", "Bearer worker-token-secret")
	handler.ServeHTTP(recWorker, reqWorker)
	if recWorker.Code != http.StatusUnauthorized {
		t.Fatalf("disposition-operation with WorkerToken status = %d, want 401", recWorker.Code)
	}

	// 2. /internal/handle/disposition-operation：管理 JWT 通过
	recOp := httptest.NewRecorder()
	reqOp := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/disposition-operation", bytes.NewReader(opBody))
	reqOp.Header.Set("Internal-Token", testJWT(t, "admin-secret"))
	handler.ServeHTTP(recOp, reqOp)
	if recOp.Code != http.StatusOK {
		t.Fatalf("disposition-operation with JWT status = %d body=%s", recOp.Code, recOp.Body.String())
	}

	// 3. /internal/handle/callbacks：外部系统不带 WorkerToken/JWT，仅带回调签名头
	cbBody, _ := json.Marshal(handle.CallbackEvent{
		BKTenantID: "tenant-a",
		Provider:   "itsm",
		ExternalID: "INC-V2-001",
		EventID:    "evt-cb-1",
		Status:     "succeeded",
	})

	recCBBad := httptest.NewRecorder()
	reqCBBad := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/callbacks", bytes.NewReader(cbBody))
	reqCBBad.Header.Set("X-Callback-Secret", "wrong-secret")
	handler.ServeHTTP(recCBBad, reqCBBad)
	if recCBBad.Code != http.StatusUnauthorized {
		t.Fatalf("callbacks with wrong signature status = %d, want 401", recCBBad.Code)
	}

	recCBOK := httptest.NewRecorder()
	reqCBOK := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/callbacks", bytes.NewReader(cbBody))
	reqCBOK.Header.Set("X-Callback-Secret", "cb-secret-xyz")
	handler.ServeHTTP(recCBOK, reqCBOK)
	if recCBOK.Code != http.StatusOK {
		t.Fatalf("callbacks with valid signature status = %d body=%s", recCBOK.Code, recCBOK.Body.String())
	}
}

func TestControlPlaneV2SearchEventsAndAlerts(t *testing.T) {
	t.Parallel()
	handler, repo, _ := buildFullV2ControlPlane(t)
	ctx := t.Context()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	event := domain.Event{
		EventSourceVersion: 1,
		EventID:            "evt-v2-1",
		BKTenantID:         "tenant-a",
		BKBizID:            2,
		EventSourceID:      "src_demo",
		SourceName:         "Prometheus",
		Fingerprint:        "fp-v2-1",
		Title:              "MySQL Connection Spike",
		Content:            "active connections > 1000",
		Object:             "10.0.0.12",
		Severity:           "critical",
		Action:             domain.EventActionTriggered,
		OccurredAt:         now,
		ProducedAt:         now,
		ReceivedAt:         now,
		CreateAt:           now,
		SubjectSystem:      "cmdb",
		SubjectType:        "host",
		SubjectID:          "host-12",
		SubjectName:        "db-node-12",
		ExtraData:          domain.JSONObject{"region": json.RawMessage(`"ap-shanghai"`)},
		SourceRawData:      domain.JSONObject{},
		Evaluations:        []domain.EventEvaluation{{Severity: "critical", Action: domain.EventActionTriggered}},
		SourceEventID:      "src-evt-1",
		SourceAlertID:      "src-alert-1",
		Dimensions:         domain.DimensionMap{"ip": domain.NewStringScalar("10.0.0.12")},
		Labels:             domain.DimensionMap{"env": domain.NewStringScalar("prod")},
		DimensionInfo:      "ip=10.0.0.12",
		StrategyID:         "strategy-1",
		StrategyName:       "MySQL Alert",
		ModelID:            "cw-Host",
		ModelInstID:        "1001",
		ModelName:          "Host",
		ItemID:             "item-1",
		Item:               "connections",
		MetricID:           "mysql.connections",
	}
	if _, err := repo.CreateEvent(ctx, event); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	alert := domain.Alert{
		Revision:           1,
		EventSourceVersion: 1,
		AlertID:            "alert-v2-1",
		BKTenantID:         "tenant-a",
		BKBizID:            2,
		EventSourceID:      "src_demo",
		SourceName:         "Prometheus",
		Fingerprint:        "fp-v2-1",
		Title:              "MySQL Connection Spike",
		Content:            "active connections > 1000",
		Object:             "10.0.0.12",
		Severity:           "critical",
		Status:             domain.AlertStatusActive,
		ResponseState:      domain.AlertResponseStateActive,
		Disposal: &domain.AlertDisposal{
			Status:    domain.AlertDisposalStatusManual,
			Action:    "dispatch",
			Assignees: []string{"alice"},
			UpdatedAt: now,
		},
		TriggerEventID: "evt-v2-1",
		LatestEventID:  "evt-v2-1",
		LastOccurredAt: now,
		IngestedAt:     now,
		BeginAt:        now,
		CreateAt:       now,
		UpdateAt:       now,
		SubjectSystem:  "cmdb",
		SubjectType:    "host",
		SubjectID:      "host-12",
		SubjectName:    "db-node-12",
		ExtraData:      domain.JSONObject{"region": json.RawMessage(`"ap-shanghai"`)},
		Dimensions:     domain.DimensionMap{"ip": domain.NewStringScalar("10.0.0.12")},
		Labels:         domain.DimensionMap{"env": domain.NewStringScalar("prod")},
		EnrichStatus:   domain.EnrichStatusSucceeded,
		Enrich:         domain.JSONObject{"processors": json.RawMessage(`[]`)},
		SourceEventID:  "src-evt-1",
		SourceAlertID:  "src-alert-1",
		PolicyTagKeys:  []string{"tag-core"},
	}
	if _, err := repo.CreateAlert(ctx, alert); err != nil {
		t.Fatalf("CreateAlert: %v", err)
	}

	jwtToken := testJWT(t, "admin-secret")

	// 1. 匿名访问 v2 search -> 401
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/events/search", strings.NewReader(`{"bk_tenant_id":"tenant-a"}`))
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v2/events/search without JWT status = %d, want 401", recUnauth.Code)
	}

	// 2. 缺少 bk_tenant_id -> 400
	for _, endpoint := range []string{"/api/v2/events/search", "/api/v2/alerts/search"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{}`))
		req.Header.Set("Internal-Token", jwtToken)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s missing bk_tenant_id status = %d, want 400 body=%s", endpoint, rec.Code, rec.Body.String())
		}
	}

	// 3. 未知 JSON 字段 -> 400
	recUnknown := httptest.NewRecorder()
	reqUnknown := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/events/search", strings.NewReader(`{"bk_tenant_id":"tenant-a","unknown_field":1}`))
	reqUnknown.Header.Set("Internal-Token", jwtToken)
	handler.ServeHTTP(recUnknown, reqUnknown)
	if recUnknown.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/v2/events/search unknown field status = %d, want 400", recUnknown.Code)
	}

	// 4. Event v2 检索命中（带 extra_data_filters 与 query）
	recEvt := httptest.NewRecorder()
	reqEvt := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/events/search", strings.NewReader(`{
		"bk_tenant_id": "tenant-a",
		"query": "MySQL",
		"extra_data_filters": {"region": ["ap-shanghai"]}
	}`))
	reqEvt.Header.Set("Internal-Token", jwtToken)
	handler.ServeHTTP(recEvt, reqEvt)
	if recEvt.Code != http.StatusOK {
		t.Fatalf("POST /api/v2/events/search status = %d body=%s", recEvt.Code, recEvt.Body.String())
	}
	var evtRes store.EventSearchV2Result
	if err := json.Unmarshal(recEvt.Body.Bytes(), &evtRes); err != nil {
		t.Fatalf("unmarshal EventSearchV2Result: %v", err)
	}
	if len(evtRes.Items) != 1 || evtRes.Items[0].Event.EventID != "evt-v2-1" {
		t.Fatalf("unexpected event search result: %#v", evtRes)
	}

	// 5. Alert v2 检索命中（按 disposal_statuses / assignees / policy_tags）
	recAlert := httptest.NewRecorder()
	reqAlert := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/alerts/search", strings.NewReader(`{
		"bk_tenant_id": "tenant-a",
		"response_states": ["active"],
		"disposal_statuses": ["manual"],
		"assignees": ["alice"],
		"policy_tags": ["tag-core"]
	}`))
	reqAlert.Header.Set("Internal-Token", jwtToken)
	handler.ServeHTTP(recAlert, reqAlert)
	if recAlert.Code != http.StatusOK {
		t.Fatalf("POST /api/v2/alerts/search status = %d body=%s", recAlert.Code, recAlert.Body.String())
	}
	var alertRes store.AlertSearchV2Result
	if err := json.Unmarshal(recAlert.Body.Bytes(), &alertRes); err != nil {
		t.Fatalf("unmarshal AlertSearchV2Result: %v", err)
	}
	if len(alertRes.Items) != 1 || alertRes.Items[0].Alert.AlertID != "alert-v2-1" {
		t.Fatalf("unexpected alert search result: %#v", alertRes)
	}

	// 6. 其他租户查询隔离且 items 返回空数组 [] 而非 null
	recOther := httptest.NewRecorder()
	reqOther := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/alerts/search", strings.NewReader(`{"bk_tenant_id":"tenant-b"}`))
	reqOther.Header.Set("Internal-Token", jwtToken)
	handler.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK || !strings.Contains(recOther.Body.String(), `"items":[]`) {
		t.Fatalf("expected empty JSON array for tenant-b, status=%d body=%s", recOther.Code, recOther.Body.String())
	}

	// 7. 未注入 Repository/V2Store 时保持零破坏，返回 404
	bareAPI := (&API{
		Config: config.DispatchConfig{
			JWT:         config.JWTConfig{SecretKey: "admin-secret", Username: "admin"},
			WorkerToken: "worker-token-secret",
		},
	}).Handler()
	recNotFound := httptest.NewRecorder()
	reqNotFound := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/events/search", strings.NewReader(`{"bk_tenant_id":"tenant-a"}`))
	reqNotFound.Header.Set("Internal-Token", jwtToken)
	bareAPI.ServeHTTP(recNotFound, reqNotFound)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("bare API /api/v2/events/search status = %d, want 404", recNotFound.Code)
	}
}
