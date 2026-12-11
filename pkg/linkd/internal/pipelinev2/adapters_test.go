// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package pipelinev2

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/handle"
	handlestorage "linkd/internal/handle/storage"
	"linkd/internal/policyv2"
)

func TestHandleBridgesEndToEndWithOrchestratorAutoCloseAndDispatch(t *testing.T) {
	h := newTestHarness(t)
	hStore := handlestorage.NewMemoryStore()
	adapter := NewAlertStoreAdapter(h.store)
	evaluator := NewHandlePolicyEvaluator(h.catalog, nil, nil)

	orch, err := handle.NewOrchestrator(handle.OrchestratorDependencies{
		Store:         hStore,
		Alerts:        adapter,
		Updater:       adapter,
		Evaluator:     evaluator,
		Closer:        h.engine,
		OwnershipMode: handle.OwnershipModeLinkdOnly,
		Now:           func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatalf("NewOrchestrator failed: %v", err)
	}

	// 将 TriggerEmitter 直连至 handle.Orchestrator.HandleTrigger，完成零胶水闭环。
	var lastHandleRes handle.TriggerResult
	h.emitter.WithHook(func(ctx context.Context, req handle.TriggerRequest) error {
		res, herr := orch.HandleTrigger(ctx, req)
		if herr != nil {
			return herr
		}
		lastHandleRes = res
		return nil
	})

	// 发布两条 AlertHandlePolicy：
	// 1. handle-dispatch (priority=20)
	// 2. handle-autoclose (priority=10, 仅匹配 critical) -> 对 critical 胜出并调用 Engine.CloseAlert！
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata: policyv2.Metadata{
			ID:      "handle-dispatch",
			Name:    "Dispatch Warning",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Priority: policyv2.IntPtr(20),
			Rules: []policyv2.Rule{
				{
					ID: "r-disp",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpIn, Values: []any{"warning", "critical"}, HasValues: true},
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action: policyv2.ActionDispatch,
							Assignees: &policyv2.Assignees{
								Users: []string{"alice", "bob"},
							},
							Remark: "please inspect {{object}}",
						},
					},
				},
			},
		},
	})
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata: policyv2.Metadata{
			ID:      "handle-autoclose",
			Name:    "Auto Close Critical Noise",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Priority: policyv2.IntPtr(10),
			Rules: []policyv2.Rule{
				{
					ID: "r-close",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "critical", HasValue: true},
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action: policyv2.ActionAutoClose,
							Reason: "noise on {{object}}",
						},
					},
				},
			},
		},
	})

	// Case 1: critical 告警 -> auto_close 策略胜出 -> Engine.CloseAlert 关闭告警 + UpdateAlertDisposal 写回 auto_closed。
	evCrit := makeTestEvent(t, "tenant-a", "prom", "fp-h-crit", "hc-1", "critical", domain.EventActionTriggered, h.now)
	evCrit.Object = "node-noise-1"
	resCrit, err := h.engine.ProcessEvent(context.Background(), evCrit)
	if err != nil {
		t.Fatalf("ProcessEvent critical failed: %v", err)
	}
	if lastHandleRes.Action != handle.ActionAutoClose || lastHandleRes.DisposalStatus != handle.DisposalStatusAutoClosed {
		t.Fatalf("expected auto_close disposal, got %+v", lastHandleRes)
	}
	storedCrit, err := h.store.GetAlert(context.Background(), "tenant-a", resCrit.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("get critical alert failed: %v", err)
	}
	if storedCrit.Alert.Status != domain.AlertStatusClosed || storedCrit.Alert.EndReason != "noise on node-noise-1" {
		t.Fatalf("expected alert closed by handle, got status=%s reason=%q", storedCrit.Alert.Status, storedCrit.Alert.EndReason)
	}
	if storedCrit.Alert.Disposal == nil || storedCrit.Alert.Disposal.Status != domain.AlertDisposalStatusAutoClosed {
		t.Fatalf("expected disposal auto_closed, got %+v", storedCrit.Alert.Disposal)
	}

	// Case 2: warning 告警 -> dispatch 策略胜出 -> Alert.Disposal 更新为 waiting，且 AlertViewReader 可完整回读。
	h.now = h.now.Add(time.Minute)
	evWarn := makeTestEvent(t, "tenant-a", "prom", "fp-h-warn", "hw-1", "warning", domain.EventActionTriggered, h.now)
	evWarn.Object = "api-gw-2"
	resWarn, err := h.engine.ProcessEvent(context.Background(), evWarn)
	if err != nil {
		t.Fatalf("ProcessEvent warning failed: %v", err)
	}
	if lastHandleRes.Action != handle.ActionDispatch || lastHandleRes.DisposalStatus != handle.DisposalStatusWaiting {
		t.Fatalf("expected dispatch waiting, got %+v", lastHandleRes)
	}
	view, err := adapter.GetAlertView(context.Background(), "tenant-a", resWarn.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("GetAlertView failed: %v", err)
	}
	if view.Disposal == nil || view.Disposal.Status != handle.DisposalStatusWaiting || len(view.Disposal.Assignees) != 2 {
		t.Fatalf("unexpected AlertView disposal: %+v", view.Disposal)
	}

	// 验证 UpdateAlertDisposal + GetAlertView 保留 TicketURL / ApprovalRecordID / Summary 无损往返。
	if err := adapter.UpdateAlertDisposal(context.Background(), "tenant-a", resWarn.Alert.Alert.AlertID, handle.AlertDisposal{
		Status:           handle.DisposalStatusTicket,
		Action:           handle.ActionCreateTicket,
		PolicyID:         "handle-dispatch",
		Assignees:        []string{"alice"},
		TicketID:         "T-1001",
		TicketURL:        "https://itsm.example/T-1001",
		ApprovalRecordID: "APR-9",
		Summary:          "ticket created",
		UpdatedAt:        h.now.Add(time.Second),
	}); err != nil {
		t.Fatalf("UpdateAlertDisposal failed: %v", err)
	}
	view2, err := adapter.GetAlertView(context.Background(), "tenant-a", resWarn.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("GetAlertView roundtrip failed: %v", err)
	}
	if view2.Disposal.TicketID != "T-1001" || view2.Disposal.TicketURL != "https://itsm.example/T-1001" ||
		view2.Disposal.ApprovalRecordID != "APR-9" || view2.Disposal.Summary != "ticket created" {
		t.Fatalf("disposal roundtrip lost fields: %+v", view2.Disposal)
	}
}

