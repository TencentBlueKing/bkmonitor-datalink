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
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type stubHistoryReader struct {
	samples []HistorySample
	next    string
}

func (s *stubHistoryReader) QueryHistory(_ context.Context, _ HistoryQuery) ([]HistorySample, string, error) {
	return s.samples, s.next, nil
}

func TestPreviewThreeModes(t *testing.T) {
	ctx := context.Background()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	bindings := standardBindings()

	t.Run("range_skips_enabled_and_schedule_and_isolates_tenant", func(t *testing.T) {
		p, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: sh-disabled, name: 停用草稿, enabled: false }
scope: { space: "2" }
spec:
  timeBasis: ingested_at
  rules:
    - id: r1
      when:
        target: { model: cw-Host }
        alert: { field: name, op: contains, value: "CPU" }
        schedule: { windows: [{ type: daily, startTime: "01:00:00", endTime: "02:00:00" }] }
      then: { decision: shield, reason: "maint" }
`))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}

		history := &stubHistoryReader{
			samples: []HistorySample{
				{ID: "a1", TenantID: "t1", Space: "2", ModelID: "cw-Host", Timestamp: time.Date(2026, 12, 9, 15, 0, 0, 0, shanghai), Fields: map[string]any{"title": "CPU high"}},
				{ID: "a2", TenantID: "t1", Space: "3", ModelID: "cw-Host", Fields: map[string]any{"title": "CPU high"}},
				{ID: "a3", TenantID: "t2", Space: "2", ModelID: "cw-Host", Fields: map[string]any{"title": "CPU high"}},
			},
			next: "cursor-next",
		}
		ps := NewPreviewService(PreviewDeps{History: history})
		resp, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1",
			Mode:     PreviewModeRange,
			Draft:    &PreviewDraft{Policy: p, FieldBindings: bindings},
		})
		if err != nil {
			t.Fatalf("range preview failed: %v", err)
		}
		if resp.Range == nil || resp.Range.Count != 1 || resp.Range.Scanned != 3 || resp.Range.UnavailableCount != 1 || resp.Range.Next != "cursor-next" {
			t.Fatalf("unexpected range result: %+v", resp.Range)
		}
		if len(resp.Range.SkippedDimensions) != 2 || resp.Range.SkippedDimensions[0] != "enabled" || resp.Range.SkippedDimensions[1] != "schedule" {
			t.Fatalf("unexpected skipped_dimensions: %v", resp.Range.SkippedDimensions)
		}
	})

	t.Run("simulate_suppression_sequence_debounce", func(t *testing.T) {
		p, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy
metadata: { id: sup-1, name: 防抖, enabled: true }
scope: { space: "2" }
spec:
  timeBasis: processed_at
  rules:
    - id: r1
      when:
        target: { model: cw-Host }
        alert: { field: name, op: contains, value: "CPU" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: debounce
        debounce: { window: { value: 5, unit: minute }, threshold: 3 }
`))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}

		ps := NewPreviewService(PreviewDeps{})
		t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, shanghai)
		resp, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1",
			Mode:     PreviewModeSimulate,
			Draft:    &PreviewDraft{Policy: p, FieldBindings: bindings},
			Events: []HistorySample{
				{ID: "E1", TenantID: "t1", Space: "2", Source: "s1", Fingerprint: "fp1", ModelID: "cw-Host", Timestamp: t0, Fields: map[string]any{"title": "CPU high"}},
				{ID: "E2", TenantID: "t1", Space: "2", Source: "s1", Fingerprint: "fp1", ModelID: "cw-Host", Timestamp: t0.Add(2 * time.Minute), Fields: map[string]any{"title": "CPU high"}},
				{ID: "E3", TenantID: "t1", Space: "2", Source: "s1", Fingerprint: "fp1", ModelID: "cw-Host", Timestamp: t0.Add(4 * time.Minute), Fields: map[string]any{"title": "CPU high"}},
			},
		})
		if err != nil {
			t.Fatalf("simulate suppression failed: %v", err)
		}
		evs := resp.Simulate.Events
		if len(evs) != 3 || evs[0].Decision != "suppressed" || evs[1].Decision != "suppressed" || evs[2].Decision != "allow" || !evs[2].CreateAlert {
			t.Fatalf("unexpected suppression sequence outcomes: %+v", evs)
		}
	})

	t.Run("simulate_convergence_custom_and_aggregate", func(t *testing.T) {
		p, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata: { id: conv-1, name: 宿主机收敛, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: converge
        scheme:
          type: custom_dependency
          window: { value: 5, unit: minute }
          primary:
            alert: { field: name, op: contains, value: "主机宕机" }
          child:
            alert:
              all:
                - { field: name, op: contains, value: "心跳丢失" }
                - { field: model_inst_id, op: eq, valueRef: "$primary.model_inst_id" }
                - { field: content, op: contains, valueTemplate: "宿主 {{primary.object}} 宕机" }
`))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		ps := NewPreviewService(PreviewDeps{})
		t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, shanghai)
		t1 := t0.Add(2 * time.Minute)
		resp, err := ps.Preview(ctx, PreviewRequest{
			TenantID:    "t1",
			Mode:        PreviewModeSimulate,
			EvaluatedAt: &t1,
			Draft:       &PreviewDraft{Policy: p, FieldBindings: bindings},
			ActivePrimaries: []HistorySample{
				{ID: "ALARM-001", TenantID: "t1", Space: "2", Timestamp: t0, Fields: map[string]any{"title": "主机宕机", "subject_id": "host-101", "object": "10.0.0.1"}},
			},
			Alert: &HistorySample{
				ID: "ALARM-002", TenantID: "t1", Space: "2", Timestamp: t1,
				Fields: map[string]any{"title": "Agent 心跳丢失", "subject_id": "host-101", "content": "宿主 10.0.0.1 宕机导致失联"},
			},
		})
		if err != nil {
			t.Fatalf("simulate convergence failed: %v", err)
		}
		if !resp.Simulate.Matched || resp.Simulate.PrimaryAlertID != "ALARM-001" || resp.Simulate.ChildStatus != "converging" {
			t.Fatalf("unexpected convergence result: %+v", resp.Simulate)
		}

		// 验证 cmdb_dependency 有向关系收敛。
		pCMDB, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata: { id: conv-cmdb, name: CMDB 依赖, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r-cmdb
      when:
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: converge
        scheme:
          type: cmdb_dependency
          window: { value: 5, unit: minute }
          primary:
            model: cw-Switch
            alert: { field: name, op: contains, value: "交换机中断" }
          targets:
            - model: cw-Host
              relation: { asstId: "switch_connect_host" }
              alert: { field: name, op: contains, value: "主机不可达" }
`))
		if err != nil {
			t.Fatalf("parse cmdb_dependency failed: %v", err)
		}
		respCMDB, err := ps.Preview(ctx, PreviewRequest{
			TenantID:    "t1",
			Mode:        PreviewModeSimulate,
			EvaluatedAt: &t1,
			Draft:       &PreviewDraft{Policy: pCMDB, FieldBindings: bindings},
			ActivePrimaries: []HistorySample{
				{ID: "SW-1", TenantID: "t1", Space: "2", ModelID: "cw-Switch", InstanceID: "sw-01", Timestamp: t0, Fields: map[string]any{"title": "交换机中断"}},
			},
			Alert: &HistorySample{
				ID: "H-1", TenantID: "t1", Space: "2", ModelID: "cw-Host", InstanceID: "h-01", Timestamp: t1, Fields: map[string]any{"title": "主机不可达"},
			},
			CMDBRelations: []CMDBRelationEdge{
				{PrimaryModel: "cw-Switch", PrimaryInstanceID: "sw-01", AsstID: "switch_connect_host", TargetModel: "cw-Host", TargetInstanceID: "h-01"},
			},
		})
		if err != nil || !respCMDB.Simulate.Matched || respCMDB.Simulate.PrimaryAlertID != "SW-1" {
			t.Fatalf("cmdb_dependency simulation failed: %+v err=%v", respCMDB.Simulate, err)
		}

		// 验证 aggregate：分组字段有效则收敛，缺失或空白字符串则跳过不兜底聚在一起。
		pAgg, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata: { id: conv-agg, name: 关联聚合, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r-agg
      when:
        target: { model: cw-Host }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: converge
        scheme:
          type: aggregate
          window: { value: 5, unit: minute }
          groupBy: ["model_inst_id", "source_name"]
`))
		if err != nil {
			t.Fatalf("parse aggregate failed: %v", err)
		}
		respAggHit, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1", Mode: PreviewModeSimulate, EvaluatedAt: &t1,
			Draft:           &PreviewDraft{Policy: pAgg, FieldBindings: bindings},
			ActivePrimaries: []HistorySample{{ID: "P-1", TenantID: "t1", Space: "2", ModelID: "cw-Host", Timestamp: t0, Fields: map[string]any{"subject_id": "h-1", "event_source_id": "src1"}}},
			Alert:           &HistorySample{ID: "C-1", TenantID: "t1", Space: "2", ModelID: "cw-Host", Timestamp: t1, Fields: map[string]any{"subject_id": "h-1", "event_source_id": "src1"}},
		})
		if err != nil || !respAggHit.Simulate.Matched || respAggHit.Simulate.PrimaryAlertID != "P-1" {
			t.Fatalf("aggregate valid match failed: %+v err=%v", respAggHit.Simulate, err)
		}
		respAggBlank, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1", Mode: PreviewModeSimulate, EvaluatedAt: &t1,
			Draft:           &PreviewDraft{Policy: pAgg, FieldBindings: bindings},
			ActivePrimaries: []HistorySample{{ID: "P-2", TenantID: "t1", Space: "2", ModelID: "cw-Host", Timestamp: t0, Fields: map[string]any{"subject_id": "   ", "event_source_id": "src1"}}},
			Alert:           &HistorySample{ID: "C-2", TenantID: "t1", Space: "2", ModelID: "cw-Host", Timestamp: t1, Fields: map[string]any{"subject_id": "   ", "event_source_id": "src1"}},
		})
		if err != nil || respAggBlank.Simulate.Matched {
			t.Fatalf("aggregate blank groupBy must NOT match, got %+v err=%v", respAggBlank.Simulate, err)
		}
	})

	t.Run("simulate_handle_arbitration_and_calendar_exclude", func(t *testing.T) {
		svc := NewService(NewMemoryStore())
		// 已发布低优先级 dispatch (priority=20)
		pDispatch, _ := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata: { id: h-dispatch, name: 分派, enabled: true }
scope: { space: "2" }
spec:
  priority: 20
  rules:
    - id: r-d
      when:
        alert: { field: severity, op: eq, value: "critical" }
        schedule:
          windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }]
          calendar: { ref: "cal-holiday", mode: exclude }
      then:
        action: dispatch
        assignees: { dutyGroups: ["duty-sre"] }
        remark: "排查 {{object}}"
`))
		_, err := svc.Publish(ctx, PublishRequest{
			SchemaVersion: SchemaVersion, TenantID: "t1", Kind: KindHandle, ID: "h-dispatch",
			ExpectedVersion: 0, OperationID: "op-h1",
			Spec: PublishSpec{Policy: pDispatch, FieldBindings: bindings, BindingsDigest: ComputeBindingsDigest(bindings)},
		})
		if err != nil {
			t.Fatalf("publish h-dispatch failed: %v", err)
		}

		// 同优先级 auto_close (priority=20) 应胜过 dispatch！
		pClose, _ := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata: { id: h-close, name: 自动关闭, enabled: true }
