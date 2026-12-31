// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
)

type phaseTwoScanCountingHook struct {
	count atomic.Int64
}

func (hook *phaseTwoScanCountingHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if cmd.Name() == "scan" {
		hook.count.Add(1)
	}
	return ctx, nil
}

func (*phaseTwoScanCountingHook) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (*phaseTwoScanCountingHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (*phaseTwoScanCountingHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

func TestProductionPhaseTwoBundleKeepsThePlatformCacheApartFromItsOwnStore(t *testing.T) {
	sourceAddress, sourceClient := startPhaseTwoRedis(t)
	runtimeAddress, runtimeClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	strategyDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := sourceClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := sourceClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unused","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = runtimeAddress
	withCompatibilityOutput(&cfg, sourceAddress)
	cfg.Redis.StatePrefix = "alarmd:phase-two:g1:v1"
	// The platform's caches are one instance here and alarmd's own store is
	// another, which is the split the wiring has to keep: the top-level
	// connection carries alarmd's state, not the platform's reads.
	platformCache := cfg.Redis.Connection()
	platformCache.Address = sourceAddress
	cfg.PlatformCache.Strategy = &platformCache
	cfg.PlatformCache.CMDB = &platformCache
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL

	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: time.Now, HTTPClient: uqServer.Client(),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	if len(bundle.queryGroups) != 1 {
		t.Fatalf("selected strategies compiled to Query Groups = %v, want exactly one", bundle.queryGroups)
	}
	if bundle.dependencies.ActivationBlocked == nil {
		t.Fatal("the production bundle does not read the Query Groups a cutover held back")
	}
	sourceKeys, err := sourceClient.Keys(ctx, cfg.Redis.StatePrefix+"*").Result()
	if err != nil || len(sourceKeys) != 0 {
		t.Fatalf("top-level StrategySource Redis contains runtime keys %v, error=%v", sourceKeys, err)
	}
	runtimeKeys, err := runtimeClient.Keys(ctx, cfg.Redis.StatePrefix+"*").Result()
	if err != nil || len(runtimeKeys) == 0 {
		t.Fatalf("runtime Redis keys = %v, error=%v, want Go-owned facts", runtimeKeys, err)
	}
	if err := bundle.Shutdown(ctx); err != nil {
		t.Fatalf("phase-two production Shutdown() error = %v", err)
	}
}

func TestProductionPhaseTwoBundleStartsIdleWithEmptyCatalogThenActivatesQueryGroup(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	strategyDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unused","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd:phase-two:empty-catalog"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL

	var observationsMu sync.Mutex
	var observations []observability.Observation
	health := newPhaseTwoApplicationHealth()
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime), health,
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: time.Now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observationsMu.Lock()
				defer observationsMu.Unlock()
				observations = append(observations, observation)
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production empty Catalog Start() error = %v", err)
	}
	if len(bundle.queryGroups) != 0 || len(bundle.runners) != 0 {
		t.Fatalf("empty Catalog runtime Query Groups/runners = %v/%d, want healthy idle", bundle.queryGroups, len(bundle.runners))
	}
	productionControl := bundle.dependencies.Control.(*productionPhaseTwoControl)
	activation, err := productionControl.dependencies.Repository.(*controlplane.RedisCatalogRepository).LoadActivation(ctx)
	if err != nil || activation.RecordRevision != 1 || len(activation.Plans) != 0 {
		t.Fatalf("empty Catalog activation = %+v, %v", activation, err)
	}
	if snapshot := health.HealthSnapshot(); snapshot.State != observability.HealthReady || !snapshot.Ready {
		t.Fatalf("empty Catalog health = %+v, want ready idle Worker", snapshot)
	}

	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := bundle.refreshAndReconcile(ctx, true); err != nil {
		t.Fatalf("first non-empty refresh error = %v", err)
	}
	if err := bundle.refreshAndReconcile(ctx, true); err != nil {
		t.Fatalf("confirmed non-empty refresh error = %v", err)
	}
	if len(bundle.queryGroups) != 1 || len(bundle.runners) != 1 {
		t.Fatalf("activated Query Groups/runners = %v/%d, want one", bundle.queryGroups, len(bundle.runners))
	}
	activation, err = productionControl.dependencies.Repository.(*controlplane.RedisCatalogRepository).LoadActivation(ctx)
	if err != nil || activation.RecordRevision != 2 || len(activation.Plans) != 1 {
		t.Fatalf("non-empty Catalog activation = %+v, %v", activation, err)
	}
	if snapshot := health.HealthSnapshot(); snapshot.State != observability.HealthReady || !snapshot.Ready {
		t.Fatalf("post-activation health = %+v, want ready", snapshot)
	}
	observationsMu.Lock()
	for _, observation := range observations {
		if observation.Stage == observability.Stage(observability.StageFatal) {
			observationsMu.Unlock()
			t.Fatalf("legal empty Catalog became process fatal: %+v", observation)
		}
	}
	observationsMu.Unlock()
	if err := bundle.Shutdown(ctx); err != nil {
		t.Fatalf("phase-two production Shutdown() error = %v", err)
	}
}

