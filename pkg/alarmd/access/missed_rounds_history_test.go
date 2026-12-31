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
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// lateHistory answers every query at once but the one of revision, which runs
// to its deadline and over it by late: a storage that times out.
type lateHistory struct {
	missedProvider
	revision execution.QueryRevision
	late     time.Duration
	now      func() time.Time
	// before runs before a query is answered; nil runs nothing.
	before func(execution.QueryRevision)
}

func (provider *lateHistory) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	if provider.before != nil {
		provider.before(attempt.Spec.PlanFacts.QueryRevision)
	}
	if attempt.Spec.PlanFacts.QueryRevision != provider.revision {
		return provider.missedProvider.Execute(ctx, attempt, sink)
	}
	provider.mu.Lock()
	provider.asked = append(provider.asked, attempt)
	provider.mu.Unlock()
	time.Sleep(time.UnixMilli(attempt.DeadlineUnixMilli).Sub(provider.now()) + provider.late) // fixed-wait: the storage answers past the deadline it is given
	return execution.ProviderCompletion{Ref: "provider-result", PhysicalQuery: attempt.Spec.Digest,
		Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown,
		RouteFacts: execution.ProviderRouteFacts{ProviderRouteRef: attempt.Spec.PlanFacts.ProviderRouteRef,
			Attempts: []execution.RouteAttemptFact{{AttemptNo: 1, Endpoint: "uq", Result: execution.RouteAttemptFailed, ReasonCode: contract.ReasonQueryTimeout}}}}, nil
}

// historyRounds is a Query Group that compares with yesterday, its five
// missed rounds and the round after them, asked at start on a clock that
// runs.
type historyRounds struct {
	source    *Source
	provider  *lateHistory
	contract  func(round int) execution.FrozenExecutionContractRef
	primary   execution.QueryRevision
	yesterday execution.QueryRevision
	clock     func() time.Time
	start     time.Time
}

func newHistoryRounds(t *testing.T, late time.Duration) *historyRounds {
	t.Helper()
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	return newHistoryRoundsOf(t, late, contractRef, frozen)
}

