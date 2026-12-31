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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// reaskSlot is the Slot at at, frozen by Next off a record with missed
// rounds, and the source that froze it.
func reaskSlot(t *testing.T, interval int64, segmentStart, at execution.EvaluationTime, now int64, missed *execution.MissedRounds) (*ProductionSlotSource, *fakeSlotCatalog, FrozenSlot) {
	t.Helper()
	catalog := &fakeSlotCatalog{t: t, schedules: []execution.FrozenQueryGroupSchedule{schedulerSchedule(t, interval, segmentStart, nil, "snapshot-1", 1)}}
	progress := foundProgress(at, at-execution.EvaluationTime(interval))
	progress.Progress.Missed = missed
	source := newProductionSlotSourceForTest(t, catalog, progress, time.Unix(now, 0))
	slot, due, _, err := source.Next(context.Background(), "query-group-1")
	if err != nil || !due || slot.Contract.Slot.EvaluationTime != at {
		t.Fatalf("Next() = %d (due %t, %v), want the Slot at %d", slot.Contract.Slot.EvaluationTime, due, err, at)
	}
	return source, catalog, slot
}

// Which missed rounds a round asks for again, and which it gives up by why
// (018 section 5): as many as its trigger window is long, at least five and
// at most ten; of its own Segment; still kept. Every round is one of the
// two, and the ones given up are the oldest.
func TestWhichMissedRoundsARoundAsksForAgain(t *testing.T) {
	given := func(outcome execution.ReaskOutcome, rounds uint64) execution.ReaskOutcomeCount {
		return execution.ReaskOutcomeCount{Outcome: outcome, Rounds: rounds}
	}
	for _, test := range []struct {
		name         string
		interval     int64
		segmentStart execution.EvaluationTime
		at           execution.EvaluationTime
		now          int64
		window       uint32
		missed       execution.MissedRounds
		want         []execution.EvaluationTime
		givenUp      []execution.ReaskOutcomeCount
		givenUpLast  execution.EvaluationTime
	}{
		{"one", 60, 60, 1200, 1231, 1, execution.MissedRounds{From: 1140, Rounds: 1}, []execution.EvaluationTime{1140}, nil, 0},
		{"five", 60, 60, 1200, 1231, 1, execution.MissedRounds{From: 900, Rounds: 5}, []execution.EvaluationTime{900, 960, 1020, 1080, 1140}, nil, 0},
		{"six", 60, 60, 1200, 1231, 5, execution.MissedRounds{From: 840, Rounds: 6}, []execution.EvaluationTime{900, 960, 1020, 1080, 1140},
			[]execution.ReaskOutcomeCount{given(execution.ReaskTooMany, 1)}, 840},
		{"a longer trigger window", 60, 60, 1200, 1231, 7, execution.MissedRounds{From: 780, Rounds: 7},
			[]execution.EvaluationTime{780, 840, 900, 960, 1020, 1080, 1140}, nil, 0},
		{"one longer than the most", 60, 60, 1200, 1231, 30, execution.MissedRounds{From: 480, Rounds: 12},
			[]execution.EvaluationTime{600, 660, 720, 780, 840, 900, 960, 1020, 1080, 1140}, []execution.ReaskOutcomeCount{given(execution.ReaskTooMany, 2)}, 540},
		{"a day of them", 60, 60, 90_000, 90_031, 1, execution.MissedRounds{From: 3_600, Rounds: 1440},
			[]execution.EvaluationTime{89_700, 89_760, 89_820, 89_880, 89_940}, []execution.ReaskOutcomeCount{given(execution.ReaskTooMany, 1435)}, 89_640},
		{"some before the Segment", 60, 1080, 1200, 1231, 1, execution.MissedRounds{From: 900, Rounds: 5}, []execution.EvaluationTime{1080, 1140},
			[]execution.ReaskOutcomeCount{given(execution.ReaskConfigChanged, 3)}, 900},
		{"all before the Segment", 60, 1200, 1200, 1231, 1, execution.MissedRounds{From: 1080, Rounds: 2}, nil,
			[]execution.ReaskOutcomeCount{given(execution.ReaskConfigChanged, 2)}, 1080},
		{"past being kept", 300, 300, 1500, 1590, 1, execution.MissedRounds{From: 300, Rounds: 4}, []execution.EvaluationTime{900, 1200},
			[]execution.ReaskOutcomeCount{given(execution.ReaskContractExpired, 2)}, 600},
	} {
		t.Run(test.name, func(t *testing.T) {
			missed := test.missed
			source, _, slot := reaskSlot(t, test.interval, test.segmentStart, test.at, test.now, &missed)
			slot.TriggerWindow = test.window
			reask := source.PlanReask(context.Background(), slot)
			if err := reask.Validate(slot.Contract); err != nil {
				t.Fatalf("%v: %+v", err, reask)
			}
			var got []execution.EvaluationTime
			for _, round := range reask.Rounds {
				got = append(got, round.Contract.Slot.EvaluationTime)
			}
			if !reflect.DeepEqual(got, test.want) || !reflect.DeepEqual(reask.GivenUp, test.givenUp) {
				t.Fatalf("asks for %v and gives up %v, want %v and %v", got, reask.GivenUp, test.want, test.givenUp)
			}
			last := missed.From
			if len(test.want) > 0 {
				last = test.want[len(test.want)-1]
			}
			if reask.First != missed.From || reask.Total != missed.Rounds || reask.Last != last || reask.GivenUpLast != test.givenUpLast {
				t.Fatalf("accounts for %d from %d to %d, given up to %d, want %+v to %d and %d", reask.Total, reask.First, reask.Last,
					reask.GivenUpLast, missed, last, test.givenUpLast)
			}
		})
	}
}

