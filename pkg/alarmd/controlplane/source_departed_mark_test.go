// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"context"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/absentalerts"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// departedMarksKey is where the writer marks a strategy it took out of the
// list because the strategy was disabled or deleted.
const departedMarksKey = "bkmonitor.cache.departed_strategies"

// strategyRefreshedAtKey is where the writer leaves, after every incremental
// round it completes - one that found nothing to do included - the integer
// second that round began.
const strategyRefreshedAtKey = "bkmonitor.cache.strategy_refreshed_at"

// departedKeyCalls records every command a client sends that names the
// marks key or the writer's round completion, pipelined or not.
type departedKeyCalls struct {
	mu       sync.Mutex
	commands [][]string
}

func (calls *departedKeyCalls) record(cmd redis.Cmder) {
	args := cmd.Args()
	named := false
	words := make([]string, 0, len(args))
	for _, arg := range args {
		word, _ := arg.(string)
		named = named || word == departedMarksKey || word == strategyRefreshedAtKey
		words = append(words, word)
	}
	if !named {
		return
	}
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.commands = append(calls.commands, words)
}

func (calls *departedKeyCalls) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	calls.record(cmd)
	return ctx, nil
}

func (calls *departedKeyCalls) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (calls *departedKeyCalls) BeforeProcessPipeline(ctx context.Context, cmds []redis.Cmder) (context.Context, error) {
	for _, cmd := range cmds {
		calls.record(cmd)
	}
	return ctx, nil
}

func (calls *departedKeyCalls) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

// take returns the commands recorded since the last take, and forgets them.
func (calls *departedKeyCalls) take() [][]string {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	taken := calls.commands
	calls.commands = nil
	return taken
}

// departedHarness drives the reconciler with the Legacy source exactly as the
// production bundle builds it - NewLegacyRedisStrategySource on the strategy
// cache's client, passed to Refresh as it is - and not through the counting
// wrapper of the change-gate tests: whatever the round reads besides the
// list and the documents, it reads through the source's own type. The
// harness writer makes no publication statement, which is the bk-monitor
// cache manager.
type departedHarness struct {
	*changeGateHarness
	legacy *controlplane.LegacyRedisStrategySource
	calls  *departedKeyCalls
}

func newDepartedHarness(t *testing.T) *departedHarness {
	t.Helper()
	harness := &departedHarness{changeGateHarness: newChangeGateHarness(t), calls: &departedKeyCalls{}}
	harness.client.AddHook(harness.calls)
	harness.legacy = newRedisStrategySource(t, harness.client)
	return harness
}

// settleOn refreshes until a round finds the publication unchanged and
// returns that round, with the STRATEGY disposition the latest audit gave
// sourceID after each round and every round's result, in order.
func (harness *departedHarness) settleOn(sourceID string) (
	controlplane.SourceRefreshResult, []controlplane.ObjectDisposition, []controlplane.SourceRefreshResult,
) {
	harness.t.Helper()
	var seen []controlplane.ObjectDisposition
	var rounds []controlplane.SourceRefreshResult
	for round := 0; round < 8; round++ {
		result, err := harness.reconciler.Refresh(harness.ctx, harness.legacy, harness.planner)
		if err != nil {
			harness.t.Fatalf("round %d: Refresh() error = %v", round, err)
		}
		seen = append(seen, harness.strategyDisposition(sourceID))
		rounds = append(rounds, result)
		if result.Status == controlplane.SourceRefreshUnchanged {
			return result, seen, rounds
		}
	}
	harness.t.Fatal("the source did not settle within eight rounds")
	return controlplane.SourceRefreshResult{}, nil, nil
}

// fixtureChangedAt is when, on the writer's database clock, the departures
// these tests mark were saved: after the fixture documents' update_time
// (1725000000 and 1725000001), as a disable of the version listed is.
const fixtureChangedAt = 1725000300

// mark writes the writer's mark for id as the writer's contract encodes it
// (encode_departed_strategy): version 1, the state, the record's revision,
// when it departed in whole seconds, the tenant, and when the change it
// records was saved (changed_at), after the version the fixture lists.
func (harness *departedHarness) mark(id, state string, departedAt time.Time) {
	harness.t.Helper()
	changedAt := int64(fixtureChangedAt)
	harness.markChanged(id, state, departedAt, &changedAt)
}

// markChanged is mark with the change's moment given, or left out (nil).
func (harness *departedHarness) markChanged(id, state string, departedAt time.Time, changedAt *int64) {
	harness.t.Helper()
	changed := ""
	if changedAt != nil {
		changed = `"changed_at":` + strconv.FormatInt(*changedAt, 10) + `,`
	}
	value := `{"bk_tenant_id":"system",` + changed + `"departed_at":` + strconv.FormatInt(departedAt.Unix(), 10) +
		`,"record_revision":3,"state":"` + state + `","version":1}`
	harness.markRaw(id, value)
}