// newHistoryRoundsOf is historyRounds of a plan whose second input is
// yesterday.
func newHistoryRoundsOf(t *testing.T, late time.Duration, contractRef execution.FrozenExecutionContractRef, frozen FrozenPlan) *historyRounds {
	t.Helper()
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	base := contractRef.Slot.EvaluationTime
	plans := roundlyFrozenPlan{plan: frozen, base: base}
	began, start := time.Now(), time.Unix(int64(base)+5*60+20, 0)
	rounds := &historyRounds{start: start, clock: func() time.Time { return start.Add(time.Since(began)) },
		primary:   frozen.QueryFacts[frozen.Requirements[0].LogicalQueryRef].QueryRevision,
		yesterday: frozen.QueryFacts[frozen.Requirements[1].LogicalQueryRef].QueryRevision,
		contract: func(round int) execution.FrozenExecutionContractRef {
			ref := contractRef
			ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
			plan, _ := plans.ResolveFrozenPlan(context.Background(), ref)
			return bindFrozenDueDigest(t, ref, plan)
		}}
	rounds.provider = &lateHistory{revision: rounds.yesterday, late: late, now: rounds.clock}
	source, err := NewSource(plans, rounds.provider, &recordingQueryPermits{},
		Config{MinReadyDelay: time.Second, MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	source.now = rounds.clock
	rounds.source = source
	return rounds
}

func (rounds *historyRounds) request(until, roundTime time.Duration) execution.MissedReadRequest {
	request := execution.MissedReadRequest{Contract: rounds.contract(5), AttemptNo: 1, PrimaryMillis: 10, PrimarySeries: 1, AnsweredMillis: 10, AnsweredSeries: 1,
		Until: rounds.start.Add(until), RoundTime: roundTime, Room: &testMissedRoom{left: 1 << 40}}
	for round := 0; round < 5; round++ {
		request.Rounds = append(request.Rounds, rounds.contract(round))
	}
	return request
}

// supplementOf is how yesterday's query is answered to the missed round's
// supplement.
func (rounds *historyRounds) supplementOf(t *testing.T, got execution.MissedRead, round int) execution.PhysicalQueryCompletion {
	t.Helper()
	completion, err := rounds.source.Execute(execution.WithKeptRead(context.Background(), got.Rounds[round].Read), execution.QueryExecutionRequest{
		Contract: rounds.contract(round), Operation: execution.OperationSupplement, AttemptNo: 1}, &recordingConsumer{})
	if err != nil {
		t.Fatalf("round %d: its supplement: %v", round, err)
	}
	for _, query := range completion.PhysicalQueries {
		if query.QueryRevision == rounds.yesterday && query.Range != nil && !query.Range.Primary {
			return query
		}
	}
	t.Fatalf("round %d's supplement is not told of yesterday: %+v", round, completion.PhysicalQueries)
	return execution.PhysicalQueryCompletion{}
}

// readWithout is how many of the rounds were read, each without yesterday.
func (rounds *historyRounds) readWithout(t *testing.T, got execution.MissedRead) int {
	t.Helper()
	read := 0
	for index, round := range got.Rounds {
		if round.Outcome != "" {
			t.Logf("round %d: %s", index, round.Outcome)
			continue
		}
		read++
		if yesterday := rounds.supplementOf(t, got, index); yesterday.Completeness != execution.CompletenessUnavailable {
			t.Errorf("round %d has yesterday %s, want it unavailable", index, yesterday.Completeness)
		}
	}
	return read
}

// wantAllWithYesterday checks that every round was read, the latest with of
// them with yesterday and the others without it, for why.
func (rounds *historyRounds) wantAllWithYesterday(t *testing.T, got execution.MissedRead, with int, why string) {
	t.Helper()
	for index, round := range got.Rounds {
		if round.Outcome != "" {
			t.Errorf("round %d is given up: %s", index, round.Outcome)
			continue
		}
		want := execution.CompletenessFull
		if index < len(got.Rounds)-with {
			want = execution.CompletenessUnavailable
		}
		if yesterday := rounds.supplementOf(t, got, index); yesterday.Completeness != want {
			t.Errorf("round %d has yesterday %s, want %s", index, yesterday.Completeness, want)
		}
	}
	if got.LeftOut != why {
		t.Errorf("yesterday is left out for %q, want %q", got.LeftOut, why)
	}
}

// Yesterday's query runs to its deadline, and comes back a little after it.
// The rounds were answered by their primary: every one of them can still be
// judged when it does, each taking what rounds take here, however short.
func TestAHistoryThatTimesOutLeavesTheTimeToJudgeEveryRound(t *testing.T) {
	for _, roundTime := range []time.Duration{time.Millisecond, 100 * time.Millisecond} {
		const until = 2 * time.Second
		rounds := newHistoryRounds(t, 200*time.Millisecond)
		got := rounds.source.ReadMissedRounds(context.Background(), rounds.request(until, roundTime))
		back := rounds.clock()
		if read := rounds.readWithout(t, got); read != 5 {
			t.Errorf("a round takes %s: %d of 5 rounds read, their primary answered", roundTime, read)
		}
		if judged := back.Add(5 * roundTime); judged.After(rounds.start.Add(until)) {
			t.Errorf("a round takes %s: the read is back at %s and five rounds are judged by %s, want by %s", roundTime,
				back.Sub(rounds.start), judged.Sub(rounds.start), until)
		}
		if asked := len(rounds.provider.asked); asked != 2 || got.LeftOut != "" {
			t.Errorf("a round takes %s: %d queries asked, left out for %q, want both", roundTime, asked, got.LeftOut)
		}
	}
}

// The missed rounds' primary fails, or runs to its deadline and over it, with
// yesterday long answered: what waits for the primary waits no longer than it.
// No round is read, each is given up for the read that failed, in the time the
// round asking has for them, and what was held for them is given back.
func TestMissedRoundsTheirPrimaryDoesNotAnswerAreGivenUpInTime(t *testing.T) {
	const until, roundTime, all = 2 * time.Second, 100 * time.Millisecond, uint64(1) << 40
	for _, tc := range []struct {
		name string
		late bool
		// within is how long the read may take.
		within time.Duration
	}{{"it fails", false, time.Second}, {"it does not come back", true, until}} {
		t.Run(tc.name, func(t *testing.T) {
			rounds := newHistoryRounds(t, 200*time.Millisecond)
			yesterday := make(chan struct{})
			rounds.provider.before = func(revision execution.QueryRevision) {
				if revision == rounds.yesterday {
					close(yesterday)
					return
				}
				select {
				case <-yesterday:
					time.Sleep(50 * time.Millisecond) // fixed-wait: yesterday is to be answered, and waiting, by when the primary fails
				case <-time.After(5 * time.Second): // fixed-wait: how long a yesterday nobody asks for is waited for
					t.Error("yesterday was not asked for beside the primary")
				}
			}
			rounds.provider.revision = rounds.primary
			if !tc.late {
				rounds.provider.revision = "none is late"
				rounds.provider.answers = map[execution.QueryRevision]missedAnswer{rounds.primary: {err: errors.New("connection reset")}}
			}
			var taken, given atomic.Int64
			rounds.source.config.MissedReadPermit = func(context.Context, time.Time) (func(), error) {
				taken.Add(1)
				return func() { given.Add(1) }, nil
			}
			request := rounds.request(until, roundTime)
			room := &testMissedRoom{left: all}
			request.Room = room
			got := rounds.source.ReadMissedRounds(context.Background(), request)
			if took := rounds.clock().Sub(rounds.start); took > tc.within {
				t.Errorf("the round waited %s for its missed ones, want %s at most", took, tc.within)
			}
			for index, round := range got.Rounds {
				if round.Outcome != execution.ReaskAskFailed || round.Release != nil {
					t.Errorf("round %d is %q, want it given up for the read that failed, and nothing held for it", index, round.Outcome)
				}
			}
			if room.left != all || taken.Load() != 2 || given.Load() != 2 {
				t.Errorf("%d bytes not given back, %d permits taken and %d given back, want both of two", all-room.left, taken.Load(), given.Load())
			}
		})
	}
}

// The round asking had no answer to its own query of yesterday. Its missed
// rounds' is not asked for, and they are not waited for: they are judged
// without it at once, unavailable to them for what the round's own was.
func TestAHistoryTheRoundItselfWasNotAnsweredIsNotAskedFor(t *testing.T) {
	rounds := newHistoryRounds(t, 0)
	// Its own read, as it is sent: yesterday runs to the deadline.
	rounds.provider.now = func() time.Time { return time.UnixMilli(1 << 52) }
	own, err := rounds.source.Execute(context.Background(), execution.QueryExecutionRequest{Contract: rounds.contract(5),
		Operation: execution.OperationNormal, AttemptNo: 1}, &recordingConsumer{})
	if err != nil {
		t.Fatal(err)
	}
	request := rounds.request(time.Minute, time.Second)
	for _, query := range own.PhysicalQueries {
		if query.Completeness == execution.CompletenessUnavailable {
			request.Unanswered = append(request.Unanswered, query)
		}
	}
	if len(request.Unanswered) != 1 || request.Unanswered[0].QueryRevision != rounds.yesterday {
		t.Fatalf("the round's own unanswered queries %+v, want yesterday's: the case tests nothing", request.Unanswered)
	}
	rounds.provider.asked, rounds.provider.now = nil, rounds.clock
	began := rounds.clock()
	got := rounds.source.ReadMissedRounds(context.Background(), request)
	if took := rounds.clock().Sub(began); took > 5*time.Second {
		t.Errorf("the round waited %s for a query it was not answered itself", took)
	}
	if read := rounds.readWithout(t, got); read != 5 || got.LeftOut != execution.MissedInputOwnUnanswered || got.Queries != 1 {
		t.Errorf("%d of 5 rounds read in %d queries, left out for %q", read, got.Queries, got.LeftOut)
	}
	for _, attempt := range rounds.provider.asked {
		if attempt.Spec.PlanFacts.QueryRevision == rounds.yesterday {
			t.Errorf("yesterday was asked for of Slot %d", attempt.Slot.EvaluationTime)
		}
	}
	if attempts := rounds.supplementOf(t, got, 0).RouteFacts.Attempts; len(attempts) != 1 || attempts[0].ReasonCode != contract.ReasonQueryTimeout {
		t.Errorf("yesterday is unavailable to the first round by %+v, want for the time-out of the round's own", attempts)
	}
}

// The round has 30 s to wait, and its own query of yesterday, of a minute,
// took so long that one of a minute for each of the five rounds would not be
// back by then. Its primary took 10 ms, and no round is given up for
// yesterday: it is asked for the rounds it can be back for, the latest, and
// the others are judged without it.
func TestASlowHistoryGivesNoRoundUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		took  uint64
		with  int
		asked string
	}{
		{"back in time for none", 40_000, 0, execution.MissedInputNoTime},
		{"back in time for some", 12_000, 2, execution.MissedInputNoTime},
		{"back in time for all", 1_000, 5, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rounds := newHistoryRounds(t, 0)
			rounds.provider.revision = "none is late"
			request := rounds.request(40*time.Second, time.Second)
			request.AnsweredMillis = tc.took
			got := rounds.source.ReadMissedRounds(context.Background(), request)
			rounds.wantAllWithYesterday(t, got, tc.with, tc.asked)
		})
	}
}

