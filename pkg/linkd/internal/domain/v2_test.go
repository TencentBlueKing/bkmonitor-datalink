// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package domain_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
)

func TestComputeSourceFactDigestDeterministicAndEnrichImmune(t *testing.T) {
	t.Parallel()
	base := validEvent()
	base.BKBizID = 2
	base.SourceName = "Prometheus"
	base.Object = "10.0.0.1"
	base.Severity = "warning"
	base.Action = domain.EventActionTriggered
	base.ExtraData = domain.JSONObject{"region": json.RawMessage(`"华南"`), "meta": json.RawMessage(`{ "b": 2, "a": 1 }`)}
	d1 := base.ComputeSourceFactDigest()
	if !strings.HasPrefix(d1, "sha256:") || len(d1) != len("sha256:")+64 {
		t.Fatalf("unexpected digest format: %q", d1)
	}

	// 时区表示、JSON 空白及丰富元数据变化不影响原始事实摘要。
	variant := base.Clone()
	variant.OccurredAt = variant.OccurredAt.In(time.FixedZone("CST", 8*3600))
	variant.ExtraData["meta"] = json.RawMessage(`{"a":1,"b":2}`)
	at := base.CreateAt.Add(time.Second)
	variant.EnrichStatus = domain.EnrichStatusSucceeded
	variant.EnrichedAt = &at
	variant.EnrichConfigDigest = "sha256:cfg"
	variant.EnrichPolicyID = "enrich-1"
	variant.EnrichPolicyVersion = 3
	variant.RawOverrides = []domain.RawFieldOverride{{Path: "title", Existed: true, Value: "old"}}
	variant.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}
	variant.RelatedAlertIDs = []string{"alert-1"}
	if d2 := variant.ComputeSourceFactDigest(); d2 != d1 {
		t.Fatalf("digest changed on non-source fields: got %q want %q", d2, d1)
	}

	// 修改任意原始业务事实必须产生不同摘要。
	mutated := base.Clone()
	mutated.BKBizID = 3
	if mutated.ComputeSourceFactDigest() == d1 {
		t.Fatal("digest did not change when bk_biz_id changed")
	}
	mutated = base.Clone()
	mutated.ExtraData["region"] = json.RawMessage(`"华东"`)
	if mutated.ComputeSourceFactDigest() == d1 {
		t.Fatal("digest did not change when extra_data changed")
	}
}