func (harness *departedHarness) markRaw(id, value string) {
	harness.t.Helper()
	if err := harness.client.HSet(harness.ctx, departedMarksKey, id, value).Err(); err != nil {
		harness.t.Fatal(err)
	}
}

// drop is the writer's run that takes strategies out of the list: the list
// and, as an incremental run does, the change signal at the run's start.
func (harness *departedHarness) drop(at time.Time, strategyIDs string) {
	harness.t.Helper()
	harness.setActiveSet(strategyIDs)
	harness.signal(at)
}

// refreshed is the writer completing an incremental round begun at began,
// whatever it found: <prefix>.strategy_refreshed_at, the second it began.
func (harness *departedHarness) refreshed(began time.Time) {
	harness.t.Helper()
	if err := harness.client.Set(harness.ctx, strategyRefreshedAtKey, strconv.FormatInt(began.Unix(), 10), 0).Err(); err != nil {
		harness.t.Fatal(err)
	}
}

// unmark is the writer deleting a strategy's mark, as it does in the
// transaction that lists the strategy again.
func (harness *departedHarness) unmark(id string) {
	harness.t.Helper()
	if err := harness.client.HDel(harness.ctx, departedMarksKey, id).Err(); err != nil {
		harness.t.Fatal(err)
	}
}

// removedNone fails when any audit seen names a removal.
func removedNone(t *testing.T, seen []controlplane.ObjectDisposition, what string) {
	t.Helper()
	if removed := dispositionsOf(seen, controlplane.DispositionRemoved); len(removed) != 0 {
		t.Fatalf("audits %s = %+v, want no removal", what, seen)
	}
}

func dispositionsOf(seen []controlplane.ObjectDisposition, disposition controlplane.Disposition) []controlplane.ObjectDisposition {
	var found []controlplane.ObjectDisposition
	for _, each := range seen {
		if each.Disposition == disposition {
			found = append(found, each)
		}
	}
	return found
}

// The writer without a publication statement drops enabled strategies by
// mistake and lists them again minutes later, so an absence serves
// AbsenceGracePeriod. A strategy the writer took out because it was disabled
// or deleted is marked under <prefix>.departed_strategies, and a mark
// written no earlier than the change signal of the last read that still
// listed it is about this departure: once a round of the writer begun after
// the mark has completed, the strategy leaves on the round that finds it
// absent, named DEPARTED_MARK, with no grace served. A strategy an operator
// disables to stop it is stopped about a minute later, not ten.
func TestAStrategyTheWriterMarksAsDisabledLeavesOnTheRoundThatFindsItAbsent(t *testing.T) {
	cases := []struct {
		name, state string
		// atListing writes the mark in the very second of the listing it
		// left: no earlier is not later.
		atListing bool
	}{{name: "disabled", state: "disabled"}, {name: "deleted", state: "deleted"},
		{name: "disabled in the second of the listing", state: "disabled", atListing: true}}
	for _, tc := range cases {
		state := tc.state
		t.Run(tc.name, func(t *testing.T) {
			harness := newDepartedHarness(t)
			settled, _, _ := harness.settleOn("1002")
			if plans := harness.publishedPlans(settled.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
				t.Fatalf("settled plans = %v, want both", plans)
			}

			listed := harness.signalled()
			harness.clock = harness.clock.Add(time.Minute)
			departed := harness.clock
			if tc.atListing {
				departed = time.Unix(listed, 0)
			}
			harness.mark("1002", state, departed)
			harness.drop(harness.clock, `[1001]`)
			// The writer's next round, a minute on, completes before the
			// reconciler's round reads the drop.
			next := harness.clock.Add(time.Minute)
			harness.refreshed(next)
			harness.clock = next
			removed, seen, rounds := harness.settleOn("1002")
			if plans := harness.publishedPlans(removed.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
				t.Fatalf("plans after the writer marked 1002 %s and dropped it = %v, want only 1001 with no time passed", state, plans)
			}
			if pending := dispositionsOf(seen, controlplane.DispositionPendingRemoval); len(pending) != 0 {
				t.Fatalf("audits after the drop = %+v, want no grace for a marked departure", seen)
			}
			gone := dispositionsOf(seen, controlplane.DispositionRemoved)
			want := controlplane.ObjectDisposition{SourceID: "1002", Scope: "STRATEGY", Disposition: controlplane.DispositionRemoved,
				Reason: "DEPARTED_MARK", ListedUnder: listed,
				Detail: "state=" + state + " departed_at=" + strconv.FormatInt(departed.Unix(), 10) + " listed_under=" + strconv.FormatInt(listed, 10) +
					" changed_at=1725000300 listed_version=1725000001 refreshed_at=" + strconv.FormatInt(next.Unix(), 10)}
			if len(gone) == 0 || gone[0] != want {
				t.Fatalf("audits after the drop = %+v, want %+v on the round that removed it", seen, want)
			}
			if !reflect.DeepEqual(rounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseDepartedMark}}) ||
				!reflect.DeepEqual(rounds[0].DepartedMarkLookups, map[string]int{controlplane.DepartedMarkRemoved: 1}) {
				t.Fatalf("the round that removed 1002 = removals %+v lookups %v, want 1002 by its mark and one lookup that removed it",
					rounds[0].Removals, rounds[0].DepartedMarkLookups)
			}
		})
	}
}

