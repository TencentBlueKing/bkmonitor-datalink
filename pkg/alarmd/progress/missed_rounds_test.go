// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package progress

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// missedRound is one round's end as a commit states it.
type missedRound struct {
	kind execution.CompletionKind
	move execution.MissedRoundsMove
}

func (round missedRound) request(slot execution.EvaluationTime) execution.ProgressCommitRequest {
	reason := execution.ReasonCode(contract.ReasonGapSkipped)
	switch round.kind {
	case execution.CompletionUnavailable:
		reason = execution.ReasonCode(contract.ReasonQueryTimeout)
	case execution.CompletionPartialGap:
		reason = execution.ReasonCode(contract.ReasonHistoryGapped)
	}
	request := progressRequestForKind(slot, round.kind, reason)
	if round.kind == execution.CompletionFull {
		request.Completion.Result, request.Completion.ReasonCode = observability.ResultSuccess, ""
		request.Completion.Primary = &execution.PrimaryInputFact{Completeness: execution.CompletenessFull, DataState: execution.DataStateData}
	}
	request.Missed = round.move
	return request
}

// Every way a round ends, and what it leaves the record's missed rounds as:
// the table of 018 section 4 step 1, run round after round from 60 through
// the store's own commit and read back.
func TestTheRecordKeepsWhichRoundsAreStillToBeAskedForAgain(t *testing.T) {
	failed := missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true}}
	refused := missedRound{kind: execution.CompletionUnavailable}
	skipped := missedRound{kind: execution.CompletionGapSkipped}
	full := missedRound{kind: execution.CompletionFull}
	partial := missedRound{kind: execution.CompletionPartialGap}
	part := missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true, PartJudged: true}}
	partRefused := missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{PartJudged: true}}
	// A realtime round read from the query service (016 B17): answered for fewer series than its group has, or not
	// answered, its stream's judged or none.
	short := missedRound{kind: execution.CompletionPartialGap, move: execution.MissedRoundsMove{Short: true}}
	streamed := missedRound{kind: execution.CompletionPartialGap, move: execution.MissedRoundsMove{Unanswered: true, Transient: true, PartJudged: true}}
	nothing := missedRound{kind: execution.CompletionPartialGap, move: execution.MissedRoundsMove{Unanswered: true, Transient: true}}
	for name, test := range map[string]struct {
		rounds []missedRound
		want   *execution.MissedRounds
	}{
		"answered rounds miss none":                                   {[]missedRound{full, full}, nil},
		"a transient failure starts them at its round":                {[]missedRound{full, failed}, &execution.MissedRounds{From: 120, Rounds: 1}},
		"the next failure joins":                                      {[]missedRound{failed, failed}, &execution.MissedRounds{From: 60, Rounds: 2}},
		"a failure a retry does not answer starts none":               {[]missedRound{refused, skipped}, nil},
		"and joins the ones there are":                                {[]missedRound{failed, refused, skipped}, &execution.MissedRounds{From: 60, Rounds: 3}},
		"an answered round ends them":                                 {[]missedRound{failed, skipped, full}, nil},
		"a partial one does too":                                      {[]missedRound{failed, partial}, nil},
		"a partial one starts none":                                   {[]missedRound{partial}, nil},
		"a round that judged a part says so":                          {[]missedRound{failed, part, failed}, &execution.MissedRounds{From: 60, Rounds: 3, PartJudged: true}},
		"judged a part, the rest nothing a later read answers: ended": {[]missedRound{failed, partRefused}, nil},
		"and such a round starts none":                                {[]missedRound{partRefused}, nil},
		"answered short, it is to be asked for again itself":          {[]missedRound{full, short}, &execution.MissedRounds{From: 120, Rounds: 1, PartJudged: true}},
		"as the one before it is, short still when asked again": {[]missedRound{short, short, {kind: execution.CompletionPartialGap,
			move: execution.MissedRoundsMove{Short: true, ShortBefore: 120}}}, &execution.MissedRounds{From: 120, Rounds: 2, PartJudged: true}},
		"and ends the ones before it":                            {[]missedRound{failed, failed, short}, &execution.MissedRounds{From: 180, Rounds: 1, PartJudged: true}},
		"not answered, though it holds something: missed":        {[]missedRound{full, streamed}, &execution.MissedRounds{From: 120, Rounds: 1, PartJudged: true}},
		"holding nothing: missed, and nothing judged":            {[]missedRound{nothing, nothing, nothing}, &execution.MissedRounds{From: 60, Rounds: 3}},
		"and it ends none of the ones before it, answered short": {[]missedRound{short, streamed, nothing}, &execution.MissedRounds{From: 60, Rounds: 3, PartJudged: true}},
		"given up from the oldest": {[]missedRound{failed, failed, failed, {kind: execution.CompletionUnavailable,
			move: execution.MissedRoundsMove{Transient: true, GivenUpBefore: 180, GivenUpRounds: 2}}}, &execution.MissedRounds{From: 180, Rounds: 2}},
		"given up whole, the failing round starts its own": {[]missedRound{failed, failed, {kind: execution.CompletionUnavailable,
			move: execution.MissedRoundsMove{Transient: true, GivenUpBefore: 180, GivenUpRounds: 2}}}, &execution.MissedRounds{From: 180, Rounds: 1}},
		"given up whole by a round a retry does not answer": {[]missedRound{failed, {kind: execution.CompletionUnavailable,
			move: execution.MissedRoundsMove{GivenUpBefore: 120, GivenUpRounds: 1}}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &controlFake{missing: true}
			store := mustStore(t, fake)
			for index, round := range test.rounds {
				request := round.request(execution.EvaluationTime(60 * (index + 1)))
				if result, err := store.CommitProgress(context.Background(), request); err != nil || result.Status != execution.ProgressCommitted {
					t.Fatalf("commit %d = (%+v, %v)", index, result, err)
				}
			}
			// Read as another process would: nothing but the bytes.
			loaded, err := mustStore(t, fake).LoadProgress(context.Background(), execution.ProgressIdentity{QueryGroup: "q"})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.Progress.Missed, test.want) {
				t.Fatalf("missed rounds %+v, want %+v", loaded.Progress.Missed, test.want)
			}
			if test.want == nil && bytes.Contains(fake.value, []byte(`"missed"`)) {
				t.Fatal("a record with no missed round carries the field")
			}
		})
	}
}

