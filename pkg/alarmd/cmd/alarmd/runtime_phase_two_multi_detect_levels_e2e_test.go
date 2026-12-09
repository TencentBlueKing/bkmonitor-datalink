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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdoutput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// multiDetectLevelsStrategyDocument is multiDetectStrategyDocument detected at
// two levels, each its own threshold for both inputs and its own trigger, as
// the writer projects a level-by-level item: level 1 CPU at 90 and memory at
// 80, level 2 CPU at 80 and memory at 70 - the second written memory first.
func multiDetectLevelsStrategyDocument(t *testing.T) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(multiDetectStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	threshold := func(level int, ref string, limit int) map[string]any {
		return map[string]any{"level": level, "type": "Threshold", "unit_prefix": "", "input_ref": ref,
			"config": []any{[]any{map[string]any{"method": "gte", "threshold": limit}}}}
	}
	item := document["items"].([]any)[0].(map[string]any)
	item["algorithms"] = []any{threshold(1, "cpu", 90), threshold(1, "memory", 80), threshold(2, "memory", 70), threshold(2, "cpu", 80)}
	detects := document["detects"].([]any)
	second := map[string]any{}
	for key, value := range detects[0].(map[string]any) {
		second[key] = value
	}
	second["level"] = 2
	document["detects"] = append(detects, second)
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// An item detected over two inputs at two levels runs end to end on the
// production wiring, level by level: each input read once in its own request
// whatever the levels; a series over both levels' thresholds ABNORMAL at
// both; one over the second level's alone - both inputs under the first, or
// one of them - ABNORMAL at the second; and a series one input holds
// undecided at every level, counted once, sending nothing. The events say
// each input in the inputs' order, and each level's facts are its deciding
// input's, with the group it met and its limit.
func TestAnItemDetectedOverTwoInputsAtTwoLevelsRunsEndToEnd(t *testing.T) {
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", multiDetectLevelsStrategyDocument(t), 0).Err(); err != nil {
		t.Fatal(err)
	}
	base := phaseTwoQueryableSlotBoundary()
	var clock atomic.Int64
	clock.Store(base)
	now := func() time.Time { return time.Unix(clock.Load(), 0) }
	// host-a over both levels; host-d over the second alone, both inputs
	// under the first; host-e over the second alone, memory under the first;
	// host-c in the CPU's answer alone.
	answers := map[string][]struct {
		host  string
		value int
	}{
		"usage":    {{"host-a", 95}, {"host-d", 85}, {"host-e", 95}, {"host-c", 95}},
		"pct_used": {{"host-a", 86}, {"host-d", 75}, {"host-e", 75}},
	}
	var requests sync.Map
	uqServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		var payload struct {
			QueryList []struct {
				FieldName string `json:"field_name"`
			} `json:"query_list"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.QueryList) != 1 {
			t.Errorf("UQ request %+v, %v: want one query", payload, err)
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		field := payload.QueryList[0].FieldName
		count, _ := requests.LoadOrStore(field, new(atomic.Int64))
		count.(*atomic.Int64).Add(1)
		series := make([]string, 0, len(answers[field]))
		for _, answer := range answers[field] {
			series = append(series, fmt.Sprintf(`{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":[%q],"values":[[%s,%d]]}`,
				answer.host, strconv.FormatInt((base-1)*1000, 10), answer.value))
		}
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") + `],"status":null,"trace_id":"multi-detect-levels-uq","is_partial":false,"result_table_id":["system.cpu"]}`))
	}))
	defer uqServer.Close()

	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	cfg.Redis.StatePrefix = "alarmd-multi-detect-levels-e2e"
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
	var observationsMu sync.Mutex
	var observations []observability.Observation
	observer := observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
		observationsMu.Lock()
		defer observationsMu.Unlock()
		observations = append(observations, observability.NormalizeObservation(observation))
	})
	recorder := metric.NewRecorder(metric.BuildInfo{})
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, recorder, observability.Discard(observability.ComponentRuntime),
		newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			RoleRuntime: openRoleRuntimeForTest(t, cfg),
			Now:         now, HTTPClient: uqServer.Client(), AdditionalObserver: observer,
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return events, nil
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
	for round := 0; round < 3 && len(bundle.queryGroups) == 0; round++ {
		if err := bundle.register(ctx, ownership.WorkerReady); err != nil {
			t.Fatal(err)
		}
		if err := bundle.refreshAndReconcile(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(bundle.queryGroups) != 1 {
		t.Fatalf("assigned Query Groups %v, want the item's one: it was not compiled or not released", bundle.queryGroups)
	}
	clock.Store(base + 1)
	if err := runScheduledOnceSettled(t, ctx, bundle); err != nil {
		t.Fatalf("the item's Slot: %v", err)
	}

	// The judgement, level by level.
	for _, field := range []string{"usage", "pct_used"} {
		count, ok := requests.Load(field)
		if !ok || count.(*atomic.Int64).Load() != 1 {
			t.Fatalf("UQ requests for %s: %v, want each input read once in its own request, whatever the levels", field, count)
		}
	}
	observationsMu.Lock()
	outcomes := map[string]int{}
	for _, observation := range observations {
		if observation.Component == observability.ComponentEvaluation && observation.Stage == observability.StageEvaluationCompleted {
			for _, fact := range observation.LevelOutcomes {
				outcomes[fact.Outcome+"/"+fact.Reason] += int(fact.Count)
			}
		}
	}
	observationsMu.Unlock()
	written := events.snapshot()
	abnormalAt := map[string][]uint32{}
	byHost := map[string]contract.TriggerEventV1{}
	for _, event := range written {
		var host string
		_ = json.Unmarshal(event.RecordRef.Dimensions["host"], &host)
		if event.EventKind != "ABNORMAL" {
			t.Fatalf("%s sent %s, want ABNORMALs alone", host, event.EventKind)
		}
		for _, result := range event.LevelResults {
			if result.Result == contract.LevelResultAbnormal {
				abnormalAt[host] = append(abnormalAt[host], result.LevelID)
			}
		}
		slices.Sort(abnormalAt[host])
		byHost[host] = event
	}
	want := map[string][]uint32{"host-a": {1, 2}, "host-d": {2}, "host-e": {2}}
	if len(written) != 3 || !slices.Equal(abnormalAt["host-a"], want["host-a"]) || !slices.Equal(abnormalAt["host-d"], want["host-d"]) ||
		!slices.Equal(abnormalAt["host-e"], want["host-e"]) {
		t.Fatalf("ABNORMAL at levels %v (%d events), want %v; Level outcomes %v", abnormalAt, len(written), want, outcomes)
	}
	// host-a at both levels, host-d and host-e at the second; the first level
	// of these two, met by neither, quiet over its recovery window - RECOVERY,
	// as any level is, an event only for an alert open at it; host-c
	// undecided at both.
	if outcomes["ABNORMAL/"] != 4 || outcomes["RECOVERY/"] != 2 || outcomes["UNKNOWN/"+contract.ReasonMultiDetectInputMissing] != 2 {
		t.Fatalf("Level outcomes %v, want four ABNORMAL, two RECOVERY and host-c's two levels undecided", outcomes)
	}

	// Said once: host-c's round is one undecided round, whatever its levels.
	if undecided := multiDetectUndecided(t, recorder, string(observability.MultiDetectUndecidedInputMissing)); undecided != 1 {
		t.Errorf("alarmd_multi_detect_undecided_total{reason=input_missing} = %v, want host-c's one round", undecided)
	}
	// Each level's facts are its deciding input's - CPU's, every input having
	// met its threshold - with the group it met and the level's own limit.
	var snapshot struct {
		Levels []struct {
			Level      uint32 `json:"level"`
			Algorithms []struct {
				InputRef string                     `json:"input_ref"`
				Facts    map[string]json.RawMessage `json:"facts"`
			} `json:"algorithms"`
		} `json:"levels"`
	}
	if err := json.Unmarshal(byHost["host-a"].DetectionSnapshot, &snapshot); err != nil || len(snapshot.Levels) != 2 {
		t.Fatalf("host-a's snapshot %s (%v), want its two levels", byHost["host-a"].DetectionSnapshot, err)
	}
	for _, level := range snapshot.Levels {
		limit := map[uint32]string{1: "90", 2: "80"}[level.Level]
		if len(level.Algorithms) != 2 || level.Algorithms[0].InputRef != "cpu" || level.Algorithms[1].InputRef != "memory" {
			t.Errorf("host-a level %d algorithms %+v, want CPU's then memory's", level.Level, level.Algorithms)
			continue
		}
		facts := level.Algorithms[0].Facts
		if threshold, _ := strconv.ParseFloat(string(facts["threshold"]), 64); string(facts["group"]) != "0" ||
			string(facts["method"]) != `"gte"` || strconv.FormatFloat(threshold, 'f', -1, 64) != limit {
			t.Errorf("host-a level %d CPU facts %v, want the group it met, gte and %s", level.Level, facts, limit)
		}
	}
	// The link's message says the inputs in the inputs' order, the second
	// level's written memory first all the same.
	converter, err := linkdoutput.NewConverter(nil)
	if err != nil {
		t.Fatal(err)
	}
	message, err := converter.Convert(ptrTo(byHost["host-d"]))
	if err != nil {
		t.Fatalf("convert host-d's ABNORMAL: %v", err)
	}
	var wire struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(message.Payload, &wire); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wire.Content, "CPU=85% 且 Memory=75% at ") {
		t.Errorf("host-d's content %q, want CPU then memory, as the inputs are listed", wire.Content)
	}
}

// multiDetectUndecided is alarmd_multi_detect_undecided_total's count for
// reason.
func multiDetectUndecided(t *testing.T, recorder *metric.Recorder, reason string) float64 {
	t.Helper()
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "alarmd_multi_detect_undecided_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					return sample.GetCounter().GetValue()
				}
			}
		}
	}
	return -1
}

func ptrTo[T any](value T) *T { return &value }