// A mark is the writer's word only about the departure it was written for.
// Every other way an absence can look marked keeps the grace, which is
// what an absence had before the marks were read: no mark for the strategy;
// a mark older than the listing the strategy left, which a strategy disabled
// once and enabled again leaves behind when the writer later drops it by
// mistake; a mark that does not decode; and a read of the marks that fails.
// Each still leaves when the grace runs out.
func TestAnAbsenceTheMarksDoNotVouchForServesTheGrace(t *testing.T) {
	cases := []struct {
		name   string
		lookup string
		write  func(harness *departedHarness, listed, dropped time.Time)
		// unlisted: the round that finds the strategy absent does not know
		// the listing it left.
		unlisted bool
	}{
		{name: "no mark for it", lookup: controlplane.DepartedMarkNone, write: func(harness *departedHarness, _, dropped time.Time) {
			harness.mark("1003", "disabled", dropped)
		}},
		{name: "a mark older than the listing it left", lookup: controlplane.DepartedMarkStale, write: func(harness *departedHarness, listed, _ time.Time) {
			harness.mark("1002", "disabled", listed.Add(-time.Second))
		}},
		{name: "a mark that does not decode", lookup: controlplane.DepartedMarkInvalid, write: func(harness *departedHarness, _, dropped time.Time) {
			harness.markRaw("1002", `{"bk_tenant_id":"system","departed_at":`+strconv.FormatInt(dropped.Unix(), 10)+
				`,"record_revision":3,"state":"paused","version":1}`)
		}},
		{name: "a mark whose changed_at is not positive", lookup: controlplane.DepartedMarkInvalid, write: func(harness *departedHarness, _, dropped time.Time) {
			harness.markRaw("1002", `{"bk_tenant_id":"system","changed_at":0,"departed_at":`+strconv.FormatInt(dropped.Unix(), 10)+
				`,"record_revision":3,"state":"disabled","version":1}`)
		}},
		{name: "a mark, the listing it left not known: the first read of a term", lookup: controlplane.DepartedMarkUnlisted,
			unlisted: true, write: func(harness *departedHarness, _, dropped time.Time) {
				harness.reconciler.ForgetTerm()
				harness.mark("1002", "disabled", dropped)
			}},
		{name: "a read of the marks that fails", lookup: controlplane.DepartedMarkReadFailed, write: func(harness *departedHarness, _, _ time.Time) {
			if err := harness.client.Set(harness.ctx, departedMarksKey, "not a hash", 0).Err(); err != nil {
				harness.t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := newDepartedHarness(t)
			harness.settleOn("1002")
			listed := time.Unix(harness.signalled(), 0)

			harness.clock = harness.clock.Add(time.Minute)
			dropped := harness.clock
			tc.write(harness, listed, dropped)
			harness.drop(dropped, `[1001]`)
			graced, _, droppedRounds := harness.settleOn("1002")
			if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
				t.Fatalf("plans on the drop = %v, want 1002 kept under the grace", plans)
			}
			want := controlplane.ObjectDisposition{SourceID: "1002", Scope: "STRATEGY", Disposition: controlplane.DispositionPendingRemoval,
				Reason: "REMOVED_FROM_ACTIVE_SET", AbsentSince: dropped.Unix(), ListedUnder: listed.Unix()}
			if tc.unlisted {
				want.ListedUnder = 0
			}
			if got := harness.strategyDisposition("1002"); got != want {
				t.Fatalf("audit on the drop = %+v, want %+v", got, want)
			}
			if lookups := droppedRounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{tc.lookup: 1}) {
				t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to %s", lookups, tc.lookup)
			}

			harness.clock = dropped.Add(controlplane.AbsenceGracePeriod)
			gone, seen, endRounds := harness.settleOn("1002")
			if plans := harness.publishedPlans(gone.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
				t.Fatalf("plans after the grace = %v, want only 1001", plans)
			}
			if !reflect.DeepEqual(endRounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseGraceExpired}}) {
				t.Fatalf("removals of the round at the grace's end = %+v, want 1002 for its grace", endRounds[0].Removals)
			}
			removed := dispositionsOf(seen, controlplane.DispositionRemoved)
			if len(removed) == 0 || removed[0].Reason != "ABSENT_FROM_ACTIVE_SET" {
				t.Fatalf("audits at the grace's end = %+v, want REMOVED with reason ABSENT_FROM_ACTIVE_SET", seen)
			}
		})
	}
}

