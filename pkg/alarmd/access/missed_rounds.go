// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
)

// MissedReadPermit waits until at most until for a permit of the process's
// query budget for a read of missed rounds, and returns what gives it back;
// context.DeadlineExceeded when none came by then.
type MissedReadPermit func(ctx context.Context, until time.Time) (func(), error)

// missedRound is one of the rounds a read asks for: its queries as the round
// planned them, and the share of the answer each came back with.
type missedRound struct {
	index    int
	at       execution.EvaluationTime
	contract execution.FrozenExecutionContractRef
	frozen   FrozenPlan
	queries  []PlannedQuery
	shares   map[execution.PhysicalQueryDigest]*missedShare
	// notAsked is the queries of the round that are not sent for it: it is
	// judged without them.
	notAsked map[execution.PhysicalQueryDigest]bool
	// alone is that there was no room for the answers beside its primary's:
	// it is judged without them.
	alone bool
	// dropped is why the round is no longer read, empty while it is.
	dropped execution.ReaskOutcome
}

// missedQuery is one query of the rounds': the same query at each round's own
// time, asked for once over the ranges of all of them.
type missedQuery struct {
	primary bool
	rounds  []*missedRound
	specs   []PlannedQuery
}

// missedQueryKey is what makes queries of two rounds one: the query, and
// where its range lies from the round.
type missedQueryKey struct {
	revision   execution.QueryRevision
	start, end int64
}

func missedQueryKeyOf(query PlannedQuery, at execution.EvaluationTime) missedQueryKey {
	return missedQueryKey{revision: query.Spec.PlanFacts.QueryRevision,
		start: query.Spec.ProviderRange.Start - int64(at), end: query.Spec.ProviderRange.End - int64(at)}
}

// ReadMissedRounds asks for the rounds of request again, each by the queries
// it planned itself, the same query of several rounds sent once from the
// first one's start to the last one's end and its answer split between them
// (execution.EarlierReads).
//
// Rounds it cannot read together, or not in the time or the room there is,
// are given up from the oldest, each by why. No round is for an input other
// than its primary: one that was not answered to the round asking, or would
// not be back in time, is not asked for, and the round is judged without it as
// one is whose own read of it failed. What is read is a read as the
// lookback's kept one is: the round's supplement runs on it.
func (source *Source) ReadMissedRounds(ctx context.Context, request execution.MissedReadRequest) execution.MissedRead {
	read := &missedReading{source: source, request: request, outcomes: make([]execution.ReaskOutcome, len(request.Rounds)), started: source.now()}
	read.run(ctx)
	read.answerFromHistory(ctx)
	return read.result()
}

type missedReading struct {
	source   *Source
	request  execution.MissedReadRequest
	outcomes []execution.ReaskOutcome
	started  time.Time
	rounds   []*missedRound

	mu sync.Mutex
	// held is what the rounds' shares and the client's own hold take of the
	// room.
	held uint64
	// primaries are the primary's queries under way: no other's answer takes
	// room before theirs has.
	primaries sync.WaitGroup

	facts execution.MissedRead
}

func (read *missedReading) run(ctx context.Context) {
	for index, contractRef := range read.request.Rounds {
		round, outcome := read.source.planMissedRound(ctx, contractRef)
		if outcome != "" {
			read.outcomes[index] = outcome
			continue
		}
		round.index = index
		read.rounds = append(read.rounds, round)
	}
	if most := read.request.AtMost; most > 0 && len(read.rounds) > most {
		read.keepNewest(most, execution.ReaskAskFailed)
		read.facts.Failure = QueryFailureSampleLimit
	}
	if len(read.rounds) == 0 {
		return
	}
	read.leaveUnanswered(ctx)
	for _, why := range read.apart(ctx, true, read.request.PrimarySeries) {
		read.keepNewest(len(read.rounds)-1, why)
	}
	read.keepNewest(read.fitting(), execution.ReaskNoTime)
	if len(read.rounds) == 0 {
		return
	}
	for index, why := range read.apart(ctx, false, read.request.AnsweredSeries) {
		for _, query := range read.rounds[index].queries {
			if !queryRange(query).Primary {
				read.leave(read.rounds[index], query, string(why))
			}
		}
	}
	read.ask(ctx)
}

