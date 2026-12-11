// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package e2ev2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/internaltoken"
	"linkd/internal/policyv2"
	"linkd/internal/store"
)

// TestLinkd2xFullPipelineInMemory 在无外部依赖的纯内存模式下执行 Linkd 2.0 全部 8 大端到端场景。
func TestLinkd2xFullPipelineInMemory(t *testing.T) {
	env := newInMemoryEnv(t)
	runFullPipelineSuite(t, env)
}

// TestLinkd2xFullPipelineRealDatabases 在本机真实四库（Elasticsearch 8.x / Kafka 3.9.x / Redis 8.x db15 / MySQL 9.x）
// 上执行 Linkd 2.0 全部 8 大端到端场景；未显式开启集成环境变量时自动跳过。
func TestLinkd2xFullPipelineRealDatabases(t *testing.T) {
	cfg, enabled := loadRealDBConfig(t)
	if !enabled {
		t.Skip("set LINKD_E2E_V2_REAL=1 (or all four database env vars) to run real four-database E2E suite")
	}
	env := newRealDatabasesEnv(t, cfg)
	runFullPipelineSuite(t, env)
}

func runFullPipelineSuite(t *testing.T, env *e2eEnv) {
	t.Helper()

	baseTime := env.clock.Now() // 2026-12-10T09:00:00Z

	// =========================================================================
	// 场景 1：ES Schema v4 建模验证 + Control Plane v2 HTTP API（发布 5 类策略 / Validate / Preview）
	// =========================================================================
	t.Run("01_schema_v4_and_control_plane_policies_v2", func(t *testing.T) {
		if env.realMode {
			verifyRealESSchemaV4(t, env)
			verifyRealMySQLTables(t, env)
		}
		publishAllFivePolicyKinds(t, env, baseTime)
		verifyPolicyValidateAndPreviewHTTP(t, env, baseTime)
	})

	// =========================================================================
	// 场景 2 & 3：REST Ingest -> Kafka -> Cleaner 幂等 + Enrich v2 覆写 / RestoreOriginal / ES 直查
	// =========================================================================
	t.Run("02_03_ingest_kafka_cleaner_idempotency_enrich_v2_and_event_search", func(t *testing.T) {
		// 先验证来源 Token 鉴权失败返回 401（不会误走管理 JWT 或放行）。
		badStatus, _ := env.doJSON(http.MethodPost, "/api/v2/event-sources/"+e2eSourceID+"/events", map[string]string{
			"Authorization": "Bearer wrong-source-token",
		}, map[string]any{"title": "unauthorized"})
		if badStatus != http.StatusUnauthorized {
			t.Fatalf("expected 401 for wrong source token, got %d", badStatus)
		}

		// 正常带来源 Token 上报带任意嵌套 extra_data 的标准告警。
		evTime := env.clock.Now()
		payload := map[string]any{
			"event_id":     "src-ev-enrich-001",
			"alert_id":     "src-alert-enrich-001",
			"fingerprint":  "fp-enrich-001",
			"title":        "RAW_PREFIX payment gateway latency spike",
			"content":      "payment timeout err=ERR503 on node 10.10.1.101",
			"severity":     "high",
			"action":       "triggered",
			"occurred_at":  evTime.Format(time.RFC3339Nano),
			"bk_biz_id":    e2eBizID,
			"source_name":  "Prometheus",
			"subject_name": "pay-gw-01",
			"dimensions":   map[string]any{"ip": "10.10.1.101", "case": "enrich_case"},
			"labels":       map[string]any{"env": "prod"},
			"extra_data":   map[string]any{"cluster": "prod-sh", "strategy_name": "payment-latency-rule", "pod": map[string]any{"name": "pay-01"}},
		}
		ev, res := env.ingestAndProcess(payload)
		if !strings.HasPrefix(ev.SourceFactDigest, "sha256:") {
			t.Fatalf("expected sha256 SourceFactDigest, got %q", ev.SourceFactDigest)
		}
		if !res.AlertCreated || res.Alert == nil {
			t.Fatalf("expected AlertCreated=true, got %+v", res)
		}
		if res.EnrichPolicyID != "pol-enrich-v2" {
			t.Fatalf("expected EnrichPolicyID=pol-enrich-v2, got %q", res.EnrichPolicyID)
		}

		// 从仓储（真实 ES）读回已覆写 Event，验证本体覆写、raw_overrides、enrich_trace 与 RestoreOriginal()。
		storedEv, err := env.repo.GetEvent(context.Background(), env.tenantID, ev.EventID)
		if err != nil {
			t.Fatalf("GetEvent(%s): %v", ev.EventID, err)
		}
		if storedEv.Event.Title != "ENRICHED payment gateway latency spike" {
			t.Fatalf("expected replaced title, got %q", storedEv.Event.Title)
		}
		if storedEv.Event.ModelID != "host" || storedEv.Event.ModelInstID != "host-101" || storedEv.Event.ModelName != "LinuxHost" {
			t.Fatalf("expected CMDB enriched model fields, got model=%q inst=%q name=%q",
				storedEv.Event.ModelID, storedEv.Event.ModelInstID, storedEv.Event.ModelName)
		}
		if got := decodeExtraString(t, storedEv.Event.ExtraData, "owner"); got != "sre-payment" {
			t.Fatalf("expected CMDB extra_data.owner=sre-payment, got %q", got)
		}
		if got := decodeExtraString(t, storedEv.Event.ExtraData, "enriched_tag"); got != "v2-gold" {
			t.Fatalf("expected normal set extra_data.enriched_tag=v2-gold, got %q", got)
		}
		if got := decodeExtraString(t, storedEv.Event.ExtraData, "extracted_code"); got != "ERR503" {
			t.Fatalf("expected normal extract extra_data.extracted_code=ERR503, got %q", got)
		}
		if len(storedEv.Event.RawOverrides) == 0 {
			t.Fatalf("expected non-empty raw_overrides after enrich overwrite")
		}
		if storedEv.Event.EnrichTrace == nil || len(storedEv.Event.EnrichTrace.Rules) < 2 {
			t.Fatalf("expected enrich_trace with cmdb + normal rules, got %+v", storedEv.Event.EnrichTrace)
		}

		// 无损还原验证：RestoreOriginal() 必须 100% 还原丰富前原值。
		restored, err := storedEv.Event.RestoreOriginal()
		if err != nil {
			t.Fatalf("RestoreOriginal failed: %v", err)
		}
		if restored.Title != "RAW_PREFIX payment gateway latency spike" {
			t.Fatalf("expected restored original title, got %q", restored.Title)
		}
		if restored.ModelID != "" || restored.ModelInstID != "" || restored.ModelName != "" {
			t.Fatalf("expected restored model fields empty, got model=%q inst=%q name=%q",
				restored.ModelID, restored.ModelInstID, restored.ModelName)
		}
		if _, exists := restored.ExtraData["enriched_tag"]; exists {
			t.Fatalf("expected enriched_tag absent after RestoreOriginal")
		}
		if _, exists := restored.ExtraData["extracted_code"]; exists {
			t.Fatalf("expected extracted_code absent after RestoreOriginal")
		}
		if got := decodeExtraString(t, restored.ExtraData, "cluster"); got != "prod-sh" {
			t.Fatalf("expected original extra_data.cluster preserved, got %q", got)
		}

		// 幂等重投验证：在 Enrich 已经覆写 ES 中 Event 本体后，重投完全相同的原始事件仍幂等通过。
		createAgain, err := env.repo.CreateEvent(context.Background(), ev)
		if err != nil {
			t.Fatalf("CreateEvent redelivery after enrich overwrite failed: %v", err)
		}
		if createAgain.Created {
			t.Fatalf("expected redelivered CreateEvent Created=false")
		}
		reprocRes, err := env.engine.ProcessEvent(context.Background(), ev)
		if err != nil {
			t.Fatalf("ProcessEvent redelivery failed: %v", err)
		}
		if !reprocRes.AlreadyProcessed {
			t.Fatalf("expected redelivered ProcessEvent AlreadyProcessed=true, got %+v", reprocRes)
		}

		// ES 直查验证：经 POST /api/v2/events/search 按丰富后短语与 extra_data.* 精准查到该 Event。
		evSearch := env.searchEventsHTTP(store.EventSearchV2Query{
			BKTenantID:  env.tenantID,
			Query:       "ENRICHED payment gateway",
			PhraseMatch: true,
			ExtraDataFilters: map[string][]string{
				"enriched_tag":   {"v2-gold"},
				"extracted_code": {"ERR503"},
				"cluster":        {"prod-sh"},
			},
		})
		if len(evSearch.Items) != 1 || evSearch.Items[0].Event.EventID != ev.EventID {
			t.Fatalf("expected exact 1 event hit %s, got %d items", ev.EventID, len(evSearch.Items))
		}

		// 消费掉本条触发避免干扰后续场景。
		env.drainHandleTriggers()
	})

	// =========================================================================
	// 场景 4：Suppression v2（真实 Redis db15 滑窗）
	// =========================================================================
	t.Run("04_suppression_v2_debounce_dedup_and_recovery_clear", func(t *testing.T) {
		fp := "fp-debounce-001"
		makeDebouncePayload := func(evID, action string) map[string]any {
			return map[string]any{
				"event_id":    evID,
				"alert_id":    "src-alert-" + fp,
				"fingerprint": fp,
				"title":       "Flapping disk IO alert",
				"content":     "iowait spiked",
				"severity":    "warning",
				"action":      action,
				"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
				"bk_biz_id":   e2eBizID,
				"dimensions":  map[string]any{"case": "debounce_case", "disk": "nvme0"},
			}
		}

		// threshold=3：前 2 次抑制不建 Alert。
		_, r1 := env.ingestAndProcess(makeDebouncePayload("deb-ev-1", "triggered"))
		if !r1.Suppressed || r1.AlertCreated {
			t.Fatalf("attempt 1 expected suppressed without alert, got %+v", r1)
		}
		env.clock.Advance(10 * time.Second)
		_, r2 := env.ingestAndProcess(makeDebouncePayload("deb-ev-2", "triggered"))
		if !r2.Suppressed || r2.AlertCreated {
			t.Fatalf("attempt 2 expected suppressed without alert, got %+v", r2)
		}
		// 第 3 次放行创建 Alert。
		env.clock.Advance(10 * time.Second)
		_, r3 := env.ingestAndProcess(makeDebouncePayload("deb-ev-3", "triggered"))
		if r3.Suppressed || !r3.AlertCreated || r3.Alert == nil {
			t.Fatalf("attempt 3 expected alert creation, got %+v", r3)
		}

		// 活跃态重复上报直接去重，不建新告警也不重复发 Handle。
		env.clock.Advance(10 * time.Second)
		_, r4 := env.ingestAndProcess(makeDebouncePayload("deb-ev-4", "triggered"))
		if r4.AlertCreated || !r4.AlertUpdated || r4.TriggerEmitted {
			t.Fatalf("active dedup expected AlertUpdated=true TriggerEmitted=false, got %+v", r4)
		}

		// 另一指纹无活跃 Alert：先累计 2 次 -> 收到恢复事件清理 Redis 滑窗 -> 再发 1 次应重新从 1 计数并继续抑制！
		fpClear := "fp-debounce-clear-002"
		makeClearPayload := func(evID, action string) map[string]any {
			return map[string]any{
				"event_id":    evID,
				"alert_id":    "src-alert-" + fpClear,
				"fingerprint": fpClear,
				"title":       "Flapping clear test",
				"content":     "transient error",
				"severity":    "warning",
				"action":      action,
				"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
				"bk_biz_id":   e2eBizID,
				"dimensions":  map[string]any{"case": "debounce_case", "disk": "nvme1"},
			}
		}
		_, c1 := env.ingestAndProcess(makeClearPayload("deb-clr-1", "triggered"))
		if !c1.Suppressed {
			t.Fatalf("clear test 1 expected suppressed")
		}
		env.clock.Advance(5 * time.Second)
		_, c2 := env.ingestAndProcess(makeClearPayload("deb-clr-2", "triggered"))
		if !c2.Suppressed {
			t.Fatalf("clear test 2 expected suppressed")
		}
		env.clock.Advance(5 * time.Second)
		_, cRes := env.ingestAndProcess(makeClearPayload("deb-clr-resolved", "resolved"))
		if cRes.EventState != domain.EventProcessStateOrphaned {
			t.Fatalf("expected orphaned state on recovery without active alert, got %s", cRes.EventState)
		}
		env.clock.Advance(5 * time.Second)
		_, cAfter := env.ingestAndProcess(makeClearPayload("deb-clr-3", "triggered"))
		if !cAfter.Suppressed || cAfter.AlertCreated {
			t.Fatalf("expected window cleared by recovery so next event is count=1 (suppressed), got %+v", cAfter)
		}

		env.drainHandleTriggers()
	})

	// =========================================================================
	// 场景 5：Shield v2 + 到期重开续走收敛与 Handle + 屏蔽中恢复进入 masked 终态
	// =========================================================================
	var shieldedReopenAlertID string
	var shieldedMaskedAlertID string
	t.Run("05_shield_v2_reopen_and_masked_terminal", func(t *testing.T) {
		// 当前仍在 [baseTime, baseTime+10m] 屏蔽窗内（约 baseTime+40s）。
		_, shieldA := env.ingestAndProcess(map[string]any{
			"event_id":    "shield-ev-a1",
			"alert_id":    "src-shield-a",
			"fingerprint": "fp-shield-a",
			"title":       "Kernel patch reboot alert A",
			"content":     "node rebooting in maintenance",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"zone": "maintenance", "case": "handle_autoclose"},
		})
		if !shieldA.Shielded || shieldA.TriggerEmitted || shieldA.Alert == nil {
			t.Fatalf("expected shieldA masked and trigger blocked, got %+v", shieldA)
		}
		shieldedReopenAlertID = shieldA.Alert.Alert.AlertID
		if shieldA.Alert.Alert.ResponseState != domain.AlertResponseStateMasking {
			t.Fatalf("expected response_state=masking, got %s", shieldA.Alert.Alert.ResponseState)
		}
		if shieldA.Alert.Alert.Shield.Reason != "scheduled kernel upgrade window" {
			t.Fatalf("unexpected shield reason: %q", shieldA.Alert.Alert.Shield.Reason)
		}
		if !slices.Contains(shieldA.Alert.Alert.PolicyTagKeys, "maintenance-window") {
			t.Fatalf("expected policy_tag_keys to contain maintenance-window, got %v", shieldA.Alert.Alert.PolicyTagKeys)
		}

		// 告警 B 在屏蔽中进入 masking，随后收到恢复事件进入 masked 终态。
		_, shieldB := env.ingestAndProcess(map[string]any{
			"event_id":    "shield-ev-b1",
			"alert_id":    "src-shield-b",
			"fingerprint": "fp-shield-b",
			"title":       "Kernel patch transient alert B",
			"content":     "brief network drop during maintenance",
			"severity":    "warning",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"zone": "maintenance", "case": "shield_only"},
		})
		if !shieldB.Shielded || shieldB.Alert == nil {
			t.Fatalf("expected shieldB shielded, got %+v", shieldB)
		}
		shieldedMaskedAlertID = shieldB.Alert.Alert.AlertID

		env.clock.Advance(30 * time.Second)
		_, shieldBRes := env.ingestAndProcess(map[string]any{
			"event_id":    "shield-ev-b2-resolved",
			"alert_id":    "src-shield-b",
			"fingerprint": "fp-shield-b",
			"title":       "Kernel patch transient alert B",
			"content":     "recovered in maintenance",
			"severity":    "warning",
			"action":      "resolved",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"zone": "maintenance", "case": "shield_only"},
		})
		if !shieldBRes.AlertClosed || shieldBRes.Alert == nil {
			t.Fatalf("expected shieldB closed on recovery, got %+v", shieldBRes)
		}
		if shieldBRes.Alert.Alert.Status != domain.AlertStatusRecovered || shieldBRes.Alert.Alert.ResponseState != domain.AlertResponseStateMasked {
			t.Fatalf("expected shieldB recovered+masked, got status=%s response=%s",
				shieldBRes.Alert.Alert.Status, shieldBRes.Alert.Alert.ResponseState)
		}

		// 推进时钟超出屏蔽窗 [baseTime, baseTime+10m] 至 baseTime+15m，执行 RecheckShields！
		env.clock.Set(baseTime.Add(15 * time.Minute))
		env.refreshES()
		recheckRes, err := env.engine.RecheckShields(context.Background(), env.tenantID, env.clock.Now())
		if err != nil {
			t.Fatalf("RecheckShields failed: %v", err)
		}
		env.refreshES()
		if recheckRes.Reopened != 1 || recheckRes.Triggered != 1 {
			t.Fatalf("expected 1 reopened and 1 triggered, got %+v", recheckRes)
		}
		if !slices.Contains(recheckRes.AlertIDs, shieldedReopenAlertID) {
			t.Fatalf("expected reopened alert %s in %v", shieldedReopenAlertID, recheckRes.AlertIDs)
		}

		// 验证告警 A 已转为 active 且触发已发出至队列（消费后将命中 auto_close）。
		afterA, err := env.repo.GetAlert(context.Background(), env.tenantID, shieldedReopenAlertID)
		if err != nil {
			t.Fatalf("GetAlert(shieldA): %v", err)
		}
		if afterA.Alert.ResponseState != domain.AlertResponseStateActive || afterA.Alert.Shield.Active {
			t.Fatalf("expected shieldA reopened to active, got response=%s shield=%+v",
				afterA.Alert.ResponseState, afterA.Alert.Shield)
		}
		// 告警 B 仍保持 recovered + masked，未被重开。
		afterB, err := env.repo.GetAlert(context.Background(), env.tenantID, shieldedMaskedAlertID)
		if err != nil {
			t.Fatalf("GetAlert(shieldB): %v", err)
		}
		if afterB.Alert.Status != domain.AlertStatusRecovered || afterB.Alert.ResponseState != domain.AlertResponseStateMasked {
			t.Fatalf("expected shieldB remain recovered+masked, got status=%s response=%s",
				afterB.Alert.Status, afterB.Alert.ResponseState)
		}

		// 消费刚才屏蔽重开后发出的 Handle Trigger（命中 auto_close 策略并关闭告警 A）。
		consumed := env.drainHandleTriggers()
		if consumed < 1 {
			t.Fatalf("expected >=1 handle trigger consumed after shield reopen, got %d", consumed)
		}
		closedA, err := env.repo.GetAlert(context.Background(), env.tenantID, shieldedReopenAlertID)
		if err != nil {
			t.Fatalf("GetAlert(closedA): %v", err)
		}
		if closedA.Alert.Status != domain.AlertStatusClosed || closedA.Alert.Disposal == nil || closedA.Alert.Disposal.Status != domain.AlertDisposalStatusAutoClosed {
			t.Fatalf("expected reopened shieldA closed by auto_close, got status=%s disposal=%+v",
				closedA.Alert.Status, closedA.Alert.Disposal)
		}
	})

	// =========================================================================
	// 场景 6：Convergence v2 三方案全覆盖 + 主子恢复级联
	// =========================================================================
	t.Run("06_convergence_v2_all_three_schemes_and_cascade", func(t *testing.T) {
		// 6.1 custom_dependency（$primary.model_inst_id + {{primary.object}}）+ 主恢复级联子
		_, p1 := env.ingestAndProcess(map[string]any{
			"event_id":      "conv-custom-p1",
			"alert_id":      "src-conv-custom-p1",
			"fingerprint":   "fp-conv-custom-p1",
			"title":         "MySQL primary unreachable",
			"content":       "db primary down",
			"severity":      "critical",
			"action":        "triggered",
			"occurred_at":   env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":     e2eBizID,
			"model_id":      "mysql",
			"model_inst_id": "db-inst-01",
			"subject_name":  "order-db-01",
			"dimensions":    map[string]any{"role": "db-primary", "case": "conv_custom_primary"},
		})
		if !p1.AlertCreated || p1.Converged || !p1.TriggerEmitted {
			t.Fatalf("custom_dependency primary expected created+triggered, got %+v", p1)
		}
		p1ID := p1.Alert.Alert.AlertID

		env.clock.Advance(10 * time.Second)
		_, c1 := env.ingestAndProcess(map[string]any{
			"event_id":    "conv-custom-c1",
			"alert_id":    "src-conv-custom-c1",
			"fingerprint": "fp-conv-custom-c1",
			"title":       "downstream-order-db-01 query failed",
			"content":     "connection refused",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "conv_custom_child"},
			"extra_data":  map[string]any{"dep_inst_id": "db-inst-01"},
		})
		if !c1.Converged || c1.PrimaryAlertID != p1ID || c1.TriggerEmitted {
			t.Fatalf("custom_dependency child expected converged to %s without trigger, got %+v", p1ID, c1)
		}
		c1ID := c1.Alert.Alert.AlertID
		if c1.Alert.Alert.ResponseState != domain.AlertResponseStateConverging {
			t.Fatalf("expected child response_state=converging, got %s", c1.Alert.Alert.ResponseState)
		}

		// 主告警 P1 恢复时，级联子告警 C1 进入 suppressed / converged！
		env.clock.Advance(10 * time.Second)
		_, p1Res := env.ingestAndProcess(map[string]any{
			"event_id":      "conv-custom-p1-res",
			"alert_id":      "src-conv-custom-p1",
			"fingerprint":   "fp-conv-custom-p1",
			"title":         "MySQL primary unreachable",
			"content":       "db primary recovered",
			"severity":      "critical",
			"action":        "resolved",
			"occurred_at":   env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":     e2eBizID,
			"model_id":      "mysql",
			"model_inst_id": "db-inst-01",
			"subject_name":  "order-db-01",
			"dimensions":    map[string]any{"role": "db-primary", "case": "conv_custom_primary"},
		})
		if !p1Res.AlertClosed {
			t.Fatalf("expected p1 closed on recovery")
		}
		c1After, err := env.repo.GetAlert(context.Background(), env.tenantID, c1ID)
		if err != nil {
			t.Fatalf("GetAlert(c1): %v", err)
		}
		if c1After.Alert.ResponseState != domain.AlertResponseStateSuppressed ||
			c1After.Alert.Convergence == nil || c1After.Alert.Convergence.State != "converged" {
			t.Fatalf("expected child cascaded to suppressed/converged, got response=%s conv=%+v",
				c1After.Alert.ResponseState, c1After.Alert.Convergence)
		}

		// 6.2 cmdb_dependency（有向 asstId: "run", host/host-101 -> app_service/svc-201）
		_, p2 := env.ingestAndProcess(map[string]any{
			"event_id":      "conv-cmdb-p2",
			"alert_id":      "src-conv-cmdb-p2",
			"fingerprint":   "fp-conv-cmdb-p2",
			"title":         "Host agent heartbeat lost",
			"content":       "host-101 unreachable",
			"severity":      "critical",
			"action":        "triggered",
			"occurred_at":   env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":     e2eBizID,
			"model_id":      "host",
			"model_inst_id": "host-101",
			"dimensions":    map[string]any{"kind": "host-down", "case": "conv_cmdb_primary"},
		})
		if !p2.AlertCreated || p2.Converged {
			t.Fatalf("cmdb_dependency primary expected created, got %+v", p2)
		}
		p2ID := p2.Alert.Alert.AlertID

		env.clock.Advance(10 * time.Second)
		_, c2 := env.ingestAndProcess(map[string]any{
			"event_id":      "conv-cmdb-c2",
			"alert_id":      "src-conv-cmdb-c2",
			"fingerprint":   "fp-conv-cmdb-c2",
			"title":         "App service HTTP 500",
			"content":       "svc-201 degraded",
			"severity":      "high",
			"action":        "triggered",
			"occurred_at":   env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":     e2eBizID,
			"model_id":      "app_service",
			"model_inst_id": "svc-201",
			"dimensions":    map[string]any{"kind": "app-error", "case": "conv_cmdb_child"},
		})
		if !c2.Converged || c2.PrimaryAlertID != p2ID || c2.TriggerEmitted {
			t.Fatalf("cmdb_dependency child expected converged to %s without trigger, got %+v", p2ID, c2)
		}

		// 6.3 aggregate（真实 Redis groupBy 原子选主 + 子恢复不影响主）
		_, g1 := env.ingestAndProcess(map[string]any{
			"event_id":    "conv-agg-g1",
			"alert_id":    "src-conv-agg-g1",
			"fingerprint": "fp-conv-agg-g1",
			"title":       "Cluster pod OOM #1",
			"content":     "pod-a OOMKilled",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"cluster": "k8s-bj-01", "case": "conv_agg"},
		})
		if !g1.AlertCreated || g1.Converged || !g1.TriggerEmitted {
			t.Fatalf("aggregate primary expected created+triggered, got %+v", g1)
		}
		g1ID := g1.Alert.Alert.AlertID

		env.clock.Advance(10 * time.Second)
		_, g2 := env.ingestAndProcess(map[string]any{
			"event_id":    "conv-agg-g2",
			"alert_id":    "src-conv-agg-g2",
			"fingerprint": "fp-conv-agg-g2",
			"title":       "Cluster pod OOM #2",
			"content":     "pod-b OOMKilled",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"cluster": "k8s-bj-01", "case": "conv_agg"},
		})
		if !g2.Converged || g2.PrimaryAlertID != g1ID || g2.TriggerEmitted {
			t.Fatalf("aggregate child expected converged to %s without trigger, got %+v", g1ID, g2)
		}
		g2ID := g2.Alert.Alert.AlertID

		// 子告警 G2 恢复不影响主告警 G1！
		env.clock.Advance(10 * time.Second)
		_, g2Res := env.ingestAndProcess(map[string]any{
			"event_id":    "conv-agg-g2-res",
			"alert_id":    "src-conv-agg-g2",
			"fingerprint": "fp-conv-agg-g2",
			"title":       "Cluster pod OOM #2",
			"content":     "pod-b recovered",
			"severity":    "high",
			"action":      "resolved",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"cluster": "k8s-bj-01", "case": "conv_agg"},
		})
		if !g2Res.AlertClosed {
			t.Fatalf("expected g2 closed on recovery")
		}
		g1After, err := env.repo.GetAlert(context.Background(), env.tenantID, g1ID)
		if err != nil {
			t.Fatalf("GetAlert(g1): %v", err)
		}
		if g1After.Alert.Status != domain.AlertStatusActive {
			t.Fatalf("expected aggregate primary %s remain active after child %s recovery, got %s", g1ID, g2ID, g1After.Alert.Status)
		}

		env.drainHandleTriggers()
	})

	// =========================================================================
	// 场景 7：独立 Handle 引擎（真实 MySQL 9.5 + Redis Stream + Redis Lease + Mock ActionExecutor HTTP + CloseAlertCommand）
	// =========================================================================
	var autoCloseAlertID string
	var dispatchAlertID string
	var ticketAlertID string
	var healAlertID string

	t.Run("07_handle_engine_full_lifecycle_and_arbitration", func(t *testing.T) {
		// 7.1 auto_close + 五级仲裁（同优先级 10 下 auto_close > dispatch）+ 同一 action_id 重放零重复副作用
		_, acRes := env.ingestAndProcess(map[string]any{
			"event_id":    "hdl-ev-autoclose-1",
			"alert_id":    "src-hdl-autoclose-1",
			"fingerprint": "fp-hdl-autoclose-1",
			"title":       "Known noise probe timeout",
			"content":     "synthetic probe noise",
			"severity":    "low",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "handle_autoclose"},
		})
		if !acRes.TriggerEmitted || acRes.Trigger == nil || acRes.Alert == nil {
			t.Fatalf("expected trigger emitted for auto_close alert")
		}
		autoCloseAlertID = acRes.Alert.Alert.AlertID
		acTrigger := *acRes.Trigger

		if n := env.drainHandleTriggers(); n != 1 {
			t.Fatalf("expected 1 trigger consumed for auto_close, got %d", n)
		}
		acStored, err := env.repo.GetAlert(context.Background(), env.tenantID, autoCloseAlertID)
		if err != nil {
			t.Fatalf("GetAlert(autoClose): %v", err)
		}
		if acStored.Alert.Status != domain.AlertStatusClosed || acStored.Alert.Disposal == nil ||
			acStored.Alert.Disposal.Status != domain.AlertDisposalStatusAutoClosed ||
			acStored.Alert.Disposal.PolicyID != "pol-handle-autoclose" {
			t.Fatalf("expected auto_close to win five-level arbitration and close ES alert, got status=%s disposal=%+v",
				acStored.Alert.Status, acStored.Alert.Disposal)
		}

		// 重放已自动关闭告警的同一 action_id：直接终态幂等短路，零重复副作用。
		replayAC, err := env.orchestrator.HandleTrigger(context.Background(), acTrigger)
		if err != nil {
			t.Fatalf("replay auto_close HandleTrigger(%s) failed: %v", acTrigger.ActionID, err)
		}
		if replayAC.DisposalStatus != handle.DisposalStatusAutoClosed {
			t.Fatalf("expected DisposalStatus=auto_closed on terminal replay, got %+v", replayAC)
		}

		// 7.2 dispatch（含 Calendar 裁剪）-> waiting -> ReminderWorker -> UpgradeWorker
		// 先验证假期日（2026-12-25 不在 workdays 日历内）被 Calendar 裁剪，不命中 dispatch 策略（落 unassigned）。
		savedNow := env.clock.Now()
		holidayTime := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		env.clock.Set(holidayTime)
		_, holRes := env.ingestAndProcess(map[string]any{
			"event_id":    "hdl-ev-dispatch-holiday",
			"alert_id":    "src-hdl-dispatch-holiday",
			"fingerprint": "fp-hdl-dispatch-holiday",
			"title":       "Holiday calendar filtered alert",
			"content":     "should skip workdays dispatch",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": holidayTime.Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "handle_dispatch"},
		})
		env.drainHandleTriggers()
		holStored, err := env.repo.GetAlert(context.Background(), env.tenantID, holRes.Alert.Alert.AlertID)
		if err != nil {
			t.Fatalf("GetAlert(holiday): %v", err)
		}
		if holStored.Alert.Disposal == nil || holStored.Alert.Disposal.Status != domain.AlertDisposalStatusUnassigned {
			t.Fatalf("expected holiday alert filtered by calendar to unassigned, got %+v", holStored.Alert.Disposal)
		}

		// 切回工作日（2026-12-10 在 workdays 日历内）正常命中 dispatch！
		env.clock.Set(savedNow)
		_, dispRes := env.ingestAndProcess(map[string]any{
			"event_id":    "hdl-ev-dispatch-1",
			"alert_id":    "src-hdl-dispatch-1",
			"fingerprint": "fp-hdl-dispatch-1",
			"title":       "Checkout API error budget burn",
			"content":     "5xx rate > 5% on checkout",
			"severity":    "critical",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "handle_dispatch"},
			"extra_data":  map[string]any{"service": "checkout-core"},
		})
		dispatchAlertID = dispRes.Alert.Alert.AlertID
		env.drainHandleTriggers()

		dispStored, err := env.repo.GetAlert(context.Background(), env.tenantID, dispatchAlertID)
		if err != nil {
			t.Fatalf("GetAlert(dispatch): %v", err)
		}
		if dispStored.Alert.Disposal == nil || dispStored.Alert.Disposal.Status != domain.AlertDisposalStatusWaiting {
			t.Fatalf("expected dispatch waiting status, got %+v", dispStored.Alert.Disposal)
		}
		if !slices.Contains(dispStored.Alert.Disposal.Assignees, "oncall-alice") {
			t.Fatalf("expected initial assignee oncall-alice, got %v", dispStored.Alert.Disposal.Assignees)
		}

		// 推进 6 分钟执行 ReminderWorker.RunOnce（not_response=5m），验证提醒落 MySQL 并发出通知。
		remindNow := env.clock.Advance(6 * time.Minute)
		remCount, err := env.reminderWorker.RunOnce(context.Background(), remindNow)
		if err != nil || remCount < 1 {
			t.Fatalf("ReminderWorker.RunOnce expected >=1, got count=%d err=%v", remCount, err)
		}
		// 再推进 10 分钟（共 16 分钟 > upgrade.afterMinutes=15m）执行 UpgradeWorker.RunOnce，验证升级落 MySQL 与 ES！
		upgradeNow := env.clock.Advance(10 * time.Minute)
		upgCount, err := env.upgradeWorker.RunOnce(context.Background(), upgradeNow)
		if err != nil || upgCount < 1 {
			t.Fatalf("UpgradeWorker.RunOnce expected >=1, got count=%d err=%v", upgCount, err)
		}
		env.refreshES()

		dispUpgraded, err := env.repo.GetAlert(context.Background(), env.tenantID, dispatchAlertID)
		if err != nil {
			t.Fatalf("GetAlert(dispatch upgraded): %v", err)
		}
		if !slices.Contains(dispUpgraded.Alert.Disposal.Assignees, "oncall-lead") {
			t.Fatalf("expected upgraded assignee oncall-lead in ES disposal, got %v", dispUpgraded.Alert.Disposal.Assignees)
		}
		// 校验通知记录中同时存在提醒（not_response_remind）与升级（upgrade）场景。
		var sawRemind, sawUpgrade bool
		for _, m := range env.notifier.Messages() {
			if m.AlertID != dispatchAlertID {
				continue
			}
			if m.Scene == "not_response_remind" {
				sawRemind = true
			}
			if m.Scene == "upgrade" {
				sawUpgrade = true
			}
		}
		if !sawRemind || !sawUpgrade {
			t.Fatalf("expected both not_response_remind (%v) and upgrade (%v) notifications", sawRemind, sawUpgrade)
		}

		// 7.3 create_ticket -> Mock ActionExecutor 建单 (ticket) -> HTTP Callback 结单 -> 关闭 ES Alert (ticket_closed)
		_, tktRes := env.ingestAndProcess(map[string]any{
			"event_id":    "hdl-ev-ticket-1",
			"alert_id":    "src-hdl-ticket-1",
			"fingerprint": "fp-hdl-ticket-1",
			"title":       "SSL certificate expiring soon",
			"content":     "cert expires in 3 days",
			"severity":    "high",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "handle_ticket"},
			"extra_data":  map[string]any{"domain": "pay.example.com"},
		})
		ticketAlertID = tktRes.Alert.Alert.AlertID
		ticketTrigger := *tktRes.Trigger
		env.drainHandleTriggers()

		tktStored, err := env.repo.GetAlert(context.Background(), env.tenantID, ticketAlertID)
		if err != nil {
			t.Fatalf("GetAlert(ticket): %v", err)
		}
		if tktStored.Alert.Disposal == nil || tktStored.Alert.Disposal.Status != domain.AlertDisposalStatusTicket ||
			tktStored.Alert.Disposal.TicketID == "" {
			t.Fatalf("expected disposal status=ticket with TicketID, got %+v", tktStored.Alert.Disposal)
		}
		ticketID := tktStored.Alert.Disposal.TicketID

		// 同一 action_id 重放验证：复用冻结决策（ReusedFrozen=true）且零重复外部建单副作用！
		beforeExecCount := len(env.mockExecutor.Requests())
		replayTkt, err := env.orchestrator.HandleTrigger(context.Background(), ticketTrigger)
		if err != nil {
			t.Fatalf("replay create_ticket HandleTrigger(%s) failed: %v", ticketTrigger.ActionID, err)
		}
		if !replayTkt.ReusedFrozen {
			t.Fatalf("expected ReusedFrozen=true on active create_ticket replay, got %+v", replayTkt)
		}
		if afterExecCount := len(env.mockExecutor.Requests()); afterExecCount != beforeExecCount {
			t.Fatalf("expected zero duplicate ActionExecutor calls on replay, before=%d after=%d", beforeExecCount, afterExecCount)
		}

		// 经控制面 HTTP POST /internal/handle/callbacks 回调结单！
		cbStatus, cbBody := env.doJSON(http.MethodPost, "/internal/handle/callbacks", map[string]string{
			"X-Callback-Secret": e2eCallbackSecret,
		}, handle.CallbackEvent{
			BKTenantID: env.tenantID,
			Provider:   "itsm",
			ExternalID: ticketID,
			EventID:    "cb-evt-ticket-closed-001",
			Status:     "closed",
			Result:     map[string]any{"resolution": "renewed certificate"},
			OccurredAt: env.clock.Now(),
		})
		if cbStatus != http.StatusOK {
			t.Fatalf("POST /internal/handle/callbacks status=%d body=%s", cbStatus, string(cbBody))
		}
		env.refreshES()

		tktClosed, err := env.repo.GetAlert(context.Background(), env.tenantID, ticketAlertID)
		if err != nil {
			t.Fatalf("GetAlert(ticket closed): %v", err)
		}
		if tktClosed.Alert.Status != domain.AlertStatusClosed || tktClosed.Alert.Disposal == nil ||
			tktClosed.Alert.Disposal.Status != domain.AlertDisposalStatusTicketClosed {
			t.Fatalf("expected ticket callback to close ES alert as ticket_closed, got status=%s disposal=%+v",
				tktClosed.Alert.Status, tktClosed.Alert.Disposal)
		}

		// 7.4 auto_heal (needApproval=true, retryTimes=1) -> approval -> HTTP approve -> 首次失败触发重试 -> HealingWorker 第二次成功 -> heal_closed
		_, healRes := env.ingestAndProcess(map[string]any{
			"event_id":    "hdl-ev-heal-1",
			"alert_id":    "src-hdl-heal-1",
			"fingerprint": "fp-hdl-heal-1",
			"title":       "Worker process hung on pay-node",
			"content":     "worker heartbeat frozen",
			"severity":    "critical",
			"action":      "triggered",
			"occurred_at": env.clock.Now().Format(time.RFC3339Nano),
			"bk_biz_id":   e2eBizID,
			"dimensions":  map[string]any{"case": "handle_heal"},
			"extra_data":  map[string]any{"service": "worker-daemon"},
		})
		healAlertID = healRes.Alert.Alert.AlertID
		env.drainHandleTriggers()

		healApproval, err := env.repo.GetAlert(context.Background(), env.tenantID, healAlertID)
		if err != nil {
			t.Fatalf("GetAlert(heal approval): %v", err)
		}
		if healApproval.Alert.Disposal == nil || healApproval.Alert.Disposal.Status != domain.AlertDisposalStatusApproval {
			t.Fatalf("expected auto_heal enter approval status, got %+v", healApproval.Alert.Disposal)
		}

		// 经控制面 HTTP POST /internal/handle/disposition-operation 审批通过（触发首次 start_heal 失败并排期重试）。
		appStatus, appBody := env.doJSON(http.MethodPost, "/internal/handle/disposition-operation", map[string]string{
			internaltoken.HeaderName: e2eAdminSecretHeader(t, env),
		}, handle.DispositionOperationRequest{
			BKTenantID:  env.tenantID,
			AlertID:     healAlertID,
			OperationID: "op-approve-heal-001",
			Action:      handle.ManualActionApprove,
			Operator:    "approver-bob",
			Reason:      "approved restart",
			OccurredAt:  env.clock.Now(),
		})
		if appStatus != http.StatusOK {
			t.Fatalf("POST /internal/handle/disposition-operation status=%d body=%s", appStatus, string(appBody))
		}
		env.refreshES()

		// 首次尝试失败后，因 retryTimes=1 应处于 healing 重试等待，尚未关闭。
		healRetrying, err := env.repo.GetAlert(context.Background(), env.tenantID, healAlertID)
		if err != nil {
			t.Fatalf("GetAlert(heal retrying): %v", err)
		}
		if healRetrying.Alert.Status != domain.AlertStatusActive || healRetrying.Alert.Disposal == nil ||
			healRetrying.Alert.Disposal.Status != domain.AlertDisposalStatusHealing {
			t.Fatalf("expected alert active+healing after first failed heal attempt, got status=%s disposal=%+v",
				healRetrying.Alert.Status, healRetrying.Alert.Disposal)
		}

		// 推进时钟 1 分钟执行 HealingWorker.RunOnce -> 第二次调用 Mock ActionExecutor 成功 -> 自动关闭真实 ES Alert (heal_closed)！
		healRetryNow := env.clock.Advance(1 * time.Minute)
		healProcessed, err := env.healingWorker.RunOnce(context.Background(), healRetryNow)
		if err != nil || healProcessed != 1 {
			t.Fatalf("HealingWorker.RunOnce expected 1 processed, got count=%d err=%v", healProcessed, err)
		}
		env.refreshES()

		healClosed, err := env.repo.GetAlert(context.Background(), env.tenantID, healAlertID)
		if err != nil {
			t.Fatalf("GetAlert(heal closed): %v", err)
		}
		if healClosed.Alert.Status != domain.AlertStatusClosed || healClosed.Alert.Disposal == nil ||
			healClosed.Alert.Disposal.Status != domain.AlertDisposalStatusHealClosed {
			t.Fatalf("expected second heal attempt to close ES alert as heal_closed, got status=%s disposal=%+v",
				healClosed.Alert.Status, healClosed.Alert.Disposal)
		}
	})

	// =========================================================================
	// 场景 8：ES v4 Alert 直查检索（POST /api/v2/alerts/search）
	// =========================================================================
	t.Run("08_alerts_v2_search_orthogonal_states_tags_phrase_and_extra_data", func(t *testing.T) {
		// 8.1 按三维正交状态 + assignees + extra_data.* 精准查分派并升级后的告警
		resDispatch := env.searchAlertsHTTP(store.AlertSearchV2Query{
			BKTenantID:       env.tenantID,
			Statuses:         []domain.AlertStatus{domain.AlertStatusActive},
			ResponseStates:   []domain.AlertResponseState{domain.AlertResponseStateActive},
			DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusWaiting},
			Assignees:        []string{"oncall-lead"},
			Query:            "Checkout API error",
			PhraseMatch:      true,
			ExtraDataFilters: map[string][]string{"service": {"checkout-core"}},
		})
		if len(resDispatch.Items) != 1 || resDispatch.Items[0].Alert.AlertID != dispatchAlertID {
			t.Fatalf("expected exact dispatch alert %s, got %d items", dispatchAlertID, len(resDispatch.Items))
		}

		// 8.2 按 closed + ticket_closed + extra_data.domain 精准查工单结单告警
		resTicket := env.searchAlertsHTTP(store.AlertSearchV2Query{
			BKTenantID:       env.tenantID,
			Statuses:         []domain.AlertStatus{domain.AlertStatusClosed},
			DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusTicketClosed},
			Query:            "SSL certificate expiring",
			PhraseMatch:      true,
			ExtraDataFilters: map[string][]string{"domain": {"pay.example.com"}},
		})
		if len(resTicket.Items) != 1 || resTicket.Items[0].Alert.AlertID != ticketAlertID {
			t.Fatalf("expected exact ticket_closed alert %s, got %d items", ticketAlertID, len(resTicket.Items))
		}

		// 8.3 按 closed + heal_closed + extra_data.service 精准查自愈关闭告警
		resHeal := env.searchAlertsHTTP(store.AlertSearchV2Query{
			BKTenantID:       env.tenantID,
			Statuses:         []domain.AlertStatus{domain.AlertStatusClosed},
			DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusHealClosed},
			ExtraDataFilters: map[string][]string{"service": {"worker-daemon"}},
		})
		if len(resHeal.Items) != 1 || resHeal.Items[0].Alert.AlertID != healAlertID {
			t.Fatalf("expected exact heal_closed alert %s, got %d items", healAlertID, len(resHeal.Items))
		}

		// 8.4 按 closed + auto_closed 精准命中屏蔽重开告警与直接自动关闭告警
		resAutoClose := env.searchAlertsHTTP(store.AlertSearchV2Query{
			BKTenantID:       env.tenantID,
			Statuses:         []domain.AlertStatus{domain.AlertStatusClosed},
			DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusAutoClosed},
		})
		gotAutoIDs := make([]string, 0, len(resAutoClose.Items))
		for _, item := range resAutoClose.Items {
			gotAutoIDs = append(gotAutoIDs, item.Alert.AlertID)
		}
		if !slices.Contains(gotAutoIDs, autoCloseAlertID) || !slices.Contains(gotAutoIDs, shieldedReopenAlertID) {
			t.Fatalf("expected auto_closed search to contain %s and %s, got %v",
				autoCloseAlertID, shieldedReopenAlertID, gotAutoIDs)
		}

		// 8.5 按 recovered + masked + policy_tags 精准命中屏蔽中恢复的告警 B
		resMasked := env.searchAlertsHTTP(store.AlertSearchV2Query{
			BKTenantID:     env.tenantID,
			Statuses:       []domain.AlertStatus{domain.AlertStatusRecovered},
			ResponseStates: []domain.AlertResponseState{domain.AlertResponseStateMasked},
			PolicyTags:     []string{"maintenance-window"},
		})
		if len(resMasked.Items) != 1 || resMasked.Items[0].Alert.AlertID != shieldedMaskedAlertID {
			t.Fatalf("expected exact masked alert %s, got %d items", shieldedMaskedAlertID, len(resMasked.Items))
		}
	})
}