// The writer may mark a strategy after the run that dropped it, and the
// rounds in between stand still: nothing the Catalog is built from moved,
// and the reconciler reuses the round before. A mark that comes while the
// strategy serves its grace, a round of the writer begun after it completed,
// ends the grace on the next round all the same.
func TestAMarkWrittenDuringTheGraceEndsItOnTheNextRound(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	dropped := harness.clock
	harness.drop(dropped, `[1001]`)
	graced, _, _ := harness.settleOn("1002")
	if got := harness.strategyDisposition("1002"); got.Disposition != controlplane.DispositionPendingRemoval {
		t.Fatalf("audit on the drop without a mark = %+v, want PENDING_REMOVAL", got)
	}

	// The fleet runs the graced publication, so a round with nothing moved
	// stands on the round before - and still asks for the graced strategy's
	// mark, and only for it.
	harness.activate(graced.Publication)
	harness.clock = harness.clock.Add(5 * time.Second)
	standing, err := harness.reconciler.Refresh(harness.ctx, harness.legacy, harness.planner)
	if err != nil || standing.ReadMode != controlplane.SourceReadSkipped || standing.Build != controlplane.SourceRefreshReused ||
		!reflect.DeepEqual(standing.DepartedMarkLookups, map[string]int{controlplane.DepartedMarkNone: 1}) {
		t.Fatalf("the round before the mark = (%+v, %v), want a skipped read standing on the round before, one lookup of 1002 that found none", standing, err)
	}

	harness.clock = harness.clock.Add(5 * time.Second)
	harness.mark("1002", "disabled", dropped)
	harness.refreshed(harness.clock)
	removed, seen, rounds := harness.settleOn("1002")
	if rounds[0].ReadMode != controlplane.SourceReadSkipped || rounds[0].Build != controlplane.SourceRefreshRebuilt ||
		!reflect.DeepEqual(rounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseDepartedMark}}) {
		t.Fatalf("the round after the mark = %+v, want a skipped read that rebuilt rather than stood on the round before, removing 1002", rounds[0])
	}
	if plans := harness.publishedPlans(removed.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
		t.Fatalf("plans after the mark came = %v, want only 1001 long before the grace ends", plans)
	}
	gone := dispositionsOf(seen, controlplane.DispositionRemoved)
	if len(gone) == 0 || gone[0].Reason != "DEPARTED_MARK" || gone[0].AbsentSince != dropped.Unix() {
		t.Fatalf("audits after the mark came = %+v, want REMOVED with reason DEPARTED_MARK, absent since %d", seen, dropped.Unix())
	}
}

// A strategy back in the list is a strategy, whatever the marks say about
// it: an operator who disables and enables it again finds it running, and a
// mark the writer has not cleared yet does not take it out.
func TestAStrategyBackInTheListIsKeptWhateverItsMark(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	harness.drop(harness.clock, `[1001]`)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	harness.mark("1002", "disabled", harness.clock)
	harness.drop(harness.clock, harnessStrategyIDs)
	back, seen, _ := harness.settleOn("1002")
	if plans := harness.publishedPlans(back.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans with 1002 back in the list = %v, want both", plans)
	}
	if removed := dispositionsOf(seen, controlplane.DispositionRemoved); len(removed) != 0 {
		t.Fatalf("audits with 1002 back in the list = %+v, want no removal", seen)
	}
	if got := harness.strategyDisposition("1002"); got != (controlplane.ObjectDisposition{}) {
		t.Fatalf("audit with 1002 back in the list = %+v, want no removal fact", got)
	}
}