// apart is why each of the oldest rounds is not asked for with the newest, in
// one query of their primary or in one of each of their other inputs, series
// the most one round of it was answered with.
func (read *missedReading) apart(ctx context.Context, primary bool, series uint64) (why []execution.ReaskOutcome) {
	keepNewest := func(most int, outcome execution.ReaskOutcome) {
		for len(read.rounds)-len(why) > most {
			why = append(why, outcome)
		}
	}
	shape, together := read.shape(primary)
	if !together {
		keepNewest(1, execution.ReaskNotCombinable)
	}
	if shape.GroupCap > 0 {
		// A longer range holds the groups of all of it, and what is past the
		// cap is not said: kept under it by what one round has.
		most := (shape.GroupCap - 1) / max(series, 1)
		keepNewest(int(min(max(most, 1), math.MaxInt32)), execution.ReaskNearGroupCap)
	}
	for len(read.rounds)-len(why) > 1 && read.crossesSwitchover(ctx, read.rounds[len(why):], primary) {
		why = append(why, execution.ReaskSaltSwitchover)
	}
	return why
}

// leaveUnanswered leaves out the queries the storage did not answer the round
// asking itself, each unanswered for what its own was: refused as it was, one
// may still be answered from its settled points, as the round's own.
func (read *missedReading) leaveUnanswered(ctx context.Context) {
	if len(read.request.Unanswered) == 0 {
		return
	}
	own, outcome := read.source.planMissedRound(ctx, read.request.Contract)
	if outcome != "" {
		return
	}
	unanswered := map[missedQueryKey]execution.PhysicalQueryCompletion{}
	for _, query := range own.queries {
		for _, completion := range read.request.Unanswered {
			if completion.PhysicalQuery == query.Spec.Digest && !queryRange(query).Primary {
				unanswered[missedQueryKeyOf(query, own.at)] = completion
			}
		}
	}
	for _, round := range read.rounds {
		for _, query := range round.queries {
			if own, found := unanswered[missedQueryKeyOf(query, round.at)]; found {
				read.leave(round, query, execution.MissedInputOwnUnanswered)
				completion := execution.ProviderCompletion{PhysicalQuery: query.Spec.Digest, Completeness: execution.CompletenessUnavailable,
					DataState: execution.DataStateUnknown, RouteFacts: own.RouteFacts}
				completion.RouteFacts.HistoryStore = nil
				round.shares[query.Spec.Digest] = &missedShare{completed: true, completion: completion, unanswered: completion}
			}
		}
	}
}

func (read *missedReading) leave(round *missedRound, query PlannedQuery, why string) {
	round.notAsked[query.Spec.Digest] = true
	if read.facts.LeftOut == "" {
		read.facts.LeftOut = why
	}
}

// leaveLate leaves the queries that would not be back in time out of the
// rounds they would not be for, from the oldest: the primary's rounds are
// known by then, and wait for no other input past what judging them takes.
func (read *missedReading) leaveLate() {
	now, limit := read.source.now(), read.limit(len(read.rounds))
	for _, query := range read.combined() {
		if query.primary {
			continue
		}
		for oldest := range query.rounds {
			if !now.Add(query.taking(read.request.AnsweredMillis, query.rounds[oldest].at)).After(limit) {
				break
			}
			read.leave(query.rounds[oldest], query.specs[oldest], execution.MissedInputNoTime)
		}
	}
}