func TestEngineCloseAlertShieldedAndIdempotent(t *testing.T) {
	h := newTestHarness(t)

	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindShield,
		Metadata: policyv2.Metadata{
			ID:      "shield-1",
			Name:    "Shield All",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "ingested_at",
			Rules: []policyv2.Rule{
				{
					ID: "r1",
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "warning", HasValue: true},
						Schedule: &policyv2.ScheduleSpec{
							Windows: []policyv2.ScheduleWindow{
								{Type: policyv2.WindowOnce, StartAt: "2026-12-09T09:00:00Z", EndAt: "2026-12-09T12:00:00Z"},
							},
						},
					},
					Then: policyv2.RuleThen{
						Shield: &policyv2.ShieldThen{Decision: "shield", Reason: "maint"},
					},
				},
			},
		},
	})

	ev := makeTestEvent(t, "tenant-a", "prom", "fp-close-mask", "cm-1", "warning", domain.EventActionTriggered, h.now)
	res, err := h.engine.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent failed: %v", err)
	}
	alertID := res.Alert.Alert.AlertID

	cmd := handle.CloseAlertCommand{
		BKTenantID:   "tenant-a",
		AlertID:      alertID,
		OperationID:  "manual-close-op-1",
		OperatorKind: "user",
		Operator:     "alice",
		Reason:       "manual close during shield",
		CloseSource:  "manual_close",
	}
	if err := h.engine.CloseAlert(context.Background(), cmd); err != nil {
		t.Fatalf("CloseAlert failed: %v", err)
	}
	// 幂等重复关闭不得报错。
	if err := h.engine.CloseAlert(context.Background(), cmd); err != nil {
		t.Fatalf("idempotent CloseAlert failed: %v", err)
	}

	stored, err := h.store.GetAlert(context.Background(), "tenant-a", alertID)
	if err != nil {
		t.Fatalf("GetAlert failed: %v", err)
	}
	if stored.Alert.Status != domain.AlertStatusClosed ||
		stored.Alert.ResponseState != domain.AlertResponseStateMasked ||
		stored.Alert.Shield.Active ||
		stored.Alert.Shield.State != "masked" ||
		stored.Alert.EndType != domain.AlertEndTypeUser {
		t.Fatalf("unexpected closed masked alert: status=%s resp=%s shield=%+v endType=%s",
			stored.Alert.Status, stored.Alert.ResponseState, stored.Alert.Shield, stored.Alert.EndType)
	}
}

