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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

// countingSlotReadHolds answers one hold for every Slot, counting the asks that freeze it - SlotReadHold, which
// writes the hold as in force from the Slot - apart from those that only peek.
type countingSlotReadHolds struct {
	hold         time.Duration
	froze, peeks int
}

func (holds *countingSlotReadHolds) ReadHold(execution.QueryGroupIdentity) time.Duration {
	return holds.hold
}

func (holds *countingSlotReadHolds) SlotReadHold(context.Context, execution.FrozenQueryGroupSchedule, execution.EvaluationTime,
	execution.OwnerFence) (time.Duration, error) {
	holds.froze++
	return holds.hold, nil
}

func (holds *countingSlotReadHolds) PeekSlotReadHold(execution.FrozenQueryGroupSchedule, execution.EvaluationTime) (time.Duration, error) {
	holds.peeks++
	return holds.hold, nil
}

// sealingSlotCatalog is the fixture's catalog with the seal a peek asks for, counting the Slots it seals that way
// apart from those it freezes.
type sealingSlotCatalog struct {
	*fakeSlotCatalog
	frozen, sealed int
}

func (catalog *sealingSlotCatalog) FreezeSlotContract(ctx context.Context, request execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	catalog.frozen++
	return catalog.fakeSlotCatalog.FreezeSlotContract(ctx, request)
}

func (catalog *sealingSlotCatalog) PeekSlotContractFact(ctx context.Context, request execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	catalog.sealed++
	return catalog.fakeSlotCatalog.FreezeSlotContract(ctx, request)
}

// sealingSlotSource is newProductionSlotSourceForTest over a catalog with the seal a peek asks for.
func sealingSlotSource(t *testing.T, catalog *sealingSlotCatalog, load execution.ProgressLoadResult, at time.Time) *ProductionSlotSource {
	t.Helper()
	return mustProductionSlotSource(t, &sequenceOwnerSession{fences: []execution.OwnerFence{testFence(7)}}, catalog,
		&fakeProgressReader{result: load, catalog: catalog.fakeSlotCatalog}, at)
}

// A Slot peeked ahead of its Runner is sealed by the catalog's seal that observes nothing, never frozen as a Slot is -
// a freeze reports the frozen Plan generation stage once a Slot - and a catalog without that seal peeks none rather
// than freeze in its place (016 B5, B6).
func TestASlotPeekedIsSealedWithoutObservingAndNeverFrozen(t *testing.T) {
	schedule := schedulerSchedule(t, 60, 60, nil, "snapshot-1", 1)
	catalog := &sealingSlotCatalog{fakeSlotCatalog: &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedule}}}
	source := sealingSlotSource(t, catalog, foundProgress(120, 60), time.Unix(130, 0))
	if _, err := source.PeekSlotContract(context.Background(), 120); err != nil {
		t.Fatal(err)
	}
	if catalog.sealed != 1 || catalog.frozen != 0 {
		t.Errorf("a peek sealed %d and froze %d, want sealed once and frozen never", catalog.sealed, catalog.frozen)
	}
	unsealing := newProductionSlotSourceForTest(t, &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedule}},
		foundProgress(120, 60), time.Unix(130, 0))
	if contract, err := unsealing.PeekSlotContract(context.Background(), 120); err == nil {
		t.Errorf("a catalog without the seal peeked %+v, want refused", contract)
	}
}

// The contract a Slot would be frozen with is asked ahead of it without freezing it: it is the contract its Runner
// freezes when the Slot comes due, its read hold peeked and no hold written - what a realtime group is held by ahead
// of its next Slot, and an early point judged by ahead of its own (016 B5, B6). A Slot off its schedule has none.
func TestASlotsContractIsPeekedAsItWillBeFrozenWithoutWritingItsHold(t *testing.T) {
	schedule := schedulerSchedule(t, 60, 60, nil, "snapshot-1", 1)
	catalog := &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedule}}
	peeking := sealingSlotSource(t, &sealingSlotCatalog{fakeSlotCatalog: catalog}, foundProgress(120, 60), time.Unix(130, 0))
	holds := &countingSlotReadHolds{hold: 5 * time.Second}
	peeking.readHolds = holds
	peeked, err := peeking.PeekSlotContract(context.Background(), 120)
	if err != nil {
		t.Fatal(err)
	}
	if holds.froze != 0 || holds.peeks != 1 {
		t.Errorf("the read hold asked to freeze %d times and peeked %d, want peeked once and nothing written", holds.froze, holds.peeks)
	}
	freezing := newProductionSlotSourceForTest(t, catalog, foundProgress(120, 60), time.Unix(200, 0))
	freezing.readHolds = &countingSlotReadHolds{hold: 5 * time.Second}
	slot, due, _, err := freezing.Next(context.Background(), "query-group-1")
	if err != nil || !due {
		t.Fatalf("Next() due=%v error=%v", due, err)
	}
	if peeked != slot.Contract {
		t.Errorf("peeked %+v, want the contract the Slot is frozen with %+v", peeked, slot.Contract)
	}
	if contract, err := peeking.PeekSlotContract(context.Background(), 150); !errors.Is(err, ErrProgressOffSchedule) {
		t.Errorf("a Slot off its schedule peeked at %+v, err %v, want refused as off its schedule", contract, err)
	}
}

