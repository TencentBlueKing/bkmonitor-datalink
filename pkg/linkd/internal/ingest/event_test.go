// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"linkd/internal/cleaner"
	"linkd/internal/config"
	"linkd/internal/consume"
	"linkd/internal/domain"
)

func TestPrepareEventAndCleanerCompatibility(t *testing.T) {
	t.Parallel()

	route := SourceRoute{
		EventSourceID:  "src_v2_rest",
		BKTenantID:     "tenant-1",
		Enabled:        true,
		Topic:          "linkd_v2_events",
		AllowAnonymous: true,
	}

	raw := json.RawMessage(`{
		"source_event_id": "src-evt-001",
		"source_alert_id": "src-alt-001",
		"fingerprint": "fp-cpu-host-101",
		"title": "CPU usage is high",
		"content": "Host 10.0.0.1 CPU usage reached 95.2%",
		"severity": "critical",
		"action": "triggered",
		"action_reason": "threshold_exceeded",
		"occurred_at": "2026-12-09T08:30:00+08:00",
		"subject_system": "cmdb",
		"subject_type": "host",
		"subject_id": "101",
		"subject_name": "host-101",
		"source_name": "prometheus-prod",
		"bk_biz_id": 2,
		"model_id": "cw-Host",
		"model_inst_id": "101",
		"dimensions": {"ip": "10.0.0.1", "cpu_cores": 8, "prod": true},
		"labels": {"cluster": "sz-prod", "bk_biz_id": 2},
		"values": {"cpu_usage": 95.2},
		"extra_data": {
			"region": "ap-guangzhou",
			"nested": {"owner": "sre", "tags": ["core", "p0"]},
			"additional_dimensions": {"bk_host_id": 101}
		}
	}`)

	prepared, err := PrepareEvent(raw, route, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent failed: %v", err)
	}
	if prepared.PartitionKey != "tenant-1:fp-cpu-host-101" {
		t.Fatalf("partition key=%q, want tenant-1:fp-cpu-host-101", prepared.PartitionKey)
	}

	// 将生成的 Kafka 载荷直接送入真实 internal/cleaner.Mapper 验证端到端协议兼容性。
	sourceCfg := config.EventSource{
		Version:           1,
		EventSourceID:     route.EventSourceID,
		RelatedTenantID:   route.BKTenantID,
		Enabled:           true,
		Cleaner:           config.CleanerConfig{Type: config.CleanerTypeStandard},
		FingerprintMode:   config.FingerprintModeFields,
		FingerprintFields: []string{"source_alert_id"},
		Storage: config.EventSourceStorageConfig{
			Type: config.StorageTypeKafka,
			Kafka: config.KafkaStorageConfig{
				Brokers:       []string{"127.0.0.1:9092"},
				Topic:         route.Topic,
				ConsumerGroup: "linkd_cleaner_test",
			},
		},
	}
	severityCfg := config.SeverityConfig{
		DefaultSeverity: "warning",
		Levels: []config.SeverityLevel{
			{Name: "critical", Priority: 1},
			{Name: "warning", Priority: 2},
			{Name: "info", Priority: 3},
		},
	}

	mapper, err := cleaner.NewMapper(sourceCfg, severityCfg)
	if err != nil {
		t.Fatalf("NewMapper failed: %v", err)
	}

	receivedAt := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	event, err := mapper.MapMessage(context.Background(), consume.Message{
		ID:         route.Topic + "/0/1",
		TenantID:   route.BKTenantID,
		Body:       prepared.Payload,
		Headers:    map[string][]byte{"bk_tenant_id": []byte(route.BKTenantID)},
		EnqueuedAt: receivedAt,
	})
	if err != nil {
		t.Fatalf("cleaner.Mapper rejected ingest payload: %v\npayload=%s", err, prepared.Payload)
	}

	if event.BKTenantID != "tenant-1" || event.EventSourceID != "src_v2_rest" {
		t.Fatalf("unexpected identity: tenant=%q source=%q", event.BKTenantID, event.EventSourceID)
	}
	if event.Fingerprint != "fp-cpu-host-101" {
		t.Fatalf("fingerprint=%q, want fp-cpu-host-101", event.Fingerprint)
	}
	if event.SourceEventID != "src-evt-001" || event.SourceAlertID != "src-alt-001" {
		t.Fatalf("source ids=(%q,%q)", event.SourceEventID, event.SourceAlertID)
	}
	if event.SubjectSystem != "cmdb" || event.SubjectType != "host" || event.SubjectID != "101" || event.SubjectName != "host-101" {
		t.Fatalf("subject mismatch: %+v", event)
	}
	if len(event.Evaluations) != 1 || event.Evaluations[0].Severity != "critical" || event.Evaluations[0].Action != domain.EventActionTriggered {
		t.Fatalf("evaluations mismatch: %+v", event.Evaluations)
	}
	if !event.OccurredAt.Equal(time.Date(2026, 12, 9, 0, 30, 0, 0, time.UTC)) {
		t.Fatalf("occurred_at=%s", event.OccurredAt)
	}
	if string(event.ExtraData["region"]) != `"ap-guangzhou"` {
		t.Fatalf("extra_data.region=%s", event.ExtraData["region"])
	}
	if string(event.ExtraData["source_name"]) != `"prometheus-prod"` ||
		string(event.ExtraData["bk_biz_id"]) != `2` ||
		string(event.ExtraData["model_id"]) != `"cw-Host"` ||
		string(event.ExtraData["model_inst_id"]) != `"101"` {
		t.Fatalf("standard extra fields missing in Event.ExtraData: %v", event.ExtraData)
	}
}