// planMissedRound is a round as it planned itself when it ran, or why it is
// not one to ask for.
func (source *Source) planMissedRound(ctx context.Context, contractRef execution.FrozenExecutionContractRef) (*missedRound, execution.ReaskOutcome) {
	frozen, err := source.plans.ResolveFrozenPlan(ctx, contractRef)
	if err != nil {
		return nil, execution.ReaskPlanFailed
	}
	frozen.Skips = source.planSkips(ctx, contractRef, frozen, false)
	prepared, err := prepare(contractRef, frozen, source.config.MinReadyDelay, false, source.config.LiveReserve)
	if err != nil {
		return nil, execution.ReaskPlanFailed
	}
	round := &missedRound{at: contractRef.Slot.EvaluationTime, contract: contractRef, frozen: frozen,
		shares: map[execution.PhysicalQueryDigest]*missedShare{}, notAsked: map[execution.PhysicalQueryDigest]bool{}}
	primary, salted := false, false
	for _, query := range prepared.Queries {
		for _, reason := range query.SkipReasons {
			salted = salted || execution.SkippedForSaltSwitchover(reason)
		}
		if len(query.Requirements) == 0 {
			continue
		}
		if query.Spec.PlanFacts.Provider == execution.ProviderRealtime {
			// Read from the period it was pushed in, and there once.
			return nil, execution.ReaskNotTransient
		}
		if execution.ReadsQueryTime(query.Spec.PlanFacts) {
			return nil, execution.ReaskReadsQueryTime
		}
		primary = primary || queryRange(query).Primary
		round.queries = append(round.queries, query)
	}
	switch {
	case primary:
		return round, ""
	case salted:
		return nil, execution.ReaskSaltSwitchover
	}
	return nil, execution.ReaskNotTransient
}

// combined is the rounds' queries, each once, the primary first.
func (read *missedReading) combined() []*missedQuery {
	var queries []*missedQuery
	byKey := map[missedQueryKey]*missedQuery{}
	for _, round := range read.rounds {
		for _, query := range round.queries {
			if round.notAsked[query.Spec.Digest] {
				continue
			}
			key := missedQueryKeyOf(query, round.at)
			same := byKey[key]
			if same == nil {
				same = &missedQuery{primary: queryRange(query).Primary}
				byKey[key] = same
				queries = append(queries, same)
			}
			same.rounds, same.specs = append(same.rounds, round), append(same.specs, query)
		}
	}
	slices.SortStableFunc(queries, func(one, other *missedQuery) int {
		switch {
		case one.primary == other.primary:
			return 0
		case one.primary:
			return -1
		}
		return 1
	})
	return queries
}

// shape is how asking for the rounds together changes the answers of their
// primary, or of their other inputs - the lowest cap of them - and false when
// one of them cannot be.
func (read *missedReading) shape(primary bool) (execution.EarlierShape, bool) {
	together := execution.EarlierShape{}
	for _, query := range read.combined() {
		if query.primary != primary {
			continue
		}
		shape, may := query.shape()
		if !may {
			return execution.EarlierShape{}, len(read.rounds) == 1
		}
		if shape.GroupCap > 0 && (together.GroupCap == 0 || shape.GroupCap < together.GroupCap) {
			together.GroupCap = shape.GroupCap
		}
	}
	return together, true
}

// shape is the query's (execution.ShapeAskedFromEarlier), false too when a
// round's range starts a part of a step from another's.
func (query *missedQuery) shape() (execution.EarlierShape, bool) {
	last := query.specs[len(query.specs)-1].Spec
	shape, may := execution.ShapeAskedFromEarlier(last.PlanFacts)
	if !may {
		return execution.EarlierShape{}, false
	}
	step := last.PlanFacts.RequestStepMillis()
	for _, earlier := range query.specs[:len(query.specs)-1] {
		if back := (last.ProviderRange.Start - earlier.Spec.ProviderRange.Start) * 1000; step <= 0 || back%step != 0 {
			return execution.EarlierShape{}, false
		}
	}
	return shape, true
}

// keepNewest gives up the oldest rounds past the newest most, for outcome.
func (read *missedReading) keepNewest(most int, outcome execution.ReaskOutcome) {
	for len(read.rounds) > max(most, 0) {
		read.outcomes[read.rounds[0].index] = outcome
		read.rounds = read.rounds[1:]
	}
}

// crossesSwitchover is whether a read of the primary, or of the other inputs,
// from the first of rounds' range to the last one's skips a Plan the last
// round alone does not: a table's salt switchover lies between them.
func (read *missedReading) crossesSwitchover(ctx context.Context, rounds []*missedRound, primary bool) bool {
	first, last := rounds[0], rounds[len(rounds)-1]
	whole := last.frozen
	whole.Requirements = nil
	for _, requirement := range last.frozen.Requirements {
		if (requirement.Role == execution.InputRolePrimary) == primary {
			requirement.ProviderLeadSeconds += int64(last.at - first.at)
			whole.Requirements = append(whole.Requirements, requirement)
		}
	}
	for plan := range read.source.planSkips(ctx, last.contract, whole, false) {
		if _, own := last.frozen.Skips[plan]; !own {
			return true
		}
	}
	return false
}

