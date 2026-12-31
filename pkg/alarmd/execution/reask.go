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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// How many missed rounds one round asks for again: a trigger window's worth,
// no fewer than ReaskMinRounds and no more than ReaskMaxRounds.
const (
	ReaskMinRounds = 5
	ReaskMaxRounds = 10
)

// ReaskRounds is how many missed rounds a round whose due Plans' longest
// trigger window is window asks for again.
func ReaskRounds(window uint32) int {
	return int(min(max(window, ReaskMinRounds), ReaskMaxRounds))
}

// Reask is the missed rounds a round is to ask for again once it is answered
// (MissedRounds), as the scheduler planned them from the record and the
// schedule: each frozen as it was, and the ones it gives up by why. What
// their queries, their size and the time left say of them is found as they
// are asked for (MissedRoundReader).
type Reask struct {
	// First and Last are the earliest and the latest missed round, and Total
	// how many there are: Rounds and GivenUp add up to it. Last is First when
	// the latest is not known: none of them is of the Segment the round runs
	// in, or they could not be planned (NotPlanned).
	First, Last EvaluationTime
	Total       uint64
	// Rounds is the ones to ask for, oldest first, each a supplement of
	// every series.
	Rounds []SlotExecutionRequest
	// GivenUp is the ones older than those, by why, the latest of them at
	// GivenUpLast.
	GivenUp     []ReaskOutcomeCount
	GivenUpLast EvaluationTime
	// PartJudged says one of them judged a part of its series when it ran.
	PartJudged bool
	// NotPlanned is why the rounds could not be planned, one of the ReaskNotPlanned
	// words, and empty when they were: a round answered without them planned
	// gives them up (plan_failed), and one that is not leaves them. PlanFailure
	// is the error it was, for the round's line.
	NotPlanned, PlanFailure string
}

// PlanAgain says the rounds could not be planned for a reason the next
// attempt need not meet: the round is not judged past them on its first.
func (reask *Reask) PlanAgain() bool {
	return reask != nil && (reask.NotPlanned == ReaskNotPlannedReadFailed || reask.NotPlanned == ReaskNotPlannedOwnershipChanged)
}

// Why a round's missed rounds could not be planned (Reask.NotPlanned).
const (
	ReaskNotPlannedReadFailed       = "read_failed"
	ReaskNotPlannedNoPlanner        = "no_planner"
	ReaskNotPlannedOwnershipChanged = "ownership_changed"
	ReaskNotPlannedContractDrift    = "contract_drift"
)

// SkippedMissedRounds is what became of missed rounds a skip of the cursor
// for reason took with the span: gone with a part of the timeline past what is
// kept of it, or with the configuration it was of.
func SkippedMissedRounds(reason ReasonCode) ReaskOutcome {
	if reason == ReasonCode(contract.ReasonSchedulePruned) {
		return ReaskContractExpired
	}
	return ReaskConfigChanged
}

// Validate checks the rounds against the round they are asked for with.
func (reask *Reask) Validate(slot FrozenExecutionContractRef) error {
	if reask == nil || reask.NotPlanned != "" && len(reask.Rounds)+len(reask.GivenUp) == 0 {
		return nil
	}
	counted := uint64(len(reask.Rounds))
	for _, given := range reask.GivenUp {
		if err := given.Outcome.Validate(); err != nil {
			return err
		}
		counted += given.Rounds
	}
	if counted != reask.Total || reask.Total == 0 || reask.First <= 0 {
		return fmt.Errorf("alarmd execution: %d missed rounds of %d are accounted for", counted, reask.Total)
	}
	before := reask.First - 1
	for _, round := range reask.Rounds {
		at := round.Contract.Slot.EvaluationTime
		if at <= before || at >= slot.Slot.EvaluationTime || round.Contract.Slot.QueryGroup != slot.Slot.QueryGroup ||
			round.Contract.QueryRevision != slot.QueryRevision || round.Contract.ScheduleSegmentStart != slot.ScheduleSegmentStart {
			return errors.New("alarmd execution: a missed round is an earlier round of the same query and Segment, oldest first")
		}
		if round.Supplement == nil || !round.Supplement.All || round.Reask != nil {
			return errors.New("alarmd execution: a missed round is asked for as a supplement of every series")
		}
		if err := round.Validate(); err != nil {
			return err
		}
		before = at
	}
	return nil
}
