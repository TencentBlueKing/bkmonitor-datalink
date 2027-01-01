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
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// missedRounds is a round's missed rounds as it asks for them again (018):
// once the round's own query is answered and before anything of it is judged,
// each slice of a round read in slices for itself. Judged after, a series
// would find its State past them, and every one would be skipped.
type missedRounds struct {
	coordinator *SlotExecutionCoordinator
	request     execution.SlotExecutionRequest
	// ctx is the attempt's as it began, without what the round's own writes
	// carry: a missed round begins no Slot, marks no evidence and settles no
	// census of the round's.
	ctx context.Context
	// judging holds one supplement at a time: the State versions a missed
	// round's reads are held against are its Slot's, and let go for all of
	// it as its supplement ends (ReleaseSlotWitnesses).
	judging sync.Mutex

	mu       sync.Mutex
	outcomes []execution.ReaskOutcome
	// slices is the outcomes by the slice asked for, known of it for good
	// once the round is committed (missedDone.commit).
	slices map[string][]execution.ReaskOutcome
	// atMost is how many rounds a slice asks for at most (askedAtMost).
	atMost int
	// longest is the longest a supplement of this attempt took.
	longest time.Duration
	// asking is how many slices ask for the rounds and judge them now, since
	// when one has, and late how long some had before: how much later the
	// round is judged for them.
	asking int
	since  time.Time
	late   time.Duration
}

// reaskedWithoutInput is a missed round judged (execution.ReaskReasked)
// without an input beside its primary, which was not answered: what compares
// with it has nothing to say of the round. It is the worker's own word, told
// apart until the round's commit counts it (ReaskSummary.WithoutInput).
const reaskedWithoutInput execution.ReaskOutcome = "reasked_without_input"

// judgedLate is whether outcome is of a round that was judged.
func judgedLate(outcome execution.ReaskOutcome) bool {
	return outcome == execution.ReaskReasked || outcome == reaskedWithoutInput
}

// begin and end hold a slice's part of what the round waits for.
func (missed *missedRounds) begin() {
	missed.mu.Lock()
	defer missed.mu.Unlock()
	if missed.asking++; missed.asking == 1 {
		missed.since = time.Now()
	}
}

func (missed *missedRounds) end() {
	missed.mu.Lock()
	defer missed.mu.Unlock()
	if missed.asking--; missed.asking == 0 {
		missed.late += time.Since(missed.since)
	}
}

// missedRoundsFor is the missed rounds request asks for, nil for none.
func (coordinator *SlotExecutionCoordinator) missedRoundsFor(ctx context.Context, request execution.SlotExecutionRequest) *missedRounds {
	if request.Reask == nil || len(request.Reask.Rounds) == 0 {
		return nil
	}
	return &missedRounds{coordinator: coordinator, request: request, ctx: ctx,
		outcomes: make([]execution.ReaskOutcome, len(request.Reask.Rounds)), slices: map[string][]execution.ReaskOutcome{}}
}

// note keeps what became of the rounds in one slice. A round is asked for
// again when every slice was: the first that was not says why. It is judged
// without an input when some slice was.
func (missed *missedRounds) note(slice string, outcomes []execution.ReaskOutcome) {
	missed.mu.Lock()
	defer missed.mu.Unlock()
	missed.slices[slice] = outcomes
	for index, outcome := range outcomes {
		if held := missed.outcomes[index]; held == "" || held == execution.ReaskReasked || held == reaskedWithoutInput && !judgedLate(outcome) {
			missed.outcomes[index] = outcome
		}
	}
}

// in is the outcomes of the rounds in slice, none for one not asked for.
func (missed *missedRounds) in(slice string) []execution.ReaskOutcome {
	if missed == nil {
		return nil
	}
	missed.mu.Lock()
	defer missed.mu.Unlock()
	return missed.slices[slice]
}

// askedAtMost is how many rounds a slice asks for at most, zero for all: the
// fewest a slice before it came to, refused for the samples of more. Its series
// are as many, and it would be refused the same. refused is what a slice came
// to, zero for none refused.
func (missed *missedRounds) askedAtMost(refused int) int {
	missed.mu.Lock()
	defer missed.mu.Unlock()
	if refused > 0 && (missed.atMost == 0 || refused < missed.atMost) {
		missed.atMost = refused
	}
	return missed.atMost
}