// The writer that states hold-last-good removes a strategy at once already,
// and its path does not change: the round removes the absence under the
// statement, named as before, and never reads a mark.
func TestUnderTheWritersStatementAnAbsenceReadsNoMark(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.state(harness.signalled(), harnessStrategyIDs)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	harness.mark("1002", "disabled", harness.clock)
	harness.calls.take()
	harness.publish(harness.clock, `[1001]`)
	removed, seen, rounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(removed.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
		t.Fatalf("plans after the writer dropped 1002 under its statement = %v, want only 1001", plans)
	}
	if !reflect.DeepEqual(rounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseWriterStatement}}) ||
		rounds[0].DepartedMarkLookups != nil {
		t.Fatalf("the round that removed 1002 = removals %+v lookups %v, want 1002 by the statement and no lookup",
			rounds[0].Removals, rounds[0].DepartedMarkLookups)
	}
	want := controlplane.ObjectDisposition{SourceID: "1002", Scope: "STRATEGY",
		Disposition: controlplane.DispositionRemoved, Reason: "ABSENT_FROM_ACTIVE_SET"}
	if gone := dispositionsOf(seen, controlplane.DispositionRemoved); len(gone) == 0 || gone[0] != want {
		t.Fatalf("audits after the drop = %+v, want %+v", seen, want)
	}
	if calls := harness.calls.take(); len(calls) != 0 {
		t.Fatalf("commands on the marks under the writer's statement = %v, want none", calls)
	}
	// The production shape the absent close is woken on: the round's one removal is the writer's, the observation it
	// stands on carries the statement - so the absent close's round over it is not refused - and the fast path,
	// reading the mark the Catalog did not, closes 1002 on that observation.
	if !rounds[0].Removals[0].ByWriter() {
		t.Fatalf("the removal under the statement %+v is not the writer's: it would not wake the absent close", rounds[0].Removals[0])
	}
	observed, ok := harness.reconciler.ObservedSnapshot()
	if !ok || !observed.HoldsLastGood {
		t.Fatalf("the observation the removal stands on = %+v, %v, want it under the writer's statement", observed, ok)
	}
	marks, _, err := harness.legacy.DepartedMarks(harness.ctx)
	if err != nil {
		t.Fatal(err)
	}
	mark, found := marks["1002"]
	if !found {
		t.Fatalf("marks %+v, want 1002's", marks)
	}
	key := absentalerts.Key{TenantID: mark.TenantID, StrategyID: "1002"}
	round := absentalerts.Round{LinkRead: true, RosterComplete: true, Roster: map[absentalerts.Key]int{key: 1},
		SnapshotStrategies: map[absentalerts.Key]struct{}{}, SnapshotUsable: true, SnapshotObservation: observed.Observation,
		WriterHoldsLastGood: observed.HoldsLastGood, Now: harness.clock,
		Marks: map[string]absentalerts.Mark{"1002": {TenantID: mark.TenantID, State: mark.State, Revision: mark.Revision}}}
	for _, entry := range observed.Strategies {
		round.SnapshotStrategies[absentalerts.Key{TenantID: entry.TenantID, StrategyID: entry.StrategyID}] = struct{}{}
	}
	if result := absentalerts.Departed(round, absentalerts.Bounds{MaxCloseStrategies: 8}); result.Refusal != absentalerts.RefusalNone ||
		len(result.Close) != 1 || result.Close[0].Key != key || result.Close[0].Mark.State != "disabled" {
		t.Fatalf("the fast path on the observation under the statement = %+v, want 1002 closed as disabled", result)
	}
}

// The marks cost nothing while nothing is absent: the deployment that needs
// them runs thousands of strategies, and its steady rounds - skipped reads,
// full reads, periodic reads - issue no command on the marks at all. A round
// with an absence asks for the absent strategies' marks alone, field by
// field, and never reads the whole hash.
func TestOnlyAnAbsenceReadsMarksAndOnlyItsOwn(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.mark("1003", "deleted", harness.clock)
	harness.settleOn("1002")
	harness.calls.take()
	for round := 0; round < 3; round++ {
		harness.clock = harness.clock.Add(time.Minute)
		if round == 1 {
			harness.signal(harness.clock)
		}
		if _, err := harness.reconciler.Refresh(harness.ctx, harness.legacy, harness.planner); err != nil {
			t.Fatal(err)
		}
	}
	harness.clock = harness.clock.Add(controlplane.AbsenceGracePeriod)
	harness.settleOn("1002")
	if calls := harness.calls.take(); len(calls) != 0 {
		t.Fatalf("commands on the marks with nothing absent = %v, want none", calls)
	}

	harness.clock = harness.clock.Add(time.Minute)
	harness.drop(harness.clock, `[1001]`)
	harness.settleOn("1002")
	calls := harness.calls.take()
	if len(calls) == 0 {
		t.Fatal("commands on the marks with 1002 absent = none, want its mark read")
	}
	for _, call := range calls {
		if !reflect.DeepEqual(call, []string{"hmget", departedMarksKey, "1002"}) {
			t.Fatalf("commands on the marks with 1002 absent = %v, want only HMGET of 1002", calls)
		}
	}
}

// The source asks for the marks it is given and no other, field by field,
// in pieces of at most five hundred, and nothing at all for none. A field
// without a mark is no mark; one that does not decode is named, not taken.
func TestDepartedMarksOfAsksOnlyForTheGivenStrategies(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.mark("7", "deleted", harness.clock)
	harness.markRaw("8", `{"version":1}`)
	harness.calls.take()

	if marks, invalid, err := harness.legacy.DepartedMarksOf(harness.ctx, nil); err != nil || len(marks) != 0 || len(invalid) != 0 {
		t.Fatalf("DepartedMarksOf(none) = (%v, %v, %v), want nothing", marks, invalid, err)
	}
	if calls := harness.calls.take(); len(calls) != 0 {
		t.Fatalf("commands for no strategies = %v, want none", calls)
	}

	ids := make([]string, 0, 501)
	for id := 1; id <= 501; id++ {
		ids = append(ids, strconv.Itoa(id))
	}
	marks, invalid, err := harness.legacy.DepartedMarksOf(harness.ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]controlplane.DepartedMark{"7": {TenantID: "system", State: "deleted", Revision: 3, DepartedAt: harness.clock.UTC(),
		ChangedAt: time.Unix(fixtureChangedAt, 0).UTC()}}
	if !reflect.DeepEqual(marks, want) || !reflect.DeepEqual(invalid, []string{"8"}) {
		t.Fatalf("DepartedMarksOf(1..501) = (%+v, %v), want %+v and 8 named as not decoding", marks, invalid, want)
	}
	calls := harness.calls.take()
	if len(calls) != 2 || len(calls[0]) != 2+500 || len(calls[1]) != 2+1 || calls[1][2] != "501" {
		t.Fatalf("commands for 501 strategies = %d, want two HMGETs of 500 and 1 fields", len(calls))
	}
	for _, call := range calls {
		if call[0] != "hmget" || call[1] != departedMarksKey {
			t.Fatalf("command %v, want HMGET of the marks", call[:2])
		}
	}
}

