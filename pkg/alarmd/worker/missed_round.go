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
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// roundFailure is what an attempt's commit says of its round for the
// record's missed rounds (execution.MissedRoundsMove): learned where the
// queries' answers are, read where Progress is committed.
type roundFailure struct {
	missed, partJudged bool
	// refused says a primary query failed for a reason no later read
	// answers, and dependency that one for another input failed for one that
	// may be.
	refused, dependency bool
	// short says the round was answered short of what it should hold, and
	// unanswered that it was not, though it holds something
	// (execution.MissedRoundsMove).
	short, unanswered bool
	// asked is what became of the missed rounds this attempt asked for, nil
	// for a round with none.
	asked *missedRounds

	mu sync.Mutex
	// judged is the slices of this attempt whose primary was answered: each
	// is judged at the round, and is at it once the round is committed.
	judged []string
}

// noteJudged keeps a slice the round judges.
func (failure *roundFailure) noteJudged(slice string) {
	if failure == nil {
		return
	}
	failure.mu.Lock()
	defer failure.mu.Unlock()
	failure.judged = append(failure.judged, slice)
}

type roundFailureKey struct{}

func withRoundFailure(ctx context.Context) context.Context {
	return context.WithValue(ctx, roundFailureKey{}, &roundFailure{})
}

func roundFailureFrom(ctx context.Context) *roundFailure {
	failure, _ := ctx.Value(roundFailureKey{}).(*roundFailure)
	return failure
}

// noteRoundFailure keeps what a round's queries said of its failure.
func noteRoundFailure(ctx context.Context, query queryAvailabilityEvidence) {
	if failure := roundFailureFrom(ctx); failure != nil {
		failure.missed, failure.partJudged = query.roundMissed(), query.primaryDelivered || query.primaryNotUnavailable
		// One answered in part is one answered short: judged on what came, and
		// asked for again by the round after it for what did not.
		failure.short, failure.unanswered = query.short || query.inPart, query.unanswered
		if query.unanswered {
			// Judged on what it was delivered, and on nothing where that was none.
			failure.missed, failure.partJudged = true, query.primaryDelivered
		}
		failure.refused, failure.dependency = query.refused, query.dependencyMayAnswer
	}
}

// missedRoundsMove is what this commit does to the record's missed rounds.
// A round given up without a query is missed by what an attempt at it before
// failed for, and judged a part when that attempt left evidence it did -
// evidence that cannot be read is taken for it, which withholds a group
// already recorded absent rather than raising it again.
func missedRoundsMove(ctx context.Context, request execution.SlotExecutionRequest, completion execution.SlotCompletion) execution.MissedRoundsMove {
	move, failure := execution.MissedRoundsMove{}, roundFailureFrom(ctx)
	switch {
	case completion.Primary == nil:
		evidence := completion.Evidence
		move.Transient, move.PartJudged = request.AskAgain, evidence != nil && evidence.Kind != execution.EvidenceNoneFound
	case failure != nil:
		move.Transient, move.PartJudged = failure.missed, failure.partJudged
		move.Short, move.Unanswered = failure.short && !failure.unanswered, failure.unanswered
	}
	if request.Reask != nil {
		accountMissedRounds(&move, request, execution.EndsMissedRounds(completion.Primary, move), failure)
	}
	return move
}

