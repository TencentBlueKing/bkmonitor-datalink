// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"errors"
	"fmt"
	"sort"
)

// PlanSourcesFrom is a Plan and the cutover its piece's sources were named at
// (ShardSourceLevels.From).
type PlanSourcesFrom struct {
	Plan PlanKey
	From EvaluationTime
}

// SlotSourcesFact is what a Slot that applied its Plans says of their pieces'
// sources (016 B9 6.1). Sourced is every Plan of the activation the Slot was
// frozen with whose activation names sources, due or not; Consumed is those of
// its due Plans that took up what their sources gave them this round. Each is
// by PlanKey, ascending and once, and a Plan Consumed is Sourced at the same
// cutover. Sourced empty is an activation that names no sources at all, which
// is a fact, unlike a Slot that says nothing (SlotCompletion.Sources nil): the
// two are told apart, so neither list is omitted.
type SlotSourcesFact struct {
	Sourced  []PlanSourcesFrom
	Consumed []PlanSourcesFrom
}

// PieceSourcesTaken is what a piece's round took up from its sources for its
// Plan's marker: the cutover the sources were named at, and Held when what it
// took up holds a scope GAPPED or WARMING - which the Plan has to write under
// its own name before it has consumed its sources. Not held, the sources gave
// it nothing to carry, or its own marker was written since they were named.
type PieceSourcesTaken struct {
	From EvaluationTime
	Held bool
}

// PlansConsumed is which of a group's Plans consumed their pieces' sources,
// as its Progress said them when its Slot was navigated from it
// (ScheduleProgress.SourcesConsumed): none listed for a group without
// Progress, which has consumed none.
type PlansConsumed struct {
	Plans []PlanSourcesFrom
}

// PlansSourced is the Plans of the activation a Slot was frozen with whose
// activation names sources, due or not, each by the cutover the sources were
// named at, by PlanKey: what a Slot that applies its Plans says Sourced
// (SlotSourcesFact). Plans empty is an activation that names none.
type PlansSourced struct {
	Plans []PlanSourcesFrom
}

// SortPlanSourcesFrom orders plans by PlanKey.
func SortPlanSourcesFrom(plans []PlanSourcesFrom) {
	sort.Slice(plans, func(left, right int) bool { return lessPlanKey(plans[left].Plan, plans[right].Plan) })
}

// Validate holds a Slot's word on its Plans' sources to its shape.
func (fact SlotSourcesFact) Validate() error {
	if err := validatePlansSourcedFrom("sourced", fact.Sourced); err != nil {
		return err
	}
	if err := validatePlansSourcedFrom("consumed", fact.Consumed); err != nil {
		return err
	}
	sourced := make(map[PlanKey]EvaluationTime, len(fact.Sourced))
	for _, plan := range fact.Sourced {
		sourced[plan.Plan] = plan.From
	}
	for _, plan := range fact.Consumed {
		if from, named := sourced[plan.Plan]; !named || from != plan.From {
			return errors.New("alarmd execution: a Plan consumed sources its activation does not name at that cutover")
		}
	}
	return nil
}

// validatePlansSourcedFrom holds a list of Plans by their sources' cutover to
// PlanKey order, each once and at a cutover.
func validatePlansSourcedFrom(list string, plans []PlanSourcesFrom) error {
	for index, plan := range plans {
		if plan.From <= 0 {
			return fmt.Errorf("alarmd execution: a %s Plan's sources are at no cutover", list)
		}
		if index > 0 && !lessPlanKey(plans[index-1].Plan, plan.Plan) {
			return fmt.Errorf("alarmd execution: %s Plans out of PlanKey order or named twice", list)
		}
	}
	return nil
}

// lessPlanKey orders PlanKeys by their Plan, then their piece.
func lessPlanKey(left, right PlanKey) bool {
	if left.PlanIdentity != right.PlanIdentity {
		return lessPlanIdentity(left.PlanIdentity, right.PlanIdentity)
	}
	return left.ShardIndex < right.ShardIndex
}

// MergeSourcesConsumed is a group's consumed Plans after a round that says
// sources: those before whose activation still names their sources at the
// same cutover, and those the round consumed, by PlanKey; nil when none. A
// round that says nothing of sources leaves them as they were.
func MergeSourcesConsumed(before []PlanSourcesFrom, round *SlotSourcesFact) []PlanSourcesFrom {
	if round == nil {
		return append([]PlanSourcesFrom(nil), before...)
	}
	sourced := make(map[PlanKey]EvaluationTime, len(round.Sourced))
	for _, plan := range round.Sourced {
		sourced[plan.Plan] = plan.From
	}
	consumed := make(map[PlanKey]EvaluationTime, len(before)+len(round.Consumed))
	for _, plan := range before {
		if from, named := sourced[plan.Plan]; named && from == plan.From {
			consumed[plan.Plan] = plan.From
		}
	}
	for _, plan := range round.Consumed {
		consumed[plan.Plan] = plan.From
	}
	if len(consumed) == 0 {
		return nil
	}
	merged := make([]PlanSourcesFrom, 0, len(consumed))
	for plan, from := range consumed {
		merged = append(merged, PlanSourcesFrom{Plan: plan, From: from})
	}
	SortPlanSourcesFrom(merged)
	return merged
}