// The writer's race the review names, in its four steps: (1) round A of the
// writer confirms strategy 1002 disabled; (2) its owner enables it again;
// (3) round B publishes it back into the list, its document the enabled
// version - saved later, a later update_time - under B's last_updated; (4)
// round A, still running, takes 1002 out of the list and marks it, the mark
// written after B began and recording the disable of step 1. The listing
// does not tell this mark from a fresh one: it was written after the last
// read that listed 1002. The version does: the document last listed was
// saved after the change the mark records, so the mark is about a version
// the list had already moved past, and the absence serves the grace.
func TestAMarkForAChangeTheListedVersionCameAfterServesTheGrace(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")

	// (3) B publishes the enabled version: saved at 1725000600, after the
	// disable (1725000300) that (1) confirmed.
	harness.clock = harness.clock.Add(time.Minute)
	harness.edit("1002", 1, `"update_time":1725000001`, `"update_time":1725000600`)
	harness.signal(harness.clock)
	harness.settleOn("1002")

	// (4) A takes 1002 out and marks it disabled, after B began; A's own
	// last_updated, which is older than B's, it writes only later.
	harness.clock = harness.clock.Add(10 * time.Second)
	harness.mark("1002", "disabled", harness.clock)
	harness.setActiveSet(`[1001]`)
	graced, _, rounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans after a mark for a version the list had moved past = %v, want 1002 kept under the grace", plans)
	}
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{controlplane.DepartedMarkSuperseded: 1}) {
		t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to superseded", lookups)
	}
	if got := harness.strategyDisposition("1002"); got.Disposition != controlplane.DispositionPendingRemoval {
		t.Fatalf("audit after a mark for a version the list had moved past = %+v, want PENDING_REMOVAL", got)
	}
}

// What the version check cannot order it does not take: a mark whose change
// was saved in the very second the listed version was, and a mark that does
// not say when its change was saved, both leave the absence to the grace.
func TestAMarkTheListedVersionCannotBeOrderedWithServesTheGrace(t *testing.T) {
	sameSecond := int64(1725000001)
	for _, tc := range []struct {
		name      string
		changedAt *int64
		lookup    string
	}{
		{name: "saved in the second of the listed version", changedAt: &sameSecond, lookup: controlplane.DepartedMarkSuperseded},
		{name: "no changed_at", changedAt: nil, lookup: controlplane.DepartedMarkUnversioned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newDepartedHarness(t)
			harness.settleOn("1002")
			harness.clock = harness.clock.Add(time.Minute)
			harness.markChanged("1002", "disabled", harness.clock, tc.changedAt)
			harness.drop(harness.clock, `[1001]`)
			graced, _, rounds := harness.settleOn("1002")
			if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
				t.Fatalf("plans = %v, want 1002 kept under the grace", plans)
			}
			if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{tc.lookup: 1}) {
				t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to %s", lookups, tc.lookup)
			}
			if got := harness.strategyDisposition("1002"); got.Disposition != controlplane.DispositionPendingRemoval {
				t.Fatalf("audit = %+v, want PENDING_REMOVAL", got)
			}
		})
	}
}

// lookupUnconfirmed is the lookup result, and the label value of
// alarmd_source_departed_mark_lookups_total, of a mark no round of the writer
// begun after it has completed yet.
const lookupUnconfirmed = "unconfirmed"

// markedAndDropped is the writer's round A, begun at began: it confirmed 1002
// disabled, and three seconds in took it out of the list and marked it; it
// finished with its change signal and its own completion, both the second it
// began. The reconciler reads it two seconds after.
func (harness *departedHarness) markedAndDropped(began time.Time) time.Time {
	harness.t.Helper()
	departed := began.Add(3 * time.Second)
	harness.mark("1002", "disabled", departed)
	harness.drop(began, `[1001]`)
	harness.refreshed(began)
	harness.clock = departed.Add(2 * time.Second)
	return departed
}