// accountMissedRounds says what became of the missed rounds the request
// carries. A round that ends them accounts for every one; one that does not
// accounts for those given up before it asked, and leaves the rest.
func accountMissedRounds(move *execution.MissedRoundsMove, request execution.SlotExecutionRequest, answered bool,
	failure *roundFailure) {
	reask, counts := request.Reask, map[execution.ReaskOutcome]uint64{}
	given := uint64(0)
	for _, counted := range reask.GivenUp {
		counts[counted.Outcome] += counted.Rounds
		given += counted.Rounds
	}
	if !answered {
		if given == 0 {
			return
		}
		move.GivenUpBefore, move.GivenUpRounds = request.Contract.Slot.EvaluationTime, given
		if len(reask.Rounds) > 0 {
			move.GivenUpBefore = reask.Rounds[0].Contract.Slot.EvaluationTime
		}
		if move.Summary = execution.NewReaskSummary(reask.First, max(reask.GivenUpLast, reask.First), counts); move.Summary != nil {
			move.Summary.Open = true
		}
		return
	}
	if reask.NotPlanned != "" {
		counts[execution.ReaskPlanFailed] += reask.Total
	}
	without, last := uint64(0), max(reask.Last, reask.First)
	for index, missed := range reask.Rounds {
		outcome := failure.outcomeOf(index)
		if move.Short && index == len(reask.Rounds)-1 && !judgedLate(outcome) {
			// Asked for once more, and accounted for then.
			move.ShortBefore = missed.Contract.Slot.EvaluationTime
			last = reask.GivenUpLast
			if index > 0 {
				last = reask.Rounds[index-1].Contract.Slot.EvaluationTime
			}
			continue
		}
		if outcome == reaskedWithoutInput {
			outcome = execution.ReaskReasked
			without++
		}
		counts[outcome]++
	}
	if move.Summary = execution.NewReaskSummary(reask.First, max(last, reask.First), counts); move.Summary != nil {
		move.Summary.WithoutInput, move.Summary.LateMillis = without, failure.lateMillis()
	}
}

// lateMillis is how much later the round was judged for its missed ones.
func (failure *roundFailure) lateMillis() int64 {
	if failure == nil || failure.asked == nil {
		return 0
	}
	failure.asked.mu.Lock()
	defer failure.asked.mu.Unlock()
	return failure.asked.late.Milliseconds()
}

// outcomeOf is what became of the round at index of those to ask for. One
// nothing was asked for is of a round that ended without an answer a later
// read would give: its missed rounds go with it.
func (failure *roundFailure) outcomeOf(index int) execution.ReaskOutcome {
	if failure == nil || failure.asked == nil {
		return execution.ReaskNotTransient
	}
	failure.asked.mu.Lock()
	defer failure.asked.mu.Unlock()
	if outcome := failure.asked.outcomes[index]; outcome != "" {
		return outcome
	}
	return execution.ReaskNotTransient
}

// MissedRoundCounter is told what became of missed rounds as a commit
// accounts for them, and of the reads sent for them.
type MissedRoundCounter interface {
	RecordMissedRounds(outcome string, rounds uint64)
	RecordMissedRead(read execution.MissedRead)
	// RecordMissedRoundsWithoutInput counts the missed rounds judged without
	// an input beside their primary, of those counted as asked for again.
	RecordMissedRoundsWithoutInput(rounds uint64)
	// RecordDependencyFailedRound counts a round whose primary was answered
	// and an input of its other than the primary was not, for a reason a
	// later read may answer: it is judged without the input, and not again.
	RecordDependencyFailedRound()
}

// countMissedRounds counts what a commit that landed accounted for. A round
// whose query was refused joins the missed rounds there are, and is counted
// with them; with none it starts none, and is counted here as the one it is.
func (coordinator *SlotExecutionCoordinator) countMissedRounds(ctx context.Context, request execution.SlotExecutionRequest,
	completion execution.SlotCompletion, move execution.MissedRoundsMove) {
	counter := coordinator.ports.MissedRoundCounts
	if counter == nil {
		return
	}
	if move.Summary != nil {
		for _, counted := range move.Summary.Outcomes {
			counter.RecordMissedRounds(string(counted.Outcome), counted.Rounds)
		}
		counter.RecordMissedRoundsWithoutInput(move.Summary.WithoutInput)
	}
	failure := roundFailureFrom(ctx)
	if failure == nil || completion.Primary == nil {
		return
	}
	answered := completion.Primary.Completeness != execution.CompletenessUnavailable
	if failure.refused && !answered && (request.Reask == nil || execution.EndsMissedRounds(completion.Primary, move)) {
		counter.RecordMissedRounds(string(execution.ReaskNotTransient), 1)
	}
	if failure.dependency && answered {
		counter.RecordDependencyFailedRound()
	}
}
