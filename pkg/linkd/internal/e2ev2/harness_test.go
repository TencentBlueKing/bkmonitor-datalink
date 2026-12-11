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
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	redis "github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"linkd/internal/cleaner"
	"linkd/internal/config"
	"linkd/internal/consume"
	controlplaneapi "linkd/internal/controlplane/api"
	"linkd/internal/domain"
	"linkd/internal/handle"
	handlestorage "linkd/internal/handle/storage"
	"linkd/internal/ingest"
	"linkd/internal/internaltoken"
	"linkd/internal/pipelinev2"
	"linkd/internal/policyv2"
	"linkd/internal/store"
	elasticsearchstore "linkd/internal/store/elasticsearch"
	"linkd/internal/store/memory"
)

//nolint:gosec // G101: 仅用于本包隔离端到端测试夹具，不包含任何真实凭据。
const (
	e2eAdminSecret    = "linkd-e2e-v2-admin-jwt-secret"
	e2eWorkerToken    = "linkd-e2e-v2-worker-token"
	e2eCallbackSecret = "linkd-e2e-v2-callback-secret"
	e2eSourceID       = "src_e2e_v2"
	e2eSourceToken    = "linkd-e2e-v2-source-token"
	e2eBizID          = int64(100)
)

// e2eClock 提供并发安全的可控虚拟时钟，支持跨 Engine、Policy、Orchestrator 与 Worker 确定性推进时间。
type e2eClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newE2EClock(t time.Time) *e2eClock {
	return &e2eClock{now: t.UTC()}
}

func (c *e2eClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *e2eClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

func (c *e2eClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	out := c.now
	c.mu.Unlock()
	return out
}

// handlerRoundTripper 在无网络内存模式下直接调用目标 http.Handler，避免绑定本机 TCP 端口。
type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	cloned := req.Clone(req.Context())
	if cloned.Body == nil {
		cloned.Body = http.NoBody
	}
	rt.handler.ServeHTTP(rec, cloned)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// headerCallbackVerifier 校验外部回调请求头中的共享密钥，确保回调端点鉴权生效。
type headerCallbackVerifier struct {
	secret string
}

func (v headerCallbackVerifier) Verify(r *http.Request, _ []byte) error {
	if r.Header.Get("X-Callback-Secret") != v.secret {
		return errors.New("invalid callback secret")
	}
	return nil
}

// staticCMDBRelationProvider 为 cmdb_dependency 收敛测试提供静态有向关联边查询。
type staticCMDBRelationProvider struct {
	edges []policyv2.CMDBRelationEdge
}

func (p staticCMDBRelationProvider) HasRelation(_ context.Context, _ string, edge policyv2.CMDBRelationEdge) (bool, error) {
	for _, candidate := range p.edges {
		if candidate == edge {
			return true, nil
		}
	}
	return false, nil
}

// recordingNotifier 记录 Handle 发出的全部通知消息，便于断言分派首发、提醒与升级通知。
type recordingNotifier struct {
	mu       sync.Mutex
	messages []handle.NotifyMessage
}

func (n *recordingNotifier) Send(_ context.Context, msg handle.NotifyMessage) error {
	n.mu.Lock()
	n.messages = append(n.messages, msg)
	n.mu.Unlock()
	return nil
}

func (n *recordingNotifier) Messages() []handle.NotifyMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]handle.NotifyMessage, len(n.messages))
	copy(out, n.messages)
	return out
}

// mockActionExecutorServer 模拟外部工单与自愈原子动作执行器 HTTP 接口：
// - 校验 Internal-Token JWT 与 X-Bk-Tenant-Id；
// - create_ticket 返回 accepted + 外部工单号；
// - start_heal 首次返回 rejected 触发自动重试，第二次返回 succeeded。
type mockActionExecutorServer struct {
	tokens *internaltoken.Toolkit

	mu         sync.Mutex
	requests   []handle.ActionExecuteRequest
	ticketSeq  atomic.Int64
	healCalls  map[string]int
	healSeq    atomic.Int64
	lastTenant string
}

func newMockActionExecutorServer(tokens *internaltoken.Toolkit) *mockActionExecutorServer {
	return &mockActionExecutorServer{
		tokens:    tokens,
		healCalls: make(map[string]int),
	}
}