// taking is how long asking for the primary of the newest rounds takes: a
// round is given up for no other input's time (leaveLate).
func (read *missedReading) taking(rounds int) time.Duration {
	longest, oldest := time.Duration(0), read.rounds[len(read.rounds)-rounds].at
	for _, query := range read.combined() {
		if query.primary {
			longest = max(longest, query.taking(read.request.PrimaryMillis, oldest))
		}
	}
	return longest
}

// taking is how long the query takes for its rounds from oldest on: what the
// round answered just took for its own range, by how much longer theirs is
// together.
func (query *missedQuery) taking(ownMillis uint64, oldest execution.EvaluationTime) time.Duration {
	last := query.specs[len(query.specs)-1].Spec.ProviderRange
	start := last.Start
	for index, spec := range query.specs {
		if query.rounds[index].at >= oldest {
			start = min(start, spec.Spec.ProviderRange.Start)
		}
	}
	longer := 1.0
	if own := last.End - last.Start; own > 0 {
		longer = max(longer, float64(last.End-start)/float64(own))
	}
	return time.Duration(float64(ownMillis)*longer) * time.Millisecond
}

// limit is when a read of so many rounds is to be back by: each still to be
// judged after it, the read ended there back by then, and no longer than
// MissedReadMost.
func (read *missedReading) limit(rounds int) time.Time {
	limit := read.request.Until.Add(-time.Duration(rounds)*read.request.RoundTime - execution.MissedReadReturn)
	if most := read.started.Add(execution.MissedReadMost); most.Before(limit) {
		return most
	}
	return limit
}

// fitting is how many of the newest rounds can be asked for and judged in the
// time left.
func (read *missedReading) fitting() int {
	now := read.source.now()
	for rounds := len(read.rounds); rounds > 0; rounds-- {
		if limit := read.limit(rounds); limit.After(now) && !now.Add(read.taking(rounds)).After(limit) {
			return rounds
		}
	}
	return 0
}

// ask sends the rounds' queries and keeps what they are answered with.
func (read *missedReading) ask(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The first permit is waited for until not one round would fit any more;
	// what the wait cost is given up from the oldest.
	release, err := read.permit(ctx, read.limit(1).Add(-read.taking(1)))
	if err != nil {
		read.keepNewest(0, execution.ReaskBusy)
		return
	}
	if read.keepNewest(read.fitting(), execution.ReaskBusy); len(read.rounds) == 0 {
		release()
		return
	}
	read.leaveLate()
	limit := read.limit(len(read.rounds))
	var running sync.WaitGroup
	for index, query := range read.combined() {
		if index > 0 {
			if release, err = read.permit(ctx, limit.Add(-query.taking(read.ownMillis(query), query.rounds[0].at))); err != nil {
				if query.primary {
					read.drop(read.rounds, execution.ReaskBusy)
					cancel()
				} else if read.facts.LeftOut == "" {
					read.facts.LeftOut = execution.MissedInputBusy
				}
				break
			}
		}
		running.Add(1)
		if query.primary {
			read.primaries.Add(1)
		}
		// This query's own permit: release is the next one's by the time the
		// query is sent.
		go func(release func()) {
			defer running.Done()
			if query.primary {
				defer read.primaries.Done()
			}
			defer release()
			read.send(ctx, query, limit)
		}(release)
	}
	running.Wait()
}

func (read *missedReading) permit(ctx context.Context, until time.Time) (func(), error) {
	if read.source.config.MissedReadPermit == nil {
		return func() {}, nil
	}
	asked := read.source.now()
	release, err := read.source.config.MissedReadPermit(ctx, until)
	read.facts.Waited += read.source.now().Sub(asked)
	return release, err
}

// ownMillis is how long the round answered just took for its own query, or for
// the slowest of them where query is not the primary.
func (read *missedReading) ownMillis(query *missedQuery) uint64 {
	if query.primary {
		return read.request.PrimaryMillis
	}
	return read.request.AnsweredMillis
}

