// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package evaluation

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The facts of an event of an item detected over several inputs are the
// deciding input's, on that input's own algorithm (015 F1 section 7), as a
// Threshold of one query gives them: its value, and where it met its
// threshold the OR group it met, the group's operator and limit. On the
// ABNORMAL every input met its own, and the first decides: CPU at 95 over
// 90. On the RECOVERY CPU still meets its threshold and memory does not:
// memory decides, at 50, its facts on its own algorithm - not on CPU's, with
// memory's value under CPU's name.
func TestTheFactsOfAnEventOfAnItemDetectedOverSeveralInputsAreTheDecidingInputs(t *testing.T) {
	plan := undecidedPlan(t, 1, "memory")
	run := newUndecidedRounds(t, plan)
	eventAt := func(at int64, values map[string]string) contract.TriggerEventV1 {
		t.Helper()
		source := at - 60
		records := map[string][]contract.CanonicalRecordV2{}
		for name, value := range values {
			records[name] = []contract.CanonicalRecordV2{g4Record(source, value, nil)}
		}
		request := requestFixtureAt(t, plan, at, records["primary"], nil)
		if run.view != nil {
			request.State.Items[0] = *run.view
		}
		request.Inputs = []execution.SeriesEvaluationInputRequest{undecidedInput(t, request, records)}
		result, err := run.evaluator.Evaluate(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		states := result.Plans[0].StateResults
		if len(states) != 1 || len(states[0].Events) != 1 {
			t.Fatalf("round at %d: %+v, want one event", at, result.Plans[0])
		}
		view := carriedView(states[0].Mutation)
		run.view = &view
		return states[0].Events[0]
	}
	type facts map[string]json.RawMessage
	algorithmsOf := func(event contract.TriggerEventV1) []facts {
		t.Helper()
		var snapshot struct {
			Levels []struct {
				Algorithms []struct {
					InputRef string `json:"input_ref"`
					Facts    facts  `json:"facts"`
				} `json:"algorithms"`
			} `json:"levels"`
		}
		if err := json.Unmarshal(event.DetectionSnapshot, &snapshot); err != nil || len(snapshot.Levels) != 1 ||
			len(snapshot.Levels[0].Algorithms) != 2 || snapshot.Levels[0].Algorithms[0].InputRef != "cpu" ||
			snapshot.Levels[0].Algorithms[1].InputRef != "memory" {
			t.Fatalf("%s snapshot %s (%v), want one level, CPU's algorithm and memory's", event.EventKind, event.DetectionSnapshot, err)
		}
		return []facts{snapshot.Levels[0].Algorithms[0].Facts, snapshot.Levels[0].Algorithms[1].Facts}
	}
	number := func(raw json.RawMessage) float64 {
		var value float64
		if err := json.Unmarshal(raw, &value); err != nil {
			return -1
		}
		return value
	}

	abnormal := eventAt(firedAt, roundHit)
	if abnormal.EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round at %d sent %s, want ABNORMAL", firedAt, abnormal.EventKind)
	}
	got := algorithmsOf(abnormal)
	if number(got[0]["value"]) != 95 || string(got[0]["group"]) != "0" || string(got[0]["method"]) != `"gt"` || number(got[0]["threshold"]) != 90 {
		t.Errorf("ABNORMAL: CPU's facts %v, want its value 95, the group it met, 0, gt and 90", got[0])
	}
	if len(got[1]) != 0 {
		t.Errorf("ABNORMAL: memory's facts %v, want none: CPU decided", got[1])
	}

	recovery := eventAt(firedAt+60, map[string]string{"primary": "95", "input:memory": "50"})
	if recovery.EventKind != contract.TriggerEventRecovery {
		t.Fatalf("round at %d sent %s, want RECOVERY", firedAt+60, recovery.EventKind)
	}
	got = algorithmsOf(recovery)
	if len(got[0]) != 0 {
		t.Errorf("RECOVERY: CPU's facts %v, want none: memory decided", got[0])
	}
	if number(got[1]["value"]) != 50 || got[1]["group"] != nil {
		t.Errorf("RECOVERY: memory's facts %v, want its own value 50 and no group: it met none", got[1])
	}
}
