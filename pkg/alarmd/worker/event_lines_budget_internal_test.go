// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// budgetedLines is a coordinator whose lines go through the log policy a replica builds (newPhaseTwoRuntimeObserver),
// and a reading of field on each line of stage it wrote.
func budgetedLines(t *testing.T) (*SlotExecutionCoordinator, func(stage observability.Stage, field string) []any) {
	t.Helper()
	limiter, err := observability.NewScopedLogLimiter(observability.ScopedLogLimiterConfig{Window: time.Minute, MaxEvents: 1, MaxScopes: 64})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := observability.NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	coordinator := &SlotExecutionCoordinator{budget: sideEffectTestBudget(""), ports: Ports{
		Observer: observability.NewLoggingObserver(observability.New(observability.ComponentRuntime, &buffer), policy)}}
	return coordinator, func(stage observability.Stage, field string) []any {
		var out []any
		for _, raw := range bytes.Split(buffer.Bytes(), []byte("\n")) {
			var line map[string]any
			if json.Unmarshal(raw, &line) == nil && line["stage"] == string(stage) {
				out = append(out, line[field])
			}
		}
		return out
	}
}

// valuesInTurn is a query source that lists its answers in turn.
type valuesInTurn struct {
	execution.QueryExecutionSource
	answers []map[string][]string
}

func (source *valuesInTurn) DimensionValues(context.Context, execution.QueryExecutionRequest, []string, int, time.Duration) (map[string][]string, error) {
	next := source.answers[0]
	source.answers = source.answers[1:]
	return next, nil
}

// A Slot's event lines are written each time, two of one Query Group within the hour, and not held back by a line its
// stage repeats: an alert ended beside a source not known every round, a close met beside a check that fails.
func TestASlotsEventLinesAreWrittenWithinTheHourAndWhatRepeatsIsNot(t *testing.T) {
	ctx := observability.ContextWithTraceFields(context.Background(), observability.TraceFields{QueryGroupKey: "qg-1"})
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "301"}
	t.Run("an alert's end", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		for _, outcome := range []string{observability.NoDataEndSourceUnknown, observability.NoDataEndSent, observability.NoDataEndSourceUnknown,
			observability.NoDataEndSent, observability.NoDataEndLevelNotOpen, observability.NoDataEndSourceUnknown, observability.NoDataEndStaleClosed,
			observability.NoDataEndClosedUnrecorded, observability.NoDataEndSendFailed, observability.NoDataEndUnavailable} {
			coordinator.observeNoDataEnds(ctx, execution.SlotExecutionRequest{}, plan, outcome, 1)
		}
		want := []any{observability.NoDataEndSourceUnknown, observability.NoDataEndSent, observability.NoDataEndSent, observability.NoDataEndLevelNotOpen,
			observability.NoDataEndStaleClosed, observability.NoDataEndClosedUnrecorded}
		if got := lines(observability.StageNoDataEnd, "no_data_end"); !reflect.DeepEqual(got, want) {
			t.Fatalf("lines %v, want every alert's end and one of what repeats, %v", got, want)
		}
	})
	t.Run("a Plan that stopped evaluating no data", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		stream := &streamedExecution{slotStream: &slotStream{coordinator: coordinator}}
		for _, strategy := range []string{"301", "302"} {
			due := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategy}}
			for round := range 2 * noDataPersistentSkipRounds {
				stream.request.Contract.Slot.EvaluationTime = execution.EvaluationTime(60 * (round + 1))
				stream.noteNoDataStreak(ctx, due, nodata.OutcomeSkippedHostsUnresolved)
			}
		}
		if got := lines(observability.StageNoDataDecided, "strategy_id"); !reflect.DeepEqual(got, []any{"301", "302"}) {
			t.Fatalf("lines of strategies %v, want each stall once", got)
		}
	})
	t.Run("alerts held back for a manual close", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		for dropped := range uint32(2) {
			coordinator.observeManualCloseCheck(ctx, execution.OperationNormal, observability.NoDataManualCloseFacts{Dropped: dropped + 1}, nil)
		}
		for range 3 {
			coordinator.observeManualCloseCheck(ctx, execution.OperationNormal, observability.NoDataManualCloseFacts{CheckFailed: true}, errors.New("refused"))
		}
		if got := lines(observability.StageNoDataManualCloseChecked, "result"); !reflect.DeepEqual(got, []any{"success", "success", "failed"}) {
			t.Fatalf("lines %v, want both closes met and the failed checks' first", got)
		}
	})
	t.Run("a Query Group's cold start listing its values", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		source := &valuesInTurn{answers: []map[string][]string{{"host": {"a1", "a2", "b1"}}, {}}}
		coordinator.ports.Query = source
		for range 2 {
			coordinator.listedCut(ctx, execution.SlotExecutionRequest{}, []string{"host"})
		}
		if got := lines(observability.StageInputSliceValuesListed, "input_slice_values_outcome"); !reflect.DeepEqual(got,
			[]any{observability.InputSliceValuesComplete, observability.InputSliceValuesEmpty}) {
			t.Fatalf("lines %v, want each cold start's own outcome", got)
		}
		if got := lines(observability.StageInputSliceValuesListed, "input_slice_values_cut"); !reflect.DeepEqual(got,
			[]any{observability.InputSliceValuesCutListed, observability.InputSliceValuesCutFixed}) {
			t.Fatalf("lines cut by %v, want each cold start's own", got)
		}
	})
	t.Run("a reservation released past zero", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		coordinator.observePoolOverReleases([]observability.PoolOverReleaseFacts{{Kind: "events", Asked: 7, Held: 3}})
		for field, want := range map[string]any{"pool_over_release_kind": "events", "pool_over_release_asked": 7.0, "pool_over_release_held": 3.0} {
			if got := lines(observability.StagePoolOverRelease, field); !reflect.DeepEqual(got, []any{want}) {
				t.Fatalf("%s %v, want %v: the line says which count it was and by how much", field, got, want)
			}
		}
	})
	t.Run("a gap marker's warmup started over", func(t *testing.T) {
		coordinator, lines := budgetedLines(t)
		identity := execution.PlanGapIdentity{Plan: plan, StateGeneration: "state-v1"}
		for _, revision := range []execution.PlanScheduleRevision{"schedule-2", "schedule-3"} {
			coordinator.observeGapScheduleRestart(ctx, execution.OperationNormal, execution.GapLoadResult{Items: []execution.GapGuardSnapshot{
				{Identity: identity, Status: execution.GapFound, LastScheduleRevision: "schedule-1"}}},
				[]execution.PlanGapMutation{{Identity: identity, ScheduleRevision: revision}})
		}
		if got := lines(observability.StageGapGuardCommitted, "result"); !reflect.DeepEqual(got, []any{"resumed", "resumed"}) {
			t.Fatalf("lines %v, want both restarts", got)
		}
	})
}