// How the last missed rounds ended stays on the record past the rounds after,
// until another run of them ends.
func TestTheRecordKeepsHowTheLastMissedRoundsEnded(t *testing.T) {
	summary := func(first, last execution.EvaluationTime, outcome execution.ReaskOutcome) *execution.ReaskSummary {
		return &execution.ReaskSummary{First: first, Last: last, Outcomes: []execution.ReaskOutcomeCount{{Outcome: outcome, Rounds: 1}}}
	}
	fake := &controlFake{missing: true}
	store := mustStore(t, fake)
	first, second := summary(60, 60, execution.ReaskReasked), summary(180, 180, execution.ReaskPartial)
	// Two rounds given up while the outage lasts, one asked for as it ends:
	// one run on the page, in the outcomes' order, whatever came first.
	givenUp, more := summary(300, 300, execution.ReaskTooMany), summary(360, 360, execution.ReaskTooMany)
	givenUp.Open, more.Open = true, true
	both := &execution.ReaskSummary{First: 300, Last: 360, Open: true, Outcomes: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskTooMany, Rounds: 2}}}
	// It was judged without its history, and the round asking 900 ms late.
	asked := summary(420, 420, execution.ReaskReasked)
	asked.WithoutInput, asked.LateMillis = 1, 900
	whole := &execution.ReaskSummary{First: 300, Last: 420, WithoutInput: 1, LateMillis: 900, Outcomes: []execution.ReaskOutcomeCount{
		{Outcome: execution.ReaskReasked, Rounds: 1}, {Outcome: execution.ReaskTooMany, Rounds: 2}}}
	for index, step := range []struct {
		round missedRound
		want  *execution.ReaskSummary
	}{
		{missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true}}, nil},
		{missedRound{kind: execution.CompletionFull, move: execution.MissedRoundsMove{Summary: first}}, first},
		{missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true}}, first},
		{missedRound{kind: execution.CompletionPartialGap, move: execution.MissedRoundsMove{Summary: second}}, second},
		{missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true, Summary: givenUp}}, givenUp},
		{missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true, Summary: more}}, both},
		{missedRound{kind: execution.CompletionFull, move: execution.MissedRoundsMove{Summary: asked}}, whole},
	} {
		request := step.round.request(execution.EvaluationTime(60 * (index + 1)))
		if result, err := store.CommitProgress(context.Background(), request); err != nil || result.Status != execution.ProgressCommitted {
			t.Fatalf("commit %d = (%+v, %v)", index, result, err)
		}
		loaded, err := store.LoadProgress(context.Background(), execution.ProgressIdentity{QueryGroup: "q"})
		if err != nil || !reflect.DeepEqual(loaded.Progress.LastReask, step.want) {
			t.Fatalf("after commit %d: last reask %+v (%v), want %+v", index, loaded.Progress.LastReask, err, step.want)
		}
	}
	noneEnded, moreWithout := &execution.ReaskSummary{First: 240, Last: 240}, summary(240, 240, execution.ReaskNoTime)
	moreWithout.WithoutInput = 1
	for said, refused := range map[string]*execution.ReaskSummary{"how no round ended": noneEnded, "more judged without an input than were judged": moreWithout} {
		request := missedRound{kind: execution.CompletionFull}.request(480)
		request.Missed.Summary = refused
		if _, err := store.CommitProgress(context.Background(), request); err == nil {
			t.Fatalf("a summary that says %s was written", said)
		}
	}
}

