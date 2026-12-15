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
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle/storage"
	"linkd/internal/store"
)

type fakeAlertStore struct {
	mu     sync.RWMutex
	alerts map[string]AlertView
}

func newFakeAlertStore(alerts ...AlertView) *fakeAlertStore {
	m := make(map[string]AlertView, len(alerts))
	for _, a := range alerts {
		m[a.BKTenantID+"\x00"+a.AlertID] = a
	}
	return &fakeAlertStore{alerts: m}
}

func (f *fakeAlertStore) GetAlertView(_ context.Context, tenantID, alertID string) (AlertView, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	a, ok := f.alerts[tenantID+"\x00"+alertID]
	if !ok {
		return AlertView{}, ErrNotFound
	}
	if a.Disposal != nil {
		d := *a.Disposal
		a.Disposal = &d
	}
	return a, nil
}

func (f *fakeAlertStore) UpdateAlertDisposal(_ context.Context, tenantID, alertID string, disposal AlertDisposal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := tenantID + "\x00" + alertID
	a, ok := f.alerts[key]
	if !ok {
		return ErrNotFound
	}
	d := disposal
	a.Disposal = &d
	f.alerts[key] = a
	return nil
}

func (f *fakeAlertStore) get(tenantID, alertID string) AlertView {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.alerts[tenantID+"\x00"+alertID]
}

type fakeEvaluator struct {
	mu    sync.Mutex
	rules []MatchedHandleRule
	calls int
}

func (e *fakeEvaluator) Evaluate(_ context.Context, _ TriggerRequest, _ AlertView) ([]MatchedHandleRule, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	return append([]MatchedHandleRule(nil), e.rules...), nil
}

type fakeCloser struct {
	mu   sync.Mutex
	cmds []CloseAlertCommand
	err  error
}

func (c *fakeCloser) CloseAlert(_ context.Context, cmd CloseAlertCommand) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.cmds = append(c.cmds, cmd)
	return nil
}

type fakeActionExecutor struct {
	mu   sync.Mutex
	reqs []ActionExecuteRequest
	fn   func(req ActionExecuteRequest) (ActionExecuteResponse, error)
}

func (e *fakeActionExecutor) Execute(_ context.Context, req ActionExecuteRequest) (ActionExecuteResponse, error) {
	e.mu.Lock()
	e.reqs = append(e.reqs, req)
	fn := e.fn
	e.mu.Unlock()
	if fn == nil {
		return ActionExecuteResponse{Outcome: OutcomeRejected, Reason: "no mock"}, nil
	}
	return fn(req)
}

type fakeNotifier struct {
	mu         sync.Mutex
	sent       []NotifyMessage
	failTarget map[string]int
}

func (n *fakeNotifier) Send(_ context.Context, msg NotifyMessage) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.failTarget != nil && n.failTarget[msg.Recipient] > 0 {
		n.failTarget[msg.Recipient]--
		return fmt.Errorf("channel error for %s", msg.Recipient)
	}
	n.sent = append(n.sent, msg)
	return nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestDispositionNotificationRollupRetriesFailedChannelAndProjection(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	mem := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active",
		Disposal: &AlertDisposal{Status: DisposalStatusWaiting, OperationID: "dispatch", Assignees: []string{"alice", "bob"}}})
	notifier := &fakeNotifier{failTarget: map[string]int{"bob": 1}}
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: mem, Alerts: alerts, Updater: alerts, Notifier: notifier})
	if err != nil {
		t.Fatal(err)
	}
	needNotify := true
	req := DispositionOperationRequest{BKTenantID: "tenant", AlertID: "alert", OperationID: "dispatch", Operator: "admin",
		Action: ManualActionManualDispatch, NeedNotify: &needNotify,
		NotifyRecipients: []NotifyRecipient{{Username: "alice", Channel: "email"}, {Username: "bob", Channel: "sms"}}}
	if err := orch.completeManualOutputs(ctx, req, storage.OperationReceiptRecord{ReceiptKey: "dispatch", CreatedAt: now}, DispositionOperationResponse{}); err != nil {
		t.Fatal(err)
	}
	worker := &NotifyWorker{orch: orch, batchSize: 10, concurrency: 1}
	if _, err := worker.RunOnce(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := alerts.get("tenant", "alert").Disposal.NotifyStatus; got != "partial_failure" {
		t.Fatalf("initial notification status = %q", got)
	}
	if _, err := worker.RunOnce(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := alerts.get("tenant", "alert").Disposal.NotifyStatus; got != "success" {
		t.Fatalf("retried notification status = %q", got)
	}
	if len(notifier.sent) != 2 || notifier.sent[0].Recipient != "alice" || notifier.sent[1].Recipient != "bob" {
		t.Fatalf("unexpected deliveries: %+v", notifier.sent)
	}
}

func TestDualModeRegistersNativeCreationAndPreservesLegacyOwner(t *testing.T) {
	ctx := t.Context()
	mem := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "new", Status: "active"})
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: mem, Alerts: alerts, Updater: alerts, OwnershipMode: OwnershipModeDual,
		Evaluator: &fakeEvaluator{rules: []MatchedHandleRule{{Action: ActionAutoHeal, NeedApproval: true,
			Approvers: AssigneeSelector{Users: []string{"alice"}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.ownership.BindOwner(ctx, "tenant", "legacy", OwnerKAC); err != nil {
		t.Fatal(err)
	}
	unknown := TriggerRequest{BKTenantID: "tenant", AlertID: "new", ActionID: "creation"}
	if _, err := orch.HandleTrigger(ctx, unknown); !errors.Is(err, ErrOwnershipPending) {
		t.Fatalf("legacy trigger without a creation fact: %v", err)
	}
	legacy := TriggerRequest{BKTenantID: "tenant", AlertID: "legacy", ActionID: "legacy", NewNativeAlert: true}
	if result, err := orch.HandleTrigger(ctx, legacy); err != nil || !result.OwnedByOther {
		t.Fatalf("pre-pinned alert: %+v, %v", result, err)
	}
	registration := unknown
	registration.ActionID = "register"
	registration.TriggerCause = TriggerCauseOwnerRegistration
	registration.NewNativeAlert = true
	if _, err := orch.HandleTrigger(ctx, registration); err != nil {
		t.Fatal(err)
	}
	if alerts.get("tenant", "new").Disposal != nil {
		t.Fatal("registration alone must not start a policy")
	}
	result, err := orch.HandleTrigger(ctx, unknown)
	if err != nil || result.DisposalStatus != DisposalStatusApproval {
		t.Fatalf("new alert: %+v, %v", result, err)
	}
}

func TestManualHealUsesFrozenNotificationRecipients(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			ctx := t.Context()
			mem := storage.NewMemoryStore()
			alerts := newFakeAlertStore(AlertView{BKTenantID: "t1", AlertID: "a", Status: "active"})
			executor := &fakeActionExecutor{fn: func(_ ActionExecuteRequest) (ActionExecuteResponse, error) {
				return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: "task"}}, nil
			}}
			orch, err := NewOrchestrator(OrchestratorDependencies{Store: mem, Alerts: alerts, Updater: alerts, Executor: executor})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
				BKTenantID: "t1", AlertID: "a", OperationID: "op", Operator: "alice", Action: ManualActionManualHeal,
				HealFlowID: "12", NeedNotify: &enabled, NotifyRecipients: []NotifyRecipient{{Username: "bob", Channel: "email"}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := orch.HandleCallback(ctx, CallbackEvent{BKTenantID: "t1", Provider: "sops", ExternalID: "task", EventID: "done", Status: "succeeded"}); err != nil {
				t.Fatal(err)
			}
			records, err := mem.ListNotificationsByAlert(ctx, "t1", "a")
			if err != nil {
				t.Fatal(err)
			}
			if !enabled && len(records) != 0 {
				t.Fatalf("disabled notifications: %+v", records)
			}
			if enabled && (len(records) != 2 || records[1].Scene != "self_heal_finish" || records[1].Recipient != "bob" || records[1].Channel != "email") {
				t.Fatalf("expected start and completion notifications for the frozen recipient: %+v", records)
			}
		})
	}
}