scope: { space: "2" }
spec:
  priority: 20
  rules:
    - id: r-c
      when:
        alert: { field: severity, op: eq, value: "critical" }
        schedule:
          windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }]
      then:
        action: auto_close
        reason: "已知演练自动关闭"
`))

		ps := NewPreviewService(PreviewDeps{Service: svc})
		at := time.Date(2026, 12, 9, 14, 0, 0, 0, shanghai)
		resp, err := ps.Preview(ctx, PreviewRequest{
			TenantID:         "t1",
			Mode:             PreviewModeSimulate,
			EvaluatedAt:      &at,
			IncludePublished: true,
			Draft:            &PreviewDraft{Policy: pClose, FieldBindings: bindings},
			Alert: &HistorySample{
				ID: "A-1", TenantID: "t1", Space: "2",
				Fields: map[string]any{"severity": "critical", "object": "10.0.0.9"},
			},
			CalendarSnapshots: map[string]CalendarSnapshot{
				"cal-holiday": {Ref: "cal-holiday"},
			},
		})
		if err != nil {
			t.Fatalf("simulate handle failed: %v", err)
		}
		if !resp.Simulate.Matched || resp.Simulate.WinningPolicy != "h-close" || resp.Simulate.Action != "auto_close" {
			t.Fatalf("expected auto_close to win same-priority arbitration, got %+v", resp.Simulate)
		}
	})

	t.Run("enrich_debug_cmdb_atomicity_and_normal_steps", func(t *testing.T) {
		p, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata: { id: enr-1, name: 丰富调试, enabled: true }
scope: { source: src_1 }
spec:
  rules:
    - id: r-normal
      name: 常规转换
      stage: normal
      when:
        alert: { field: name, op: contains, value: "MySQL" }
      then:
        mode: transform
        steps:
          - { id: s-set, type: set, targetField: custom_component, value: "mysql-{{custom_region}}", overwrite: true }
          - { id: s-extract, type: extract, sourceField: content, pattern: "port=([0-9]+)", group: 1, targetField: custom_port, overwrite: true }
          - { id: s-replace, type: replace, sourceField: name, pattern: "^\\[TEST\\]\\s*", replacement: "", targetField: name, overwrite: true }
    - id: r-cmdb
      name: 主机定位
      stage: cmdb
      when:
        alert: { field: object, op: contains, value: "10.0." }
      then:
        mode: lookup_cmdb
        model: cw-Host
        instanceMatch:
          all:
            - { alertField: object, op: eq, modelAttr: bk_host_innerip }
        mappings:
          - { targetField: custom_region, modelAttr: bk_region, overwrite: false }
`))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		ps := NewPreviewService(PreviewDeps{})
		resp, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1",
			Mode:     PreviewModeEnrichDebug,
			Draft:    &PreviewDraft{Policy: p, FieldBindings: bindings},
			Input: &HistorySample{
				ID: "ev-1", TenantID: "t1", Source: "src_1",
				Fields: map[string]any{
					"title":   "[TEST] MySQL high",
					"object":  "10.0.1.11",
					"content": "instance port=3306 busy",
				},
			},
			CMDBInstances: []CMDBInstance{
				{ModelID: "cw-Host", InstanceID: "h-101", EntityUID: "cw-Host|h-101", Attributes: map[string]any{"bk_host_innerip": "10.0.1.11", "bk_region": "ap-guangzhou"}},
			},
		})
		if err != nil {
			t.Fatalf("enrich_debug failed: %v", err)
		}
		ed := resp.EnrichDebug
		if ed == nil || len(ed.Rules) != 2 || ed.Rules[0].RuleID != "r-cmdb" || ed.Rules[0].Status != "succeeded" || ed.Rules[1].Status != "succeeded" {
			t.Fatalf("unexpected enrich_debug trace: %+v", ed)
		}
		if ed.FinalView["title"] != "MySQL high" {
			t.Fatalf("expected replaced title, got %v", ed.FinalView["title"])
		}
		extra := ed.FinalView["extra_data"].(map[string]any)
		if extra["region"] != "ap-guangzhou" || extra["component"] != "mysql-ap-guangzhou" || extra["port"] != "3306" {
			t.Fatalf("unexpected enriched extra_data: %+v", extra)
		}
		if ed.RawOverrides["title"] != "[TEST] MySQL high" {
			t.Fatalf("expected raw_overrides[title] preserved, got %+v", ed.RawOverrides)
		}

		// 歧义实例（匹配 2 台主机）时 CMDB 不提交半套结果，但后续 normal 规则仍隔离执行。
		respAmb, err := ps.Preview(ctx, PreviewRequest{
			TenantID: "t1",
			Mode:     PreviewModeEnrichDebug,
			Draft:    &PreviewDraft{Policy: p, FieldBindings: bindings},
			Input: &HistorySample{
				ID: "ev-2", TenantID: "t1", Source: "src_1",
				Fields: map[string]any{"title": "[TEST] MySQL high", "object": "10.0.1.11", "content": "port=3307"},
			},
			CMDBInstances: []CMDBInstance{
				{ModelID: "cw-Host", InstanceID: "h-1", Attributes: map[string]any{"bk_host_innerip": "10.0.1.11", "bk_region": "gz"}},
				{ModelID: "cw-Host", InstanceID: "h-2", Attributes: map[string]any{"bk_host_innerip": "10.0.1.11", "bk_region": "sh"}},
			},
		})
		if err != nil {
			t.Fatalf("ambiguous enrich_debug failed: %v", err)
		}
		if respAmb.EnrichDebug.Rules[0].Status != "failed" {
			t.Fatalf("expected cmdb rule failed on 2 instances, got %+v", respAmb.EnrichDebug.Rules[0])
		}
		if _, hasSubj := respAmb.EnrichDebug.FinalView["subject_id"]; hasSubj {
			t.Fatalf("ambiguous cmdb must not commit subject_id")
		}
	})
}

