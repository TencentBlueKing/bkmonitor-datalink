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
	"errors"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// ReadMissedRounds reads the periods of a realtime group's missed rounds again from the aggregate path (016 B17 section
// 5), for the round asking to judge before it: each period whole, by its own round's frozen Plans, one read a metric,
// one round after another under one permit of the missed reads'. The newest rounds first: where the time there is ends,
// the rounds not read are the oldest, given up as no_time. What the answer holds is all a round is judged on: short
// again, it is not asked for a second time.
func (source *Source) ReadMissedRounds(ctx context.Context, request execution.MissedReadRequest) execution.MissedRead {
	started := source.now()
	read := execution.MissedRead{Rounds: make([]execution.MissedRoundRead, len(request.Rounds))}
	giveUp := func(before int, outcome execution.ReaskOutcome) {
		for index := 0; index <= before; index++ {
			read.Rounds[index].Outcome = outcome
		}
	}
	last := len(request.Rounds) - 1
	if source.config.VMReader == nil || last < 0 {
		giveUp(last, execution.ReaskNotTransient)
		return read
	}
	// The rounds read so far and one more, each still to be judged after the read.
	limit := func(rounds int) time.Time {
		until := request.Until.Add(-time.Duration(rounds)*request.RoundTime - execution.MissedReadReturn)
		if most := started.Add(execution.MissedReadMost); most.Before(until) {
			return most
		}
		return until
	}
	if permit := source.config.Access.MissedReadPermit; permit != nil {
		release, err := permit(ctx, limit(1))
		read.Waited = source.now().Sub(started)
		if err != nil {
			giveUp(last, execution.ReaskBusy)
			return read
		}
		defer release()
	}
	kept := 0
	for index := last; index >= 0; index-- {
		until := limit(kept + 1)
		if !until.After(source.now()) {
			giveUp(index, execution.ReaskNoTime)
			break
		}
		asked := source.now()
		round, sent, failure := source.readMissedRound(ctx, request.Rounds[index], until, request.Room)
		read.Rounds[index] = round
		if read.Queries += sent; sent > 0 {
			read.Took += source.now().Sub(asked)
		}
		if failure != "" && read.Failure == "" {
			read.Failure = failure
		}
		if round.Read != nil {
			kept++
		}
	}
	return read
}

// readMissedRound reads the period of the round frozen as contractRef, how many queries it sent, and what a read that
// did not answer failed for.
func (source *Source) readMissedRound(ctx context.Context, contractRef execution.FrozenExecutionContractRef, until time.Time,
	room execution.MissedReadRoom) (execution.MissedRoundRead, int, string) {
	frozen, err := source.config.Plans.ResolveFrozenPlan(ctx, contractRef)
	if err != nil {
		return execution.MissedRoundRead{Outcome: execution.ReaskPlanFailed}, 0, ""
	}
	period, err := slotPeriod(contractRef, frozen)
	if err != nil {
		return execution.MissedRoundRead{Outcome: execution.ReaskPlanFailed}, 0, ""
	}
	plans := source.plansOf(period, func(identity execution.PlanIdentity) (HeldPlan, bool) {
		return source.frozenHeldPlan(frozen, period, identity)
	})
	if len(plans) == 0 {
		return execution.MissedRoundRead{Outcome: execution.ReaskPlanFailed}, 0, ""
	}
	readCtx, cancel := context.WithTimeout(ctx, min(vmReadBudget, until.Sub(source.now())))
	defer cancel()
	items := itemsOf(plans)
	if dimension := period.group.Shard.Dimension; dimension != "" && dimension != execution.SaltDimension {
		facts := period.facts[plans[0].identity]
		period.group.seriesFacts = &facts
	}
	answer, err := source.config.VMReader.ReadPeriod(readCtx, period.group, items, period.start, roomReserver{room: room})
	if err == nil && answer.Switchover {
		return execution.MissedRoundRead{Outcome: execution.ReaskSaltSwitchover}, 0, ""
	}
	input := source.deferredShort(contractRef, period.start)
	if err != nil || !answer.Complete {
		if room != nil && answer.Reserved > 0 {
			room.Give(answer.Reserved)
		}
		if source.config.ObserveVMReadFailure != nil {
			source.config.ObserveVMReadFailure(vmReadFailureOf(answer))
		}
		if seriesOf(input, plans) > 0 {
			// Only the rows actually seen. A failed read cannot assert absence.
			provider := &periodProvider{queryGroup: contractRef.Slot.QueryGroup, input: input, plans: period.plans,
				withheld: withheldShort(frozen, nil), receivedAt: source.now().Unix()}
			return execution.MissedRoundRead{Read: missedPeriod{provider: provider}, Release: func() {}}, len(items), vmReadFailureOf(answer)
		}
		return execution.MissedRoundRead{Outcome: missedOutcomeOf(vmReadFailureOf(answer))}, len(items), vmReadFailureOf(answer)
	}
	input = mergeStall(input, plans, source.ownPoints(period, plans, answer.Points))
	provider := &periodProvider{queryGroup: contractRef.Slot.QueryGroup, input: input, plans: period.plans, receivedAt: source.now().Unix()}
	return execution.MissedRoundRead{Read: missedPeriod{provider: provider}, Release: func() {
		if room != nil && answer.Reserved > 0 {
			room.Give(answer.Reserved)
		}
	}}, len(items), ""
}

