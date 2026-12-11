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
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/policyv2"
	"linkd/internal/store/memory"
)

type testHarness struct {
	t       *testing.T
	store   *memory.Repository
	catalog *policyv2.Service
	windows *MemoryWindowState
	emitter *MemoryTriggerEmitter
	now     time.Time
	engine  *Engine
}

func newTestHarness(t *testing.T, opts ...func(*Dependencies)) *testHarness {
	t.Helper()
	h := &testHarness{
		t:       t,
		store:   memory.New(),
		catalog: policyv2.NewService(policyv2.NewMemoryStore()),
		windows: NewMemoryWindowState(),
		emitter: NewMemoryTriggerEmitter(),
		now:     time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
	}
	h.catalog.WithClock(func() time.Time { return h.now })
	deps := Dependencies{
		Store:   h.store,
		Catalog: h.catalog,
		Windows: h.windows,
		Emitter: h.emitter,
		Clock:   func() time.Time { return h.now },
	}
	for _, opt := range opts {
		opt(&deps)
	}
	eng, err := NewEngine(deps)
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}
	h.engine = eng
	return h
}

func (h *testHarness) publishPolicy(tenantID string, expectedVer int64, updatedAt time.Time, pol policyv2.Policy, bindings ...policyv2.FieldBinding) policyv2.Release {
	h.t.Helper()
	var digest string
	if len(bindings) > 0 {
		digest = policyv2.ComputeBindingsDigest(bindings)
	}
	rel, err := h.catalog.Publish(context.Background(), policyv2.PublishRequest{
		SchemaVersion:   policyv2.SchemaVersion,
		TenantID:        tenantID,
		Kind:            pol.Kind,
		ID:              pol.Metadata.ID,
		ExpectedVersion: expectedVer,
		OperationID:     fmt.Sprintf("op-%s-%d-%d", pol.Metadata.ID, expectedVer, updatedAt.UnixNano()),
		Spec: policyv2.PublishSpec{
			Policy:         pol,
			UpdatedAt:      updatedAt,
			FieldBindings:  bindings,
			BindingsDigest: digest,
		},
	})
	if err != nil {
		h.t.Fatalf("publish policy %s/%s failed: %v", pol.Kind, pol.Metadata.ID, err)
	}
	return rel
}

func allDaySchedule() *policyv2.ScheduleSpec {
	return &policyv2.ScheduleSpec{
		Windows: []policyv2.ScheduleWindow{
			{Type: policyv2.WindowDaily, StartTime: "00:00:00", EndTime: "23:59:59"},
		},
	}
}

func makeTestEvent(t *testing.T, tenantID, sourceID, fp, sourceEventID, severity string, action domain.EventAction, occurredAt time.Time) domain.Event {
	t.Helper()
	evID, err := domain.GenerateEventID(tenantID, sourceID, sourceEventID, occurredAt)
	if err != nil {
		t.Fatalf("GenerateEventID failed: %v", err)
	}
	ev := domain.Event{
		EventSourceVersion: 1,
		BKTenantID:         tenantID,
		BKBizID:            100,
		EventSourceID:      sourceID,
		SourceName:         "Prometheus",
		EventID:            evID,
		Fingerprint:        fp,
		Severity:           severity,
		Action:             action,
		Title:              "CPU High on web-01",
		Content:            "cpu usage 95% on 10.0.0.1",
		Object:             "web-01",
		Evaluations: []domain.EventEvaluation{
			{
				Severity: severity,
				Action:   action,
			},
		},
		Dimensions: domain.DimensionMap{
			"ip": domain.NewStringScalar("10.0.0.1"),
		},
		Labels: domain.DimensionMap{
			"env": domain.NewStringScalar("prod"),
		},
		Values:        domain.EventValues{},
		SubjectSystem: "cmdb",
		OccurredAt:    occurredAt,
		ProducedAt:    occurredAt,
		ReceivedAt:    occurredAt,
		CreateAt:      occurredAt,
		SourceEventID: sourceEventID,
		SourceAlertID: "src-alert-" + fp,
		ExtraData:     domain.JSONObject{},
		SourceRawData: domain.JSONObject{},
	}
	ev.SourceFactDigest = ev.ComputeSourceFactDigest()
	return ev
}

func mustJSONRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return b
}

