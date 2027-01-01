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
)

// MissedRounds is what a Query Group's Progress keeps of the rounds whose
// data the provider did not answer, or that were given up with their events
// not written, the output away, and that the next round it answers is to ask
// for again before it is judged (018): every scheduled round from From up to
// the cursor. A round that ended without a query - the cooldown's, a skipped
// one - between one of those and the cursor is among them, asked for in the
// same range.
type MissedRounds struct {
	From EvaluationTime `json:"from"`
	// Rounds is how many they are, kept as each joins: the timeline that
	// would count them may be pruned by the time they are given up.
	Rounds uint64 `json:"rounds"`
	// PartJudged says some round from From on judged a part of its series
	// before it failed: the no-data absences recorded at it stand, so what
	// is asked for again is held against them.
	PartJudged bool `json:"part_judged,omitempty"`
}

// ReaskOutcome is how one missed round ended: asked for again and judged, or
// given up, by why.
type ReaskOutcome string

const (
	ReaskReasked          ReaskOutcome = "reasked"
	ReaskTooMany          ReaskOutcome = "too_many"
	ReaskContractExpired  ReaskOutcome = "contract_expired"
	ReaskConfigChanged    ReaskOutcome = "config_changed"
	ReaskNoTime           ReaskOutcome = "no_time"
	ReaskBusy             ReaskOutcome = "busy"
	ReaskAskFailed        ReaskOutcome = "ask_failed"
	ReaskNoRoom           ReaskOutcome = "no_room"
	ReaskNearGroupCap     ReaskOutcome = "near_group_cap"
	ReaskNotCombinable    ReaskOutcome = "not_combinable"
	ReaskReadsQueryTime   ReaskOutcome = "reads_query_time"
	ReaskSaltSwitchover   ReaskOutcome = "salt_switchover"
	ReaskPartial          ReaskOutcome = "partial"
	ReaskNotTransient     ReaskOutcome = "not_transient"
	ReaskPlanFailed       ReaskOutcome = "plan_failed"
	ReaskSupplementFailed ReaskOutcome = "supplement_failed"
)

// ReaskOutcomes is the closed list of them, the counter's label set.
var ReaskOutcomes = []ReaskOutcome{
	ReaskReasked, ReaskTooMany, ReaskContractExpired, ReaskConfigChanged, ReaskNoTime, ReaskBusy, ReaskAskFailed,
	ReaskNoRoom, ReaskNearGroupCap, ReaskNotCombinable, ReaskReadsQueryTime, ReaskSaltSwitchover, ReaskPartial,
	ReaskNotTransient, ReaskPlanFailed, ReaskSupplementFailed,
}

// Validate refuses an outcome outside ReaskOutcomes.
func (outcome ReaskOutcome) Validate() error {
	for _, known := range ReaskOutcomes {
		if outcome == known {
			return nil
		}
	}
	return fmt.Errorf("alarmd execution: unknown reask outcome %q", outcome)
}

// ReaskOutcomeCount is how many rounds ended in one outcome.
type ReaskOutcomeCount struct {
	Outcome ReaskOutcome `json:"outcome"`
	Rounds  uint64       `json:"rounds"`
}

// ReaskSummary is the last run of missed rounds the Query Group accounted
// for, for the strategy page: from First to Last, both missed, by outcome in
// ReaskOutcomes' order. More than one round with Last at First is a run whose
// latest is not known (Reask.Last).
type ReaskSummary struct {
	First    EvaluationTime      `json:"first"`
	Last     EvaluationTime      `json:"last"`
	Outcomes []ReaskOutcomeCount `json:"outcomes"`
	// Open says the run is not over: these were given up while no round was
	// answered yet, and the ones accounted for next join them (After).
	Open bool `json:"open,omitempty"`
	// WithoutInput is how many of the rounds asked for again were judged
	// without an input beside their primary that was not answered, a
	// comparison's history: the Levels that need it say nothing of them. A
	// count of its own, no outcome: a build before it reads the record.
	WithoutInput uint64 `json:"without_input,omitempty"`
	// LateMillis is how much later than on its own the round that asked for
	// them was judged, asking and judging them: its alerts are as late.
	LateMillis int64 `json:"late_ms,omitempty"`
}

// NewReaskSummary is the summary of rounds from first to last, each outcome
// counted once and in order; nil for none.
func NewReaskSummary(first, last EvaluationTime, counts map[ReaskOutcome]uint64) *ReaskSummary {
	summary := &ReaskSummary{First: first, Last: last}
	for _, outcome := range ReaskOutcomes {
		if rounds := counts[outcome]; rounds > 0 {
			summary.Outcomes = append(summary.Outcomes, ReaskOutcomeCount{Outcome: outcome, Rounds: rounds})
		}
	}
	if len(summary.Outcomes) == 0 {
		return nil
	}
	return summary
}

// After is the summary with those of the run it goes on, when before is that
// run's so far.
func (summary *ReaskSummary) After(before *ReaskSummary) *ReaskSummary {
	if before == nil || !before.Open || before.Last > summary.First {
		return summary
	}
	counts := map[ReaskOutcome]uint64{}
	for _, counted := range append(append([]ReaskOutcomeCount(nil), before.Outcomes...), summary.Outcomes...) {
		counts[counted.Outcome] += counted.Rounds
	}
	joined := NewReaskSummary(before.First, summary.Last, counts)
	joined.Open = summary.Open
	joined.WithoutInput, joined.LateMillis = before.WithoutInput+summary.WithoutInput, before.LateMillis+summary.LateMillis
	return joined
}

