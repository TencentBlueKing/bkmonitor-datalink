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
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// aggDimensionDocument is the full-flow fixture strategy, REAL_TIME, grouped by the agg_dimension given.
func aggDimensionDocument(t *testing.T, dimensions ...any) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(switchStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	query := document["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)
	query["agg_dimension"] = dimensions
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// shapeRefusals is each failed query line of the Worker as reason, code and detail, in order.
func shapeRefusals(full *realtimeSwitchFull) [][3]string {
	full.linesMu.Lock()
	defer full.linesMu.Unlock()
	var refusals [][3]string
	for _, line := range full.lines {
		if line.Stage == observability.StageQueryCompleted && line.Result == observability.ResultFailed && line.QueryFailure != nil {
			refusals = append(refusals, [3]string{string(line.ReasonCode), line.QueryFailure.Code, line.QueryFailure.Detail})
		}
	}
	return refusals
}

// runRefused has the Worker take the polled Slot at slot until it refuses the Slot's read by name: a refused read
// is retried, not completed, so runPolled - which waits for a completion - would wait for one that never comes.
func (full *realtimeSwitchFull) runRefused(slot int64) {
	full.t.Helper()
	full.clock.Store(slot + 1)
	full.rounds()
	full.slot()
	testwait.Until(full.t, "the polled read refused by its shape", func() bool { return len(shapeRefusals(full)) > 0 })
}

// A REAL_TIME item grouped by an agg_dimension that does not name its series - model_inst_id alone, two disks of the
// target under it - is refused by its realtime read's shape, read polled, and its polled read meets two raw series of
// one identity: from the strategy's document to the worker's requirement, it is refused UNAGGREGATED_IDENTITY_NOT_UNIQUE
// on its query_completed line, the identity and the counts in its detail, and writes no event. The same item over a
// target of one disk - each identity one raw series - is judged and alerts as ever (016 B12 section 8).
func TestARealTimeItemGroupedByADimensionNotNamingItsSeriesIsRefusedByItsShape(t *testing.T) {
	two := openRealtimeSwitchFullOver(t, false, aggDimensionDocument(t, "model_inst_id"), realtimeSwitchSeries{hosts: []string{"/data", "/"}, disks: true})
	targetIdentityGroup(two)
	first := two.clock.Load()
	two.polled.Store(float64(90))
	two.runRefused(first)
	refusals := shapeRefusals(two)
	if len(refusals) == 0 {
		two.diagnose()
		t.Fatal("two disks under one model_inst_id: no query failed, want the read refused by its shape")
	}
	want := [3]string{"UNAGGREGATED_IDENTITY_NOT_UNIQUE", "UNAGGREGATED_IDENTITY_NOT_UNIQUE", "dims=model_inst_id-identities=1-max_series=2"}
	for _, refusal := range refusals {
		if refusal != want {
			t.Fatalf("a failed query line reads %v, want %v", refusal, want)
		}
	}
	if events := two.eventsAt(first); len(events) != 0 {
		t.Fatalf("the refused read wrote %d events, want none", len(events))
	}

	one := openRealtimeSwitchFullOver(t, false, aggDimensionDocument(t, "model_inst_id"), realtimeSwitchSeries{hosts: []string{"/data"}, disks: true})
	group := targetIdentityGroup(one)
	end := one.warmPolled(group)
	one.polled.Store(float64(90))
	one.runPolled(group, end)
	one.runPolled(group, end+60)
	if failures := namedInputFailures(one); len(failures) != 0 {
		t.Fatalf("one disk under one model_inst_id: query failures %v, want none", failures)
	}
	if events := one.eventsAt(end + 60); len(events) == 0 {
		one.diagnose()
		t.Fatal("one disk under one model_inst_id: no event, want it judged and alerting as ever")
	}
}