func TestPipelineEnrichCMDBAndNormalWithRestoreOriginal(t *testing.T) {
	cmdb := &policyv2.StaticCMDBLookup{
		Instances: []policyv2.CMDBInstance{
			{
				ModelID:    "host",
				InstanceID: "host-101",
				EntityUID:  "host|host-101",
				Attributes: map[string]any{
					"bk_host_innerip": "10.0.0.1",
					"owner":           "alice",
					"cluster":         "prod-gz",
					"host_name":       "web-01.prod",
				},
			},
		},
	}

	h := newTestHarness(t, func(d *Dependencies) {
		d.CMDB = cmdb
	})

	bindings := []policyv2.FieldBinding{
		{Key: "ip", Path: "dimensions.ip", Type: "text", Method: "path", Writable: policyv2.BoolPtr(false)},
		{Key: "title", Path: "title", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "content", Path: "content", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "object", Path: "object", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "owner", Path: "extra_data.owner", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "cluster", Path: "extra_data.cluster", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "extracted_ip", Path: "extra_data.extracted_ip", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "retry_count", Path: "extra_data.retry_count", Type: "number", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "auto_flag", Path: "extra_data.auto_flag", Type: "boolean", Method: "path", Writable: policyv2.BoolPtr(true)},
	}

	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindEnrich,
		Metadata: policyv2.Metadata{
			ID:      "enrich-prom",
			Name:    "Prometheus Enrich",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Source: "prom-src"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{
				{
					ID:    "normal-rule",
					Name:  "Transform Title and Extract",
					Stage: policyv2.EnrichStageNormal,
					Then: policyv2.RuleThen{
						Enrich: &policyv2.EnrichThen{
							Mode: policyv2.EnrichModeTransform,
							Steps: []policyv2.TransformStep{
								{
									ID:          "step-extract",
									Type:        policyv2.StepExtract,
									SourceField: "content",
									Pattern:     `(\d+\.\d+\.\d+\.\d+)`,
									Group:       policyv2.IntPtr(1),
									TargetField: "extracted_ip",
									Overwrite:   true,
								},
								{
									ID:          "step-replace",
									Type:        policyv2.StepReplace,
									SourceField: "title",
									Pattern:     `web-01`,
									Replacement: policyv2.StrPtr("{{cluster}}/web-01"),
									TargetField: "title",
									Overwrite:   true,
								},
								{
									ID:          "step-keep-zero",
									Type:        policyv2.StepSet,
									TargetField: "retry_count",
									Value:       99,
									HasValue:    true,
									Overwrite:   false, // 原值为 0，overwrite=false 必须保留 0
								},
								{
									ID:          "step-keep-false",
									Type:        policyv2.StepSet,
									TargetField: "auto_flag",
									Value:       true,
									HasValue:    true,
									Overwrite:   false, // 原值为 false，overwrite=false 必须保留 false
								},
							},
						},
					},
				},
				{
					ID:    "cmdb-rule",
					Name:  "Bind Host CMDB",
					Stage: policyv2.EnrichStageCMDB,
					Then: policyv2.RuleThen{
						Enrich: &policyv2.EnrichThen{
							Mode:  policyv2.EnrichModeLookupCMDB,
							Model: "host",
							InstanceMatch: &policyv2.InstanceMatchSpec{
								All: []policyv2.InstanceMatchCond{
									{AlertField: "ip", Op: policyv2.OpEq, ModelAttr: "bk_host_innerip"},
								},
							},
							Mappings: []policyv2.CMDBMapping{
								{TargetField: "owner", ModelAttr: "owner", Overwrite: true},
								{TargetField: "cluster", ModelAttr: "cluster", Overwrite: true},
								{TargetField: "object", ModelAttr: "host_name", Overwrite: true},
							},
						},
					},
				},
			},
		},
	}, bindings...)

	ev := makeTestEvent(t, "tenant-a", "prom-src", "fp-enrich-1", "src-ev-1", "error", domain.EventActionTriggered, h.now)
	ev.ExtraData["retry_count"] = mustJSONRaw(t, 0)
	ev.ExtraData["auto_flag"] = mustJSONRaw(t, false)
	ev.SourceFactDigest = ev.ComputeSourceFactDigest()
	origDigest := ev.SourceFactDigest
	origTitle := ev.Title
	origObject := ev.Object

	res, err := h.engine.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent failed: %v", err)
	}
	if !res.AlertCreated || !res.TriggerEmitted {
		t.Fatalf("expected alert created and trigger emitted, got %+v", res)
	}
	if res.EnrichPolicyID != "enrich-prom" || res.EnrichPolicyVer != 1 {
		t.Fatalf("unexpected enrich policy metadata: id=%q ver=%d", res.EnrichPolicyID, res.EnrichPolicyVer)
	}

	// 验证 cmdb 优先于 normal 执行（normal replace 使用了 cmdb 写入的 {{cluster}}）。
	storedEv := res.Event.Event
	if storedEv.Title != "CPU High on prod-gz/web-01" {
		t.Fatalf("expected enriched title, got %q", storedEv.Title)
	}
	if storedEv.Object != "web-01.prod" {
		t.Fatalf("expected enriched object web-01.prod, got %q", storedEv.Object)
	}
	if storedEv.ModelID != "host" || storedEv.ModelInstID != "host-101" {
		t.Fatalf("expected CMDB identity host/host-101, got %q/%q", storedEv.ModelID, storedEv.ModelInstID)
	}
	if storedEv.EnrichStatus != domain.EnrichStatusSucceeded || storedEv.EnrichedAt == nil || storedEv.EnrichTrace == nil {
		t.Fatalf("expected completed enrich metadata & trace, got status=%s", storedEv.EnrichStatus)
	}
	if len(storedEv.RawOverrides) == 0 {
		t.Fatalf("expected non-empty raw_overrides")
	}

	// 验证 overwrite=false 保留了合法的 0 和 false。
	extra := decodeJSONObject(storedEv.ExtraData)
	if extra["owner"] != "alice" || extra["extracted_ip"] != "10.0.0.1" {
		t.Fatalf("unexpected extra_data: %+v", extra)
	}
	if fmt.Sprint(extra["retry_count"]) != "0" || extra["auto_flag"] != false {
		t.Fatalf("expected retry_count=0 and auto_flag=false preserved, got %+v", extra)
	}

	// 验证 Alert 继承了丰富后字段、IngestedAt、RawOverrides 与 EnrichTrace。
	alert := res.Alert.Alert
	if alert.Title != "CPU High on prod-gz/web-01" || alert.ModelID != "host" || alert.ModelInstID != "host-101" {
		t.Fatalf("alert did not inherit enriched fields: %+v", alert)
	}
	if !alert.IngestedAt.Equal(h.now) || alert.ResponseState != domain.AlertResponseStateActive {
		t.Fatalf("unexpected alert ingested_at=%v response_state=%s", alert.IngestedAt, alert.ResponseState)
	}
	if len(alert.RawOverrides) == 0 || alert.EnrichTrace == nil {
		t.Fatalf("alert missing inherited raw_overrides/enrich_trace")
	}

	// 验证 Event.RestoreOriginal() 无损还原原始事件与 SourceFactDigest。
	restored, err := storedEv.RestoreOriginal()
	if err != nil {
		t.Fatalf("RestoreOriginal failed: %v", err)
	}
	if restored.Title != origTitle || restored.Object != origObject || restored.ModelID != "" || restored.ModelInstID != "" {
		t.Fatalf("RestoreOriginal mismatch: title=%q object=%q model=%q/%q", restored.Title, restored.Object, restored.ModelID, restored.ModelInstID)
	}
	restoredExtra := decodeJSONObject(restored.ExtraData)
	if _, exists := restoredExtra["owner"]; exists {
		t.Fatalf("RestoreOriginal should remove enriched extra_data.owner, got %+v", restoredExtra)
	}
	if _, exists := restoredExtra["extracted_ip"]; exists {
		t.Fatalf("RestoreOriginal should remove enriched extra_data.extracted_ip, got %+v", restoredExtra)
	}
	if restored.ComputeSourceFactDigest() != origDigest {
		t.Fatalf("restored source_fact_digest mismatch: got %q want %q", restored.ComputeSourceFactDigest(), origDigest)
	}
}

