// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// warningAt and fatalAt are the thresholds of the fixture Plan's two levels,
// each value at or above its threshold crossing it: a warning at 50, a fatal
// at 90.
const (
	warningAt = "50"
	fatalAt   = "90"
)

// thresholdPlan is a realtime item's Plan as the strategy compiler compiles
// it: two levels, each a static threshold on the record's value field
// (GTE), a trigger of one in one.
func thresholdPlan(t *testing.T, strategyID string) *strategy.CompiledPlan {
	t.Helper()
	return thresholdPlanWith(t, strategyID, nil)
}

// thresholdPlanWith is thresholdPlan detecting no-data as noData says, none
// for nil.
func thresholdPlanWith(t *testing.T, strategyID string, noData *contract.NoDataConfigV1) *strategy.CompiledPlan {
	t.Helper()
	return thresholdPlanOf(t, strategyID, noData, fatalAt, warningAt, 1)
}

// thresholdPlanOf is thresholdPlanWith at the given thresholds, its levels
// triggering on required anomalies in a window as wide.
func thresholdPlanOf(t *testing.T, strategyID string, noData *contract.NoDataConfigV1, fatal, warning string, required int) *strategy.CompiledPlan {
	t.Helper()
	return thresholdPlanReading(t, strategyID, noData, fatal, warning, required, nil)
}