func TestFailedHealFormIsBoundToOwnerAndTenant(t *testing.T) {
	ctx := t.Context()
	mem := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "t1", AlertID: "a", Status: "active"})
	executor := &fakeActionExecutor{fn: func(_ ActionExecuteRequest) (ActionExecuteResponse, error) {
		return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: "task"}}, nil
	}}
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: mem, Alerts: alerts, Updater: alerts, Executor: executor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID: "t1", AlertID: "a", OperationID: "op", Operator: "alice", Action: ManualActionManualHeal,
		HealFlowID: "12", ExecParams: map[string]any{"target": "host1", "_operator": "alice"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.failedHealForm(ctx, "t1", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("running workflow appeared as failed: %v", err)
	}
	if _, err := orch.HandleCallback(ctx, CallbackEvent{BKTenantID: "t1", Provider: "sops", ExternalID: "task", EventID: "failed", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	form, err := orch.failedHealForm(ctx, "t1", "a")
	if err != nil || form["auto_execute_id"] != "12" || form["auto_execute_retry_time"] != 0 {
		t.Fatalf("failed workflow form: %+v, %v", form, err)
	}
	if params := form["params"].(map[string]any); len(params) != 1 || params["target"] != "host1" {
		t.Fatalf("unexpected exposed fields: %+v", params)
	}
	if _, err := orch.failedHealForm(ctx, "t2", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant lookup returned: %v", err)
	}
}

func TestLegacyResponsePreservesConcurrentDispatchAssignees(t *testing.T) {
	ctx := t.Context()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active",
		Disposal: &AlertDisposal{Status: DisposalStatusWaiting, Assignees: []string{"alice"}}})
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: storage.NewMemoryStore(), Alerts: alerts, Updater: alerts})
	if err != nil {
		t.Fatal(err)
	}
	res, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID: "tenant", AlertID: "alert", OperationID: "only-response", Operator: "admin", Action: ManualActionOnlyResponse,
	})
	if err != nil || len(res.Assignees) != 2 || res.Assignees[0] != "alice" || res.Assignees[1] != "admin" {
		t.Fatalf("legacy response lost the assigned user: %+v, %v", res, err)
	}
}

func TestDelayedActivationDoesNotOverwriteManualDisposition(t *testing.T) {
	ctx := t.Context()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
	memory := storage.NewMemoryStore()
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: memory, Alerts: alerts, Updater: alerts, OwnershipMode: OwnershipModeDual})
	if err != nil {
		t.Fatal(err)
	}
	trigger := TriggerRequest{BKTenantID: "tenant", AlertID: "alert", ActionID: "first"}
	if _, err := orch.HandleTrigger(ctx, trigger); !errors.Is(err, ErrOwnershipPending) {
		t.Fatalf("unbound trigger: %v", err)
	}
	if _, err := orch.ownership.BindOwner(ctx, "tenant", "alert", OwnerLinkd); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{BKTenantID: "tenant", AlertID: "alert", OperationID: "claim", Operator: "alice", Action: ManualActionClaim}); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.HandleTrigger(ctx, trigger); err != nil {
		t.Fatal(err)
	}
	if disposal := alerts.get("tenant", "alert").Disposal; disposal.Status != DisposalStatusManual || disposal.Responder != "alice" {
		t.Fatalf("activation overwrote claim: %+v", disposal)
	}
}

type closeWithInterruptedOutput struct {
	alerts   *fakeAlertStore
	commands []CloseAlertCommand
}

func (c *closeWithInterruptedOutput) CloseAlert(_ context.Context, cmd CloseAlertCommand) error {
	c.commands = append(c.commands, cmd)
	a := c.alerts.get(cmd.BKTenantID, cmd.AlertID)
	a.EndOperationID, a.Status = cmd.OperationID, "closed"
	c.alerts.alerts[cmd.BKTenantID+"\x00"+cmd.AlertID] = a
	if len(c.commands) == 1 {
		return errors.New("projection failed")
	}
	return nil
}