// fakeRedisStreamClient 同时模拟 XAdd 与 handle.StreamConsumer 消费组命令，
// 验证 RedisStreamTriggerEmitter 与 handle.StreamConsumer 的线缆级字段 100% 兼容。
type fakeRedisStreamClient struct {
	redis.UniversalClient
	mu       sync.Mutex
	messages map[string][]redis.XMessage
	acked    []string
	nextSeq  int
}

func newFakeRedisStreamClient() *fakeRedisStreamClient {
	return &fakeRedisStreamClient{
		messages: make(map[string][]redis.XMessage),
	}
}

func (f *fakeRedisStreamClient) XAdd(ctx context.Context, a *redis.XAddArgs) *redis.StringCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSeq++
	id := time.Now().UTC().Format("1700000000") + "-" + strconv.Itoa(f.nextSeq)
	vals, _ := a.Values.(map[string]any)
	f.messages[a.Stream] = append(f.messages[a.Stream], redis.XMessage{
		ID:     id,
		Values: vals,
	})
	return redis.NewStringResult(id, nil)
}

func (f *fakeRedisStreamClient) XGroupCreateMkStream(_ context.Context, _, _, _ string) *redis.StatusCmd {
	return redis.NewStatusResult("OK", nil)
}

func (f *fakeRedisStreamClient) XReadGroup(_ context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	stream := a.Streams[0]
	msgs := f.messages[stream]
	if len(msgs) == 0 {
		return redis.NewXStreamSliceCmdResult(nil, redis.Nil)
	}
	f.messages[stream] = nil
	return redis.NewXStreamSliceCmdResult([]redis.XStream{
		{Stream: stream, Messages: msgs},
	}, nil)
}

func (f *fakeRedisStreamClient) XAck(_ context.Context, _, _ string, ids ...string) *redis.IntCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, ids...)
	return redis.NewIntResult(int64(len(ids)), nil)
}

func (f *fakeRedisStreamClient) XAutoClaim(ctx context.Context, _ *redis.XAutoClaimArgs) *redis.XAutoClaimCmd {
	cmd := redis.NewXAutoClaimCmd(ctx)
	cmd.SetErr(redis.Nil)
	return cmd
}

func TestRedisStreamTriggerEmitterCompatibleWithHandleStreamConsumer(t *testing.T) {
	fakeRedis := newFakeRedisStreamClient()
	emitter, err := NewRedisStreamTriggerEmitter(fakeRedis, "", 10000)
	if err != nil {
		t.Fatalf("NewRedisStreamTriggerEmitter failed: %v", err)
	}
	if emitter.Stream() != DefaultTriggerStream {
		t.Fatalf("expected default stream %q, got %q", DefaultTriggerStream, emitter.Stream())
	}

	evalAt := time.Date(2026, 12, 9, 10, 5, 0, 123456000, time.UTC)
	sent := handle.TriggerRequest{
		BKTenantID:       "tenant-a",
		AlertID:          "alert-20261209100500-abc",
		ActionID:         "act-123456",
		TriggerCause:     handle.TriggerCauseUnshielded,
		EvaluatedAt:      evalAt,
		AlertVersion:     4,
		AlertSnapshotRef: "snap-4",
	}
	if err := emitter.EmitTrigger(context.Background(), sent); err != nil {
		t.Fatalf("EmitTrigger failed: %v", err)
	}

	var received handle.TriggerRequest
	consumer, err := handle.NewStreamConsumer(
		fakeRedis,
		config.DefaultHandleConfig().Queue,
		"worker-1",
		func(_ context.Context, req handle.TriggerRequest) (handle.TriggerResult, error) {
			received = req
			return handle.TriggerResult{BKTenantID: req.BKTenantID, AlertID: req.AlertID, ActionID: req.ActionID}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("NewStreamConsumer failed: %v", err)
	}
	count, err := consumer.ConsumeOnce(context.Background())
	if err != nil {
		t.Fatalf("ConsumeOnce failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 message consumed, got %d", count)
	}
	if received.BKTenantID != sent.BKTenantID ||
		received.AlertID != sent.AlertID ||
		received.ActionID != sent.ActionID ||
		received.TriggerCause != sent.TriggerCause ||
		!received.EvaluatedAt.Equal(sent.EvaluatedAt) ||
		received.AlertVersion != sent.AlertVersion ||
		received.AlertSnapshotRef != sent.AlertSnapshotRef {
		t.Fatalf("decoded TriggerRequest mismatch:\ngot:  %+v\nwant: %+v", received, sent)
	}
	if len(fakeRedis.acked) != 1 {
		t.Fatalf("expected 1 acked message, got %d", len(fakeRedis.acked))
	}
}
