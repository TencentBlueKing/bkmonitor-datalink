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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linkd/internal/cleaner"
	"linkd/internal/config"
	"linkd/internal/consume"
)

type plainPublisher struct {
	mu      sync.Mutex
	records []PublishedMessage
}

func (p *plainPublisher) Publish(_ context.Context, topic, key string, payload []byte) error {
	p.mu.Lock()
	p.records = append(p.records, PublishedMessage{
		Topic:   topic,
		Key:     key,
		Payload: append([]byte(nil), payload...),
	})
	p.mu.Unlock()
	return nil
}

type failingResolver struct {
	err error
}

func (f failingResolver) Resolve(context.Context, string) (SourceRoute, error) {
	return SourceRoute{}, f.err
}

func newTestHandler(t *testing.T, routes []SourceRoute, cfg Config) (*Handler, *MemoryPublisher) {
	t.Helper()
	resolver, err := NewMemorySourceResolver(routes...)
	if err != nil {
		t.Fatalf("create resolver: %v", err)
	}
	pub := NewMemoryPublisher()
	svc, err := NewService(resolver, pub, cfg, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	handler, err := NewHandler(svc)
	if err != nil {
		t.Fatalf("create handler: %v", err)
	}
	return handler, pub
}

func TestHTTPIngestEndpointsSingleBatchAndArray(t *testing.T) {
	t.Parallel()

	const token = "bearer-secret-123"
	handler, pub := newTestHandler(t, []SourceRoute{
		{
			EventSourceID: "src_prom",
			BKTenantID:    "tenant-1",
			Enabled:       true,
			Brokers:       []string{"127.0.0.1:9092"},
			Topic:         "linkd_prom_events",
			Token:         token,
		},
		{
			EventSourceID:  "src_anon",
			BKTenantID:     "tenant-2",
			Enabled:        true,
			Topic:          "linkd_anon_events",
			AllowAnonymous: true,
		},
	}, Config{CollectTopLevelExtraFields: true})

	// 1. 单条上报（POST /api/v2/event-sources/{id}/events + Bearer Token）
	req1 := httptest.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"/api/v2/event-sources/src_prom/events",
		strings.NewReader(`{
			"fingerprint": "fp-single",
			"title": "High memory usage",
			"severity": "warning",
			"action": "triggered",
			"extra_data": {"env": "prod"},
			"custom_cluster": "gz-01"
		}`),
	)
	req1.Header.Set("Authorization", "Bearer "+token)
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("single ingest status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	var resp1 ingestSuccessResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1.Accepted != 1 || resp1.BKTenantID != "tenant-1" || resp1.Topic != "linkd_prom_events" || resp1.Items[0].PartitionKey != "tenant-1:fp-single" {
		t.Fatalf("unexpected resp1: %+v", resp1)
	}

	// 2. 批量信封上报（POST /api/v2/ingest/events + X-Source-Token）
	req2 := httptest.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"/api/v2/ingest/events",
		strings.NewReader(`{
			"event_source_id": "src_prom",
			"events": [
				{"source_alert_id": "alt-1", "title": "Alert 1", "evaluations": [{"severity": "critical", "action": "triggered"}]},
				{"source_alert_id": "alt-2", "title": "Alert 2", "evaluations": [{"severity": "__ALL__", "action": "closed", "action_reason": "manual"}]}
			]
		}`),
	)
	req2.Header.Set(HeaderSourceToken, token)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("batch ingest status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// 3. 匿名数组上报（POST /api/v2/event-sources/{id}/events + 无鉴权头）
	req3 := httptest.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"/api/v2/event-sources/src_anon/events",
		strings.NewReader(`[
			{"fingerprint": "fp-anon-1", "title": "Anon Alert", "severity": "info", "action": "triggered"}
		]`),
	)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusAccepted {
		t.Fatalf("anon array ingest status=%d body=%s", rec3.Code, rec3.Body.String())
	}

	msgs := pub.Messages()
	if len(msgs) != 4 {
		t.Fatalf("expected 4 published messages, got %d", len(msgs))
	}
	if msgs[0].Headers["bk_tenant_id"] != "tenant-1" || msgs[3].Topic != "linkd_anon_events" {
		t.Fatalf("unexpected published messages: %+v", msgs)
	}

	// 端到端校验：第一条 HTTP 上报消息经 Kafka 载荷直接喂入 StandardCleaner。
	sourceCfg := config.EventSource{
		Version:           1,
		EventSourceID:     "src_prom",
		RelatedTenantID:   "tenant-1",
		Enabled:           true,
		Cleaner:           config.CleanerConfig{Type: config.CleanerTypeStandard},
		FingerprintMode:   config.FingerprintModeFields,
		FingerprintFields: []string{"source_alert_id"},
		Storage: config.EventSourceStorageConfig{
			Type: config.StorageTypeKafka,
			Kafka: config.KafkaStorageConfig{
				Brokers:       []string{"127.0.0.1:9092"},
				Topic:         "linkd_prom_events",
				ConsumerGroup: "linkd_cleaner_e2e",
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
		t.Fatalf("NewMapper: %v", err)
	}
	mapped, err := mapper.MapMessage(context.Background(), consume.Message{
		ID:         "linkd_prom_events/0/0",
		TenantID:   msgs[0].Headers["bk_tenant_id"],
		Body:       msgs[0].Payload,
		EnqueuedAt: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("MapMessage failed: %v", err)
	}
	if string(mapped.ExtraData["custom_cluster"]) != `"gz-01"` || string(mapped.ExtraData["env"]) != `"prod"` {
		t.Fatalf("extra_data not preserved through cleaner: %v", mapped.ExtraData)
	}
}

func TestHTTPIngestAuthStatusCodesAndLimits(t *testing.T) {
	t.Parallel()

	handler, pub := newTestHandler(t, []SourceRoute{
		{
			EventSourceID: "src_enabled",
			BKTenantID:    "tenant-1",
			Enabled:       true,
			Topic:         "linkd_enabled",
			Token:         "valid-tok",
		},
		{
			EventSourceID:  "src_disabled",
			BKTenantID:     "tenant-1",
			Enabled:        false,
			Topic:          "linkd_disabled",
			AllowAnonymous: true,
		},
	}, Config{
		MaxRequestBytes: 512,
		MaxEventBytes:   256,
		MaxBatchSize:    2,
	})

	// 404: 未知来源
	reqNotFound := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_missing/events", strings.NewReader(`{"title":"T","severity":"warning","action":"triggered"}`))
	recNotFound := httptest.NewRecorder()
	handler.ServeHTTP(recNotFound, reqNotFound)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", recNotFound.Code, recNotFound.Body.String())
	}

	// 401: 错误 Token，且响应中绝不含 Token 原值
	reqUnauth := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_enabled/events", strings.NewReader(`{"title":"T","severity":"warning","action":"triggered"}`))
	reqUnauth.Header.Set("Authorization", "Bearer wrong-tok-secret")
	recUnauth := httptest.NewRecorder()
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recUnauth.Code)
	}
	if strings.Contains(recUnauth.Body.String(), "wrong-tok-secret") || strings.Contains(recUnauth.Body.String(), "valid-tok") {
		t.Fatalf("response leaked token: %s", recUnauth.Body.String())
	}

	// 403: 已禁用来源
	reqDisabled := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_disabled/events", strings.NewReader(`{"title":"T","severity":"warning","action":"triggered"}`))
	recDisabled := httptest.NewRecorder()
	handler.ServeHTTP(recDisabled, reqDisabled)
	if recDisabled.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", recDisabled.Code, recDisabled.Body.String())
	}

	// 413: 请求体超过 MaxRequestBytes (512)
	oversizedBody := fmt.Sprintf(`{"title":"T","content":"%s","severity":"warning","action":"triggered"}`, strings.Repeat("a", 600))
	reqLarge := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_enabled/events", strings.NewReader(oversizedBody))
	reqLarge.Header.Set(HeaderSourceToken, "valid-tok")
	recLarge := httptest.NewRecorder()
	handler.ServeHTTP(recLarge, reqLarge)
	if recLarge.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d body=%s", recLarge.Code, recLarge.Body.String())
	}

	// 400: 批量条数超过 MaxBatchSize (2)
	reqBatchLimit := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_enabled/events", strings.NewReader(`[
		{"title":"T1","severity":"warning","action":"triggered"},
		{"title":"T2","severity":"warning","action":"triggered"},
		{"title":"T3","severity":"warning","action":"triggered"}
	]`))
	reqBatchLimit.Header.Set(HeaderSourceToken, "valid-tok")
	recBatchLimit := httptest.NewRecorder()
	handler.ServeHTTP(recBatchLimit, reqBatchLimit)
	if recBatchLimit.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for batch limit, got %d body=%s", recBatchLimit.Code, recBatchLimit.Body.String())
	}

	// 400: 单条编码后超过 MaxEventBytes (256)
	oversizedEvent := fmt.Sprintf(`{"title":"T","content":"%s","severity":"warning","action":"triggered"}`, strings.Repeat("x", 240))
	reqEventLimit := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_enabled/events", strings.NewReader(oversizedEvent))
	reqEventLimit.Header.Set(HeaderSourceToken, "valid-tok")
	recEventLimit := httptest.NewRecorder()
	handler.ServeHTTP(recEventLimit, reqEventLimit)
	if recEventLimit.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized single event, got %d body=%s", recEventLimit.Code, recEventLimit.Body.String())
	}

	// 400: 整批预校验原子性（第 2 条非法，第 1 条绝不应发布到 Kafka）
	reqAtomic := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_enabled/events", strings.NewReader(`[
		{"title":"Valid","severity":"warning","action":"triggered"},
		{"title":"","severity":"warning","action":"triggered"}
	]`))
	reqAtomic.Header.Set(HeaderSourceToken, "valid-tok")
	recAtomic := httptest.NewRecorder()
	handler.ServeHTTP(recAtomic, reqAtomic)
	if recAtomic.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid 2nd event, got %d", recAtomic.Code)
	}
	if len(pub.Messages()) != 0 {
		t.Fatalf("expected 0 published messages on validation failure, got %d", len(pub.Messages()))
	}
}

func TestHTTPIngestPublishFailureAndResolverOutage(t *testing.T) {
	t.Parallel()

	handler, pub := newTestHandler(t, []SourceRoute{
		{
			EventSourceID:  "src_pubfail",
			BKTenantID:     "tenant-1",
			Enabled:        true,
			Topic:          "linkd_pubfail",
			AllowAnonymous: true,
		},
	}, Config{})

	var calls atomic.Int32
	pub.SetHook(func(context.Context, string, string, []byte) error {
		if calls.Add(1) == 2 {
			return errors.New("kafka leader not available")
		}
		return nil
	})

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_pubfail/events", strings.NewReader(`[
		{"fingerprint":"fp-1","title":"Event 1","severity":"warning","action":"triggered"},
		{"fingerprint":"fp-2","title":"Event 2","severity":"warning","action":"triggered"}
	]`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on broker failure, got %d body=%s", rec.Code, rec.Body.String())
	}

	var errResp ingestErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode error resp: %v", err)
	}
	if errResp.ErrorCode != "publish_failed" || errResp.Accepted != 1 || errResp.FailedIndex == nil || *errResp.FailedIndex != 1 {
		t.Fatalf("unexpected partial failure response: %+v", errResp)
	}

	// 关闭 publisher 应返回 503。
	pub.SetHook(nil)
	pub.Close()
	reqClosed := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_pubfail/events", strings.NewReader(`{"title":"Event 3","severity":"warning","action":"triggered"}`))
	recClosed := httptest.NewRecorder()
	handler.ServeHTTP(recClosed, reqClosed)
	if recClosed.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when publisher closed, got %d body=%s", recClosed.Code, recClosed.Body.String())
	}

	// 来源解析后端异常应返回 503。
	svcOutage, err := NewService(failingResolver{err: errors.New("db timeout")}, NewMemoryPublisher(), Config{}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	hOutage, err := NewHandler(svcOutage)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	reqOutage := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_pubfail/events", strings.NewReader(`{"title":"Event","severity":"warning","action":"triggered"}`))
	recOutage := httptest.NewRecorder()
	hOutage.ServeHTTP(recOutage, reqOutage)
	if recOutage.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on resolver outage, got %d", recOutage.Code)
	}
}

func TestHTTPIngestPlainPublisherAndConcurrency(t *testing.T) {
	t.Parallel()

	resolver, err := NewMemorySourceResolver(SourceRoute{
		EventSourceID:  "src_conc",
		BKTenantID:     "tenant-conc",
		Enabled:        true,
		Topic:          "linkd_conc",
		AllowAnonymous: true,
	})
	if err != nil {
		t.Fatalf("create resolver: %v", err)
	}
	pub := &plainPublisher{}
	svc, err := NewService(resolver, pub, Config{}, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	handler, err := NewHandler(svc)
	if err != nil {
		t.Fatalf("create handler: %v", err)
	}

	const workers = 20
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"fingerprint":"fp-%d","title":"Alert %d","severity":"warning","action":"triggered"}`, idx, idx)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/ingest/events", bytes.NewBufferString(body))
			req.Header.Set(HeaderEventSourceID, "src_conc")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Errorf("worker %d status=%d body=%s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()

	pub.mu.Lock()
	count := len(pub.records)
	pub.mu.Unlock()
	if count != workers {
		t.Fatalf("expected %d records, got %d", workers, count)
	}
}