func TestManualCloseResumesLifecycleOutputWithOriginalCommand(t *testing.T) {
	ctx := t.Context()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
	closer := &closeWithInterruptedOutput{alerts: alerts}
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: storage.NewMemoryStore(), Alerts: alerts, Updater: alerts, Closer: closer})
	if err != nil {
		t.Fatal(err)
	}
	req := DispositionOperationRequest{BKTenantID: "tenant", AlertID: "alert", OperationID: "close", Operator: "alice", Action: ManualActionManualClose}
	if _, err := orch.ApplyDispositionOperation(ctx, req); err == nil {
		t.Fatal("partial close was confirmed")
	}
	result, err := orch.ApplyDispositionOperation(ctx, req)
	if err != nil || !result.Confirmed || len(closer.commands) != 2 || closer.commands[0] != closer.commands[1] {
		t.Fatalf("replayed close: %+v, %v, commands %+v", result, err, closer.commands)
	}
	if disposal := alerts.get("tenant", "alert").Disposal; disposal.Status != DisposalStatusManualClosed || disposal.Responder != "alice" {
		t.Fatalf("close projection missing: %+v", disposal)
	}
}

func TestHealSettlementRetriesCloseAfterProjectionFailure(t *testing.T) {
	ctx := t.Context()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
	closer := &closeWithInterruptedOutput{alerts: alerts}
	executor := &fakeActionExecutor{fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
		if req.Capability != CapabilityStartHeal {
			return ActionExecuteResponse{}, fmt.Errorf("unexpected capability %s", req.Capability)
		}
		return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: "task-1"}}, nil
	}}
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: storage.NewMemoryStore(), Alerts: alerts, Updater: alerts, Closer: closer, Executor: executor})
	if err != nil {
		t.Fatal(err)
	}
	_, err = orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{BKTenantID: "tenant", AlertID: "alert", OperationID: "heal", Operator: "alice", Action: ManualActionManualHeal, HealFlowID: "x", CloseAfterHealing: true})
	if err != nil {
		t.Fatal(err)
	}
	callback := CallbackEvent{BKTenantID: "tenant", Provider: "sops", ExternalID: "task-1", EventID: "done", Status: "succeeded"}
	if _, err := orch.HandleCallback(ctx, callback); err == nil {
		t.Fatal("partial settlement acknowledged")
	}
	settled, err := orch.HandleCallback(ctx, callback)
	if err != nil || settled.DisposalStatus != DisposalStatusHealClosed || len(closer.commands) != 2 || closer.commands[0] != closer.commands[1] {
		t.Fatalf("retry settlement: %+v, %v, commands %+v", settled, err, closer.commands)
	}
}

func TestLateTicketResultKeepsOriginalCloseAndCompletesMissingFact(t *testing.T) {
	ctx := t.Context()
	mem := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
	executor := &fakeActionExecutor{fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
		switch req.Capability {
		case CapabilityCreateTicket, CapabilityQueryTicket:
			return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "itsm", ExternalID: "T1", Status: "running"}}, nil
		default:
			return ActionExecuteResponse{}, fmt.Errorf("unexpected capability %s", req.Capability)
		}
	}}
	var facts []domain.AlertLog
	orch, err := NewOrchestrator(OrchestratorDependencies{Store: mem, Alerts: alerts, Updater: alerts, Executor: executor,
		AlertLogAppender: func(_ context.Context, log domain.AlertLog) (store.AppendAlertLogResult, error) {
			if log.OperationKind == domain.OperationKindKACAutoOrderingFinish {
				facts = append(facts, log)
				if len(facts) == 1 {
					return store.AppendAlertLogResult{}, errors.New("temporarily failed to append")
				}
			}
			return store.AppendAlertLogResult{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := DispositionOperationRequest{BKTenantID: "tenant", AlertID: "alert", OperationID: "ticket", Operator: "alice",
		Action: ManualActionManualTicket, TicketSystemID: "1", TicketFlowID: "flow"}
	if _, err := orch.ApplyDispositionOperation(ctx, req); err != nil {
		t.Fatal(err)
	}
	if active := alerts.get("tenant", "alert"); active.Disposal.OperationID != req.OperationID {
		t.Fatalf("running projection lost the original web operation: %+v", active.Disposal)
	}
	if result, err := orch.ApplyDispositionOperation(ctx, req); err != nil || !result.Idempotent || len(executor.reqs) != 1 {
		t.Fatalf("ticket replay response=%+v, error=%v, requests=%d", result, err, len(executor.reqs))
	}
	closed := alerts.get("tenant", "alert")
	closed.Status, closed.EndOperationID = "closed", "original-close"
	alerts.alerts["tenant\x00alert"] = closed
	worker := NewTicketPollingWorker(orch, time.Second, 10)
	if n, err := worker.RunOnce(ctx, orch.now().Add(time.Hour)); n != 1 || err != nil {
		t.Fatalf("expected to poll a running ticket for a closed alert: %d, %v", n, err)
	}
	callback := CallbackEvent{BKTenantID: "tenant", Provider: "itsm", ExternalID: "T1", EventID: "finished", Status: "succeeded"}
	if _, err := orch.HandleCallback(ctx, callback); err == nil {
		t.Fatal("callback confirmed with a missing result fact")
	}
	if n, err := worker.RunOnce(ctx, orch.now().Add(time.Hour)); n != 1 || err != nil {
		t.Fatalf("expected the worker to finish the previously accepted result: %d, %v", n, err)
	}
	steps, err := mem.ListStepsByAlert(ctx, "tenant", "alert")
	if err != nil || len(steps) != 1 || steps[0].Status != StepStatusSucceeded || steps[0].PendingOutcome != nil {
		t.Fatalf("settled steps: %+v, %v", steps, err)
	}
	if len(facts) != 2 || facts[0].LogID != facts[1].LogID || !facts[0].CreatedTime.Equal(facts[1].CreatedTime) ||
		alerts.get("tenant", "alert").EndOperationID != "original-close" {
		t.Fatalf("settlement altered the original alert or fact: %+v", facts)
	}
}

func TestManualTicketReadsClosePolicyOnFirstCompletion(t *testing.T) {
	for _, closeOnFinish := range []bool{true, false} {
		t.Run(fmt.Sprintf("close=%t", closeOnFinish), func(t *testing.T) {
			policy := !closeOnFinish
			policyReads := 0
			executor := &fakeActionExecutor{fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
				switch req.Capability {
				case CapabilityCreateTicket:
					return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "kac", ExternalID: "ticket-a"}}, nil
				case CapabilityTicketClosePolicy:
					policyReads++
					return ActionExecuteResponse{Outcome: OutcomeSucceeded, AnalysisResult: map[string]any{"close_on_finish": policy}}, nil
				default:
					return ActionExecuteResponse{}, fmt.Errorf("unexpected capability %s", req.Capability)
				}
			}}
			alerts := newFakeAlertStore(AlertView{BKTenantID: "tenant", AlertID: "alert", Status: "active"})
			closer := &fakeCloser{}
			orch, err := NewOrchestrator(OrchestratorDependencies{Store: storage.NewMemoryStore(), Alerts: alerts, Updater: alerts, Closer: closer, Executor: executor})
			if err != nil {
				t.Fatal(err)
			}
			response, err := orch.ApplyDispositionOperation(t.Context(), DispositionOperationRequest{
				BKTenantID: "tenant", AlertID: "alert", Operator: "alice", OperationID: "op", Action: ManualActionManualTicket,
				TicketSystemID: "1", TicketFlowID: "flow",
			})
			if err != nil || response.DisposalStatus != DisposalStatusTicket || policyReads != 0 {
				t.Fatalf("submission: %+v, %v, policy reads %d", response, err, policyReads)
			}
			policy = closeOnFinish
			callback := CallbackEvent{BKTenantID: "tenant", Provider: "kac", ExternalID: "ticket-a", EventID: "done", Status: "succeeded"}
			settled, err := orch.HandleCallback(t.Context(), callback)
			wantStatus, wantClose := DisposalStatusManual, 0
			if closeOnFinish {
				wantStatus, wantClose = DisposalStatusTicketClosed, 1
			}
			if err != nil || settled.DisposalStatus != wantStatus || len(closer.cmds) != wantClose {
				t.Fatalf("settlement: %+v, %v, closes %d", settled, err, len(closer.cmds))
			}
			policy = !closeOnFinish
			callback.EventID = "another-delivery"
			if _, err := orch.HandleCallback(t.Context(), callback); err != nil || len(closer.cmds) != wantClose || policyReads != 1 {
				t.Fatalf("repeat: %v, closes %d, policy reads %d", err, len(closer.cmds), policyReads)
			}
		})
	}
}

