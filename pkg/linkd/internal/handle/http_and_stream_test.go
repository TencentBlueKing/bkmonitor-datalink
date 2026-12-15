// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package handle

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

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/config"
	"linkd/internal/handle/storage"
	"linkd/internal/internaltoken"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPActionExecutorAuthAndResponseLimit(t *testing.T) {
	ctx := context.Background()
	tk, err := internaltoken.New("test-exec-secret", nil)
	if err != nil {
		t.Fatalf("internaltoken.New: %v", err)
	}

	var mode string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := tk.VerifyHeader(r.Header); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Bk-Tenant-Id") != "t1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch mode {
		case "oversize":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		case "server_err":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ActionExecuteResponse{
				Outcome: OutcomeAccepted,
				ExternalRef: &ExternalTaskRef{
					Provider:   "kac",
					ExternalID: "EXT-100",
					Status:     "running",
				},
			})
		}
	})

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}

	exec, err := NewHTTPActionExecutor(config.HandleActionExecutorConfig{
		Provider:         config.ActionExecutorProviderKAC,
		Endpoint:         "http://action-executor.local/kac/internal/linkd/action-execute/",
		TimeoutSeconds:   5,
		MaxResponseBytes: 1024,
		JWT:              config.JWTConfig{SecretKey: "test-exec-secret", Username: "admin"},
	}, client)
	if err != nil {
		t.Fatalf("NewHTTPActionExecutor: %v", err)
	}

	req := ActionExecuteRequest{
		BKTenantID: "t1",
		AlertID:    "a1",
		ActionID:   "act1",
		StepID:     "step1",
		Capability: CapabilityCreateTicket,
	}

	resp, err := exec.Execute(ctx, req)
	if err != nil || resp.Outcome != OutcomeAccepted || resp.ExternalRef == nil || resp.ExternalRef.ExternalID != "EXT-100" {
		t.Fatalf("unexpected normal response: %+v err=%v", resp, err)
	}

	mode = "oversize"
	if _, err := exec.Execute(ctx, req); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}

	mode = "server_err"
	resp500, err := exec.Execute(ctx, req)
	if err == nil || resp500.Outcome != OutcomeUnknown {
		t.Fatalf("expected OutcomeUnknown on HTTP 500, got %+v err=%v", resp500, err)
	}
}

type staticCallbackVerifier struct{ secret string }

func (v staticCallbackVerifier) Verify(r *http.Request, _ []byte) error {
	if r.Header.Get("X-Callback-Secret") != v.secret {
		return errors.New("bad signature")
	}
	return nil
}

func TestCallbackWaitsForStepAndSettlesOnReplay(t *testing.T) {
	ctx := t.Context()
	memory := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: memory, Alerts: alerts, Updater: alerts})
	if err != nil {
		t.Fatal(err)
	}
	event := CallbackEvent{BKTenantID: "tenant", Provider: "itsm", ExternalID: "INC-1", EventID: "done", Status: "succeeded"}
	first, err := orch.HandleCallback(ctx, event)
	if err != nil || !first.Pending || first.Duplicate {
		t.Fatalf("early callback = %+v, %v", first, err)
	}
	if _, _, err := memory.FreezeDecision(ctx, storage.ExecuteDecisionRecord{
		BKTenantID: "tenant", AlertID: "alert", ActionID: "create", Action: string(ActionCreateTicket),
		Status: DecisionStatusRunning, Matched: true,
		FrozenPlanJSON: `{"matched":true,"rule":{"action":"create_ticket"}}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := memory.CreateStepExecution(ctx, storage.StepExecutionRecord{
		BKTenantID: "tenant", AlertID: "alert", ActionID: "create", StepID: "ticket", OperationID: "op",
		ActionType: string(ActionCreateTicket), Status: StepStatusRunning, ExternalProvider: "itsm", ExternalID: "INC-1",
	}); err != nil {
		t.Fatal(err)
	}
	worker := &CallbackWorker{orch: orch}
	if count, err := worker.RunOnce(ctx, time.Now()); err != nil || count != 1 {
		t.Fatalf("callback recovery processed %d: %v", count, err)
	}
	final, err := orch.HandleCallback(ctx, event)
	if err != nil || final.Pending || !final.Duplicate || final.StepID != "ticket" {
		t.Fatalf("settled callback = %+v, %v", final, err)
	}
}

func TestDispositionOwnerFence(t *testing.T) {
	ctx := t.Context()
	store := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "t1", AlertID: "alert", Status: "active"})
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store: store, Alerts: alerts, Updater: alerts, OwnershipMode: OwnershipModeDual,
	})
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := internaltoken.New("test-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHTTPHandler(orch, HTTPHandlerOptions{InternalTokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, url, payload, user string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, url, strings.NewReader(payload))
		if user != "" {
			token, err := tokens.Sign(user)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(internaltoken.HeaderName, token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s got %d, want %d; body %s", method, url, rec.Code, wantStatus, rec.Body.String())
		}
		return rec
	}
	request(http.MethodPut, dispositionOwnerPath, `{"bk_tenant_id":"t1","alert_id":"alert","owner":"linkd"}`, "", http.StatusUnauthorized)
	request(http.MethodPut, dispositionOwnerPath, `{"bk_tenant_id":"t1","alert_id":"alert","owner":"linkd"}`, "other", http.StatusUnauthorized)
	trigger := TriggerRequest{BKTenantID: "t1", AlertID: "alert", ActionID: "trigger"}
	if _, err := orch.HandleTrigger(ctx, trigger); !errors.Is(err, ErrOwnershipPending) {
		t.Fatalf("unbound trigger: %v", err)
	}
	const command = `{"bk_tenant_id":"t1","alert_id":"alert","operation_id":"op","operator":"alice","action":"claim"}`
	request(http.MethodPost, "/internal/handle/disposition-operation", command, "kac", http.StatusServiceUnavailable)
	request(http.MethodPut, dispositionOwnerPath, `{"bk_tenant_id":"t1","alert_id":"alert","owner":"kac"}`, "kac", http.StatusOK)
	request(http.MethodPut, dispositionOwnerPath, `{"bk_tenant_id":"t1","alert_id":"alert","owner":"linkd"}`, "kac", http.StatusOK)
	for tenant, want := range map[string]string{"t1": OwnerKAC, "t2": ""} {
		rec := request(http.MethodGet, dispositionOwnerPath+"?bk_tenant_id="+tenant+"&alert_id=alert", "", "kac", http.StatusOK)
		var response struct {
			Owner string `json:"owner"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Owner != want {
			t.Fatalf("tenant %s: owner %q, want %q, error %v", tenant, response.Owner, want, err)
		}
	}
	request(http.MethodPost, "/internal/handle/disposition-operation", command, "kac", http.StatusConflict)
	result, err := orch.HandleTrigger(ctx, trigger)
	if err != nil || !result.OwnedByOther {
		t.Fatalf("KAC-owned alert was not skipped: %+v, %v", result, err)
	}
	view, err := alerts.GetAlertView(ctx, "t1", "alert")
	if err != nil || view.Disposal != nil {
		t.Fatalf("KAC-owned alert was mutated: %+v, %v", view, err)
	}
}