func TestEventRestoreOriginalLosslessRoundTrip(t *testing.T) {
	t.Parallel()
	original := validEvent()
	original.BKBizID = 0
	original.Title = "[TEST] MySQL 主库连接异常"
	original.Object = "10.0.0.1"
	original.Severity = "warning"
	original.Action = domain.EventActionTriggered
	original.DimensionInfo = "host=10.0.0.1"
	original.Dimensions["role"] = domain.NewStringScalar("master")
	original.Labels["env"] = domain.NewStringScalar("")
	original.ExtraData = domain.JSONObject{
		"region":   json.RawMessage(`"华南"`),
		"empty":    json.RawMessage(`""`),
		"zero":     json.RawMessage(`0`),
		"flag":     json.RawMessage(`false`),
		"nullable": json.RawMessage(`null`),
		"nested":   json.RawMessage(`{"a":"old","keep":1}`),
	}
	var err error
	original, err = original.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	original.SourceFactDigest = original.ComputeSourceFactDigest()

	// 模拟 Linkd 2.0 Enrich 直接覆写本体并记录 RawOverrides 与 EnrichTrace。
	enriched := original.Clone()
	enriched.BKBizID = 42
	enriched.Title = "MySQL 主库连接异常"
	enriched.Object = "mysql-master-01"
	enriched.ModelID = "cw-Host"
	enriched.ModelInstID = "1001"
	enriched.ModelName = "主机"
	enriched.Dimensions["role"] = domain.NewStringScalar("primary")
	enriched.Dimensions["idc"] = domain.NewStringScalar("sh")
	enriched.Labels["env"] = domain.NewStringScalar("prod")
	enriched.ExtraData["region"] = json.RawMessage(`"华东"`)
	enriched.ExtraData["empty"] = json.RawMessage(`"filled"`)
	enriched.ExtraData["zero"] = json.RawMessage(`99`)
	enriched.ExtraData["flag"] = json.RawMessage(`true`)
	enriched.ExtraData["nullable"] = json.RawMessage(`"non-null"`)
	enriched.ExtraData["custom_component"] = json.RawMessage(`"mysql-华东"`)
	enriched.ExtraData["nested"] = json.RawMessage(`{"a":"new","added":"x","keep":1}`)
	enriched.RawOverrides = []domain.RawFieldOverride{
		{Path: "bk_biz_id", Existed: true, Value: int64(0)},
		{Path: "title", Existed: true, Value: "[TEST] MySQL 主库连接异常"},
		{Path: "object", Existed: true, Value: "10.0.0.1"},
		{Path: "model_id", Existed: false},
		{Path: "model_inst_id", Existed: false},
		{Path: "model_name", Existed: false},
		{Path: "dimensions.role", Existed: true, Value: "master"},
		{Path: "dimensions.idc", Existed: false},
		{Path: "labels.env", Existed: true, Value: ""},
		{Path: "extra_data.region", Existed: true, Value: "华南"},
		{Path: "extra_data.empty", Existed: true, Value: ""},
		{Path: "extra_data.zero", Existed: true, Value: int64(0)},
		{Path: "extra_data.flag", Existed: true, Value: false},
		{Path: "extra_data.nullable", Existed: true, Value: nil},
		{Path: "extra_data.custom_component", Existed: false},
		{Path: "extra_data.nested.a", Existed: true, Value: "old"},
		{Path: "extra_data.nested.added", Existed: false},
	}
	at := original.CreateAt.Add(time.Second)
	enriched.EnrichStatus = domain.EnrichStatusSucceeded
	enriched.EnrichedAt = &at
	enriched.EnrichConfigDigest = "sha256:enrich-v2"
	enriched.EnrichPolicyID = "enrich-demo"
	enriched.EnrichPolicyVersion = 2
	enriched.EnrichTrace = &domain.EnrichTrace{
		PrimarySeverity: "warning",
		Rules: []domain.EnrichRuleTrace{{
			RuleID:       "r-normal",
			Stage:        "normal",
			Status:       domain.EnrichStatusSucceeded,
			ChangedPaths: []string{"title", "extra_data.region"},
			Steps: []domain.EnrichStepTrace{{
				StepID:     "s-1",
				Type:       "replace",
				Status:     domain.EnrichStatusSucceeded,
				TargetPath: "title",
				Before:     "[TEST] MySQL 主库连接异常",
				After:      "MySQL 主库连接异常",
			}},
		}},
		EvaluationOverrides: map[string]map[string]any{"critical": {"title": "crit"}},
	}

	if err := enriched.Validate(); err != nil {
		t.Fatalf("v2 enriched event validate failed: %v", err)
	}

	// 经过完整 JSON 持久化往返后，依然 100% 无损还原（含 "" / 0 / false / null）。
	encoded, err := json.Marshal(enriched)
	if err != nil {
		t.Fatal(err)
	}
	var decoded domain.Event
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	restored, err := decoded.RestoreOriginal()
	if err != nil {
		t.Fatalf("RestoreOriginal failed: %v", err)
	}
	if !reflect.DeepEqual(restored, original) {
		t.Fatalf("restored differs from original:\nrestored=%#v\noriginal=%#v", restored, original)
	}
	if restored.ComputeSourceFactDigest() != original.SourceFactDigest {
		t.Fatalf("restored digest mismatch: got %q want %q", restored.ComputeSourceFactDigest(), original.SourceFactDigest)
	}

	// 禁止覆盖不可变锚点。
	bad := enriched.Clone()
	bad.RawOverrides = append(bad.RawOverrides, domain.RawFieldOverride{Path: "fingerprint", Existed: true, Value: "x"})
	if _, err := bad.RestoreOriginal(); err == nil {
		t.Fatal("immutable anchor override was accepted")
	}
}

func TestSelectPrimaryEvaluation(t *testing.T) {
	t.Parallel()
	prio := map[string]int{"critical": 1, "warning": 2, "info": 3}

	single, ok := domain.SelectPrimaryEvaluation([]domain.EventEvaluation{{Severity: "info", Action: domain.EventActionResolved}}, prio)
	if !ok || single.Severity != "info" || single.Action != domain.EventActionResolved {
		t.Fatalf("single=%+v ok=%v", single, ok)
	}

	// triggered 优先于更高严重度的 resolved。
	mixed, ok := domain.SelectPrimaryEvaluation([]domain.EventEvaluation{
		{Severity: "critical", Action: domain.EventActionResolved},
		{Severity: "warning", Action: domain.EventActionTriggered},
		{Severity: "info", Action: domain.EventActionTriggered},
	}, prio)
	if !ok || mixed.Severity != "warning" || mixed.Action != domain.EventActionTriggered {
		t.Fatalf("mixed=%+v", mixed)
	}

	// 无 triggered 时按最高严重度选择，__ALL__ 优先级最低。
	resolvedOnly, ok := domain.SelectPrimaryEvaluation([]domain.EventEvaluation{
		{Severity: domain.SeverityAll, Action: domain.EventActionClosed},
		{Severity: "info", Action: domain.EventActionResolved},
		{Severity: "critical", Action: domain.EventActionResolved},
	}, prio)
	if !ok || resolvedOnly.Severity != "critical" || resolvedOnly.Action != domain.EventActionResolved {
		t.Fatalf("resolvedOnly=%+v", resolvedOnly)
	}
}

