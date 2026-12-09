// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// An item detected over several inputs is detected level by level, each
// level a threshold for every input and its own trigger: the Plan holds a
// level for each, each joined strictly, each level's thresholds in the order
// of the inputs whatever order the level was written in - its events say the
// inputs in that order - and each its own limits. The levels read the same
// two queries: one query an input, whatever the levels.
func TestAMultiDetectStrategyOfTwoLevelsCompilesALevelForEach(t *testing.T) {
	source := multiDetectStrategy(t)
	threshold := func(level int, ref string, limit int) map[string]any {
		return map[string]any{"level": level, "type": "Threshold", "unit_prefix": "", "input_ref": ref,
			"config": []any{[]any{map[string]any{"method": "gte", "threshold": limit}}}}
	}
	source.Document = editedDocument(t, source.Document, func(top map[string]any) {
		detects := top["detects"].([]any)
		second := map[string]any{}
		for key, value := range detects[0].(map[string]any) {
			second[key] = value
		}
		second["level"] = 2
		top["detects"] = append(detects, second)
	}, func(item map[string]any) {
		// The second level written memory first.
		item["algorithms"] = []any{threshold(1, "cpu", 90), threshold(1, "memory", 80), threshold(2, "memory", 70), threshold(2, "cpu", 80)}
	})
	catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{
		Planner: globalBusinessPlanner(t), Strategies: []controlplane.SourceStrategy{source},
		MultiDetect: controlplane.MultiDetectAdmission{Admitted: true, Known: true}})
	if err != nil {
		t.Fatal(err)
	}
	var plans []controlplane.FrozenPlan
	for _, group := range catalog.QueryGroups {
		plans = append(plans, group.Plans...)
	}
	if len(plans) != 1 {
		t.Fatalf("%d Plans, dispositions %+v; want the item's one", len(plans), catalog.Dispositions)
	}
	plan := plans[0]
	levels := plan.Plan.StrategyIR.Levels
	if len(levels) != 2 {
		t.Fatalf("levels %+v, want two", levels)
	}
	want := map[uint32]map[string]float64{1: {"cpu": 90, "memory": 80}, 2: {"cpu": 80, "memory": 70}}
	for _, level := range levels {
		id := level.Definition.LevelID
		if level.Connector != contract.LevelConnectorStrictAND || len(level.DetectPlan.Algorithms) != 2 {
			t.Fatalf("level %d: connector %s, %d algorithms; want two joined strictly", id, level.Connector, len(level.DetectPlan.Algorithms))
		}
		for position, ref := range []string{"cpu", "memory"} {
			algorithm := level.DetectPlan.Algorithms[position]
			var config struct {
				Input struct {
					Ref string `json:"ref"`
				} `json:"input"`
				Threshold struct {
					Groups []struct {
						Conditions []struct {
							Threshold string `json:"threshold_decimal"`
						} `json:"conditions"`
					} `json:"groups"`
				} `json:"threshold"`
			}
			if err := json.Unmarshal(algorithm.Config, &config); err != nil {
				t.Fatal(err)
			}
			limit := -1.0
			if len(config.Threshold.Groups) == 1 && len(config.Threshold.Groups[0].Conditions) == 1 {
				limit, _ = strconv.ParseFloat(config.Threshold.Groups[0].Conditions[0].Threshold, 64)
			}
			if algorithm.Type != strategy.DetectorKindMultiDetectThreshold || config.Input.Ref != ref || limit != want[id][ref] {
				t.Fatalf("level %d algorithm %d: %s %s, want %s's threshold %v, in the inputs' order", id, position, algorithm.Type,
					algorithm.Config, ref, want[id][ref])
			}
		}
	}
	queries := map[execution.LogicalQueryRef]bool{}
	for _, template := range plan.RequirementTemplates {
		queries[template.LogicalQueryRef] = true
	}
	if len(plan.QueryPlans) != 2 || len(queries) != 2 {
		t.Fatalf("%d query plans, requirements over %d queries; want the two inputs' queries, whatever the levels", len(plan.QueryPlans), len(queries))
	}
}
