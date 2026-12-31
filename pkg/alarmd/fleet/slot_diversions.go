// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// SlotDivertingRounds is how many of a Query Group's rounds sent to replay for their lateness, with none read in its own
// round between them, make it one that keeps being diverted: one is a round that ran late, three are a query that stays
// too slow for its rounds.
const SlotDivertingRounds = 3

// divertedRun is a Query Group's latest rounds that were diverted with none read in its own round between them, and the
// latest Slot it was told by.
type divertedRun struct {
	slot   int64
	rounds int
}

// noteSlotDiversion counts a round sent to replay for its lateness into its Query Group's run, and ends the run at a
// later round read in its own. An object the table does not hold yet starts its run at its next round. Called with the
// lock held.
func (tracker *Tracker) noteSlotDiversion(queryGroup string, slot int64, observation observability.Observation) {
	state := tracker.groups[queryGroup]
	if state == nil || slot <= state.diverted.slot {
		return
	}
	switch {
	case observation.Stage == observability.StageSlotDiverted:
		state.diverted = divertedRun{slot: slot, rounds: state.diverted.rounds + 1}
	case observation.Stage == observability.StageSlotCompleted && readInItsRound(observation):
		state.diverted = divertedRun{slot: slot}
	}
}

// readInItsRound says a completion line is of a Slot its own round read, the one kind that says its Query Group keeps
// up. The slowest Query Groups end their attempts every other way between two diversions, and none of those is a break:
// an attempt that waits for its data or fails, which completes nothing and names no completion; a round past its
// deadline and replayed as backlog, which is not diverted; one retried, whose operation no longer says which of the two
// it was; one given up, which completes under the normal operation without a read; and one whose own round began its
// read and lost it - cut at its deadline, as a query on the edge of its rounds is - whose line carries the budget it ran
// under. The completion's kind does not tell that one: a Slot read whole whose Level stands UNKNOWN has the same.
func readInItsRound(observation observability.Observation) bool {
	switch model.CompletionKind(observation.SlotCompletionKind) {
	case "", model.CompletionGapSkipped, model.CompletionSnapshotUnavailable:
		return false
	}
	return observation.Operation == observability.OperationNormal && observation.QueryBudget == nil
}

// SlotsDiverting is how many of the Query Groups held here had SlotDivertingRounds rounds or more sent to replay for
// their lateness since the last one read in its own round. The diversions' counter adds up Slots: ten Query Groups
// diverted every minute and a hundred once in ten are one rate.
func (tracker *Tracker) SlotsDiverting() int {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	diverting := 0
	for _, state := range tracker.groups {
		if state.diverted.rounds >= SlotDivertingRounds {
			diverting++
		}
	}
	return diverting
}