func TestHTTPIngestMultiTenantSourceAndHintConflicts(t *testing.T) {
	t.Parallel()

	handler, pub := newTestHandler(t, []SourceRoute{
		{
			EventSourceID:  "src_shared",
			BKTenantID:     "",
			Enabled:        true,
			Topic:          "linkd_shared",
			AllowAnonymous: true,
		},
	}, Config{})

	// 缺少租户应返回 400。
	reqMissingTenant := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_shared/events", strings.NewReader(`{"title":"T","severity":"warning","action":"triggered"}`))
	recMissingTenant := httptest.NewRecorder()
	handler.ServeHTTP(recMissingTenant, reqMissingTenant)
	if recMissingTenant.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when tenant missing, got %d body=%s", recMissingTenant.Code, recMissingTenant.Body.String())
	}

	// 同批次跨租户应返回 400。
	reqCrossTenant := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_shared/events", strings.NewReader(`[
		{"bk_tenant_id":"t-1","title":"T1","severity":"warning","action":"triggered"},
		{"bk_tenant_id":"t-2","title":"T2","severity":"warning","action":"triggered"}
	]`))
	recCrossTenant := httptest.NewRecorder()
	handler.ServeHTTP(recCrossTenant, reqCrossTenant)
	if recCrossTenant.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on cross-tenant batch, got %d body=%s", recCrossTenant.Code, recCrossTenant.Body.String())
	}

	// 路径与请求体 event_source_id 冲突应返回 400。
	reqConflictSrc := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_shared/events", strings.NewReader(`{"event_source_id":"other_src","bk_tenant_id":"t-1","title":"T","severity":"warning","action":"triggered"}`))
	recConflictSrc := httptest.NewRecorder()
	handler.ServeHTTP(recConflictSrc, reqConflictSrc)
	if recConflictSrc.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on conflicting event_source_id, got %d body=%s", recConflictSrc.Code, recConflictSrc.Body.String())
	}

	// 通过 X-BK-Tenant-ID 头提供合法租户应成功。
	reqOK := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v2/event-sources/src_shared/events", strings.NewReader(`{"fingerprint":"fp-shared","title":"T","severity":"warning","action":"triggered"}`))
	reqOK.Header.Set(HeaderTenantID, "tenant-hdr")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusAccepted {
		t.Fatalf("expected 202 with header tenant, got %d body=%s", recOK.Code, recOK.Body.String())
	}
	msgs := pub.Messages()
	if len(msgs) != 1 || msgs[0].Key != "tenant-hdr:fp-shared" || msgs[0].Headers["bk_tenant_id"] != "tenant-hdr" {
		t.Fatalf("unexpected published message: %+v", msgs)
	}
}
