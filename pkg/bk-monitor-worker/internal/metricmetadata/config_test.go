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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/spf13/viper"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
)

func saveAndRestoreMetricMetaConfig(t *testing.T) {
	t.Helper()
	oldFilePath := config.FilePath
	oldEnabled := config.MetadataMetricMetaEnabled
	oldConsulKey := config.MetadataMetricMetaConsulKey
	oldConsumerGroup := config.MetadataMetricMetaConsumerGroup
	oldBatchSize := config.MetadataMetricMetaBatchSize
	oldBatchMaxBytes := config.MetadataMetricMetaBatchMaxBytes
	oldBatchWait := config.MetadataMetricMetaBatchWait
	oldMaxScopes := config.MetadataMetricMetaMaxReportScopesPerGroup
	oldMaxValues := config.MetadataMetricMetaMaxReportValuesPerGroup
	oldMaxCached := config.MetadataMetricMetaMaxCachedGroups
	oldCacheTTL := config.MetadataMetricMetaCacheTTL
	oldQueueMax := config.MetadataMetricMetaQueueMaxMessages
	oldDBTimeout := config.MetadataMetricMetaDatabaseTimeout
	oldDrainTimeout := config.MetadataMetricMetaDrainTimeout
	oldRetryInterval := config.MetadataMetricMetaRetryInterval
	oldRouteRefresh := config.MetadataMetricMetaRouteRefreshInterval
	oldTouchInterval := config.MetadataMetricMetaTouchInterval
	oldOffsetReset := config.MetadataMetricMetaKafkaOffsetReset
	oldExpiredSecs := config.GlobalTimeSeriesMetricExpiredSeconds

	t.Cleanup(func() {
		viper.Reset()
		config.FilePath = oldFilePath
		config.MetadataMetricMetaEnabled = oldEnabled
		config.MetadataMetricMetaConsulKey = oldConsulKey
		config.MetadataMetricMetaConsumerGroup = oldConsumerGroup
		config.MetadataMetricMetaBatchSize = oldBatchSize
		config.MetadataMetricMetaBatchMaxBytes = oldBatchMaxBytes
		config.MetadataMetricMetaBatchWait = oldBatchWait
		config.MetadataMetricMetaMaxReportScopesPerGroup = oldMaxScopes
		config.MetadataMetricMetaMaxReportValuesPerGroup = oldMaxValues
		config.MetadataMetricMetaMaxCachedGroups = oldMaxCached
		config.MetadataMetricMetaCacheTTL = oldCacheTTL
		config.MetadataMetricMetaQueueMaxMessages = oldQueueMax
		config.MetadataMetricMetaDatabaseTimeout = oldDBTimeout
		config.MetadataMetricMetaDrainTimeout = oldDrainTimeout
		config.MetadataMetricMetaRetryInterval = oldRetryInterval
		config.MetadataMetricMetaRouteRefreshInterval = oldRouteRefresh
		config.MetadataMetricMetaTouchInterval = oldTouchInterval
		config.MetadataMetricMetaKafkaOffsetReset = oldOffsetReset
		config.GlobalTimeSeriesMetricExpiredSeconds = oldExpiredSecs
	})
}

func loadTempYAMLConfig(t *testing.T, content string) {
	t.Helper()
	viper.Reset()
	cfgPath := filepath.Join(t.TempDir(), "bmw.yaml")
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp yaml: %v", err)
	}
	config.FilePath = cfgPath
	config.InitConfig()
}

