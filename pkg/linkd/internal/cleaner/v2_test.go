// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cleaner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"linkd/internal/config"
	"linkd/internal/consume"
	"linkd/internal/domain"
	"linkd/internal/store"
	"linkd/internal/store/memory"
)

func TestCleanerPopulatesV2FieldsPrimaryEvaluationAndDigest(t *testing.T) {
	t.Parallel()
	source := testSource()
	source.SeverityMapping = map[string]string{"P1": "critical", "P2": "warning", "P3": "info"}
	mapper, err := NewMapper(source, config.DefaultSeverityConfig())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	body := []byte(`{
		"bk_tenant_id": "tenant-1",
		"bk_biz_id": 2,
		"source_name": "Prometheus",
		"source_event_id": "src-evt-1",
		"source_alert_id": "src-alert-1",
		"title": "MySQL 主库延迟过高",
		"content": "lag=120s",
		"object": "10.0.0.1",
		"model_id": "cw-Host",
		"model_inst_id": "1001",
		"model_name": "主机",
		"strategy_id": "strategy-1",
		"strategy_name": "MySQL 延迟检测",
		"item_id": "item-1",
		"item": "复制延迟",
		"metric_id": "mysql_slave_lag_seconds",
		"dimension_info": "host=10.0.0.1,port=3306",
		"dimensions": {"host": "10.0.0.1"},
		"labels": {"env": "prod"},
		"extra_data": {"region": "华南"},
		"evaluations": [
			{"severity": "P2", "action": "triggered"},
			{"severity": "P1", "action": "triggered"},
			{"severity": "P3", "action": "resolved"}
		]
	}`)
	event, err := mapper.MapMessage(context.Background(), consume.Message{
		ID: "topic/0/42", TenantID: "tenant-1", EnqueuedAt: now, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if event.BKBizID != 2 || event.SourceName != "Prometheus" || event.Object != "10.0.0.1" ||
		event.ModelID != "cw-Host" || event.ModelInstID != "1001" || event.ModelName != "主机" ||
		event.StrategyID != "strategy-1" || event.StrategyName != "MySQL 延迟检测" ||
		event.ItemID != "item-1" || event.Item != "复制延迟" ||
		event.MetricID != "mysql_slave_lag_seconds" || event.DimensionInfo != "host=10.0.0.1,port=3306" ||
		event.SourceEventID != "src-evt-1" || event.SourceAlertID != "src-alert-1" {
		t.Fatalf("v2 fields not propagated: %+v", event)
	}
	if event.Severity != "critical" || event.Action != domain.EventActionTriggered {
		t.Fatalf("primary evaluation mismatch: severity=%q action=%q", event.Severity, event.Action)
	}
	if !strings.HasPrefix(event.SourceFactDigest, "sha256:") || event.SourceFactDigest != event.ComputeSourceFactDigest() {
		t.Fatalf("unexpected source_fact_digest: %q", event.SourceFactDigest)
	}
}

func TestCleanerRedeliveryIdempotencyAfterEnrichOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mapper, err := NewMapper(testSource(), config.DefaultSeverityConfig())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	msg := consume.Message{
		ID: "topic/0/100", TenantID: "tenant-1", EnqueuedAt: now,
		Body: []byte(`{"bk_tenant_id":"tenant-1","alert_id":"a-1","title":"[TEST] CPU 高","content":"cpu=95%","object":"10.0.0.1","extra_data":{"region":"华南"},"evaluations":[{"severity":"warning","action":"triggered"}]}`),
	}
	firstEvent, err := mapper.MapMessage(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	repo := memory.New()
	created, err := repo.CreateEvent(ctx, firstEvent)
	if err != nil {
		t.Fatal(err)
	}

	// 模拟 Lifecycle 执行 Linkd 2.0 Enrich 覆写本体并提交终态。
	enriched := created.Event.Clone()
	enriched.Title = "CPU 高"
	enriched.Object = "prod-web-01"
	enriched.BKBizID = 88
	enriched.ExtraData["region"] = json.RawMessage(`"华东"`)
	enriched.RelatedAlertIDs = []string{"alert-1"}
	enriched.RawOverrides = []domain.RawFieldOverride{
		{Path: "title", Existed: true, Value: "[TEST] CPU 高"},
		{Path: "object", Existed: true, Value: "10.0.0.1"},
		{Path: "bk_biz_id", Existed: true, Value: int64(0)},
		{Path: "extra_data.region", Existed: true, Value: "华南"},
	}
	enrichedAt := now.Add(time.Second)
	enriched.EnrichStatus = domain.EnrichStatusSucceeded
	enriched.EnrichedAt = &enrichedAt
	enriched.EnrichConfigDigest = "sha256:enrich-v2"
	enriched.EnrichPolicyID = "enrich-default"
	enriched.EnrichPolicyVersion = 1
	enriched.EnrichTrace = &domain.EnrichTrace{PrimarySeverity: "warning"}
	processedAt := enrichedAt.Add(time.Second)
	if _, err := repo.UpdateEventEnrichAndProcess(ctx, enriched, store.EventProcessing{
		State:       domain.EventProcessStateAccepted,
		Outcome:     "created",
		ProcessedAt: &processedAt,
	}, created.Version); err != nil {
		t.Fatal(err)
	}

	// 相同 Kafka 记录重投：Cleaner 重新清洗生成原始事件，按 SourceFactDigest 幂等核验必须放行并保留已丰富文档。
	replayedEvent, err := mapper.MapMessage(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := repo.CreateEvent(ctx, replayedEvent)
	if err != nil {
		t.Fatalf("redelivery after enrich failed: %v", err)
	}
	if replayed.Created || replayed.Event.Title != "CPU 高" || replayed.Event.BKBizID != 88 ||
		replayed.Processing.State != domain.EventProcessStateAccepted {
		t.Fatalf("redelivery did not preserve enriched terminal event: %+v", replayed)
	}

	// 同 RecordID 但不同内容必须触发 ErrIdentityConflict。
	tamperedMsg := msg
	tamperedMsg.Body = []byte(`{"bk_tenant_id":"tenant-1","alert_id":"a-1","title":"[TEST] CPU 高","content":"cpu=99%","object":"10.0.0.1","extra_data":{"region":"华南"},"evaluations":[{"severity":"warning","action":"triggered"}]}`)
	tamperedEvent, err := mapper.MapMessage(ctx, tamperedMsg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateEvent(ctx, tamperedEvent); !errors.Is(err, store.ErrIdentityConflict) {
		t.Fatalf("tampered redelivery err=%v, want ErrIdentityConflict", err)
	}
}