func (source *Source) deferredShort(contract execution.FrozenExecutionContractRef, start int64) PeriodInput {
	source.mu.Lock()
	defer source.mu.Unlock()
	if group := source.stalls[contract.Slot.QueryGroup]; group != nil && group.previous != nil {
		if kept := group.previous; kept.start == start && kept.deferred == contract {
			return kept.input
		}
	}
	return PeriodInput{Start: start}
}

// missedOutcomeOf is what becomes of a missed round whose read failed for failure.
func missedOutcomeOf(failure string) execution.ReaskOutcome {
	switch failure {
	case VMReadFailurePartial:
		return execution.ReaskPartial
	case VMReadFailureRetained:
		return execution.ReaskNoRoom
	}
	return execution.ReaskAskFailed
}

// missedPeriod is a missed round's period as it was read again: what its supplement runs on, every Plan of the round
// answered from the one read.
type missedPeriod struct{ provider *periodProvider }

var _ execution.KeptRead = missedPeriod{}

// Keeps says the read holds the query: it is the round's period whole, and every query of a realtime Slot is one Plan's
// of it. Replay refuses a query of any other.
func (missedPeriod) Keeps(execution.PhysicalQueryDigest) bool { return true }

func (read missedPeriod) Replay(ctx context.Context, spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	return read.provider.Execute(ctx, execution.QueryAttempt{Spec: spec, AttemptNo: 1}, sink)
}

// roomReserver takes what a read keeps from the room its missed rounds have beside the round asking.
type roomReserver struct{ room execution.MissedReadRoom }

var errMissedRoundsNoRoom = errors.New("alarmd realtimeperiod: no room beside the round for its missed ones")

func (reserver roomReserver) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if reserver.room != nil && !reserver.room.Take(bytes) {
		return errMissedRoundsNoRoom
	}
	return nil
}

func (reserver roomReserver) ReleaseRetainedBytes(bytes uint64) {
	if reserver.room != nil {
		reserver.room.Give(bytes)
	}
}

// executeSupplement judges a missed round on the read kept for it (execution.KeptReadOf), through the delivery a
// period's own Slot takes.
func (source *Source) executeSupplement(ctx context.Context, request execution.QueryExecutionRequest,
	consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	frozen, err := source.config.Plans.ResolveFrozenPlan(ctx, request.Contract)
	if err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if _, err := slotPeriod(request.Contract, frozen); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	// Never asked: a supplement runs on what was read.
	return source.deliver(ctx, request, consumer, frozen, unheldProvider{detail: RealtimeNotHeldDetail, reason: contract.ReasonQueryUnavailable})
}