func TestPipelineSuppressionExclusiveDebounceRecoveryClearAndSeverityUpgrade(t *testing.T) {
	h := newTestHarness(t)

	// 发布两条同时匹配的防抖策略：
	// 1. sup-newer (updated_at 更晚, threshold=2)
	// 2. sup-older (updated_at 更早, threshold=5)
	// 验证命中首条规则即独占结束：达到 2 条即放行，绝不继续落入 threshold=5 的旧策略。
	h.publishPolicy("tenant-a", 0, h.now.Add(-2*time.Minute), policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindSuppression,
		Metadata: policyv2.Metadata{
			ID:      "sup-older",
			Name:    "Older Threshold 5",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			TimeBasis: "processed_at",
			Rules: []policyv2.Rule{
				{
					ID: "r-old",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpIn, Values: []any{"warning", "error", "critical"}, HasValues: true},
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Suppression: &policyv2.SuppressionThen{
							Decision: "debounce",
							Debounce: &policyv2.DebounceSpec{
								Window:    policyv2.DurationSpec{Value: 5, Unit: "minute"},
								Threshold: 5,
							},
						},
					},
				},
			},
		},
	})
	h.publishPolicy("tenant-a", 0, h.now.Add(-1*time.Minute), policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindSuppression,
		Metadata: policyv2.Metadata{
			ID:      "sup-newer",
			Name:    "Newer Threshold 2",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			TimeBasis: "processed_at",
			Rules: []policyv2.Rule{
				{
					ID: "r-new",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpIn, Values: []any{"warning", "error", "critical"}, HasValues: true},
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Suppression: &policyv2.SuppressionThen{
							Decision: "debounce",
							Debounce: &policyv2.DebounceSpec{
								Window:    policyv2.DurationSpec{Value: 5, Unit: "minute"},
								Threshold: 2,
							},
						},
					},
				},
			},
		},
	})

	// 1. 第 1 条触发：count=1 < 2 -> suppressed，不建 Alert。
	ev1 := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e1", "warning", domain.EventActionTriggered, h.now)
	res1, err := h.engine.ProcessEvent(context.Background(), ev1)
	if err != nil {
		t.Fatalf("ev1 failed: %v", err)
	}
	if !res1.Suppressed || res1.EventState != domain.EventProcessStateSuppressed || res1.Alert != nil || res1.SuppressionPolicy != "sup-newer" {
		t.Fatalf("expected ev1 suppressed by sup-newer, got %+v", res1)
	}

	// 2. 重投同一 EventID -> 幂等返回 AlreadyProcessed，不增加计数。
	replayRes, err := h.engine.ProcessEvent(context.Background(), ev1)
	if err != nil {
		t.Fatalf("ev1 replay failed: %v", err)
	}
	if !replayRes.AlreadyProcessed {
		t.Fatalf("expected AlreadyProcessed=true on replay")
	}

	// 3. 无活跃告警收到恢复 -> 清理防抖窗并标为 orphaned。
	h.now = h.now.Add(10 * time.Second)
	evResolve := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e-resolve", "warning", domain.EventActionResolved, h.now)
	resOrphan, err := h.engine.ProcessEvent(context.Background(), evResolve)
	if err != nil {
		t.Fatalf("orphan resolve failed: %v", err)
	}
	if resOrphan.EventState != domain.EventProcessStateOrphaned || resOrphan.Alert != nil {
		t.Fatalf("expected orphaned event, got %+v", resOrphan)
	}

	// 4. 清窗后再次触发 -> 重新计数 count=1 < 2 -> suppressed。
	h.now = h.now.Add(10 * time.Second)
	ev2 := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e2", "warning", domain.EventActionTriggered, h.now)
	res2, err := h.engine.ProcessEvent(context.Background(), ev2)
	if err != nil {
		t.Fatalf("ev2 failed: %v", err)
	}
	if !res2.Suppressed {
		t.Fatalf("expected ev2 suppressed after debounce clear, got %+v", res2)
	}

	// 5. 第 2 条新触发 -> count=2 >= 2，独占放行（不落入 sup-older threshold=5）并建 Alert + 发 Handle Trigger。
	h.now = h.now.Add(10 * time.Second)
	ev3 := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e3", "warning", domain.EventActionTriggered, h.now)
	res3, err := h.engine.ProcessEvent(context.Background(), ev3)
	if err != nil {
		t.Fatalf("ev3 failed: %v", err)
	}
	if !res3.AlertCreated || !res3.TriggerEmitted || res3.Trigger.TriggerCause != handle.TriggerCauseActivated {
		t.Fatalf("expected alert created & activated trigger, got %+v", res3)
	}
	alertID := res3.Alert.Alert.AlertID

	// 6. 普通重复触发（同等级 warning）-> 更新 Alert，不触发 Handle。
	h.now = h.now.Add(10 * time.Second)
	ev4 := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e4", "warning", domain.EventActionTriggered, h.now)
	ev4.Content = "updated warning content"
	res4, err := h.engine.ProcessEvent(context.Background(), ev4)
	if err != nil {
		t.Fatalf("ev4 failed: %v", err)
	}
	if !res4.AlertUpdated || res4.TriggerEmitted || res4.Alert.Alert.AlertID != alertID || res4.Alert.Alert.Content != "updated warning content" {
		t.Fatalf("expected deduplicated alert update without trigger, got %+v", res4)
	}

	// 7. 严重度升级（warning -> critical）-> 更新 Severity 并重新发射 Handle Trigger（severity_upgraded）。
	h.now = h.now.Add(10 * time.Second)
	ev5 := makeTestEvent(t, "tenant-a", "prom", "fp-sup-1", "e5", "critical", domain.EventActionTriggered, h.now)
	ev5.Content = "cpu usage 99.9%"
	res5, err := h.engine.ProcessEvent(context.Background(), ev5)
	if err != nil {
		t.Fatalf("ev5 upgrade failed: %v", err)
	}
	if !res5.SeverityUpgraded || !res5.TriggerEmitted || res5.Trigger.TriggerCause != handle.TriggerCauseSeverityUpgraded {
		t.Fatalf("expected severity upgrade trigger, got %+v", res5)
	}
	if res5.Alert.Alert.Severity != "critical" {
		t.Fatalf("expected upgraded severity critical, got %q", res5.Alert.Alert.Severity)
	}

	if got := len(h.emitter.Triggers()); got != 2 {
		t.Fatalf("expected 2 emitted triggers (activated + severity_upgraded), got %d", got)
	}
}

