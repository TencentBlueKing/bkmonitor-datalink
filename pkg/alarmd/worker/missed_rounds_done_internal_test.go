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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// One slice of a Query Group stays unanswered for rounds in a row: each is
// missed, and the slice answered in every one of them asks for none of them
// again - it was judged at each - while the other has every one to ask for
// once it is answered. What an attempt that was not committed judged is known
// to the one after it, and what it gave up is asked for again: the slice is
// past it only once the round is committed. The round that ends them lets go
// of all of it.
func TestASliceIsAskedForNoRoundItWasJudgedAt(t *testing.T) {
	const minute, first = execution.EvaluationTime(60), execution.EvaluationTime(1_700_000_040)
	at := func(round int) execution.EvaluationTime { return first + execution.EvaluationTime(round)*minute }
	requestOf := func(round, from int) execution.SlotExecutionRequest {
		request := execution.SlotExecutionRequest{}
		request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: at(round)}
		if from < round {
			request.Reask = &execution.Reask{First: at(from), Last: at(round - 1), Total: uint64(round - from)}
			for missed := from; missed < round; missed++ {
				one := execution.SlotExecutionRequest{}
				one.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: at(missed)}
				request.Reask.Rounds = append(request.Reask.Rounds, one)
			}
		}
		return request
	}
	unanswered := execution.SlotCompletion{Primary: &execution.PrimaryInputFact{Completeness: execution.CompletenessUnavailable}}
	missedRound := execution.MissedRoundsMove{Transient: true, PartJudged: true}
	var done missedDone
	for round := 0; round < 4; round++ {
		request := requestOf(round, 0)
		if request.Reask != nil {
			if outcomes, left := done.of(request, "answered"); len(left) != 0 {
				t.Fatalf("round %d: the slice judged at each round before is asked for %v of them, known %v", round, left, outcomes)
			}
			if _, left := done.of(request, "unanswered"); len(left) != round {
				t.Fatalf("round %d: the slice never answered is asked for %v, want all %d", round, left, round)
			}
		}
		failure := &roundFailure{}
		failure.noteJudged("answered")
		done.commit(request, unanswered, missedRound, failure)
	}

	// The fourth round's first attempt has the other slice answered and
	// asks: no time for the oldest, judged at the rest. It is not committed.
	request := requestOf(4, 0)
	asked := []execution.ReaskOutcome{execution.ReaskNoTime, execution.ReaskReasked, execution.ReaskReasked, execution.ReaskReasked}
	done.keepJudged(request, "unanswered", asked)
	if outcomes, left := done.of(request, "unanswered"); !reflect.DeepEqual(left, []int{0}) || !reflect.DeepEqual(outcomes[1:], asked[1:]) {
		t.Fatalf("the attempt after: %v, asked for %v again, want the oldest alone", outcomes, left)
	}
	// Its second attempt has no time for the oldest either, and is missed by
	// a third slice: the slice is past the oldest now.
	failure := &roundFailure{asked: &missedRounds{outcomes: make([]execution.ReaskOutcome, 4), slices: map[string][]execution.ReaskOutcome{}}}
	failure.asked.note("unanswered", asked)
	failure.noteJudged("unanswered")
	done.commit(request, unanswered, missedRound, failure)
	if outcomes, left := done.of(requestOf(5, 0), "unanswered"); len(left) != 0 || !reflect.DeepEqual(outcomes[:4], asked) {
		t.Fatalf("the round after: %v, asked for %v, want %v known and none", outcomes, left, asked)
	}
	// The same, with the oldest two given up before it: what is known of
	// those goes, the rest and the round itself stay.
	given := missedRound
	given.GivenUpBefore, given.GivenUpRounds = at(2), 2
	done.commit(request, unanswered, given, failure)
	if _, left := done.of(requestOf(5, 0), "unanswered"); !reflect.DeepEqual(left, []int{0, 1}) {
		t.Fatalf("after two rounds were given up the slice is asked for %v, want those two alone", left)
	}
	if outcomes, left := done.of(requestOf(5, 2), "answered"); !reflect.DeepEqual(left, []int{2}) {
		t.Fatalf("the slice not answered in the round is asked for %v (known %v), want that round alone", left, outcomes)
	}

	done.commit(requestOf(5, 2), execution.SlotCompletion{Primary: &execution.PrimaryInputFact{Completeness: execution.CompletenessFull}},
		execution.MissedRoundsMove{}, &roundFailure{})
	if len(done.byGroup) != 0 {
		t.Fatalf("after the round that ended them: %v", done.byGroup)
	}
}

