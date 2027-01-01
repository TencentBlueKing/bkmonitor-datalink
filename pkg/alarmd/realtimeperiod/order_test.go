// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

type pieceReader struct {
	next  execution.EvaluationTime
	calls int
}

func (p *pieceReader) LoadProgressBatch(_ context.Context, ids []execution.ProgressIdentity) ([]execution.ProgressLoadResult, []error) {
	p.calls++
	return []execution.ProgressLoadResult{
		{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{Identity: ids[0], NextSlot: 180}},
		{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{Identity: ids[1], NextSlot: p.next}},
	}, make([]error, 2)
}

func TestSplitWaitsForOtherPiece(t *testing.T) {
	reader := &pieceReader{next: 120}
	split := execution.SeriesHashShard(0, 2)
	point := EarlyPoint{QueryGroup: "left", PeriodStart: 120, Held: HeldPlan{Facts: execution.QueryPlanFacts{Shard: &split}}}
	w := EarlyWriter{buckets: &PeriodBuckets{groups: map[execution.QueryGroupIdentity]*groupBuckets{"left": {}}}, config: EarlyWriterConfig{ReadPieces: reader, PieceGroups: func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error) {
		return []execution.ProgressIdentity{{QueryGroup: "left"}, {QueryGroup: "right"}}, nil
	}}}
	ctx := context.Background()
	if w.piecesReady(ctx, point) {
		t.Fatal("right can still recover")
	}
	reader.next = 180
	if !w.piecesReady(ctx, point) || !w.piecesReady(ctx, point) || reader.calls != 2 {
		t.Fatalf("calls=%d", reader.calls)
	}
	point.PeriodStart = 180
	if w.piecesReady(ctx, point) {
		t.Fatal("previous word reused")
	}
}

type regularProgress []execution.ProgressLoadResult

func (r regularProgress) LoadProgressBatch(context.Context, []execution.ProgressIdentity) ([]execution.ProgressLoadResult, []error) {
	return r, make([]error, len(r))
}

func TestRegularPieceProgress(t *testing.T) {
	ids := []execution.ProgressIdentity{{QueryGroup: "left"}, {QueryGroup: "right"}}
	groups := func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error) { return ids, nil }
	shard := execution.SeriesHashShard(0, 2)
	facts := execution.QueryPlanFacts{Shard: &shard, QueryDelaySeconds: 15}
	buckets := &PeriodBuckets{groups: map[execution.QueryGroupIdentity]*groupBuckets{"left": {}}}
	missing := execution.ProgressLoadResult{Status: execution.ProgressMissing}
	r := regularProgress{missing, missing}
	check := func(label string, mode pieceCheck, want bool) {
		t.Helper()
		if got := buckets.previousPieces(context.Background(), "left", facts, 120, groups, r, mode) == piecesClosed; got != want {
			t.Fatalf("%s got %v, want %v", label, got, want)
		}
	}
	check("cold regular", checkRegular, true)
	check("cold early", checkEarly, false)
	r[0] = execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{Identity: ids[0], NextSlot: 195}}
	check("missing sibling", checkRegular, false)
	r[1] = execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{Identity: ids[1], NextSlot: 135}}
	check("prior still due including query delay", checkRegular, false)
	status := func() pieceReadiness {
		return buckets.previousPieces(context.Background(), "left", facts, 120, groups, r, checkRegular)
	}
	if status() != piecesPending {
		t.Fatal("a slower peer is not a missing peer")
	}
	r[1].Progress.NextSlot = 195
	r[1].Progress.Missed = &execution.MissedRounds{From: 135, Rounds: 1}
	check("prior still replayable", checkRegular, false)
	r[0].Progress.Missed = r[1].Progress.Missed
	if status() != piecesSupplement {
		t.Fatal("cyclic wait on both supplements")
	}
	r[1].Progress.Missed = nil
	check("own replay must advance", checkRegular, true)
	check("own replay still blocks early", checkEarly, false)
	r[0].Progress.Missed = nil
	check("previous closed", checkRegular, true)
	check("previous closed early", checkEarly, true)
}