func TestPipelineShieldMaskingTerminalMaskedAndRecheckReopen(t *testing.T) {
	h := newTestHarness(t)

	// 发布屏蔽窗口 10:00:00Z ~ 10:30:00Z 的 AlertShieldPolicy。
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindShield,
		Metadata: policyv2.Metadata{
			ID:      "shield-maint",
			Name:    "Maintenance Window",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "ingested_at",
			Rules: []policyv2.Rule{
				{
					ID: "r-maint",
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "warning", HasValue: true},
						Schedule: &policyv2.ScheduleSpec{
							Windows: []policyv2.ScheduleWindow{
								{
									Type:    policyv2.WindowOnce,
									StartAt: "2026-12-09T10:00:00Z",
									EndAt:   "2026-12-09T10:30:00Z",
								},
							},
						},
					},
					Then: policyv2.RuleThen{
						Shield: &policyv2.ShieldThen{
							Decision: "shield",
							Reason:   "planned maintenance",
							AddTags:  []string{"maintenance", "planned"},
						},
					},
				},
			},
		},
	})

	// 场景 A：命中屏蔽 -> masking，阻断 Handle；随后在屏蔽期内恢复 -> 同步转 masked 终态，不触发 Handle。
	evA := makeTestEvent(t, "tenant-a", "prom", "fp-shield-a", "sa-1", "warning", domain.EventActionTriggered, h.now)
	resA, err := h.engine.ProcessEvent(context.Background(), evA)
	if err != nil {
		t.Fatalf("evA failed: %v", err)
	}
	if !resA.Shielded || resA.TriggerEmitted || resA.ShieldPolicyID != "shield-maint" {
		t.Fatalf("expected evA shielded without trigger, got %+v", resA)
	}
	alertA := resA.Alert.Alert
	if alertA.ResponseState != domain.AlertResponseStateMasking || !alertA.Shield.Active || alertA.Shield.State != "masking" {
		t.Fatalf("unexpected masking alert state: %+v", alertA.Shield)
	}
	if !slices.Equal(alertA.PolicyTagKeys, []string{"maintenance", "planned"}) {
		t.Fatalf("unexpected policy_tag_keys: %v", alertA.PolicyTagKeys)
	}

	h.now = h.now.Add(5 * time.Minute)
	evAResolve := makeTestEvent(t, "tenant-a", "prom", "fp-shield-a", "sa-2", "warning", domain.EventActionResolved, h.now)
	resAResolve, err := h.engine.ProcessEvent(context.Background(), evAResolve)
	if err != nil {
		t.Fatalf("evAResolve failed: %v", err)
	}
	if !resAResolve.AlertClosed || resAResolve.TriggerEmitted {
		t.Fatalf("expected alertA closed without trigger, got %+v", resAResolve)
	}
	closedA := resAResolve.Alert.Alert
	if closedA.Status != domain.AlertStatusRecovered || closedA.ResponseState != domain.AlertResponseStateMasked || closedA.Shield.Active || closedA.Shield.State != "masked" {
		t.Fatalf("expected recovered + masked terminal state, got status=%s resp=%s shield=%+v", closedA.Status, closedA.ResponseState, closedA.Shield)
	}

	// 场景 B：命中屏蔽的两条告警（B1 与 B2），其中有一条已存在的收敛主告警 P（critical，未被屏蔽）。
	// 当屏蔽窗到期执行 RecheckShields 后：
	// - B1 与 P 满足 custom_dependency -> 自动收敛为 converging，不触发 Handle；
	// - B2 不满足收敛 -> 自动放行并发射 Handle Trigger（unshielded）！
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata: policyv2.Metadata{
			ID:      "conv-after-unshield",
			Name:    "Converge After Unshield",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{
				{
					ID: "r-conv",
					When: policyv2.WhenSpec{
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:   policyv2.SchemeCustomDependency,
								Window: policyv2.DurationSpec{Value: 60, Unit: "minute"},
								Primary: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "critical", HasValue: true},
								},
								Child: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{Field: "object", Op: policyv2.OpEq, ValueRef: "$primary.object"},
								},
							},
						},
					},
				},
			},
		},
	})

	evPrimary := makeTestEvent(t, "tenant-a", "prom", "fp-prim-p", "sp-1", "critical", domain.EventActionTriggered, h.now)
	evPrimary.Object = "db-cluster-1"
	resP, err := h.engine.ProcessEvent(context.Background(), evPrimary)
	if err != nil {
		t.Fatalf("primary event failed: %v", err)
	}
	if !resP.TriggerEmitted {
		t.Fatalf("expected primary trigger emitted")
	}

	h.now = h.now.Add(time.Minute)
	evB1 := makeTestEvent(t, "tenant-a", "prom", "fp-shield-b1", "sb1", "warning", domain.EventActionTriggered, h.now)
	evB1.Object = "db-cluster-1" // 与主告警 P 同 object
	resB1, err := h.engine.ProcessEvent(context.Background(), evB1)
	if err != nil {
		t.Fatalf("evB1 failed: %v", err)
	}
	evB2 := makeTestEvent(t, "tenant-a", "prom", "fp-shield-b2", "sb2", "warning", domain.EventActionTriggered, h.now)
	evB2.Object = "cache-node-9" // 无匹配主告警
	resB2, err := h.engine.ProcessEvent(context.Background(), evB2)
	if err != nil {
		t.Fatalf("evB2 failed: %v", err)
	}
	if !resB1.Shielded || !resB2.Shielded {
		t.Fatalf("expected both B1 and B2 shielded")
	}

	// 仍在屏蔽窗口内（10:15:00Z）复查 -> 均保持 masking。
	midRes, err := h.engine.RecheckShields(context.Background(), "tenant-a", time.Date(2026, 12, 9, 10, 15, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("mid RecheckShields failed: %v", err)
	}
	if midRes.Scanned != 2 || midRes.KeptMasked != 2 || midRes.Reopened != 0 {
		t.Fatalf("expected 2 kept masked, got %+v", midRes)
	}

	// 屏蔽窗口结束后（10:31:00Z）复查 -> 解除屏蔽重开：B1 收敛至 P，B2 发射 Handle Trigger！
	afterRes, err := h.engine.RecheckShields(context.Background(), "tenant-a", time.Date(2026, 12, 9, 10, 31, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("after RecheckShields failed: %v", err)
	}
	if afterRes.Scanned != 2 || afterRes.Reopened != 2 || afterRes.Converged != 1 || afterRes.Triggered != 1 {
		t.Fatalf("unexpected RecheckShields result: %+v", afterRes)
	}

	storedB1, err := h.store.GetAlert(context.Background(), "tenant-a", resB1.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("get B1 failed: %v", err)
	}
	if storedB1.Alert.ResponseState != domain.AlertResponseStateConverging ||
		storedB1.Alert.Convergence == nil ||
		storedB1.Alert.Convergence.PrimaryAlertID != resP.Alert.Alert.AlertID {
		t.Fatalf("expected B1 converged to primary P, got %+v", storedB1.Alert)
	}

	storedB2, err := h.store.GetAlert(context.Background(), "tenant-a", resB2.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("get B2 failed: %v", err)
	}
	if storedB2.Alert.ResponseState != domain.AlertResponseStateActive || storedB2.Alert.Shield.Active || storedB2.Alert.Shield.State != "" {
		t.Fatalf("expected B2 active and unshielded, got resp=%s shield=%+v", storedB2.Alert.ResponseState, storedB2.Alert.Shield)
	}
	triggers := h.emitter.Triggers()
	if len(triggers) != 2 || triggers[1].AlertID != resB2.Alert.Alert.AlertID || triggers[1].TriggerCause != handle.TriggerCauseUnshielded {
		t.Fatalf("expected unshielded trigger for B2, got %+v", triggers)
	}
}

func TestPipelineConvergenceCustomDependencyAndCascade(t *testing.T) {
	h := newTestHarness(t)

	customBindings := []policyv2.FieldBinding{
		{Key: "role", Path: "extra_data.role", Type: "text", Method: "path"},
		{Key: "zone", Path: "extra_data.zone", Type: "text", Method: "path"},
		{Key: "uplink_zone", Path: "extra_data.uplink_zone", Type: "text", Method: "path"},
		{Key: "title", Path: "title", Type: "text", Method: "path"},
	}
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata: policyv2.Metadata{
			ID:      "conv-custom",
			Name:    "Custom Host Dependency",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{
				{
					ID: "r-custom",
					When: policyv2.WhenSpec{
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:   policyv2.SchemeCustomDependency,
								Window: policyv2.DurationSpec{Value: 15, Unit: "minute"},
								Primary: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{Field: "role", Op: policyv2.OpEq, Value: "switch", HasValue: true},
								},
								Child: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{
										All: []*policyv2.AlertExpr{
											{Field: "uplink_zone", Op: policyv2.OpEq, ValueRef: "$primary.zone"},
											{Field: "title", Op: policyv2.OpContains, ValueTemplate: "zone={{primary.zone}}"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}, customBindings...)

	// 1. 主告警到达（交换机故障）。
	evPrim := makeTestEvent(t, "tenant-a", "net", "fp-sw-1", "sw-1", "critical", domain.EventActionTriggered, h.now)
	evPrim.ExtraData["role"] = mustJSONRaw(t, "switch")
	evPrim.ExtraData["zone"] = mustJSONRaw(t, "az-1")
	resPrim, err := h.engine.ProcessEvent(context.Background(), evPrim)
	if err != nil {
		t.Fatalf("primary failed: %v", err)
	}
	if !resPrim.TriggerEmitted {
		t.Fatalf("expected primary trigger emitted")
	}
	primID := resPrim.Alert.Alert.AlertID

	// 2. 子告警 1 与子告警 2 到达 -> 均绑定为主告警的子告警，不触发 Handle。
	h.now = h.now.Add(time.Minute)
	evChild1 := makeTestEvent(t, "tenant-a", "host", "fp-host-c1", "c1", "error", domain.EventActionTriggered, h.now)
	evChild1.Title = "Host unreachable in zone=az-1"
	evChild1.ExtraData["uplink_zone"] = mustJSONRaw(t, "az-1")
	resC1, err := h.engine.ProcessEvent(context.Background(), evChild1)
	if err != nil {
		t.Fatalf("child1 failed: %v", err)
	}
	if !resC1.Converged || resC1.PrimaryAlertID != primID || resC1.TriggerEmitted {
		t.Fatalf("expected child1 converged to %s without trigger, got %+v", primID, resC1)
	}

	h.now = h.now.Add(time.Minute)
	evChild2 := makeTestEvent(t, "tenant-a", "host", "fp-host-c2", "c2", "error", domain.EventActionTriggered, h.now)
	evChild2.Title = "DB timeout in zone=az-1"
	evChild2.ExtraData["uplink_zone"] = mustJSONRaw(t, "az-1")
	resC2, err := h.engine.ProcessEvent(context.Background(), evChild2)
	if err != nil {
		t.Fatalf("child2 failed: %v", err)
	}
	if !resC2.Converged || resC2.PrimaryAlertID != primID || resC2.TriggerEmitted {
		t.Fatalf("expected child2 converged to %s without trigger, got %+v", primID, resC2)
	}

	// 验证主告警 ChildCount == 2。
	primStored, err := h.store.GetAlert(context.Background(), "tenant-a", primID)
	if err != nil {
		t.Fatalf("get primary failed: %v", err)
	}
	if primStored.Alert.Convergence == nil || primStored.Alert.Convergence.Role != "primary" || primStored.Alert.Convergence.ChildCount != 2 {
		t.Fatalf("expected primary child_count=2, got %+v", primStored.Alert.Convergence)
	}

	// 3. 子告警 1 自己恢复 -> 转 suppressed/converged，且不动主告警状态。
	h.now = h.now.Add(time.Minute)
	evC1Resolve := makeTestEvent(t, "tenant-a", "host", "fp-host-c1", "c1-ok", "error", domain.EventActionResolved, h.now)
	resC1End, err := h.engine.ProcessEvent(context.Background(), evC1Resolve)
	if err != nil {
		t.Fatalf("child1 resolve failed: %v", err)
	}
	if resC1End.Alert.Alert.ResponseState != domain.AlertResponseStateSuppressed ||
		resC1End.Alert.Alert.Convergence.State != "converged" {
		t.Fatalf("expected child1 suppressed/converged, got resp=%s conv=%+v", resC1End.Alert.Alert.ResponseState, resC1End.Alert.Alert.Convergence)
	}
	primAfterC1, _ := h.store.GetAlert(context.Background(), "tenant-a", primID)
	if primAfterC1.Alert.Status != domain.AlertStatusActive {
		t.Fatalf("child recovery must not close primary alert, got status=%s", primAfterC1.Alert.Status)
	}

	// 4. 主告警恢复 -> 级联把名下仍处于 converging 的子告警 2 置为 closed + suppressed/converged！
	h.now = h.now.Add(time.Minute)
	evPrimResolve := makeTestEvent(t, "tenant-a", "net", "fp-sw-1", "sw-1-ok", "critical", domain.EventActionResolved, h.now)
	if _, err := h.engine.ProcessEvent(context.Background(), evPrimResolve); err != nil {
		t.Fatalf("primary resolve failed: %v", err)
	}
	c2After, err := h.store.GetAlert(context.Background(), "tenant-a", resC2.Alert.Alert.AlertID)
	if err != nil {
		t.Fatalf("get child2 failed: %v", err)
	}
	if c2After.Alert.Status != domain.AlertStatusClosed ||
		c2After.Alert.ResponseState != domain.AlertResponseStateSuppressed ||
		c2After.Alert.Convergence == nil ||
		c2After.Alert.Convergence.State != "converged" {
		t.Fatalf("expected child2 cascaded to closed+suppressed/converged, got status=%s resp=%s conv=%+v",
			c2After.Alert.Status, c2After.Alert.ResponseState, c2After.Alert.Convergence)
	}
}

type staticRelationProvider struct {
	edges map[policyv2.CMDBRelationEdge]bool
}

func (p *staticRelationProvider) HasRelation(_ context.Context, _ string, edge policyv2.CMDBRelationEdge) (bool, error) {
	return p.edges[edge], nil
}

func TestPipelineConvergenceCMDBDependency(t *testing.T) {
	relProvider := &staticRelationProvider{
		edges: map[policyv2.CMDBRelationEdge]bool{
			{
				PrimaryModel:      "host",
				PrimaryInstanceID: "host-1",
				AsstID:            "host_runs_service",
				TargetModel:       "service",
				TargetInstanceID:  "svc-1",
			}: true,
		},
	}
	h := newTestHarness(t, func(d *Dependencies) {
		d.CMDBRelations = relProvider
	})

	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata: policyv2.Metadata{
			ID:      "conv-cmdb",
			Name:    "CMDB Host->Service",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{
				{
					ID: "r-cmdb",
					When: policyv2.WhenSpec{
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:   policyv2.SchemeCMDBDependency,
								Window: policyv2.DurationSpec{Value: 10, Unit: "minute"},
								Primary: &policyv2.ConvergenceEndpoint{
									Model: "host",
									Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "critical", HasValue: true},
								},
								Targets: []policyv2.CMDBConvergenceTarget{
									{
										Model:    "service",
										Relation: policyv2.CMDBRelation{AsstID: "host_runs_service"},
										Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpIn, Values: []any{"error", "warning"}, HasValues: true},
									},
								},
							},
						},
					},
				},
			},
		},
	})

	evHost := makeTestEvent(t, "tenant-a", "prom", "fp-h1", "h1", "critical", domain.EventActionTriggered, h.now)
	evHost.ModelID = "host"
	evHost.ModelInstID = "host-1"
	resHost, err := h.engine.ProcessEvent(context.Background(), evHost)
	if err != nil {
		t.Fatalf("host event failed: %v", err)
	}

	// 有直接 CMDB 关联的 service/svc-1 -> 收敛。
	h.now = h.now.Add(time.Minute)
	evSvcLinked := makeTestEvent(t, "tenant-a", "prom", "fp-svc-1", "s1", "error", domain.EventActionTriggered, h.now)
	evSvcLinked.ModelID = "service"
	evSvcLinked.ModelInstID = "svc-1"
	resLinked, err := h.engine.ProcessEvent(context.Background(), evSvcLinked)
	if err != nil {
		t.Fatalf("linked service failed: %v", err)
	}
	if !resLinked.Converged || resLinked.PrimaryAlertID != resHost.Alert.Alert.AlertID || resLinked.TriggerEmitted {
		t.Fatalf("expected svc-1 converged to host-1 without trigger, got %+v", resLinked)
	}

	// 无 CMDB 关联的 service/svc-2 -> 不收敛，放行 Handle。
	h.now = h.now.Add(time.Minute)
	evSvcUnlinked := makeTestEvent(t, "tenant-a", "prom", "fp-svc-2", "s2", "error", domain.EventActionTriggered, h.now)
	evSvcUnlinked.ModelID = "service"
	evSvcUnlinked.ModelInstID = "svc-2"
	resUnlinked, err := h.engine.ProcessEvent(context.Background(), evSvcUnlinked)
	if err != nil {
		t.Fatalf("unlinked service failed: %v", err)
	}
	if resUnlinked.Converged || !resUnlinked.TriggerEmitted {
		t.Fatalf("expected svc-2 not converged and trigger emitted, got %+v", resUnlinked)
	}
}