// refusingReadHolds is read holds that refuse a peek with refused, nil for none.
type refusingReadHolds struct {
	countingSlotReadHolds
	refused error
}

func (holds *refusingReadHolds) PeekSlotReadHold(execution.FrozenQueryGroupSchedule, execution.EvaluationTime) (time.Duration, error) {
	holds.peeks++
	return holds.hold, holds.refused
}

// unreadProgress is a Progress no read of which succeeds.
type unreadProgress struct{ err error }

func (progress unreadProgress) LoadProgress(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	return execution.ProgressLoadResult{}, progress.err
}

// begunSlot is a Slot frozen under hold by a process gone since, and the Progress it left: the Slot begun and unfinished.
func begunSlot(t *testing.T, catalog *fakeSlotCatalog, hold time.Duration) (FrozenSlot, execution.ProgressLoadResult) {
	t.Helper()
	source := newProductionSlotSourceForTest(t, catalog, foundProgress(120, 60), time.Unix(200, 0))
	source.readHolds = &countingSlotReadHolds{hold: hold}
	slot, due, _, err := source.Next(context.Background(), "query-group-1")
	if err != nil || !due {
		t.Fatalf("Next() due=%v error=%v", due, err)
	}
	load := foundProgress(slot.Contract.Slot.EvaluationTime, 60)
	load.Progress.UnfinishedSlot = &execution.UnfinishedSlotProjection{Contract: slot.Contract, DuePlanTargets: slot.DuePlanTargets.Clone(),
		EarliestQueryDeadlineUnixMilli: slot.EarliestQueryDeadlineUnixMilli, KeepUntilUnixMilli: slot.KeepUntilUnixMilli}
	return slot, load
}

// A process that takes over a Query Group in the middle of a Slot runs that Slot first, under the hold it began with.
// The Slot is peeked at the contract it began with, whether its read holds refuse to answer for the group or are at
// another hold by then: a realtime group is held by the answer, and refused it would be held only once the Slot had
// ended unread. Nothing is written for it.
func TestASlotBegunByAProcessGoneIsPeekedAtTheContractItBeganWith(t *testing.T) {
	catalog := &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedulerSchedule(t, 60, 60, nil, "snapshot-1", 1)}}
	for hold, refused := range map[time.Duration]error{5 * time.Second: readhold.ErrNotSeeded, 0: readhold.ErrNotSeeded, 7 * time.Second: nil} {
		began, load := begunSlot(t, catalog, hold)
		source := sealingSlotSource(t, &sealingSlotCatalog{fakeSlotCatalog: catalog}, load, time.Unix(200, 0))
		holds := &refusingReadHolds{countingSlotReadHolds: countingSlotReadHolds{hold: 9 * time.Second}, refused: refused}
		source.readHolds = holds
		peeked, err := source.PeekSlotContract(context.Background(), 120)
		if err != nil || peeked != began.Contract {
			t.Errorf("held %v: peeked %+v (%v), want the contract the Slot began with %+v", hold, peeked, err, began.Contract)
		}
		resumed, due, _, err := source.Next(context.Background(), "query-group-1")
		if err != nil || !due || resumed.Contract != peeked {
			t.Errorf("held %v: the Runner resumes %+v (due %v, %v), want what was peeked", hold, resumed.Contract, due, err)
		}
		if holds.froze != 0 {
			t.Errorf("held %v: %d holds written, want none", hold, holds.froze)
		}
	}
}

// A peek refused stays refused, by why, for any Slot not begun: none of the group is, or another is. With the Progress
// unread as well, both are said.
func TestAPeekRefusedStaysRefusedForASlotNotBegun(t *testing.T) {
	catalog := &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedulerSchedule(t, 60, 60, nil, "snapshot-1", 1)}}
	_, begun := begunSlot(t, catalog, 5*time.Second)
	for name, tc := range map[string]struct {
		load execution.ProgressLoadResult
		at   execution.EvaluationTime
	}{
		"no Slot begun":      {load: foundProgress(120, 60), at: 120},
		"another Slot begun": {load: begun, at: 180},
		"no Progress yet":    {load: missingProgress(), at: 120},
	} {
		source := sealingSlotSource(t, &sealingSlotCatalog{fakeSlotCatalog: catalog}, tc.load, time.Unix(200, 0))
		source.readHolds = &refusingReadHolds{refused: readhold.ErrNotSeeded}
		if contract, err := source.PeekSlotContract(context.Background(), tc.at); !errors.Is(err, readhold.ErrNotSeeded) {
			t.Errorf("%s: peeked %+v (%v), want refused as the read holds refused it", name, contract, err)
		}
	}
	unread := errors.New("fixture: Progress unread")
	source := sealingSlotSource(t, &sealingSlotCatalog{fakeSlotCatalog: catalog}, begun, time.Unix(200, 0))
	source.readHolds, source.progress = &refusingReadHolds{refused: readhold.ErrNotSeeded}, unreadProgress{unread}
	if _, err := source.PeekSlotContract(context.Background(), 120); !errors.Is(err, readhold.ErrNotSeeded) || !errors.Is(err, unread) {
		t.Errorf("the Progress unread: %v, want both reasons said", err)
	}
}
