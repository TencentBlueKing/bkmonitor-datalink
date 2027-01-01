// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// ReaskSlotSource plans which missed rounds a Slot asks for again.
type ReaskSlotSource interface {
	PlanReask(ctx context.Context, slot FrozenSlot) *execution.Reask
}

// PlanReask is slot's missed rounds as source plans them. A source that plans
// none says so, and they are given up by name: dropped unsaid, nothing would
// tell a source wrapped without it from a Query Group that missed nothing.
func PlanReask(ctx context.Context, source SlotSource, slot FrozenSlot) *execution.Reask {
	if planner, ok := source.(ReaskSlotSource); ok {
		return planner.PlanReask(ctx, slot)
	}
	return notPlanned(slot.Missed, execution.ReaskNotPlannedNoPlanner, "")
}

// PlanReask is the missed rounds slot is to ask for again, nil when its
// record has none. Ones that cannot be planned it says why of
// (execution.Reask.NotPlanned).
func (source *ProductionSlotSource) PlanReask(ctx context.Context, slot FrozenSlot) *execution.Reask {
	if source == nil || slot.Missed == nil {
		return nil
	}
	reask, err := source.planReask(ctx, slot)
	if err == nil {
		return reask
	}
	why := execution.ReaskNotPlannedReadFailed
	switch {
	case errors.Is(err, ErrSlotOwnershipChanged):
		why = execution.ReaskNotPlannedOwnershipChanged
	case errors.Is(err, ErrSlotContractDrift) || errors.Is(err, ErrProgressOffSchedule):
		why = execution.ReaskNotPlannedContractDrift
	}
	return notPlanned(slot.Missed, why, err.Error())
}

func notPlanned(missed *execution.MissedRounds, why, failure string) *execution.Reask {
	return &execution.Reask{First: missed.From, Last: missed.From, Total: missed.Rounds, NotPlanned: why, PlanFailure: failure}
}

// planReask plans those of the Segment it runs in, as many as its trigger window
// is long (execution.ReaskRounds), each frozen again as it was - with the
// round's own read hold when this process cannot tell theirs: it is told as a
// round is begun, and one begun elsewhere is resumed here without. The rest are
// given up by why, always the oldest: past that many (too_many), of another
// Segment (config_changed), or past being frozen (contract_expired).
func (source *ProductionSlotSource) planReask(ctx context.Context, slot FrozenSlot) (*execution.Reask, error) {
	missed, at := slot.Missed, slot.Contract.Slot.EvaluationTime
	schedule, err := source.catalog.ReadFrozenSchedule(ctx, source.queryGroup, at)
	if err != nil {
		return nil, err
	}
	reask := &execution.Reask{First: missed.From, Last: missed.From, Total: missed.Rounds, PartJudged: missed.PartJudged}
	slots := lastSlotsBefore(schedule, missed.From, at, execution.ReaskMaxRounds)
	if len(slots) > 0 {
		reask.Last = slots[len(slots)-1]
	}
	if over := len(slots) - execution.ReaskRounds(slot.TriggerWindow); over > 0 {
		slots = slots[over:]
	}
	if uint64(len(slots)) > missed.Rounds {
		slots = slots[uint64(len(slots))-missed.Rounds:]
	}
	if older := missed.Rounds - uint64(len(slots)); older > 0 {
		outcome := execution.ReaskTooMany
		reask.GivenUpLast = missed.From
		if len(slots) > 0 {
			if before := lastSlotsBefore(schedule, missed.From, slots[0], 1); len(before) > 0 {
				reask.GivenUpLast = before[0]
			}
		}
		if len(slots) < execution.ReaskRounds(slot.TriggerWindow) {
			// Every round of this Segment is among them: the others are
			// of a Segment before it.
			outcome = execution.ReaskConfigChanged
		}
		reask.GivenUp = append(reask.GivenUp, execution.ReaskOutcomeCount{Outcome: outcome, Rounds: older})
	}
	expired := uint64(0)
	for _, round := range slots {
		hold, err := source.peekSlotReadHoldMillis(schedule, round)
		if err != nil {
			hold = slot.Contract.ReadHoldMillis
		}
		frozen, err := source.FreezeSupplement(ctx, round, hold)
		if errors.Is(err, ErrSupplementContractExpired) {
			// The rounds before it are older still.
			expired += uint64(len(reask.Rounds)) + 1
			reask.Rounds, reask.GivenUpLast = nil, round
			continue
		}
		if err != nil {
			return nil, err
		}
		if frozen.Dispatch.OwnerFence != slot.Dispatch.OwnerFence {
			return nil, ErrSlotOwnershipChanged
		}
		reask.Rounds = append(reask.Rounds, supplementRequest(frozen, execution.SupplementScope{All: true, Unjudged: !missed.PartJudged}))
	}
	if expired > 0 {
		reask.GivenUp = append(reask.GivenUp, execution.ReaskOutcomeCount{Outcome: execution.ReaskContractExpired, Rounds: expired})
	}
	return reask, nil
}

// lastSlotsBefore is the schedule's Slots from from on and before before,
// the last most of them.
func lastSlotsBefore(schedule execution.FrozenQueryGroupSchedule, from, before execution.EvaluationTime, most int) []execution.EvaluationTime {
	shortest := int64(0)
	for _, plan := range schedule.Plans {
		if interval := plan.Spec.EvaluationIntervalSeconds; shortest == 0 || interval < shortest {
			shortest = interval
		}
	}
	// A Plan has a Slot every interval of its own, so the last most are no
	// further back than that many of the shortest.
	cursor := max(from, schedule.Segment.Start, before-execution.EvaluationTime(shortest)*execution.EvaluationTime(most+1))
	var slots []execution.EvaluationTime
	if cursor < before && len(schedule.DuePlanRefs(cursor)) > 0 {
		slots = append(slots, cursor)
	}
	for {
		next, ok := schedule.NextSlotAfter(cursor)
		if !ok || next >= before {
			break
		}
		slots, cursor = append(slots, next), next
	}
	return slots[max(len(slots)-most, 0):]
}

// longestTriggerWindow is the most points one of the Plans judges a trigger
// on.
func longestTriggerWindow(plans []execution.DuePlan) uint32 {
	longest := uint32(0)
	for _, due := range plans {
		levels := due.CompiledPlan.Levels()
		for _, level := range levels.All() {
			longest = max(longest, level.Trigger().WindowSize)
		}
	}
	return longest
}