func TestOrchestratorAutoCloseAndIdempotentFreeze(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{
		BKTenantID: "t1",
		AlertID:    "a-close-1",
		Status:     "active",
		Severity:   "info",
		Title:      "Jitter",
		Object:     "10.0.0.9",
	})
	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{
			{
				PolicyID:        "pol-disp",
				PolicyVersion:   1,
				RuleID:          "r-disp",
				Priority:        10,
				Action:          ActionDispatch,
				PolicyUpdatedAt: clk.Now(),
				Assignees:       AssigneeSelector{Users: []string{"alice"}},
			},
			{
				PolicyID:        "pol-close",
				PolicyVersion:   2,
				RuleID:          "r-close",
				Priority:        10,
				Action:          ActionAutoClose,
				PolicyUpdatedAt: clk.Now(),
				Reason:          "known jitter on {{object}}",
				Notify: NotifyPlan{
					Scenes:  []string{"auto_resolve"},
					Methods: []string{"mail"},
				},
			},
		},
	}
	closer := &fakeCloser{}
	notifier := &fakeNotifier{}

	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Closer:    closer,
		Notifier:  notifier,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	req := TriggerRequest{
		BKTenantID:   "t1",
		AlertID:      "a-close-1",
		ActionID:     "act-1",
		TriggerCause: TriggerCauseActivated,
		EvaluatedAt:  clk.Now(),
	}
	res1, err := orch.HandleTrigger(ctx, req)
	if err != nil {
		t.Fatalf("HandleTrigger 1: %v", err)
	}
	if !res1.Matched || res1.Action != ActionAutoClose || res1.DisposalStatus != DisposalStatusAutoClosed {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	if len(closer.cmds) != 1 || closer.cmds[0].Reason != "known jitter on 10.0.0.9" {
		t.Fatalf("unexpected close commands: %+v", closer.cmds)
	}
	if len(notifier.sent) != 1 || notifier.sent[0].Scene != "auto_resolve" {
		t.Fatalf("expected 1 auto_resolve notification, got %+v", notifier.sent)
	}

	// 修改策略规则后重放同一 (bk_tenant_id, action_id)：必须复用已冻结决策，不重新求值、不重复关单/发通知。
	eval.rules = []MatchedHandleRule{
		{PolicyID: "pol-new", RuleID: "r-new", Priority: 1, Action: ActionDispatch, Assignees: AssigneeSelector{Users: []string{"bob"}}},
	}
	res2, err := orch.HandleTrigger(ctx, req)
	if err != nil {
		t.Fatalf("HandleTrigger replay: %v", err)
	}
	if !res2.ReusedFrozen || res2.PolicyID != "pol-close" || res2.Action != ActionAutoClose {
		t.Fatalf("expected frozen replay, got %+v", res2)
	}
	if eval.calls != 1 || len(closer.cmds) != 1 || len(notifier.sent) != 1 {
		t.Fatalf("idempotency violated: eval=%d close=%d notify=%d", eval.calls, len(closer.cmds), len(notifier.sent))
	}
}