func TestProductionPhaseTwoBundleRebuildsExpiredSnapshotReferencedByPersistentActivation(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	strategyDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unused","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd:phase-two:expired-snapshot"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	openBundle := func(health *phaseTwoApplicationHealth) *phaseTwoWorkerBundle {
		bundle, openErr := openProductionPhaseTwoBundleWithDependencies(
			ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime), health,
			func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
				return controlplane.NewLegacyRedisStrategySource(client, prefix)
			},
			phaseTwoProductionExternalDependencies{
				Now: time.Now, HTTPClient: uqServer.Client(),
				PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
					return &recordingPhaseTwoEventSink{}, nil
				}),
			},
		)
		if openErr != nil {
			t.Fatalf("open production bundle: %v", openErr)
		}
		return bundle
	}

	first := openBundle(newPhaseTwoApplicationHealth())
	if err := first.Start(ctx); err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	firstControl := first.dependencies.Control.(*productionPhaseTwoControl)
	oldActivation, err := firstControl.dependencies.Repository.LoadActivationHead(ctx)
	if err != nil || oldActivation.Current.SnapshotRevision == "" {
		t.Fatalf("first activation = %+v, %v", oldActivation, err)
	}
	catalogPrefix := productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "catalog")
	activationKey := catalogPrefix + ":activation"
	scanHook := &phaseTwoScanCountingHook{}
	redisClient.AddHook(scanHook)
	if groups, loadErr := firstControl.LoadActive(ctx); loadErr != nil || len(groups.QueryGroups) != 1 {
		t.Fatalf("v2 follower LoadActive()=(%+v,%v)", groups, loadErr)
	}
	if got := scanHook.count.Load(); got != 0 {
		t.Fatalf("v2 follower LoadActive SCAN calls=%d, want 0", got)
	}
	if err := first.Shutdown(ctx); err != nil {
		t.Fatalf("first Shutdown() error = %v", err)
	}

	catalogKeys, err := redisClient.Keys(ctx, catalogPrefix+":*").Result()
	if err != nil {
		t.Fatal(err)
	}
	activationHeaderKey := catalogPrefix + ":activation_header"
	publicationEpochKey := catalogPrefix + ":publication_epoch"
	revision := string(oldActivation.Current.SnapshotRevision)
	snapshotKey := catalogPrefix + ":snapshot:" + revision
	snapshotEpochKey := catalogPrefix + ":snapshot_epoch:" + revision
	latestPublicationKey := catalogPrefix + ":latest_publication"
	occurrenceKey := catalogPrefix + ":publication:" + strconv.FormatUint(oldActivation.Current.PublicationEpoch, 10)
	activeQGSetKey := catalogPrefix + ":active_qg_set:" + oldActivation.ActiveQGSetRef.Digest
	for _, key := range catalogKeys {
		if key == activationKey || key == activationHeaderKey || key == publicationEpochKey ||
			key == snapshotEpochKey || key == latestPublicationKey || key == occurrenceKey || key == activeQGSetKey {
			continue
		}
		if err := redisClient.Del(ctx, key).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if exists, err := redisClient.Exists(ctx, activationKey).Result(); err != nil || exists != 1 {
		t.Fatalf("persistent activation exists=%d, error=%v", exists, err)
	}
	ownershipKeys, err := redisClient.Keys(ctx, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "ownership")+":*").Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(ownershipKeys) > 0 {
		if err := redisClient.Del(ctx, ownershipKeys...).Err(); err != nil {
			t.Fatal(err)
		}
	}

	recoveredHealth := newPhaseTwoApplicationHealth()
	recovered := openBundle(recoveredHealth)
	if err := recovered.Start(ctx); err != nil {
		t.Fatalf("recovered Start() error = %v", err)
	}
	defer func() { _ = recovered.Shutdown(ctx) }()
	if snapshot := recoveredHealth.HealthSnapshot(); snapshot.State != observability.HealthReady || !snapshot.Ready {
		t.Fatalf("expired Snapshot bootstrap health=%+v, want ready after bounded rebuild", snapshot)
	}
	recovered.mu.RLock()
	recoveredLeader := recovered.controlLeader
	recovered.mu.RUnlock()
	if !recoveredLeader {
		t.Fatal("recovered Worker did not acquire Control Leader after expired ownership facts were removed")
	}
	if err := recovered.refreshAndReconcile(ctx, true); err != nil {
		t.Fatalf("refreshAndReconcile(rebuild expired Snapshot) error = %v", err)
	}
	recoveredControl := recovered.dependencies.Control.(*productionPhaseTwoControl)
	newActivation, err := recoveredControl.dependencies.Repository.LoadActivationHead(ctx)
	if err != nil {
		t.Fatalf("recovered activation error = %v", err)
	}
	// The restoration keeps the publication the activation runs. The keys
	// deleted above take the Query Group's timeline too, and a missing
	// timeline is named and opened again under that same publication: the
	// one write that moves the activation's record revision, by one, and
	// nothing else.
	reopened := recoveredControl.dependencies.Repository.(*controlplane.RedisCatalogRepository).TimelineRepairCounts()[controlplane.TimelineRepairReopened]
	if newActivation.Current != oldActivation.Current || newActivation.RecordRevision != oldActivation.RecordRevision+1 || reopened != 1 {
		t.Fatalf("expired publication restoration mutated frozen Activation: old=%+v new=%+v reopened=%d, "+
			"want the same publication and one revision for the reopened timeline", oldActivation, newActivation, reopened)
	}
	timelineKey := catalogPrefix + ":schedule_timeline:" + string(recovered.queryGroups[0])
	if exists, err := redisClient.Exists(ctx, timelineKey).Result(); err != nil || exists != 1 {
		t.Fatalf("the missing timeline was not opened again: exists=%d error=%v", exists, err)
	}
	if _, err := loadPublishedSnapshot(ctx, recoveredControl.dependencies.Repository, newActivation.Current); err != nil {
		t.Fatalf("recovered active Snapshot is unreadable: %v", err)
	}
	if len(recovered.queryGroups) != 1 || len(recovered.runners) != 1 {
		t.Fatalf("recovered Query Groups/runners=%v/%d, want one", recovered.queryGroups, len(recovered.runners))
	}
	if snapshot := recoveredHealth.HealthSnapshot(); snapshot.State != observability.HealthReady || !snapshot.Ready {
		t.Fatalf("recovered health=%+v, want ready", snapshot)
	}

	activationBeforePublishCollision, err := redisClient.Get(ctx, activationKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	latestBeforePublishCollision, err := redisClient.Get(ctx, latestPublicationKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	snapshotEpochBeforePublishCollision, err := redisClient.Get(ctx, snapshotEpochKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	publicationEpochBeforePublishCollision, err := redisClient.Get(ctx, publicationEpochKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Del(ctx, snapshotKey).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, occurrenceKey, "another-snapshot-revision", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	refreshSource := func() (controlplane.SourceRefreshResult, error) {
		return recoveredControl.dependencies.Reconciler.Refresh(ctx,
			recoveredControl.dependencies.Source, recoveredControl.dependencies.Planner)
	}
	if _, err := refreshSource(); !errors.Is(err, controlplane.ErrPublicationOccurrenceCollision) {
		t.Fatalf("latest occurrence collision error = %v, want collision", err)
	}
	if exists, err := redisClient.Exists(ctx, snapshotKey).Result(); err != nil || exists != 0 {
		t.Fatalf("latest occurrence collision recreated Snapshot: exists=%d error=%v", exists, err)
	}
	for key, want := range map[string]string{
		latestPublicationKey: latestBeforePublishCollision,
		snapshotEpochKey:     snapshotEpochBeforePublishCollision,
		occurrenceKey:        "another-snapshot-revision",
		activationKey:        activationBeforePublishCollision,
		publicationEpochKey:  publicationEpochBeforePublishCollision,
	} {
		if got, err := redisClient.Get(ctx, key).Result(); err != nil || got != want {
			t.Fatalf("latest occurrence collision mutated %s: got=%q want=%q error=%v", key, got, want, err)
		}
	}
	if err := redisClient.Set(ctx, occurrenceKey, revision, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := recoveredControl.Refresh(ctx); err != nil {
		t.Fatalf("restore after latest occurrence collision: %v", err)
	}

	activationBeforeCollision, err := redisClient.Get(ctx, activationKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	catalogKeys, err = redisClient.Keys(ctx, catalogPrefix+":*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range catalogKeys {
		if key == activationKey || key == activationHeaderKey || key == publicationEpochKey {
			continue
		}
		if err := redisClient.Del(ctx, key).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := redisClient.Set(ctx, occurrenceKey, "another-snapshot-revision", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := refreshSource(); !errors.Is(err, controlplane.ErrPublicationOccurrenceCollision) {
		t.Fatalf("conflicting occurrence recovery error = %v, want collision", err)
	}
	if exists, err := redisClient.Exists(ctx, snapshotKey, latestPublicationKey, snapshotEpochKey).Result(); err != nil || exists != 0 {
		t.Fatalf("collision mutated Snapshot/latest/revision epoch facts: exists=%d error=%v", exists, err)
	}
	if occurrence, err := redisClient.Get(ctx, occurrenceKey).Result(); err != nil || occurrence != "another-snapshot-revision" {
		t.Fatalf("collision mutated immutable occurrence=%q error=%v", occurrence, err)
	}
	if activationAfterCollision, err := redisClient.Get(ctx, activationKey).Result(); err != nil ||
		activationAfterCollision != activationBeforeCollision {
		t.Fatalf("collision mutated Activation: changed=%t error=%v",
			activationAfterCollision != activationBeforeCollision, err)
	}
}

func TestProductionPhaseTwoBundleActivatesLatestSnapshotWhenPreviousPayloadExpired(t *testing.T) {
	tests := []struct {
		name                 string
		oldValue             string
		newValue             string
		incompleteActivation bool
		wantRecovery         bool
		revertToOld          bool
	}{
		{name: "same Query Group exact activation coverage", oldValue: `"threshold": 80`, newValue: `"threshold": 81`, wantRecovery: true},
		{name: "Query Group identity changed", oldValue: `"result_table_id": "system.cpu"`, newValue: `"result_table_id": "system.cpu.changed"`, wantRecovery: true},
		{name: "activation Plan coverage incomplete", oldValue: `"threshold": 80`, newValue: `"threshold": 81`, incompleteActivation: true},
		{name: "live source returns to active revision while latest differs", oldValue: `"threshold": 80`, newValue: `"threshold": 81`, wantRecovery: true, revertToOld: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testProductionPhaseTwoStrandedLatest(t, test.oldValue, test.newValue, test.incompleteActivation, test.wantRecovery, test.revertToOld)
		})
	}
}

func testProductionPhaseTwoStrandedLatest(
	t *testing.T,
	oldValue string,
	newValue string,
	incompleteActivation bool,
	wantRecovery bool,
	revertToOld bool,
) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	strategyDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unused","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd:phase-two:stranded-latest"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	var nowUnix atomic.Int64
	nowUnix.Store(time.Now().Unix())
	openBundle := func(health *phaseTwoApplicationHealth) *phaseTwoWorkerBundle {
		bundle, openErr := openProductionPhaseTwoBundleWithDependencies(
			ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime), health,
			func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
				return controlplane.NewLegacyRedisStrategySource(client, prefix)
			},
			phaseTwoProductionExternalDependencies{
				Now: func() time.Time { return time.Unix(nowUnix.Load(), 0) }, HTTPClient: uqServer.Client(),
				PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
					return &recordingPhaseTwoEventSink{}, nil
				}),
			},
		)
		if openErr != nil {
			t.Fatalf("open production bundle: %v", openErr)
		}
		return bundle
	}

	first := openBundle(newPhaseTwoApplicationHealth())
	if err := first.Start(ctx); err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	firstControl := first.dependencies.Control.(*productionPhaseTwoControl)
	oldActivation, err := firstControl.dependencies.Repository.(*controlplane.RedisCatalogRepository).LoadActivation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(strategyDocument, []byte(oldValue), []byte(newValue), 1)
	if bytes.Equal(changed, strategyDocument) {
		t.Fatal("test strategy threshold did not change")
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", changed, 0).Err(); err != nil {
		t.Fatal(err)
	}
	refreshSource := func() controlplane.SourceRefreshResult {
		result, refreshErr := firstControl.dependencies.Reconciler.Refresh(
			ctx, firstControl.dependencies.Source, firstControl.dependencies.Planner,
		)
		if refreshErr != nil {
			t.Fatalf("source refresh error = %v", refreshErr)
		}
		return result
	}
	latest := refreshSource()
	if latest.Status != controlplane.SourceRefreshPublished || latest.Publication == oldActivation.Current {
		t.Fatalf("changed source refresh = %+v, want a new publication", latest)
	}
	defer func() { _ = first.Shutdown(ctx) }()
	nowUnix.Add(2)
	if revertToOld {
		if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}

	catalogPrefix := productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "catalog")
	oldSnapshot, err := loadPublishedSnapshot(ctx, firstControl.dependencies.Repository, oldActivation.Current)
	if err != nil || len(oldSnapshot.QueryGroups) != 1 {
		t.Fatalf("old Snapshot=(%+v,%v), want one Query Group", oldSnapshot, err)
	}
	latestSnapshot, err := loadPublishedSnapshot(ctx, firstControl.dependencies.Repository, latest.Publication)
	if err != nil || len(latestSnapshot.QueryGroups) != 1 {
		t.Fatalf("latest Snapshot=(%+v,%v), want one Query Group", latestSnapshot, err)
	}
	if !wantRecovery && !incompleteActivation && oldSnapshot.QueryGroups[0].Identity == latestSnapshot.QueryGroups[0].Identity {
		t.Fatalf("negative identity case kept Query Group identity %q", oldSnapshot.QueryGroups[0].Identity)
	}
	if incompleteActivation {
		incomplete := oldActivation
		extra := incomplete.Plans[0]
		extra.Fact.Plan.StrategyID = "2002"
		extra.Fact.Selected.Identity = extra.Fact.Plan
		incomplete.Plans = append(incomplete.Plans, extra)
		payload, marshalErr := json.Marshal(incomplete)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := redisClient.Set(ctx, catalogPrefix+":activation", payload, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	var activationBefore controlplane.ActivationState
	var scheduleBefore string
	scheduleKey := catalogPrefix + ":schedule_timeline:" + string(oldSnapshot.QueryGroups[0].Identity)
	if !wantRecovery {
		activationBefore, err = firstControl.dependencies.Repository.LoadActivationHead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		scheduleBefore, err = redisClient.Get(ctx, scheduleKey).Result()
		if err != nil {
			t.Fatal(err)
		}
	}
	// The publication the fleet executes expires: its manifest is gone.
	oldManifestKey := catalogPrefix + ":manifest:" + string(oldActivation.Current.SnapshotRevision)
	if err := redisClient.Del(ctx, oldManifestKey).Err(); err != nil {
		t.Fatal(err)
	}
	result, refreshErr := firstControl.Refresh(ctx)
	if wantRecovery {
		// The active set is the activated Query Group plus whichever retired
		// predecessor has not finished draining yet, and which of those two a
		// given run sees is a question about Progress, not about recovery.
		// Asserting a count of one asserted the second thing while naming the
		// first: a run where the predecessor still had an unexecuted retired
		// Slot reported two Query Groups and failed, at a rate that depended on
		// where the run fell against the Slot grid. What recovery has to
		// deliver is that the activated Query Group is live and that nothing
		// else has crept in, so that is what is checked - by name, which also
		// says which Query Group the extra entry is when there is one.
		activated, predecessor := latestSnapshot.QueryGroups[0].Identity, oldSnapshot.QueryGroups[0].Identity
		if revertToOld {
			activated, predecessor = predecessor, activated
		}
		if refreshErr != nil || result.Status != phaseTwoControlHealthy {
			t.Fatalf("recovered Refresh()=(%+v,%v), want healthy latest activation", result, refreshErr)
		}
		activeSet := make(map[execution.QueryGroupIdentity]struct{}, len(result.QueryGroups))
		for _, queryGroup := range result.QueryGroups {
			activeSet[queryGroup] = struct{}{}
		}
		if _, live := activeSet[activated]; !live {
			t.Fatalf("recovered Refresh() active Query Groups=%v, want the activated %q among them",
				result.QueryGroups, activated)
		}
		delete(activeSet, activated)
		delete(activeSet, predecessor)
		if len(activeSet) != 0 {
			t.Fatalf("recovered Refresh() active Query Groups=%v, want only the activated %q and at most "+
				"the draining predecessor %q", result.QueryGroups, activated, predecessor)
		}
	} else if refreshErr != nil || result.Status != phaseTwoControlDegradedLastGood ||
		!errors.Is(result.Cause, controlplane.ErrSnapshotUnavailable) {
		t.Fatalf("rejected Refresh()=(%+v,%v), want Snapshot unavailable without activation", result, refreshErr)
	}
	activation, err := firstControl.dependencies.Repository.LoadActivationHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if wantRecovery {
		wantPublication, wantRevision := latest.Publication, oldActivation.RecordRevision+1
		if revertToOld {
			wantPublication, wantRevision = oldActivation.Current, oldActivation.RecordRevision
		}
		if activation.Current != wantPublication || activation.RecordRevision != wantRevision {
			t.Fatalf("recovered activation = %+v, want publication %+v revision %d", activation, wantPublication, wantRevision)
		}
		if _, err := loadPublishedSnapshot(ctx, firstControl.dependencies.Repository, activation.Current); err != nil {
			t.Fatalf("recovered current Snapshot is unreadable: %v", err)
		}
		if revertToOld {
			publication, err := redisClient.Get(ctx, catalogPrefix+":latest_publication").Result()
			want := fmt.Sprintf("%d\n%s", oldActivation.Current.PublicationEpoch, oldActivation.Current.SnapshotRevision)
			if err != nil || publication != want {
				t.Fatalf("recovered source publication=(%q,%v), want active occurrence %q", publication, err, want)
			}
		}
		if err := firstControl.dependencies.Repository.RenewCurrentActivationObjects(ctx); err != nil {
			t.Fatalf("recovered current objects cannot renew: %v", err)
		}
		if revertToOld {
			stable, stableErr := firstControl.Refresh(ctx)
			if stableErr != nil || stable.Status != phaseTwoControlHealthy || len(stable.QueryGroups) != 1 {
				t.Fatalf("recovered current objects did not remain healthy: result=%+v error=%v", stable, stableErr)
			}
		}
	} else {
		if !reflect.DeepEqual(activation, activationBefore) {
			t.Fatalf("rejected recovery mutated activation: got=%+v want=%+v", activation, activationBefore)
		}
		scheduleAfter, loadErr := redisClient.Get(ctx, scheduleKey).Result()
		if loadErr != nil || scheduleAfter != scheduleBefore {
			t.Fatalf("rejected recovery mutated Schedule timeline: before=%q after=%q error=%v",
				scheduleBefore, scheduleAfter, loadErr)
		}
	}
}

func TestProductionPhaseTwoBundleExecutesFullNonEmptySlotEndToEnd(t *testing.T) {
	testProductionFullTargetFlow(t, false, false)
}

func TestTargetFlowProductionFullSequence(t *testing.T) { testProductionFullTargetFlow(t, true, false) }

func TestSplitControlAndWorkerExecuteFullNonEmptySlotEndToEnd(t *testing.T) {
	testProductionFullTargetFlow(t, false, true)
}

func testProductionFullTargetFlow(t *testing.T, diagnostic, split bool) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	strategyDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	base := phaseTwoQueryableSlotBoundary()
	var clock atomic.Int64
	clock.Store(base)
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		if request.URL.Path != "/query/ts" || request.Header.Get("Bk-Query-Source") != "alarmd" ||
			request.Header.Get("X-Bk-Tenant-Id") != "tenant-a" || request.Header.Get("X-Bk-Scope-Space-Uid") != "bkcc__2" {
			t.Errorf("unexpected UQ wire coordinates: path=%s headers=%v", request.URL.Path, request.Header)
		}
		var payload map[string]any
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode UQ request: %v", err)
		}
		if len(payload["query_list"].([]any)) != 1 {
			t.Errorf("UQ request query_list = %#v", payload["query_list"])
		}
		// The provider's own time to run the query, before the answer's first
		// byte: the Slot's usage carries it apart from the reading.
		time.Sleep(50 * time.Millisecond) // fixed-wait: the provider's run time, the reading under test
		// The window's point, with one a day before the range the query
		// accepts and one an hour after it: the provider's own, let go and
		// counted, never evaluated.
		_, _ = writer.Write([]byte(`{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["127.0.0.1"],"values":[[` +
			strconv.FormatInt((base-86400)*1000, 10) + `,1],[` + strconv.FormatInt((base-1)*1000, 10) + `,95],[` +
			strconv.FormatInt((base+3600)*1000, 10) + `,2]]}],"status":null,"trace_id":"g1-full-uq","is_partial":false,"result_table_id":["system.cpu"]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g1-full"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	events := &recordingPhaseTwoEventSink{}
	var flow atomic.Pointer[observability.TargetFlow]
	var flowOutput bytes.Buffer
	var observationsMu sync.Mutex
	var observations []observability.Observation
	additionalObserver := observability.ObserverFunc(func(ctx context.Context, observation observability.Observation) {
		if f := flow.Load(); f != nil {
			f.Observe(ctx, observation)
		}
		observationsMu.Lock()
		defer observationsMu.Unlock()
		observations = append(observations, observation)
	})
	var controlBundle *phaseTwoWorkerBundle
	if split {
		controlBundle = openSplitControlForFullPipeline(t, cfg, now, additionalObserver, uqServer.Client())
		cfg.Roles = roles.Set{roles.Worker}
		cfg.HTTP.Listen = reserveBundleAddress()
	}
	workerRuntime := openRoleRuntimeForTest(t, cfg)
	recorder := metric.NewRecorder(metric.BuildInfo{})
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, recorder, observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			RoleRuntime: workerRuntime,
			Now:         now, HTTPClient: uqServer.Client(), AdditionalObserver: additionalObserver,
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return events, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	if split {
		if err := controlBundle.refreshAndReconcile(ctx, false); err != nil {
			t.Fatal(err)
		}
		if err := bundle.refreshAndReconcile(ctx, false); err != nil {
			t.Fatal(err)
		}
		if len(bundle.runners) != 1 || len(controlBundle.runners) != 0 {
			t.Fatal("split control/worker placement did not keep execution on Worker")
		}
	}
	if diagnostic {
		f, e := observability.NewTargetFlow(observability.New("runtime", &flowOutput))
		if e != nil {
			t.Fatal(e)
		}
		if e := f.Select([]string{string(bundle.queryGroups[0])}); e != nil {
			t.Fatal(e)
		}
		flow.Store(f)
		bundle.dependencies.TargetFlow = f
	}
	clock.Store(base + 1)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("phase-two production Slot error = %v", err)
	}
	if uqCalls.Load() != 1 {
		t.Fatalf("real UQ wire calls = %d, want 1", uqCalls.Load())
	}
	written := events.snapshot()
	if len(written) != 1 || written[0].EventKind != "ABNORMAL" || written[0].PlanRef.StrategyID != "1001" {
		t.Fatalf("TriggerEvent ACK fixture = %+v", written)
	}

	if len(bundle.queryGroups) != 1 {
		t.Fatalf("assigned Query Groups = %v", bundle.queryGroups)
	}
	queryGroup := bundle.queryGroups[0]
	productionOwnership, ok := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	if !ok {
		t.Fatalf("production ownership type = %T", bundle.dependencies.Ownership)
	}
	progress, err := productionOwnership.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: queryGroup})
	if err != nil || progress.Status != execution.ProgressFound || progress.Progress == nil ||
		progress.Progress.LastFullSlot != execution.EvaluationTime(base) ||
		progress.Progress.NextSlot != execution.EvaluationTime(base+300) {
		t.Fatalf("Redis Progress = %+v, error=%v", progress, err)
	}

	schedule, err := productionOwnership.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
	if err != nil {
		t.Fatal(err)
	}
	firstSlot, ok := schedule.FirstSlot()
	if !ok || firstSlot != execution.EvaluationTime(base) {
		t.Fatalf("initial frozen Slot = %d, %v", firstSlot, ok)
	}
	frozen, err := productionOwnership.dependencies.Catalog.FreezeSlotContract(ctx, execution.FreezeSlotContractRequest{
		QueryGroup: queryGroup, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, EvaluationTime: firstSlot,
		DuePlans: schedule.DuePlanRefs(firstSlot),
	})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := state.NewRedisBackend(cfg.RedisBackendOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	router, err := state.NewFixedRouter("phase-two-primary", backend)
	if err != nil {
		t.Fatal(err)
	}
	stateStore, err := state.NewExecutionStore(executionStoreOptions(cfg, router))
	if err != nil {
		t.Fatal(err)
	}
	applyVersion, err := execution.BuildApplyVersion(frozen.Contract, 1)
	if err != nil {
		t.Fatal(err)
	}
	stateIdentity := execution.StateKeyIdentity{
		Plan: execution.PlanIdentity{
			TenantID: written[0].TenantID, BusinessID: written[0].BusinessID, StrategyID: written[0].PlanRef.StrategyID,
		},
		StateGeneration:      execution.StateGeneration(written[0].PlanRef.StateCompatibilityHash),
		SeriesIdentityDigest: execution.SeriesIdentityDigest(written[0].RecordRef.DimensionIdentityDigest),
	}
	stateResult, err := stateStore.LoadRuntime(ctx, execution.StatePreflightRequest{
		Contract: frozen.Contract, Items: []execution.StatePreflightItem{{Identity: stateIdentity, ApplyVersion: applyVersion}},
	})
	if err != nil || len(stateResult.Items) != 1 || stateResult.Items[0].BlobRevision == 0 ||
		(stateResult.Items[0].Status != execution.StateFoundReady && stateResult.Items[0].Status != execution.StateFoundWarming) {
		t.Fatalf("Redis Runtime State = %+v, error=%v", stateResult, err)
	}

	observationsMu.Lock()
	stages := observedStages(observations)
	// The two points outside the range are the Slot's own on its completion
	// line and its query's, by side, and the worker's counter's.
	var completedDrops, queryDrops *observability.PointDrops
	var completedUsage *observability.SlotBudgetUsageFacts
	for _, observation := range observations {
		if observation.Stage == observability.StageSlotCompleted && observation.SlotBudgetUsage != nil {
			drops := observation.SlotBudgetUsage.PointsDropped
			completedDrops = &drops
			completedUsage = observation.SlotBudgetUsage
		}
		if observation.Stage == observability.StageQueryCompleted && observation.QueryPointsDropped != nil {
			queryDrops = observation.QueryPointsDropped
		}
	}
	observationsMu.Unlock()
	// The Slot's one query waited the provider's 50 ms before its answer's
	// first byte, on its completion line apart from reading the answer.
	if completedUsage == nil || completedUsage.QueryWaitMillis < 50 || completedUsage.QueryWaitMillisMax < 50 ||
		completedUsage.QueryWaitMillisMax > completedUsage.QueryWaitMillis || completedUsage.QueryBodyMillisMax > completedUsage.QueryBodyMillis {
		t.Fatalf("the Slot's usage %+v, want its query's 50 ms wait apart from its body", completedUsage)
	}
	want := observability.PointDrops{OutsideRangeBefore: 1, OutsideRangeAfter: 1}
	if completedDrops == nil || *completedDrops != want || queryDrops == nil || *queryDrops != want {
		t.Fatalf("points dropped: on the Slot's completion %+v, on its query %+v; want %+v on each", completedDrops, queryDrops, want)
	}
	if before, after := counterValue(t, recorder, "alarmd_access_query_points_dropped_total", map[string]string{"reason": "outside_range_before"}),
		counterValue(t, recorder, "alarmd_access_query_points_dropped_total", map[string]string{"reason": "outside_range_after"}); before < 1 || after < 1 || before != after {
		t.Fatalf("points dropped counted %v before and %v after, want each answer's one of each", before, after)
	}
	if missing := counterValue(t, recorder, "alarmd_access_query_points_dropped_total", map[string]string{"reason": "row_missing_columns"}); missing != 0 {
		t.Fatalf("row_missing_columns = %v, want the reason built at zero", missing)
	}
	// The strategy's bk_monitor time series asked a second before its
	// window's end, counted on the process's counter.
	if trimmed := counterValue(t, recorder, "alarmd_access_query_request_end_total", map[string]string{"outcome": "trimmed"}); trimmed < 1 {
		t.Fatalf("request_end{trimmed} = %v, want the Slot's query asked a second before its window's end", trimmed)
	}
	assertObservedOrder(t, stages, []observability.Stage{
		observability.StageSnapshotRefreshed, observability.StageAssignmentAcquired,
		observability.StageScheduleDue, observability.StageSlotStarted, observability.StageEvaluationCompleted,
		observability.StageQueryCompleted, observability.StageSideEffectAdmission,
		observability.StageEventACKed, observability.StageStateApplied,
		observability.StageProgressCommitted, observability.StageSlotCompleted,
	})
	// Read on the bundle's own object route. The split fixture's public
	// surface serves that route only inside a CLI session; the wiring read
	// is the same bundle code either way.
	if !split {
		// A return with nothing due, as every return between two rounds is:
		// the bound it leaves names the Slot it waits for.
		if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
			t.Fatal(err)
		}
		assertTheObjectReadsItsPlanSegmentsAndNextSlot(t, bundle, queryGroup, stateIdentity.Plan, stateIdentity.StateGeneration, firstSlot)
	}
	if err := bundle.Shutdown(ctx); err != nil {
		t.Fatalf("phase-two production Shutdown() error = %v", err)
	}
	if diagnostic {
		output := flowOutput.String()
		for _, stage := range []string{"plan_schedule_binding", "slot_selection", "runner_dispatch", "slot_started", "query_completed", "progress_committed", "execution_outcome", "runner_decision", "runner_return"} {
			if !strings.Contains(output, `"stage":"`+stage+`"`) {
				t.Errorf("target flow missing %s", stage)
			}
		}
		if !strings.Contains(output, `"evaluations_observed":1`) || !strings.Contains(output, `"completion":"FULL_COMPLETED"`) {
			t.Errorf("missing actual evaluation/completion: %s", output)
		}
	}
	if !events.isClosed() {
		t.Fatal("production shutdown did not close TriggerEvent sink")
	}
}

func TestProductionPhaseTwoBundleKeepsHealthyQueryGroupWhenSiblingEventACKIsRetryable(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	failedDocument, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	var healthyStrategy map[string]any
	if err := json.Unmarshal(failedDocument, &healthyStrategy); err != nil {
		t.Fatal(err)
	}
	healthyStrategy["id"] = 1002
	item := healthyStrategy["items"].([]any)[0].(map[string]any)
	item["id"] = 12
	item["query_md5"] = "g3b-healthy-query-md5"
	query := item["query_configs"].([]any)[0].(map[string]any)
	query["result_table_id"] = "system.mem"
	healthyDocument, err := json.Marshal(healthyStrategy)
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001,1002]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", failedDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1002", healthyDocument, 0).Err(); err != nil {
		t.Fatal(err)
	}

	base := phaseTwoQueryableSlotBoundary()
	var clock atomic.Int64
	clock.Store(base)
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		_, _ = writer.Write([]byte(`{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["127.0.0.1"],"values":[[` +
			strconv.FormatInt((base-1)*1000, 10) + `,95]]}],"status":null,"trace_id":"g3b-query","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-qg-isolation"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	events := &selectiveRetryablePhaseTwoEventSink{failedStrategyID: "1001"}
	var observationsMu sync.Mutex
	var observations []observability.Observation
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observationsMu.Lock()
				defer observationsMu.Unlock()
				observations = append(observations, observation)
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return events, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	if len(bundle.queryGroups) != 2 || len(bundle.runners) != 2 {
		t.Fatalf("initial Query Groups/runners = %v/%d, want two", bundle.queryGroups, len(bundle.runners))
	}
	runResults := make(map[execution.QueryGroupIdentity]*recordingPhaseTwoQueryGroupRuntime, len(bundle.runners))
	bundle.mu.Lock()
	for queryGroup, lifecycle := range bundle.runners {
		recording := &recordingPhaseTwoQueryGroupRuntime{next: lifecycle.runner}
		lifecycle.runner = recording
		runResults[queryGroup] = recording
	}
	bundle.mu.Unlock()
	clock.Store(base + 1)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("runScheduledOnce(retryable sibling) error = %v", err)
	}
	if uqCalls.Load() != 2 {
		t.Fatalf("real UQ wire calls = %d, want two independent Query Groups", uqCalls.Load())
	}
	if len(bundle.runners) != 2 {
		t.Fatalf("retryable Event ACK migrated a Query Group: runners=%d", len(bundle.runners))
	}

	attempted, acknowledged := events.snapshot()
	if attempted["1001"] != 1 || attempted["1002"] != 1 || acknowledged["1001"] != 0 || acknowledged["1002"] != 1 {
		t.Fatalf("Event attempts/ACKs = %v/%v, want failed retryable sibling and healthy ACK", attempted, acknowledged)
	}
	productionOwnership := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := productionOwnership.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
	}
	failedProgress, err := productionOwnership.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{
		QueryGroup: queryGroupsByStrategy["1001"],
	})
	if err != nil || failedProgress.Status != execution.ProgressFound || failedProgress.Progress == nil ||
		failedProgress.Progress.UnfinishedSlot == nil || failedProgress.Progress.NextSlot != execution.EvaluationTime(base) {
		t.Fatalf("failed Query Group Progress=%+v error=%v, want durable unfinished projection", failedProgress, err)
	}
	healthyProgress, err := productionOwnership.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{
		QueryGroup: queryGroupsByStrategy["1002"],
	})
	if err != nil || healthyProgress.Status != execution.ProgressFound || healthyProgress.Progress == nil ||
		healthyProgress.Progress.LastFullSlot != execution.EvaluationTime(base) {
		t.Fatalf("healthy Query Group Progress=%+v error=%v", healthyProgress, err)
	}
	failedResult, failedAttempted, failedErr := runResults[queryGroupsByStrategy["1001"]].snapshot()
	if failedErr != nil || !failedAttempted || failedResult.Completed ||
		failedResult.Result != observability.ResultRetrying ||
		failedResult.ReasonCode != execution.ReasonCode(contract.ReasonOutputACKUnknown) {
		t.Fatalf("failed scheduler Runner result=%+v attempted=%t error=%v", failedResult, failedAttempted, failedErr)
	}
	healthyResult, healthyAttempted, healthyErr := runResults[queryGroupsByStrategy["1002"]].snapshot()
	if healthyErr != nil || !healthyAttempted || !healthyResult.Completed {
		t.Fatalf("healthy scheduler Runner result=%+v attempted=%t error=%v", healthyResult, healthyAttempted, healthyErr)
	}
	bundle.mu.RLock()
	failedRunnerStillOwned := bundle.runners[queryGroupsByStrategy["1001"]].runner == runResults[queryGroupsByStrategy["1001"]]
	bundle.mu.RUnlock()
	if !failedRunnerStillOwned {
		t.Fatal("retryable Event ACK migrated the failed Query Group")
	}

	observationsMu.Lock()
	var retryingQG execution.QueryGroupIdentity
	for _, observation := range observations {
		if observation.Stage == observability.Stage(observability.StageFatal) {
			observationsMu.Unlock()
			t.Fatalf("retryable Query Group failure became Worker fatal: %+v", observation)
		}
		if observation.Stage == observability.StageSlotCompleted &&
			observation.Result == observability.ResultRetrying &&
			observation.ReasonCode == execution.ReasonCode(contract.ReasonOutputACKUnknown) {
			retryingQG = execution.QueryGroupIdentity(observation.Trace.QueryGroupKey)
		}
	}
	observationsMu.Unlock()
	if retryingQG != queryGroupsByStrategy["1001"] {
		t.Fatalf("retrying Slot observation Query Group=%s, want failed Query Group %s", retryingQG, queryGroupsByStrategy["1001"])
	}
	if err := bundle.Shutdown(ctx); err != nil {
		t.Fatalf("phase-two production Shutdown() error = %v", err)
	}
}