func e2eAdminSecretHeader(t *testing.T, env *e2eEnv) string {
	t.Helper()
	return env.adminAuthHeader()
}

func verifyRealESSchemaV4(t *testing.T, env *e2eEnv) {
	t.Helper()
	for _, suffix := range []string{"-events", "-alerts"} {
		tmplName := env.indexPrefix + suffix
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, env.esURL+"/_index_template/"+tmplName, nil)
		if err != nil {
			t.Fatalf("build template get request: %v", err)
		}
		resp, err := env.esHTTPClient.Do(req)
		if err != nil {
			t.Fatalf("GET /_index_template/%s failed: %v", tmplName, err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /_index_template/%s status=%d err=%v body=%s", tmplName, resp.StatusCode, readErr, string(body))
		}
		var doc struct {
			IndexTemplates []struct {
				IndexTemplate struct {
					Template struct {
						Settings map[string]any `json:"settings"`
						Mappings struct {
							Meta       map[string]any            `json:"_meta"`
							Properties map[string]map[string]any `json:"properties"`
						} `json:"mappings"`
					} `json:"template"`
				} `json:"index_template"`
			} `json:"index_templates"`
		}
		if err := json.Unmarshal(body, &doc); err != nil || len(doc.IndexTemplates) != 1 {
			t.Fatalf("decode template %s failed: err=%v count=%d", tmplName, err, len(doc.IndexTemplates))
		}
		tmpl := doc.IndexTemplates[0].IndexTemplate.Template
		schemaVer, ok := tmpl.Mappings.Meta["schema_version"].(float64)
		if !ok || int(schemaVer) != 4 {
			t.Fatalf("template %s expected schema_version=4, got %v", tmplName, tmpl.Mappings.Meta["schema_version"])
		}
		if !strings.Contains(string(body), "split_by_whitespace_analyzer") {
			t.Fatalf("template %s missing split_by_whitespace_analyzer", tmplName)
		}
		if extraProp := tmpl.Mappings.Properties["extra_data"]; extraProp == nil || extraProp["type"] != "flattened" {
			t.Fatalf("template %s expected extra_data type=flattened, got %+v", tmplName, extraProp)
		}
	}
}