// A round missed whole is judged with no part of it judged before, one a part
// of was is not (execution.SupplementScope.Unjudged): both as the record says.
func TestAMissedRoundIsJudgedForWhatOfItWasNot(t *testing.T) {
	for _, partJudged := range []bool{false, true} {
		source, _, slot := reaskSlot(t, 60, 60, 1200, 1231, &execution.MissedRounds{From: 1080, Rounds: 2, PartJudged: partJudged})
		reask := source.PlanReask(context.Background(), slot)
		if reask.PartJudged != partJudged || len(reask.Rounds) != 2 {
			t.Fatalf("a part judged %t: planned %+v", partJudged, reask)
		}
		for _, round := range reask.Rounds {
			if want := (execution.SupplementScope{All: true, Unjudged: !partJudged}); round.Supplement == nil || !reflect.DeepEqual(*round.Supplement, want) {
				t.Errorf("a part judged %t: the round %d is judged for %+v, want %+v", partJudged, round.Contract.Slot.EvaluationTime, round.Supplement, want)
			}
		}
	}
}

// A round begun on another worker is resumed on this one, which was told no
// read hold of the Query Group yet: its missed rounds are planned with its own.
func TestARoundResumedElsewherePlansItsMissedRounds(t *testing.T) {
	source, _, slot := reaskSlot(t, 60, 60, 1200, 1231, &execution.MissedRounds{From: 1080, Rounds: 2})
	source.readHolds = unseededHolds{}
	slot.Contract.ReadHoldMillis = 7_000
	reask := source.PlanReask(context.Background(), slot)
	if reask.NotPlanned != "" || len(reask.Rounds) != 2 {
		t.Fatalf("planned %+v, want both of its missed rounds", reask)
	}
	for _, round := range reask.Rounds {
		if round.Contract.ReadHoldMillis != 7_000 {
			t.Errorf("the round %d is held %d ms, want the round's own 7000", round.Contract.Slot.EvaluationTime, round.Contract.ReadHoldMillis)
		}
	}
}

// unseededHolds is readhold's answer for a Query Group none of whose Slots was
// frozen in the process.
type unseededHolds struct{ changingReadHold }

func (unseededHolds) PeekSlotReadHold(execution.FrozenQueryGroupSchedule, execution.EvaluationTime) (time.Duration, error) {
	return 0, errors.New("alarmd readhold: group not seeded")
}

// slotHolds is the read hold of each Slot, none for one not named.
type slotHolds map[execution.EvaluationTime]time.Duration

func (slotHolds) ReadHold(execution.QueryGroupIdentity) time.Duration { return 0 }

func (holds slotHolds) SlotReadHold(_ context.Context, schedule execution.FrozenQueryGroupSchedule, at execution.EvaluationTime, _ execution.OwnerFence) (time.Duration, error) {
	return holds.PeekSlotReadHold(schedule, at)
}