func TestProductionPhaseTwoBundleKeepsHealthyQueryGroupWhenSiblingInitialFreezeLosesSnapshot(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := phaseTwoClockAhead(1)
	var clock atomic.Int64
	clock.Store(base * 1000)
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"g3b-snapshot-isolation","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-snapshot-qg-isolation"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(time.Hour)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	events := &recordingPhaseTwoEventSink{}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) { return events, nil }),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		if shutdownErr := bundle.Shutdown(ctx); shutdownErr != nil {
			t.Errorf("phase-two production Shutdown() error = %v", shutdownErr)
		}
	}()
	if len(bundle.queryGroups) != 2 || len(bundle.runners) != 2 {
		t.Fatalf("initial Query Groups/runners = %v/%d, want two", bundle.queryGroups, len(bundle.runners))
	}

	production := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	objectKeys := make(map[execution.QueryGroupIdentity]string, 2)
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
		if schedule.Segment.ObjectDigest == "" {
			t.Fatalf("Query Group %s Segment names no catalog object: %+v", queryGroup, schedule.Segment)
		}
		objectKeys[queryGroup] = productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "catalog") + ":qgobj:" + string(schedule.Segment.ObjectDigest)
	}
	clock.Store((base + 1) * 1000)
	healthy := queryGroupsByStrategy["1002"]
	failed := queryGroupsByStrategy["1001"]
	healthyResult, healthyAttempted, err := settledRunner(t, bundle, healthy).RunOne(ctx)
	if err != nil || !healthyAttempted || !healthyResult.Completed {
		t.Fatalf("healthy RunOne() = (%+v, %t, %v)", healthyResult, healthyAttempted, err)
	}
	queryCallsBeforeFailure := uqCalls.Load()
	eventsBeforeFailure := len(events.snapshot())
	// The catalog object the failed Query Group's Segment names by content
	// is lost.
	objectPayload, err := redisClient.Get(ctx, objectKeys[failed]).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Del(ctx, objectKeys[failed]).Err(); err != nil {
		t.Fatal(err)
	}
	// The Leader of this bundle compiled the object and still holds it in
	// the process cache, as it should: the object is immutable. The Worker
	// under test is one on another replica, which comes to the Segment cold.
	repository := bundle.dependencies.Control.(*productionPhaseTwoControl).dependencies.Repository.(*controlplane.RedisCatalogRepository)
	if err := repository.ConfigureObjectCache(1, 1); err != nil {
		t.Fatal(err)
	}
	failedResult, failedAttempted, failedErr := settledRunner(t, bundle, failed).RunOne(ctx)
	if failedErr != nil || !failedAttempted || failedResult.Completed || failedResult.Result != observability.ResultRetrying ||
		failedResult.ReasonCode != execution.ReasonCode(contract.ReasonSlotSourceRetry) {
		t.Fatalf("failed RunOne() = (%+v, %t, %v)", failedResult, failedAttempted, failedErr)
	}
	if uqCalls.Load() != queryCallsBeforeFailure || len(events.snapshot()) != eventsBeforeFailure {
		t.Fatalf("failed initial Freeze produced Query/Event: query=%d->%d event=%d->%d",
			queryCallsBeforeFailure, uqCalls.Load(), eventsBeforeFailure, len(events.snapshot()))
	}
	failedProgress, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: failed})
	if err != nil || failedProgress.Status != execution.ProgressMissing {
		t.Fatalf("failed Query Group Progress=%+v error=%v, want unchanged", failedProgress, err)
	}
	healthyProgress, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: healthy})
	if err != nil || healthyProgress.Status != execution.ProgressFound || healthyProgress.Progress == nil {
		t.Fatalf("healthy Query Group Progress=%+v error=%v", healthyProgress, err)
	}
	if len(bundle.runners) != 2 || !bundle.dependencies.Health.HealthSnapshot().Ready {
		t.Fatalf("snapshot loss stopped Worker: runners=%d health=%+v", len(bundle.runners), bundle.dependencies.Health.HealthSnapshot())
	}

	// Once the same immutable Snapshot fact returns after recovery_until, the
	// coordinator first rebuilds the missing projection with BeginSlot and then
	// finalizes query-free. A recovered Snapshot must not reopen Query.
	if err := redisClient.Set(ctx, objectKeys[failed], objectPayload, cfg.PhaseTwo.Control.CatalogTTL.Duration()).Err(); err != nil {
		t.Fatal(err)
	}
	clock.Store((base + int64((30*time.Minute)/time.Second)) * 1000)
	recoveredResult, recoveredAttempted, err := settledRunner(t, bundle, failed).RunOne(ctx)
	if err != nil || !recoveredAttempted || !recoveredResult.Completed ||
		recoveredResult.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) {
		t.Fatalf("RunOne(recovered after deadline) = (%+v, %t, %v)", recoveredResult, recoveredAttempted, err)
	}
	if uqCalls.Load() != queryCallsBeforeFailure || len(events.snapshot()) != eventsBeforeFailure {
		t.Fatalf("expired recovered Snapshot produced Query/Event: query=%d->%d event=%d->%d",
			queryCallsBeforeFailure, uqCalls.Load(), eventsBeforeFailure, len(events.snapshot()))
	}
	completedProgress, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: failed})
	if err != nil || completedProgress.Progress == nil || completedProgress.Progress.UnfinishedSlot != nil ||
		completedProgress.Progress.CurrentOrRecentGap == nil ||
		completedProgress.Progress.CurrentOrRecentGap.Kind != execution.CompletionSnapshotUnavailable {
		t.Fatalf("recovered query-free Progress=%+v error=%v", completedProgress, err)
	}
}