func TestEventRedeliveryImmuneToEnrichOverride(t *testing.T) {
	t.Parallel()
	incoming := validEvent()
	incoming.BKBizID = 10
	incoming.Title = "raw title"
	incoming.ExtraData = domain.JSONObject{"region": json.RawMessage(`"华南"`)}
	var err error
	incoming, err = incoming.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	incoming.SourceFactDigest = incoming.ComputeSourceFactDigest()

	stored := incoming.Clone()
	stored.BKBizID = 20
	stored.Title = "enriched title"
	stored.ExtraData["region"] = json.RawMessage(`"华东"`)
	stored.RawOverrides = []domain.RawFieldOverride{
		{Path: "bk_biz_id", Existed: true, Value: int64(10)},
		{Path: "title", Existed: true, Value: "raw title"},
		{Path: "extra_data.region", Existed: true, Value: "华南"},
	}
	at := stored.CreateAt.Add(time.Second)
	stored.EnrichStatus = domain.EnrichStatusSucceeded
	stored.EnrichedAt = &at
	stored.EnrichConfigDigest = "sha256:cfg"
	stored.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}
	stored.RelatedAlertIDs = []string{"alert-1"}

	if err := domain.ValidateEventRedelivery(incoming, stored); err != nil {
		t.Fatalf("redelivery after enrich override rejected: %v", err)
	}

	// 来源内容变化导致 SourceFactDigest 变化时必须判为冲突。
	conflicting := incoming.Clone()
	conflicting.Content = "different source payload"
	conflicting.SourceFactDigest = conflicting.ComputeSourceFactDigest()
	if err := domain.ValidateEventRedelivery(conflicting, stored); err == nil {
		t.Fatal("conflicting source_fact_digest was accepted")
	}

	// 不可变锚点不一致时即使摘要被伪造也必须拒绝。
	badAnchor := incoming.Clone()
	badAnchor.Fingerprint = "other-fp"
	if err := domain.ValidateEventRedelivery(badAnchor, stored); err == nil {
		t.Fatal("mismatched anchor was accepted")
	}
}

func TestAlertV2ValidationAndReplacement(t *testing.T) {
	t.Parallel()
	alert := validAlert()
	alert.BKBizID = 2
	alert.SourceName = "Prometheus"
	alert.Object = "10.0.0.1"
	alert.ModelID = "cw-Host"
	alert.ModelInstID = "1001"
	alert.ModelName = "主机"
	alert.StrategyID = "strategy-1"
	alert.StrategyName = "CPU 策略"
	alert.ItemID = "item-1"
	alert.Item = "CPU 使用率"
	alert.MetricID = "node_cpu_seconds_total"
	alert.DimensionInfo = "ip=10.0.0.1"
	alert.IngestedAt = alert.CreateAt
	alert.ResponseState = domain.AlertResponseStateMasking
	alert.PolicyTagKeys = []string{"tag-b", "tag-a", "tag-a"}
	nextCheck := alert.UpdateAt.Add(time.Hour)
	alert.Shield = domain.AlertShield{
		State:       "masking",
		Active:      true,
		NextCheckAt: &nextCheck,
		PolicyID:    "shield-night",
		Reason:      "夜间维护",
	}
	alert.Convergence = &domain.AlertConvergence{
		State:          "converging",
		Role:           "child",
		PrimaryAlertID: "alert-primary",
		PolicyID:       "conv-1",
		Scheme:         "aggregate",
		ChildCount:     0,
		Detail:         domain.JSONObject{"group": json.RawMessage(`"g1"`)},
	}
	alert.Disposal = &domain.AlertDisposal{
		Status:       domain.AlertDisposalStatusManual,
		Action:       "dispatch",
		PolicyID:     "handle-1",
		Assignees:    []string{"bob", "alice", "bob"},
		Responder:    "alice",
		NotifyStatus: "sent",
		UpdatedAt:    alert.UpdateAt,
		Summary:      domain.JSONObject{"step": json.RawMessage(`"dispatched"`)},
	}
	alert.Enrich = domain.JSONObject{}
	alert.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}
	alert.RawOverrides = []domain.RawFieldOverride{{Path: "title", Existed: true, Value: "raw"}}

	normalized, err := alert.Normalize()
	if err != nil {
		t.Fatalf("v2 alert normalize failed: %v", err)
	}
	if !reflect.DeepEqual(normalized.PolicyTagKeys, []string{"tag-a", "tag-b"}) {
		t.Fatalf("policy_tag_keys not canonical: %v", normalized.PolicyTagKeys)
	}
	if !reflect.DeepEqual(normalized.Disposal.Assignees, []string{"alice", "bob"}) {
		t.Fatalf("disposal assignees not canonical: %v", normalized.Disposal.Assignees)
	}

	// 验证终态被屏蔽告警（status=recovered, response_state=masked, shield.state=masked, shield.active=false）。
	terminal := normalized.Clone()
	terminal.Revision++
	terminal.UpdateAt = terminal.UpdateAt.Add(time.Second)
	terminal.Status = domain.AlertStatusRecovered
	terminal.ResponseState = domain.AlertResponseStateMasked
	endAt := terminal.UpdateAt
	terminal.EndAt = &endAt
	terminal.EndType = domain.AlertEndTypeSource
	terminal.EndReason = "指标恢复正常"
	terminal.Shield.State = "masked"
	terminal.Shield.Active = false
	terminal.Shield.NextCheckAt = nil
	if err := domain.ValidateAlertReplacement(normalized, terminal); err != nil {
		t.Fatalf("masked terminal alert replacement failed: %v", err)
	}

	// 验证 Clone 深拷贝隔离。
	cloned := terminal.Clone()
	cloned.Disposal.Assignees[0] = "changed"
	cloned.Convergence.Detail["group"][0] = '['
	cloned.RawOverrides[0].Value = "mutated"
	if terminal.Disposal.Assignees[0] != "alice" || string(terminal.Convergence.Detail["group"]) != `"g1"` || terminal.RawOverrides[0].Value != "raw" {
		t.Fatal("v2 alert clone shares mutable state")
	}
}