// An attempt that ended as a missed round's events were not written had its
// query answered: its line says it waits for missed rounds, not that a query
// failed on something unknown, and the attempt counts as one whose output
// failed, as it does for the round's own events. One that ended as a missed
// round's judgment failed counts under the step it failed in.
func TestAnAttemptHeldByAMissedRoundSaysWhatItWaitsFor(t *testing.T) {
	var got observability.Observation
	coordinator := &SlotExecutionCoordinator{ports: Ports{Observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
		got = observability.NormalizeObservation(o)
	})}}
	for _, step := range []string{execution.SlotNotCommittedOutputFailed, execution.SlotNotCommittedApplyFailed} {
		away := step == execution.SlotNotCommittedOutputFailed
		held := &missedRoundHeldError{slot: 60, err: inSlotStep(step, errors.New("not now")), outputAway: away}
		coordinator.observeQueryFailure(context.Background(), execution.OperationNormal, time.Now(), "stream_complete", held)
		if got.ReasonCode != observability.ReasonMissedRoundsHeld {
			t.Fatalf("%s: reason %q, want %q", step, got.ReasonCode, observability.ReasonMissedRoundsHeld)
		}
		err := inSlotStep(execution.SlotNotCommittedCompleteFailed, fmt.Errorf("alarmd worker: complete Slot: %w", held))
		if counted := notCommittedReason(execution.FinalizationQueryRequired, execution.SlotExecutionResult{}, err); counted != step {
			t.Fatalf("counted as %q, want %q", counted, step)
		}
		if said := execution.OutputAway(err); said != away {
			t.Fatalf("%s: the output is said to be away: %t, want %t", step, said, away)
		}
	}
}