func (holds slotHolds) PeekSlotReadHold(_ execution.FrozenQueryGroupSchedule, at execution.EvaluationTime) (time.Duration, error) {
	return holds[at], nil
}

// A round is kept by its own read hold: one held long may still be kept when
// the round after it is not. It is given up with that one, as it could only
// be judged with the round after it missing; every round is accounted for.
func TestARoundStillKeptBeforeOneThatIsNotIsGivenUpWithIt(t *testing.T) {
	source, _, slot := reaskSlot(t, 300, 300, 1500, 1590, &execution.MissedRounds{From: 300, Rounds: 4})
	source.readHolds = slotHolds{300: 15 * time.Minute}
	if _, err := source.FreezeSupplement(context.Background(), 300, (15 * time.Minute).Milliseconds()); err != nil {
		t.Fatalf("the oldest round is not kept (%v): the case tests nothing", err)
	}
	reask := source.PlanReask(context.Background(), slot)
	if err := reask.Validate(slot.Contract); err != nil {
		t.Fatalf("%v: %+v", err, reask)
	}
	want := []execution.ReaskOutcomeCount{{Outcome: execution.ReaskContractExpired, Rounds: 2}}
	if len(reask.Rounds) != 2 || reask.Rounds[0].Contract.Slot.EvaluationTime != 900 || !reflect.DeepEqual(reask.GivenUp, want) || reask.GivenUpLast != 600 {
		t.Fatalf("asks for %d rounds, gives up %+v to %d; want the last two asked for and %+v to 600", len(reask.Rounds), reask.GivenUp, reask.GivenUpLast, want)
	}
}

// A round that cannot plan its missed ones says why, and one whose record has
// none plans nothing.
func TestMissedRoundsThatCannotBePlannedSayWhy(t *testing.T) {
	source, catalog, slot := reaskSlot(t, 60, 60, 1200, 1231, &execution.MissedRounds{From: 1080, Rounds: 2})
	catalog.freezeErr = errors.New("redis: connection refused")
	want := &execution.Reask{First: 1080, Last: 1080, Total: 2, NotPlanned: execution.ReaskNotPlannedReadFailed,
		PlanFailure: "redis: connection refused"}
	if got := source.PlanReask(context.Background(), slot); !reflect.DeepEqual(got, want) || got.Validate(slot.Contract) != nil {
		t.Fatalf("planned %+v, want %+v", got, want)
	}
	source, _, slot = reaskSlot(t, 60, 60, 1200, 1231, nil)
	if got := source.PlanReask(context.Background(), slot); got != nil {
		t.Fatalf("planned %+v for a record with none", got)
	}
}

// The Runner hands the plan to a round that sends its query, and to no other.
func TestTheRunnerPlansMissedRoundsForARoundThatQueries(t *testing.T) {
	missed := &execution.MissedRounds{From: 1080, Rounds: 2}
	source, _, slot := reaskSlot(t, 60, 60, 1200, 1231, missed)
	for _, expired := range []bool{false, true} {
		executor := &supplementExecutor{}
		served := slot
		if expired {
			served.Recovery = SlotRecoveryFacts{Disposition: ReplayExpired, Reason: ReplayExpiredByAge, Distance: 1}
		}
		planner := &reaskSource{planner: source, slot: served}
		runner, err := NewRunner("query-group-1", &fakeSession{fence: slot.Dispatch.OwnerFence}, planner, executor, NewFlightCoordinator(),
			func() time.Time { return time.Unix(1231, 0) })
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := runner.RunOne(context.Background()); err != nil || len(executor.requests) != 1 {
			t.Fatalf("expired %t: %d rounds ran (%v)", expired, len(executor.requests), err)
		}
		reask := executor.requests[0].Reask
		if expired && reask != nil || !expired && (reask == nil || len(reask.Rounds) != 2) {
			t.Fatalf("expired %t: the round carries %+v", expired, reask)
		}
	}
}

// reaskSource serves one Slot and plans it as the source that froze it.
type reaskSource struct {
	planner *ProductionSlotSource
	slot    FrozenSlot
}

func (source *reaskSource) Next(context.Context, execution.QueryGroupIdentity) (FrozenSlot, bool, SlotDueFacts, error) {
	return source.slot, true, SlotDueFacts{}, nil
}

func (source *reaskSource) PlanReask(ctx context.Context, slot FrozenSlot) *execution.Reask {
	return source.planner.PlanReask(ctx, slot)
}