// A range record leaves the missed rounds out - its decoder in a release
// before them reads no field it does not know - and the process that began
// the range puts them back with the range's own rounds joined. One that did
// not, a restart between the two, puts none back and says once that it may
// have lost them.
func TestAnExpiredRangeGivesTheMissedRoundsBackWhenItCommits(t *testing.T) {
	ctx := context.Background()
	projection := rangeFixture(t)
	identity := execution.ProgressIdentity{QueryGroup: "q"}
	request := execution.ExpiredRangeRequest{Projection: projection,
		OwnerFence: execution.OwnerFence{QueryGroup: "q", OwnerID: "worker", OwnerEpoch: 1, LeaseToken: "lease"}}
	last := &execution.ReaskSummary{First: 10, Last: 20, Outcomes: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskReasked, Rounds: 2}}}
	for _, test := range []struct {
		name     string
		before   execution.ScheduleProgress
		restart  bool
		failed   bool
		rebegin  bool
		want     *execution.MissedRounds
		wantLast *execution.ReaskSummary
		lost     int
	}{
		{name: "one process", before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 10,
			Missed: &execution.MissedRounds{From: 20, Rounds: 2, PartJudged: true}, LastReask: last},
			want: &execution.MissedRounds{From: 20, Rounds: 5, PartJudged: true}, wantLast: last},
		{name: "begun again before it commits", rebegin: true, before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 10,
			Missed: &execution.MissedRounds{From: 20, Rounds: 2}, LastReask: last},
			want: &execution.MissedRounds{From: 20, Rounds: 5}, wantLast: last},
		{name: "none missed before it", before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 30}},
		{name: "an attempt at its first round failed its query", failed: true, before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 30},
			want: &execution.MissedRounds{From: 60, Rounds: 3}},
		{name: "the same with rounds missed before it", failed: true, before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 30,
			Missed: &execution.MissedRounds{From: 40, Rounds: 1}}, want: &execution.MissedRounds{From: 40, Rounds: 4}},
		{name: "a restart, a round before it not answered", restart: true, lost: 1,
			before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 10, Missed: &execution.MissedRounds{From: 20, Rounds: 2}}},
		{name: "a restart, the round before it full", restart: true, before: execution.ScheduleProgress{NextSlot: 60, LastFullSlot: 30}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.before.Identity = identity
			fake := &controlFake{value: mustEncode(t, test.before)}
			request := request
			request.AskAgain = test.failed
			lost := 0
			open := func() *Store {
				store := mustStoreWithSlots(t, fake, mappedSlotResolver{10: 20, 20: 40, 30: 60, 40: 60, 180: 240})
				store.options.MissedRecordLost = func() { lost++ }
				return store
			}
			store := open()
			begins := 1
			if test.rebegin {
				begins = 2
			}
			for ; begins > 0; begins-- {
				if result, err := store.BeginRange(ctx, request); err != nil || result.Status != execution.ProgressCommitted {
					t.Fatalf("begin = (%+v, %v)", result, err)
				}
			}
			if bytes.Contains(fake.value, []byte(`"missed"`)) || bytes.Contains(fake.value, []byte(`"last_reask"`)) {
				t.Fatalf("the range record carries the missed rounds: %s", fake.value)
			}
			if test.restart {
				store = open()
			}
			if result, err := store.CommitRange(ctx, request); err != nil || result.Status != execution.ProgressCommitted {
				t.Fatalf("commit = (%+v, %v)", result, err)
			}
			loaded, err := open().LoadProgress(ctx, identity)
			if err != nil || !reflect.DeepEqual(loaded.Progress.Missed, test.want) || !reflect.DeepEqual(loaded.Progress.LastReask, test.wantLast) {
				t.Fatalf("after the range: missed %+v, last %+v (%v), want %+v and %+v", loaded.Progress.Missed, loaded.Progress.LastReask, err, test.want, test.wantLast)
			}
			if lost != test.lost {
				t.Fatalf("the record was said lost %d times, want %d", lost, test.lost)
			}
			if _, kept := store.ranges.groups[identity.QueryGroup]; kept {
				t.Fatal("a committed range is still kept")
			}
		})
	}
}