// A round whose missed ones could not be planned for a reason that passes is
// not judged past them on its first attempt; on its second, or for a reason
// that stays, it is, and they are given up. The output away, its second waits
// too. Each says why, once for a round whose slices all come to it.
func TestARoundWaitsOnceForMissedRoundsNotPlanned(t *testing.T) {
	answered := execution.QueryExecutionCompletion{PhysicalQueries: []execution.PhysicalQueryCompletion{{
		Completeness: execution.CompletenessFull, Range: &execution.PhysicalQueryRange{Primary: true}}}}
	for _, test := range []struct {
		why     string
		attempt uint32
		away    bool
		held    bool
	}{
		{execution.ReaskNotPlannedReadFailed, 1, false, true}, {execution.ReaskNotPlannedReadFailed, 2, false, false},
		{execution.ReaskNotPlannedReadFailed, 2, true, true}, {execution.ReaskNotPlannedContractDrift, 1, true, false},
		{execution.ReaskNotPlannedOwnershipChanged, 1, false, true}, {execution.ReaskNotPlannedOwnershipChanged, 2, false, false},
		{execution.ReaskNotPlannedContractDrift, 1, false, false}, {execution.ReaskNotPlannedNoPlanner, 1, false, false},
	} {
		var lines []observability.Observation
		coordinator := &SlotExecutionCoordinator{ports: Ports{Observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
			lines = append(lines, observability.NormalizeObservation(o))
		})}}
		request := execution.SlotExecutionRequest{Operation: execution.OperationNormal, AttemptNo: test.attempt, OutputMayBeAway: test.away,
			Reask: &execution.Reask{First: 60, Last: 60, Total: 3, NotPlanned: test.why, PlanFailure: "i/o timeout"}}
		stream := &streamedExecution{slotStream: &slotStream{coordinator: coordinator, request: request}}
		for range 2 {
			err := stream.judgeMissedRounds(context.Background(), answered)
			var held *missedRoundHeldError
			if errors.As(err, &held) != test.held || !test.held && err != nil || test.held && held.outputAway != test.away {
				t.Fatalf("%s, attempt %d: %v, want the round held %t", test.why, test.attempt, err, test.held)
			}
		}
		reason := observability.ReasonMissedRoundsGivenUp
		if test.held {
			reason = observability.ReasonMissedRoundsHeld
		}
		if len(lines) != 1 || lines[0].ReasonCode != reason || lines[0].MissedRoundsRead == nil ||
			lines[0].MissedRoundsRead.Failure != test.why+": i/o timeout" || !reflect.DeepEqual(lines[0].MissedRoundsRead.Outcomes, []string{"plan_failed:3"}) {
			t.Fatalf("%s, attempt %d: lines %+v, want one of the three rounds saying why", test.why, test.attempt, lines)
		}
	}
	// Each past being asked for: the round is judged, and its one line says
	// why and that no round before it is judged any more.
	var lines []observability.Observation
	past := execution.SlotExecutionRequest{AttemptNo: 1, Reask: &execution.Reask{First: 60, Last: 180, Total: 3,
		GivenUp: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskTooMany, Rounds: 1}, {Outcome: execution.ReaskContractExpired, Rounds: 2}}}}
	past.Contract.Slot.EvaluationTime = 240
	stream := &streamedExecution{slotStream: &slotStream{request: past, coordinator: &SlotExecutionCoordinator{ports: Ports{
		Observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
			lines = append(lines, observability.NormalizeObservation(o))
		})}}}}
	for range 2 {
		if err := stream.judgeMissedRounds(context.Background(), answered); err != nil {
			t.Fatalf("missed rounds past being asked for: %v, want the round judged", err)
		}
	}
	if len(lines) != 1 || lines[0].ReasonCode != observability.ReasonMissedRoundsGivenUp || !reflect.DeepEqual(lines[0].MissedRoundsRead,
		&observability.MissedRoundsReadFacts{First: 60, Last: 180, Rounds: 3, Outcomes: []string{"too_many:1", "contract_expired:2"}}) {
		t.Fatalf("lines %+v, want one of the three given up", lines)
	}
	unanswered := &streamedExecution{slotStream: &slotStream{coordinator: &SlotExecutionCoordinator{}, request: execution.SlotExecutionRequest{AttemptNo: 1,
		Reask: &execution.Reask{First: 60, Last: 60, Total: 3, NotPlanned: execution.ReaskNotPlannedReadFailed}}}}
	if err := unanswered.judgeMissedRounds(context.Background(), execution.QueryExecutionCompletion{}); err != nil {
		t.Fatalf("a round not answered itself: %v, want it to leave them", err)
	}
}

// While the output may be away, an attempt ends at a missed round that could
// not be planned, asked for or judged for a reason that may pass, but the one
// after an attempt that did: of the same Slot, whatever ended the ones between.
// The slices of an attempt are told the same. Otherwise the first attempt
// alone does.
func TestAnAttemptEndsAtAMissedRoundThatMayBeJudgedNext(t *testing.T) {
	type asked struct {
		slot    execution.EvaluationTime
		attempt uint32
		away    bool
	}
	done := &missedDone{}
	for step, test := range []struct {
		asked
		want bool
	}{
		{asked{60, 1, false}, true}, {asked{60, 1, false}, true}, {asked{60, 2, false}, false}, {asked{60, 3, false}, false},
		{asked{120, 1, true}, true}, {asked{120, 1, true}, true}, {asked{120, 2, true}, false}, {asked{120, 2, true}, false},
		{asked{120, 3, true}, true}, {asked{120, 4, true}, false}, {asked{120, 9, true}, true},
		{asked{180, 1, true}, true}, {asked{240, 2, true}, true}, {asked{240, 3, true}, false},
	} {
		request := execution.SlotExecutionRequest{AttemptNo: test.attempt, OutputMayBeAway: test.away}
		request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: test.slot}
		if got := done.tryAgain(request); got != test.want {
			t.Errorf("step %d, %+v: tried again %t, want %t", step+1, test.asked, got, test.want)
		}
	}
	other := execution.SlotExecutionRequest{AttemptNo: 3, OutputMayBeAway: true}
	other.Contract.Slot = execution.SlotIdentity{QueryGroup: "other", EvaluationTime: 240}
	if !done.tryAgain(other) {
		t.Error("an attempt of one Query Group ends for what another's did")
	}
}