func (s *mockActionExecutorServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.tokens != nil {
		if _, err := s.tokens.VerifyHeader(r.Header); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	tenantHeader := strings.TrimSpace(r.Header.Get("X-Bk-Tenant-Id"))
	if tenantHeader == "" {
		http.Error(w, "missing tenant header", http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var req handle.ActionExecuteRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.lastTenant = tenantHeader
	s.mu.Unlock()

	var resp handle.ActionExecuteResponse
	switch req.Capability {
	case handle.CapabilityCreateTicket:
		seq := s.ticketSeq.Add(1)
		ticketID := fmt.Sprintf("TKT-E2E-%04d", seq)
		resp = handle.ActionExecuteResponse{
			Outcome: handle.OutcomeAccepted,
			ExternalRef: &handle.ExternalTaskRef{
				Provider:    "itsm",
				ExternalID:  ticketID,
				ExternalURL: "https://itsm.example.local/ticket/" + ticketID,
				Status:      "running",
			},
		}
	case handle.CapabilityStartHeal:
		s.mu.Lock()
		s.healCalls[req.StepID]++
		attempt := s.healCalls[req.StepID]
		s.mu.Unlock()
		if attempt == 1 {
			resp = handle.ActionExecuteResponse{
				Outcome:   handle.OutcomeRejected,
				ErrorCode: "HEAL_TEMP_BUSY",
				Reason:    "simulated first heal attempt failure",
			}
		} else {
			seq := s.healSeq.Add(1)
			healID := fmt.Sprintf("HEAL-E2E-%04d", seq)
			resp = handle.ActionExecuteResponse{
				Outcome: handle.OutcomeSucceeded,
				ExternalRef: &handle.ExternalTaskRef{
					Provider:   "bkjob",
					ExternalID: healID,
					Status:     "succeeded",
				},
				AnalysisResult: map[string]any{"restarted": true},
			}
		}
	default:
		resp = handle.ActionExecuteResponse{
			Outcome: handle.OutcomeRejected,
			Reason:  "unsupported capability: " + string(req.Capability),
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *mockActionExecutorServer) Requests() []handle.ActionExecuteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]handle.ActionExecuteRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

// e2eEnv 封装内存模式与真实四库模式共享的全部运行组件与辅助动作。
type e2eEnv struct {
	t            *testing.T
	realMode     bool
	tenantID     string
	indexPrefix  string
	kafkaTopic   string
	redisStream  string
	redisPrefix  string
	clock        *e2eClock
	adminTokens  *internaltoken.Toolkit
	httpClient   *http.Client
	baseURL      string
	esURL        string
	esHTTPClient *http.Client

	repo            pipelinev2.Store
	policyService   *policyv2.Service
	engine          *pipelinev2.Engine
	handleStore     handlestorage.Store
	orchestrator    *handle.Orchestrator
	reminderWorker  *handle.ReminderWorker
	upgradeWorker   *handle.UpgradeWorker
	healingWorker   *handle.HealingWorker
	notifier        *recordingNotifier
	mockExecutor    *mockActionExecutorServer
	cleanerMapper   *cleaner.Mapper
	memPublisher    *ingest.MemoryPublisher
	memPublishedIdx int
	memEmitter      *pipelinev2.MemoryTriggerEmitter
	memEmittedIdx   int
	kafkaBrokers    []string
	kafkaConsumer   *kgo.Client
	streamConsumer  *handle.StreamConsumer
	redisClient     *redis.Client
	mysqlDSN        string
	mysqlSQLDB      *sql.DB
}

func newInMemoryEnv(t *testing.T) *e2eEnv {
	t.Helper()

	baseTime := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	clock := newE2EClock(baseTime)
	tenantID := "t_e2e_mem"

	adminTokens, err := internaltoken.New(e2eAdminSecret, nil)
	if err != nil {
		t.Fatalf("internaltoken.New: %v", err)
	}

	repo := memory.New()
	polStore := policyv2.NewMemoryStore()
	windows := pipelinev2.NewMemoryWindowState()
	memEmitter := pipelinev2.NewMemoryTriggerEmitter()
	handleStore := handlestorage.NewMemoryStore()
	memPublisher := ingest.NewMemoryPublisher()

	env := &e2eEnv{
		t:            t,
		realMode:     false,
		tenantID:     tenantID,
		kafkaTopic:   "linkd_e2e_mem_events",
		clock:        clock,
		adminTokens:  adminTokens,
		repo:         repo,
		handleStore:  handleStore,
		memPublisher: memPublisher,
		memEmitter:   memEmitter,
	}

	env.wireCommonComponents(t, polStore, windows, memEmitter, memPublisher, handle.NewMemoryLeaseManager(clock.Now), false)
	return env
}

type realDBConfig struct {
	esURL        string
	kafkaBrokers []string
	redisAddr    string
	redisDB      int
	mysqlDSN     string
}

func loadRealDBConfig(t *testing.T) (realDBConfig, bool) {
	t.Helper()
	flag := strings.TrimSpace(os.Getenv("LINKD_E2E_V2_REAL"))
	esURL := strings.TrimSpace(os.Getenv("LINKD_TEST_ELASTICSEARCH_URL"))
	kafkaRaw := strings.TrimSpace(os.Getenv("LINKD_TEST_KAFKA_BROKERS"))
	redisAddr := strings.TrimSpace(os.Getenv("LINKD_TEST_REDIS_ADDR"))
	redisDBRaw := strings.TrimSpace(os.Getenv("LINKD_TEST_REDIS_DB"))
	mysqlDSN := strings.TrimSpace(os.Getenv("LINKD_HANDLE_MYSQL_DSN"))

	allFour := esURL != "" && kafkaRaw != "" && redisAddr != "" && mysqlDSN != ""
	if flag != "1" && !allFour {
		return realDBConfig{}, false
	}

	if esURL == "" {
		esURL = "http://127.0.0.1:19200"
	}
	if kafkaRaw == "" {
		kafkaRaw = "127.0.0.1:19092"
	}
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6379"
	}
	redisDB := 15
	if redisDBRaw != "" {
		parsed, err := strconv.Atoi(redisDBRaw)
		if err != nil {
			t.Fatalf("invalid LINKD_TEST_REDIS_DB=%q: %v", redisDBRaw, err)
		}
		redisDB = parsed
	}
	if redisDB == 0 || redisDB == 13 || redisDB == 14 {
		t.Fatalf("refusing to run real E2E against protected Redis DB %d (must use db 15)", redisDB)
	}
	if mysqlDSN == "" {
		mysqlDSN = "root:@tcp(127.0.0.1:3306)/linkd_v2_test?charset=utf8mb4&parseTime=true&loc=UTC"
	}

	parts := strings.Split(kafkaRaw, ",")
	brokers := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			brokers = append(brokers, trimmed)
		}
	}
	return realDBConfig{
		esURL:        strings.TrimSuffix(esURL, "/"),
		kafkaBrokers: brokers,
		redisAddr:    redisAddr,
		redisDB:      redisDB,
		mysqlDSN:     mysqlDSN,
	}, true
}

func newRealDatabasesEnv(t *testing.T, cfg realDBConfig) *e2eEnv {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nanos := strconv.FormatInt(time.Now().UTC().UnixNano(), 10)
	baseTime := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	clock := newE2EClock(baseTime)

	tenantID := "e2e_" + nanos
	indexPrefix := "linkd-e2e-" + nanos
	kafkaTopic := "linkd-e2e-" + nanos
	redisPrefix := "linkd:e2e:" + nanos
	redisStream := "linkd:handle:triggers:e2e:" + nanos
	leasePrefix := "linkd:handle:lease:e2e:" + nanos

	adminTokens, err := internaltoken.New(e2eAdminSecret, nil)
	if err != nil {
		t.Fatalf("internaltoken.New: %v", err)
	}

	// 1. Elasticsearch 8.x: Event/Alert v4 存储 + Policy v2 存储（独立索引前缀）
	esTransport, err := elasticsearchstore.NewHTTPTransport(elasticsearchstore.HTTPTransportConfig{
		Addresses:             []string{cfg.esURL},
		Timeout:               15 * time.Second,
		MaxConnectionsPerHost: 8,
	})
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	t.Cleanup(esTransport.Close)

	router, err := elasticsearchstore.NewStaticRouter(indexPrefix)
	if err != nil {
		t.Fatalf("NewStaticRouter: %v", err)
	}
	esRepo, err := elasticsearchstore.New(esTransport, router, elasticsearchstore.DefaultConfig())
	if err != nil {
		t.Fatalf("elasticsearchstore.New: %v", err)
	}
	schema := router.SchemaConfig()
	if err := esRepo.EnsureSchema(ctx, schema); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	for _, spec := range schema.Templates() {
		if err := esRepo.EnsureIndex(ctx, spec.Name, spec.Entity); err != nil {
			t.Fatalf("EnsureIndex(%s): %v", spec.Name, err)
		}
	}

	polESStore, err := policyv2.OpenESStore(ctx, policyv2.ESStoreConfig{
		Addresses:        []string{cfg.esURL},
		IndexPrefix:      indexPrefix,
		Timeout:          15 * time.Second,
		NumberOfShards:   1,
		NumberOfReplicas: 0,
	})
	if err != nil {
		t.Fatalf("policyv2.OpenESStore: %v", err)
	}
	t.Cleanup(func() { _ = polESStore.Close() })

	esHTTPClient := &http.Client{Timeout: 15 * time.Second}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		// 清理本次测试创建的全部 ES 索引与索引模板。
		deletePaths := []string{
			"/" + indexPrefix + "-*",
			"/_index_template/" + indexPrefix + "-events",
			"/_index_template/" + indexPrefix + "-alerts",
			"/_index_template/" + indexPrefix + "-alert-logs",
			"/_index_template/" + indexPrefix + "-policies-v2-template",
		}
		for _, p := range deletePaths {
			req, reqErr := http.NewRequestWithContext(cleanupCtx, http.MethodDelete, cfg.esURL+p, nil)
			if reqErr == nil {
				if resp, doErr := esHTTPClient.Do(req); doErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
		}
	})

	// 2. Redis 8.x (db 15): 滑窗/选主 + Handle Trigger Stream + 分布式 Lease
	redisClient := redis.NewClient(&redis.Options{
		Addr:        cfg.redisAddr,
		DB:          cfg.redisDB,
		DialTimeout: 5 * time.Second,
		ReadTimeout: 5 * time.Second,
	})
	if err := redisClient.Ping(ctx).Err(); err != nil {
		_ = redisClient.Close()
		t.Fatalf("redis ping %s db=%d: %v", cfg.redisAddr, cfg.redisDB, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		cleanupRedisPattern(cleanupCtx, redisClient, redisPrefix+"*")
		cleanupRedisPattern(cleanupCtx, redisClient, leasePrefix+"*")
		_ = redisClient.Del(cleanupCtx, redisStream).Err()
		_ = redisClient.Close()
	})

	redisWindows, err := pipelinev2.NewRedisWindowState(redisClient, redisPrefix)
	if err != nil {
		t.Fatalf("NewRedisWindowState: %v", err)
	}
	redisEmitter, err := pipelinev2.NewRedisStreamTriggerEmitter(redisClient, redisStream, 1000)
	if err != nil {
		t.Fatalf("NewRedisStreamTriggerEmitter: %v", err)
	}
	redisLeases, err := handle.NewRedisLeaseManager(redisClient, leasePrefix)
	if err != nil {
		t.Fatalf("NewRedisLeaseManager: %v", err)
	}

	// 3. MySQL 9.5.0: Handle 持久化（AutoMigrate 全部 7 张表）
	mysqlStore, err := handlestorage.OpenMySQL(ctx, cfg.mysqlDSN, handlestorage.MySQLOptions{
		MaxOpenConns: 8,
		MaxIdleConns: 4,
	})
	if err != nil {
		t.Fatalf("handlestorage.OpenMySQL: %v", err)
	}
	mysqlSQLDB, err := sql.Open("mysql", cfg.mysqlDSN)
	if err != nil {
		_ = mysqlStore.Close()
		t.Fatalf("sql.Open mysql: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		cleanupHandleMySQLTenant(cleanupCtx, mysqlSQLDB, tenantID)
		_ = mysqlSQLDB.Close()
		_ = mysqlStore.Close()
	})

	// 4. Kafka 3.9.1: 真实 KafkaPublisher + franz-go Consumer（独立 topic，开启自动建 topic 并在结束时删除清理）
	kafkaPublisher, err := ingest.NewKafkaPublisher(ingest.KafkaPublisherConfig{
		Brokers:                cfg.kafkaBrokers,
		ClientID:               "linkd-e2e-pub-" + nanos,
		AllowAutoTopicCreation: true,
	})
	if err != nil {
		t.Fatalf("NewKafkaPublisher: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = kafkaPublisher.Close(closeCtx)
	})

	kafkaConsumer, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.kafkaBrokers...),
		kgo.ClientID("linkd-e2e-sub-"+nanos),
		kgo.ConsumeTopics(kafkaTopic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		t.Fatalf("kgo.NewClient consumer: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		delReq := kmsg.NewPtrDeleteTopicsRequest()
		delReq.TopicNames = []string{kafkaTopic}
		delReq.TimeoutMillis = 5000
		_, _ = delReq.RequestWith(cleanupCtx, kafkaConsumer)
		kafkaConsumer.Close()
	})

	env := &e2eEnv{
		t:             t,
		realMode:      true,
		tenantID:      tenantID,
		indexPrefix:   indexPrefix,
		kafkaTopic:    kafkaTopic,
		redisStream:   redisStream,
		redisPrefix:   redisPrefix,
		clock:         clock,
		adminTokens:   adminTokens,
		esURL:         cfg.esURL,
		esHTTPClient:  esHTTPClient,
		repo:          esRepo,
		handleStore:   mysqlStore,
		kafkaBrokers:  cfg.kafkaBrokers,
		kafkaConsumer: kafkaConsumer,
		redisClient:   redisClient,
		mysqlDSN:      cfg.mysqlDSN,
		mysqlSQLDB:    mysqlSQLDB,
	}

	env.wireCommonComponents(t, polESStore, redisWindows, redisEmitter, kafkaPublisher, redisLeases, true)

	// 5. 真实 Redis Stream 消费者接入 Handle Orchestrator
	streamConsumer, err := handle.NewStreamConsumer(
		redisClient,
		config.HandleQueueConfig{
			Stream:                redisStream,
			Group:                 "e2e-group-" + nanos,
			ConsumerPrefix:        "e2e-worker",
			BatchSize:             32,
			Concurrency:           2,
			ReadBlockMilliseconds: 300,
			ClaimMinIdleSeconds:   60,
		},
		"1",
		env.orchestrator.HandleTrigger,
		nil,
	)
	if err != nil {
		t.Fatalf("NewStreamConsumer: %v", err)
	}
	if err := streamConsumer.EnsureGroup(ctx); err != nil {
		t.Fatalf("streamConsumer.EnsureGroup: %v", err)
	}
	env.streamConsumer = streamConsumer

	return env
}