// The primary has its permit and yesterday's query none: it waits for one for
// as long as it could still be back, no longer, and the rounds are judged
// without yesterday.
func TestAHistoryWithNoPermitGivesNoRoundUp(t *testing.T) {
	rounds := newHistoryRounds(t, 0)
	rounds.provider.revision = "none is late"
	var waits []time.Time
	rounds.source.config.MissedReadPermit = func(_ context.Context, until time.Time) (func(), error) {
		if waits = append(waits, until); len(waits) > 1 {
			return nil, context.DeadlineExceeded
		}
		return func() {}, nil
	}
	request := rounds.request(20*time.Second, time.Second)
	request.AnsweredMillis = 2_000
	got := rounds.source.ReadMissedRounds(context.Background(), request)
	if read := rounds.readWithout(t, got); read != 5 || got.LeftOut != execution.MissedInputBusy || got.Queries != 1 {
		t.Errorf("%d of 5 rounds read in %d queries, left out for %q", read, got.Queries, got.LeftOut)
	}
	// 20 s, less a second for each round and one to be back in: 14 s in, less
	// the five minutes asked at two seconds the minute.
	if want := rounds.start.Add(4 * time.Second); len(waits) != 2 || !waits[1].Equal(want) {
		t.Errorf("the permits were waited for until %v, want the second until %v", waits, want)
	}
}