// With the output there, the first attempt ends at a missed round no permit or
// time was left for, and at no other: not at one the storage did not answer for,
// nor in a round read in slices or one that probes the cooldown. While the output
// may be away it ends at each that may be judged next, but for the oldest let go
// for the samples of so long a range.
func TestTheFirstAttemptEndsAtAMissedRoundItHadNoPermitOrTimeFor(t *testing.T) {
	short := []execution.ReaskOutcome{execution.ReaskNoTime, execution.ReaskBusy}
	next := append(slices.Clone(short), execution.ReaskAskFailed, execution.ReaskPartial, execution.ReaskNoRoom)
	for name, test := range map[string]struct {
		attempt             uint32
		away, sliced, probe bool
		at                  int
		want                []execution.ReaskOutcome
	}{
		"the output there":                 {attempt: 1, at: 1, want: short},
		"the second attempt":               {attempt: 2, at: 1},
		"read in slices":                   {attempt: 1, at: 1, sliced: true},
		"probing the cooldown":             {attempt: 1, at: 1, probe: true},
		"the output away":                  {attempt: 1, at: 1, away: true, want: next},
		"the output away, in slices":       {attempt: 1, at: 1, away: true, sliced: true, want: next},
		"the output away, probing":         {attempt: 1, at: 1, away: true, probe: true, want: next},
		"the output away, one of too many": {attempt: 1, at: 0, away: true, want: slices.DeleteFunc(slices.Clone(next), func(one execution.ReaskOutcome) bool { return one == execution.ReaskAskFailed })},
	} {
		var got []execution.ReaskOutcome
		for _, outcome := range execution.ReaskOutcomes {
			request := execution.SlotExecutionRequest{AttemptNo: test.attempt, OutputMayBeAway: test.away, QueryCooldownProbe: test.probe}
			request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: 60}
			step := &missedStep{missed: &missedRounds{coordinator: &SlotExecutionCoordinator{}, request: request}, sliced: test.sliced, tooLong: 1}
			if step.waitsFor(test.at, outcome) {
				got = append(got, outcome)
			}
		}
		want := slices.Clone(test.want)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the attempt ends at %v, want %v", name, got, want)
		}
	}
}