func (summary ReaskSummary) Validate() error {
	if summary.First <= 0 || summary.Last < summary.First || len(summary.Outcomes) == 0 {
		return errors.New("alarmd execution: a reask summary names its rounds and how they ended")
	}
	for index, counted := range summary.Outcomes {
		if err := counted.Outcome.Validate(); err != nil {
			return err
		}
		if counted.Rounds == 0 || index > 0 && reaskOutcomeRank(summary.Outcomes[index-1].Outcome) >= reaskOutcomeRank(counted.Outcome) {
			return errors.New("alarmd execution: a reask summary counts each outcome once, in order")
		}
	}
	reasked := uint64(0)
	if summary.Outcomes[0].Outcome == ReaskReasked {
		reasked = summary.Outcomes[0].Rounds
	}
	if summary.WithoutInput > reasked || summary.LateMillis < 0 {
		return errors.New("alarmd execution: a reask summary's rounds judged without an input are of those judged")
	}
	return nil
}

func reaskOutcomeRank(outcome ReaskOutcome) int {
	for index, known := range ReaskOutcomes {
		if outcome == known {
			return index
		}
	}
	return len(ReaskOutcomes)
}

// MissedRoundsMove is what a round's commit does to the record's missed
// rounds beside what its primary says (MovedMissedRounds).
type MissedRoundsMove struct {
	// Transient says the round's own primary failed for a reason a later
	// read may answer: the round is missed.
	Transient bool
	// PartJudged says the round judged a part of its series all the same.
	PartJudged bool
	// Short says the round's own primary was answered short of what it should
	// hold (AskAgainShort): it ends the rounds missed before it as any
	// answered round does, and is one to ask for again itself, a part of it
	// judged.
	Short bool
	// ShortBefore is, for a round that is Short, the one right before it when
	// that was asked for again and is short still: both are asked for with
	// the next round, as the platform's access reads the last two periods
	// anew. Zero for none; what was short before those two is given up.
	ShortBefore EvaluationTime
	// Unanswered says the round's own primary was not answered though it
	// holds what came another way (AskAgainUnanswered): the round is missed,
	// Transient beside it, and ends none of the rounds missed before it.
	Unanswered bool
	// GivenUpBefore is the first round not given up, and GivenUpRounds how
	// many before it this round accounted for. Zero when none was.
	GivenUpBefore EvaluationTime
	GivenUpRounds uint64
	// Summary joins or replaces the record's last one when the round
	// accounted for any missed round (ReaskSummary.After).
	Summary *ReaskSummary
}

// answers is whether the round ends the missed rounds: its primary was
// answered, whole or in part, or a part of its series was judged and what was
// not is nothing a later read would answer - a Plan of it not read this
// round, a slice refused. Series judged at the round can no longer be judged
// at one before it.
func (move MissedRoundsMove) answers(primary *PrimaryInputFact) bool {
	return primary != nil && !move.Unanswered && (primary.Completeness != CompletenessUnavailable || move.PartJudged && !move.Transient)
}

// MovedMissedRounds is the record's missed rounds once the round at slot has
// committed. An answered round ends them: each was asked for again before it
// was judged, or given up by name. One whose primary failed for a transient
// reason starts them at itself when there are none; every other end - a
// failure a retry does not answer, a round given up without a query - starts
// none and joins the ones there are. One answered short ends the ones before
// it and starts them at itself, or at the one before it (ShortBefore).
func MovedMissedRounds(current *MissedRounds, slot EvaluationTime, primary *PrimaryInputFact, move MissedRoundsMove) *MissedRounds {
	if move.answers(primary) {
		switch {
		case move.Short && move.ShortBefore > 0:
			return &MissedRounds{From: move.ShortBefore, Rounds: 2, PartJudged: true}
		case move.Short:
			return &MissedRounds{From: slot, Rounds: 1, PartJudged: true}
		}
		return nil
	}
	moved := current.givenUp(move.GivenUpBefore, move.GivenUpRounds)
	if moved == nil {
		if !move.Transient {
			return nil
		}
		return &MissedRounds{From: slot, Rounds: 1, PartJudged: move.PartJudged}
	}
	moved = moved.Joined(1)
	moved.PartJudged = moved.PartJudged || move.PartJudged
	return moved
}

// EndsMissedRounds is whether a round that ended so ends the record's missed
// rounds (MovedMissedRounds).
func EndsMissedRounds(primary *PrimaryInputFact, move MissedRoundsMove) bool {
	return move.answers(primary)
}

// givenUp is the missed rounds less the rounds before before, nil when none
// is left.
func (missed *MissedRounds) givenUp(before EvaluationTime, rounds uint64) *MissedRounds {
	if missed == nil || rounds >= missed.Rounds {
		return nil
	}
	left := *missed
	left.From, left.Rounds = max(left.From, before), left.Rounds-rounds
	return &left
}

// Joined is the missed rounds with rounds more that ended without an answer
// after them; none join when there are none.
func (missed *MissedRounds) Joined(rounds uint64) *MissedRounds {
	if missed == nil {
		return nil
	}
	joined := *missed
	joined.Rounds += rounds
	return &joined
}

func (missed MissedRounds) validateBefore(cursor EvaluationTime) error {
	if missed.From <= 0 || missed.From >= cursor || missed.Rounds == 0 {
		return errors.New("alarmd execution: missed rounds are counted, and begin before the cursor")
	}
	return nil
}
