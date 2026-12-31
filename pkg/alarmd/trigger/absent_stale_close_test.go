// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package trigger

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// staleClosePlan is a metric Plan with level 5 written to end on no data and level 6 written to recover: absence
// closes 6's alert (strategy.AbsenceStaleClose), and ends 5's as it always did.
func staleClosePlan(t *testing.T) *strategy.CompiledPlan {
	t.Helper()
	nodata := levelV2(5, 1, 2, 1, 3, nil)
	nodata.RecoveryPlan.Config = mustJSONV2(map[string]any{"enabled": true, "consecutive_windows": 3,
		"missing_data": contract.RecoveryMissingDataEvaluateAsZero})
	plain := levelV2(6, 2, 2, 1, 3, nil)
	result := compileResultV2(t, []contract.LevelIRV2{nodata, plain}, func(p *contract.EvaluationPlanV2) {
		p.StrategyRef.SnapshotRevision = 7
		p.StrategyIR.StrategyRef.SnapshotRevision = 7
		p.SignalType = contract.SignalTypeMetric
	})
	plan, ok := result.Plan()
	if !ok {
		t.Fatalf("compile terminal = %+v", result.PlanTerminal())
	}
	if plan.AbsenceTracking(6) != strategy.AbsenceStaleClose || plan.AbsenceTracking(5) != strategy.AbsenceNoDataEnd {
		t.Fatalf("levels tracked 5 %v, 6 %v: the fixture is not the case", plan.AbsenceTracking(5), plan.AbsenceTracking(6))
	}
	return plan
}

// An absent series whose alert its absence closes (016 B16 section 5) is a RECOVERY of the level the alert is at that
// ends it closed, ended by the series' absence (contract.RecoveryEndedBySeriesAbsent) - whatever the level is written
// to end as: the platform closes an expired alert, it does not recover it. Marked absent, with no detect evidence and
// no value, and read back whole by the event's own reader.
func TestAnAbsentSeriesItsAbsenceClosesIsAClosedRecoveryOfItsCurrentLevel(t *testing.T) {
	event, err := BuildAbsentStaleCloseV1(absentEnd(staleClosePlan(t), 6))
	if err != nil {
		t.Fatal(err)
	}
	if event.EventKind != contract.TriggerEventRecovery || !event.RecordRef.Absent || event.DedupeMD5 != strings.Repeat("d", 32) ||
		len(event.LevelResults) != 1 || event.LevelResults[0].LevelID != 6 || event.LevelResults[0].DetectEvidence != nil ||
		len(event.Observed.Values) != 0 {
		t.Fatalf("event = %+v, want an absent RECOVERY of level 6 with no detect evidence and no value", event)
	}
	if recovery := event.LevelResults[0].DecisionWindow.Recovery; recovery.EndedBy != contract.RecoveryEndedBySeriesAbsent ||
		recovery.End != contract.RecoveryEndClose {
		t.Fatalf("recovery = %+v, want ended by the series' absence and closed", recovery)
	}
	encoded, err := contract.EncodeTriggerEventV1(event)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := contract.DecodeTriggerEventV1(encoded)
	if err != nil || decoded.LevelResults[0].DecisionWindow.Recovery.EndedBy != contract.RecoveryEndedBySeriesAbsent {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	noDataEnd, err := BuildAbsentNoDataEndV1(absentEnd(staleClosePlan(t), 5))
	if err != nil {
		t.Fatal(err)
	}
	if noDataEnd.EventSemanticDigest == event.EventSemanticDigest {
		t.Fatal("a stale close and a no-data end share one semantic digest")
	}
}

// One level, the alert's current, and only one absence closes: a level written to end on no data, one the Plan does
// not have, none and two at once are refused.
func TestAStaleCloseRefusesAnyButOneLevelItsAbsenceCloses(t *testing.T) {
	plan := staleClosePlan(t)
	for _, levels := range [][]uint32{{5}, {9}, nil, {6, 6}} {
		if _, err := BuildAbsentStaleCloseV1(absentEnd(plan, levels...)); err == nil {
			t.Fatalf("levels %v built, want refused", levels)
		}
	}
}

// The reader holds a series_absent ending to what the builder writes: on an absent series' event and closed. The
// event with its ending taken off, or its absent mark, is refused.
func TestTheReaderRefusesASeriesAbsentEndingOutsideAnAbsentClose(t *testing.T) {
	event, err := BuildAbsentStaleCloseV1(absentEnd(staleClosePlan(t), 6))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := contract.EncodeTriggerEventV1(event)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(wire map[string]any){
		"not closed": func(wire map[string]any) {
			level := wire["level_results"].([]any)[0].(map[string]any)
			delete(level["decision_window"].(map[string]any)["recovery"].(map[string]any), "end")
		},
		"not absent": func(wire map[string]any) { delete(wire["record_ref"].(map[string]any), "absent") },
	} {
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		change(wire)
		changed, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := contract.DecodeTriggerEventV1(changed); err == nil ||
			(name == "not closed" && !strings.Contains(err.Error(), "recovery.end")) {
			t.Fatalf("%s: decoded with %v, want refused (an ending not closed, by its end)", name, err)
		}
	}
}