// A missed round the round was judged past counts as what it was passed for,
// though a later attempt judges it: some of its series were past it by then. So
// it does at the Slot after, whose missed rounds it is still among; and one
// passed with none of them planned counts as not planned. Those judged before,
// and those missed since, count as judged.
func TestAMissedRoundTheRoundWasJudgedPastDoesNotCountAsJudged(t *testing.T) {
	at := func(round int) execution.EvaluationTime { return execution.EvaluationTime(1_700_000_040 + 60*round) }
	requestOf := func(slot int) execution.SlotExecutionRequest {
		request := execution.SlotExecutionRequest{Reask: &execution.Reask{First: at(1), Last: at(slot - 1), Total: uint64(slot - 1)}}
		request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: at(slot)}
		for round := 1; round < slot; round++ {
			one := execution.SlotExecutionRequest{}
			one.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: at(round)}
			request.Reask.Rounds = append(request.Reask.Rounds, one)
		}
		return request
	}
	const reasked, failed, notPlanned = execution.ReaskReasked, execution.ReaskAskFailed, execution.ReaskPlanFailed
	judged := func(done *missedDone, slot int, slice string) []execution.ReaskOutcome {
		outcomes := slices.Repeat([]execution.ReaskOutcome{reasked}, slot-1)
		done.keepJudged(requestOf(slot), slice, outcomes)
		if known, left := done.of(requestOf(slot), slice); len(left) != 0 || !reflect.DeepEqual(known, outcomes) {
			t.Errorf("the next attempt finds %v and asks for %v, want %v and none", known, left, outcomes)
		}
		return outcomes
	}
	done := &missedDone{}
	done.keepJudged(requestOf(4), "one", []execution.ReaskOutcome{reasked, failed, failed})
	done.pass(requestOf(4), at(3), failed)
	done.pass(requestOf(4), at(2), failed)
	if _, left := done.of(requestOf(4), "one"); !reflect.DeepEqual(left, []int{1, 2}) {
		t.Errorf("the attempt after asks for %v, want the two not judged", left)
	}
	if got, want := judged(done, 5, "one"), []execution.ReaskOutcome{reasked, failed, failed, reasked}; !reflect.DeepEqual(got, want) {
		t.Errorf("the slice passed says %v, want %v", got, want)
	}
	done.forget("group")
	done.pass(requestOf(3), at(2), notPlanned)
	if got, want := judged(done, 5, "one"), []execution.ReaskOutcome{notPlanned, notPlanned, reasked, reasked}; !reflect.DeepEqual(got, want) {
		t.Errorf("passed with none planned, the slice says %v, want %v", got, want)
	}
	done.forget("group")
	if got, want := judged(done, 5, "one"), slices.Repeat([]execution.ReaskOutcome{reasked}, 4); !reflect.DeepEqual(got, want) {
		t.Errorf("once the missed rounds were over, the slice says %v, want %v", got, want)
	}
}

// A missed round judged without its history is told apart from one judged with
// it, in every slice, and counted once with the round's commit: by the attempt
// that judged it, by the one after that found it judged already, and by none
// when a slice of it was given up. The page is told how much later the round
// asking was for them.
func TestAMissedRoundJudgedWithoutItsHistoryIsCountedOnceByTheCommit(t *testing.T) {
	const first = execution.EvaluationTime(1_700_000_040)
	request := execution.SlotExecutionRequest{Reask: &execution.Reask{First: first, Last: first + 180, Total: 4}}
	request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: first + 240}
	for round := 0; round < 4; round++ {
		one := execution.SlotExecutionRequest{}
		one.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: first + execution.EvaluationTime(round*60)}
		request.Reask.Rounds = append(request.Reask.Rounds, one)
	}
	slices := map[string][]execution.ReaskOutcome{
		"one":   {execution.ReaskReasked, reaskedWithoutInput, execution.ReaskReasked, reaskedWithoutInput},
		"other": {execution.ReaskReasked, execution.ReaskReasked, reaskedWithoutInput, execution.ReaskNoTime},
	}
	want := execution.ReaskSummary{First: first, Last: first + 180, WithoutInput: 2, Outcomes: []execution.ReaskOutcomeCount{
		{Outcome: execution.ReaskReasked, Rounds: 3}, {Outcome: execution.ReaskNoTime, Rounds: 1}}}
	answered := execution.SlotCompletion{Primary: &execution.PrimaryInputFact{Completeness: execution.CompletenessFull}}
	coordinator := &SlotExecutionCoordinator{}
	for _, order := range [][]string{{"one", "other"}, {"other", "one"}} {
		// The first attempt judged them and was not committed; what the second
		// finds judged already it does not ask for, and what the first gave up
		// it gives up again.
		var done missedDone
		for attempt := 1; attempt <= 2; attempt++ {
			missed := coordinator.missedRoundsFor(context.Background(), request)
			for _, slice := range order {
				outcomes, left := done.of(request, slice)
				if wanted := map[int]int{1: 4, 2: map[string]int{"one": 0, "other": 1}[slice]}[attempt]; len(left) != wanted {
					t.Fatalf("attempt %d: slice %s is asked for %v, want %d rounds", attempt, slice, left, wanted)
				}
				for _, index := range left {
					outcomes[index] = slices[slice][index]
				}
				missed.begin()
				done.keepJudged(request, slice, outcomes)
				missed.note(slice, outcomes)
				time.Sleep(3 * time.Millisecond) // fixed-wait: how long a slice asks, which is what is measured
				missed.end()
			}
			got := missedRoundsMove(context.WithValue(context.Background(), roundFailureKey{}, &roundFailure{asked: missed}), request, answered).Summary
			if got == nil || got.LateMillis < 6 || got.LateMillis > 1000 {
				t.Fatalf("attempt %d, %v: the summary is %+v, want it to say the round was some 6 ms late", attempt, order, got)
			}
			got.LateMillis = 0
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("attempt %d, %v: the summary is %+v, want %+v", attempt, order, *got, want)
			}
			if err := got.Validate(); err != nil {
				t.Errorf("attempt %d, %v: %v", attempt, order, err)
			}
		}
	}
}