func TestPipelineConvergenceAggregateTypedGroupKeyAndReelection(t *testing.T) {
	h := newTestHarness(t)

	aggBindings := []policyv2.FieldBinding{
		{Key: "severity", Path: "severity", Type: "text", Method: "path"},
		{Key: "cluster", Path: "extra_data.cluster", Type: "text", Method: "path"},
		{Key: "code", Path: "extra_data.code", Type: "text", Method: "path"},
	}
	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata: policyv2.Metadata{
			ID:      "conv-agg",
			Name:    "Aggregate by Cluster and Code",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{
				{
					ID: "r-agg",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "error", HasValue: true},
						Schedule: allDaySchedule(),
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:    policyv2.SchemeAggregate,
								Window:  policyv2.DurationSpec{Value: 10, Unit: "minute"},
								GroupBy: []string{"cluster", "code"},
							},
						},
					},
				},
			},
		},
	}, aggBindings...)

	// 1. 缺失或空白 groupBy 字段 -> 跳过聚合，独立放行。
	evBlank := makeTestEvent(t, "tenant-a", "prom", "fp-agg-blank", "b1", "error", domain.EventActionTriggered, h.now)
	evBlank.ExtraData["cluster"] = mustJSONRaw(t, "   ")
	evBlank.ExtraData["code"] = mustJSONRaw(t, 0)
	resBlank, err := h.engine.ProcessEvent(context.Background(), evBlank)
	if err != nil {
		t.Fatalf("evBlank failed: %v", err)
	}
	if resBlank.Converged || !resBlank.TriggerEmitted {
		t.Fatalf("blank groupBy must skip convergence and emit trigger, got %+v", resBlank)
	}

	// 2. 数值 0 与字符串 "0" 必须落入不同类型化分组，各自成为主告警！
	h.now = h.now.Add(10 * time.Second)
	evNumZero := makeTestEvent(t, "tenant-a", "prom", "fp-agg-n0", "n0", "error", domain.EventActionTriggered, h.now)
	evNumZero.ExtraData["cluster"] = mustJSONRaw(t, "prod-a")
	evNumZero.ExtraData["code"] = mustJSONRaw(t, 0)
	resNumZero, err := h.engine.ProcessEvent(context.Background(), evNumZero)
	if err != nil {
		t.Fatalf("evNumZero failed: %v", err)
	}
	if resNumZero.Converged || !resNumZero.TriggerEmitted {
		t.Fatalf("first alert in num:0 group must be primary and emit trigger, got %+v", resNumZero)
	}

	h.now = h.now.Add(10 * time.Second)
	evStrZero := makeTestEvent(t, "tenant-a", "prom", "fp-agg-s0", "s0", "error", domain.EventActionTriggered, h.now)
	evStrZero.ExtraData["cluster"] = mustJSONRaw(t, "prod-a")
	evStrZero.ExtraData["code"] = mustJSONRaw(t, "0")
	resStrZero, err := h.engine.ProcessEvent(context.Background(), evStrZero)
	if err != nil {
		t.Fatalf("evStrZero failed: %v", err)
	}
	if resStrZero.Converged || !resStrZero.TriggerEmitted {
		t.Fatalf("str:\"0\" must NOT converge into num:0 group, got %+v", resStrZero)
	}

	// 3. 同组 (prod-a, num:0) 第 2 条告警 -> 绑定为 evNumZero 的子告警，不触发 Handle。
	h.now = h.now.Add(10 * time.Second)
	evNumZeroChild := makeTestEvent(t, "tenant-a", "prom", "fp-agg-n0-c2", "n0-c2", "error", domain.EventActionTriggered, h.now)
	evNumZeroChild.ExtraData["cluster"] = mustJSONRaw(t, "prod-a")
	evNumZeroChild.ExtraData["code"] = mustJSONRaw(t, 0)
	resChild, err := h.engine.ProcessEvent(context.Background(), evNumZeroChild)
	if err != nil {
		t.Fatalf("evNumZeroChild failed: %v", err)
	}
	if !resChild.Converged || resChild.PrimaryAlertID != resNumZero.Alert.Alert.AlertID || resChild.TriggerEmitted {
		t.Fatalf("expected child converged to num:0 primary without trigger, got %+v", resChild)
	}

	// 4. 关闭主告警后，同组新告警应自动失效旧主并重新选主进入 Handle！
	h.now = h.now.Add(10 * time.Second)
	if err := h.engine.CloseAlert(context.Background(), handle.CloseAlertCommand{
		BKTenantID:   "tenant-a",
		AlertID:      resNumZero.Alert.Alert.AlertID,
		OperationID:  "close-agg-prim",
		OperatorKind: "system",
		CloseSource:  "auto_close",
		Reason:       "primary resolved",
	}); err != nil {
		t.Fatalf("CloseAlert failed: %v", err)
	}

	h.now = h.now.Add(10 * time.Second)
	evNewPrim := makeTestEvent(t, "tenant-a", "prom", "fp-agg-n0-new", "n0-new", "error", domain.EventActionTriggered, h.now)
	evNewPrim.ExtraData["cluster"] = mustJSONRaw(t, "prod-a")
	evNewPrim.ExtraData["code"] = mustJSONRaw(t, 0)
	resNewPrim, err := h.engine.ProcessEvent(context.Background(), evNewPrim)
	if err != nil {
		t.Fatalf("evNewPrim failed: %v", err)
	}
	if resNewPrim.Converged || !resNewPrim.TriggerEmitted {
		t.Fatalf("expected new primary elected after old primary closed, got %+v", resNewPrim)
	}
}