// The writer's race the independent review reproduced, which needs no fault
// anywhere: (1) round A of the writer reads the database and confirms 1002
// disabled; (2) its owner enables it again; (3) A, still running, takes 1002
// out of the list and marks it, the mark recording the disable of (1), and
// finishes. Nothing that wrote the list or the mark has seen the enable of
// (2) yet - every round of the writer that completed began before the mark -
// so the mark is not taken, and the absence serves the grace. (4) Round B,
// the next minute, finds the enable, lists 1002 again and deletes its mark:
// 1002 never stopped.
func TestAMarkNoLaterRoundOfTheWriterHasSeenServesTheGrace(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	began := harness.clock
	harness.markedAndDropped(began)
	graced, seen, rounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans after round A marked 1002 = %v, want 1002 kept: no later round of the writer has seen it", plans)
	}
	removedNone(t, seen, "after round A marked 1002")
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{lookupUnconfirmed: 1}) {
		t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to %s", lookups, lookupUnconfirmed)
	}
	if got := harness.strategyDisposition("1002"); got.Disposition != controlplane.DispositionPendingRemoval {
		t.Fatalf("audit after round A marked 1002 = %+v, want PENDING_REMOVAL", got)
	}

	harness.clock = began.Add(time.Minute)
	harness.unmark("1002")
	harness.drop(harness.clock, harnessStrategyIDs)
	harness.refreshed(harness.clock)
	back, seen, _ := harness.settleOn("1002")
	if plans := harness.publishedPlans(back.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans after round B listed 1002 again = %v, want both", plans)
	}
	removedNone(t, seen, "after round B listed 1002 again")
}

// The writer's incremental round leaves its change signal alone when it
// finds nothing saved, and most minutes it finds nothing: a strategy
// disabled in a quiet hour leaves on its mark all the same, once a round of
// the writer begun after the mark has completed - the round's completion,
// which every round writes, quiet or not - about a minute later, long before
// the grace ends. The round that reads it stands on nothing moved in the list
// or the signal, and rebuilds for the mark.
func TestADisableInAQuietHourLeavesOnceTheWritersNextRoundCompletes(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")
	listed := harness.signalled()

	harness.clock = harness.clock.Add(time.Minute)
	began := harness.clock
	departed := harness.markedAndDropped(began)
	absentSince := harness.clock
	graced, _, rounds := harness.settleOn("1002")
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{lookupUnconfirmed: 1}) {
		t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to %s", lookups, lookupUnconfirmed)
	}
	harness.activate(graced.Publication)

	// The writer's next round finds nothing saved: no signal, no list, only
	// its completion.
	next := began.Add(time.Minute)
	harness.refreshed(next)
	harness.clock = next.Add(5 * time.Second)
	removed, seen, rounds := harness.settleOn("1002")
	if rounds[0].ReadMode != controlplane.SourceReadSkipped || rounds[0].Build != controlplane.SourceRefreshRebuilt ||
		!reflect.DeepEqual(rounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseDepartedMark}}) ||
		!reflect.DeepEqual(rounds[0].DepartedMarkLookups, map[string]int{controlplane.DepartedMarkRemoved: 1}) {
		t.Fatalf("the round after the writer's quiet round = %+v, want a skipped read that rebuilt, removing 1002 by its mark", rounds[0])
	}
	if plans := harness.publishedPlans(removed.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
		t.Fatalf("plans after the writer's quiet round = %v, want only 1001", plans)
	}
	want := controlplane.ObjectDisposition{SourceID: "1002", Scope: "STRATEGY", Disposition: controlplane.DispositionRemoved,
		Reason: "DEPARTED_MARK", AbsentSince: absentSince.Unix(), ListedUnder: listed,
		Detail: "state=disabled departed_at=" + strconv.FormatInt(departed.Unix(), 10) + " listed_under=" + strconv.FormatInt(listed, 10) +
			" changed_at=1725000300 listed_version=1725000001 refreshed_at=" + strconv.FormatInt(next.Unix(), 10)}
	if gone := dispositionsOf(seen, controlplane.DispositionRemoved); len(gone) == 0 || gone[0] != want {
		t.Fatalf("audits after the writer's quiet round = %+v, want %+v", seen, want)
	}
}

// Round A writes its change signal and its own completion only after the
// list and the mark, seconds later, once its other indexes are written. A
// read between the two finds the mark under the round before's signal; A's
// own signal and completion, coming after, are not a later round of the
// writer - A began before it wrote the mark - and the mark waits on.
func TestTheMarkingRoundsOwnCompletionDoesNotConfirmItsMark(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")
	harness.refreshed(time.Unix(harness.signalled(), 0))

	harness.clock = harness.clock.Add(time.Minute)
	began := harness.clock
	harness.mark("1002", "disabled", began.Add(3*time.Second))
	harness.setActiveSet(`[1001]`)
	harness.clock = began.Add(4 * time.Second)
	_, seen, first := harness.settleOn("1002")
	removedNone(t, seen, "between round A's mark and its signal")
	if lookups := first[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{lookupUnconfirmed: 1}) {
		t.Fatalf("lookups between round A's mark and its signal = %v, want one that came to %s", lookups, lookupUnconfirmed)
	}

	harness.signal(began)
	harness.refreshed(began)
	harness.clock = began.Add(10 * time.Second)
	graced, seen, rounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans after round A's own signal and completion = %v, want 1002 kept", plans)
	}
	removedNone(t, seen, "after round A's own signal and completion")
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{lookupUnconfirmed: 1}) {
		t.Fatalf("lookups after round A's own signal and completion = %v, want one that came to %s", lookups, lookupUnconfirmed)
	}
}