// roundTime is how long judging one of the rounds takes: as the Query
// Group's rounds take after their query, until one was judged here - written
// whole, which a round is not when its series are steady - and as
// execution.MissedRoundTimeUnmeasured where neither was measured.
func (missed *missedRounds) roundTime() time.Duration {
	missed.mu.Lock()
	longest := missed.longest
	missed.mu.Unlock()
	if tail := missed.coordinator.ports.PostQueryTail; tail != nil {
		longest = max(longest, tail(missed.request.Contract.Slot.QueryGroup))
	}
	if longest <= 0 {
		return execution.MissedRoundTimeUnmeasured
	}
	return longest
}

// judgeMissedRounds asks for the round's missed rounds again and judges them,
// oldest first, for the slice stream has read and is about to complete. A
// slice whose primary was not answered asks for none: nothing of it is
// judged, and its missed rounds wait for the round after.
//
// Nor is a round asked for that the slice is known to have been judged at
// (missedDone): while one slice stays unanswered the round is missed again
// and again, and the slices that are answered, judged each time, would each
// send a second query every round for nothing - as the provider is short.
//
// What could not be asked for or judged is given up, by why, and the round is
// judged as it is without them - but for a missed round whose events did not
// go out, or, the output away, one not judged for a reason the next attempt
// need not meet (missedRoundHeldError): judged past it, the round would lose
// its events, and the attempt ends as it does for its own.
func (stream *streamedExecution) judgeMissedRounds(ctx context.Context, completion execution.QueryExecutionCompletion) error {
	stream.missedEnded = time.Time{}
	own := ownAnswersOf(completion)
	if !own.primary {
		return nil
	}
	slice, missed := stream.slice.leaf.Slice, stream.missed
	if !own.inPart {
		// Of one answered in part some series are not judged: were the round
		// missed for its other slices, this one is asked for again too.
		roundFailureFrom(ctx).noteJudged(slice.Digest())
	}
	if missed == nil {
		return stream.unplannedMissedRounds(ctx)
	}
	done := &missed.coordinator.missedDone
	outcomes, left := done.of(missed.request, slice.Digest())
	if len(left) == 0 {
		missed.note(slice.Digest(), outcomes)
		return nil
	}
	stepCtx, cancel := context.WithCancel(missed.ctx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	step := &missedStep{missed: missed, room: &missedRoom{stream: stream}, until: stream.missedUntil(ctx),
		left: left, outcomes: outcomes, sliced: !slice.IsZero()}
	defer step.room.close()
	missed.begin()
	err := step.run(stepCtx, slice, own)
	missed.end()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	for index, outcome := range step.outcomes {
		if !judgedLate(outcome) {
			done.pass(missed.request, missed.request.Reask.Rounds[index].Contract.Slot.EvaluationTime, outcome)
		}
	}
	missed.note(slice.Digest(), step.outcomes)
	// What the round takes after its query is measured from here.
	stream.missedEnded = missed.coordinator.now()
	execution.MarkQueryReturned(ctx, stream.missedEnded)
	return nil
}

// unplannedMissedRounds is judgeMissedRounds of a round that asks for none of
// its missed ones: each given up as past being asked for, or none planned. For
// a reason the next attempt need not meet - a read of the
// schedule that failed - the attempt ends there, as it does for one that
// could not be judged (missedDone.tryAgain); any other, and they are given up.
func (stream *streamedExecution) unplannedMissedRounds(ctx context.Context) error {
	request := stream.request
	reask := request.Reask
	if reask == nil {
		return nil
	}
	facts := &observability.MissedRoundsReadFacts{First: int64(reask.First), Last: int64(reask.Last), Rounds: int(reask.Total)}
	if reask.NotPlanned != "" {
		facts.Outcomes = []string{fmt.Sprintf("%s:%d", execution.ReaskPlanFailed, reask.Total)}
		facts.Failure = strings.TrimSuffix(reask.NotPlanned+": "+reask.PlanFailure, ": ")
	} else {
		for _, given := range reask.GivenUp {
			facts.Outcomes = append(facts.Outcomes, fmt.Sprintf("%s:%d", given.Outcome, given.Rounds))
		}
	}
	result, reason := observability.Result(observability.ResultDegraded), observability.ReasonMissedRoundsGivenUp
	var held error
	if done := &stream.coordinator.missedDone; reask.PlanAgain() && done.tryAgain(request) {
		result, reason = observability.ResultRetrying, observability.ReasonMissedRoundsHeld
		held = &missedRoundHeldError{slot: reask.First, outputAway: request.OutputMayBeAway,
			err: fmt.Errorf("not planned, %s: %s", reask.NotPlanned, reask.PlanFailure)}
	} else if reask.NotPlanned != "" {
		done.pass(request, reask.Last, execution.ReaskPlanFailed)
	}
	stream.unplanned.Do(func() {
		stream.coordinator.emitObservation(withSlotTrace(ctx, request), observability.Observation{Component: observability.ComponentAccess,
			Stage: observability.StageMissedRoundsRead, Result: result, ReasonCode: reason, Operation: observability.Operation(request.Operation),
			MissedRoundsRead: facts})
	})
	return held
}

// landSlice counts the slice stream read and judged as landed, on the stream
// that dispatches the Slot's slices, and reports whether it was the last.
//
// The window of a retry, a replay or a probe begins again as the slice's
// missed rounds were judged: what they took is not the backend's to answer
// the slices after in, and those would be asked of no one for it. Not once a
// slice ran out of time (attemptGoesOn).
func (run *sliceRun) landSlice(stream *streamedExecution, leaf inputslice.Leaf) bool {
	if stream.request.Operation != execution.OperationNormal && !stream.slices.outOfTime &&
		stream.missedEnded.After(run.queryRequest.AttemptStartedAt) {
		run.queryRequest.AttemptStartedAt = stream.missedEnded
	}
	return stream.slices.landSliceRead(&stream.slice, leaf)
}

// ownAnswers is how the round's own queries were answered.
type ownAnswers struct {
	// primary is whether the primary query was, whole or in part - a Query
	// Group read by queries has one, its Plans' window being the query's own
	// step - primaryMillis how long it took and primarySeries the series it
	// was answered with.
	primary                      bool
	primaryMillis, primarySeries uint64
	// slowest is how long the slowest query answered took, and series the
	// most series one of them was answered with.
	slowest, series uint64
	// unanswered is the queries the storage did not answer, and without
	// whether one of them was not from its settled points either
	// (HistoryStoreFact). How long one took is no measure of an answer.
	unanswered []execution.PhysicalQueryCompletion
	without    bool
	// inPart is whether its primary was answered in part
	// (execution.PhysicalQueryCompletion.AnsweredInPart). A short VM
	// answer also preserves an unanswered predecessor.
	inPart, short bool
}

func ownAnswersOf(completion execution.QueryExecutionCompletion) ownAnswers {
	own := ownAnswers{}
	for _, query := range completion.PhysicalQueries {
		if none := query.Completeness == execution.CompletenessUnavailable || query.RouteFacts.AskAgain == execution.AskAgainUnanswered; none || query.RouteFacts.HistoryStore != nil {
			own.unanswered, own.without = append(own.unanswered, query), own.without || none
			continue
		}
		if query.Range != nil && query.Range.Primary {
			own.primary, own.primaryMillis = true, max(own.primaryMillis, query.Stats.QueryMillis)
			own.inPart = own.inPart || query.AnsweredInPart()
			own.short = own.short || own.inPart || query.RouteFacts.AskAgain == execution.AskAgainShort
			own.primarySeries = max(own.primarySeries, query.Stats.Series)
		}
		own.slowest, own.series = max(own.slowest, query.Stats.QueryMillis), max(own.series, query.Stats.Series)
	}
	return own
}

// firstSupplement limits a joint replay to its oldest planned round.
// The subsequent read must see what the other pieces actually wrote.
func firstSupplement(request execution.SlotExecutionRequest) (execution.SlotExecutionRequest, *execution.MissedRounds) {
	if request.Reask == nil || len(request.Reask.Rounds) < 2 {
		return request, nil
	}
	part := *request.Reask
	left := &execution.MissedRounds{From: part.Rounds[1].Contract.Slot.EvaluationTime,
		Rounds: uint64(len(part.Rounds) - 1), PartJudged: part.PartJudged}
	part.Rounds = part.Rounds[:1:1]
	part.Last = part.Rounds[0].Contract.Slot.EvaluationTime
	part.Total -= left.Rounds
	request.Reask = &part
	return request, left
}

// laterSlices is what reading the slices after the one just read takes: the
// slowest read of this round for each, as many at once as it reads.
func (stream *streamedExecution) laterSlices() time.Duration {
	if !stream.slicing() {
		return 0
	}
	later := len(stream.slices.pending()) - 1
	if later <= 0 {
		return 0
	}
	slowest := uint64(0)
	for _, millis := range stream.slices.sliceMillis {
		slowest = max(slowest, millis)
	}
	atOnce := int(stream.consumerCount())
	if atOnce == 1 {
		atOnce = max(stream.coordinator.sliceReadWidth(judgedRequests(stream.header)), 1)
	}
	return time.Duration(slowest) * time.Millisecond * time.Duration(later) / time.Duration(atOnce)
}

// missedUntil is when the last of the missed rounds has to be judged by: the
// round's own query deadline, which leaves what it takes after its query, less
// what reading its slices to come takes.
func (stream *streamedExecution) missedUntil(ctx context.Context) time.Time {
	until := execution.ExecutionDeadline(ctx)
	if until.IsZero() {
		missed := stream.missed
		return missed.coordinator.now().Add(execution.MissedReadMost + execution.MissedReadReturn +
			time.Duration(len(missed.outcomes))*missed.roundTime())
	}
	return until.Add(-stream.slice.later)
}

// missedStep is one read of the missed rounds and their supplements.
type missedStep struct {
	missed *missedRounds
	room   *missedRoom
	until  time.Time
	// left is which of the round's missed rounds are asked for, and outcomes
	// what became of every one.
	left     []int
	outcomes []execution.ReaskOutcome
	// tooLong is how many of the oldest asked for were let go for the samples
	// of so long a range: asked again they are refused again.
	tooLong int
	// sliced is that the slice is one of several the round is read in.
	sliced bool
}

func (step *missedStep) run(ctx context.Context, slice execution.InputSlice, own ownAnswers) error {
	missed := step.missed
	reask, ports := missed.request.Reask, missed.coordinator.ports
	rounds := make([]execution.FrozenExecutionContractRef, len(step.left))
	for at, index := range step.left {
		rounds[at] = reask.Rounds[index].Contract
	}
	read := execution.MissedRead{}
	if ports.MissedRounds != nil {
		read = ports.MissedRounds.ReadMissedRounds(ctx, execution.MissedReadRequest{Contract: missed.request.Contract,
			AttemptNo: missed.request.AttemptNo, Slice: slice, Rounds: rounds, PrimaryMillis: own.primaryMillis,
			PrimarySeries: own.primarySeries, AnsweredMillis: own.slowest, AnsweredSeries: own.series, Unanswered: own.unanswered,
			Until: step.until, RoundTime: missed.roundTime(), Room: step.room, AtMost: missed.askedAtMost(0)})
		if most := missed.askedAtMost(read.AtMost); most > 0 {
			step.tooLong = max(len(rounds)-most, 0)
		}
	}
	if len(read.Rounds) != len(rounds) {
		read.Rounds = make([]execution.MissedRoundRead, len(rounds))
	}
	began := time.Now()
	err := step.judge(ctx, read.Rounds)
	// The next attempt asks again for whatever this one did not judge: until
	// the round is committed the slice may be short of it, and what kept
	// them from being judged now need not then.
	missed.coordinator.missedDone.keepJudged(missed.request, slice.Digest(), step.outcomes)
	step.observe(ctx, slice, read, time.Since(began), err != nil)
	return err
}

// judge runs the supplement of each round read, oldest first, and says of
// each what became of it. One the attempt is held for ends it there: the
// rounds after it, judged, would be past it.
func (step *missedStep) judge(ctx context.Context, reads []execution.MissedRoundRead) (held error) {
	missed := step.missed
	missed.judging.Lock()
	defer missed.judging.Unlock()
	left := 0
	for _, read := range reads {
		if read.Read != nil {
			left++
		}
	}
	for at, read := range reads {
		round, outcome := missed.request.Reask.Rounds[step.left[at]], read.Outcome
		switch {
		case read.Read == nil && outcome == "":
			outcome = execution.ReaskPlanFailed
		case read.Read == nil:
		case held != nil:
			outcome = execution.ReaskSupplementFailed
		case missed.coordinator.now().Add(time.Duration(left) * missed.roundTime()).After(step.until):
			// The rounds after it are to be judged in the time left too: short
			// of it, the oldest is the one given up.
			outcome = execution.ReaskNoTime
		default:
			outcome, held = missed.supplement(ctx, round, read.Read)
		}
		if read.Read != nil {
			read.Release()
			left--
		}
		if held == nil && step.waitsFor(at, outcome) {
			held = &missedRoundHeldError{slot: round.Contract.Slot.EvaluationTime, outputAway: missed.request.OutputMayBeAway, err: fmt.Errorf("it was not asked for whole: %s", outcome)}
		}
		step.outcomes[step.left[at]] = outcome
	}
	return held
}

// waitsFor is whether the attempt ends at a missed round, the one at of those
// asked for, that came to outcome: while the output is away one that may be
// judged at the next attempt is not judged past. A Plan with no events in
// the round itself waits for nothing, and its State would be past the missed
// round, whose events are then never decided.
//
// One there was no time or no permit for ends the first attempt whether the
// output is away or not: the next has its time over, for the round's alerts some
// seconds later, a minute at most. Not so one that was asked for and not
// answered, which the storage is as slow for the second time; nor a round read in
// slices, which reads all of them again for it; nor one that asks whether the
// Query Group can be taken out of the cooldown, which would run into the round
// that is to say so.
func (step *missedStep) waitsFor(at int, outcome execution.ReaskOutcome) bool {
	request := step.missed.request
	waits := request.OutputMayBeAway
	switch outcome {
	case execution.ReaskNoTime, execution.ReaskBusy:
		waits = waits || !step.sliced && !request.QueryCooldownProbe
	case execution.ReaskAskFailed:
		if at < step.tooLong {
			return false
		}
	case execution.ReaskPartial, execution.ReaskNoRoom:
	default:
		return false
	}
	return waits && step.missed.coordinator.missedDone.tryAgain(request)
}

// missedRoundHeldError ends an attempt whose missed round could not be judged
// for a reason the next attempt need not meet. Its query is fine, and its
// line says what it waits for (observeQueryFailure).
type missedRoundHeldError struct {
	slot execution.EvaluationTime
	err  error
	// outputAway is that the output is what it is held for: its events were not
	// written, or it was not judged with the output away.
	outputAway bool
}

func (held *missedRoundHeldError) Error() string {
	return fmt.Sprintf("alarmd worker: the missed round %d of the Slot is not judged yet: %v", held.slot, held.err)
}

func (held *missedRoundHeldError) Unwrap() error { return held.err }

// OutputAway is what execution.OutputAway reads.
func (held *missedRoundHeldError) OutputAway() bool { return held.outputAway }

// supplement judges one missed round on what was read of it, and is what
// became of it. Its writes enter the commit boundary beside the round's own,
// and leave it as they are done: the round hung after is found.
//
// The error is one the round is not to be judged past. Events not written for
// the output being away are waited for as the round's own are, by its attempts
// until it is given up: the round may have none, and would be committed with
// those lost while the output is away. Those of one topic refused are not
// waited for: the other Plans would be judged late, for good. Any other failure - of a store the round is about
// to need itself, or of the evaluation, which would fail again - is tried
// once more and then given up, so that it does not hold the round
// (missedDone.tryAgain).
func (missed *missedRounds) supplement(ctx context.Context, round execution.SlotExecutionRequest, read execution.KeptRead) (execution.ReaskOutcome, error) {
	coordinator := missed.coordinator
	// By the clock the time left is told by.
	began := coordinator.now()
	defer coordinator.ports.State.ReleaseSlotWitnesses(round.Contract.Slot)
	ctx = execution.WithKeptRead(execution.WithCommitBeside(ctx), read)
	defer execution.LeaveCommit(ctx, execution.SlotStageEvaluate)
	result, inputs, err := coordinator.executeSupplement(withSlotTrace(ctx, round), round)
	missed.mu.Lock()
	missed.longest = max(missed.longest, coordinator.now().Sub(began))
	missed.mu.Unlock()
	var exceeded *provisionalBudgetExceededError
	switch {
	case errors.Is(err, errAlertPiece):
		return execution.ReaskSupplementFailed, &missedRoundHeldError{slot: round.Contract.Slot.EvaluationTime, err: err}
	case errors.As(err, &exceeded):
		return execution.ReaskNoRoom, nil
	case err != nil:
		if !coordinator.missedDone.tryAgain(missed.request) {
			return execution.ReaskSupplementFailed, nil
		}
		return execution.ReaskSupplementFailed, &missedRoundHeldError{slot: round.Contract.Slot.EvaluationTime,
			outputAway: missed.request.OutputMayBeAway, err: err}
	case result.Supplement.Unsent > 0:
		// Its stage is the round's own when its events are not acknowledged.
		return execution.ReaskSupplementFailed, &missedRoundHeldError{slot: round.Contract.Slot.EvaluationTime, outputAway: true, err: inSlotStep(
			execution.SlotNotCommittedOutputFailed, fmt.Errorf("the events of %d series were not written", result.Supplement.Unsent))}
	case result.Supplement.Refused > 0:
		return execution.ReaskSupplementFailed, nil
	case ownAnswersOf(inputs).inPart:
		// The series that came are judged at it, the others are not: it is not
		// known judged (judgedLate).
		return execution.ReaskPartial, nil
	case ownAnswersOf(inputs).without:
		return reaskedWithoutInput, nil
	}
	return execution.ReaskReasked, nil
}

// observe writes the step's line, and counts its read.
func (step *missedStep) observe(ctx context.Context, slice execution.InputSlice, read execution.MissedRead, judged time.Duration, held bool) {
	missed := step.missed
	request, rounds := missed.request, missed.request.Reask.Rounds
	if counter := missed.coordinator.ports.MissedRoundCounts; counter != nil && read.Queries > 0 {
		counter.RecordMissedRead(read)
	}
	facts := &observability.MissedRoundsReadFacts{First: int64(rounds[step.left[0]].Contract.Slot.EvaluationTime),
		Last:   int64(rounds[step.left[len(step.left)-1]].Contract.Slot.EvaluationTime),
		Rounds: len(step.left), Queries: read.Queries, WaitedMillis: read.Waited.Milliseconds(),
		TookMillis: read.Took.Milliseconds(), JudgedMillis: judged.Milliseconds(), Failure: read.Failure, TraceID: read.TraceID,
		LeftOut: read.LeftOut, Slice: slice.Digest()}
	counts := map[execution.ReaskOutcome]int{}
	for _, index := range step.left {
		outcome := step.outcomes[index]
		if outcome == reaskedWithoutInput {
			outcome = execution.ReaskReasked
			facts.WithoutInput++
		}
		counts[outcome]++
	}
	for _, outcome := range execution.ReaskOutcomes {
		if counts[outcome] > 0 {
			facts.Outcomes = append(facts.Outcomes, fmt.Sprintf("%s:%d", outcome, counts[outcome]))
		}
	}
	result, reason := observability.Result(observability.ResultSuccess), observability.ReasonNone
	switch {
	case held:
		result, reason = observability.ResultRetrying, observability.ReasonMissedRoundsHeld
	case counts[execution.ReaskReasked] < len(step.left):
		result, reason = observability.ResultDegraded, observability.ReasonMissedRoundsGivenUp
	}
	missed.coordinator.emitObservation(withSlotTrace(ctx, request), observability.Observation{Component: observability.ComponentAccess,
		Stage: observability.StageMissedRoundsRead, Result: result, ReasonCode: reason, Operation: observability.Operation(request.Operation),
		Duration: read.Waited + read.Took + judged, DurationKnown: true, MissedRoundsRead: facts})
}

// missedRoomPoolDivisor bounds what the missed rounds of every Slot hold at
// once to that part of the retained pool.
const missedRoomPoolDivisor = 4

// missedRoom is the memory the missed rounds of one slice hold beside the
// round (execution.MissedReadRoom): what the round's own share leaves, of the
// pool, and never what the round would be refused for.
type missedRoom struct {
	stream *streamedExecution
	mu     sync.Mutex
	held   uint64
}

func (room *missedRoom) Take(bytes uint64) bool {
	stream := room.stream
	coordinator := stream.coordinator
	slot := stream.missedHeld.Add(bytes)
	all := coordinator.missedHeld.Add(bytes)
	// What the Slot holds, as another goroutine may read it: the read's own
	// take the room.
	own := stream.aheadBytes.Load() + stream.applyHeld()
	for _, account := range stream.slotStreams() {
		own += account.ownTotalNow()
	}
	if share := coordinator.qgShareBytes(); share > 0 && own+slot > share ||
		all > coordinator.budget.MaxRetainedBytes/missedRoomPoolDivisor || !coordinator.tryAcquireRetained(bytes) {
		stream.missedHeld.Add(-bytes)
		coordinator.missedHeld.Add(-bytes)
		return false
	}
	room.mu.Lock()
	room.held += bytes
	room.mu.Unlock()
	return true
}

func (room *missedRoom) Give(bytes uint64) {
	room.mu.Lock()
	bytes = min(bytes, room.held)
	room.held -= bytes
	room.mu.Unlock()
	if bytes == 0 {
		return
	}
	room.stream.missedHeld.Add(-bytes)
	room.stream.coordinator.missedHeld.Add(-bytes)
	room.stream.coordinator.releaseProvisional(0, bytes)
}

// close gives back whatever is still held.
func (room *missedRoom) close() { room.Give(^uint64(0)) }

// missedDone is, by Query Group, what is known of its missed rounds in each
// slice of its series: the ones an attempt judged it at, whether or not its
// round was committed, the ones given up in it by a round that was - past
// them since - and which rounds not answered whole the slice was judged at
// themselves. Kept by what the slice is of rather than its number,
// for a round reads its slices as it cuts them, and in the process alone: one
// that does not know asks once, and finds every series of the slice judged.
type missedDone struct {
	mu      sync.Mutex
	byGroup map[execution.QueryGroupIdentity]map[string]map[execution.EvaluationTime]execution.ReaskOutcome
	// passed is, by Query Group, what its attempts came to at missed rounds
	// they could not plan, ask for or judge.
	passed map[execution.QueryGroupIdentity]missedPassed
}

// missedPassed is the last attempt that ended at such a round (tryAgain), and
// the last such round an attempt judged its own past, and why. A series with
// nothing to write then is past it, and is not judged at it by the attempt
// after: the missed round counts as given up, whatever that one makes of it.
type missedPassed struct {
	slot    execution.EvaluationTime
	attempt uint32
	last    execution.EvaluationTime
	why     execution.ReaskOutcome
}

// tryAgain is whether an attempt ends at a missed round it could not plan, ask
// for or judge, for a reason the next one need not meet, rather than judge the
// round past it: the first attempt of a Slot does and, the output away, any but
// the one after one that did - so that a read that is never answered holds the
// round for one attempt. The slices of an attempt are told the same.
func (done *missedDone) tryAgain(request execution.SlotExecutionRequest) bool {
	if !request.OutputMayBeAway {
		return request.AttemptNo <= 1
	}
	slot := request.Contract.Slot
	done.mu.Lock()
	defer done.mu.Unlock()
	known := done.passed[slot.QueryGroup]
	if known.slot == slot.EvaluationTime && known.attempt+1 == request.AttemptNo {
		return false
	}
	known.slot, known.attempt = slot.EvaluationTime, request.AttemptNo
	done.passLocked(slot.QueryGroup, known)
	return true
}

// pass keeps that request is judged past the missed round at, given up for why.
func (done *missedDone) pass(request execution.SlotExecutionRequest, at execution.EvaluationTime, why execution.ReaskOutcome) {
	done.mu.Lock()
	defer done.mu.Unlock()
	known := done.passed[request.Contract.Slot.QueryGroup]
	known.last, known.why = max(known.last, at), why
	done.passLocked(request.Contract.Slot.QueryGroup, known)
}

func (done *missedDone) passLocked(queryGroup execution.QueryGroupIdentity, known missedPassed) {
	if done.passed == nil {
		done.passed = map[execution.QueryGroupIdentity]missedPassed{}
	}
	done.passed[queryGroup] = known
}

// of is what is known of each of request's missed rounds in slice, in their
// order, and which of them nothing is.
func (done *missedDone) of(request execution.SlotExecutionRequest, slice string) ([]execution.ReaskOutcome, []int) {
	done.mu.Lock()
	defer done.mu.Unlock()
	known := done.byGroup[request.Contract.Slot.QueryGroup][slice]
	outcomes, left := make([]execution.ReaskOutcome, len(request.Reask.Rounds)), []int(nil)
	for index, missed := range request.Reask.Rounds {
		if outcomes[index] = known[missed.Contract.Slot.EvaluationTime]; outcomes[index] == "" {
			left = append(left, index)
		}
	}
	return outcomes, left
}

// keepJudged keeps the missed rounds of request slice was judged at, and has
// outcomes say why of each that a round was judged past before it was.
func (done *missedDone) keepJudged(request execution.SlotExecutionRequest, slice string, outcomes []execution.ReaskOutcome) {
	done.mu.Lock()
	defer done.mu.Unlock()
	queryGroup := request.Contract.Slot.QueryGroup
	known, passed := done.byGroup[queryGroup][slice], done.passed[queryGroup]
	for index, missed := range request.Reask.Rounds {
		round := missed.Contract.Slot.EvaluationTime
		if !judgedLate(outcomes[index]) || known[round] != "" {
			continue
		}
		if round <= passed.last {
			outcomes[index] = passed.why
		}
		done.keepLocked(queryGroup, slice, round, outcomes[index])
	}
}

func (done *missedDone) keepLocked(queryGroup execution.QueryGroupIdentity, slice string, round execution.EvaluationTime, outcome execution.ReaskOutcome) {
	if done.byGroup == nil {
		done.byGroup = map[execution.QueryGroupIdentity]map[string]map[execution.EvaluationTime]execution.ReaskOutcome{}
	}
	if done.byGroup[queryGroup] == nil {
		done.byGroup[queryGroup] = map[string]map[execution.EvaluationTime]execution.ReaskOutcome{}
	}
	if done.byGroup[queryGroup][slice] == nil {
		done.byGroup[queryGroup][slice] = map[execution.EvaluationTime]execution.ReaskOutcome{}
	}
	done.byGroup[queryGroup][slice][round] = outcome
}

// commit follows a round written down. One that ends the missed rounds lets
// go of what is known of them; one that is missed itself is known in the
// slices it was answered in, with what became of the rounds before it there,
// and the rounds given up before it are let go.
func (done *missedDone) commit(request execution.SlotExecutionRequest, completion execution.SlotCompletion, move execution.MissedRoundsMove,
	failure *roundFailure) {
	slot := request.Contract.Slot
	if execution.EndsMissedRounds(completion.Primary, move) {
		done.forget(slot.QueryGroup)
		return
	}
	first := execution.EvaluationTime(0)
	switch {
	case move.GivenUpBefore > 0:
		first = move.GivenUpBefore
	case request.Reask != nil:
		first = request.Reask.First
	case completion.Primary != nil:
		// Asked with none missed before it: the first itself.
		first = slot.EvaluationTime
	}
	done.mu.Lock()
	defer done.mu.Unlock()
	for slice, rounds := range done.byGroup[slot.QueryGroup] {
		for round := range rounds {
			if round < first {
				delete(rounds, round)
			}
		}
		if len(rounds) == 0 {
			delete(done.byGroup[slot.QueryGroup], slice)
		}
	}
	if completion.Primary == nil || !move.Transient || failure == nil {
		return
	}
	failure.mu.Lock()
	defer failure.mu.Unlock()
	for _, slice := range failure.judged {
		done.keepLocked(slot.QueryGroup, slice, slot.EvaluationTime, execution.ReaskReasked)
		for index, outcome := range failure.asked.in(slice) {
			if round := request.Reask.Rounds[index].Contract.Slot.EvaluationTime; round >= first {
				done.keepLocked(slot.QueryGroup, slice, round, outcome)
			}
		}
	}
}

// forget lets a Query Group's go.
func (done *missedDone) forget(queryGroup execution.QueryGroupIdentity) {
	done.mu.Lock()
	defer done.mu.Unlock()
	delete(done.byGroup, queryGroup)
	delete(done.passed, queryGroup)
}