func TestProductionPhaseTwoBundleDrainsExpiredRetiredBacklogWithoutProjection(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := phaseTwoClockAhead(60)
	var clock atomic.Int64
	clock.Store(base * 1000)
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unexpected-retired-query","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g4-retired-backlog-projection"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(time.Hour)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		if shutdownErr := bundle.Shutdown(ctx); shutdownErr != nil {
			t.Errorf("phase-two production Shutdown() error = %v", shutdownErr)
		}
	}()

	production := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
	}
	retired := queryGroupsByStrategy["1001"]
	if retired == "" {
		t.Fatalf("strategy Query Groups = %v, want strategy 1001", queryGroupsByStrategy)
	}
	initialProgress, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: retired})
	if err != nil || initialProgress.Status != execution.ProgressMissing {
		t.Fatalf("retired candidate Progress=%+v error=%v, want missing projection", initialProgress, err)
	}

	strategyPayload, err := redisClient.Get(ctx, "alarm-config.strategy_1001").Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var changedStrategy map[string]any
	if err := json.Unmarshal(strategyPayload, &changedStrategy); err != nil {
		t.Fatal(err)
	}
	changedItem := changedStrategy["items"].([]any)[0].(map[string]any)
	changedItem["query_md5"] = "g4-retired-backlog-query-md5"
	changedItem["query_configs"].([]any)[0].(map[string]any)["result_table_id"] = "system.disk"
	strategyPayload, err = json.Marshal(changedStrategy)
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyPayload, 0).Err(); err != nil {
		t.Fatal(err)
	}
	clock.Store((base + 1) * 1000)
	if err := bundle.refreshAndReconcile(ctx, true); err != nil {
		t.Fatalf("refreshAndReconcile(observe strategy 1001 retirement) error = %v", err)
	}
	if err := bundle.refreshAndReconcile(ctx, true); err != nil {
		t.Fatalf("refreshAndReconcile(confirm strategy 1001 retirement) error = %v", err)
	}
	productionControl := bundle.dependencies.Control.(*productionPhaseTwoControl)
	activation, err := productionControl.dependencies.Repository.LoadActivationHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var retiredBoundary execution.EvaluationTime
	for _, draining := range activation.Draining {
		if draining.QueryGroup == retired {
			retiredBoundary = draining.RetiredBoundary
			break
		}
	}
	if retiredBoundary == 0 {
		t.Fatalf("activation Draining=%+v, want retired Query Group %s", activation.Draining, retired)
	}
	if _, stillOwned := bundle.runners[retired]; !stillOwned {
		t.Fatalf("retired Query Group %s was removed before Progress reached %d", retired, retiredBoundary)
	}

	clock.Store((int64(retiredBoundary) + int64((30*time.Minute)/time.Second)) * 1000)
	result, attempted, err := settledRunner(t, bundle, retired).RunOne(ctx)
	if err != nil || !attempted || !result.Completed ||
		result.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) {
		t.Fatalf("RunOne(expired retired backlog) = (%+v, %t, %v)", result, attempted, err)
	}
	if uqCalls.Load() != 0 {
		t.Fatalf("expired retired backlog issued %d UQ calls, want query-free finalization", uqCalls.Load())
	}
	completed, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: retired})
	if err != nil || completed.Status != execution.ProgressFound || completed.Progress == nil ||
		completed.Progress.NextSlot != retiredBoundary || completed.Progress.UnfinishedSlot != nil ||
		completed.Progress.CurrentOrRecentGap == nil ||
		completed.Progress.CurrentOrRecentGap.Kind != execution.CompletionSnapshotUnavailable {
		t.Fatalf("retired Progress=%+v error=%v, want query-free completion at boundary %d", completed, err, retiredBoundary)
	}
}

