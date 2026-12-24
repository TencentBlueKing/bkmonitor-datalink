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
	"context"
	"errors"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// slotContractPeeker is a Query Group's runtime that tells the contract its Runner will freeze a Slot with, ahead of
// it and writing nothing (scheduler.ProductionSlotSource.PeekSlotContract).
type slotContractPeeker interface {
	peekSlotContract(context.Context, execution.EvaluationTime) (execution.FrozenExecutionContractRef, error)
}

// The production runtime peeks its Slots: were its method renamed, every Hold and every early point would find none.
var _ slotContractPeeker = (*productionPhaseTwoQueryGroup)(nil)

// peekSlotContract is the contract the Query Group's Runner will freeze the Slot at at with, peeked from the Slot
// source it freezes Slots with.
func (runtime *productionPhaseTwoQueryGroup) peekSlotContract(ctx context.Context, at execution.EvaluationTime) (
	execution.FrozenExecutionContractRef, error) {
	if runtime == nil || runtime.source == nil {
		return execution.FrozenExecutionContractRef{}, errFrozenPlanNotHeld
	}
	return runtime.source.PeekSlotContract(ctx, at)
}

// peekedFrozenPlans resolves a Slot's contract to its Plans as a frozen Slot's are (ResolveFrozenPlan), and as a Slot
// peeked ahead of its Runner's is, observing no freeze (ResolvePeekedFrozenPlan).
type peekedFrozenPlans interface {
	access.FrozenPlanSource
	ResolvePeekedFrozenPlan(context.Context, execution.FrozenExecutionContractRef) (access.FrozenPlan, error)
}

// errFrozenPlanNotHeld is FrozenPlanAt asked of a Query Group this replica does not hold, or whose runtime peeks no
// Slot.
var errFrozenPlanNotHeld = errors.New("alarmd: the Query Group is not held here, or its runtime peeks no Slot")

// FrozenPlanAt is the Plans the Query Group's Slot at at will be frozen with, as its Runner will freeze them, asked
// ahead of the Slot (016 B5, B6): the contract its Slot source peeks, and the Plans the worker resolves it to. A
// realtime group is held by them at its next Slot, and an early point judged by them at its own; nothing is written.
func (bundle *phaseTwoWorkerBundle) FrozenPlanAt(ctx context.Context, queryGroup execution.QueryGroupIdentity,
	at execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
	bundle.mu.RLock()
	lifecycle, owned := bundle.runners[queryGroup]
	bundle.mu.RUnlock()
	if !owned || lifecycle == nil {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errFrozenPlanNotHeld
	}
	peeker, peeks := lifecycle.runner.(slotContractPeeker)
	if !peeks || bundle.dependencies.FrozenPlans == nil {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errFrozenPlanNotHeld
	}
	contract, err := peeker.peekSlotContract(ctx, at)
	if err != nil {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	plan, err := bundle.dependencies.FrozenPlans.ResolvePeekedFrozenPlan(ctx, contract)
	if err != nil {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	return contract, plan, nil
}

// nextSlotPeeker is a Query Group's runtime that tells the Slot its Runner runs next, writing nothing
// (scheduler.ProductionSlotSource.PeekNextSlot).
type nextSlotPeeker interface {
	peekNextSlot(context.Context) (execution.EvaluationTime, error)
}

// The production runtime peeks its next Slot: were its method renamed, no realtime group would be held.
var _ nextSlotPeeker = (*productionPhaseTwoQueryGroup)(nil)

// peekNextSlot is the Slot the Query Group's Runner runs next, peeked from its Slot source.
func (runtime *productionPhaseTwoQueryGroup) peekNextSlot(ctx context.Context) (execution.EvaluationTime, error) {
	if runtime == nil || runtime.source == nil {
		return 0, errFrozenPlanNotHeld
	}
	return runtime.source.PeekNextSlot(ctx)
}

// realtimeNextSlot is the Slot the Query Group's Runner runs next (realtimeruntime's NextSlot): its Progress' next
// Slot, or its schedule's first while it has no Progress yet, so a group new to the catalog is held from its first
// Slot rather than waiting for a Progress that Slot writes (016 B6 section 2).
func (bundle *phaseTwoWorkerBundle) realtimeNextSlot(ctx context.Context, queryGroup execution.QueryGroupIdentity) (
	execution.EvaluationTime, error) {
	bundle.mu.RLock()
	lifecycle, owned := bundle.runners[queryGroup]
	bundle.mu.RUnlock()
	if !owned || lifecycle == nil {
		return 0, errFrozenPlanNotHeld
	}
	peeker, peeks := lifecycle.runner.(nextSlotPeeker)
	if !peeks {
		return 0, errFrozenPlanNotHeld
	}
	return peeker.peekNextSlot(ctx)
}
