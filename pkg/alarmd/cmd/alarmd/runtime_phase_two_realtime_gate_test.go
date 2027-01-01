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
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// The realtime input gate opens only on a ready set that all declares realtime-input.v1, names the workers that do
// not, and before any ownership round reads the registry once rather than take no ready set; a registry it cannot
// read, and a ready set of none, admit nothing and say they do not know (016 B7). The multi-detect gate
// on the same ready set is its own: a worker declaring one capability is not taken for one declaring the other.
func TestTheRealtimeInputGateOpensOnlyOnAReadySetThatAllDeclaresIt(t *testing.T) {
	both := ownership.WorkerRegistration{WorkerID: "worker-new",
		Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilityMultiDetect}}
	multiOnly := ownership.WorkerRegistration{WorkerID: "worker-multi", Capabilities: []string{ownership.CapabilityMultiDetect}}
	reads, failing := 0, true
	gate := &readyWorkersGate{now: time.Now, list: func(context.Context, time.Time) ([]ownership.WorkerRegistration, ownership.ControlReadStats, error) {
		reads++
		if failing {
			return nil, ownership.ControlReadStats{}, errors.New("registry unreachable")
		}
		return []ownership.WorkerRegistration{both}, ownership.ControlReadStats{}, nil
	}}
	if got := gate.realtimeInput(context.Background()); got.Admitted || got.Known || reads != 1 {
		t.Fatalf("an unreadable registry: %+v after %d reads, want nothing admitted or known", got, reads)
	}
	failing = false
	if got := gate.realtimeInput(context.Background()); !got.Admitted || !got.Known || reads != 2 {
		t.Fatalf("the registry read before any ownership round: %+v after %d reads, want it open", got, reads)
	}
	gate.record([]ownership.WorkerRegistration{both, multiOnly})
	if got := gate.realtimeInput(context.Background()); got.Admitted || !got.Known || !slices.Equal(got.Unaware, []string{"worker-multi"}) {
		t.Fatalf("a round with a worker declaring only multi-detect: %+v, want it closed naming worker-multi", got)
	}
	if got := gate.multiDetect(context.Background()); !got.Admitted {
		t.Fatalf("the multi-detect gate on the same ready set: %+v, want it open", got)
	}
	gate.record(nil)
	if got := gate.realtimeInput(context.Background()); got.Admitted || got.Known {
		t.Fatalf("a round with no worker ready: %+v, want it neither open nor closed: nobody was asked", got)
	}
}