// A writer that leaves no completion of its rounds - bk-monitor before it
// did - says nothing of a round begun after its mark, however its change
// signal moves: every mark it writes waits, and the absence leaves when the
// grace ends, as it did before marks were read.
func TestAMarkFromAWriterThatLeavesNoRoundCompletionServesTheGrace(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")

	harness.clock = harness.clock.Add(time.Minute)
	began := harness.clock
	harness.mark("1002", "disabled", began.Add(3*time.Second))
	harness.drop(began, `[1001]`)
	harness.clock = began.Add(5 * time.Second)
	absentSince := harness.clock
	_, seen, rounds := harness.settleOn("1002")
	removedNone(t, seen, "after a mark from a writer that leaves no completion")
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{lookupUnconfirmed: 1}) {
		t.Fatalf("lookups of the round that found 1002 absent = %v, want one that came to %s", lookups, lookupUnconfirmed)
	}
	for minute := 1; minute <= 3; minute++ {
		harness.clock = began.Add(time.Duration(minute) * time.Minute)
		harness.signal(harness.clock)
		_, seen, _ := harness.settleOn("1002")
		removedNone(t, seen, "as the writer's signal moves without a completion")
	}

	harness.clock = absentSince.Add(controlplane.AbsenceGracePeriod)
	gone, _, endRounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(gone.Publication); !reflect.DeepEqual(plans, []string{"1001"}) {
		t.Fatalf("plans at the grace's end = %v, want only 1001", plans)
	}
	if !reflect.DeepEqual(endRounds[0].Removals, []controlplane.StrategyRemoval{{StrategyID: "1002", Cause: controlplane.RemovalCauseGraceExpired}}) {
		t.Fatalf("removals at the grace's end = %+v, want 1002 for its grace", endRounds[0].Removals)
	}
	if endRounds[0].Removals[0].ByWriter() {
		t.Fatalf("a removal at the grace's end %+v reads as the writer's: it would wake the absent close", endRounds[0].Removals[0])
	}
}

// The mark's departed_at and the start of the writer's next round can be
// read off two of the writer's processes, two clocks. A completion less than
// two seconds after the mark is not taken for a later round; one two seconds
// after is.
func TestARoundWithinTheClockMarginOfTheMarkDoesNotConfirmIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		after  time.Duration
		lookup string
		plans  []string
	}{
		{name: "one second after the mark", after: time.Second, lookup: lookupUnconfirmed, plans: []string{"1001", "1002"}},
		{name: "two seconds after the mark", after: 2 * time.Second, lookup: controlplane.DepartedMarkRemoved, plans: []string{"1001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := newDepartedHarness(t)
			harness.settleOn("1002")
			harness.clock = harness.clock.Add(time.Minute)
			departed := harness.markedAndDropped(harness.clock)
			harness.refreshed(departed.Add(tc.after))
			settled, _, rounds := harness.settleOn("1002")
			if plans := harness.publishedPlans(settled.Publication); !reflect.DeepEqual(plans, tc.plans) {
				t.Fatalf("plans = %v, want %v", plans, tc.plans)
			}
			if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{tc.lookup: 1}) {
				t.Fatalf("lookups = %v, want one that came to %s", lookups, tc.lookup)
			}
		})
	}
}

// A read of the writer's round completion that fails tells nothing of a
// round after the mark: the marks that waited on it wait on, counted
// read_failed, and their absences serve the grace.
func TestAFailedReadOfTheWritersRoundCompletionLeavesTheMarkToTheGrace(t *testing.T) {
	harness := newDepartedHarness(t)
	harness.settleOn("1002")
	harness.clock = harness.clock.Add(time.Minute)
	harness.markedAndDropped(harness.clock)
	if err := harness.client.Del(harness.ctx, strategyRefreshedAtKey).Err(); err != nil {
		t.Fatal(err)
	}
	if err := harness.client.HSet(harness.ctx, strategyRefreshedAtKey, "not", "a second").Err(); err != nil {
		t.Fatal(err)
	}
	graced, seen, rounds := harness.settleOn("1002")
	if plans := harness.publishedPlans(graced.Publication); !reflect.DeepEqual(plans, []string{"1001", "1002"}) {
		t.Fatalf("plans with the writer's round completion unreadable = %v, want 1002 kept under the grace", plans)
	}
	removedNone(t, seen, "with the writer's round completion unreadable")
	if lookups := rounds[0].DepartedMarkLookups; !reflect.DeepEqual(lookups, map[string]int{controlplane.DepartedMarkReadFailed: 1}) {
		t.Fatalf("lookups with the writer's round completion unreadable = %v, want one that came to read_failed", lookups)
	}
}