func TestOrchestratorDispatchRemindersUpgradeAndManualOps(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(
		AlertView{BKTenantID: "t1", AlertID: "a-disp-1", Status: "active", Severity: "critical", Title: "Disk Full", Object: "10.0.0.2"},
		AlertView{BKTenantID: "t1", AlertID: "a-unassigned", Status: "active", Severity: "warning", Title: "No Assignee", Object: "10.0.0.3"},
	)
	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{
			{
				PolicyID:      "pol-dispatch",
				PolicyVersion: 1,
				RuleID:        "r-dispatch",
				Priority:      10,
				Action:        ActionDispatch,
				Assignees:     AssigneeSelector{Users: []string{"alice"}},
				Remark:        "check {{object}}",
				Notify: NotifyPlan{
					DelaySeconds:             60,
					Methods:                  []string{"wecom"},
					Robots:                   []RobotConfig{{Channel: "qy_weixin_robot", RobotID: "rob-1", AtType: "at_dispatch"}},
					NotResponseRemindMinutes: 15,
					NotCloseRemindMinutes:    60,
					Upgrade: &UpgradePolicy{
						AfterMinutes: 30,
						Assignees:    AssigneeSelector{Users: []string{"lead-bob"}},
					},
				},
			},
		},
	}
	closer := &fakeCloser{}
	notifier := &fakeNotifier{}
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Closer:    closer,
		Notifier:  notifier,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	// 1. 有分派人 -> waiting + 延迟首发通知（此时尚未发通知）
	res, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-disp-1", ActionID: "act-disp-1"})
	if err != nil || res.DisposalStatus != DisposalStatusWaiting {
		t.Fatalf("dispatch failed: res=%+v err=%v", res, err)
	}
	if len(notifier.sent) != 0 {
		t.Fatalf("delaySeconds=60 should delay initial notify, got %d sent", len(notifier.sent))
	}

	remWorker := NewReminderWorker(orch, 15*time.Second, 64)
	upgWorker := NewUpgradeWorker(orch, 15*time.Second, 64)

	// 2. 60 秒后延迟首发通知触发（wecom:alice + robot:rob-1）
	clk.Advance(65 * time.Second)
	n, err := remWorker.RunOnce(ctx, clk.Now())
	if err != nil || n != 1 || len(notifier.sent) != 2 {
		t.Fatalf("delay initial reminder failed: n=%d sent=%d err=%v", n, len(notifier.sent), err)
	}

	// 3. 15 分钟后未响应提醒触发
	clk.Advance(15 * time.Minute)
	n, err = remWorker.RunOnce(ctx, clk.Now())
	if err != nil || n != 1 {
		t.Fatalf("not_response reminder expected 1, got %d err=%v", n, err)
	}

	// 4. 30 分钟后超时升级触发，lead-bob 被并入 assignees 且发升级通知
	clk.Advance(15 * time.Minute)
	u, err := upgWorker.RunOnce(ctx, clk.Now())
	if err != nil || u != 1 {
		t.Fatalf("upgrade worker expected 1, got %d err=%v", u, err)
	}
	aView := alerts.get("t1", "a-disp-1")
	if !containsString(aView.Disposal.Assignees, "lead-bob") {
		t.Fatalf("expected lead-bob in upgraded assignees, got %+v", aView.Disposal.Assignees)
	}
	// 再次运行升级 Worker 不应重复升级
	u2, err := upgWorker.RunOnce(ctx, clk.Now())
	if err != nil || u2 != 0 {
		t.Fatalf("upgrade should not trigger twice: u2=%d err=%v", u2, err)
	}

	// 5. 处理人响应 -> manual，取消 not_response 提醒，但保留 not_close 提醒
	opResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-disp-1",
		OperationID: "op-respond-1",
		Action:      ManualActionRespond,
		Operator:    "alice",
	})
	if err != nil || opResp.DisposalStatus != DisposalStatusManual {
		t.Fatalf("respond failed: resp=%+v err=%v", opResp, err)
	}
	// 同 op_id 同参幂等，异参冲突
	opDup, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-disp-1",
		OperationID: "op-respond-1",
		Action:      ManualActionRespond,
		Operator:    "alice",
	})
	if err != nil || !opDup.Idempotent {
		t.Fatalf("expected idempotent replay, got %+v err=%v", opDup, err)
	}
	if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-disp-1",
		OperationID: "op-respond-1",
		Action:      ManualActionManualClose,
		Operator:    "alice",
	}); !errors.Is(err, ErrOperationConflict) {
		t.Fatalf("expected ErrOperationConflict, got %v", err)
	}

	// 6. 手动关闭 -> manual_closed，取消全部提醒，后续操作拒绝
	closeResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-disp-1",
		OperationID: "op-close-1",
		Action:      ManualActionManualClose,
		Operator:    "alice",
		Reason:      "disk cleaned",
	})
	if err != nil || closeResp.DisposalStatus != DisposalStatusManualClosed || len(closer.cmds) != 1 {
		t.Fatalf("manual close failed: resp=%+v cmds=%d err=%v", closeResp, len(closer.cmds), err)
	}
	if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-disp-1",
		OperationID: "op-after-close",
		Action:      ManualActionClaim,
		Operator:    "bob",
	}); !errors.Is(err, ErrAlertAlreadyClosed) {
		t.Fatalf("expected ErrAlertAlreadyClosed, got %v", err)
	}

	// 7. 分派人全空兜底 unassigned，支持 manual_dispatch -> waiting 和 claim -> manual
	eval.rules = []MatchedHandleRule{
		{PolicyID: "pol-empty", RuleID: "r-empty", Priority: 10, Action: ActionDispatch},
	}
	resEmpty, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-unassigned", ActionID: "act-empty"})
	if err != nil || resEmpty.DisposalStatus != DisposalStatusUnassigned {
		t.Fatalf("expected unassigned fallback, got %+v err=%v", resEmpty, err)
	}
	dispResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-unassigned",
		OperationID: "op-md-1",
		Action:      ManualActionManualDispatch,
		Operator:    "admin",
		Assignees:   []string{"charlie"},
	})
	if err != nil || dispResp.DisposalStatus != DisposalStatusWaiting {
		t.Fatalf("manual_dispatch failed: %+v err=%v", dispResp, err)
	}
	claimResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID:  "t1",
		AlertID:     "a-unassigned",
		OperationID: "op-claim-1",
		Action:      ManualActionClaim,
		Operator:    "dave",
	})
	if err != nil || claimResp.DisposalStatus != DisposalStatusManual {
		t.Fatalf("claim failed: %+v err=%v", claimResp, err)
	}
}