// The two writes that move the cursor and end no round: a pruned skip hands
// the missed rounds it dropped to its caller, to be counted once the skip has
// applied, and an unfinished Slot a later Segment skipped joins them.
func TestACursorMovedPastRoundsSaysWhichWereMissed(t *testing.T) {
	ctx := context.Background()
	identity := execution.ProgressIdentity{QueryGroup: "q"}
	fence := execution.OwnerFence{QueryGroup: "q", OwnerID: "worker", OwnerEpoch: 1, LeaseToken: "lease"}
	missed := &execution.MissedRounds{From: 60, Rounds: 1}
	last := &execution.ReaskSummary{First: 10, Last: 20, Outcomes: []execution.ReaskOutcomeCount{{Outcome: execution.ReaskTooMany, Rounds: 2}}}

	record := execution.ScheduleProgress{Identity: identity, NextSlot: 120, Missed: missed, LastReask: last}
	skip := execution.ProgressSkipPrunedRequest{Identity: identity, OwnerFence: fence, ExpectedNextSlot: 120, ResumeAt: 600}
	fake := &controlFake{value: mustEncode(t, record)}
	result, err := mustStore(t, fake).SkipPrunedRange(ctx, skip)
	if err != nil || result.Status != execution.ProgressCommitted || !reflect.DeepEqual(result.Missed, missed) {
		t.Fatalf("SkipPrunedRange() = (%+v, %v), want it to hand back %+v", result, err, missed)
	}
	loaded, err := mustStore(t, fake).LoadProgress(ctx, identity)
	if err != nil || loaded.Progress.Missed != nil || !reflect.DeepEqual(loaded.Progress.LastReask, last) {
		t.Fatalf("after the skip: %+v (%v), want no missed round and the last summary kept", loaded.Progress, err)
	}
	refused, err := mustStore(t, &controlFake{value: mustEncode(t, record), status: ownership.FencedCASConflict}).SkipPrunedRange(ctx, skip)
	if err != nil || refused.Status == execution.ProgressCommitted || refused.Missed != nil {
		t.Fatalf("a skip not applied = (%+v, %v), want no missed round handed back", refused, err)
	}

	for name, test := range map[string]struct {
		requested execution.EvaluationTime
		before    *execution.MissedRounds
		want      *execution.MissedRounds
	}{
		"skipped joins":              {180, missed, &execution.MissedRounds{From: 60, Rounds: 2}},
		"skipped starts none":        {180, nil, nil},
		"the same time begun afresh": {120, missed, missed},
	} {
		persisted := progressProjectionAt(120)
		record := execution.ScheduleProgress{Identity: identity, NextSlot: 120, Missed: test.before, UnfinishedSlot: &persisted}
		fake := &controlFake{value: mustEncode(t, record)}
		store := mustStoreWithSlots(t, fake, mappedSlotResolver{120: 180})
		began, err := store.BeginSlot(ctx, execution.ProgressBeginRequest{Identity: identity, OwnerFence: fence, Projection: newerSegmentProjectionAt(test.requested)})
		if err != nil || began.Status != execution.ProgressCommitted {
			t.Fatalf("%s: BeginSlot = (%+v, %v)", name, began, err)
		}
		loaded, err := store.LoadProgress(ctx, identity)
		if err != nil || !reflect.DeepEqual(loaded.Progress.Missed, test.want) {
			t.Fatalf("%s: missed %+v (%v), want %+v", name, loaded.Progress.Missed, err, test.want)
		}
	}
}