func TestHTTPHandlerEndpoints(t *testing.T) {
	ctx := context.Background()
	tk, err := internaltoken.New("http-internal-secret", nil)
	if err != nil {
		t.Fatalf("internaltoken.New: %v", err)
	}
	authHeader, err := tk.Sign("admin")
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(
		AlertView{BKTenantID: "t1", AlertID: "a-http-1", Status: "active", Title: "HTTP Test", Disposal: &AlertDisposal{Status: DisposalStatusUnassigned}},
		AlertView{BKTenantID: "t1", AlertID: "a-http-tkt", Status: "active", Title: "HTTP Ticket"},
	)
	closer := &fakeCloser{}
	exec := &fakeActionExecutor{
		fn: func(_ ActionExecuteRequest) (ActionExecuteResponse, error) {
			return ActionExecuteResponse{
				Outcome:     OutcomeAccepted,
				ExternalRef: &ExternalTaskRef{Provider: "itsm", ExternalID: "INC-HTTP-1", Status: "running"},
			}, nil
		},
	}
	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{{
			PolicyID:           "pol-http-tkt",
			RuleID:             "r1",
			Priority:           10,
			Action:             ActionCreateTicket,
			CloseAlertOnFinish: true,
		}},
	}
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Closer:    closer,
		Executor:  exec,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	if _, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-http-tkt", ActionID: "act-http-tkt"}); err != nil {
		t.Fatalf("HandleTrigger: %v", err)
	}

	handler, err := NewHTTPHandler(orch, HTTPHandlerOptions{
		InternalTokens:   tk,
		CallbackVerifier: staticCallbackVerifier{secret: "cb-secret"},
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}

	// 1. 缺少 Internal-Token -> 401
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/disposition-operation", strings.NewReader(`{}`))
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recUnauth.Code)
	}

	// 2. 合法 claim 请求 -> 200
	opBody, _ := json.Marshal(DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-http-1",
		OperationID: "op-http-claim",
		Action:      ManualActionClaim,
		Operator:    "alice",
	})
	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/disposition-operation", bytes.NewReader(opBody))
	reqOK.Header.Set(internaltoken.HeaderName, authHeader)
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for claim, got %d body=%s", recOK.Code, recOK.Body.String())
	}

	// 3. 回调验签失败 -> 401
	cbBody, _ := json.Marshal(CallbackEvent{
		BKTenantID: "t1",
		Provider:   "itsm",
		ExternalID: "INC-HTTP-1",
		EventID:    "evt-http-1",
		Status:     "succeeded",
	})
	recBadSig := httptest.NewRecorder()
	reqBadSig := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/callbacks", bytes.NewReader(cbBody))
	handler.ServeHTTP(recBadSig, reqBadSig)
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad callback signature, got %d", recBadSig.Code)
	}

	// 4. 合法回调 -> 200 且工单关闭告警
	recCB := httptest.NewRecorder()
	reqCB := httptest.NewRequestWithContext(ctx, http.MethodPost, "/internal/handle/callbacks", bytes.NewReader(cbBody))
	reqCB.Header.Set("X-Callback-Secret", "cb-secret")
	handler.ServeHTTP(recCB, reqCB)
	if recCB.Code != http.StatusOK {
		t.Fatalf("expected 200 for callback, got %d body=%s", recCB.Code, recCB.Body.String())
	}
	var cbResp CallbackResponse
	if err := json.Unmarshal(recCB.Body.Bytes(), &cbResp); err != nil {
		t.Fatalf("decode callback response: %v", err)
	}
	if !cbResp.OK || cbResp.DisposalStatus != DisposalStatusTicketClosed {
		t.Fatalf("unexpected callback response: %+v", cbResp)
	}
}