func TestOrchestratorCreateTicketCallbackAndPolling(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(
		AlertView{BKTenantID: "t1", AlertID: "a-tkt-close", Status: "active", Title: "DB Down", Object: "10.0.0.11"},
		AlertView{BKTenantID: "t1", AlertID: "a-tkt-manual", Status: "active", Title: "Slow SQL", Object: "10.0.0.12"},
		AlertView{BKTenantID: "t1", AlertID: "a-tkt-reject", Status: "active", Title: "Bad Flow", Object: "10.0.0.13"},
	)
	closer := &fakeCloser{}
	notifier := &fakeNotifier{}
	exec := &fakeActionExecutor{
		fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
			switch req.Capability {
			case CapabilityCreateTicket:
				if req.AlertID == "a-tkt-reject" {
					return ActionExecuteResponse{Outcome: OutcomeRejected, Reason: "flow disabled"}, nil
				}
				return ActionExecuteResponse{
					Outcome: OutcomeAccepted,
					ExternalRef: &ExternalTaskRef{
						Provider:    "itsm",
						ExternalID:  "INC-" + req.AlertID,
						ExternalURL: "https://itsm.local/INC-" + req.AlertID,
						Status:      "running",
					},
				}, nil
			case CapabilityQueryTicket:
				return ActionExecuteResponse{
					Outcome: OutcomeSucceeded,
					ExternalRef: &ExternalTaskRef{
						Provider:   "itsm",
						ExternalID: req.ExternalID,
						Status:     "succeeded",
					},
				}, nil
			default:
				return ActionExecuteResponse{Outcome: OutcomeRejected}, nil
			}
		},
	}

	eval := &fakeEvaluator{}
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Closer:    closer,
		Executor:  exec,
		Notifier:  notifier,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}

	// 1. 建单成功 + 回调关闭 (closeAlertOnFinish=true)
	eval.rules = []MatchedHandleRule{{
		PolicyID:           "pol-tkt-1",
		RuleID:             "r1",
		Priority:           10,
		Action:             ActionCreateTicket,
		Plugin:             PluginRef{Name: "ticket", Version: "1.0"},
		TicketSystemID:     "itsm-prod",
		TicketFlowID:       "flow-1",
		CloseAlertOnFinish: true,
		Params:             map[string]string{"summary": "{{title}} - {{object}}"},
		Notify:             NotifyPlan{Scenes: []string{"work_order_finish", "work_order_failure"}, Methods: []string{"wecom"}},
	}}
	res, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-tkt-close", ActionID: "act-tkt-1"})
	if err != nil || res.DisposalStatus != DisposalStatusTicket {
		t.Fatalf("create_ticket failed: res=%+v err=%v", res, err)
	}
	cbResp, err := orch.HandleCallback(ctx, CallbackEvent{
		BKTenantID: "t1",
		Provider:   "itsm",
		ExternalID: "INC-a-tkt-close",
		EventID:    "evt-cb-1",
		Status:     "finished",
	})
	if err != nil || cbResp.DisposalStatus != DisposalStatusTicketClosed || len(closer.cmds) != 1 {
		t.Fatalf("ticket callback close failed: resp=%+v cmds=%d err=%v", cbResp, len(closer.cmds), err)
	}
	// 重复回调与迟到回调均不重开或不重复关闭
	cbDup, err := orch.HandleCallback(ctx, CallbackEvent{
		BKTenantID: "t1", Provider: "itsm", ExternalID: "INC-a-tkt-close", EventID: "evt-cb-1", Status: "finished",
	})
	if err != nil || !cbDup.Duplicate {
		t.Fatalf("expected duplicate callback, got %+v err=%v", cbDup, err)
	}
	cbLate, err := orch.HandleCallback(ctx, CallbackEvent{
		BKTenantID: "t1", Provider: "itsm", ExternalID: "INC-a-tkt-close", EventID: "evt-cb-late", Status: "failed",
	})
	if err != nil || !cbLate.Ignored {
		t.Fatalf("expected late callback ignored on closed alert, got %+v err=%v", cbLate, err)
	}

	// 2. 建单成功 + 轮询结算但不关闭告警 (closeAlertOnFinish=false -> manual)
	eval.rules[0].CloseAlertOnFinish = false
	res2, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-tkt-manual", ActionID: "act-tkt-2"})
	if err != nil || res2.DisposalStatus != DisposalStatusTicket {
		t.Fatalf("create_ticket 2 failed: res=%+v err=%v", res2, err)
	}
	pollWorker := NewTicketPollingWorker(orch, 30*time.Second, 64)
	clk.Advance(31 * time.Second)
	polled, err := pollWorker.RunOnce(ctx, clk.Now())
	if err != nil || polled != 1 {
		t.Fatalf("ticket polling expected 1, got %d err=%v", polled, err)
	}
	if alerts.get("t1", "a-tkt-manual").Disposal.Status != DisposalStatusManual {
		t.Fatalf("expected manual after non-closing ticket finish, got %+v", alerts.get("t1", "a-tkt-manual").Disposal)
	}
	if len(closer.cmds) != 1 {
		t.Fatalf("closeAlertOnFinish=false should not call CloseAlert, got %d cmds", len(closer.cmds))
	}

	// 3. 建单被拒绝 -> 回退 manual + work_order_failure 通知
	res3, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-tkt-reject", ActionID: "act-tkt-3"})
	if err != nil || res3.DisposalStatus != DisposalStatusManual {
		t.Fatalf("expected manual fallback on rejection, got %+v err=%v", res3, err)
	}
}