// attempt is the query sent for its rounds, and what takes its answer.
func (read *missedReading) attempt(query *missedQuery, limit time.Time) (execution.QueryAttempt, *missedSink) {
	sink := &missedSink{read: read, rounds: query.rounds, primary: query.primary}
	read.mu.Lock()
	defer read.mu.Unlock()
	read.facts.Queries++
	for index, round := range query.rounds {
		share := &missedShare{}
		if before := round.shares[query.specs[index].Spec.Digest]; before != nil {
			read.give(before.bytes)
		}
		round.shares[query.specs[index].Spec.Digest] = share
		sink.shares = append(sink.shares, share)
	}
	last := query.specs[len(query.specs)-1]
	attempt := execution.QueryAttempt{Spec: last.Spec, Slot: query.rounds[len(query.rounds)-1].contract.Slot,
		Operation: execution.OperationNormal, AttemptNo: read.request.AttemptNo, DeadlineUnixMilli: limit.UnixMilli(),
		BudgetStartUnixMilli: read.started.UnixMilli(), Strategies: queryStrategies(last), Slice: read.request.Slice}
	if len(query.specs) > 1 {
		shape, _ := query.shape()
		attempt.Earlier = &execution.EarlierReads{Shape: shape}
		for _, earlier := range query.specs[:len(query.specs)-1] {
			attempt.Earlier.Reads = append(attempt.Earlier.Reads, earlier.Spec)
		}
	}
	return attempt, sink
}

// send asks query for its rounds. Refused for the samples it reads, over a
// longer range than the round answered just asked for, it is asked again for
// half as many of them, the newest, until it is answered or refused for one: of
// the ten rounds there are at most, four times in all. The permit it was sent
// with is its for all of them: the queries beside a primary hold theirs until
// the primary has its answer, and it would wait for one of those.
func (read *missedReading) send(ctx context.Context, query *missedQuery, limit time.Time) {
	for query != nil {
		attempt, sink := read.attempt(query, limit)
		if !read.sendOnce(ctx, attempt, sink) {
			return
		}
		query = read.fewer(query, limit)
	}
}

// fewer is query for the newest half of the rounds it was refused for, or for
// fewer where there is no time for as many; nil for none. Those before them are
// given up where it is their primary, and are without it where it is not.
func (read *missedReading) fewer(query *missedQuery, limit time.Time) *missedQuery {
	left := len(query.rounds) - len(query.rounds)/2
	for now := read.source.now(); left < len(query.rounds); left++ {
		if !now.Add(query.taking(read.ownMillis(query), query.rounds[left].at)).After(limit) {
			break
		}
	}
	if query.primary {
		read.drop(query.rounds[:left], execution.ReaskAskFailed)
		read.mu.Lock()
		read.facts.AtMost = max(len(query.rounds)/2, 1)
		read.mu.Unlock()
	}
	if left == len(query.rounds) {
		return nil
	}
	return &missedQuery{primary: query.primary, rounds: query.rounds[left:], specs: query.specs[left:]}
}

// sendOnce sends attempt and keeps what it is answered with, and is whether it
// was refused for the samples it reads.
func (read *missedReading) sendOnce(ctx context.Context, attempt execution.QueryAttempt, sink *missedSink) bool {
	completion, err := execution.ProviderCompletion{}, attempt.Validate()
	if err == nil {
		completion, err = read.source.executeWithPermit(ctx, attempt, sink, missedPermit{})
	}
	if err == nil && !trustedProviderCompletion(attempt.Spec.Digest, completion) {
		err = errors.New("alarmd access: provider returned an untrusted completion of a missed round")
	}
	read.mu.Lock()
	defer read.mu.Unlock()
	if err == nil {
		sink.shares[len(sink.shares)-1].complete(completion)
		if completion.Completeness == execution.CompletenessUnavailable {
			for _, share := range sink.shares {
				share.unanswered = completion
			}
		}
	}
	read.facts.Took = max(read.facts.Took, time.Duration(completion.Stats.QueryMillis)*time.Millisecond)
	for index := len(completion.RouteFacts.Attempts) - 1; index >= 0 && read.facts.TraceID == ""; index-- {
		if facts := completion.RouteFacts.Attempts[index].Request; facts != nil {
			read.facts.TraceID = facts.TraceID
		}
	}
	failure := queryFailureOf(completion, err)
	if failure != "" && read.facts.Failure == "" && !errors.Is(err, errMissedNoRoom) && !errors.Is(err, context.Canceled) {
		read.facts.Failure = failure
	}
	return failure == QueryFailureSampleLimit
}