func TestAllConfigOptionsLoadFromYAML(t *testing.T) {
	saveAndRestoreMetricMetaConfig(t)

	// 1. All 18 options overridden to non-default values.
	loadTempYAMLConfig(t, `
taskConfig:
  metadata:
    global:
      timeSeriesMetricExpiredSeconds: 604800
    metricMeta:
      enabled: true
      consulKey: /custom/prefix/kafka
      consumerGroup: custom_metric_meta_group
      batchSize: 1234
      batchMaxBytes: 4194304
      batchWait: 12s
      maxReportScopesPerGroup: 333
      maxReportValuesPerGroup: 4444
      maxCachedGroups: 64
      cacheTTL: 15m
      queueMaxMessages: 32
      databaseTimeout: 7s
      drainTimeout: 11s
      retryInterval: 3s
      routeRefreshInterval: 2m
      touchInterval: 6h
      kafkaOffsetReset: oldest
`)
	opts := optionsFromConfig()
	if err := opts.Validate(); err != nil {
		t.Fatalf("Validate() failed on custom config: %v", err)
	}
	if !opts.Enabled ||
		opts.ConsulKey != "/custom/prefix/kafka" ||
		opts.ConsumerGroup != "custom_metric_meta_group" ||
		opts.BatchSize != 1234 ||
		opts.BatchBytes != 4194304 ||
		opts.BatchWait != 12*time.Second ||
		opts.MaxReportScopesPerGroup != 333 ||
		opts.MaxReportValuesPerGroup != 4444 ||
		opts.MaxCachedGroups != 64 ||
		opts.CacheTTL != 15*time.Minute ||
		opts.QueueSize != 32 ||
		opts.DBTimeout != 7*time.Second ||
		opts.DrainTimeout != 11*time.Second ||
		opts.RetryInterval != 3*time.Second ||
		opts.RouteRefreshInterval != 2*time.Minute ||
		opts.TouchInterval != 6*time.Hour ||
		opts.KafkaOffsetReset != "oldest" ||
		opts.ExpireAfter != 7*24*time.Hour {
		t.Fatalf("options mismatch: %+v", opts)
	}
	if dim := GetTaskDimension(nil); dim != "/custom/prefix/kafka" {
		t.Fatalf("GetTaskDimension() = %q, want /custom/prefix/kafka", dim)
	}

	// 2. Explicit zero values for unlimited/disabled options must not fall back to non-zero defaults.
	loadTempYAMLConfig(t, `
taskConfig:
  metadata:
    metricMeta:
      enabled: false
      maxReportScopesPerGroup: 0
      maxReportValuesPerGroup: 0
      maxCachedGroups: 0
      cacheTTL: 0s
`)
	zeroOpts := optionsFromConfig()
	if err := zeroOpts.Validate(); err != nil {
		t.Fatalf("Validate() failed on zero-limit config: %v", err)
	}
	if zeroOpts.Enabled ||
		zeroOpts.MaxReportScopesPerGroup != 0 ||
		zeroOpts.MaxReportValuesPerGroup != 0 ||
		zeroOpts.MaxCachedGroups != 0 ||
		zeroOpts.CacheTTL != 0 {
		t.Fatalf("zero-limit options did not take effect: %+v", zeroOpts)
	}
}

type deadlineInspectBackend struct {
	fakeBackend
	lastDeadline time.Time
	hasDeadline  bool
}

func (b *deadlineInspectBackend) Apply(ctx context.Context, groupID uint, records []ReportRecord, now time.Time) (ApplyStats, error) {
	b.mu.Lock()
	b.lastDeadline, b.hasDeadline = ctx.Deadline()
	b.mu.Unlock()
	return b.fakeBackend.Apply(ctx, groupID, records, now)
}