// A round answered in part asks for the one before it again with the next, where
// a slice of that one is short still: it is accounted for then, and the ones
// before it now. One answered whole keeps none.
func TestARoundInPartKeepsTheOneBeforeItThatIsShortStill(t *testing.T) {
	const first, second = execution.EvaluationTime(1_700_000_040), execution.EvaluationTime(1_700_000_100)
	partial := []execution.ReaskOutcomeCount{{Outcome: execution.ReaskPartial, Rounds: 1}}
	for name, test := range map[string]struct {
		rounds      []execution.EvaluationTime
		one, other  []execution.ReaskOutcome
		whole       bool
		shortBefore execution.EvaluationTime
		summary     *execution.ReaskSummary
	}{
		"in part in one slice": {rounds: []execution.EvaluationTime{second}, one: []execution.ReaskOutcome{execution.ReaskReasked},
			other: []execution.ReaskOutcome{execution.ReaskPartial}, shortBefore: second},
		"not answered": {rounds: []execution.EvaluationTime{second}, one: []execution.ReaskOutcome{execution.ReaskAskFailed},
			other: []execution.ReaskOutcome{execution.ReaskReasked}, shortBefore: second},
		"both in part": {rounds: []execution.EvaluationTime{first, second}, one: []execution.ReaskOutcome{execution.ReaskPartial, execution.ReaskPartial},
			other: []execution.ReaskOutcome{execution.ReaskPartial, execution.ReaskPartial}, shortBefore: second,
			summary: &execution.ReaskSummary{First: first, Last: first, Outcomes: partial}},
		"answered whole": {rounds: []execution.EvaluationTime{second}, one: []execution.ReaskOutcome{execution.ReaskReasked},
			other:   []execution.ReaskOutcome{execution.ReaskReasked},
			summary: &execution.ReaskSummary{First: second, Last: second, Outcomes: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskReasked, Rounds: 1}}}},
		"in part, the round itself whole": {rounds: []execution.EvaluationTime{second}, one: []execution.ReaskOutcome{execution.ReaskPartial},
			other: []execution.ReaskOutcome{execution.ReaskReasked}, whole: true,
			summary: &execution.ReaskSummary{First: second, Last: second, Outcomes: partial}},
	} {
		t.Run(name, func(t *testing.T) {
			request := execution.SlotExecutionRequest{Reask: &execution.Reask{First: test.rounds[0], Last: second, Total: uint64(len(test.rounds))}}
			request.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: second + 60}
			for _, at := range test.rounds {
				one := execution.SlotExecutionRequest{}
				one.Contract.Slot = execution.SlotIdentity{QueryGroup: "group", EvaluationTime: at}
				request.Reask.Rounds = append(request.Reask.Rounds, one)
			}
			missed := (&SlotExecutionCoordinator{}).missedRoundsFor(context.Background(), request)
			missed.note("one", test.one)
			missed.note("other", test.other)
			completeness := execution.CompletenessPartial
			if test.whole {
				completeness = execution.CompletenessFull
			}
			move := missedRoundsMove(context.WithValue(context.Background(), roundFailureKey{}, &roundFailure{short: !test.whole, partJudged: true, asked: missed}),
				request, execution.SlotCompletion{Primary: &execution.PrimaryInputFact{Completeness: completeness}})
			if move.ShortBefore != test.shortBefore || !reflect.DeepEqual(move.Summary, test.summary) {
				t.Errorf("the round before kept is %d and the summary %+v, want %d and %+v", move.ShortBefore, move.Summary, test.shortBefore, test.summary)
			}
		})
	}
}