// missedPermit is a missed read's permit as a query's: no recovery's, and let
// go once the query is not sent again (missedReading.ask).
type missedPermit struct{}

func (missedPermit) RecoveryPermit() *execution.RecoveryPermit { return nil }

func (missedPermit) Release() {}

// drop gives up rounds not given up yet.
func (read *missedReading) drop(rounds []*missedRound, outcome execution.ReaskOutcome) {
	read.mu.Lock()
	defer read.mu.Unlock()
	for _, round := range rounds {
		if round.dropped == "" {
			read.dropLocked(round, outcome)
		}
	}
}

func (read *missedReading) dropLocked(round *missedRound, outcome execution.ReaskOutcome) {
	round.dropped = outcome
	for _, share := range round.shares {
		read.give(share.bytes)
		share.settled.Release()
		share.batches, share.bytes, share.settled = nil, 0, nil
	}
}

func (read *missedReading) give(bytes uint64) {
	if bytes == 0 {
		return
	}
	read.held -= bytes
	if read.request.Room != nil {
		read.request.Room.Give(bytes)
	}
}

// errMissedNoRoom ends a read whose every round was given up for the memory.
var errMissedNoRoom = errors.New("alarmd access: no room for a missed round's answer")

// takeLocked takes bytes of the room for the query's answer, giving up the
// oldest rounds for its primary's, and for another input's the answers beside
// the primary's of the oldest: a round is given up for no other input's room.
func (sink *missedSink) takeLocked(bytes uint64) error {
	read := sink.read
	for read.request.Room != nil && !read.request.Room.Take(bytes) {
		oldest := slices.IndexFunc(read.rounds, sink.wants)
		if oldest < 0 {
			return errMissedNoRoom
		}
		if sink.primary {
			read.dropLocked(read.rounds[oldest], execution.ReaskNoRoom)
		} else {
			read.leaveAloneLocked(read.rounds[oldest])
		}
	}
	read.held += bytes
	return nil
}

// leaveAloneLocked gives up what is kept of a round beside its primary's
// answer, for the room.
func (read *missedReading) leaveAloneLocked(round *missedRound) {
	round.alone = true
	if read.facts.LeftOut == "" {
		read.facts.LeftOut = execution.MissedInputNoRoom
	}
	for _, query := range round.queries {
		if share := round.shares[query.Spec.Digest]; share != nil && !queryRange(query).Primary {
			read.give(share.bytes)
			share.batches, share.bytes = nil, 0
		}
	}
}

// missedShare is a round's share of one query's answer.
type missedShare struct {
	batches    []execution.ProviderSeriesBatch
	bytes      uint64
	completion execution.ProviderCompletion
	completed  bool
	// unanswered is the completion of the query sent for the round when it
	// was not answered: the query's, for each of the rounds it was sent for.
	unanswered execution.ProviderCompletion
	// settled is the settled points of a history the storage refused, held for
	// the round's supplement; nil without them.
	settled *historystore.Held
}

func (share *missedShare) complete(completion execution.ProviderCompletion) {
	share.completion, share.completed = completion, true
}

// missedSink takes the answer of a query sent for rounds: the last one's own,
// and each earlier one's share.
type missedSink struct {
	read    *missedReading
	primary bool
	rounds  []*missedRound
	shares  []*missedShare
}

// wants is whether the query's answer is still kept for round.
func (sink *missedSink) wants(round *missedRound) bool {
	return round.dropped == "" && (sink.primary || !round.alone)
}

// lock is the read's, for the query's answer to take room: the primary's at
// once, another's in what the primary's left.
func (sink *missedSink) lock() {
	if !sink.primary {
		sink.read.primaries.Wait()
	}
	sink.read.mu.Lock()
}