type fakeStreamRedis struct {
	mu           sync.Mutex
	groupCreated bool
	busyGroup    bool
	batches      [][]redis.XMessage
	acked        []string
}

func (f *fakeStreamRedis) XGroupCreateMkStream(_ context.Context, _, _, _ string) *redis.StatusCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.groupCreated = true
	if f.busyGroup {
		return redis.NewStatusResult("", errors.New("BUSYGROUP Consumer Group name already exists"))
	}
	return redis.NewStatusResult("OK", nil)
}

func (f *fakeStreamRedis) XReadGroup(_ context.Context, _ *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.batches) == 0 {
		return redis.NewXStreamSliceCmdResult(nil, redis.Nil)
	}
	msgs := f.batches[0]
	f.batches = f.batches[1:]
	return redis.NewXStreamSliceCmdResult([]redis.XStream{{Stream: "linkd:handle:triggers", Messages: msgs}}, nil)
}

func (f *fakeStreamRedis) XAck(_ context.Context, _, _ string, ids ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, ids...)
	return redis.NewIntResult(int64(len(ids)), nil)
}

func (f *fakeStreamRedis) XAutoClaim(ctx context.Context, _ *redis.XAutoClaimArgs) *redis.XAutoClaimCmd {
	cmd := redis.NewXAutoClaimCmd(ctx)
	cmd.SetVal(nil, "0-0")
	return cmd
}

func TestStreamConsumerConsumeAndAckBehavior(t *testing.T) {
	ctx := context.Background()
	validBody, _ := json.Marshal(TriggerRequest{
		BKTenantID: "t1", AlertID: "a-ok", ActionID: "act-ok", TriggerCause: TriggerCauseActivated,
	})
	transientBody, _ := json.Marshal(TriggerRequest{
		BKTenantID: "t1", AlertID: "a-busy", ActionID: "act-busy", TriggerCause: TriggerCauseActivated,
	})

	fake := &fakeStreamRedis{
		busyGroup: true,
		batches: [][]redis.XMessage{{
			{ID: "1-0", Values: map[string]any{"body": string(validBody)}},
			{ID: "2-0", Values: map[string]any{"body": "not-json"}},            // 永久格式错误 -> ACK 丢弃
			{ID: "3-0", Values: map[string]any{"body": string(transientBody)}}, // 临时错误 -> 留 PEL 不 ACK
		}},
	}

	var handled []string
	var mu sync.Mutex
	consumer, err := newStreamConsumer(fake, config.HandleQueueConfig{Concurrency: 4}, "pod-1", func(_ context.Context, req TriggerRequest) (TriggerResult, error) {
		if req.AlertID == "a-busy" {
			return TriggerResult{}, ErrLeaseBusy
		}
		mu.Lock()
		handled = append(handled, req.AlertID)
		mu.Unlock()
		return TriggerResult{AlertID: req.AlertID}, nil
	}, nil)
	if err != nil {
		t.Fatalf("newStreamConsumer: %v", err)
	}

	if err := consumer.EnsureGroup(ctx); err != nil {
		t.Fatalf("EnsureGroup should ignore BUSYGROUP: %v", err)
	}
	count, err := consumer.ConsumeOnce(ctx)
	if err != nil || count != 3 {
		t.Fatalf("ConsumeOnce expected 3, got %d err=%v", count, err)
	}
	if len(handled) != 1 || handled[0] != "a-ok" {
		t.Fatalf("expected only a-ok handled, got %+v", handled)
	}
	// 1-0（成功）和 2-0（永久格式错误）应被 ACK，3-0（临时错误）应留在 PEL。
	if len(fake.acked) != 2 || !containsString(fake.acked, "1-0") || !containsString(fake.acked, "2-0") || containsString(fake.acked, "3-0") {
		t.Fatalf("unexpected acked IDs: %+v", fake.acked)
	}

	// 验证 Run(ctx) 优雅退出
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- consumer.Run(runCtx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run graceful shutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("StreamConsumer.Run did not exit promptly after context cancel")
	}
}