func TestPipelineConvergenceSchemePrecedence(t *testing.T) {
	relProvider := &staticRelationProvider{
		edges: map[policyv2.CMDBRelationEdge]bool{
			{
				PrimaryModel:      "host",
				PrimaryInstanceID: "host-p1",
				AsstID:            "host_runs_app",
				TargetModel:       "app",
				TargetInstanceID:  "app-c1",
			}: true,
		},
	}
	h := newTestHarness(t, func(d *Dependencies) {
		d.CMDBRelations = relProvider
	})

	// 同一 updated_at 下同时发布 aggregate / cmdb_dependency / custom_dependency 三条策略，
	// 验证方案优先级严格按 custom_dependency -> cmdb_dependency -> aggregate 执行。
	precBindings := []policyv2.FieldBinding{
		{Key: "severity", Path: "severity", Type: "text", Method: "path"},
		{Key: "zone", Path: "extra_data.zone", Type: "text", Method: "path"},
	}
	sameTime := h.now
	h.publishPolicy("tenant-a", 0, sameTime, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "a-agg", Name: "Agg", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{{
				ID: "r-agg",
				When: policyv2.WhenSpec{
					Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpIn, Values: []any{"critical", "error"}, HasValues: true},
					Schedule: allDaySchedule(),
				},
				Then: policyv2.RuleThen{
					Convergence: &policyv2.ConvergenceThen{
						Decision: "converge",
						Scheme: &policyv2.ConvergenceScheme{
							Type:    policyv2.SchemeAggregate,
							Window:  policyv2.DurationSpec{Value: 10, Unit: "minute"},
							GroupBy: []string{"zone"},
						},
					},
				},
			}},
		},
	}, precBindings...)
	h.publishPolicy("tenant-a", 0, sameTime, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "b-cmdb", Name: "CMDB", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{{
				ID: "r-cmdb",
				When: policyv2.WhenSpec{
					Schedule: allDaySchedule(),
				},
				Then: policyv2.RuleThen{
					Convergence: &policyv2.ConvergenceThen{
						Decision: "converge",
						Scheme: &policyv2.ConvergenceScheme{
							Type:   policyv2.SchemeCMDBDependency,
							Window: policyv2.DurationSpec{Value: 10, Unit: "minute"},
							Primary: &policyv2.ConvergenceEndpoint{
								Model: "host",
								Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "critical", HasValue: true},
							},
							Targets: []policyv2.CMDBConvergenceTarget{{
								Model:    "app",
								Relation: policyv2.CMDBRelation{AsstID: "host_runs_app"},
								Alert:    &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "error", HasValue: true},
							}},
						},
					},
				},
			}},
		},
	}, precBindings...)
	h.publishPolicy("tenant-a", 0, sameTime, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "z-custom", Name: "Custom", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Rules: []policyv2.Rule{{
				ID: "r-custom",
				When: policyv2.WhenSpec{
					Schedule: allDaySchedule(),
				},
				Then: policyv2.RuleThen{
					Convergence: &policyv2.ConvergenceThen{
						Decision: "converge",
						Scheme: &policyv2.ConvergenceScheme{
							Type:   policyv2.SchemeCustomDependency,
							Window: policyv2.DurationSpec{Value: 10, Unit: "minute"},
							Primary: &policyv2.ConvergenceEndpoint{
								Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "critical", HasValue: true},
							},
							Child: &policyv2.ConvergenceEndpoint{
								Alert: &policyv2.AlertExpr{Field: "zone", Op: policyv2.OpEq, ValueRef: "$primary.zone"},
							},
						},
					},
				},
			}},
		},
	}, precBindings...)

	evPrim := makeTestEvent(t, "tenant-a", "prom", "fp-prec-p1", "p1", "critical", domain.EventActionTriggered, h.now)
	evPrim.ModelID = "host"
	evPrim.ModelInstID = "host-p1"
	evPrim.ExtraData["zone"] = mustJSONRaw(t, "sz")
	if _, err := h.engine.ProcessEvent(context.Background(), evPrim); err != nil {
		t.Fatalf("prim failed: %v", err)
	}

	h.now = h.now.Add(time.Minute)
	evChild := makeTestEvent(t, "tenant-a", "prom", "fp-prec-c1", "c1", "error", domain.EventActionTriggered, h.now)
	evChild.ModelID = "app"
	evChild.ModelInstID = "app-c1"
	evChild.ExtraData["zone"] = mustJSONRaw(t, "sz")
	res, err := h.engine.ProcessEvent(context.Background(), evChild)
	if err != nil {
		t.Fatalf("child failed: %v", err)
	}
	if !res.Converged || res.ConvergencePolicy != "z-custom" {
		t.Fatalf("expected custom_dependency (z-custom) to win over cmdb_dependency & aggregate, got %+v", res)
	}
}