// Slices asking side by side are one wait of the round's.
func TestSlicesAskingSideBySideAreOneWait(t *testing.T) {
	missed := &missedRounds{}
	began := time.Now()
	missed.begin()
	time.Sleep(20 * time.Millisecond) // fixed-wait: how long one slice asks, which is what is measured
	missed.begin()
	time.Sleep(20 * time.Millisecond) // fixed-wait: how long two ask side by side
	missed.end()
	if missed.late != 0 {
		t.Fatalf("%s late with a slice still asking", missed.late)
	}
	missed.end()
	if took := time.Since(began); missed.late < 40*time.Millisecond || missed.late > took {
		t.Fatalf("two slices that asked for %s between them made the round %s late", took, missed.late)
	}
}

// A process that has judged no round yet does not take judging one for
// nothing: the time of its missed rounds would be asked away.
func TestARoundsTimeIsNotNothingBeforeOneIsMeasured(t *testing.T) {
	tail := time.Duration(0)
	coordinator := &SlotExecutionCoordinator{ports: Ports{PostQueryTail: func(execution.QueryGroupIdentity) time.Duration { return tail }}}
	missed := &missedRounds{coordinator: coordinator}
	if got := missed.roundTime(); got != time.Second {
		t.Errorf("before any is measured a round takes %s, want a second", got)
	}
	tail = 40 * time.Millisecond
	if got := missed.roundTime(); got != tail {
		t.Errorf("with 40 ms measured a round takes %s", got)
	}
	coordinator.ports.PostQueryTail = nil
	if got := missed.roundTime(); got != time.Second {
		t.Errorf("with nothing to measure by a round takes %s, want a second", got)
	}
}

