// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"

// LevelGuardLapsed says whether the guard a series' State holds for a Level
// carries its reason no longer at the record at sourceTime: the Level was
// last written with a fact of its own (LastProcessedEventTime - a record it
// advanced on, or one whose input it found missing and raised its guard for)
// more than its required points (RequiredDetectHistoryPoints) times the
// Plan's evaluation interval before it. A Level written every round never
// lapses; one that could not be judged for that long - frozen, writing
// nothing, or writing only that it could not be (LevelConnectorStrictAND) -
// says its own reason from then on, not the one a round long outside its
// window raised.
//
// A lapsed guard still holds the Level's completeness until its history
// converges (a full window at the last processed record), so it releases no
// NORMAL a window complete only because its holes aged out would give. A
// guard carried as it is, the Level not written, keeps its time; one on a
// Level never written with a fact has not lapsed.
//
// The evaluator reads a Level's stored guard through this, and the result
// contract does too, so the two never disagree about the same record.
func LevelGuardLapsed(due DuePlan, level RuntimeLevelStateView, sourceTime int64) bool {
	if level.LastProcessedEventTime <= 0 {
		return false
	}
	step := int64(due.CompiledPlan.EvaluationSemantics().EvaluationInterval)
	for _, compiled := range due.CompiledPlan.Levels().All() {
		if compiled.Definition().LevelID == level.LevelID {
			oldest := sourceTime - int64(compiled.RequiredDetectHistoryPoints())*step
			// A Level detected over several inputs writes the rounds it could
			// not judge too, with the guard's reason: when it was last
			// written does not say when the reason was given, the round that
			// gave it does.
			if raised := level.ReasonOrigin(); raised.Known() && compiled.Connector() == contract.LevelConnectorStrictAND && int64(raised.Slot) < oldest {
				return true
			}
			return level.LastProcessedEventTime < oldest
		}
	}
	return false
}