func TestPipelineShieldPolicyDeletedTriggersReopen(t *testing.T) {
	h := newTestHarness(t)

	h.publishPolicy("tenant-a", 0, h.now, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindShield,
		Metadata: policyv2.Metadata{
			ID:      "shield-del",
			Name:    "Temp Shield",
			Enabled: policyv2.BoolPtr(true),
		},
		Scope: policyv2.ScopeSpec{Space: "100"},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "ingested_at",
			Rules: []policyv2.Rule{{
				ID: "r1",
				When: policyv2.WhenSpec{
					Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "error", HasValue: true},
					Schedule: &policyv2.ScheduleSpec{
						Windows: []policyv2.ScheduleWindow{
							{Type: policyv2.WindowOnce, StartAt: "2026-12-09T09:00:00Z", EndAt: "2026-12-09T18:00:00Z"},
						},
					},
				},
				Then: policyv2.RuleThen{
					Shield: &policyv2.ShieldThen{Decision: "shield", Reason: "temp window"},
				},
			}},
		},
	})

	ev := makeTestEvent(t, "tenant-a", "prom", "fp-sh-del", "sd-1", "error", domain.EventActionTriggered, h.now)
	res, err := h.engine.ProcessEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("ProcessEvent failed: %v", err)
	}
	if !res.Shielded || res.TriggerEmitted {
		t.Fatalf("expected alert shielded, got %+v", res)
	}

	// 在原时间窗内删除屏蔽策略（Tombstone）后执行 RecheckShields -> 立即解除屏蔽并放行 Handle。
	if _, err := h.catalog.Delete(context.Background(), policyv2.DeleteRequest{
		SchemaVersion:   policyv2.SchemaVersion,
		TenantID:        "tenant-a",
		Kind:            policyv2.KindShield,
		ID:              "shield-del",
		ExpectedVersion: 1,
		OperationID:     "op-del-shield-1",
	}); err != nil {
		t.Fatalf("delete shield policy failed: %v", err)
	}

	recheckRes, err := h.engine.RecheckShields(context.Background(), "tenant-a", h.now.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("RecheckShields failed: %v", err)
	}
	if recheckRes.Reopened != 1 || recheckRes.Triggered != 1 {
		t.Fatalf("expected 1 reopened & triggered after shield policy delete, got %+v", recheckRes)
	}
}