func TestOrchestratorAutoHealApprovalRetryAndExhaustion(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(
		AlertView{BKTenantID: "t1", AlertID: "a-heal-approve", Status: "active", Title: "Svc Down", Object: "10.0.0.21"},
		AlertView{BKTenantID: "t1", AlertID: "a-heal-reject", Status: "active", Title: "Svc Down", Object: "10.0.0.22"},
		AlertView{BKTenantID: "t1", AlertID: "a-heal-exhaust", Status: "active", Title: "Svc Crash", Object: "10.0.0.23"},
	)
	closer := &fakeCloser{}
	notifier := &fakeNotifier{}

	healAttempts := map[string]int{}
	exec := &fakeActionExecutor{
		fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
			switch req.Capability {
			case CapabilityStartHeal:
				healAttempts[req.AlertID]++
				return ActionExecuteResponse{
					Outcome: OutcomeAccepted,
					ExternalRef: &ExternalTaskRef{
						Provider:   "sops",
						ExternalID: fmt.Sprintf("HEAL-%s-%d", req.AlertID, healAttempts[req.AlertID]),
						Status:     "running",
					},
				}, nil
			case CapabilityQueryHeal:
				// a-heal-approve 第一次失败，重试后第二次成功；a-heal-exhaust 始终失败
				if req.AlertID == "a-heal-approve" && healAttempts[req.AlertID] >= 2 {
					return ActionExecuteResponse{
						Outcome:     OutcomeSucceeded,
						ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: req.ExternalID, Status: "succeeded"},
					}, nil
				}
				return ActionExecuteResponse{
					Outcome:     OutcomeRejected,
					ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: req.ExternalID, Status: "failed"},
					Reason:      "script exit code 1",
				}, nil
			default:
				return ActionExecuteResponse{Outcome: OutcomeRejected}, nil
			}
		},
	}

	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{{
			PolicyID:           "pol-heal",
			RuleID:             "r-heal",
			Priority:           10,
			Action:             ActionAutoHeal,
			Plugin:             PluginRef{Name: "heal", Version: "2.0"},
			HealFlowID:         "restart-svc",
			NeedApproval:       true,
			Approvers:          AssigneeSelector{Users: []string{"sre-1"}},
			RetryTimes:         1,
			CloseAlertOnFinish: true,
			Params:             map[string]string{"target_ip": "{{object}}"},
			Notify:             NotifyPlan{Scenes: []string{"self_heal_finish", "self_heal_failure"}, Methods: []string{"wecom"}},
		}},
	}
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Closer:    closer,
		Executor:  exec,
		Notifier:  notifier,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	healWorker := NewHealingWorker(orch, 15*time.Second, 64)

	// 1. needApproval=true -> 进入 approval 状态，尚未调执行器
	res, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-heal-approve", ActionID: "act-h1"})
	if err != nil || res.DisposalStatus != DisposalStatusApproval {
		t.Fatalf("expected approval status, got %+v err=%v", res, err)
	}
	if len(exec.reqs) != 0 {
		t.Fatalf("executor must not be called before approval")
	}

	// 非冻结审批人审批被拒
	if _, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID: "t1", AlertID: "a-heal-approve", OperationID: "op-bad-approver",
		Action: ManualActionApprove, Operator: "intruder",
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-approver, got %v", err)
	}

	// 合法审批通过 -> 启动自愈进入 healing
	appResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID: "t1", AlertID: "a-heal-approve", OperationID: "op-approve-1",
		Action: ManualActionApprove, Operator: "sre-1", ApprovalRecordID: "approval:act-h1",
	})
	if err != nil || appResp.DisposalStatus != DisposalStatusHealing || appResp.HealTaskID == "" {
		t.Fatalf("approve failed: resp=%+v err=%v", appResp, err)
	}

	// 首次轮询失败 -> 安排第 1 次重试（步骤回到 approved）
	clk.Advance(16 * time.Second)
	if _, err := healWorker.RunOnce(ctx, clk.Now()); err != nil {
		t.Fatalf("healWorker poll 1: %v", err)
	}
	// 下一轮 HealingWorker 重新启动 start_heal
	if _, err := healWorker.RunOnce(ctx, clk.Now()); err != nil {
		t.Fatalf("healWorker retry launch: %v", err)
	}
	// 重试后的轮询成功 -> closeAlertOnFinish=true -> heal_closed
	clk.Advance(16 * time.Second)
	if _, err := healWorker.RunOnce(ctx, clk.Now()); err != nil {
		t.Fatalf("healWorker poll 2: %v", err)
	}
	if alerts.get("t1", "a-heal-approve").Disposal.Status != DisposalStatusHealClosed {
		t.Fatalf("expected heal_closed, got %+v", alerts.get("t1", "a-heal-approve").Disposal)
	}
	if len(closer.cmds) != 1 || closer.cmds[0].CloseSource != "heal_close" {
		t.Fatalf("expected heal_close command, got %+v", closer.cmds)
	}

	// 2. 审批拒绝 -> manual，不调用自愈执行器
	resRej, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-heal-reject", ActionID: "act-h2"})
	if err != nil || resRej.DisposalStatus != DisposalStatusApproval {
		t.Fatalf("expected approval status for reject case, got %+v err=%v", resRej, err)
	}
	rejResp, err := orch.ApplyDispositionOperation(ctx, DispositionOperationRequest{
		BKTenantID: "t1", AlertID: "a-heal-reject", OperationID: "op-reject-1",
		Action: ManualActionReject, Operator: "sre-1", Reason: "unsafe during peak",
	})
	if err != nil || rejResp.DisposalStatus != DisposalStatusManual {
		t.Fatalf("reject failed: %+v err=%v", rejResp, err)
	}

	// 3. 无需审批且重试耗尽 -> heal_failed
	eval.rules[0].NeedApproval = false
	eval.rules[0].RetryTimes = 1
	resEx, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-heal-exhaust", ActionID: "act-h3"})
	if err != nil || resEx.DisposalStatus != DisposalStatusHealing {
		t.Fatalf("expected healing, got %+v err=%v", resEx, err)
	}
	clk.Advance(16 * time.Second)
	_, _ = healWorker.RunOnce(ctx, clk.Now()) // attempt 1 fails -> retry scheduled
	_, _ = healWorker.RunOnce(ctx, clk.Now()) // attempt 2 started
	clk.Advance(16 * time.Second)
	_, _ = healWorker.RunOnce(ctx, clk.Now()) // attempt 2 fails -> retries exhausted -> heal_failed
	if alerts.get("t1", "a-heal-exhaust").Disposal.Status != DisposalStatusHealFailed {
		t.Fatalf("expected heal_failed after retry exhaustion, got %+v", alerts.get("t1", "a-heal-exhaust").Disposal)
	}
}

func TestNotifyWorkerPartialRetry(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(AlertView{BKTenantID: "t1", AlertID: "a-n1", Status: "active", Title: "Alert"})
	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{{
			PolicyID:  "pol-n",
			RuleID:    "r-n",
			Priority:  10,
			Action:    ActionDispatch,
			Assignees: AssigneeSelector{Users: []string{"alice", "bob"}},
			Notify:    NotifyPlan{Methods: []string{"wecom"}},
		}},
	}
	notifier := &fakeNotifier{failTarget: map[string]int{"bob": 1}}

	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:                  memStore,
		Alerts:                 alerts,
		Updater:                alerts,
		Evaluator:              eval,
		Notifier:               notifier,
		Now:                    clk.Now,
		DisableImmediateNotify: true,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	if _, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-n1", ActionID: "act-n1"}); err != nil {
		t.Fatalf("HandleTrigger: %v", err)
	}

	nw := NewNotifyWorker(orch, 5*time.Second, 4, 64)
	processed, err := nw.RunOnce(ctx, clk.Now())
	if err != nil || processed != 2 {
		t.Fatalf("first notify pass expected 2, got %d err=%v", processed, err)
	}
	if len(notifier.sent) != 1 || notifier.sent[0].Recipient != "alice" {
		t.Fatalf("expected only alice sent on first pass, got %+v", notifier.sent)
	}

	// 仅重试失败收件人 bob，绝不重复发给 alice
	clk.Advance(20 * time.Second)
	processed2, err := nw.RunOnce(ctx, clk.Now())
	if err != nil || processed2 != 1 {
		t.Fatalf("second notify pass expected 1 retry, got %d err=%v", processed2, err)
	}
	if len(notifier.sent) != 2 {
		t.Fatalf("expected total 2 deliveries (1 alice + 1 bob), got %d", len(notifier.sent))
	}
}