func verifyRealMySQLTables(t *testing.T, env *e2eEnv) {
	t.Helper()
	expected := []string{
		"handle_execute_owners",
		"handle_execute_decisions",
		"handle_step_executions",
		"handle_reminders",
		"handle_upgrades",
		"handle_notifications",
		"handle_operation_receipts",
	}
	for _, tableName := range expected {
		var count int
		err := env.mysqlSQLDB.QueryRowContext(
			context.Background(),
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?",
			tableName,
		).Scan(&count)
		if err != nil {
			t.Fatalf("check mysql table %s: %v", tableName, err)
		}
		if count != 1 {
			t.Fatalf("expected AutoMigrated MySQL table %q to exist, got count=%d", tableName, count)
		}
	}
}

func publishAllFivePolicyKinds(t *testing.T, env *e2eEnv, baseTime time.Time) {
	t.Helper()
	space := strconv.FormatInt(e2eBizID, 10)
	allDay := &policyv2.ScheduleSpec{
		Windows: []policyv2.ScheduleWindow{
			{Type: policyv2.WindowDaily, StartTime: "00:00:00", EndTime: "23:59:59"},
		},
	}

	// 1. AlertEnrichPolicy (cmdb + normal set/extract/replace)
	enrichBindings := []policyv2.FieldBinding{
		{Key: "dim_ip", Path: "dimensions.ip", Type: "text", Method: "path"},
		{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"},
		{Key: "title", Path: "title", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "content", Path: "content", Type: "text", Method: "path"},
		{Key: "model_id", Path: "model_id", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "model_inst_id", Path: "model_inst_id", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "model_name", Path: "model_name", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "owner", Path: "extra_data.owner", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "enriched_tag", Path: "extra_data.enriched_tag", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
		{Key: "extracted_code", Path: "extra_data.extracted_code", Type: "text", Method: "path", Writable: policyv2.BoolPtr(true)},
	}
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindEnrich,
		Metadata:   policyv2.Metadata{ID: "pol-enrich-v2", Name: "E2E Enrich Policy", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Source: e2eSourceID},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Rules: []policyv2.Rule{
				{
					ID:    "r-enrich-cmdb",
					Name:  "CMDB Host Lookup",
					Stage: policyv2.EnrichStageCMDB,
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "enrich_case"},
					},
					Then: policyv2.RuleThen{
						Enrich: &policyv2.EnrichThen{
							Mode:  policyv2.EnrichModeLookupCMDB,
							Model: "host",
							InstanceMatch: &policyv2.InstanceMatchSpec{
								All: []policyv2.InstanceMatchCond{
									{AlertField: "dim_ip", Op: policyv2.OpEq, ModelAttr: "ip"},
								},
							},
							Mappings: []policyv2.CMDBMapping{
								{TargetField: "model_id", ModelAttr: "model_id", Overwrite: true},
								{TargetField: "model_inst_id", ModelAttr: "model_inst_id", Overwrite: true},
								{TargetField: "model_name", ModelAttr: "model_name", Overwrite: true},
								{TargetField: "owner", ModelAttr: "owner", Overwrite: true},
							},
						},
					},
				},
				{
					ID:    "r-enrich-normal",
					Name:  "Normal Transform Steps",
					Stage: policyv2.EnrichStageNormal,
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "enrich_case"},
					},
					Then: policyv2.RuleThen{
						Enrich: &policyv2.EnrichThen{
							Mode: policyv2.EnrichModeTransform,
							Steps: []policyv2.TransformStep{
								{
									ID:          "s-set-tag",
									Type:        policyv2.StepSet,
									TargetField: "enriched_tag",
									Overwrite:   true,
									Value:       "v2-gold",
									HasValue:    true,
								},
								{
									ID:          "s-extract-err",
									Type:        policyv2.StepExtract,
									SourceField: "content",
									TargetField: "extracted_code",
									Overwrite:   true,
									Pattern:     `err=(ERR[0-9]+)`,
									Group:       policyv2.IntPtr(1),
								},
								{
									ID:          "s-replace-title",
									Type:        policyv2.StepReplace,
									SourceField: "title",
									TargetField: "title",
									Overwrite:   true,
									Pattern:     `^RAW_PREFIX`,
									Replacement: policyv2.StrPtr("ENRICHED"),
								},
							},
						},
					},
				},
			},
		},
	}, baseTime, enrichBindings...)

	// 2. AlertSuppressionPolicy (debounce threshold=3, window=5m)
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindSuppression,
		Metadata:   policyv2.Metadata{ID: "pol-suppress-v2", Name: "E2E Debounce Policy", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "processed_at",
			Rules: []policyv2.Rule{
				{
					ID: "r-debounce-3",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "debounce_case"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Suppression: &policyv2.SuppressionThen{
							Decision: "debounce",
							Debounce: &policyv2.DebounceSpec{
								Window:    policyv2.DurationSpec{Value: 5, Unit: "minute"},
								Threshold: 3,
							},
						},
					},
				},
			},
		},
	}, baseTime, policyv2.FieldBinding{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"})

	// 3. AlertShieldPolicy ([baseTime, baseTime+10m] 屏蔽 zone=maintenance)
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindShield,
		Metadata:   policyv2.Metadata{ID: "pol-shield-v2", Name: "E2E Maintenance Shield", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "ingested_at",
			Rules: []policyv2.Rule{
				{
					ID: "r-shield-maint",
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "dim_zone", Op: policyv2.OpEq, Value: "maintenance"},
						Schedule: &policyv2.ScheduleSpec{
							Windows: []policyv2.ScheduleWindow{
								{
									Type:    policyv2.WindowOnce,
									StartAt: baseTime.Format(time.RFC3339),
									EndAt:   baseTime.Add(10 * time.Minute).Format(time.RFC3339),
								},
							},
						},
					},
					Then: policyv2.RuleThen{
						Shield: &policyv2.ShieldThen{
							Decision: "shield",
							Reason:   "scheduled kernel upgrade window",
							AddTags:  []string{"maintenance-window", "ops-muted"},
						},
					},
				},
			},
		},
	}, baseTime, policyv2.FieldBinding{Key: "dim_zone", Path: "dimensions.zone", Type: "text", Method: "path"})

	// 4. AlertConvergencePolicy x3 (custom_dependency / cmdb_dependency / aggregate)
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "pol-conv-custom", Name: "E2E Custom Dependency", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Rules: []policyv2.Rule{
				{
					ID: "r-conv-custom",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "conv_custom_child"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:   policyv2.SchemeCustomDependency,
								Window: policyv2.DurationSpec{Value: 10, Unit: "minute"},
								Primary: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{Field: "dim_role", Op: policyv2.OpEq, Value: "db-primary"},
								},
								Child: &policyv2.ConvergenceEndpoint{
									Alert: &policyv2.AlertExpr{
										All: []*policyv2.AlertExpr{
											{Field: "dep_inst_id", Op: policyv2.OpEq, ValueRef: "$primary.model_inst_id"},
											{Field: "title", Op: policyv2.OpContains, ValueTemplate: "downstream-{{primary.object}}"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}, baseTime,
		policyv2.FieldBinding{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "dim_role", Path: "dimensions.role", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "dep_inst_id", Path: "extra_data.dep_inst_id", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "model_inst_id", Path: "model_inst_id", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "object", Path: "object", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "title", Path: "title", Type: "text", Method: "path"},
	)

	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "pol-conv-cmdb", Name: "E2E CMDB Dependency", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Rules: []policyv2.Rule{
				{
					ID: "r-conv-cmdb",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "conv_cmdb_child"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:   policyv2.SchemeCMDBDependency,
								Window: policyv2.DurationSpec{Value: 10, Unit: "minute"},
								Primary: &policyv2.ConvergenceEndpoint{
									Model: "host",
									Alert: &policyv2.AlertExpr{Field: "dim_kind", Op: policyv2.OpEq, Value: "host-down"},
								},
								Targets: []policyv2.CMDBConvergenceTarget{
									{
										Model:    "app_service",
										Relation: policyv2.CMDBRelation{AsstID: "run"},
										Alert:    &policyv2.AlertExpr{Field: "dim_kind", Op: policyv2.OpEq, Value: "app-error"},
									},
								},
							},
						},
					},
				},
			},
		},
	}, baseTime,
		policyv2.FieldBinding{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "dim_kind", Path: "dimensions.kind", Type: "text", Method: "path"},
	)

	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindConvergence,
		Metadata:   policyv2.Metadata{ID: "pol-conv-agg", Name: "E2E Aggregate Convergence", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Rules: []policyv2.Rule{
				{
					ID: "r-conv-agg",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "conv_agg"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Convergence: &policyv2.ConvergenceThen{
							Decision: "converge",
							Scheme: &policyv2.ConvergenceScheme{
								Type:    policyv2.SchemeAggregate,
								Window:  policyv2.DurationSpec{Value: 10, Unit: "minute"},
								GroupBy: []string{"dim_cluster", "severity"},
							},
						},
					},
				},
			},
		},
	}, baseTime,
		policyv2.FieldBinding{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "dim_cluster", Path: "dimensions.cluster", Type: "text", Method: "path"},
		policyv2.FieldBinding{Key: "severity", Path: "severity", Type: "text", Method: "path"},
	)

	// 5. AlertHandlePolicy x5（覆盖 auto_close + 同优先级竞态验证五级仲裁 + dispatch 含日历/提醒/升级 + create_ticket + auto_heal）
	handleCaseBindings := []policyv2.FieldBinding{
		{Key: "dim_case", Path: "dimensions.case", Type: "text", Method: "path"},
		{Key: "title", Path: "title", Type: "text", Method: "path"},
		{Key: "object", Path: "object", Type: "text", Method: "path"},
	}
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-handle-autoclose", Name: "E2E Auto Close", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Priority: policyv2.IntPtr(10),
			Rules: []policyv2.Rule{
				{
					ID: "r-auto-close",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "handle_autoclose"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action: policyv2.ActionAutoClose,
							Reason: "auto closed by e2e policy",
						},
					},
				},
			},
		},
	}, baseTime, handleCaseBindings...)

	// 同优先级(10)竞争策略：dispatch 优先级低于 auto_close，用于验证五级仲裁确定性胜出。
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-handle-autoclose-loser", Name: "E2E Arbitration Loser", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Priority: policyv2.IntPtr(10),
			Rules: []policyv2.Rule{
				{
					ID: "r-loser-dispatch",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "handle_autoclose"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action:    policyv2.ActionDispatch,
							Assignees: &policyv2.Assignees{Users: []string{"should-not-win"}},
						},
					},
				},
			},
		},
	}, baseTime.Add(time.Minute), handleCaseBindings...)

	// dispatch（含 workdays 日历裁剪、未响应提醒 5m 与超时升级 15m）
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-handle-dispatch", Name: "E2E Workday Dispatch", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Priority: policyv2.IntPtr(20),
			Rules: []policyv2.Rule{
				{
					ID: "r-dispatch-workdays",
					When: policyv2.WhenSpec{
						Alert: &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "handle_dispatch"},
						Schedule: &policyv2.ScheduleSpec{
							Windows: []policyv2.ScheduleWindow{
								{Type: policyv2.WindowDaily, StartTime: "00:00:00", EndTime: "23:59:59"},
							},
							Calendar: &policyv2.CalendarRef{Ref: "workdays", Mode: policyv2.CalendarInclude},
						},
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action:    policyv2.ActionDispatch,
							Assignees: &policyv2.Assignees{Users: []string{"oncall-alice"}},
							Remark:    "please check {{title}}",
							Notify: &policyv2.HandleNotify{
								Methods:                  []string{"wecom"},
								NotResponseRemindMinutes: policyv2.IntPtr(5),
								Upgrade: &policyv2.NotifyUpgrade{
									AfterMinutes: 15,
									Assignees:    &policyv2.Assignees{Users: []string{"oncall-lead"}},
								},
							},
						},
					},
				},
			},
		},
	}, baseTime, handleCaseBindings...)

	// create_ticket（closeAlertOnFinish=true）
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-handle-ticket", Name: "E2E Ticket Flow", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Priority: policyv2.IntPtr(30),
			Rules: []policyv2.Rule{
				{
					ID: "r-create-ticket",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "handle_ticket"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action:             policyv2.ActionCreateTicket,
							TicketSystemID:     "itsm-prod",
							TicketFlowID:       "flow-cert-renew",
							CloseAlertOnFinish: policyv2.BoolPtr(true),
							Params:             map[string]any{"summary": "Renew cert for {{title}}"},
						},
					},
				},
			},
		},
	}, baseTime, handleCaseBindings...)

	// auto_heal（needApproval=true, retryTimes=1, closeAlertOnFinish=true）
	env.putPolicyHTTP(t, policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-handle-heal", Name: "E2E Auto Heal Flow", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone: "UTC",
			Priority: policyv2.IntPtr(40),
			Rules: []policyv2.Rule{
				{
					ID: "r-auto-heal",
					When: policyv2.WhenSpec{
						Alert:    &policyv2.AlertExpr{Field: "dim_case", Op: policyv2.OpEq, Value: "handle_heal"},
						Schedule: allDay,
					},
					Then: policyv2.RuleThen{
						Handle: &policyv2.HandleThen{
							Action:             policyv2.ActionAutoHeal,
							HealFlowID:         "job-restart-worker",
							NeedApproval:       policyv2.BoolPtr(true),
							Approvers:          &policyv2.Assignees{Users: []string{"approver-bob"}},
							RetryTimes:         policyv2.IntPtr(1),
							CloseAlertOnFinish: policyv2.BoolPtr(true),
							Params:             map[string]any{"target": "{{object}}"},
						},
					},
				},
			},
		},
	}, baseTime, handleCaseBindings...)
}