func TestProductionPhaseTwoBundleSharesOneProcessRecoveryPermitBudgetAcrossOwnedQueryGroups(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	// Scheduler time is frozen, but the real HTTP transport uses wall-clock
	// context deadlines. Keep fixture deadlines ahead of setup/race overhead;
	// the logical one-second Slot and 500ms recovery budget stay unchanged.
	base := time.Now().Add(time.Minute).Unix()
	var clock atomic.Int64
	clock.Store(time.Unix(base, 0).UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	var uqCalls atomic.Int64
	var inflight atomic.Int64
	var maxInflight atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		call := uqCalls.Add(1)
		current := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			maximum := maxInflight.Load()
			if current <= maximum || maxInflight.CompareAndSwap(maximum, current) {
				break
			}
		}
		switch call {
		case 1:
			close(firstEntered)
			<-releaseFirst
		case 2:
			close(secondEntered)
		}
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"shared-permit","is_partial":false,"result_table_id":[]}`))
	}))
	defer func() {
		release()
		uqServer.Close()
	}()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-shared-query-permits"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(500 * time.Millisecond)
	cfg.PhaseTwo.Scheduler.ProcessQueryPermits = 2
	cfg.PhaseTwo.Scheduler.RecoveryQueryPermits = 1
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	queued := make(chan struct{}, 1)
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				if observation.Stage == observability.StageQueryAdmission && observation.Result == observability.ResultStarted &&
					observation.Operation == observability.OperationReplay && observation.QueryPermit != nil &&
					observation.QueryPermit.QueueKind == observability.QueryQueueRecovery && observation.QueryPermit.RecoveryWaiting > 0 {
					select {
					case queued <- struct{}{}:
					default:
					}
				}
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		if err := bundle.Shutdown(ctx); err != nil {
			t.Errorf("phase-two production Shutdown() error = %v", err)
		}
	}()
	defer release()
	productionOwnership := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	if productionOwnership.flights == nil {
		t.Fatal("production ownership has no process-wide FlightCoordinator")
	}
	bundle.mu.RLock()
	runnerCount := len(bundle.runners)
	bundle.mu.RUnlock()
	if runnerCount != 2 {
		t.Fatalf("production runners = %d, want two owned Query Groups", runnerCount)
	}
	clock.Store(time.Unix(base, 0).Add(500 * time.Millisecond).UnixMilli())

	tickDone := make(chan error, 1)
	go func() { tickDone <- runScheduledOnceSettled(t, ctx, bundle) }()
	select {
	case <-firstEntered:
	case err := <-tickDone:
		t.Fatalf("production tick returned before first UQ: %v", err)
	case <-testwait.Expired(t):
		t.Fatal("first owned Query Group did not enter UQ")
	}
	select {
	case <-queued:
		// Both complete Runners can progress, but only one physical recovery
		// Query enters UQ; R is enforced at this shared inner boundary.
	case <-secondEntered:
		t.Fatal("owned Query Groups used copied recovery permit budgets or bypassed recovery-aware SlotSource")
	case <-testwait.Expired(t):
		t.Fatal("replay sibling did not reach the shared query-permit queue")
	}
	release()
	if err := <-tickDone; err != nil {
		t.Fatalf("production tick error = %v", err)
	}
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("second production tick error = %v", err)
	}
	if uqCalls.Load() != 2 || maxInflight.Load() != 1 {
		t.Fatalf("process UQ calls/max inflight = %d/%d, want 2/1", uqCalls.Load(), maxInflight.Load())
	}
}

func TestProductionPhaseTwoBundleCommitsBudgetExhaustedRecoveryCompletionWithoutUQ(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := phaseTwoClockAhead(1)
	var clock atomic.Int64
	clock.Store(time.Unix(base, 0).UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unexpected","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-budget-completion"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(900 * time.Millisecond)
	cfg.PhaseTwo.Scheduler.ProcessQueryPermits = 2
	cfg.PhaseTwo.Scheduler.RecoveryQueryPermits = 1
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	var observationsMu sync.Mutex
	var observations []observability.Observation
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observationsMu.Lock()
				defer observationsMu.Unlock()
				observations = append(observations, observation)
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	productionOwnership := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	holder, err := productionOwnership.flights.AcquireQueryPermit(ctx,
		execution.SlotIdentity{QueryGroup: "recovery-holder", EvaluationTime: execution.EvaluationTime(base)},
		execution.OperationReplay, now().Add(time.Minute))
	if err != nil {
		t.Fatalf("hold process recovery permit: %v", err)
	}
	defer func() {
		holder.Release()
		if err := bundle.Shutdown(ctx); err != nil {
			t.Errorf("phase-two production Shutdown() error = %v", err)
		}
	}()

	clock.Store(time.Unix(base, 0).Add(500 * time.Millisecond).UnixMilli())
	for tick := 1; tick <= 2; tick++ {
		if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
			t.Fatalf("budget-exhausted production tick %d error = %v", tick, err)
		}
	}
	if uqCalls.Load() != 0 {
		t.Fatalf("budget-exhausted completion issued %d UQ calls", uqCalls.Load())
	}
	for _, queryGroup := range bundle.queryGroups {
		progress := loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroup)
		if progress.LastCompletionKind != execution.CompletionUnavailable || progress.LastFullSlot != 0 ||
			progress.NextSlot != execution.EvaluationTime(base+1) || progress.CurrentOrRecentGap == nil ||
			progress.CurrentOrRecentGap.ReasonCode != execution.ReasonCode(contract.ReasonExecutionBudgetExhausted) {
			t.Fatalf("budget-exhausted Query Group %s Progress=%+v", queryGroup, progress)
		}
	}
	observationsMu.Lock()
	defer observationsMu.Unlock()
	queryCompleted, slotCompleted := 0, 0
	for _, observation := range observations {
		if observation.ReasonCode != observability.ReasonCode(contract.ReasonExecutionBudgetExhausted) {
			continue
		}
		switch observation.Stage {
		case observability.StageQueryCompleted:
			queryCompleted++
		case observability.StageSlotCompleted:
			slotCompleted++
		}
	}
	if queryCompleted == 0 || slotCompleted == 0 {
		t.Fatalf("budget completion observations query/slot=%d/%d", queryCompleted, slotCompleted)
	}
}

func TestProductionPhaseTwoBundleLetsNormalUseRemainingProcessPermitDuringRecovery(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := phaseTwoClockAhead(1)
	var clock atomic.Int64
	// Keep the configured one-millisecond readiness boundary due without
	// changing the integer-second Slot identities exercised below.
	clock.Store(time.Unix(base, 0).Add(2 * time.Millisecond).UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var setup atomic.Bool
	setup.Store(true)
	recoveryEntered := make(chan struct{})
	normalEntered := make(chan struct{})
	releaseQueries := make(chan struct{})
	var recoveryOnce, normalOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseQueries) }) }
	var recoveryCalls, normalCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		memoryQuery := bytes.Contains(body, []byte("system.mem"))
		if !setup.Load() {
			if memoryQuery {
				normalCalls.Add(1)
				normalOnce.Do(func() { close(normalEntered) })
				select {
				case <-recoveryEntered:
				case <-releaseQueries:
				}
			} else {
				recoveryCalls.Add(1)
				recoveryOnce.Do(func() { close(recoveryEntered) })
				<-releaseQueries
			}
		}
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"normal-recovery-isolation","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-normal-recovery-isolation"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Scheduler.ProcessQueryPermits = 2
	cfg.PhaseTwo.Scheduler.RecoveryQueryPermits = 1
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	var observationsMu sync.Mutex
	var observations []observability.Observation
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observationsMu.Lock()
				defer observationsMu.Unlock()
				observations = append(observations, observation)
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		release()
		if err := bundle.Shutdown(ctx); err != nil {
			t.Errorf("phase-two production Shutdown() error = %v", err)
		}
	}()

	productionOwnership := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := productionOwnership.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
	}
	normalRunner := settledRunner(t, bundle, queryGroupsByStrategy["1002"])
	// The preparation has to have been answered, not only attempted: a round
	// that timed out before its query was sent leaves this Query Group's Slot
	// to the tick below as well, and the tick then waits on a recovery query
	// that never comes instead of saying why.
	prepared, attempted, runErr := normalRunner.RunOne(ctx)
	if runErr != nil || !attempted || !prepared.Completed || prepared.Result != observability.ResultSuccess {
		t.Fatalf("prepare normal Query Group = (%+v, attempted %t, %v), want its Slot answered", prepared, attempted, runErr)
	}
	setup.Store(false)
	observationsMu.Lock()
	observations = nil
	observationsMu.Unlock()
	clock.Store(time.Unix(base+1, 0).Add(2 * time.Millisecond).UnixMilli())

	tickDone := make(chan error, 1)
	go func() { tickDone <- runScheduledOnceSettled(t, ctx, bundle) }()
	waitSignal(t, recoveryEntered, "recovery Query Group UQ")
	waitSignal(t, normalEntered, "normal Query Group UQ while recovery is inflight")
	release()
	if err := <-tickDone; err != nil {
		t.Fatalf("production tick error = %v", err)
	}
	if recoveryCalls.Load() != 1 || normalCalls.Load() != 1 {
		t.Fatalf("single production tick recovery/normal UQ calls = %d/%d, want 1/1",
			recoveryCalls.Load(), normalCalls.Load())
	}
	observationsMu.Lock()
	defer observationsMu.Unlock()
	admitted := make(map[observability.Operation]int)
	for _, observation := range observations {
		if observation.Stage == observability.StageQueryAdmission && observation.Result == observability.ResultSuccess {
			admitted[observation.Operation]++
		}
	}
	if admitted[observability.OperationReplay] == 0 || admitted[observability.OperationNormal] == 0 {
		t.Fatalf("query permit admissions by operation = %v, want replay and normal", admitted)
	}
}

func TestProductionPhaseTwoBundleCompletesIncompleteAccessWithoutStoppingHealthyQueryGroupAndRecovers(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := time.Now().Add(2 * time.Second).Unix()
	var clock atomic.Int64
	clock.Store(base)
	// Keep the one-millisecond readiness boundary due while retaining the same
	// integer-second Slot identity used by this recovery test.
	now := func() time.Time { return time.Unix(clock.Load(), 0).Add(2 * time.Millisecond) }
	var cpuAttempts atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		var payload struct {
			QueryList []struct {
				TableID string `json:"table_id"`
			} `json:"query_list"`
			EndTime      string `json:"end_time"`
			NotTimeAlign bool   `json:"not_time_align"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.QueryList) != 1 {
			t.Errorf("decode UQ request: payload=%+v error=%v", payload, err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		end, err := strconv.ParseInt(payload.EndTime, 10, 64)
		if err != nil {
			t.Errorf("parse end_time %q: %v", payload.EndTime, err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		end = askedWindowEnd(end, payload.NotTimeAlign)
		body := `{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["127.0.0.1"],"values":[[` +
			strconv.FormatInt((end-1)*1000, 10) + `,95]]}],"status":null,"trace_id":"g3b-recovered","is_partial":false,"result_table_id":[]}`
		if payload.QueryList[0].TableID == "system.cpu" {
			switch cpuAttempts.Add(1) {
			case 1:
				body = `{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["127.0.0.1"],"values":[[` +
					strconv.FormatInt((end-1)*1000, 10) + `,95]]}],"status":{"code":"QUERY_TS_PARTIAL","message":"one route failed"},"trace_id":"g3b-partial","is_partial":false,"result_table_id":[]}`
			case 2:
				writer.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		_, _ = writer.Write([]byte(body))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-access-recovery"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	events := &recordingPhaseTwoEventSink{}
	var fatal atomic.Bool
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				if observation.Stage == observability.Stage(observability.StageFatal) {
					fatal.Store(true)
				}
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) { return events, nil }),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		if err := bundle.Shutdown(ctx); err != nil {
			t.Errorf("phase-two production Shutdown() error = %v", err)
		}
	}()

	productionOwnership := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := productionOwnership.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
	}

	clock.Store(base)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("runScheduledOnce(partial sibling) error = %v", err)
	}
	failed := loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroupsByStrategy["1001"])
	healthy := loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroupsByStrategy["1002"])
	if failed.LastCompletionKind != execution.CompletionPartialGap || failed.LastFullSlot != 0 ||
		failed.CurrentOrRecentGap == nil || failed.CurrentOrRecentGap.ReasonCode != execution.ReasonCode(contract.ReasonQueryPartial) {
		t.Fatalf("partial Query Group Progress=%+v gap=%+v", failed, failed.CurrentOrRecentGap)
	}
	if healthy.LastFullSlot != execution.EvaluationTime(base) || healthy.LastCompletionKind != execution.CompletionFull {
		t.Fatalf("healthy Query Group Progress=%+v", healthy)
	}
	// What came is judged, and no marker keeps the round after from it.
	eventsOf1001 := func() (count int) {
		for _, event := range events.snapshot() {
			if event.PlanRef.StrategyID == "1001" {
				count++
			}
		}
		return count
	}
	if keys, err := redisClient.Keys(ctx, cfg.Redis.StatePrefix+":gap:v2:*:*:1001:*").Result(); err != nil || len(keys) != 0 {
		t.Fatalf("partial Query Group markers %v error %v, want none", keys, err)
	}
	sentInPart := eventsOf1001()
	if sentInPart == 0 {
		t.Fatal("what came of the PARTIAL round crosses the threshold and was not sent")
	}

	clock.Store(base + 1)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("runScheduledOnce(unavailable sibling) error = %v", err)
	}
	failed = loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroupsByStrategy["1001"])
	healthy = loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroupsByStrategy["1002"])
	if failed.LastCompletionKind != execution.CompletionUnavailable || failed.LastFullSlot != 0 ||
		failed.CurrentOrRecentGap == nil || failed.CurrentOrRecentGap.ReasonCode != execution.ReasonCode(contract.ReasonQueryUnavailable) {
		t.Fatalf("unavailable Query Group Progress=%+v gap=%+v", failed, failed.CurrentOrRecentGap)
	}
	if healthy.LastFullSlot != execution.EvaluationTime(base+1) || healthy.LastCompletionKind != execution.CompletionFull {
		t.Fatalf("healthy Query Group Progress after unavailable sibling=%+v", healthy)
	}

	clock.Store(base + 2)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("runScheduledOnce(recovered sibling) error = %v", err)
	}
	// A period of a second leaves no time to ask for the round lost before it:
	// this one is asked again a second later, and judged then without it.
	clock.Store(base + 3)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("runScheduledOnce(recovered sibling, asked again) error = %v", err)
	}
	recovered := loadPhaseTwoProgress(t, ctx, productionOwnership, queryGroupsByStrategy["1001"])
	if recovered.LastFullSlot != execution.EvaluationTime(base+2) ||
		recovered.LastCompletionKind != execution.CompletionFull || recovered.NextSlot != execution.EvaluationTime(base+3) {
		t.Fatalf("recovered Query Group Progress=%+v", recovered)
	}
	foundRecoveredEvent := eventsOf1001() > sentInPart
	if !foundRecoveredEvent || fatal.Load() || len(bundle.runners) != 2 {
		t.Fatalf("recovery event=%t fatal=%t runners=%d", foundRecoveredEvent, fatal.Load(), len(bundle.runners))
	}
}