// realtimePlanOf is thresholdPlan frozen with its realtime part: the item's
// metric and condition groups.
func realtimePlanOf(t *testing.T, strategyID, metric string, conditions [][]contract.RealtimeConditionV2) *strategy.CompiledPlan {
	t.Helper()
	id, err := strconv.ParseInt(strategyID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return thresholdPlanReading(t, strategyID, nil, fatalAt, warningAt, 1, &contract.RealtimeItemV2{
		Item: contract.RealtimeItemKey{StrategyID: id, ItemID: 1, QueryMD5: "q" + strategyID}, Metric: metric, Conditions: conditions})
}

// realtimeScopedPlanOf is realtimePlanOf read under a space filter (016 B15).
func realtimeScopedPlanOf(t *testing.T, strategyID, metric string, scope [][]contract.RealtimeConditionV2) *strategy.CompiledPlan {
	t.Helper()
	id, err := strconv.ParseInt(strategyID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return thresholdPlanReading(t, strategyID, nil, fatalAt, warningAt, 1, &contract.RealtimeItemV2{
		Item: contract.RealtimeItemKey{StrategyID: id, ItemID: 1, QueryMD5: "q" + strategyID}, Metric: metric, Scope: scope})
}

// thresholdPlanReading is thresholdPlanOf frozen with realtime as its
// realtime part, none for nil.
func thresholdPlanReading(t *testing.T, strategyID string, noData *contract.NoDataConfigV1, fatal, warning string, required int,
	realtime *contract.RealtimeItemV2) *strategy.CompiledPlan {
	t.Helper()
	return thresholdPlanSignalled(t, strategyID, noData, fatal, warning, required, realtime, "")
}

// thresholdPlanSignalled is thresholdPlanReading of the signal type signal.
func thresholdPlanSignalled(t *testing.T, strategyID string, noData *contract.NoDataConfigV1, fatal, warning string, required int,
	realtime *contract.RealtimeItemV2, signal string) *strategy.CompiledPlan {
	t.Helper()
	strategyRef := contract.StrategyRefV2{TenantID: "tenant", StrategyID: strategyID, Revision: "r1"}
	projection := contract.InputProjectionV2{
		ValueFields: []string{"value"}, DimensionFields: []string{"host"}, BusinessIdentityField: "bk_biz_id",
		MultiValueAlignment: "SINGLE_VALUE", DataUnit: "percent", MissingValuePolicy: contract.MissingValuePolicyRequired,
	}
	levels := []contract.LevelIRV2{thresholdLevelOf(1, 1, fatal, required), thresholdLevelOf(2, 2, warning, required)}
	plan := contract.EvaluationPlanV2{PlanID: strategyID, StrategyRef: strategyRef, InputProjection: projection,
		StrategyIR: contract.StrategyIRV2{
			Schema: contract.Schema{Name: contract.StrategyIRSchemaV2, Major: 2, Minor: 0}, RequiredFeatures: []string{},
			StrategyRef: strategyRef,
			ExecutionSemantics: contract.ExecutionSemanticsV2{EvaluationScope: contract.EvaluationScopeSeries, QueryWindow: 60,
				AggregationInterval: 60, EvaluationInterval: 60, LatenessTolerance: 120},
			InputProjection: projection, Levels: levels,
		}, NoData: noData, Realtime: realtime}
	plan.SignalType = signal
	compiler, err := strategy.NewCompiler(strategy.NewDefaultAlgorithmCompilerRegistry(), strategy.Limits{
		MaxPlanBytes: 1 << 20, MaxLevelsPerPlan: 32, MaxAlgorithmsPerLevel: 32, MaxGroupsPerAlgorithm: 64,
		MaxConditionsPerAlgorithm: 256, MaxASTNodesPerLevel: 4096, MaxRequiredHistoryPoints: 4096,
		MaxTriggerWindowSize: 4096, MaxRecoveryConsecutiveWindows: 4096, MaxTriggerComputeCost: 1 << 20,
		MaxCompiledPlanBytes: 1 << 20, MaxCacheEntries: 128, MaxCacheBytes: 16 << 20,
		NegativeCacheTTL: time.Minute, BudgetRevision: "test-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := compiler.Compile(context.Background(), strategy.CompileRequest{
		Plan: plan,
		DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("1", 64), NormalizationDigest: strings.Repeat("2", 64),
			IdentityFields: []string{"host"}, SourceTimeField: "time", ReceivedTimeField: "received_time"},
		StateSemantics: strategy.StateSemantics{StateSchemaVersion: "state-v1", CodecSemanticsVersion: "codec-v1",
			IdentitySchemaDigest: strings.Repeat("3", 64), SourceTimeSemanticsVersion: "source-time-v1",
			HistoryCellSemanticsVersion: "history-cell-v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled, ok := result.Plan()
	if !ok || result.PlanTerminal() != nil || len(result.LevelTerminals()) != 0 {
		t.Fatalf("fixture: the Plan did not compile: %v %v", result.PlanTerminal(), result.LevelTerminals())
	}
	return compiled
}

// thresholdLevelOf is a static threshold level at threshold, triggering on
// required anomalies in a window as wide.
func thresholdLevelOf(id, priority uint32, threshold string, required int) contract.LevelIRV2 {
	config, err := json.Marshal(map[string]any{
		"value_field": "value", "data_unit": "percent", "threshold_unit_prefix": "",
		"precision": map[string]any{"decimal_places": 6, "rounding": "HALF_EVEN"},
		"groups":    []map[string]any{{"conditions": []map[string]any{{"operator": "GTE", "threshold_decimal": threshold}}}},
	})
	if err != nil {
		panic(err)
	}
	return contract.LevelIRV2{
		Definition: contract.LevelDefinitionV2{LevelID: id, Priority: priority}, Connector: contract.LevelConnectorAND,
		DetectPlan: contract.DetectPlanV2{Algorithms: []contract.AlgorithmIRV2{{Type: strategy.DetectorKindThreshold, Version: 1, Config: config}}},
		TriggerPlan: contract.TypedPlanV1{Type: strategy.TriggerPlanTypeNOfM, Version: 1,
			Config: json.RawMessage(fmt.Sprintf(`{"window_size":%d,"required_anomalies":%d,"step_seconds":60}`, required, required))},
		RecoveryPlan: contract.TypedPlanV1{Type: strategy.RecoveryPlanTypeContinuousTriggerMiss, Version: 1,
			Config: json.RawMessage(`{"enabled":true,"consecutive_windows":1}`)},
	}
}

// heldPlan is the fixture Plan held for its metric, judged by its own
// detection, with its compiled Plan and the fixture group's realtime facts.
func heldPlan(t *testing.T, strategyID, metric string) realtimeperiod.HeldPlan {
	t.Helper()
	evaluator, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		t.Fatal(err)
	}
	compiled := thresholdPlan(t, strategyID)
	prepared, err := evaluator.PreparePlan(compiled)
	if err != nil {
		t.Fatal(err)
	}
	// Held by its held revision, as the worker holds a Plan (realtimeruntime heldPlans): a Slot's read compares the
	// Plan it froze with it (TakeFor).
	revision, err := realtimeperiod.HeldRevision(compiled)
	if err != nil {
		t.Fatal(err)
	}
	return realtimeperiod.HeldPlan{Identity: planOf(strategyID), Revision: revision, Metric: metric, Levels: 2,
		Judge: realtimeperiod.DetectJudge{Evaluator: evaluator, Prepared: prepared}, Compiled: compiled, Facts: realtimeFacts(t)}
}

func planOf(strategyID string) execution.PlanIdentity {
	return execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategyID}
}

// periodStart is the start of the fixture's first period, in Unix seconds.
const periodStart = 1_788_000_000

// at is a point of host's cpu_usage series, value at the second offset of
// the period starting at start.
func at(host string, value float64, start, offset int64) realtimeinput.Point {
	return realtimeinput.Point{Metric: "cpu_usage", Value: value, EventTimeMs: (start + offset) * 1000,
		Labels: []realtimeinput.Label{{Name: "host", Value: host}}}
}