func TestSettlingTheSupplementLeavesCurrentSlotUnfinished(t *testing.T) {
	ctx := context.Background()
	fake := &controlFake{missing: true}
	store := mustStore(t, fake)
	previous := missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true}}.request(60)
	if got, err := store.CommitProgress(ctx, previous); err != nil || got.Status != execution.ProgressCommitted {
		t.Fatalf("set up missed round: %+v, %v", got, err)
	}
	request := execution.ProgressBeginRequest{
		Identity: previous.Identity, OwnerFence: previous.OwnerFence, Projection: progressProjectionAt(120),
		Settled: execution.NewReaskSummary(60, 60, map[execution.ReaskOutcome]uint64{execution.ReaskReasked: 2}),
	}
	initial := bytes.Clone(fake.value)
	check := func(want execution.ProgressCommitStatus) {
		t.Helper()
		got, err := store.BeginSlot(ctx, request)
		if err != nil || got.Status != want {
			t.Fatalf("begin: %+v, %v, want %v", got, err, want)
		}
	}
	check(execution.ProgressConflict)
	request.Settled.Outcomes[0].Rounds = 1
	fake.status = ownership.FencedCASStaleOwner
	check(execution.ProgressStaleOwner)
	if !bytes.Equal(fake.value, initial) {
		t.Fatal("refused settlement changed progress")
	}
	fake.status = ownership.FencedCASApplied
	check(execution.ProgressCommitted)
	check(execution.ProgressConflict)
	// A successor has only the persisted bytes and must still run the Slot.
	loaded, err := mustStore(t, fake).LoadProgress(ctx, request.Identity)
	if err != nil || loaded.Progress == nil {
		t.Fatalf("load: %+v, %v", loaded, err)
	}
	got := loaded.Progress
	if got.Missed != nil || got.NextSlot != 120 || got.UnfinishedSlot == nil || !got.UnfinishedSlot.Equal(request.Projection) ||
		!reflect.DeepEqual(got.LastReask, request.Settled) || got.LastFullSlot == 120 {
		t.Fatalf("settled progress %+v", got)
	}
}

func TestSupplementPrefixSurvivesHandoffAndExpiry(t *testing.T) {
	ctx := context.Background()
	fake := &controlFake{missing: true}
	store := mustStore(t, fake)
	failed := missedRound{kind: execution.CompletionUnavailable, move: execution.MissedRoundsMove{Transient: true, PartJudged: true}}
	for _, slot := range []execution.EvaluationTime{60, 120} {
		if got, err := store.CommitProgress(ctx, failed.request(slot)); err != nil || got.Status != execution.ProgressCommitted {
			t.Fatalf("set up %d: %+v, %v", slot, got, err)
		}
	}
	gap := missedRound{kind: execution.CompletionGapSkipped}.request(180)
	b := execution.ProgressBeginRequest{Identity: gap.Identity, OwnerFence: gap.OwnerFence, Projection: progressProjectionAt(180),
		Settled:   execution.NewReaskSummary(60, 60, map[execution.ReaskOutcome]uint64{execution.ReaskReasked: 1}),
		Remaining: &execution.MissedRounds{From: 120, Rounds: 1, PartJudged: true}}
	b.Settled.Open = true
	check := func(want execution.ProgressCommitStatus) {
		t.Helper()
		if result, err := store.BeginSlot(ctx, b); err != nil || result.Status != want {
			t.Fatalf("begin %+v %v, want %v", result, err, want)
		}
	}
	b.Remaining.From = 121
	check(execution.ProgressConflict)
	b.Remaining.From = 120
	b.Remaining.PartJudged = false
	check(execution.ProgressConflict)
	b.Remaining.PartJudged = true
	check(execution.ProgressCommitted)
	check(execution.ProgressConflict)
	store = mustStore(t, fake)
	load := func() *execution.ScheduleProgress {
		t.Helper()
		got, err := store.LoadProgress(ctx, b.Identity)
		if err != nil || got.Progress == nil {
			t.Fatalf("load %+v %v", got, err)
		}
		return got.Progress
	}
	if p := load(); !reflect.DeepEqual(p.Missed, b.Remaining) || !reflect.DeepEqual(p.LastReask, b.Settled) || p.NextSlot != 180 || p.UnfinishedSlot == nil {
		t.Fatalf("after handover %+v", p)
	}
	b.Settled = execution.NewReaskSummary(120, 120, map[execution.ReaskOutcome]uint64{execution.ReaskReasked: 1})
	b.Remaining = nil
	check(execution.ProgressCommitted)
	if p := load(); p.Missed != nil || p.LastReask.Open || p.LastReask.Outcomes[0].Rounds != 2 || p.LastReask.First != 60 || p.LastReask.Last != 120 {
		t.Fatalf("prefix not joined %+v", p)
	}
	gap.Projection = b.Projection
	if got, err := store.CommitProgress(ctx, gap); err != nil || got.Status != execution.ProgressCommitted {
		t.Fatalf("skip %+v %v", got, err)
	}
	if p := load(); !reflect.DeepEqual(p.Missed, &execution.MissedRounds{From: 180, Rounds: 1}) {
		t.Fatalf("lost waiting slot %+v", p)
	}
}
