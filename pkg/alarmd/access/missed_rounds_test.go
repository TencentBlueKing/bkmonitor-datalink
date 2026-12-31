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
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// roundlyFrozenPlan is the frozen plan of every round of a Query Group whose
// round at base it is: the same Plans, each due by its own round's deadline.
type roundlyFrozenPlan struct {
	plan FrozenPlan
	base execution.EvaluationTime
}

func (source roundlyFrozenPlan) ResolveFrozenPlan(_ context.Context, ref execution.FrozenExecutionContractRef) (FrozenPlan, error) {
	later := int64(ref.Slot.EvaluationTime-source.base) * 1000
	plan := source.plan
	plan.DuePlans = append([]execution.DuePlan(nil), plan.DuePlans...)
	for index := range plan.DuePlans {
		plan.DuePlans[index].CompletionDeadlineUnixMilli += later
	}
	plan.Requirements = append([]execution.DataRequirement(nil), plan.Requirements...)
	for index := range plan.Requirements {
		consumers := append([]execution.DataRequirementConsumer(nil), plan.Requirements[index].Consumers...)
		for at := range consumers {
			consumers[at].ConsumerDeadlineUnixMilli += later
		}
		plan.Requirements[index].Consumers = consumers
	}
	return plan, nil
}

// missedAnswer is how one of the queries is answered.
type missedAnswer struct {
	completeness execution.Completeness
	err          error
	// most is how many rounds the storage answers it for at once, zero for
	// any number and less for not one: asked for more, it refuses the samples.
	most int
}

// missedProvider answers a query asked for several rounds with each round's
// own series, as the query service's client splits it, and every query as
// answers says of its revision: whole, for one not named.
type missedProvider struct {
	answers map[execution.QueryRevision]missedAnswer
	// refusing is told of each query refused for its samples.
	refusing func()
	mu       sync.Mutex
	asked    []execution.QueryAttempt
}

func (provider *missedProvider) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	provider.mu.Lock()
	provider.asked = append(provider.asked, attempt)
	provider.mu.Unlock()
	answer := provider.answers[attempt.Spec.PlanFacts.QueryRevision]
	if answer.err != nil {
		return execution.ProviderCompletion{}, answer.err
	}
	refused := answer.most != 0 && roundsOf(attempt) > answer.most
	answered := func(spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
		own := &fakeProvider{completeness: answer.completeness, empty: answer.completeness == execution.CompletenessUnavailable, reason: "QUERY_TIMEOUT"}
		round := execution.SlotIdentity{QueryGroup: attempt.Slot.QueryGroup, EvaluationTime: execution.EvaluationTime(spec.LogicalWindow.End)}
		return own.Execute(ctx, execution.QueryAttempt{Spec: spec, Slot: round, AttemptNo: attempt.AttemptNo}, sink)
	}
	if attempt.Earlier != nil && answer.completeness != execution.CompletenessUnavailable {
		for index, spec := range attempt.Earlier.Reads {
			share := sink.(execution.EarlierSinks).EarlierSink(index)
			share.BeginEarlier()
			completion, err := answered(spec, share)
			if err != nil {
				return execution.ProviderCompletion{}, err
			}
			if !refused {
				share.CompleteEarlier(completion)
			}
		}
	}
	completion, err := answered(attempt.Spec, sink)
	if err != nil || !refused {
		return completion, err
	}
	// Refused with a part of it read, as one sent in parts may be.
	if provider.refusing != nil {
		provider.refusing()
	}
	return execution.ProviderCompletion{Ref: "refused", PhysicalQuery: attempt.Spec.Digest, Completeness: execution.CompletenessUnavailable,
		DataState: execution.DataStateUnknown, RouteFacts: execution.ProviderRouteFacts{ProviderRouteRef: attempt.Spec.PlanFacts.ProviderRouteRef,
			Attempts: []execution.RouteAttemptFact{{AttemptNo: attempt.AttemptNo, Endpoint: "uq", Result: execution.RouteAttemptFailed,
				ReasonCode: contract.ReasonQueryRejected, Rejection: &execution.ProviderRejection{Class: execution.RejectionClassVMSampleLimit}}}}}, nil
}