// Each round's realtime input is read with the gate's admission, the records beside it: the Catalog is built with
// realtime items only while the gate is open (016 B7).
func TestARoundsRealtimeInputIsReadWithTheGate(t *testing.T) {
	gate := controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-old"}}
	round := newRealtimeInputRound(failingChannelsReader{}, "bkmonitorv3.strategy",
		func(context.Context) controlplane.RealtimeInputAdmission { return gate }, nil)
	if got := round.read(context.Background()).Admission; got.Admitted || !got.Known || !slices.Equal(got.Unaware, []string{"worker-old"}) {
		t.Fatalf("admission %+v, want the gate's", got)
	}
	gate = controlplane.RealtimeInputAdmission{Admitted: true, Known: true}
	if got := round.read(context.Background()).Admission; !got.Admitted {
		t.Fatalf("admission %+v, want the gate's, read each round", got)
	}
	// The tables' switchovers are read where a group may be read in process: with the gate open, and with no worker
	// known, where a group split by salt stays so and a switchover turning salt off still sends it back.
	round.salt = func(context.Context, map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel) controlplane.RealtimeSaltInput {
		return controlplane.RealtimeSaltInput{Known: true}
	}
	// Not while the channel records are not read, which say whose switchovers there are: each group stays as it was.
	gate = controlplane.RealtimeInputAdmission{Admitted: true, Known: true}
	if got := round.read(context.Background()); got.Salt.Known || !got.ChannelsUnread {
		t.Errorf("the records not read: the switchovers read %t, the records said unread %t, want neither read", got.Salt.Known, got.ChannelsUnread)
	}
	round.reader = noChannelsReader{}
	for name, want := range map[string]struct {
		admission controlplane.RealtimeInputAdmission
		read      bool
	}{"open": {controlplane.RealtimeInputAdmission{Admitted: true, Known: true}, true},
		"no worker known":   {controlplane.RealtimeInputAdmission{}, true},
		"held for a worker": {controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-old"}}, false}} {
		gate = want.admission
		if got := round.read(context.Background()).Salt.Known; got != want.read {
			t.Errorf("%s: the switchovers read %t, want %t", name, got, want.read)
		}
	}
}

// The round's realtime input gate is on the fleet page beside the split gate: open or not, the ready workers, and the
// ones that do not declare realtime-input.v1 by id - the workers every REAL_TIME item is held for (016 B7).
func TestTheRealtimeInputGateIsOnTheFleetPage(t *testing.T) {
	runtime := &productionPhaseTwoOwnership{dependencies: productionPhaseTwoOwnershipDependencies{Observer: observability.NopObserver{}}}
	gate := ownership.RealtimeInputAdmission([]ownership.WorkerRegistration{
		{WorkerID: "worker-new", Capabilities: []string{ownership.CapabilityRealtimeInput}}, {WorkerID: "worker-old"}})
	runtime.observeRebalance(context.Background(), scheduler.RebalancePlan{Owned: map[string]int{}}, rebalanceOutcome{},
		scheduler.BytePlan{}, rebalanceOutcome{}, ownership.ShardSplitGate{}, gate, ownership.CapabilityGate{}, observability.SegmentSkipFacts{},
		scheduler.RoundSettlement{}, time.Now())
	runtime.mu.Lock()
	published := runtime.lastRebalance
	runtime.mu.Unlock()
	want := fleet.RealtimeInputFacts{Admitted: false, Ready: 2, Unaware: []string{"worker-old"}}
	if published == nil || published.RealtimeInput == nil || published.RealtimeInput.Admitted != want.Admitted ||
		published.RealtimeInput.Ready != want.Ready || !slices.Equal(published.RealtimeInput.Unaware, want.Unaware) {
		t.Fatalf("published %+v, want the realtime input gate %+v", published, want)
	}
}

// The round's salt pieces gate is on the fleet page beside the realtime input gate: open or not, the ready workers,
// and the ones that do not declare salt-pieces.v1 by id - what turning salt on for a table waits on (016 section 4,
// rollout order step 5). It is its own gate: a worker reading realtime input is not taken for one splitting by salt.
func TestTheSaltPiecesGateIsOnTheFleetPage(t *testing.T) {
	runtime := &productionPhaseTwoOwnership{dependencies: productionPhaseTwoOwnershipDependencies{Observer: observability.NopObserver{}}}
	workers := []ownership.WorkerRegistration{
		{WorkerID: "worker-new", Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilitySaltPieces}},
		{WorkerID: "worker-old", Capabilities: []string{ownership.CapabilityRealtimeInput}}}
	publish := func(workers []ownership.WorkerRegistration) *fleet.RebalanceFacts {
		runtime.observeRebalance(context.Background(), scheduler.RebalancePlan{Owned: map[string]int{}}, rebalanceOutcome{},
			scheduler.BytePlan{}, rebalanceOutcome{}, ownership.ShardSplitGate{}, ownership.RealtimeInputAdmission(workers),
			ownership.SaltPiecesAdmission(workers), observability.SegmentSkipFacts{}, scheduler.RoundSettlement{}, time.Now())
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		return runtime.lastRebalance
	}
	published := publish(workers)
	if published == nil || published.SaltPieces == nil || published.SaltPieces.Admitted || published.SaltPieces.Ready != 2 ||
		!slices.Equal(published.SaltPieces.Unaware, []string{"worker-old"}) {
		t.Fatalf("published %+v, want the salt pieces gate closed on 2 ready, naming worker-old", published)
	}
	if !published.RealtimeInput.Admitted {
		t.Fatalf("realtime input gate %+v, want it open: both workers read realtime input", published.RealtimeInput)
	}
	published = publish(workers[:1])
	if published.SaltPieces == nil || !published.SaltPieces.Admitted || published.SaltPieces.Ready != 1 ||
		len(published.SaltPieces.Unaware) != 0 {
		t.Fatalf("a ready set that all declares it: %+v, want the gate open naming none", published.SaltPieces)
	}
}

// noChannelsReader is a strategy cache with no channel hash.
type noChannelsReader struct{}

func (noChannelsReader) HGetAll(ctx context.Context, _ string) *redis.StringStringMapCmd {
	return redis.NewStringStringMapResult(map[string]string{}, nil)
}

// failingChannelsReader is a strategy cache whose channel hash cannot be read.
type failingChannelsReader struct{}

func (failingChannelsReader) HGetAll(ctx context.Context, _ string) *redis.StringStringMapCmd {
	command := redis.NewStringStringMapCmd(ctx)
	command.SetErr(errors.New("strategy cache unreachable"))
	return command
}