func installTwoPhaseTwoStrategies(t *testing.T, ctx context.Context, redisClient *redis.Client) {
	t.Helper()
	raw, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	var firstStrategy map[string]any
	if err := json.Unmarshal(raw, &firstStrategy); err != nil {
		t.Fatal(err)
	}
	firstItem := firstStrategy["items"].([]any)[0].(map[string]any)
	firstItem["query_configs"].([]any)[0].(map[string]any)["agg_interval"] = 1
	first, err := json.Marshal(firstStrategy)
	if err != nil {
		t.Fatal(err)
	}
	var second map[string]any
	if err := json.Unmarshal(first, &second); err != nil {
		t.Fatal(err)
	}
	second["id"] = 1002
	item := second["items"].([]any)[0].(map[string]any)
	item["id"], item["query_md5"] = 12, "g3b-access-healthy-query-md5"
	item["query_configs"].([]any)[0].(map[string]any)["result_table_id"] = "system.mem"
	encoded, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{
		"alarm-config.strategy_ids":  `[1001,1002]`,
		"alarm-config.strategy_1001": first,
		"alarm-config.strategy_1002": encoded,
	} {
		if err := redisClient.Set(ctx, key, value, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func loadPhaseTwoProgress(
	t *testing.T,
	ctx context.Context,
	production *productionPhaseTwoOwnership,
	queryGroup execution.QueryGroupIdentity,
) execution.ScheduleProgress {
	t.Helper()
	loaded, err := production.dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: queryGroup})
	if err != nil || loaded.Status != execution.ProgressFound || loaded.Progress == nil {
		t.Fatalf("Query Group %s Progress=%+v error=%v", queryGroup, loaded, err)
	}
	return *loaded.Progress
}

type recordingPhaseTwoEventSink struct {
	mu       sync.Mutex
	events   []contract.TriggerEventV1
	closed   bool
	protocol *enginekafka.ProtocolNegotiation
	// delay is how long each batch's write takes, in nanoseconds.
	delay atomic.Int64
	// refuse, set, is the error a batch is not written for, nil for one
	// that is.
	refuse func(events []contract.TriggerEventV1) error
}

func (s *recordingPhaseTwoEventSink) ConfigureStandardOutput(enginekafka.StandardEventConverter) error {
	return nil
}

func (s *recordingPhaseTwoEventSink) ConfigureLegacyOutput(enginekafka.LegacyEventConverter, string, int) error {
	return nil
}

// protocol is what the fake reports as its agreement with its brokers; nil,
// the default, is a sink that asked nobody.
func (s *recordingPhaseTwoEventSink) ProtocolNegotiation() *enginekafka.ProtocolNegotiation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.protocol
}