func TestAlertEnrichTraceEmptySliceJSONRoundTripReplacement(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	alert := domain.Alert{
		Revision:           1,
		EventSourceVersion: 1,
		BKTenantID:         "tenant-v2",
		EventSourceID:      "src-v2",
		AlertID:            "alert-v2-roundtrip",
		Fingerprint:        "fp-v2-roundtrip",
		Severity:           "high",
		Status:             domain.AlertStatusActive,
		ResponseState:      domain.AlertResponseStateActive,
		Title:              "CPU High",
		Content:            "cpu 95%",
		Dimensions:         domain.DimensionMap{"ip": domain.NewStringScalar("10.0.0.1")},
		Labels:             domain.DimensionMap{},
		SubjectSystem:      "cmdb",
		BeginAt:            now,
		CreateAt:           now,
		UpdateAt:           now,
		LastOccurredAt:     now,
		TriggerEventID:     "ev-1",
		LatestEventID:      "ev-1",
		EnrichStatus:       domain.EnrichStatusSucceeded,
		EnrichTrace: &domain.EnrichTrace{
			PrimarySeverity: "high",
			Processors: []domain.EnrichProcessorTrace{
				{Name: "p1", Status: domain.EnrichStatusSucceeded, ChangedPaths: []string{}},
			},
			Rules: []domain.EnrichRuleTrace{
				{RuleID: "r-cmdb", Stage: "cmdb", Status: domain.EnrichStatusSucceeded, ChangedPaths: []string{"model_id"}, Steps: []domain.EnrichStepTrace{}},
				{RuleID: "r-normal", Stage: "normal", Status: domain.EnrichStatusSucceeded, ChangedPaths: []string{}, Steps: []domain.EnrichStepTrace{{StepID: "s1", Type: "set", Status: domain.EnrichStatusSucceeded}}},
			},
		},
	}

	normalized, err := alert.Normalize()
	if err != nil {
		t.Fatalf("Normalize failed: %v", err)
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	var fromES domain.Alert
	if err := json.Unmarshal(raw, &fromES); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	fromES, err = fromES.Normalize()
	if err != nil {
		t.Fatalf("Normalize(fromES) failed: %v", err)
	}

	admittedAt := now.Add(time.Second)
	next := normalized.Clone()
	next.Revision = 2
	next.UpdateAt = admittedAt
	next.Admission = domain.AlertAdmission{
		AdmittedAt: &admittedAt,
		Severity:   "high",
		CauseType:  "source_event",
		CauseID:    "ev-1",
	}
	if err := domain.ValidateAlertReplacement(fromES, next); err != nil {
		t.Fatalf("ValidateAlertReplacement failed after JSON round-trip: %v", err)
	}
}