// roundsOf is how many rounds attempt asks for.
func roundsOf(attempt execution.QueryAttempt) int {
	if attempt.Earlier == nil {
		return 1
	}
	return len(attempt.Earlier.Reads) + 1
}

// missedRoom is a room of so many bytes.
type testMissedRoom struct{ left uint64 }

func (room *testMissedRoom) Take(bytes uint64) bool {
	if bytes > room.left {
		return false
	}
	room.left -= bytes
	return true
}

func (room *testMissedRoom) Give(bytes uint64) { room.left += bytes }

// Three missed rounds of a Query Group that compares with yesterday, asked
// for by the round after them: each of its two queries is sent once for all
// three, the primary first. A round whose primary was answered is read,
// and its supplement runs on what was read for it - with yesterday's query
// unanswered, on the primary alone, yesterday unavailable to it and said so.
// One whose primary was not is given up, by why.
func TestMissedRoundsAreReadByTheirPrimary(t *testing.T) {
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	base := contractRef.Slot.EvaluationTime
	contractAt := func(round int) execution.FrozenExecutionContractRef {
		ref := contractRef
		ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
		plan, _ := roundlyFrozenPlan{plan: frozen, base: base}.ResolveFrozenPlan(context.Background(), ref)
		return bindFrozenDueDigest(t, ref, plan)
	}
	primary := frozen.QueryFacts[frozen.Requirements[0].LogicalQueryRef].QueryRevision
	yesterday := frozen.QueryFacts[frozen.Requirements[1].LogicalQueryRef].QueryRevision
	now := time.Unix(int64(base)+3*60+20, 0)
	const (
		read = execution.ReaskOutcome("")
		all  = uint64(1) << 40
	)
	for _, tc := range []struct {
		name    string
		answers map[execution.QueryRevision]missedAnswer
		// until is how long the rounds have, at two seconds each and one for
		// the read to be back; room is
		// what they may hold, and refused that no permit comes.
		until    time.Duration
		room     uint64
		refused  bool
		queries  int
		outcomes []execution.ReaskOutcome
		without  bool
	}{
		{"both answered", nil, time.Minute, all, false, 2, []execution.ReaskOutcome{read, read, read}, false},
		{"yesterday timed out", map[execution.QueryRevision]missedAnswer{yesterday: {completeness: execution.CompletenessUnavailable}},
			time.Minute, all, false, 2, []execution.ReaskOutcome{read, read, read}, true},
		{"yesterday failed", map[execution.QueryRevision]missedAnswer{yesterday: {err: errors.New("connection reset")}},
			time.Minute, all, false, 2, []execution.ReaskOutcome{read, read, read}, true},
		{"yesterday answered in part", map[execution.QueryRevision]missedAnswer{yesterday: {completeness: execution.CompletenessPartial}},
			time.Minute, all, false, 2, []execution.ReaskOutcome{read, read, read}, true},
		{"the primary timed out", map[execution.QueryRevision]missedAnswer{primary: {completeness: execution.CompletenessUnavailable}},
			time.Minute, all, false, 2, []execution.ReaskOutcome{execution.ReaskAskFailed, execution.ReaskAskFailed, execution.ReaskAskFailed}, false},
		{"the primary answered in part", map[execution.QueryRevision]missedAnswer{primary: {completeness: execution.CompletenessPartial}},
			time.Minute, all, false, 2, []execution.ReaskOutcome{read, read, read}, false},
		{"time for two", nil, 6 * time.Second, all, false, 2, []execution.ReaskOutcome{execution.ReaskNoTime, read, read}, false},
		{"time for none", nil, time.Second, all, false, 0,
			[]execution.ReaskOutcome{execution.ReaskNoTime, execution.ReaskNoTime, execution.ReaskNoTime}, false},
		{"no permit", nil, time.Minute, all, true, 0, []execution.ReaskOutcome{execution.ReaskBusy, execution.ReaskBusy, execution.ReaskBusy}, false},
		{"no room", nil, time.Minute, 0, false, 2, []execution.ReaskOutcome{execution.ReaskNoRoom, execution.ReaskNoRoom, execution.ReaskNoRoom}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &missedProvider{answers: tc.answers}
			var permits []*atomic.Int64
			source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, provider, &recordingQueryPermits{}, Config{MinReadyDelay: time.Second,
				MissedReadPermit: func(context.Context, time.Time) (func(), error) {
					if tc.refused {
						return nil, context.DeadlineExceeded
					}
					released := &atomic.Int64{}
					permits = append(permits, released)
					return func() { released.Add(1) }, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			source.now = func() time.Time { return now }
			room := &testMissedRoom{left: tc.room}
			got := source.ReadMissedRounds(context.Background(), execution.MissedReadRequest{Contract: contractAt(3), AttemptNo: 1,
				Rounds: []execution.FrozenExecutionContractRef{contractAt(0), contractAt(1), contractAt(2)}, PrimaryMillis: 10, PrimarySeries: 1, AnsweredMillis: 10, AnsweredSeries: 1,
				Until: now.Add(tc.until), RoundTime: 2 * time.Second, Room: room})
			for index, released := range permits {
				if times := released.Load(); times != 1 {
					t.Errorf("permit %d of %d given back %d times, want once", index+1, len(permits), times)
				}
			}
			outcomes := make([]execution.ReaskOutcome, len(got.Rounds))
			wanted := 0
			for index, round := range got.Rounds {
				if outcomes[index] = round.Outcome; round.Outcome == read {
					wanted++
				}
			}
			if !reflect.DeepEqual(outcomes, tc.outcomes) {
				t.Fatalf("outcomes %q, want %q (failure %q)", outcomes, tc.outcomes, got.Failure)
			}
			if got.Queries != tc.queries || len(provider.asked) > tc.queries {
				t.Fatalf("%d queries sent, %d arrived, want %d", got.Queries, len(provider.asked), tc.queries)
			}
			for _, attempt := range provider.asked {
				// Together: from the first round asked for, one query.
				if attempt.Slot.EvaluationTime != contractAt(2).Slot.EvaluationTime || attempt.Earlier == nil && wanted > 1 ||
					attempt.Earlier != nil && wanted > 0 && len(attempt.Earlier.Reads) != wanted-1 {
					t.Fatalf("a query of Slot %d with %+v, want one for all %d rounds", attempt.Slot.EvaluationTime, attempt.Earlier, wanted)
				}
			}
			for index, round := range got.Rounds {
				if round.Outcome != read {
					continue
				}
				consumer := &recordingConsumer{}
				completion, err := source.Execute(execution.WithKeptRead(context.Background(), round.Read), execution.QueryExecutionRequest{
					Contract: contractAt(index), Operation: execution.OperationSupplement, AttemptNo: 1}, consumer)
				if err != nil {
					t.Fatalf("round %d: its supplement: %v", index, err)
				}
				byQuery := map[execution.PhysicalQueryDigest]execution.PhysicalQueryCompletion{}
				for _, query := range completion.PhysicalQueries {
					byQuery[query.PhysicalQuery] = query
				}
				var delivered []execution.SeriesDelivery
				for _, batch := range consumer.batches {
					if byQuery[batch.Delivery.PhysicalQuery].QueryRevision == primary {
						for _, record := range batch.Dataset.Records() {
							if record.SourceTime != int64(contractAt(index).Slot.EvaluationTime)-60 {
								t.Fatalf("round %d is judged on a point of %d, want its own", index, record.SourceTime)
							}
						}
					}
					delivered = append(delivered, batch.Delivery)
				}
				if want := 2; tc.without {
					want = 1
					if len(delivered) != want {
						t.Fatalf("round %d: %d series, want the primary's alone", index, len(delivered))
					}
				} else if len(delivered) != want {
					t.Fatalf("round %d: %d series, want both queries'", index, len(delivered))
				}
				if err := completion.Validate(consumer.header, delivered); err != nil {
					t.Fatalf("round %d: %v", index, err)
				}
				for _, query := range byQuery {
					want := execution.CompletenessFull
					if tc.without && query.QueryRevision == yesterday {
						want = execution.CompletenessUnavailable
					}
					if query.QueryRevision == primary && tc.answers[primary].completeness != "" {
						want = tc.answers[primary].completeness
					}
					if query.Completeness != want {
						t.Fatalf("round %d: query %s is %s, want %s", index, query.QueryRevision, query.Completeness, want)
					}
				}
				round.Release()
			}
			if room.left != tc.room {
				t.Fatalf("%d bytes of the room not given back", tc.room-room.left)
			}
		})
	}
}

// switchedAt is a table's salt switchover at it: a Plan one of whose reads
// has points of both sides is not read.
type switchedAt execution.EvaluationTime

func (at switchedAt) PlanSkips(_ context.Context, slot execution.EvaluationTime, frozen FrozenPlan, _ bool) map[execution.PlanIdentity]execution.ReasonCode {
	skips := map[execution.PlanIdentity]execution.ReasonCode{}
	for _, requirement := range frozen.Requirements {
		start := int64(slot) + requirement.RelativeWindow.StartOffsetSeconds - requirement.ProviderLeadSeconds
		if start < int64(at) && int64(at) < int64(slot)+requirement.RelativeWindow.EndOffsetSeconds {
			for _, consumer := range requirement.Consumers {
				skips[consumer.Consumer.Plan] = execution.ReasonCode(contract.ReasonSaltSwitchover)
			}
		}
	}
	return skips
}

// ofLogs has frozen's primary read logs, grouped, in place of its metric; its
// query's revision is what it returns.
func ofLogs(t *testing.T, frozen *FrozenPlan) execution.QueryRevision {
	t.Helper()
	logs := frozen.QueryFacts[frozen.Requirements[0].LogicalQueryRef]
	logs.QueryRevision, logs.SourceSemantics = "", []string{"bk_log_search/log"}
	logs.QueryList = append([]execution.QueryClause(nil), logs.QueryList...)
	logs.QueryList[0].Functions, logs.QueryList[0].Dimensions = nil, []string{"host"}
	facts, err := execution.BuildQueryPlanFacts(logs)
	if err != nil {
		t.Fatal(err)
	}
	frozen.QueryFacts = map[execution.LogicalQueryRef]execution.QueryPlanFacts{execution.LogicalQueryRef(facts.QueryRevision): facts}
	frozen.Requirements[0].LogicalQueryRef = execution.LogicalQueryRef(facts.QueryRevision)
	return facts.QueryRevision
}

// What asking for three rounds with one query would change of its answer has
// the oldest given up: past the groups Elasticsearch answers at most, told by
// what one round had, and across a table's salt switchover, which each round
// alone is on one side of.
func TestMissedRoundsNoOneQueryAnswersAreGivenUpFromTheOldest(t *testing.T) {
	const read = execution.ReaskOutcome("")
	for _, tc := range []struct {
		name     string
		log      bool
		series   uint64
		switched bool
		outcomes []execution.ReaskOutcome
	}{
		{"far from the groups at most", true, execution.ElasticsearchGroupCap / 4, false, []execution.ReaskOutcome{read, read, read}},
		{"room for the groups of one", true, execution.ElasticsearchGroupCap / 2, false, []execution.ReaskOutcome{execution.ReaskNearGroupCap, execution.ReaskNearGroupCap, read}},
		{"as many of a source without a most", false, execution.ElasticsearchGroupCap / 2, false, []execution.ReaskOutcome{read, read, read}},
		{"a switchover after the oldest", false, 1, true, []execution.ReaskOutcome{execution.ReaskSaltSwitchover, read, read}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contractRef, frozen := frozenExecution(t)
			if tc.log {
				contractRef.QueryRevision = ofLogs(t, &frozen)
			}
			contractRef = bindFrozenDueDigest(t, contractRef, frozen)
			base := contractRef.Slot.EvaluationTime
			rounds := make([]execution.FrozenExecutionContractRef, 4)
			for round := range rounds {
				ref := contractRef
				ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
				plan, _ := roundlyFrozenPlan{plan: frozen, base: base}.ResolveFrozenPlan(context.Background(), ref)
				rounds[round] = bindFrozenDueDigest(t, ref, plan)
			}
			config := Config{MinReadyDelay: time.Second, MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }}
			if tc.switched {
				config.PlanSkips = switchedAt(base)
			}
			provider := &missedProvider{}
			source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, provider, &recordingQueryPermits{}, config)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(int64(base)+3*60+20, 0)
			source.now = func() time.Time { return now }
			got := source.ReadMissedRounds(context.Background(), execution.MissedReadRequest{Contract: rounds[3], AttemptNo: 1, Rounds: rounds[:3],
				PrimaryMillis: 10, PrimarySeries: tc.series, AnsweredMillis: 10, AnsweredSeries: tc.series, Until: now.Add(time.Minute), RoundTime: time.Second, Room: &testMissedRoom{left: 1 << 40}})
			outcomes := make([]execution.ReaskOutcome, len(got.Rounds))
			for index, round := range got.Rounds {
				outcomes[index] = round.Outcome
			}
			if !reflect.DeepEqual(outcomes, tc.outcomes) || len(provider.asked) != 1 {
				t.Fatalf("outcomes %q in %d queries, want %q in one (failure %q)", outcomes, len(provider.asked), tc.outcomes, got.Failure)
			}
		})
	}
}