func (e *e2eEnv) wireCommonComponents(
	t *testing.T,
	polStore policyv2.DocumentStore,
	windows pipelinev2.WindowState,
	emitter pipelinev2.TriggerEmitter,
	publisher ingest.Publisher,
	leases handle.LeaseManager,
	useRealTCP bool,
) {
	t.Helper()

	// 共享 CMDB 实例、CMDB 有向关联与共享日历
	cmdbLookup := &policyv2.StaticCMDBLookup{
		Instances: []policyv2.CMDBInstance{
			{
				ModelID:    "host",
				InstanceID: "host-101",
				EntityUID:  "host:host-101",
				Attributes: map[string]any{
					"ip":            "10.10.1.101",
					"model_id":      "host",
					"model_inst_id": "host-101",
					"model_name":    "LinuxHost",
					"owner":         "sre-payment",
				},
			},
		},
	}
	cmdbRelations := staticCMDBRelationProvider{
		edges: []policyv2.CMDBRelationEdge{
			{
				PrimaryModel:      "host",
				PrimaryInstanceID: "host-101",
				AsstID:            "run",
				TargetModel:       "app_service",
				TargetInstanceID:  "svc-201",
			},
		},
	}
	// 2026-12-10 在 workdays 日历内（包含）；2026-12-25 不在（假期）
	calendars := &policyv2.StaticCalendarProvider{
		Snapshots: map[string]policyv2.CalendarSnapshot{
			"workdays": {
				Ref:            "workdays",
				Revision:       "v1",
				CoveredFrom:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				CoveredThrough: time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
				Intervals: []policyv2.CalendarInterval{
					{
						Start: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
						End:   time.Date(2026, 12, 11, 23, 59, 59, 0, time.UTC),
					},
				},
			},
		},
	}

	// 1. Policy v2 Service + PreviewService + Handler
	polSvc := policyv2.NewService(polStore)
	polSvc.WithClock(e.clock.Now)
	previewSvc := policyv2.NewPreviewService(policyv2.PreviewDeps{
		Service:       polSvc,
		Calendars:     calendars,
		CMDB:          cmdbLookup,
		CMDBRelations: cmdbRelations,
	})
	polHandler := policyv2.NewHandler(polSvc, previewSvc)

	// 2. Pipeline v2 Engine
	eng, err := pipelinev2.NewEngine(pipelinev2.Dependencies{
		Store:         e.repo,
		Catalog:       polSvc,
		Windows:       windows,
		Emitter:       emitter,
		CMDB:          cmdbLookup,
		CMDBRelations: cmdbRelations,
		Calendars:     calendars,
		Clock:         e.clock.Now,
	})
	if err != nil {
		t.Fatalf("pipelinev2.NewEngine: %v", err)
	}

	// 3. Cleaner Mapper（与 Ingest 路由严格对齐）
	srcCfg := config.EventSource{
		EventSourceID:   e2eSourceID,
		RelatedTenantID: e.tenantID,
		Enabled:         true,
		Storage: config.EventSourceStorageConfig{
			Type: config.StorageTypeKafka,
			Kafka: config.KafkaStorageConfig{
				Brokers:       []string{"127.0.0.1:19092"},
				Topic:         e.kafkaTopic,
				ConsumerGroup: "linkd-e2e-cleaner",
			},
		},
		Cleaner: config.CleanerConfig{
			Type: config.CleanerTypeStandard,
		},
	}
	mapper, err := cleaner.NewMapper(srcCfg, config.DefaultSeverityConfig())
	if err != nil {
		t.Fatalf("cleaner.NewMapper: %v", err)
	}

	// 4. Ingest Service + Handler
	resolver, err := ingest.NewMemorySourceResolver(ingest.SourceRoute{
		EventSourceID: e2eSourceID,
		BKTenantID:    e.tenantID,
		Enabled:       true,
		Topic:         e.kafkaTopic,
		Token:         e2eSourceToken,
	})
	if err != nil {
		t.Fatalf("NewMemorySourceResolver: %v", err)
	}
	ingestSvc, err := ingest.NewService(resolver, publisher, ingest.Config{}, nil)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	ingestHandler, err := ingest.NewHandler(ingestSvc)
	if err != nil {
		t.Fatalf("ingest.NewHandler: %v", err)
	}

	// 5. Mock ActionExecutor HTTP（内存模式走 handlerRoundTripper，真实模式走 httptest.NewServer）
	mockExec := newMockActionExecutorServer(e.adminTokens)
	execEndpoint := "http://action-executor.local/v1/execute"
	execHTTPClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: handlerRoundTripper{handler: mockExec},
	}
	if useRealTCP {
		execSrv := httptest.NewServer(mockExec)
		t.Cleanup(execSrv.Close)
		execEndpoint = execSrv.URL + "/v1/execute"
		execHTTPClient = execSrv.Client()
	}
	actionExecutor, err := handle.NewHTTPActionExecutor(config.HandleActionExecutorConfig{
		Provider:         "kac",
		Endpoint:         execEndpoint,
		TimeoutSeconds:   5,
		MaxResponseBytes: 1 << 20,
		JWT: config.JWTConfig{
			SecretKey: e2eAdminSecret,
			Username:  "handle-worker",
		},
	}, execHTTPClient)
	if err != nil {
		t.Fatalf("NewHTTPActionExecutor: %v", err)
	}

	// 6. Handle Orchestrator + Workers + HTTPHandler
	notifier := &recordingNotifier{}
	alertAdapter := pipelinev2.NewAlertStoreAdapter(e.repo)
	handleEval := pipelinev2.NewHandlePolicyEvaluator(polSvc, nil, calendars)
	orch, err := handle.NewOrchestrator(handle.OrchestratorDependencies{
		Store:              e.handleStore,
		Alerts:             alertAdapter,
		Updater:            alertAdapter,
		Evaluator:          handleEval,
		Closer:             eng,
		Executor:           actionExecutor,
		Notifier:           notifier,
		Leases:             leases,
		OwnershipMode:      handle.OwnershipModeLinkdOnly,
		Now:                e.clock.Now,
		LeaseTTL:           30 * time.Second,
		TicketPollInterval: 30 * time.Second,
		HealPollInterval:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("handle.NewOrchestrator: %v", err)
	}
	handleHandler, err := handle.NewHTTPHandler(orch, handle.HTTPHandlerOptions{
		InternalTokens:   e.adminTokens,
		CallbackVerifier: headerCallbackVerifier{secret: e2eCallbackSecret},
	})
	if err != nil {
		t.Fatalf("handle.NewHTTPHandler: %v", err)
	}

	// 7. 完整 Control Plane API Server
	cpAPI := &controlplaneapi.API{
		Config: config.DispatchConfig{
			JWT:         config.JWTConfig{SecretKey: e2eAdminSecret, Username: "admin"},
			WorkerToken: e2eWorkerToken,
		},
		PolicyV2Handler: polHandler,
		IngestHandler:   ingestHandler,
		HandleHandler:   handleHandler,
		Repository:      e.repo,
		V2Store:         e.repo,
	}
	cpHandler := cpAPI.Handler()
	if useRealTCP {
		cpSrv := httptest.NewServer(cpHandler)
		t.Cleanup(cpSrv.Close)
		e.baseURL = cpSrv.URL
		e.httpClient = cpSrv.Client()
	} else {
		e.baseURL = "http://controlplane.local"
		e.httpClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: handlerRoundTripper{handler: cpHandler},
		}
	}

	e.policyService = polSvc
	e.engine = eng
	e.orchestrator = orch
	e.reminderWorker = handle.NewReminderWorker(orch, time.Second, 64)
	e.upgradeWorker = handle.NewUpgradeWorker(orch, time.Second, 64)
	e.healingWorker = handle.NewHealingWorker(orch, time.Second, 64)
	e.notifier = notifier
	e.mockExecutor = mockExec
	e.cleanerMapper = mapper
}