// The rounds' answers may hold so much. What their primary's leave of it is
// yesterday's, for the latest rounds it is enough for, and no round is given
// up for yesterday - whichever of the two is answered first. All of it is
// given back.
func TestAHistoryThatDoesNotFitGivesNoRoundUp(t *testing.T) {
	const enough = uint64(1) << 40
	measured := newHistoryRounds(t, 0)
	measured.provider.revision = "none is late"
	request := measured.request(40*time.Second, time.Second)
	room := request.Room.(*testMissedRoom)
	measured.source.ReadMissedRounds(context.Background(), request)
	// Each of the ten answers is of the same series.
	one := (enough - room.left) / 10
	for _, tc := range []struct {
		name  string
		room  uint64
		first bool
		with  int
		why   string
	}{
		{"all of it", 10 * one, false, 5, ""},
		{"two of yesterday", 7 * one, false, 2, execution.MissedInputNoRoom},
		{"none of yesterday", 5 * one, false, 0, execution.MissedInputNoRoom},
		{"two of yesterday, answered first", 7 * one, true, 2, execution.MissedInputNoRoom},
		{"none of yesterday, answered first", 5 * one, true, 0, execution.MissedInputNoRoom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rounds := newHistoryRounds(t, 0)
			rounds.provider.revision = "none is late"
			if tc.first {
				asked := make(chan struct{})
				rounds.provider.before = func(revision execution.QueryRevision) {
					if revision == rounds.yesterday {
						close(asked)
						return
					}
					select {
					case <-asked:
						time.Sleep(50 * time.Millisecond) // fixed-wait: yesterday's answer is to come before the primary's, for as long as one that took the room would need
					case <-time.After(5 * time.Second): // fixed-wait: how long a yesterday nobody asks for is waited for
						t.Error("yesterday was not asked for beside the primary")
					}
				}
			}
			request := rounds.request(40*time.Second, time.Second)
			room := &testMissedRoom{left: tc.room}
			request.Room = room
			got := rounds.source.ReadMissedRounds(context.Background(), request)
			rounds.wantAllWithYesterday(t, got, tc.with, tc.why)
			for _, round := range got.Rounds {
				if round.Release != nil {
					round.Release()
				}
			}
			if room.left != tc.room {
				t.Errorf("%d bytes of the room not given back", tc.room-room.left)
			}
		})
	}
}