var (
	_ execution.EarlierSinks          = (*missedSink)(nil)
	_ execution.RetainedBytesReserver = (*missedSink)(nil)
	_ execution.RetainedBytesReserver = missedLeftover{}
)

func (sink *missedSink) ConsumeProviderSeries(_ context.Context, batch execution.ProviderSeriesBatch) error {
	return sink.keep(len(sink.rounds)-1, batch)
}

func (sink *missedSink) EarlierSink(round int) execution.EarlierSink {
	return missedEarlierSink{sink: sink, round: round}
}

func (sink *missedSink) keep(round int, batch execution.ProviderSeriesBatch) error {
	sink.lock()
	defer sink.read.mu.Unlock()
	if !sink.wants(sink.rounds[round]) || batch.Dataset == nil {
		return sink.wantedLocked()
	}
	bytes := batch.Dataset.RetainedBytes()
	if err := sink.takeLocked(bytes); err != nil {
		return err
	}
	if !sink.wants(sink.rounds[round]) {
		// Given up to make the room this batch of its own took.
		sink.read.give(bytes)
		return sink.wantedLocked()
	}
	share := sink.shares[round]
	share.batches, share.bytes = append(share.batches, batch), share.bytes+bytes
	return nil
}

// wantedLocked ends the query once none of its rounds is wanted.
func (sink *missedSink) wantedLocked() error {
	if slices.ContainsFunc(sink.rounds, sink.wants) {
		return nil
	}
	return errMissedNoRoom
}

func (sink *missedSink) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	sink.lock()
	defer sink.read.mu.Unlock()
	return sink.takeLocked(bytes)
}

func (sink *missedSink) ReleaseRetainedBytes(bytes uint64) {
	sink.read.mu.Lock()
	defer sink.read.mu.Unlock()
	sink.read.give(bytes)
}

type missedEarlierSink struct {
	sink  *missedSink
	round int
}

func (earlier missedEarlierSink) BeginEarlier() {
	read := earlier.sink.read
	read.mu.Lock()
	defer read.mu.Unlock()
	share := earlier.sink.shares[earlier.round]
	read.give(share.bytes)
	*share = missedShare{}
}

func (earlier missedEarlierSink) ConsumeProviderSeries(_ context.Context, batch execution.ProviderSeriesBatch) error {
	return earlier.sink.keep(earlier.round, batch)
}

func (earlier missedEarlierSink) CompleteEarlier(completion execution.ProviderCompletion) {
	earlier.sink.read.mu.Lock()
	defer earlier.sink.read.mu.Unlock()
	earlier.sink.shares[earlier.round].complete(completion)
}

// answerFromHistory finds the settled points of the rounds' comparisons whose
// history the storage refused, for each round's supplement to hand on
// (Source.handSettled), as the round's own read would have. They are held as
// they are kept, a part of what they are built, in the room the rounds' own
// answers left, and give no round up for it. The newest round's first, and
// none past the time the read is to be back by.
func (read *missedReading) answerFromHistory(ctx context.Context) {
	left := 0
	for _, round := range read.rounds {
		if round.dropped == "" {
			left++
		}
	}
	within := read.limit(left).Sub(read.source.now())
	if left == 0 || within <= 0 || read.source.config.History == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for _, round := range slices.Backward(read.rounds) {
		asked := historyAskedBy(ctx, read.request.Contract.Slot, !read.request.Slice.IsZero(), round.queries)
		for _, query := range round.queries {
			share := round.shares[query.Spec.Digest]
			if round.dropped != "" || share == nil || queryRange(query).Primary || ctx.Err() != nil {
				continue
			}
			share.settled = read.source.settledHistory(ctx, round.contract.Slot, asked, query, share.unanswered,
				missedLeftover{room: read.request.Room})
		}
	}
}

// missedLeftover is the room the rounds' answers left: what is asked of it
// and does not fit is done without.
type missedLeftover struct{ room execution.MissedReadRoom }

func (left missedLeftover) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if left.room != nil && !left.room.Take(bytes) {
		return errMissedNoRoom
	}
	return nil
}

