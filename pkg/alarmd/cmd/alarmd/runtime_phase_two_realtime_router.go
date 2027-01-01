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
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// phaseTwoRealtimeRouter is the worker's query port read by provider (016 B6 section 7b): a realtime Slot's read by
// the period source, and its missed rounds and their supplements too (016 B17), every other's by the polled access
// source as before. Which a Slot is is its Query Group's frozen facts': a realtime group's provider
// is in its query revision, so the router resolves a group's Plan once a revision, not once a read.
type phaseTwoRealtimeRouter struct {
	polled  execution.QueryExecutionSource
	periods execution.QueryExecutionSource
	plans   access.FrozenPlanSource
	// hold holds a group whose realtime Slot is read, under the lifecycle the Slot's ctx carries; release lets go of
	// one whose Slot reads realtime input no more.
	hold    func(ctx context.Context, queryGroup execution.QueryGroupIdentity)
	release func(ctx context.Context, queryGroup execution.QueryGroupIdentity)
	// contracts, when set, is shown each realtime Slot's contract as it is read, under the Slot's ctx: the early
	// judge's (phaseTwoRealtime.showEarlyContract).
	contracts func(context.Context, execution.FrozenExecutionContractRef)

	mu    sync.Mutex
	kinds map[execution.QueryGroupIdentity]realtimeKind
}

// realtimeKind is whether a group's Slots of a query revision read realtime input.
type realtimeKind struct {
	revision execution.QueryRevision
	realtime bool
}

func newPhaseTwoRealtimeRouter(polled, periods execution.QueryExecutionSource, plans access.FrozenPlanSource,
	hold, release func(context.Context, execution.QueryGroupIdentity)) (*phaseTwoRealtimeRouter, error) {
	if polled == nil || periods == nil || plans == nil || hold == nil || release == nil {
		return nil, errors.New("alarmd: the query port reads by the polled source and the period source, the frozen Plans, and holds")
	}
	return &phaseTwoRealtimeRouter{polled: polled, periods: periods, plans: plans, hold: hold, release: release,
		kinds: map[execution.QueryGroupIdentity]realtimeKind{}}, nil
}

// Execute reads the Slot by its provider: a realtime Slot holds its group first, from its Runner's first realtime
// Slot on (holding is the runtime's, and asked again is let be). A Slot whose Plan the router cannot resolve is read
// as every Slot was before it, by the polled source, whose own resolve says why.
func (router *phaseTwoRealtimeRouter) Execute(ctx context.Context, request execution.QueryExecutionRequest,
	consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	realtime, err := router.realtime(ctx, request.Contract)
	if err != nil || !realtime {
		return router.polled.Execute(ctx, request, consumer)
	}
	if request.Operation == execution.OperationSupplement {
		// A round before the one being read, judged on what was read of it: nothing of the group is held for it.
		return router.periods.Execute(ctx, request, consumer)
	}
	router.hold(ctx, request.Contract.Slot.QueryGroup)
	if router.contracts != nil {
		router.contracts(ctx, request.Contract)
	}
	return router.periods.Execute(ctx, request, consumer)
}

// ReadMissedRounds asks for the missed rounds of the round asking by its provider: a realtime group's periods again, or
// a polled one's queries.
func (router *phaseTwoRealtimeRouter) ReadMissedRounds(ctx context.Context, request execution.MissedReadRequest) execution.MissedRead {
	source := router.polled
	if realtime, err := router.realtime(ctx, request.Contract); err == nil && realtime {
		source = router.periods
	}
	reader, ok := source.(execution.MissedRoundReader)
	if !ok {
		return execution.MissedRead{}
	}
	return reader.ReadMissedRounds(ctx, request)
}

// realtime says the group's Slots of contractRef's query revision read realtime input: as kept for the revision, or
// resolved and kept. A group that read realtime input and reads it no more is let go of.
func (router *phaseTwoRealtimeRouter) realtime(ctx context.Context, contractRef execution.FrozenExecutionContractRef) (bool, error) {
	queryGroup := contractRef.Slot.QueryGroup
	router.mu.Lock()
	kind, known := router.kinds[queryGroup]
	router.mu.Unlock()
	if known && kind.revision == contractRef.QueryRevision {
		return kind.realtime, nil
	}
	frozen, err := router.plans.ResolveFrozenPlan(ctx, contractRef)
	if err != nil {
		return false, err
	}
	realtime := realtimeperiod.ReadsRealtime(frozen)
	router.mu.Lock()
	router.kinds[queryGroup] = realtimeKind{revision: contractRef.QueryRevision, realtime: realtime}
	router.mu.Unlock()
	if known && kind.realtime && !realtime {
		router.release(ctx, queryGroup)
	}
	return realtime, nil
}

// DimensionValues lists the polled source's values: a realtime Slot is not sliced, and never lists them.
func (router *phaseTwoRealtimeRouter) DimensionValues(ctx context.Context, request execution.QueryExecutionRequest,
	dimensions []string, limit int, budget time.Duration) (map[string][]string, error) {
	lister, ok := router.polled.(execution.DimensionValuesSource)
	if !ok {
		return nil, errors.New("alarmd: the polled source lists no dimension values")
	}
	return lister.DimensionValues(ctx, request, dimensions, limit, budget)
}

// Forget drops what the router knows of a group let go of here.
func (router *phaseTwoRealtimeRouter) Forget(queryGroup execution.QueryGroupIdentity) {
	router.mu.Lock()
	defer router.mu.Unlock()
	delete(router.kinds, queryGroup)
}
