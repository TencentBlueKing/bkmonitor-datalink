// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
)

type fakeBackend struct {
	mu        sync.Mutex
	routes    map[uint]MetricRoute
	routesErr error
	routeLoad int
	applyErr  error
	applied   map[uint][]ReportRecord
	resets    int
	appliedC  chan struct{}
}

func (f *fakeBackend) ResetCache() {
	f.mu.Lock()
	f.resets++
	f.mu.Unlock()
}

func (f *fakeBackend) LoadMetricRoutes(context.Context) (map[uint]MetricRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routeLoad++
	if f.routesErr != nil {
		return nil, f.routesErr
	}
	out := make(map[uint]MetricRoute, len(f.routes))
	for k, v := range f.routes {
		out[k] = v
	}
	return out, nil
}

func (f *fakeBackend) Apply(_ context.Context, groupID uint, records []ReportRecord, _ time.Time) (ApplyStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appliedC != nil {
		select {
		case f.appliedC <- struct{}{}:
		default:
		}
	}
	if f.applyErr != nil {
		return ApplyStats{}, f.applyErr
	}
	if f.applied == nil {
		f.applied = make(map[uint][]ReportRecord)
	}
	f.applied[groupID] = append(f.applied[groupID], records...)
	return ApplyStats{Applied: len(records)}, nil
}

type fakeSession struct {
	ctx    context.Context
	mu     sync.Mutex
	marked []*sarama.ConsumerMessage
}

func (s *fakeSession) Claims() map[string][]int32               { return nil }
func (s *fakeSession) MemberID() string                         { return "m1" }
func (s *fakeSession) GenerationID() int32                      { return 1 }
func (s *fakeSession) MarkOffset(string, int32, int64, string)  {}
func (s *fakeSession) Commit()                                  {}
func (s *fakeSession) ResetOffset(string, int32, int64, string) {}
func (s *fakeSession) Context() context.Context                 { return s.ctx }
func (s *fakeSession) MarkMessage(msg *sarama.ConsumerMessage, _ string) {
	s.mu.Lock()
	s.marked = append(s.marked, msg)
	s.mu.Unlock()
}

func TestConsumerHandlerCommitsOnlyAfterApplySuccess(t *testing.T) {
	payload := `[{"dataid":1002,"__scope_type":"APM","__scope":"checkout-http","__name":"cpu","__metric":"cpu","__original_type":"gauge","__type":"gauge","__unit":"1"}]`
	backend := &fakeBackend{
		routes: map[uint]MetricRoute{
			1002: {GroupID: 9, BizID: 2, TenantID: "tenant-a", Enabled: true},
		},
		appliedC: make(chan struct{}, 2),
	}
	opts := DefaultOptions()
	opts.BatchSize = 1
	opts.BatchWait = time.Hour

	sessCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{ctx: sessCtx}

	h := &consumerHandler{
		dataID:  "1000",
		opts:    opts,
		backend: backend,
		routes:  &routeCache{},
		now:     time.Now,
	}
	if err := h.Setup(sess); err != nil {
		t.Fatal(err)
	}
	h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 10, Value: []byte(payload)}
	<-backend.appliedC
	if err := h.Cleanup(sess); err != nil {
		t.Fatalf("Cleanup error: %v", err)
	}
	if backend.resets != 1 || len(backend.applied[9]) != 1 {
		t.Fatalf("resets=%d applied=%d", backend.resets, len(backend.applied[9]))
	}
	if len(sess.marked) != 1 || sess.marked[0].Offset != 10 {
		t.Fatalf("marked=%v", sess.marked)
	}

	// Failure must not mark offset.
	backend.applyErr = errors.New("db down")
	sess2 := &fakeSession{ctx: sessCtx}
	if err := h.Setup(sess2); err != nil {
		t.Fatal(err)
	}
	h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 11, Value: []byte(payload)}
	<-backend.appliedC
	if err := h.Cleanup(sess2); err == nil {
		t.Fatal("expected Apply error from Cleanup")
	}
	if len(sess2.marked) != 0 {
		t.Fatalf("failed batch should not mark offset, got %d", len(sess2.marked))
	}
}