func (e *e2eEnv) adminAuthHeader() string {
	e.t.Helper()
	val, err := e.adminTokens.Sign("e2e-admin")
	if err != nil {
		e.t.Fatalf("sign admin jwt: %v", err)
	}
	return val
}

// refreshES 在真实 ES 模式下触发本次测试索引的强制刷新，保证后续 _search 立即可见。
func (e *e2eEnv) refreshES() {
	e.t.Helper()
	if !e.realMode {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.esURL+"/"+e.indexPrefix+"-*/_refresh", nil)
	if err != nil {
		e.t.Fatalf("build es refresh request: %v", err)
	}
	resp, err := e.esHTTPClient.Do(req)
	if err != nil {
		e.t.Fatalf("es refresh failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("es refresh status = %d", resp.StatusCode)
	}
}

func (e *e2eEnv) doJSON(method, path string, headers map[string]string, payload any) (int, []byte) {
	e.t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			e.t.Fatalf("marshal request %s %s: %v", method, path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, e.baseURL+path, bodyReader)
	if err != nil {
		e.t.Fatalf("build request %s %s: %v", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("http %s %s failed: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp.StatusCode, rawResp
}

func (e *e2eEnv) putPolicyHTTP(t *testing.T, pol policyv2.Policy, updatedAt time.Time, bindings ...policyv2.FieldBinding) policyv2.Release {
	t.Helper()
	var digest string
	if len(bindings) > 0 {
		digest = policyv2.ComputeBindingsDigest(bindings)
	}
	req := policyv2.PublishRequest{
		SchemaVersion:   policyv2.SchemaVersion,
		TenantID:        e.tenantID,
		Kind:            pol.Kind,
		ID:              pol.Metadata.ID,
		ExpectedVersion: 0,
		OperationID:     fmt.Sprintf("e2e-pub-%s-%d", pol.Metadata.ID, updatedAt.UnixNano()),
		Spec: policyv2.PublishSpec{
			Policy:         pol,
			UpdatedAt:      updatedAt,
			FieldBindings:  bindings,
			BindingsDigest: digest,
		},
	}
	path := fmt.Sprintf("/api/v2/policies/%s/%s", url.PathEscape(string(pol.Kind)), url.PathEscape(pol.Metadata.ID))
	status, body := e.doJSON(http.MethodPut, path, map[string]string{
		internaltoken.HeaderName: e.adminAuthHeader(),
	}, req)
	if status != http.StatusOK {
		t.Fatalf("PUT %s status=%d body=%s", path, status, string(body))
	}
	var rel policyv2.Release
	if err := json.Unmarshal(body, &rel); err != nil {
		t.Fatalf("decode publish release: %v body=%s", err, string(body))
	}
	return rel
}

// ingestAndConsumeOne 通过 REST Ingest 上报 1 条事件，再从 Kafka（或 MemoryPublisher）消费并经 Cleaner 映射为 domain.Event。
func (e *e2eEnv) ingestAndConsumeOne(eventPayload map[string]any) (domain.Event, []byte) {
	e.t.Helper()
	path := fmt.Sprintf("/api/v2/event-sources/%s/events", e2eSourceID)
	status, respBody := e.doJSON(http.MethodPost, path, map[string]string{
		"Authorization": "Bearer " + e2eSourceToken,
	}, eventPayload)
	if status != http.StatusAccepted {
		e.t.Fatalf("POST %s status=%d body=%s", path, status, string(respBody))
	}

	var msg consume.Message
	if e.realMode {
		pollCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var record *kgo.Record
		for record == nil {
			fetches := e.kafkaConsumer.PollFetches(pollCtx)
			if errs := fetches.Errors(); len(errs) > 0 {
				e.t.Fatalf("kafka poll error: %+v", errs)
			}
			fetches.EachRecord(func(r *kgo.Record) {
				if record == nil {
					record = r
				}
			})
			if record == nil && pollCtx.Err() != nil {
				e.t.Fatalf("timeout waiting for kafka record on topic %q", e.kafkaTopic)
			}
		}
		headers := make(map[string][]byte, len(record.Headers))
		for _, h := range record.Headers {
			headers[h.Key] = append([]byte(nil), h.Value...)
		}
		msg = consume.Message{
			ID:         fmt.Sprintf("%s:%d:%d", record.Topic, record.Partition, record.Offset),
			TenantID:   e.tenantID,
			EnqueuedAt: e.clock.Now(),
			Body:       append([]byte(nil), record.Value...),
			Headers:    headers,
		}
	} else {
		recs := e.memPublisher.Messages()
		if len(recs) <= e.memPublishedIdx {
			e.t.Fatalf("expected new published record, got total=%d idx=%d", len(recs), e.memPublishedIdx)
		}
		rec := recs[e.memPublishedIdx]
		e.memPublishedIdx++
		headers := make(map[string][]byte, len(rec.Headers))
		for k, v := range rec.Headers {
			headers[k] = []byte(v)
		}
		msg = consume.Message{
			ID:         fmt.Sprintf("%s:0:%d", rec.Topic, e.memPublishedIdx),
			TenantID:   e.tenantID,
			EnqueuedAt: e.clock.Now(),
			Body:       append([]byte(nil), rec.Payload...),
			Headers:    headers,
		}
	}

	ev, err := e.cleanerMapper.MapMessage(context.Background(), msg)
	if err != nil {
		e.t.Fatalf("cleaner.Mapper.MapMessage failed: %v", err)
	}
	return ev, respBody
}

// ingestAndProcess 执行 REST Ingest -> Kafka -> Cleaner -> Pipeline v2 Engine，并在真实模式下刷新 ES。
func (e *e2eEnv) ingestAndProcess(eventPayload map[string]any) (domain.Event, pipelinev2.ProcessResult) {
	e.t.Helper()
	ev, _ := e.ingestAndConsumeOne(eventPayload)
	res, err := e.engine.ProcessEvent(context.Background(), ev)
	if err != nil {
		e.t.Fatalf("engine.ProcessEvent(%s) failed: %v", ev.EventID, err)
	}
	e.refreshES()
	return ev, res
}

// drainHandleTriggers 消费截至当前发射的全部 Handle Trigger（真实模式走 Redis Stream Consumer，内存模式直调 Orchestrator）。
func (e *e2eEnv) drainHandleTriggers() int {
	e.t.Helper()
	if e.realMode {
		total := 0
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			n, err := e.streamConsumer.ConsumeOnce(ctx)
			cancel()
			if err != nil {
				e.t.Fatalf("streamConsumer.ConsumeOnce failed: %v", err)
			}
			total += n
			if n == 0 {
				break
			}
		}
		e.refreshES()
		return total
	}

	triggers := e.memEmitter.Triggers()
	count := 0
	for e.memEmittedIdx < len(triggers) {
		trig := triggers[e.memEmittedIdx]
		e.memEmittedIdx++
		if _, err := e.orchestrator.HandleTrigger(context.Background(), trig); err != nil {
			e.t.Fatalf("orchestrator.HandleTrigger(%s) failed: %v", trig.ActionID, err)
		}
		count++
	}
	return count
}

func (e *e2eEnv) searchEventsHTTP(q store.EventSearchV2Query) store.EventSearchV2Result {
	e.t.Helper()
	e.refreshES()
	status, body := e.doJSON(http.MethodPost, "/api/v2/events/search", map[string]string{
		internaltoken.HeaderName: e.adminAuthHeader(),
	}, q)
	if status != http.StatusOK {
		e.t.Fatalf("POST /api/v2/events/search status=%d body=%s", status, string(body))
	}
	var out store.EventSearchV2Result
	if err := json.Unmarshal(body, &out); err != nil {
		e.t.Fatalf("decode events search response: %v body=%s", err, string(body))
	}
	return out
}

func (e *e2eEnv) searchAlertsHTTP(q store.AlertSearchV2Query) store.AlertSearchV2Result {
	e.t.Helper()
	e.refreshES()
	status, body := e.doJSON(http.MethodPost, "/api/v2/alerts/search", map[string]string{
		internaltoken.HeaderName: e.adminAuthHeader(),
	}, q)
	if status != http.StatusOK {
		e.t.Fatalf("POST /api/v2/alerts/search status=%d body=%s", status, string(body))
	}
	var out store.AlertSearchV2Result
	if err := json.Unmarshal(body, &out); err != nil {
		e.t.Fatalf("decode alerts search response: %v body=%s", err, string(body))
	}
	return out
}

func cleanupRedisPattern(ctx context.Context, client *redis.Client, pattern string) {
	var cursor uint64
	for {
		keys, next, err := client.Scan(ctx, cursor, pattern, 200).Result()
		if err != nil {
			return
		}
		if len(keys) > 0 {
			_ = client.Del(ctx, keys...).Err()
		}
		cursor = next
		if cursor == 0 {
			return
		}
	}
}

func cleanupHandleMySQLTenant(ctx context.Context, db *sql.DB, tenantID string) {
	tables := []string{
		"handle_execute_owners",
		"handle_execute_decisions",
		"handle_step_executions",
		"handle_reminders",
		"handle_upgrades",
		"handle_notifications",
		"handle_operation_receipts",
	}
	for _, tbl := range tables {
		_, _ = db.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE bk_tenant_id = ?", tenantID) //nolint:gosec // G202: 表名来自代码内固定白名单常量。
	}
}