func TestTicketUnknownLookupReconcileTerminalAndOwnership(t *testing.T) {
	ctx := context.Background()
	clk := &testClock{now: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	memStore := storage.NewMemoryStore()
	alerts := newFakeAlertStore(
		AlertView{BKTenantID: "t1", AlertID: "a-unk", Status: "active", Title: "Timeout Ticket"},
		AlertView{BKTenantID: "t1", AlertID: "a-rec", Status: "active", Title: "Recovering Alert"},
		AlertView{BKTenantID: "t1", AlertID: "a-kac", Status: "active", Title: "KAC Owned Alert"},
	)

	// 1. 建单超时(OutcomeUnknown) 不重发 create_ticket，由 TicketPollingWorker 用 lookup_ticket 核查并恢复 ticket 状态。
	var capabilities []ActionCapability
	exec := &fakeActionExecutor{
		fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
			capabilities = append(capabilities, req.Capability)
			switch req.Capability {
			case CapabilityCreateTicket:
				return ActionExecuteResponse{Outcome: OutcomeUnknown, Reason: "gateway timeout"}, errors.New("timeout")
			case CapabilityLookupTicket:
				return ActionExecuteResponse{
					Outcome: OutcomeAccepted,
					ExternalRef: &ExternalTaskRef{
						Provider:   "itsm",
						ExternalID: "INC-FOUND-1",
						Status:     "running",
					},
				}, nil
			default:
				return ActionExecuteResponse{Outcome: OutcomeRejected}, nil
			}
		},
	}
	eval := &fakeEvaluator{
		rules: []MatchedHandleRule{{
			PolicyID:       "pol-unk",
			RuleID:         "r1",
			Priority:       10,
			Action:         ActionCreateTicket,
			TicketSystemID: "itsm",
			TicketFlowID:   "flow-1",
		}},
	}
	orch, err := NewOrchestrator(OrchestratorDependencies{
		Store:     memStore,
		Alerts:    alerts,
		Updater:   alerts,
		Evaluator: eval,
		Executor:  exec,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	resUnk, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-unk", ActionID: "act-unk"})
	if err != nil || resUnk.DisposalStatus != DisposalStatusManual {
		t.Fatalf("expected manual on unknown create_ticket, got %+v err=%v", resUnk, err)
	}
	pollWorker := NewTicketPollingWorker(orch, 30*time.Second, 64)
	clk.Advance(31 * time.Second)
	if n, err := pollWorker.RunOnce(ctx, clk.Now()); err != nil || n != 1 {
		t.Fatalf("lookup poll failed: n=%d err=%v", n, err)
	}
	if len(capabilities) != 2 || capabilities[0] != CapabilityCreateTicket || capabilities[1] != CapabilityLookupTicket {
		t.Fatalf("expected create_ticket then lookup_ticket (no blind retry), got %+v", capabilities)
	}
	if alerts.get("t1", "a-unk").Disposal.Status != DisposalStatusTicket || alerts.get("t1", "a-unk").Disposal.TicketID != "INC-FOUND-1" {
		t.Fatalf("expected reconciled ticket status, got %+v", alerts.get("t1", "a-unk").Disposal)
	}

	// 2. 告警恢复触发终态收尾：取消待审批步骤、提醒与升级。
	eval.rules = []MatchedHandleRule{{
		PolicyID:     "pol-heal-rec",
		RuleID:       "r1",
		Priority:     10,
		Action:       ActionAutoHeal,
		NeedApproval: true,
		Approvers:    AssigneeSelector{Users: []string{"sre-1"}},
	}}
	if _, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-rec", ActionID: "act-rec-1"}); err != nil {
		t.Fatalf("HandleTrigger approval: %v", err)
	}
	if _, err := orch.HandleTrigger(ctx, TriggerRequest{
		BKTenantID:   "t1",
		AlertID:      "a-rec",
		ActionID:     "act-rec-2",
		TriggerCause: TriggerCauseRecovered,
	}); err != nil {
		t.Fatalf("HandleTrigger recovered: %v", err)
	}
	steps, err := memStore.ListStepsByAlert(ctx, "t1", "a-rec")
	if err != nil || len(steps) != 1 || steps[0].Status != StepStatusCancelled {
		t.Fatalf("expected waiting_approval step cancelled on recovery, got %+v err=%v", steps, err)
	}

	// 3. 归属路由：kac_only 模式下跳过执行，且已归属 kac 的告警在切为 linkd_only 后仍保留原归属。
	kacOrch, err := NewOrchestrator(OrchestratorDependencies{
		Store:         memStore,
		Alerts:        alerts,
		Updater:       alerts,
		Evaluator:     eval,
		OwnershipMode: OwnershipModeKACOnly,
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator kac_only: %v", err)
	}
	resKAC, err := kacOrch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-kac", ActionID: "act-kac-1"})
	if err != nil || !resKAC.OwnedByOther {
		t.Fatalf("expected OwnedByOther in kac_only mode, got %+v err=%v", resKAC, err)
	}
	// 用 linkd_only 编排器再次触发同一告警，仍应尊重既有 kac 归属避免双发。
	resSticky, err := orch.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t1", AlertID: "a-kac", ActionID: "act-kac-2"})
	if err != nil || !resSticky.OwnedByOther {
		t.Fatalf("expected sticky KAC ownership, got %+v err=%v", resSticky, err)
	}
}