// What the missed rounds are estimated from is told apart: the primary's own
// time and series, which decide how many are asked for, and the slowest and
// the largest answered, which the history may be. A query not answered is no measure of either, and is
// named.
func TestTheRoundsOwnAnswersAreToldApart(t *testing.T) {
	query := func(digest string, primary bool, completeness execution.Completeness, millis, series uint64) execution.PhysicalQueryCompletion {
		return execution.PhysicalQueryCompletion{PhysicalQuery: execution.PhysicalQueryDigest(digest), Completeness: completeness,
			Range: &execution.PhysicalQueryRange{Primary: primary}, Stats: execution.ProviderStats{QueryMillis: millis, Series: series}}
	}
	late := query("last week", false, execution.CompletenessUnavailable, 30_000, 0)
	got := ownAnswersOf(execution.QueryExecutionCompletion{PhysicalQueries: []execution.PhysicalQueryCompletion{
		query("now", true, execution.CompletenessFull, 40, 7), query("yesterday", false, execution.CompletenessPartial, 9_000, 12), late}})
	want := ownAnswers{primary: true, primaryMillis: 40, primarySeries: 7, slowest: 9_000, series: 12, unanswered: []execution.PhysicalQueryCompletion{late}, without: true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the round's answers are %+v, want %+v", got, want)
	}
	// Refused by the storage and answered from its settled points: the round
	// has it, and the storage is no more to be asked for the missed rounds'.
	settled := query("last week", false, execution.CompletenessFull, 30_000, 7)
	settled.RouteFacts.HistoryStore = &execution.HistoryStoreFact{Points: 1}
	got = ownAnswersOf(execution.QueryExecutionCompletion{PhysicalQueries: []execution.PhysicalQueryCompletion{
		query("now", true, execution.CompletenessFull, 40, 7), settled}})
	if want := (ownAnswers{primary: true, primaryMillis: 40, primarySeries: 7, slowest: 40, series: 7, unanswered: []execution.PhysicalQueryCompletion{settled}}); !reflect.DeepEqual(got, want) {
		t.Errorf("with a history answered from the store the round's answers are %+v, want %+v", got, want)
	}
	if got := ownAnswersOf(execution.QueryExecutionCompletion{PhysicalQueries: []execution.PhysicalQueryCompletion{
		query("now", true, execution.CompletenessUnavailable, 30_000, 0), query("yesterday", false, execution.CompletenessFull, 10, 1)}}); got.primary {
		t.Error("a round whose primary was not answered is taken for answered by its history")
	}
	// A realtime period the query service did not answer for holds what its stream carried (016 B17): no missed round is
	// asked for of a service that is not answering. One it answered short is of one that is.
	for again, want := range map[execution.AskAgain]bool{execution.AskAgainUnanswered: false, execution.AskAgainShort: true} {
		held := query("now", true, execution.CompletenessPartial, 0, 3)
		held.RouteFacts.AskAgain = again
		if got := ownAnswersOf(execution.QueryExecutionCompletion{PhysicalQueries: []execution.PhysicalQueryCompletion{held}}); got.primary != want {
			t.Errorf("a period to be asked for again, %s, is answered: %t, want %t", again, got.primary, want)
		}
	}
}

// The slices of a round are refused for the samples of as many series: the
// next asks for the fewest rounds one before it came to, whichever said so
// last, and one not refused says nothing.
func TestASliceAsksForTheFewestRoundsOneBeforeItCameTo(t *testing.T) {
	missed := &missedRounds{}
	for _, step := range []struct{ refused, want int }{{0, 0}, {5, 5}, {0, 5}, {2, 2}, {3, 2}} {
		if got := missed.askedAtMost(step.refused); got != step.want {
			t.Fatalf("after a slice refused down to %d, the next asks for %d at most, want %d", step.refused, got, step.want)
		}
	}
}

func TestFirstSupplementAccountsOnlyItsPrefix(t *testing.T) {
	reask := &execution.Reask{First: 60, Last: 180, Total: 3, GivenUp: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskTooMany, Rounds: 1}}, GivenUpLast: 60, PartJudged: true}
	for _, at := range []execution.EvaluationTime{120, 180} {
		var round execution.SlotExecutionRequest
		round.Contract.Slot.EvaluationTime = at
		reask.Rounds = append(reask.Rounds, round)
	}
	ask, left := firstSupplement(execution.SlotExecutionRequest{Reask: reask})
	if ask.Reask.Last != 120 || len(ask.Reask.Rounds) != 1 || ask.Reask.Total != 2 || !reflect.DeepEqual(left, &execution.MissedRounds{From: 180, Rounds: 1, PartJudged: true}) {
		t.Fatalf("ask %+v left %+v", ask.Reask, left)
	}
	if reask.Last != 180 || len(reask.Rounds) != 2 || reask.Total != 3 {
		t.Fatal("mutated frozen request")
	}
	move := execution.MissedRoundsMove{}
	accountMissedRounds(&move, ask, true, &roundFailure{asked: &missedRounds{outcomes: []execution.ReaskOutcome{execution.ReaskReasked}}})
	if !reflect.DeepEqual(move.Summary, execution.NewReaskSummary(60, 120, map[execution.ReaskOutcome]uint64{execution.ReaskTooMany: 1, execution.ReaskReasked: 1})) {
		t.Fatalf("move %+v", move.Summary)
	}
}