func TestOlderSupplementFirst(t *testing.T) {
	ids := []execution.ProgressIdentity{{QueryGroup: "left"}, {QueryGroup: "right"}}
	groups := func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error) { return ids, nil }
	shard := execution.SeriesHashShard(0, 2)
	facts := execution.QueryPlanFacts{Shard: &shard, QueryDelaySeconds: 15}
	buckets := &PeriodBuckets{groups: map[execution.QueryGroupIdentity]*groupBuckets{"left": {}}}
	left := &execution.ScheduleProgress{Identity: ids[0], NextSlot: 195, Missed: &execution.MissedRounds{From: 135, Rounds: 1}}
	right := &execution.ScheduleProgress{Identity: ids[1], NextSlot: 195, Missed: &execution.MissedRounds{From: 75, Rounds: 2}}
	r := regularProgress{{Status: execution.ProgressFound, Progress: left}, {Status: execution.ProgressFound, Progress: right}}
	check := func(mode pieceCheck, want pieceReadiness) {
		t.Helper()
		got := buckets.previousPieces(context.Background(), "left", facts, 120, groups, r, mode)
		if got != want {
			t.Fatalf("mode %d got %d want %d", mode, got, want)
		}
	}
	check(checkEarly, piecesPending)
	check(checkRegular, piecesPending)
	left.Missed, right.Missed = right.Missed, left.Missed
	check(checkRegular, piecesSupplement)
	left.Missed, right.Missed = right.Missed, left.Missed
	right.NextSlot = 135
	right.Missed.Rounds = 1
	check(checkCarry, piecesPending)
	check(checkLastReplay, piecesUnknown)
	right.Missed = nil
	check(checkCarry, piecesUnknown)
}

func TestShortReadRequiresTheFrozenContract(t *testing.T) {
	contract := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "piece", EvaluationTime: 180}}
	kept := &stallPeriod{start: 120, deferred: contract, input: PeriodInput{Start: 120, Partial: "seen"}}
	source := &Source{stalls: map[execution.QueryGroupIdentity]*stallGroup{"piece": {previous: kept}}}
	if source.deferredShort(contract, 120).Partial != "seen" {
		t.Fatal("lost the short read")
	}
	other := contract
	other.ScheduleSegmentStart = 60
	if source.deferredShort(other, 120).Partial != "" || source.deferredShort(contract, 180).Partial != "" {
		t.Fatal("shared a stale read")
	}
	source.Release("piece")
	if source.deferredShort(contract, 120).Partial != "" {
		t.Fatal("kept a prior owner's read")
	}
}

func TestShortMayResolveItsPeersCurrentLow(t *testing.T) {
	ids := []execution.ProgressIdentity{{QueryGroup: "left"}, {QueryGroup: "right"}}
	groups := func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error) { return ids, nil }
	sh := execution.SeriesHashShard(0, 2)
	facts := execution.QueryPlanFacts{Shard: &sh}
	plan := execution.PlanIdentity{TenantID: "test", BusinessID: "2", StrategyID: "1"}
	b := &PeriodBuckets{groups: map[execution.QueryGroupIdentity]*groupBuckets{"left": {plans: map[execution.PlanIdentity]HeldPlan{plan: {Facts: facts}}}}}
	left := &execution.ScheduleProgress{Identity: ids[0], NextSlot: 180, Missed: &execution.MissedRounds{From: 120, Rounds: 1}}
	right := &execution.ScheduleProgress{Identity: ids[1], NextSlot: 120}
	r := regularProgress{{Status: execution.ProgressFound, Progress: left}, {Status: execution.ProgressFound, Progress: right}}
	ctx := context.Background()
	if b.previousPieces(ctx, "left", facts, 120, groups, r, checkRegular) != piecesPending {
		t.Fatal("unstarted peer")
	}
	right.UnfinishedSlot = &execution.UnfinishedSlotProjection{
		Contract:                       execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "right", EvaluationTime: 120}, SnapshotRevision: "s", QueryRevision: "q", ScheduleRevision: "r", ScheduleSegmentStart: 60, DuePlanSetDigest: "plans"},
		DuePlanTargets:                 execution.FrozenDuePlanTargets{DuePlanSetDigest: "plans", Plans: []execution.PlanKey{{PlanIdentity: plan, ShardIndex: 1}}},
		EarliestQueryDeadlineUnixMilli: 121000, KeepUntilUnixMilli: 122000}
	if err := right.Validate(); err != nil {
		t.Fatal(err)
	}
	if b.previousPieces(ctx, "left", facts, 120, groups, r, checkRegular) != piecesSupplement {
		t.Fatal("waited for the peer before resolving our own debt")
	}
	if b.previousPieces(ctx, "left", facts, 120, groups, r, checkEarly) == piecesClosed {
		t.Fatal("early high crossed a possible recovery")
	}
	slot := execution.SlotIdentity{QueryGroup: "left", EvaluationTime: 120}
	if b.PassedPieces(ctx, slot, plan, groups, r) != "" {
		t.Fatal("uncommitted peer")
	}
	right.UnfinishedSlot = nil
	right.NextSlot = 180
	if b.PassedPieces(ctx, slot, plan, groups, r) != "1" {
		t.Fatal("committed peer not recognized")
	}
	right.Missed = left.Missed
	if b.PassedPieces(ctx, slot, plan, groups, r) != "" {
		t.Fatal("peer can still supplement")
	}
}