func TestConfigRuntimeEffects(t *testing.T) {
	payload := `[{"dataid":1002,"__scope_type":"APM","__scope":"svc-http","__name":"cpu","__metric":"cpu","__original_type":"gauge","__type":"gauge","__unit":"1"}]`

	t.Run("enabled_false_drops_without_calling_backend", func(t *testing.T) {
		backend := &fakeBackend{
			routes: map[uint]MetricRoute{1002: {GroupID: 9, Enabled: true}},
		}
		opts := DefaultOptions()
		opts.Enabled = false
		opts.BatchSize = 1
		opts.BatchWait = 20 * time.Millisecond

		sess := &fakeSession{ctx: context.Background()}
		h := &consumerHandler{dataID: "1000", opts: opts, backend: backend, routes: &routeCache{}, now: time.Now}
		if err := h.Setup(sess); err != nil {
			t.Fatal(err)
		}
		h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 1, Value: []byte(payload)}
		time.Sleep(50 * time.Millisecond)
		if err := h.Cleanup(sess); err != nil {
			t.Fatalf("Cleanup error: %v", err)
		}
		if backend.routeLoad != 0 || len(backend.applied) != 0 {
			t.Fatalf("disabled consumer should not load routes or apply: routeLoad=%d applied=%d", backend.routeLoad, len(backend.applied))
		}
		if len(sess.marked) != 1 {
			t.Fatalf("expected offset marked after draining disabled msg, got %d", len(sess.marked))
		}
	})

	t.Run("queueMaxMessages_controls_msgCh_capacity", func(t *testing.T) {
		opts := DefaultOptions()
		opts.QueueSize = 17
		sess := &fakeSession{ctx: context.Background()}
		h := &consumerHandler{dataID: "1000", opts: opts, backend: &fakeBackend{}, routes: &routeCache{}, now: time.Now}
		if err := h.Setup(sess); err != nil {
			t.Fatal(err)
		}
		gotCap := cap(h.msgCh)
		_ = h.Cleanup(sess)
		if gotCap != 17 {
			t.Fatalf("cap(msgCh) = %d, want 17", gotCap)
		}
	})

	t.Run("batchMaxBytes_triggers_flush_before_batchSize", func(t *testing.T) {
		backend := &fakeBackend{
			routes:   map[uint]MetricRoute{1002: {GroupID: 9, Enabled: true}},
			appliedC: make(chan struct{}, 1),
		}
		opts := DefaultOptions()
		opts.BatchSize = 10000
		opts.BatchBytes = len(payload) // 1 message reaches byte threshold
		opts.BatchWait = time.Hour

		sess := &fakeSession{ctx: context.Background()}
		h := &consumerHandler{dataID: "1000", opts: opts, backend: backend, routes: &routeCache{}, now: time.Now}
		if err := h.Setup(sess); err != nil {
			t.Fatal(err)
		}
		h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 2, Value: []byte(payload)}
		select {
		case <-backend.appliedC:
		case <-time.After(time.Second):
			t.Fatal("batchMaxBytes did not trigger immediate flush")
		}
		if err := h.Cleanup(sess); err != nil {
			t.Fatalf("Cleanup error: %v", err)
		}
	})

	t.Run("batchWait_triggers_flush_on_timer", func(t *testing.T) {
		backend := &fakeBackend{
			routes:   map[uint]MetricRoute{1002: {GroupID: 9, Enabled: true}},
			appliedC: make(chan struct{}, 1),
		}
		opts := DefaultOptions()
		opts.BatchSize = 10000
		opts.BatchBytes = 10 << 20
		opts.BatchWait = 30 * time.Millisecond

		sess := &fakeSession{ctx: context.Background()}
		h := &consumerHandler{dataID: "1000", opts: opts, backend: backend, routes: &routeCache{}, now: time.Now}
		if err := h.Setup(sess); err != nil {
			t.Fatal(err)
		}
		h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 3, Value: []byte(payload)}
		select {
		case <-backend.appliedC:
		case <-time.After(time.Second):
			t.Fatal("batchWait did not trigger timer flush")
		}
		if err := h.Cleanup(sess); err != nil {
			t.Fatalf("Cleanup error: %v", err)
		}
	})

	t.Run("routeRefreshInterval_controls_reload_cadence", func(t *testing.T) {
		backend := &fakeBackend{
			routes: map[uint]MetricRoute{1002: {GroupID: 9, Enabled: true}},
		}
		rc := &routeCache{}
		t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		if err := rc.ensureFresh(context.Background(), backend, 2*time.Minute, t0); err != nil {
			t.Fatal(err)
		}
		if err := rc.ensureFresh(context.Background(), backend, 2*time.Minute, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if backend.routeLoad != 1 {
			t.Fatalf("expected 1 load within interval, got %d", backend.routeLoad)
		}
		if err := rc.ensureFresh(context.Background(), backend, 2*time.Minute, t0.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if backend.routeLoad != 2 {
			t.Fatalf("expected reload after interval, got %d", backend.routeLoad)
		}
	})

	t.Run("maxCachedGroups_and_cacheTTL_zero_means_unlimited", func(t *testing.T) {
		opts := DefaultOptions()
		opts.MaxCachedGroups = 0
		opts.CacheTTL = 0
		svc := NewMetricMetaSvc(nil, opts)
		cur := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
		svc.now = func() time.Time { return cur }

		c1 := svc.cacheOf(1)
		_ = svc.cacheOf(2)
		_ = svc.cacheOf(3)
		cur = cur.Add(24 * time.Hour)
		if svc.cacheOf(1) != c1 || len(svc.caches) != 3 {
			t.Fatalf("expected no eviction and no TTL expiry when 0, caches=%d", len(svc.caches))
		}
	})

	t.Run("drainTimeout_sets_drain_deadline", func(t *testing.T) {
		backend := &deadlineInspectBackend{
			fakeBackend: fakeBackend{
				routes: map[uint]MetricRoute{1002: {GroupID: 9, Enabled: true}},
			},
		}
		opts := DefaultOptions()
		opts.BatchSize = 1000
		opts.BatchWait = time.Hour
		opts.DBTimeout = 2 * time.Second
		opts.DrainTimeout = 5 * time.Second

		sess := &fakeSession{ctx: context.Background()}
		h := &consumerHandler{dataID: "1000", opts: opts, backend: backend, routes: &routeCache{}, now: time.Now}
		if err := h.Setup(sess); err != nil {
			t.Fatal(err)
		}
		h.msgCh <- &sarama.ConsumerMessage{Topic: "t", Partition: 0, Offset: 4, Value: []byte(payload)}
		// Wait briefly for msg to be dequeued into pendingMsgs before Cleanup drains it.
		time.Sleep(20 * time.Millisecond)
		beforeDrain := time.Now()
		if err := h.Cleanup(sess); err != nil {
			t.Fatalf("Cleanup error: %v", err)
		}
		if !backend.hasDeadline {
			t.Fatal("expected drain Apply to carry a deadline")
		}
		remaining := backend.lastDeadline.Sub(beforeDrain)
		if remaining < 3*time.Second || remaining > 6*time.Second {
			t.Fatalf("drain deadline offset = %s, want ~5s", remaining)
		}
	})

	t.Run("databaseTimeout_is_stored_on_service", func(t *testing.T) {
		opts := DefaultOptions()
		opts.DBTimeout = 7 * time.Second
		svc := NewMetricMetaSvc(nil, opts)
		if svc.timeout != 7*time.Second {
			t.Fatalf("svc.timeout = %s, want 7s", svc.timeout)
		}
	})
}

func TestMySQLConfigEffects(t *testing.T) {
	saveAndRestoreMetricMetaConfig(t)
	_, db := setupTestMySQL(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	// 0. databaseTimeout enforces DB query deadline.
	timeoutOpts := DefaultOptions()
	timeoutOpts.DBTimeout = time.Nanosecond
	timeoutSvc := NewMetricMetaSvc(db, timeoutOpts)
	if _, err := timeoutSvc.Apply(ctx, 9, []ReportRecord{makeRecord(t, "svctimeout-http", "cpu", "1")}, t0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded with 1ns DBTimeout, got %v", err)
	}

	// 1. maxReportScopesPerGroup=0 & maxReportValuesPerGroup=0 (unlimited) + custom touchInterval=2h.
	opts := DefaultOptions()
	opts.MaxReportScopesPerGroup = 0
	opts.MaxReportValuesPerGroup = 0
	opts.TouchInterval = 2 * time.Hour
	svc := NewMetricMetaSvc(db, opts)

	recs := []ReportRecord{
		makeRecord(t, "svc1-http", "m1", "s"),
		makeRecord(t, "svc2-http", "m2", "s"),
		makeRecord(t, "svc3-http", "m3", "s"),
	}
	st, err := svc.Apply(ctx, 9, recs, t0)
	if err != nil || st.Applied != 3 || len(st.Dropped) != 0 {
		t.Fatalf("unlimited apply failed: st=%+v err=%v", st, err)
	}

	// Within touchInterval (1h < 2h): must hit cache with 0 DB updates.
	st, err = svc.Apply(ctx, 9, recs, t0.Add(time.Hour))
	if err != nil || st.Cached != 3 || st.Applied != 0 {
		t.Fatalf("expected cached within touchInterval=2h, got st=%+v err=%v", st, err)
	}
	// At/past touchInterval (2h): must touch last_seen.
	st, err = svc.Apply(ctx, 9, recs, t0.Add(2*time.Hour))
	if err != nil || st.Applied != 3 || st.Cached != 0 {
		t.Fatalf("expected touch at touchInterval=2h, got st=%+v err=%v", st, err)
	}

	// 2. timeSeriesMetricExpiredSeconds (ExpireAfter) controls FindExpiredGroups & ExpireGroup.
	config.GlobalTimeSeriesMetricExpiredSeconds = 3 * 3600         // 3h
	groups, err := FindExpiredGroups(ctx, db, t0.Add(4*time.Hour)) // last_seen=t0+2h, cutoff=t0+1h -> not expired
	if err != nil || len(groups) != 0 {
		t.Fatalf("expected 0 expired groups before ExpireAfter, got %v err=%v", groups, err)
	}
	groups, err = FindExpiredGroups(ctx, db, t0.Add(6*time.Hour)) // last_seen=t0+2h, cutoff=t0+3h -> expired
	if err != nil || len(groups) != 1 {
		t.Fatalf("expected 1 expired group after ExpireAfter, got %v err=%v", groups, err)
	}
	removed, err := ExpireGroup(ctx, db, 9, t0.Add(6*time.Hour))
	if err != nil || removed != 3 {
		t.Fatalf("expected 3 expired scopes removed, got removed=%d err=%v", removed, err)
	}
}