func TestBuildConsulPath(t *testing.T) {
	cases := []struct {
		prefix string
		key    string
		want   string
	}{
		{"bk_monitorv3", "", "bk_monitorv3/metricmetadata/kafka"},
		{"/bk_monitorv3/", "metricmetadata/kafka", "bk_monitorv3/metricmetadata/kafka"},
		{"bk_monitorv3", "custom/kafka", "bk_monitorv3/custom/kafka"},
		{"bk_monitorv3", "/other_prefix/custom/kafka", "other_prefix/custom/kafka"},
		{"", "metricmetadata/kafka", "metricmetadata/kafka"},
	}
	for _, tc := range cases {
		if got := buildConsulPath(tc.prefix, tc.key); got != tc.want {
			t.Fatalf("buildConsulPath(%q, %q) = %q, want %q", tc.prefix, tc.key, got, tc.want)
		}
	}
}

func TestRunCanceledBeforeConnecting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := Run(ctx, 12345); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
}

func TestRunStandalone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunStandalone(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunStandalone() error = %v, want context.Canceled", err)
	}
}

func TestRouteCacheStaleFallback(t *testing.T) {
	backend := &fakeBackend{
		routes: map[uint]MetricRoute{
			1002: {GroupID: 9, Enabled: true},
		},
	}
	rc := &routeCache{}
	t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	if err := rc.ensureFresh(context.Background(), backend, 5*time.Minute, t0); err != nil {
		t.Fatalf("initial load failed: %v", err)
	}

	// Simulate transient DB error on refresh: must keep stale routes and not hammer DB immediately.
	backend.routesErr = errors.New("db hiccup")
	if err := rc.ensureFresh(context.Background(), backend, 5*time.Minute, t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("stale fallback should not return error, got %v", err)
	}
	if r, ok := rc.lookup(1002); !ok || r.GroupID != 9 {
		t.Fatalf("expected stale route preserved, got %+v ok=%v", r, ok)
	}
	if err := rc.ensureFresh(context.Background(), backend, 5*time.Minute, t0.Add(6*time.Minute+5*time.Second)); err != nil {
		t.Fatalf("within retry window should not error: %v", err)
	}
	if backend.routeLoad != 2 {
		t.Fatalf("expected 2 load attempts (initial + 1 failed refresh), got %d", backend.routeLoad)
	}
}

func TestConsumerHandlerMultiGroupConcurrentFlush(t *testing.T) {
	payload := `[` +
		`{"dataid":1002,"__scope_type":"APM","__scope":"svc1-http","__name":"cpu","__metric":"cpu","__original_type":"gauge","__type":"gauge","__unit":"1"},` +
		`{"dataid":1003,"__scope_type":"APM","__scope":"svc2-http","__name":"mem","__metric":"mem","__original_type":"gauge","__type":"gauge","__unit":"1"}` +
		`]`
	backend := &fakeBackend{
		routes: map[uint]MetricRoute{
			1002: {GroupID: 9, Enabled: true},
			1003: {GroupID: 10, Enabled: true},
		},
		appliedC: make(chan struct{}, 2),
	}
	opts := DefaultOptions()
	opts.BatchSize = 2
	opts.BatchWait = time.Hour

	sessCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{ctx: sessCtx}

	h := &consumerHandler{
		dataID:  "1000",
		opts:    opts,
		backend: backend,
		routes:  &routeCache{},
		now:     time.Now,
	}
	if err := h.Setup(sess); err != nil {
		t.Fatal(err)
	}
	h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 42, Value: []byte(payload)}
	<-backend.appliedC
	<-backend.appliedC
	if err := h.Cleanup(sess); err != nil {
		t.Fatalf("Cleanup error: %v", err)
	}
	if len(backend.applied[9]) != 1 || len(backend.applied[10]) != 1 {
		t.Fatalf("expected both groups applied, got g9=%d g10=%d", len(backend.applied[9]), len(backend.applied[10]))
	}
	if len(sess.marked) != 1 || sess.marked[0].Offset != 42 {
		t.Fatalf("expected offset 42 marked, got %v", sess.marked)
	}
}

func TestConsumerHandlerMultiGroupCanceledDrainDoesNotMarkOffset(t *testing.T) {
	payload := `[` +
		`{"dataid":1002,"__scope_type":"APM","__scope":"svc1-http","__name":"cpu","__metric":"cpu","__original_type":"gauge","__type":"gauge","__unit":"1"},` +
		`{"dataid":1003,"__scope_type":"APM","__scope":"svc2-http","__name":"mem","__metric":"mem","__original_type":"gauge","__type":"gauge","__unit":"1"}` +
		`]`
	backend := &fakeBackend{
		routes: map[uint]MetricRoute{
			1002: {GroupID: 9, Enabled: true},
			1003: {GroupID: 10, Enabled: true},
		},
		applyErr: context.Canceled,
		appliedC: make(chan struct{}, 2),
	}
	opts := DefaultOptions()
	opts.BatchSize = 2
	opts.BatchWait = time.Hour

	sessCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{ctx: sessCtx}

	h := &consumerHandler{
		dataID:  "1000",
		opts:    opts,
		backend: backend,
		routes:  &routeCache{},
		now:     time.Now,
	}
	if err := h.Setup(sess); err != nil {
		t.Fatal(err)
	}
	h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 99, Value: []byte(payload)}
	<-backend.appliedC
	if err := h.Cleanup(sess); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Cleanup, got %v", err)
	}
	if len(sess.marked) != 0 {
		t.Fatalf("canceled multi-group flush must not mark offset, got %d", len(sess.marked))
	}
}

