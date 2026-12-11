// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
	"linkd/internal/store/memory"
	"linkd/internal/store/storetest"
)

func TestMemorySearchEventsV2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := memory.New()
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	makeEvent := func(tenant, id string, bizID int64, offset time.Duration, title, metric, region string) domain.Event {
		ev := storetest.Event(tenant, id, "fp-"+id, "critical")
		ev.BKBizID = bizID
		ev.Title = title
		ev.MetricID = metric
		ev.Severity = "critical"
		ev.Action = domain.EventActionTriggered
		ev.OccurredAt = baseTime.Add(offset)
		ev.ProducedAt = ev.OccurredAt
		ev.ReceivedAt = ev.OccurredAt
		ev.CreateAt = ev.OccurredAt
		ev.ExtraData = domain.JSONObject{
			"region": json.RawMessage(`"` + region + `"`),
			"meta":   json.RawMessage(`{"cluster":"c1"}`),
		}
		ev.SourceFactDigest = ev.ComputeSourceFactDigest()
		return ev
	}

	e1 := makeEvent("t1", "evt-1", 2, 1*time.Minute, "MySQL 主库延迟过高", "mysql_replication_lag", "华东")
	e2 := makeEvent("t1", "evt-2", 2, 2*time.Minute, "MySQL 从库连接数告警", "mysql_connections_active", "华东")
	e3 := makeEvent("t1", "evt-3", 3, 3*time.Minute, "Redis 内存使用率过高", "redis_memory_used", "华南")
	eOther := makeEvent("t2", "evt-4", 2, 4*time.Minute, "MySQL 跨租户事件", "mysql_replication_lag", "华东")

	for _, ev := range []domain.Event{e1, e2, e3, eOther} {
		created, err := repo.CreateEvent(ctx, ev)
		if err != nil {
			t.Fatal(err)
		}
		if ev.EventID == "evt-1" || ev.EventID == "evt-2" {
			processedAt := ev.OccurredAt.Add(time.Second)
			if _, err := repo.CompareAndSetEventResult(ctx, ev.BKTenantID, ev.EventID, created.Version, store.EventResult{
				State:           domain.EventProcessStateAccepted,
				RelatedAlertIDs: []string{"alert-mysql"},
				Outcome:         "created",
				ProcessedAt:     processedAt,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 按租户 + 业务 + 扩展字段 + 处理状态 + 关联告警 + 全文检索 + search_after 分页。
	biz2 := int64(2)
	page1, err := repo.SearchEventsV2(ctx, store.EventSearchV2Query{
		BKTenantID:       "t1",
		BKBizID:          &biz2,
		ProcessingStates: []domain.EventProcessState{domain.EventProcessStateAccepted},
		RelatedAlertIDs:  []string{"alert-mysql"},
		Query:            "MySQL",
		ExtraDataFilters: map[string][]string{"region": {"华东"}, "meta.cluster": {"c1"}},
		Limit:            1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Items) != 1 || page1.Items[0].Event.EventID != "evt-2" || page1.NextSearchAfter == "" {
		t.Fatalf("page1=%+v", page1)
	}

	page2, err := repo.SearchEventsV2(ctx, store.EventSearchV2Query{
		BKTenantID:       "t1",
		BKBizID:          &biz2,
		ProcessingStates: []domain.EventProcessState{domain.EventProcessStateAccepted},
		RelatedAlertIDs:  []string{"alert-mysql"},
		Query:            "MySQL",
		ExtraDataFilters: map[string][]string{"region": {"华东"}, "meta.cluster": {"c1"}},
		SearchAfter:      page1.NextSearchAfter,
		Limit:            1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 1 || page2.Items[0].Event.EventID != "evt-1" || page2.NextSearchAfter != "" {
		t.Fatalf("page2=%+v", page2)
	}

	// 跨租户游标必须拒绝。
	if _, err := repo.SearchEventsV2(ctx, store.EventSearchV2Query{
		BKTenantID:  "t2",
		SearchAfter: page1.NextSearchAfter,
	}); !errors.Is(err, store.ErrInvalidCursor) {
		t.Fatalf("cross-tenant cursor err=%v", err)
	}
}

func TestMemorySearchAlertsV2AndUpdateAlertDisposal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := memory.New()
	baseTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	a1 := storetest.Alert("t1", "alert-1", "evt-1", "fp-1", "critical")
	a1.BKBizID = 2
	a1.Title = "MySQL 主库宕机"
	a1.MetricID = "mysql_up"
	a1.BeginAt = baseTime
	a1.CreateAt = baseTime
	a1.UpdateAt = baseTime
	a1.ResponseState = domain.AlertResponseStateActive
	a1.PolicyTagKeys = []string{"tag-core", "tag-db"}
	a1.ExtraData = domain.JSONObject{"region": json.RawMessage(`"华东"`)}
	a1.Convergence = &domain.AlertConvergence{State: "primary", Role: "primary", ChildCount: 2}

	a2 := storetest.Alert("t1", "alert-2", "evt-2", "fp-2", "warning")
	a2.BKBizID = 2
	a2.Title = "MySQL 从库延迟"
	a2.BeginAt = baseTime.Add(time.Minute)
	a2.CreateAt = baseTime.Add(time.Minute)
	a2.UpdateAt = baseTime.Add(time.Minute)
	a2.ResponseState = domain.AlertResponseStateMasking
	nextCheck := baseTime.Add(time.Hour)
	a2.Shield = domain.AlertShield{State: "masking", Active: true, NextCheckAt: &nextCheck, PolicyID: "shield-1", Reason: "夜间窗口"}
	a2.PolicyTagKeys = []string{"tag-maint"}

	for _, a := range []domain.Alert{a1, a2} {
		if _, err := repo.CreateAlert(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	// UpdateAlertDisposal 仅更新 disposal 与 update_at，绝不覆写 Lifecycle 字段。
	disposalTime := baseTime.Add(5 * time.Minute)
	err := repo.UpdateAlertDisposal(ctx, "t1", "alert-1", domain.AlertDisposal{
		Status:       domain.AlertDisposalStatusManual,
		Action:       "dispatch",
		PolicyID:     "handle-core",
		Assignees:    []string{"sre-b", "sre-a"},
		Responder:    "sre-a",
		NotifyStatus: "sent",
		UpdatedAt:    disposalTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.GetAlert(ctx, "t1", "alert-1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Alert.Status != domain.AlertStatusActive ||
		loaded.Alert.ResponseState != domain.AlertResponseStateActive ||
		loaded.Alert.Revision != 1 ||
		loaded.Alert.Convergence == nil || loaded.Alert.Convergence.ChildCount != 2 {
		t.Fatalf("lifecycle fields mutated by UpdateAlertDisposal: %+v", loaded.Alert)
	}
	if loaded.Alert.Disposal == nil || loaded.Alert.Disposal.Status != domain.AlertDisposalStatusManual ||
		!reflect.DeepEqual(loaded.Alert.Disposal.Assignees, []string{"sre-a", "sre-b"}) ||
		!loaded.Alert.UpdateAt.Equal(disposalTime) {
		t.Fatalf("disposal not updated as expected: %+v", loaded.Alert.Disposal)
	}

	// 三维状态 + 负责人 + 策略标签 + 短语 + extra_data 联合检索。
	res, err := repo.SearchAlertsV2(ctx, store.AlertSearchV2Query{
		BKTenantID:       "t1",
		Statuses:         []domain.AlertStatus{domain.AlertStatusActive},
		ResponseStates:   []domain.AlertResponseState{domain.AlertResponseStateActive},
		DisposalStatuses: []domain.AlertDisposalStatus{domain.AlertDisposalStatusManual},
		Assignees:        []string{"sre-a"},
		PolicyTags:       []string{"tag-core"},
		Query:            "MySQL 主库",
		PhraseMatch:      true,
		ExtraDataFilters: map[string][]string{"region": {"华东"}},
		Limit:            10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 1 || res.Items[0].Alert.AlertID != "alert-1" {
		t.Fatalf("unexpected alert v2 search result: %+v", res)
	}

	// 验证 UpdateAlertDisposal 对不存在告警返回 ErrNotFound。
	if err := repo.UpdateAlertDisposal(ctx, "t1", "missing", domain.AlertDisposal{Status: domain.AlertDisposalStatusManual}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestMemoryUpdateEventEnrichAndProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := memory.New()
	raw := storetest.Event("t1", "evt-v2-1", "fp-v2", "warning")
	raw.Title = "[TEST] 原始标题"
	raw.ExtraData = domain.JSONObject{"region": json.RawMessage(`"华南"`)}
	raw.SourceFactDigest = raw.ComputeSourceFactDigest()

	created, err := repo.CreateEvent(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}

	// Step 6 兜底场景：先冻结 Enrich 结果，保持 processing.state = unprocessed。
	enriched := created.Event.Clone()
	enriched.Title = "原始标题"
	enriched.BKBizID = 9
	enriched.ExtraData["region"] = json.RawMessage(`"华东"`)
	enriched.RawOverrides = []domain.RawFieldOverride{
		{Path: "title", Existed: true, Value: "[TEST] 原始标题"},
		{Path: "bk_biz_id", Existed: true, Value: int64(0)},
		{Path: "extra_data.region", Existed: true, Value: "华南"},
	}
	at := raw.CreateAt.Add(time.Second)
	enriched.EnrichStatus = domain.EnrichStatusSucceeded
	enriched.EnrichedAt = &at
	enriched.EnrichConfigDigest = "sha256:enrich-cfg"
	enriched.EnrichPolicyID = "enrich-demo"
	enriched.EnrichPolicyVersion = 1
	enriched.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}

	frozen, err := repo.UpdateEventEnrichAndProcess(ctx, enriched, store.NewUnprocessedEventProcessing(), created.Version)
	if err != nil {
		t.Fatalf("freeze enrich failed: %v", err)
	}
	if frozen.Processing.State != domain.EventProcessStateUnprocessed || frozen.Event.Title != "原始标题" {
		t.Fatalf("unexpected frozen state: %+v", frozen)
	}

	// 旧 version 必须冲突。
	if _, err := repo.UpdateEventEnrichAndProcess(ctx, enriched, store.NewUnprocessedEventProcessing(), created.Version); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("stale version accepted: %v", err)
	}

	// Step 5 终态提交：携带 related_alert_ids 与 accepted。
	finalEvent := frozen.Event.Clone()
	finalEvent.RelatedAlertIDs = []string{"alert-v2-1"}
	processedAt := at.Add(time.Second)
	terminal, err := repo.UpdateEventEnrichAndProcess(ctx, finalEvent, store.EventProcessing{
		State:       domain.EventProcessStateAccepted,
		Outcome:     "created",
		ProcessedAt: &processedAt,
	}, frozen.Version)
	if err != nil {
		t.Fatalf("commit terminal failed: %v", err)
	}
	if terminal.Processing.State != domain.EventProcessStateAccepted {
		t.Fatalf("unexpected terminal state: %+v", terminal.Processing)
	}

	// 终态后禁止回退或再次覆写。
	if _, err := repo.UpdateEventEnrichAndProcess(ctx, finalEvent, store.NewUnprocessedEventProcessing(), terminal.Version); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("terminal event mutated: %v", err)
	}

	// Cleaner 重投相同原始事件应幂等复用已丰富且已终态的文档。
	redelivered, err := repo.CreateEvent(ctx, raw)
	if err != nil {
		t.Fatalf("redelivery after enrich failed: %v", err)
	}
	if redelivered.Created || redelivered.Event.Title != "原始标题" || redelivered.Processing.State != domain.EventProcessStateAccepted {
		t.Fatalf("unexpected redelivery result: %+v", redelivered)
	}
}
