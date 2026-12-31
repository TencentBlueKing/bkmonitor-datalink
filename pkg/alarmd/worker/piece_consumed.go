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
	"context"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// sourcesFact is what the Slot says of its Plans' sources as it completes
// (016 B9 6.1): every Plan its frozen activation names sources for, and of
// its due Plans those that took up what their sources gave them
// (execution.GapGuardSnapshot.PieceSources) - at once where the sources gave
// nothing to carry or the Plan's own marker was newer, and only once this
// round stated its own marker where they gave it a hole, the hole then under
// its own name; and, where its round started from their no-data memory
// (rounds), only once that memory was stored under its own name. A Plan the
// round changed or withheld consumed nothing. A Plan joined back unsplit
// consumes them only as it clears what their split kept (clearJoinedSplit).
// Nil where the Slot's frozen Plans named no sourced set: it says nothing,
// and Progress keeps what it had.
func (apply *slotApply) sourcesFact(ctx context.Context, rounds *crossPieceRounds, stored map[execution.PlanNoDataIdentity]bool,
) *execution.SlotSourcesFact {
	if apply.header.Sourced == nil {
		return nil
	}
	sourced := make(map[execution.PlanKey]execution.EvaluationTime, len(apply.header.Sourced.Plans))
	for _, plan := range apply.header.Sourced.Plans {
		sourced[plan.Plan] = plan.From
	}
	fact := &execution.SlotSourcesFact{Sourced: append([]execution.PlanSourcesFrom{}, apply.header.Sourced.Plans...),
		Consumed: []execution.PlanSourcesFrom{}}
	for _, due := range apply.header.DuePlans {
		snapshot, found := apply.loadedGaps.Find(due.GapIdentity())
		taken := snapshot.PieceSources
		if !found || taken == nil || apply.changed(due) {
			continue
		}
		if _, withheld := apply.withheldNoData[due.Identity]; withheld {
			continue
		}
		if _, stated := apply.gapStated[due.Identity]; taken.Held && !stated {
			continue
		}
		// The no-data side too (016 B9 6.1, item 3, point 8): a memory taken up and not written would be read from
		// nothing once its sources counted consumed.
		if rounds != nil && rounds.inherited[due.Identity] && !stored[due.NoDataIdentity()] {
			continue
		}
		// And its end index: entries not taken up, or taken up and not written, would be lost with their sources once
		// these counted consumed - the alerts they end no longer ending on no data.
		if rounds != nil && rounds.endsUntaken[due.Identity] {
			continue
		}
		// Named Sourced at the same cutover, or not said: what the Slot says
		// is held to that shape, and a Plan the frozen activation does not
		// name is not one to have consumed.
		if from, named := sourced[due.Key()]; !named || from != taken.From {
			continue
		}
		if !apply.clearJoinedSplit(ctx, due) {
			continue
		}
		fact.Consumed = append(fact.Consumed, execution.PlanSourcesFrom{Plan: due.Key(), From: taken.From})
	}
	execution.SortPlanSourcesFrom(fact.Consumed)
	return fact
}

// noteGapStated records that plan stated a marker of its own this attempt.
func (apply *slotApply) noteGapStated(plan execution.PlanIdentity) {
	if apply.gapStated == nil {
		apply.gapStated = make(map[execution.PlanIdentity]struct{})
	}
	apply.gapStated[plan] = struct{}{}
}

// clearJoinedSplit clears, as a Plan joined back unsplit consumes its sources, what the split they were pieces of kept
// of its groups spanning pieces (016 B9 6.1, item 3, point 4): its memory now holds where each absence began, and a
// later split of the generation would otherwise take a group over again from an entry of long ago. A clear that fails
// leaves the sources unconsumed, heard, for the next round to clear again. True where there is nothing to clear or it
// cleared: a piece, a Plan judging no absence, sources not pieces of a split by series hash or by salt.
func (apply *slotApply) clearJoinedSplit(ctx context.Context, due execution.DuePlan) bool {
	if !due.Shard.IsZero() || due.ShardSources == nil || len(due.ShardSources.Levels) == 0 || apply.coordinator == nil {
		return true
	}
	store := apply.coordinator.ports.CrossPieces
	if store == nil || due.CompiledPlan.NoData() == nil {
		return true
	}
	var pieces []execution.CrossPieceIdentity
	for _, source := range due.ShardSources.Levels[0] {
		if source.Shard != nil && execution.JudgesAbsenceAcrossPieces(*source.Shard) {
			pieces = append(pieces, execution.CrossPieceIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration, Shard: *source.Shard})
		}
	}
	if len(pieces) == 0 {
		return true
	}
	err := store.ClearCrossPieceSplit(ctx, execution.CrossPieceJudgedIdentity{Plan: due.Identity, StateGeneration: due.StateGeneration}, pieces)
	if err == nil {
		return true
	}
	if observe := apply.coordinator.ports.ObservePieceInherited; observe != nil {
		observe(observability.PieceInheritedNoData, observability.PieceInheritedSplitUncleared)
	}
	return false
}