func TestJitterDurationBounds(t *testing.T) {
	base := 5 * time.Second
	lo := 4 * time.Second
	hi := 6 * time.Second
	for i := 0; i < 100; i++ {
		got := jitterDuration(base)
		if got < lo || got > hi {
			t.Fatalf("jitterDuration(%s) = %s, want [%s, %s]", base, got, lo, hi)
		}
	}
}

func TestOptionsValidateFieldErrors(t *testing.T) {
	if err := DefaultOptions().Validate(); err != nil {
		t.Fatalf("DefaultOptions().Validate() = %v", err)
	}
	cases := []struct {
		name    string
		mutate  func(*Options)
		wantSub string
	}{
		{"empty consumerGroup", func(o *Options) { o.ConsumerGroup = "" }, "consumerGroup"},
		{"bad batchSize", func(o *Options) { o.BatchSize = 0 }, "batchSize"},
		{"bad drainTimeout", func(o *Options) { o.DrainTimeout = o.DBTimeout }, "drainTimeout"},
		{"bad expireAfter", func(o *Options) { o.ExpireAfter = o.TouchInterval }, "expireAfter"},
		{"bad offsetReset", func(o *Options) { o.KafkaOffsetReset = "invalid" }, "kafkaOffsetReset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := DefaultOptions()
			tc.mutate(&opts)
			err := opts.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

type cancelOnceRouteBackend struct {
	fakeBackend
	startedC chan struct{}
}

func (b *cancelOnceRouteBackend) LoadMetricRoutes(ctx context.Context) (map[uint]MetricRoute, error) {
	b.mu.Lock()
	b.routeLoad++
	attempt := b.routeLoad
	b.mu.Unlock()
	if attempt == 1 {
		close(b.startedC)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.fakeBackend.LoadMetricRoutes(ctx)
}

func TestDrainDoesNotDoubleCountDroppedRecords(t *testing.T) {
	// Message has 1 invalid record and 1 valid record.
	payload := `[
		{"dataid":0,"__scope_type":"APM","__scope":"bad"},
		{"dataid":1002,"__scope_type":"APM","__scope":"svc-http","__name":"cpu","__metric":"cpu","__original_type":"gauge","__type":"gauge","__unit":"1"}
	]`
	const testDataID = "999901"
	before := testutil.ToFloat64(metrics.MetricMetaDroppedTotal.WithLabelValues(testDataID, "invalid"))

	backend := &cancelOnceRouteBackend{
		fakeBackend: fakeBackend{
			routes: map[uint]MetricRoute{
				1002: {GroupID: 9, Enabled: true},
			},
		},
		startedC: make(chan struct{}),
	}
	opts := DefaultOptions()
	opts.BatchSize = 10
	opts.BatchWait = time.Hour

	sessCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{ctx: sessCtx}

	h := &consumerHandler{
		dataID:  testDataID,
		opts:    opts,
		backend: backend,
		routes:  &routeCache{},
		now:     time.Now,
	}
	if err := h.Setup(sess); err != nil {
		t.Fatal(err)
	}
	h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 1, Value: []byte(payload)}
	<-backend.startedC
	// Trigger Cleanup while first LoadMetricRoutes is blocked on h.ctx: loop retries via drain(msg, records).
	if err := h.Cleanup(sess); err != nil {
		t.Fatalf("Cleanup error: %v", err)
	}
	after := testutil.ToFloat64(metrics.MetricMetaDroppedTotal.WithLabelValues(testDataID, "invalid"))
	if delta := after - before; delta != 1 {
		t.Fatalf("dropped[invalid] incremented by %v, want 1", delta)
	}
	if len(sess.marked) != 1 || sess.marked[0].Offset != 1 {
		t.Fatalf("expected offset 1 marked after drain, got %v", sess.marked)
	}
}