// One query of yesterday cannot be sent for all five rounds: past the groups
// Elasticsearch answers at most, with an answer it cannot be split from, or
// across a table's salt switchover of the day before. It is sent for the
// latest rounds it can be, and the others are judged without it: their
// primary's can be, and is.
func TestAHistoryNoOneQueryAnswersGivesNoRoundUp(t *testing.T) {
	contractRef, metric := frozenExecution(t)
	base := contractRef.Slot.EvaluationTime
	for _, tc := range []struct {
		name string
		// merge is yesterday's of the logs read, empty for a metric.
		merge     string
		yesterday uint64
		skips     PlanSkips
		with      int
		why       execution.ReaskOutcome
	}{
		{"near the groups at most", "a", execution.ElasticsearchGroupCap/3 - 1, nil, 3, execution.ReaskNearGroupCap},
		{"far from them", "a", execution.ElasticsearchGroupCap / 6, nil, 5, ""},
		{"not split", "a + 1", 1, nil, 1, execution.ReaskNotCombinable},
		{"a switchover the day before", "", 1, switchedAt(base - 86400 + 60), 3, execution.ReaskSaltSwitchover},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, frozen := contractRef, metric
			frozen.Requirements = slices.Clone(metric.Requirements)
			frozen.QueryFacts = maps.Clone(metric.QueryFacts)
			if tc.merge == "" {
				withYesterdayDependency(t, &frozen)
			} else {
				ref.QueryRevision = ofLogs(t, &frozen)
				withYesterdayMerge(t, &frozen, tc.merge)
			}
			rounds := newHistoryRoundsOf(t, 0, ref, frozen)
			rounds.provider.revision = "none is late"
			rounds.source.config.PlanSkips = tc.skips
			request := rounds.request(40*time.Second, time.Second)
			request.AnsweredSeries = tc.yesterday
			got := rounds.source.ReadMissedRounds(context.Background(), request)
			rounds.wantAllWithYesterday(t, got, tc.with, string(tc.why))
			if got.Queries != 2 {
				t.Errorf("%d queries asked, want the primary's and yesterday's", got.Queries)
			}
		})
	}
}
