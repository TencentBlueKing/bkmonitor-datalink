// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// realtimeStrategyDocument is the full-flow fixture strategy as a REAL_TIME item, strategy 101: a raw value of
// system.cpu's usage over 80, no aggregation dimension, its channel to apply it.
func realtimeStrategyDocument(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	query := document["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)
	query["agg_method"], query["agg_interval"], query["agg_dimension"] = "REAL_TIME", 60, []any{}
	document["id"] = 101
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A ready worker that does not declare realtime-input.v1 - one of the release before, mid rollout - holds every
// REAL_TIME item to its polled read on the production wiring: the item is in the Catalog, detected as ever, noted
// REALTIME_INPUT_HELD naming the workers that do not declare it, this one among them until it declares it (016 B7).
func TestAWorkerNotDeclaringRealtimeInputHoldsTheItemToItsPolledRead(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	record := `{"topic":"inner_system_cpu","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"plugin_flat",` +
		`"phase":"Ok","applied_items":[{"strategy_id":101,"item_id":11,"query_md5":"g1-full-query-md5"}],` +
		`"applied_at":1700000000,"refused_items":[]}`
	for key, value := range map[string]any{"alarm-config.strategy_ids": `[101]`, "alarm-config.strategy_101": realtimeStrategyDocument(t)} {
		if err := redisClient.Set(ctx, key, value, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := redisClient.HSet(ctx, "alarm-config.realtime_channels", "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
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
	cfg.Redis.StatePrefix = "alarmd-realtime-gate-old-worker"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uqServer.URL
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(10 * time.Minute)
	now := time.Now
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
		t.Fatalf("open production bundle: %v", err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = bundle.Shutdown(ctx) }()
	store, err := ownership.NewRedisStoreWithClient(redisClient, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		t.Fatal(err)
	}
	old, err := phaseTwoWorkerRegistration(cfg, ownership.WorkerReady, now(), nil, nil, viewStreamIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	old.WorkerID = "worker-old"
	old.Capabilities = slices.DeleteFunc(slices.Clone(old.Capabilities), func(capability string) bool {
		return capability == ownership.CapabilityRealtimeInput
	})
	if err := store.RegisterWorker(ctx, old); err != nil {
		t.Fatal(err)
	}
	repository, err := controlplane.NewRedisCatalogRepository(redisClient, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "catalog"), phaseTwoCatalogRetention(cfg))
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		if err := bundle.register(ctx, ownership.WorkerReady); err != nil {
			t.Fatal(err)
		}
		if err := bundle.refreshAndReconcile(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	audit, err := repository.LoadLatestAudit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var held *controlplane.ObjectDisposition
	for index, disposition := range audit.Dispositions {
		if disposition.Scope == "PLAN" && disposition.SourceID == "101" && disposition.Reason == ownership.RealtimeInputHeld {
			held = &audit.Dispositions[index]
		}
		if disposition.SourceID == "101" && disposition.Disposition == controlplane.DispositionConfigRejected {
			t.Fatalf("the REAL_TIME item held for its input was rejected: %+v", disposition)
		}
	}
	if held == nil || !strings.Contains(held.Detail, "worker-old") || !strings.Contains(held.Detail, cfg.PhaseTwo.Worker.ID) {
		t.Fatalf("the REAL_TIME item with workers not declaring realtime input ready: %+v, want it held naming worker-old and %s",
			held, cfg.PhaseTwo.Worker.ID)
	}
	// The fleet page has the gate of the round's own ready set, the workers it is held for by id - worker-old declares
	// every capability of its release but this one.
	published := ownershipOf(t, bundle).LastRebalance()
	if published == nil || published.RealtimeInput == nil || published.RealtimeInput.Admitted ||
		published.RealtimeInput.Ready != 2 || !slices.Contains(published.RealtimeInput.Unaware, "worker-old") {
		t.Fatalf("the fleet page's realtime input gate %+v, want it closed on 2 ready workers naming worker-old", published)
	}
	// The Leader round of a process of both roles read which Query Groups are realtime: none, the gate closed.
	if groups := ownershipOf(t, bundle).dependencies.RealtimePlacement.groups.Load(); groups == nil || len(groups.Realtime) != 0 || len(groups.Split) != 0 {
		t.Fatalf("the realtime placement %v, want it read, with no realtime Query Group", groups)
	}
}