// A worker declares realtime-input.v1 only where it reads realtime input: configured with its clusters, which the
// bundle builds the realtime runtime on or does not open. One that is not refuses a realtime Query Group by name, so
// the gate stays closed while any ready worker is not configured, every REAL_TIME item read polled (016 B7 section 6).
// Reading it, it takes a piece's series alone too (series-hash-pieces.v1, 016 B9 section 11, item 4), and judges
// absence across the pieces of a split (cross-piece-no-data.v1, section 6.2), reads a host basic table's channel
// (realtime-basereport.v1) and a group split by salt (salt-pieces.v1, 016 section 4). The declarations move no other
// contract and not the digest the Leader's placement compares.
func TestAWorkerDeclaresRealtimeInputOnlyWhereItReadsIt(t *testing.T) {
	plain := validGoAccessRuntimeConfig()
	reading := validGoAccessRuntimeConfig()
	reading.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
		"kafka-inner": {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}}}
	at := time.Unix(1_700_000_000, 0)
	without, err := phaseTwoWorkerRegistration(plain, ownership.WorkerReady, at, nil, nil, viewStreamIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := phaseTwoWorkerRegistration(reading, ownership.WorkerReady, at, nil, nil, viewStreamIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if without.Declares(ownership.CapabilityRealtimeInput) || !with.Declares(ownership.CapabilityRealtimeInput) {
		t.Fatalf("declared without realtime input %v, with it %v: want realtime-input.v1 only with it", without.Capabilities, with.Capabilities)
	}
	if without.Declares(ownership.CapabilitySeriesHashPieces) || !with.Declares(ownership.CapabilitySeriesHashPieces) ||
		without.Declares(ownership.CapabilityCrossPieceNoData) || !with.Declares(ownership.CapabilityCrossPieceNoData) ||
		without.Declares(ownership.CapabilityRealtimeBasereport) || !with.Declares(ownership.CapabilityRealtimeBasereport) ||
		without.Declares(ownership.CapabilitySaltPieces) || !with.Declares(ownership.CapabilitySaltPieces) {
		t.Fatalf("declared without realtime input %v, with it %v: want series-hash-pieces.v1, cross-piece-no-data.v1, "+
			"realtime-basereport.v1 and salt-pieces.v1 only with it", without.Capabilities, with.Capabilities)
	}
	others := slices.DeleteFunc(slices.Clone(with.Capabilities), func(capability string) bool {
		return capability == ownership.CapabilityRealtimeInput || capability == ownership.CapabilitySeriesHashPieces ||
			capability == ownership.CapabilityCrossPieceNoData || capability == ownership.CapabilityRealtimeBasereport ||
			capability == ownership.CapabilitySaltPieces
	})
	if !slices.Equal(others, without.Capabilities) || with.CapabilitiesDigest != without.CapabilitiesDigest {
		t.Fatalf("with realtime input %v (digest %s), without %v (digest %s): want the same other contracts and digest",
			with.Capabilities, with.CapabilitiesDigest, without.Capabilities, without.CapabilitiesDigest)
	}
}

// A worker configured with realtime input it cannot read - a SCRAM cluster without its credentials - does not open:
// it never registers, so no ready worker declares realtime-input.v1 and then fails to read it (016 B7 section 6). The
// configuration refuses the cluster first, naming it; the runtime's own check of each cluster as its client takes it
// (realtimeClusters) is a second one that a configuration so checked never reaches, held by the realtime input's own
// tests.
func TestAWorkerConfiguredWithRealtimeInputItCannotReadDoesNotOpen(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-realtime-unbuilt"
	uq := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[],"status":null,"trace_id":"unused","is_partial":false,"result_table_id":[]}`))
	}))
	defer uq.Close()
	cfg.PhaseTwo.Access.UQEndpoint = uq.URL
	cfg.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
		"kafka-inner": {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLSCRAMSHA512}}}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(ctx, cfg, metric.NewRecorder(metric.BuildInfo{}),
		observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{Now: time.Now, HTTPClient: uq.Client(),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			})})
	if err == nil {
		_ = bundle.Shutdown(ctx)
		t.Fatal("a worker whose realtime input cluster its client refuses opened")
	}
	if !strings.Contains(err.Error(), "kafka-inner") {
		t.Fatalf("open error = %v, want it naming the cluster", err)
	}
	store, err := ownership.NewRedisStoreWithClient(redisClient, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		t.Fatal(err)
	}
	if workers, _, err := store.ListReadyWorkers(ctx, time.Now()); err != nil || len(workers) != 0 {
		t.Fatalf("ready workers %v (%v), want none: the worker that did not open never registered", workers, err)
	}
}

// The piece cap a deployment configures under its realtime input reaches the Slot coordinator's budget, as the
// bound its groups are split by and their buckets held under is read there (016 B9 section 11, item 4).
func TestTheConfiguredPieceCapIsTheCoordinatorsBudget(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	cfg.PhaseTwo.RealtimeInput.PieceSeriesPlansCap = 2000
	if got := phaseTwoProvisionalBudget(cfg).PieceSeriesPlansCap; got != 2000 {
		t.Fatalf("budget cap %d, want the configured 2000", got)
	}
	if got := phaseTwoProvisionalBudget(validGoAccessRuntimeConfig()).PieceSeriesPlansCap; got != 0 {
		t.Fatalf("budget cap %d with none configured, want 0", got)
	}
}