func TestHTTPHandlerAllV2Endpoints(t *testing.T) {
	ctx := context.Background()
	svc := NewService(NewMemoryStore())
	h := NewHandler(svc, nil)

	// 1. POST /api/v2/policies/validate (YAML)
	yamlBody := `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: http-sh-1, name: HTTP 屏蔽测试, enabled: true }
scope: { space: "2" }
spec:
  timeBasis: ingested_at
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "CPU 高负载" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "机房维护" }
`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/policies/validate", bytes.NewBufferString(yamlBody))
	req.Header.Set("Content-Type", "application/yaml")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /validate YAML status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. PUT /api/v2/policies/{kind}/{id}
	pubReq := sampleShieldPublishReq("t1", "http-sh-1", 0, "http-op-1", "机房维护")
	pubBytes, _ := json.Marshal(pubReq)
	req = httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/v2/policies/AlertShieldPolicy/http-sh-1", bytes.NewReader(pubBytes))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rel Release
	if err := json.Unmarshal(rec.Body.Bytes(), &rel); err != nil || rel.Version != 1 {
		t.Fatalf("unexpected PUT release: %+v err=%v", rel, err)
	}

	// 3. GET /api/v2/policies/{kind}/{id}
	req = httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v2/policies/AlertShieldPolicy/http-sh-1?bk_tenant_id=t1", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET policy status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. GET /api/v2/policies/{kind}/{id}/releases/{version}
	req = httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v2/policies/AlertShieldPolicy/http-sh-1/releases/1?bk_tenant_id=t1", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET release status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. GET /api/v2/policies (cursor pagination)
	req = httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v2/policies?bk_tenant_id=t1&kind=AlertShieldPolicy&limit=10", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("LIST policies status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp ListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil || len(listResp.Items) != 1 {
		t.Fatalf("unexpected LIST result: %+v err=%v", listResp, err)
	}

	// 6. GET /internal/v2/policy-catalog
	req = httptest.NewRequestWithContext(ctx, http.MethodGet, "/internal/v2/policy-catalog?bk_tenant_id=t1&kind=AlertShieldPolicy", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET internal catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	var catResp CatalogSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &catResp); err != nil || len(catResp.Releases) != 1 {
		t.Fatalf("unexpected catalog: %+v err=%v", catResp, err)
	}

	// 7. POST /api/v2/policies/preview (引用已发布不可变 Release 做 simulate)
	evalAt := time.Date(2026, 12, 9, 3, 0, 0, 0, time.FixedZone("CST", 8*3600))
	prevBytes, _ := json.Marshal(PreviewRequest{
		TenantID:    "t1",
		Mode:        PreviewModeSimulate,
		EvaluatedAt: &evalAt,
		ReleaseRef:  &ReleaseRef{Kind: KindShield, ID: "http-sh-1", Version: 1},
		Alert: &HistorySample{
			ID: "al-1", TenantID: "t1", Space: "2",
			Fields: map[string]any{"title": "CPU 高负载"},
		},
	})
	req = httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v2/policies/preview", bytes.NewReader(prevBytes))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var prevResp PreviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &prevResp); err != nil || prevResp.Simulate == nil || !prevResp.Simulate.Matched || prevResp.Simulate.Decision != "shield" {
		t.Fatalf("unexpected preview response: %+v err=%v", prevResp, err)
	}

	// 8. DELETE /api/v2/policies/{kind}/{id}（携带 spec 必须被严格拒绝）
	req = httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/v2/policies/AlertShieldPolicy/http-sh-1", bytes.NewBufferString(`{"schema_version":2,"bk_tenant_id":"t1","expected_version":1,"operation_id":"del-bad","spec":{}}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("DELETE with spec must return 400, got %d", rec.Code)
	}

	delBytes, _ := json.Marshal(DeleteRequest{
		SchemaVersion:   SchemaVersion,
		TenantID:        "t1",
		ExpectedVersion: 1,
		OperationID:     "http-del-1",
	})
	req = httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/v2/policies/AlertShieldPolicy/http-sh-1", bytes.NewReader(delBytes))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	var delRel Release
	if err := json.Unmarshal(rec.Body.Bytes(), &delRel); err != nil || !delRel.Deleted || delRel.Version != 2 {
		t.Fatalf("unexpected DELETE release: %+v err=%v", delRel, err)
	}
}