type selectiveRetryablePhaseTwoEventSink struct {
	mu               sync.Mutex
	failedStrategyID string
	attempted        map[string]int
	acknowledged     map[string]int
	closed           bool
}

func (s *selectiveRetryablePhaseTwoEventSink) ConfigureStandardOutput(enginekafka.StandardEventConverter) error {
	return nil
}

func (s *selectiveRetryablePhaseTwoEventSink) ConfigureLegacyOutput(enginekafka.LegacyEventConverter, string, int) error {
	return nil
}

func (s *selectiveRetryablePhaseTwoEventSink) ProtocolNegotiation() *enginekafka.ProtocolNegotiation {
	return nil
}

func (sink *selectiveRetryablePhaseTwoEventSink) WriteBatch(_ context.Context, events []contract.TriggerEventV1) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.attempted == nil {
		sink.attempted = make(map[string]int)
		sink.acknowledged = make(map[string]int)
	}
	for index := range events {
		if _, err := contract.EncodeTriggerEventV1(&events[index]); err != nil {
			return err
		}
		strategyID := events[index].PlanRef.StrategyID
		sink.attempted[strategyID]++
		if strategyID == sink.failedStrategyID {
			return &retryablePhaseTwoEventError{err: errors.New("broker ACK unavailable")}
		}
	}
	for index := range events {
		sink.acknowledged[events[index].PlanRef.StrategyID]++
	}
	return nil
}

func (sink *selectiveRetryablePhaseTwoEventSink) Shutdown(context.Context) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.closed = true
	return nil
}

func (sink *selectiveRetryablePhaseTwoEventSink) Close() error {
	return sink.Shutdown(context.Background())
}

func (sink *selectiveRetryablePhaseTwoEventSink) snapshot() (map[string]int, map[string]int) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	attempted := make(map[string]int, len(sink.attempted))
	acknowledged := make(map[string]int, len(sink.acknowledged))
	for strategyID, count := range sink.attempted {
		attempted[strategyID] = count
	}
	for strategyID, count := range sink.acknowledged {
		acknowledged[strategyID] = count
	}
	return attempted, acknowledged
}

type retryablePhaseTwoEventError struct{ err error }

func (err *retryablePhaseTwoEventError) Error() string { return err.err.Error() }

func (err *retryablePhaseTwoEventError) Unwrap() error { return err.err }

func (err *retryablePhaseTwoEventError) RetryableOutputDependency() {}

type recordingPhaseTwoQueryGroupRuntime struct {
	next phaseTwoQueryGroupRuntime
	mu   sync.Mutex

	result    execution.SlotExecutionResult
	attempted bool
	err       error
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) RunOne(ctx context.Context) (execution.SlotExecutionResult, bool, error) {
	result, attempted, err := runtime.next.RunOne(ctx)
	runtime.mu.Lock()
	runtime.result = result
	runtime.attempted = attempted
	runtime.err = err
	runtime.mu.Unlock()
	return result, attempted, err
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) RunOneAdmitted(
	ctx context.Context,
	admission scheduler.ExecutionAdmission,
) (execution.SlotExecutionResult, bool, bool, error) {
	result, attempted, admissionDenied, err := runtime.next.RunOneAdmitted(ctx, admission)
	runtime.mu.Lock()
	runtime.result = result
	runtime.attempted = attempted
	runtime.err = err
	runtime.mu.Unlock()
	return result, attempted, admissionDenied, err
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) NextReadyAt() time.Time {
	return runtime.next.NextReadyAt()
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) NextDeadline() time.Time { return time.Time{} }

func (runtime *recordingPhaseTwoQueryGroupRuntime) DueBound() scheduler.RunnerDueBound {
	return scheduler.RunnerDueBound{}
}

func (*recordingPhaseTwoQueryGroupRuntime) HeldEpochs() (uint64, uint64) { return 0, 0 }

func (*recordingPhaseTwoQueryGroupRuntime) DeclineHung(time.Time, time.Duration) (string, time.Time, bool) {
	return "", time.Time{}, false
}

func (*recordingPhaseTwoQueryGroupRuntime) ExecutionDeadline() time.Time { return time.Time{} }

func (runtime *recordingPhaseTwoQueryGroupRuntime) MaintainLease(ctx context.Context, interval, ttl time.Duration) error {
	return runtime.next.MaintainLease(ctx, interval, ttl)
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) Release(ctx context.Context) error {
	return runtime.next.Release(ctx)
}

func (runtime *recordingPhaseTwoQueryGroupRuntime) snapshot() (execution.SlotExecutionResult, bool, error) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return runtime.result, runtime.attempted, runtime.err
}

func (sink *recordingPhaseTwoEventSink) WriteBatch(_ context.Context, events []contract.TriggerEventV1) error {
	for index := range events {
		if _, err := contract.EncodeTriggerEventV1(&events[index]); err != nil {
			return err
		}
	}
	time.Sleep(time.Duration(sink.delay.Load())) // fixed-wait: how long the brokers take to acknowledge a batch
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.refuse != nil {
		if err := sink.refuse(events); err != nil {
			return err
		}
	}
	sink.events = append(sink.events, events...)
	return nil
}

func (sink *recordingPhaseTwoEventSink) Shutdown(context.Context) error {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.closed = true
	return nil
}

func (sink *recordingPhaseTwoEventSink) Close() error { return sink.Shutdown(context.Background()) }

func (sink *recordingPhaseTwoEventSink) snapshot() []contract.TriggerEventV1 {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return append([]contract.TriggerEventV1(nil), sink.events...)
}

func (sink *recordingPhaseTwoEventSink) isClosed() bool {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return sink.closed
}

func assertObservedOrder(t *testing.T, got, want []observability.Stage) {
	t.Helper()
	index := 0
	for _, stage := range got {
		if index < len(want) && stage == want[index] {
			index++
		}
	}
	if index != len(want) {
		t.Fatalf("observation order = %v, missing ordered suffix %v", got, want[index:])
	}
}

// startPhaseTwoRedis starts a redis-server for this test and hands back a
// client of it. redistest.Start checks the server on the port is the one it
// started - between finding a port free and redis-server binding it, another
// fixture on the machine may take it - and tries another port when it is not.
func startPhaseTwoRedis(t *testing.T) (string, *redis.Client) {
	t.Helper()
	server := redistest.Start(t)
	client := redis.NewClient(&redis.Options{
		Addr: server.Addr, DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second,
	})
	t.Cleanup(func() { _ = client.Close() })
	return server.Addr, client
}