// Ten rounds in one query read ten times the samples of one, and the storage
// refuses it. The query is asked for the newest half of them, and for half of
// those, on the permit it has, until it is answered, there is no time for it,
// or it is refused for one. The primary's rounds it is no longer asked for are given up;
// yesterday's are judged without it. What was refused is said either way.
func TestMissedRoundsRefusedForTheirSamplesAreAskedForInFewer(t *testing.T) {
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	base := contractRef.Slot.EvaluationTime
	contractAt := func(round int) execution.FrozenExecutionContractRef {
		ref := contractRef
		ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
		plan, _ := roundlyFrozenPlan{plan: frozen, base: base}.ResolveFrozenPlan(context.Background(), ref)
		return bindFrozenDueDigest(t, ref, plan)
	}
	primary := frozen.QueryFacts[frozen.Requirements[0].LogicalQueryRef].QueryRevision
	yesterday := frozen.QueryFacts[frozen.Requirements[1].LogicalQueryRef].QueryRevision
	const missed = 10
	rounds := make([]execution.FrozenExecutionContractRef, missed)
	for round := range rounds {
		rounds[round] = contractAt(round)
	}
	for _, tc := range []struct {
		name string
		// primary and yesterday are how many rounds the storage takes at once.
		primary, yesterday int
		// atMost is what another slice was refused down to, refusing how long
		// a refusal takes.
		atMost   int
		refusing time.Duration
		// asked is how many rounds each query of the primary's asks for, and
		// before of yesterday's; read is how many rounds are, with how many of
		// them have yesterday's, and learnt what the next slice asks for.
		asked, before []int
		read, with    int
		learnt        int
		failure       string
	}{
		{name: "taken", asked: []int{10}, before: []int{10}, read: 10, with: 10},
		{name: "half", primary: 5, asked: []int{10, 5}, before: []int{10}, read: 5, with: 5, learnt: 5, failure: "sample_limit"},
		{name: "one", primary: 1, asked: []int{10, 5, 2, 1}, before: []int{10}, read: 1, with: 1, learnt: 1, failure: "sample_limit"},
		{name: "not one", primary: -1, asked: []int{10, 5, 2, 1}, before: []int{10}, learnt: 1, failure: "sample_limit"},
		// Own rounds take a second: 27 gone of the 30 there are, three more.
		{name: "as many as there is time for", primary: 5, refusing: 27 * time.Second, asked: []int{10, 3}, before: []int{10}, read: 3, with: 3, learnt: 5, failure: "sample_limit"},
		{name: "no time", primary: 5, refusing: 30 * time.Second, asked: []int{10}, before: []int{10}, learnt: 5, failure: "sample_limit"},
		{name: "another slice was", atMost: 4, asked: []int{4}, before: []int{4}, read: 4, with: 4, failure: "sample_limit"},
		{name: "yesterday's half", yesterday: 5, asked: []int{10}, before: []int{10, 5}, read: 10, with: 5, failure: "sample_limit"},
		{name: "yesterday's not one", yesterday: -1, asked: []int{10}, before: []int{10, 5, 2, 1}, read: 10, failure: "sample_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var clock atomic.Int64
			clock.Store(time.Unix(int64(base)+missed*60+20, 0).UnixMilli())
			now := func() time.Time { return time.UnixMilli(clock.Load()) }
			provider := &missedProvider{answers: map[execution.QueryRevision]missedAnswer{primary: {most: tc.primary}, yesterday: {most: tc.yesterday}},
				refusing: func() { clock.Add(tc.refusing.Milliseconds()) }}
			// One permit for each query of a round's, and no more.
			var left, held atomic.Int64
			left.Store(2)
			source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, provider, &recordingQueryPermits{}, Config{MinReadyDelay: time.Second,
				MissedReadPermit: func(context.Context, time.Time) (func(), error) {
					if left.Add(-1) < 0 {
						return nil, context.DeadlineExceeded
					}
					held.Add(1)
					return func() { held.Add(-1) }, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			source.now = now
			const all = uint64(1) << 40
			room := &testMissedRoom{left: all}
			got := source.ReadMissedRounds(context.Background(), execution.MissedReadRequest{Contract: contractAt(missed), AttemptNo: 1, Rounds: rounds,
				AtMost: tc.atMost, PrimaryMillis: 1000, PrimarySeries: 1, AnsweredMillis: 1000, AnsweredSeries: 1,
				Until: now().Add(time.Hour), RoundTime: time.Second, Room: room})
			var asked, before []int
			for _, attempt := range provider.asked {
				if attempt.Slot.EvaluationTime != rounds[missed-1].Slot.EvaluationTime {
					t.Errorf("a query as of Slot %d, want the newest round's", attempt.Slot.EvaluationTime)
				}
				if attempt.Spec.PlanFacts.QueryRevision == primary {
					asked = append(asked, roundsOf(attempt))
				} else {
					before = append(before, roundsOf(attempt))
				}
			}
			if !reflect.DeepEqual(asked, tc.asked) || !reflect.DeepEqual(before, tc.before) || got.Queries != len(asked)+len(before) {
				t.Errorf("asked for %v rounds at a time and yesterday's for %v, %d queries said; want %v and %v", asked, before, got.Queries, tc.asked, tc.before)
			}
			if got.AtMost != tc.learnt || got.Failure != tc.failure {
				t.Errorf("the next slice asks for %d at most, failure %q; want %d and %q", got.AtMost, got.Failure, tc.learnt, tc.failure)
			}
			with := 0
			for index, round := range got.Rounds {
				if index < missed-tc.read {
					if round.Read != nil || round.Outcome != execution.ReaskAskFailed {
						t.Errorf("round %d of %d came to %q, want %q", index+1, missed, round.Outcome, execution.ReaskAskFailed)
					}
					continue
				}
				if round.Read == nil {
					t.Fatalf("round %d of %d came to %q, want it read", index+1, missed, round.Outcome)
				}
				completion, err := source.Execute(execution.WithKeptRead(context.Background(), round.Read), execution.QueryExecutionRequest{
					Contract: contractAt(index), Operation: execution.OperationSupplement, AttemptNo: 1}, &recordingConsumer{})
				if err != nil {
					t.Fatalf("round %d: its supplement: %v", index+1, err)
				}
				for _, query := range completion.PhysicalQueries {
					full := query.Completeness == execution.CompletenessFull
					switch {
					case query.QueryRevision == primary && !full:
						t.Errorf("round %d is judged without its own query", index+1)
					case query.QueryRevision == yesterday && full:
						if with++; index < missed-tc.with {
							t.Errorf("round %d has yesterday's, want the newest %d alone to", index+1, tc.with)
						}
					}
				}
				round.Release()
			}
			if with != tc.with {
				t.Errorf("%d rounds have yesterday's, want %d", with, tc.with)
			}
			if held.Load() != 0 || room.left != all {
				t.Errorf("%d permits and %d bytes not given back", held.Load(), all-room.left)
			}
		})
	}
}