func TestPrepareEventCollectTopLevelExtraFields(t *testing.T) {
	t.Parallel()

	route := SourceRoute{
		EventSourceID: "src_extra",
		BKTenantID:    "tenant-e",
		Enabled:       true,
		Topic:         "linkd_extra",
	}

	raw := json.RawMessage(`{
		"title": "Disk full",
		"evaluations": [{"severity": "warning", "action": "triggered"}],
		"extra_data": {"existing": "ok"},
		"custom_region": "ap-shanghai",
		"custom_meta": {"tier": 1, "active": true}
	}`)

	// 默认关闭顶层未知字段收纳时应拒绝。
	if _, err := PrepareEvent(raw, route, "", Config{CollectTopLevelExtraFields: false}); err == nil {
		t.Fatal("expected unknown top-level field to be rejected when CollectTopLevelExtraFields=false")
	}

	// 开启后应收纳进 extra_data 并保留既有键。
	prepared, err := PrepareEvent(raw, route, "", Config{CollectTopLevelExtraFields: true})
	if err != nil {
		t.Fatalf("PrepareEvent with CollectTopLevelExtraFields=true failed: %v", err)
	}

	var decoded struct {
		ExtraData map[string]json.RawMessage `json:"extra_data"`
	}
	if err := json.Unmarshal(prepared.Payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if string(decoded.ExtraData["existing"]) != `"ok"` || string(decoded.ExtraData["custom_region"]) != `"ap-shanghai"` {
		t.Fatalf("unexpected extra_data: %v", decoded.ExtraData)
	}
	if string(decoded.ExtraData["custom_meta"]) != `{"active":true,"tier":1}` {
		t.Fatalf("unexpected custom_meta: %s", decoded.ExtraData["custom_meta"])
	}

	// 顶层自定义字段与 extra_data 同名冲突必须报错。
	collision := json.RawMessage(`{
		"title": "Disk full",
		"evaluations": [{"severity": "warning", "action": "triggered"}],
		"extra_data": {"custom_region": "a"},
		"custom_region": "b"
	}`)
	if _, err := PrepareEvent(collision, route, "", Config{CollectTopLevelExtraFields: true}); err == nil {
		t.Fatal("expected collision between top-level custom field and extra_data to fail")
	}
}

func TestPrepareEventValidationRejections(t *testing.T) {
	t.Parallel()

	route := SourceRoute{
		EventSourceID: "src_val",
		BKTenantID:    "tenant-v",
		Enabled:       true,
		Topic:         "linkd_val",
	}

	cases := []struct {
		name    string
		payload string
		wantSub string
	}{
		{
			name:    "empty title",
			payload: `{"title":"   ","severity":"critical","action":"triggered"}`,
			wantSub: "title",
		},
		{
			name:    "invalid occurred_at",
			payload: `{"title":"CPU","severity":"critical","action":"triggered","occurred_at":"2026/12/09 10:00:00"}`,
			wantSub: "occurred_at",
		},
		{
			name:    "empty occurred_at string",
			payload: `{"title":"CPU","severity":"critical","action":"triggered","occurred_at":""}`,
			wantSub: "occurred_at",
		},
		{
			name:    "explicit null fingerprint",
			payload: `{"title":"CPU","fingerprint":null,"severity":"critical","action":"triggered"}`,
			wantSub: "fingerprint",
		},
		{
			name:    "empty fingerprint",
			payload: `{"title":"CPU","fingerprint":"","severity":"critical","action":"triggered"}`,
			wantSub: "fingerprint",
		},
		{
			name:    "both evaluations and top-level severity",
			payload: `{"title":"CPU","severity":"critical","action":"triggered","evaluations":[{"severity":"critical","action":"triggered"}]}`,
			wantSub: "cannot specify both",
		},
		{
			name:    "invalid action",
			payload: `{"title":"CPU","severity":"critical","action":"firing"}`,
			wantSub: "action",
		},
		{
			name:    "__ALL__ with triggered rejected",
			payload: `{"title":"CPU","evaluations":[{"severity":"__ALL__","action":"triggered"}]}`,
			wantSub: "__ALL__",
		},
		{
			name:    "duplicate json key",
			payload: `{"title":"A","title":"B","severity":"critical","action":"triggered"}`,
			wantSub: "duplicate key",
		},
		{
			name:    "trailing json data",
			payload: `{"title":"A","severity":"critical","action":"triggered"} {}`,
			wantSub: "trailing",
		},
		{
			name:    "tenant mismatch with source",
			payload: `{"bk_tenant_id":"other-tenant","title":"A","severity":"critical","action":"triggered"}`,
			wantSub: "bk_tenant_id",
		},
		{
			name:    "reserved system field rejected",
			payload: `{"title":"A","severity":"critical","action":"triggered","merge_origin":{"kind":"test"}}`,
			wantSub: "reserved",
		},
		{
			name:    "subject flat vs nested conflict",
			payload: `{"title":"A","severity":"critical","action":"triggered","subject":{"id":"1"},"subject_id":"2"}`,
			wantSub: "conflicts",
		},
		{
			name:    "event_id vs source_event_id conflict",
			payload: `{"title":"A","severity":"critical","action":"triggered","event_id":"e1","source_event_id":"e2"}`,
			wantSub: "conflicting",
		},
		{
			name:    "negative bk_biz_id",
			payload: `{"title":"A","severity":"critical","action":"triggered","bk_biz_id":-1}`,
			wantSub: "bk_biz_id",
		},
		{
			name:    "float bk_biz_id",
			payload: `{"title":"A","severity":"critical","action":"triggered","bk_biz_id":2.5}`,
			wantSub: "bk_biz_id",
		},
		{
			name:    "additional_dimensions duplicates dimensions",
			payload: `{"title":"A","severity":"critical","action":"triggered","dimensions":{"ip":"1.1.1.1"},"extra_data":{"additional_dimensions":{"ip":"2.2.2.2"}}}`,
			wantSub: "duplicate key",
		},
		{
			name:    "extra_data not an object",
			payload: `{"title":"A","severity":"critical","action":"triggered","extra_data":["bad"]}`,
			wantSub: "extra_data",
		},
		{
			name:    "values contains string",
			payload: `{"title":"A","severity":"critical","action":"triggered","values":{"cpu":"high"}}`,
			wantSub: "values",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := PrepareEvent(json.RawMessage(tc.payload), route, "", Config{CollectTopLevelExtraFields: true})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error=%q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestPartitionKeyDeterminismAndPriority(t *testing.T) {
	t.Parallel()

	routeA := SourceRoute{EventSourceID: "src_pk", BKTenantID: "tenant-a", Enabled: true, Topic: "t"}
	routeB := SourceRoute{EventSourceID: "src_pk", BKTenantID: "tenant-b", Enabled: true, Topic: "t"}

	// 1. fingerprint 优先于 source_alert_id。
	withFP := json.RawMessage(`{"title":"CPU","fingerprint":"fp-1","source_alert_id":"alt-1","severity":"critical","action":"triggered"}`)
	evA, err := PrepareEvent(withFP, routeA, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent: %v", err)
	}
	evB, err := PrepareEvent(withFP, routeB, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent: %v", err)
	}
	if evA.PartitionKey != "tenant-a:fp-1" || evB.PartitionKey != "tenant-b:fp-1" {
		t.Fatalf("unexpected partition keys: A=%q B=%q", evA.PartitionKey, evB.PartitionKey)
	}

	// 2. 无 fingerprint 时回退到 source_alert_id。
	withAlertID := json.RawMessage(`{"title":"CPU","source_alert_id":"alt-2","severity":"critical","action":"triggered"}`)
	evAlert, err := PrepareEvent(withAlertID, routeA, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent: %v", err)
	}
	if evAlert.PartitionKey != "tenant-a:alt-2" {
		t.Fatalf("partition key=%q, want tenant-a:alt-2", evAlert.PartitionKey)
	}

	// 3. 均省略时，按维度与对象稳定哈希（维度键顺序无关）。
	noID1 := json.RawMessage(`{"title":"CPU","dimensions":{"b":2,"a":"x"},"severity":"warning","action":"triggered"}`)
	noID2 := json.RawMessage(`{"title":"CPU","dimensions":{"a":"x","b":2},"severity":"warning","action":"triggered"}`)
	ev1, err := PrepareEvent(noID1, routeA, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent 1: %v", err)
	}
	ev2, err := PrepareEvent(noID2, routeA, "", Config{})
	if err != nil {
		t.Fatalf("PrepareEvent 2: %v", err)
	}
	if ev1.PartitionKey != ev2.PartitionKey || !strings.HasPrefix(ev1.PartitionKey, "tenant-a:auto:") {
		t.Fatalf("fallback partition keys not deterministic: %q vs %q", ev1.PartitionKey, ev2.PartitionKey)
	}
}