// The Snapshot body is transferred once per revision by a complete verified
// read; every later RunOne validates it with small epoch and length probes.
// Activation and Schedule timeline bodies are transferred once per activation
// header; every authorization still probes the live header.
func TestProductionRunOneReadsControlBodiesOncePerRevisionAndVersion(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	installTwoPhaseTwoStrategies(t, ctx, redisClient)

	base := time.Now().Unix() + 3
	var clock atomic.Int64
	clock.Store(base * 1000)
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var uqCalls atomic.Int64
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		uqCalls.Add(1)
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"g3b-snapshot-isolation","is_partial":false,"result_table_id":[]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-g3b-snapshot-qg-isolation"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(100 * time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(10 * time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(time.Hour)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)

	events := &recordingPhaseTwoEventSink{}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: now, HTTPClient: uqServer.Client(),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) { return events, nil }),
		},
	)
	if err != nil {
		t.Fatalf("openProductionPhaseTwoBundleWithDependencies() error = %v", err)
	}
	if err := redisClient.ConfigSet(ctx, "slowlog-log-slower-than", "0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.ConfigSet(ctx, "slowlog-max-len", "2048").Err(); err != nil {
		t.Fatal(err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("phase-two production Start() error = %v", err)
	}
	defer func() {
		if shutdownErr := bundle.Shutdown(ctx); shutdownErr != nil {
			t.Errorf("phase-two production Shutdown() error = %v", shutdownErr)
		}
	}()
	if len(bundle.queryGroups) != 2 || len(bundle.runners) != 2 {
		t.Fatalf("initial Query Groups/runners = %v/%d, want two", bundle.queryGroups, len(bundle.runners))
	}

	production := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	queryGroupsByStrategy := make(map[string]execution.QueryGroupIdentity, 2)
	var snapshotRevision execution.SnapshotRevision
	for _, queryGroup := range bundle.queryGroups {
		schedule, scheduleErr := production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroup)
		if scheduleErr != nil || len(schedule.Plans) != 1 {
			t.Fatalf("Query Group %s schedule=%+v error=%v", queryGroup, schedule, scheduleErr)
		}
		queryGroupsByStrategy[schedule.Plans[0].Identity.StrategyID] = queryGroup
		snapshotRevision = schedule.Segment.Publication.SnapshotRevision
	}
	catalogPrefix := productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "catalog")
	snapshotKey := catalogPrefix + ":snapshot:" + string(snapshotRevision)
	epochKey := catalogPrefix + ":snapshot_epoch:" + string(snapshotRevision)
	activationKey := catalogPrefix + ":activation"
	headerKey := catalogPrefix + ":activation_header"
	timelinePrefix := catalogPrefix + ":schedule_timeline:"
	repository, ok := bundle.dependencies.Control.(*productionPhaseTwoControl).dependencies.Repository.(*controlplane.RedisCatalogRepository)
	if !ok {
		t.Fatal("production control repository is not the Redis catalog repository")
	}
	// Count actual body deliveries, including GET inside bounded-read Lua; the
	// outer EVAL and STRLEN are not additional payload deliveries.
	countCommands := func(entries []redis.SlowLog, lastID int64, key string, prefixMatch bool, commands ...string) int {
		count := 0
		for _, entry := range entries {
			if entry.ID <= lastID || len(entry.Args) < 2 {
				continue
			}
			matched := entry.Args[1] == key
			if prefixMatch {
				matched = strings.HasPrefix(entry.Args[1], key)
			}
			if !matched {
				continue
			}
			for _, command := range commands {
				if strings.EqualFold(entry.Args[0], command) {
					count++
					break
				}
			}
		}
		return count
	}
	startEntries, err := redisClient.SlowLogGet(ctx, 2048).Result()
	if err != nil {
		t.Fatal(err)
	}
	startBodyReads := countCommands(startEntries, -1, snapshotKey, false, "get", "mget")
	snapshotBytes, err := redisClient.StrLen(ctx, snapshotKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	activationBytes, err := redisClient.StrLen(ctx, activationKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	headerBytes, err := redisClient.StrLen(ctx, headerKey).Result()
	if err != nil {
		t.Fatal(err)
	}
	statsBefore := repository.ControlReadCacheStats()
	clock.Store((base + 1) * 1000)
	for _, strategyID := range []string{"1002", "1001"} {
		before, err := redisClient.SlowLogGet(ctx, 1).Result()
		if err != nil {
			t.Fatal(err)
		}
		lastID := int64(-1)
		if len(before) > 0 {
			lastID = before[0].ID
		}
		// The round is asserted as a settled one: its lease at the record's
		// timeline revision, so every read carries a hint the timeline bears.
		requireSettledView(t, ctx, bundle)
		hintedBefore := repository.ControlReadCacheStats().HintedTimeline
		var result execution.SlotExecutionResult
		var attempted bool
		if strategyID == "1002" {
			result, attempted, err = settledRunner(t, bundle, queryGroupsByStrategy[strategyID]).RunOne(ctx)
		} else {
			var denied bool
			result, attempted, denied, err = settledRunner(t, bundle, queryGroupsByStrategy[strategyID]).RunOneAdmitted(ctx, func(execution.Operation) (func(), bool) { return func() {}, true })
			if denied {
				t.Fatal("denied")
			}
		}
		if err != nil || !attempted || !result.Completed {
			t.Fatal(result, attempted, err)
		}
		entries, err := redisClient.SlowLogGet(ctx, 2048).Result()
		if err != nil {
			t.Fatal(err)
		}
		bodyReads := countCommands(entries, lastID, snapshotKey, false, "get", "mget")
		// The slowlog truncates arguments beyond 128 bytes; the epoch key with
		// its revision digest exceeds that, so match it by prefix.
		epochProbes := countCommands(entries, lastID, epochKey[:len(catalogPrefix)+len(":snapshot_epoch:")], true, "get")
		lengthProbes := countCommands(entries, lastID, snapshotKey, false, "strlen")
		objectReads := countCommands(entries, lastID, catalogPrefix+":qgobj:", true, "get") +
			countCommands(entries, lastID, catalogPrefix+":outctx:", true, "get")
		activationBodyReads := countCommands(entries, lastID, activationKey, false, "get")
		headerProbes := countCommands(entries, lastID, headerKey, false, "get")
		timelineBodyReads := countCommands(entries, lastID, timelinePrefix, true, "get")
		// The Segment names its content, so the Snapshot is neither read nor
		// probed; the Query Group's object and its Plan's context are read
		// once on the first touch of the Query Group and never again.
		if bodyReads != 0 || epochProbes != 0 || lengthProbes != 0 || objectReads > 2 {
			t.Fatalf("RunOne(%s) Snapshot body reads=%d epoch probes=%d length probes=%d object reads=%d, want the Snapshot untouched and at most one object and one context read (Start read the body %d times)",
				strategyID, bodyReads, epochProbes, lengthProbes, objectReads, startBodyReads)
		}
		// Guard and Progress re-read the activation before acting; each re-read
		// probes the live header and transfers no activation body.
		// Batch 4b of decision-016: a Query Group executed from the installed
		// view reads its timeline by the revision the record and the view
		// agree on and its activation from that timeline, so a RunOne
		// probes the activation header zero times. Under batch 4a and before,
		// the same round probed it at least twice; that number is what
		// batch 4 was built to take away, so it is asserted gone rather than
		// merely allowed to fall.
		// A stale hint is answered through the header by design (one probe,
		// never a wrong Segment); on a settled round there is none, so a
		// probe is named by where it came from: a hint the timeline did not
		// bear (refreshes), or a command of another goroutine in the window.
		hintedAfter := repository.ControlReadCacheStats().HintedTimeline
		if hintedAfter.Refreshes != hintedBefore.Refreshes {
			t.Fatalf("RunOne(%s) carried %d hints the timeline did not bear after the view settled", strategyID,
				hintedAfter.Refreshes-hintedBefore.Refreshes)
		}
		if activationBodyReads != 0 || headerProbes != 0 {
			var window []string
			for _, entry := range entries {
				if entry.ID > lastID {
					window = append(window, fmt.Sprint(entry.Args))
				}
			}
			t.Fatalf("RunOne(%s) activation body reads=%d header probes=%d, want 0 body reads and 0 probes: a Query Group "+
				"executed from the view reads no activation header; no stale hint, so the commands in the window name the reader: %v",
				strategyID, activationBodyReads, headerProbes, window)
		}
		if timelineBodyReads > 1 {
			t.Fatalf("RunOne(%s) timeline body reads=%d, want at most the first touch of this Query Group", strategyID, timelineBodyReads)
		}
		timelineBytes, err := redisClient.StrLen(ctx, timelinePrefix+string(queryGroupsByStrategy[strategyID])).Result()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("RunOne(%s): body sizes snapshot=%d activation=%d timeline=%d bytes; transferred bodies snapshot=%d activation=%d timeline=%d; probes: %d header x %d bytes, %d epoch, %d length (each probe replaces one activation or timeline body read)",
			strategyID, snapshotBytes, activationBytes, timelineBytes, bodyReads, activationBodyReads, timelineBodyReads,
			headerProbes, headerBytes, epochProbes, lengthProbes)
	}
	statsAfter := repository.ControlReadCacheStats()
	// The activation cache is not consulted at all by a hinted round: the
	// two RunOnes leave its hits where they were and the hinted timeline
	// object is what moved.
	if statsAfter.Activation.Hits != statsBefore.Activation.Hits ||
		statsAfter.Activation.Refreshes != statsBefore.Activation.Refreshes ||
		statsAfter.HintedTimeline.Hits+statsAfter.HintedTimeline.Misses <= statsBefore.HintedTimeline.Hits+statsBefore.HintedTimeline.Misses {
		t.Fatalf("cache stats before=%+v after=%+v, want the activation cache untouched and hinted timeline reads during two RunOnes", statsBefore, statsAfter)
	}
	beforeDeferredCalls := uqCalls.Load()
	beforeDeferred, err := redisClient.SlowLogGet(ctx, 1).Result()
	if err != nil {
		t.Fatal(err)
	}
	deferredLastID := int64(-1)
	if len(beforeDeferred) > 0 {
		deferredLastID = beforeDeferred[0].ID
	}
	// The next round, before its read: the source answers it not due and
	// names the read, so no Slot is frozen and nothing is queried.
	deferredResult, deferredAttempted, err := settledRunner(t, bundle, queryGroupsByStrategy["1002"]).RunOne(ctx)
	if err != nil || deferredAttempted || deferredResult.Completed || uqCalls.Load() != beforeDeferredCalls {
		t.Fatalf("expected the next round answered not due before its read, without a Query: %+v attempted=%v %v calls=%d",
			deferredResult, deferredAttempted, err, uqCalls.Load())
	}
	deferredEntries, err := redisClient.SlowLogGet(ctx, 2048).Result()
	if err != nil {
		t.Fatal(err)
	}
	if reads := countCommands(deferredEntries, deferredLastID, snapshotKey, false, "get", "mget") +
		countCommands(deferredEntries, deferredLastID, activationKey, false, "get") +
		countCommands(deferredEntries, deferredLastID, timelinePrefix, true, "get"); reads != 0 {
		t.Fatalf("second RunOne of the same Query Group transferred %d control bodies, want 0", reads)
	}
	// The Snapshot facts are lost as a whole - the body and the catalog
	// object the Segment names - and this process has not kept the object.
	// The round at the read cannot freeze its Slot without them: the source
	// answers a retry, and nothing is queried. A Slot frozen before they were
	// lost re-enters as SNAPSHOT_RETRY_PENDING instead, which the production
	// query-free finalization cases cover; no round is frozen before its read
	// to make that case here.
	deferredSchedule, err := production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, queryGroupsByStrategy["1002"])
	if err != nil || deferredSchedule.Segment.ObjectDigest == "" {
		t.Fatalf("deferred Query Group schedule=(%+v, %v), want a Segment naming its object", deferredSchedule.Segment, err)
	}
	if err := redisClient.Del(ctx, snapshotKey, catalogPrefix+":qgobj:"+string(deferredSchedule.Segment.ObjectDigest)).Err(); err != nil {
		t.Fatal(err)
	}
	if err := repository.ConfigureObjectCache(1, 1); err != nil {
		t.Fatal(err)
	}
	// At the read: the bound is the second before the one the read falls in,
	// so the whole second after that is past it.
	bound := bundle.runners[queryGroupsByStrategy["1002"]].runner.DueBound().NotDueUntilUnix
	if bound == 0 {
		t.Fatal("the round before its read left no bound naming it")
	}
	clock.Store((bound + 2) * 1000)
	reentry, _, err := settledRunner(t, bundle, queryGroupsByStrategy["1002"]).RunOne(ctx)
	if err != nil || reentry.Completed || reentry.ReasonCode != execution.ReasonCode(contract.ReasonSlotSourceRetry) || uqCalls.Load() != beforeDeferredCalls {
		t.Fatalf("round at the read with the Snapshot facts lost: result=%+v error=%v clock=%v, want a source retry and no Query", reentry, err, now())
	}
}

// phaseTwoClockAhead is the first multiple of period at least a minute ahead
// of the real clock, for a case that freezes its injected clock there.
//
// It is the contract phaseTwoProductionExternalDependencies.Now states: an
// injected clock only ever goes ahead of the real one, because a Slot's query
// deadline is derived from it and measured against the real clock. A base
// taken from the current second, or rounded down to a period, leaves a
// strategy on a one-second interval about a second before its deadline is in
// the real past. Under the whole suite with the race detector that second is
// gone before the query is sent: the round completes as QUERY_TIMEOUT without
// reaching the query backend, a case waiting for the query waits until its
// bound, and a case asserting that no query was made passes without the
// query ever having had the chance. A minute is several times the longest
// such case takes.
func phaseTwoClockAhead(period int64) int64 {
	start := time.Now().Unix() + 60
	return start + (period-start%period)%period
}

// phaseTwoQueryableSlotBoundary picks the Slot boundary these production tests
// freeze their clock at.
//
// It is the next boundary, not the one just passed, and the difference is not
// cosmetic. The frozen Slot's query deadline is derived from the clock the test
// injects, and the UQ client turns that deadline into a context deadline -
// which the runtime measures against the real clock, not the injected one. A
// base taken from the boundary just passed therefore stays usable only while
// real time is still inside that period: a run that starts in the last second
// of one issues no query at all, because the deadline it computes is already in
// the real past. That is one second in three hundred, which is how a suite that
// starts its run wherever it happens to start fails a few runs in a hundred.
//
// Anchoring to the next boundary puts every clock-derived deadline a full
// period into the real future, so where in a period the run starts stops
// mattering. Nothing else about the Slot changes: it is still a boundary, and
// the test still advances the injected clock past it to make the Slot due.
func phaseTwoQueryableSlotBoundary() int64 {
	seconds := time.Now().Unix()
	return seconds + (300 - seconds%300)
}