func verifyPolicyValidateAndPreviewHTTP(t *testing.T, env *e2eEnv, baseTime time.Time) {
	t.Helper()
	space := strconv.FormatInt(e2eBizID, 10)
	adminHeaders := map[string]string{internaltoken.HeaderName: env.adminAuthHeader()}

	// 1. Validate 拒绝 Jinja 模板语法
	jinjaPol := policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindHandle,
		Metadata:   policyv2.Metadata{ID: "pol-bad-jinja", Name: "Bad Jinja", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Priority: policyv2.IntPtr(50),
			Rules: []policyv2.Rule{{
				ID: "r1",
				When: policyv2.WhenSpec{
					Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "high"},
				},
				Then: policyv2.RuleThen{
					Handle: &policyv2.HandleThen{
						Action:    policyv2.ActionDispatch,
						Assignees: &policyv2.Assignees{Users: []string{"u1"}},
						Remark:    "{% if severity == 'high' %}bad{% endif %}",
					},
				},
			}},
		},
	}
	status, body := env.doJSON(http.MethodPost, "/api/v2/policies/validate", adminHeaders, jinjaPol)
	var vResp policyv2.ValidateResponse
	_ = json.Unmarshal(body, &vResp)
	if vResp.Valid || (status != http.StatusOK && status != http.StatusBadRequest) {
		t.Fatalf("expected validate to reject Jinja template, status=%d body=%s", status, string(body))
	}

	// 2. Validate 拒绝跨午夜周期时段（22:00:00 -> 02:00:00）
	crossMidnightPol := policyv2.Policy{
		APIVersion: policyv2.APIVersion,
		Kind:       policyv2.KindShield,
		Metadata:   policyv2.Metadata{ID: "pol-bad-midnight", Name: "Bad Midnight", Enabled: policyv2.BoolPtr(true)},
		Scope:      policyv2.ScopeSpec{Space: space},
		Spec: policyv2.PolicySpec{
			Timezone:  "UTC",
			TimeBasis: "ingested_at",
			Rules: []policyv2.Rule{{
				ID: "r1",
				When: policyv2.WhenSpec{
					Alert: &policyv2.AlertExpr{Field: "severity", Op: policyv2.OpEq, Value: "low"},
					Schedule: &policyv2.ScheduleSpec{
						Windows: []policyv2.ScheduleWindow{
							{Type: policyv2.WindowDaily, StartTime: "22:00:00", EndTime: "02:00:00"},
						},
					},
				},
				Then: policyv2.RuleThen{
					Shield: &policyv2.ShieldThen{Decision: "shield", Reason: "invalid cross midnight"},
				},
			}},
		},
	}
	status, body = env.doJSON(http.MethodPost, "/api/v2/policies/validate", adminHeaders, crossMidnightPol)
	vResp = policyv2.ValidateResponse{}
	_ = json.Unmarshal(body, &vResp)
	if vResp.Valid || (status != http.StatusOK && status != http.StatusBadRequest) {
		t.Fatalf("expected validate to reject cross-midnight schedule, status=%d body=%s", status, string(body))
	}

	// 3. Preview range 模式（显式跳过 enabled / schedule）
	status, body = env.doJSON(http.MethodPost, "/api/v2/policies/preview", adminHeaders, policyv2.PreviewRequest{
		TenantID: env.tenantID,
		Mode:     policyv2.PreviewModeRange,
		ReleaseRef: &policyv2.ReleaseRef{
			Kind:    policyv2.KindShield,
			ID:      "pol-shield-v2",
			Version: 1,
		},
		Samples: []policyv2.HistorySample{
			{
				ID:       "sample-1",
				TenantID: env.tenantID,
				Space:    space,
				Fields:   map[string]any{"dimensions": map[string]any{"zone": "maintenance"}},
			},
			{
				ID:       "sample-2",
				TenantID: env.tenantID,
				Space:    space,
				Fields:   map[string]any{"dimensions": map[string]any{"zone": "prod"}},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("preview range status=%d body=%s", status, string(body))
	}
	var rangeResp policyv2.PreviewResponse
	if err := json.Unmarshal(body, &rangeResp); err != nil || rangeResp.Range == nil {
		t.Fatalf("decode preview range: %v body=%s", err, string(body))
	}
	if rangeResp.Range.Count != 1 || !slices.Contains(rangeResp.Range.SkippedDimensions, "schedule") {
		t.Fatalf("unexpected preview range result: %+v", rangeResp.Range)
	}

	// 4. Preview simulate 模式（防抖 3 条事件序列）
	status, body = env.doJSON(http.MethodPost, "/api/v2/policies/preview", adminHeaders, policyv2.PreviewRequest{
		TenantID: env.tenantID,
		Mode:     policyv2.PreviewModeSimulate,
		ReleaseRef: &policyv2.ReleaseRef{
			Kind:    policyv2.KindSuppression,
			ID:      "pol-suppress-v2",
			Version: 1,
		},
		EvaluatedAt: &baseTime,
		Events: []policyv2.HistorySample{
			{ID: "sim-1", TenantID: env.tenantID, Space: space, Fingerprint: "fp-s", Timestamp: baseTime, Fields: map[string]any{"dimensions": map[string]any{"case": "debounce_case"}}},
			{ID: "sim-2", TenantID: env.tenantID, Space: space, Fingerprint: "fp-s", Timestamp: baseTime.Add(10 * time.Second), Fields: map[string]any{"dimensions": map[string]any{"case": "debounce_case"}}},
			{ID: "sim-3", TenantID: env.tenantID, Space: space, Fingerprint: "fp-s", Timestamp: baseTime.Add(20 * time.Second), Fields: map[string]any{"dimensions": map[string]any{"case": "debounce_case"}}},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("preview simulate status=%d body=%s", status, string(body))
	}
	var simResp policyv2.PreviewResponse
	if err := json.Unmarshal(body, &simResp); err != nil || simResp.Simulate == nil || len(simResp.Simulate.Events) != 3 {
		t.Fatalf("unexpected preview simulate response: %v body=%s", err, string(body))
	}
	if simResp.Simulate.Events[0].CreateAlert || simResp.Simulate.Events[1].CreateAlert || !simResp.Simulate.Events[2].CreateAlert {
		t.Fatalf("expected 3rd simulated event to create alert, got %+v", simResp.Simulate.Events)
	}

	// 5. Preview enrich_debug 模式（验证 cmdb + normal 逐步补丁 diff）
	status, body = env.doJSON(http.MethodPost, "/api/v2/policies/preview", adminHeaders, policyv2.PreviewRequest{
		TenantID: env.tenantID,
		Mode:     policyv2.PreviewModeEnrichDebug,
		ReleaseRef: &policyv2.ReleaseRef{
			Kind:    policyv2.KindEnrich,
			ID:      "pol-enrich-v2",
			Version: 1,
		},
		Input: &policyv2.HistorySample{
			ID:       "dbg-1",
			TenantID: env.tenantID,
			Source:   e2eSourceID,
			Fields: map[string]any{
				"title":      "RAW_PREFIX debug alert",
				"content":    "err=ERR429 throttled",
				"dimensions": map[string]any{"ip": "10.10.1.101", "case": "enrich_case"},
			},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("preview enrich_debug status=%d body=%s", status, string(body))
	}
	var dbgResp policyv2.PreviewResponse
	if err := json.Unmarshal(body, &dbgResp); err != nil || dbgResp.EnrichDebug == nil {
		t.Fatalf("decode preview enrich_debug: %v body=%s", err, string(body))
	}
	if len(dbgResp.EnrichDebug.Rules) < 2 {
		t.Fatalf("expected >=2 enrich_debug rule traces, got %+v", dbgResp.EnrichDebug)
	}
}

func decodeExtraString(t *testing.T, extra domain.JSONObject, key string) string {
	t.Helper()
	raw, ok := extra[key]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal extra_data[%q]: %v raw=%s", key, err, string(raw))
	}
	return s
}