func (left missedLeftover) ReleaseRetainedBytes(bytes uint64) {
	if left.room != nil {
		left.room.Give(bytes)
	}
}

// ownRef names a completion of a round's query this read made itself.
func (read *missedReading) ownRef(digest execution.PhysicalQueryDigest) execution.ProviderResultRef {
	return execution.ProviderResultRef(fmt.Sprintf("%s:missed:%d", digest, read.request.AttemptNo))
}

// result is what became of each round. One is read when its primary was
// answered, whole or in part; another input of its that was not answered whole
// is unavailable to it, as it is to a round whose own read of it failed.
func (read *missedReading) result() execution.MissedRead {
	read.mu.Lock()
	defer read.mu.Unlock()
	facts := read.facts
	facts.Rounds = make([]execution.MissedRoundRead, len(read.outcomes))
	for index, outcome := range read.outcomes {
		facts.Rounds[index].Outcome = outcome
	}
	for _, round := range read.rounds {
		outcome := round.dropped
		for _, query := range round.queries {
			share := round.shares[query.Spec.Digest]
			primary := queryRange(query).Primary
			switch {
			case outcome != "":
			case share != nil && share.completed && share.completion.Completeness == execution.CompletenessFull && (primary || !round.alone):
			case !primary:
				read.unansweredLocked(round, query.Spec.Digest)
			case share == nil || !share.completed || share.completion.Completeness == execution.CompletenessUnavailable:
				outcome = execution.ReaskAskFailed
			}
		}
		if outcome != "" {
			if round.dropped == "" {
				read.dropLocked(round, outcome)
			}
			facts.Rounds[round.index].Outcome = outcome
			continue
		}
		facts.Rounds[round.index] = execution.MissedRoundRead{Read: &missedRead{reading: read, round: round}, Release: func() {
			read.mu.Lock()
			defer read.mu.Unlock()
			read.dropLocked(round, execution.ReaskReasked)
		}}
	}
	return facts
}

// unansweredLocked makes a query of the round's one that was not answered:
// nothing of it is kept, and it completes so.
func (read *missedReading) unansweredLocked(round *missedRound, digest execution.PhysicalQueryDigest) {
	completion := execution.ProviderCompletion{Ref: read.ownRef(digest),
		PhysicalQuery: digest, Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown}
	var settled *historystore.Held
	if share := round.shares[digest]; share != nil {
		settled = share.settled
		read.give(share.bytes)
		if share.completed && share.completion.Completeness == execution.CompletenessUnavailable {
			// Why: its attempts.
			completion.RouteFacts = share.completion.RouteFacts
		}
	}
	round.shares[digest] = &missedShare{completion: completion, completed: true, settled: settled}
}

// missedRead is a missed round's kept read (execution.KeptRead).
type missedRead struct {
	reading *missedReading
	round   *missedRound
}

func (read *missedRead) Keeps(digest execution.PhysicalQueryDigest) bool {
	return read.round.shares[digest] != nil
}

// takeSettled is the settled points held for a query's refused history, the
// caller's to give back; nil without them.
func (read *missedRead) takeSettled(digest execution.PhysicalQueryDigest) *historystore.Held {
	share := read.round.shares[digest]
	if share == nil {
		return nil
	}
	settled := share.settled
	share.settled = nil
	return settled
}

// Replay delivers a query's kept series. The room a series takes is given
// back as it is handed on, for the supplement takes its own.
func (read *missedRead) Replay(ctx context.Context, spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	share := read.round.shares[spec.Digest]
	if share == nil {
		return execution.ProviderCompletion{}, fmt.Errorf("alarmd access: a missed round's read does not hold query %s", spec.Digest)
	}
	for len(share.batches) > 0 {
		batch := share.batches[0]
		share.batches[0] = execution.ProviderSeriesBatch{}
		share.batches = share.batches[1:]
		bytes := min(batch.Dataset.RetainedBytes(), share.bytes)
		share.bytes -= bytes
		read.reading.mu.Lock()
		read.reading.give(bytes)
		read.reading.mu.Unlock()
		if err := sink.ConsumeProviderSeries(ctx, batch); err != nil {
			return execution.ProviderCompletion{}, err
		}
	}
	return share.completion, nil
}
