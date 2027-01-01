// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// ownFixture is the processes of one deployment without the link: a clock
// and a Redis they share. commands is how many it was asked since taken;
// down, while set, is what it answers with.
type ownFixture struct {
	t        *testing.T
	now      time.Time
	client   *redis.Client
	commands atomic.Int64
	down     atomic.Pointer[error]
}

func (f *ownFixture) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return f.asked(ctx)
}

func (f *ownFixture) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (f *ownFixture) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return f.asked(ctx)
}

func (f *ownFixture) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

func (f *ownFixture) asked(ctx context.Context) (context.Context, error) {
	f.commands.Add(1)
	if err := f.down.Load(); err != nil {
		return ctx, *err
	}
	return ctx, nil
}

func (f *ownFixture) fail(err error) {
	if err == nil {
		f.down.Store(nil)
		return
	}
	f.down.Store(&err)
}

func newOwnFixture(t *testing.T) *ownFixture {
	t.Helper()
	return &ownFixture{t: t, now: time.Unix(1_800_000_000, 0), client: redistest.Start(t).Client()}
}

// process is the record of a process that just started.
func (f *ownFixture) process() *Own {
	f.t.Helper()
	asked := f.client.WithContext(context.Background())
	asked.AddHook(f)
	store, err := NewOwnStore(asked, "alarmd:test")
	if err != nil {
		f.t.Fatal(err)
	}
	return NewOwn(store, func() time.Time { return f.now })
}

// ownKey is strategy 1's hash, as the design names it (019 section 4.1).
const ownKey = "alarmd:test:ownalerts:v1:t:1"

// recorded gives strategies a record that began long ago.
func (f *ownFixture) recorded(strategies ...string) {
	for _, strategy := range strategies {
		if err := f.client.HSet(context.Background(), "alarmd:test:ownalerts:v1:t:"+strategy, "_since", f.now.Add(-25*time.Hour).Unix()).Err(); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *ownFixture) entry(fingerprint string) string {
	return f.client.HGet(context.Background(), ownKey, fingerprint).Val()
}

func strategyKey(id string) StrategyKey { return StrategyKey{TenantID: "t", StrategyID: id} }

// readied has the record know the strategies a Slot of a Query Group is about
// to evaluate, each every period, as the worker's port does.
func readied(own *Own, group string, period time.Duration, strategies ...string) {
	keys := make([]StrategyKey, 0, len(strategies))
	for _, strategy := range strategies {
		keys = append(keys, strategyKey(strategy))
	}
	own.Track(period, keys...)
	own.Load(context.Background(), group, keys...)
}

// slot is a Slot of a Query Group of strategy 1's, evaluated every minute, as
// the worker runs it: the record is loaded, the events are written ahead, sent,
// acknowledged and settled.
func (f *ownFixture) slot(own *Own, group string, events ...contract.TriggerEventV1) {
	ctx := context.Background()
	readied(own, group, time.Minute, "1")
	own.Opening(ctx, events)
	own.Acknowledged(events)
	own.Settle(ctx, events)
}

// evaluated lets time pass with no round of strategy 1 lost.
func (f *ownFixture) evaluated(own *Own, d time.Duration) {
	for end := f.now.Add(d); f.now.Before(end); {
		f.now = f.now.Add(time.Minute)
		own.Track(time.Minute, strategyKey("1"))
	}
}

func (f *ownFixture) want(own *Own, fingerprint string, passes bool, why string) {
	f.t.Helper()
	if got := own.Contains("t", "1", fingerprint); got != passes {
		f.t.Fatalf("a RECOVERY of %s passes = %t, want %t: %s", fingerprint, got, passes, why)
	}
}

// at is a Level's result of an event, its priority the Level's id.
type at struct {
	level  uint32
	result string
}

const (
	abnormal    = contract.LevelResultAbnormal
	recovery    = contract.LevelResultRecovery
	unavailable = contract.LevelResultUnavailable
)

func ownTestEvent(kind, strategy, fingerprint string, levels ...at) contract.TriggerEventV1 {
	event := contract.TriggerEventV1{EventKind: kind, TenantID: "t", DedupeMD5: fingerprint,
		StrategyRef: &contract.StrategySnapshotRef{}, PlanRef: contract.RuntimePlanRefV1{StrategyID: strategy}}
	for _, level := range levels {
		if event.PrimaryLevelID == 0 && (kind == contract.TriggerEventRecovery || level.result == abnormal) {
			event.PrimaryLevelID = level.level
		}
		event.LevelResults = append(event.LevelResults, contract.LevelResultV1{LevelID: level.level, Priority: level.level, Result: level.result})
	}
	return event
}

func opens(fingerprint string, levels ...at) contract.TriggerEventV1 {
	if len(levels) == 0 {
		levels = []at{{1, abnormal}}
	}
	return ownTestEvent(contract.TriggerEventAbnormal, "1", fingerprint, levels...)
}

func recovers(fingerprint string, levels ...at) contract.TriggerEventV1 {
	if len(levels) == 0 {
		levels = []at{{1, recovery}}
	}
	return ownTestEvent(contract.TriggerEventRecovery, "1", fingerprint, levels...)
}

// The record holds exactly the alerts alarmd opened on the consumer's
// protocol: not one it did not open, not one on the Python-compatible format.
// A RECOVERY at the level the alert stands at ends it; one without that level
// keeps it for RecoveredGrace; an ABNORMAL after a RECOVERY opens the alert
// again. The evaluator-driven cases are in package trigger
// (open_alert_gate_own_test.go).
func TestOwnPassesOnlyWhatAlarmdOpenedUntilItsRecovery(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own := f.process()
	legacy := opens("compat")
	legacy.LegacyOutput = &contract.LegacyEventContext{}
	f.slot(own, "g", opens("a"), legacy)
	f.want(own, "a", true, "alarmd opened it")
	f.want(own, "b", false, "nobody opened it")
	f.want(own, "compat", false, "it is on another protocol")
	if own.Contains("t", "2", "a") {
		t.Fatal("another strategy's alert of the same fingerprint must not pass")
	}

	f.slot(own, "g", recovers("a", at{1, unavailable}))
	f.now = f.now.Add(RecoveredGrace)
	f.want(own, "a", true, "it is within the grace after a RECOVERY without its level")
	f.now = f.now.Add(time.Second)
	f.want(own, "a", false, "the grace is over")
	own.Settle(context.Background(), []contract.TriggerEventV1{recovers("a")})
	if got := f.entry("a"); got != "" {
		t.Fatalf("past the grace the entry is %q, want it removed", got)
	}

	f.slot(own, "g", opens("a"))
	f.slot(own, "g", recovers("a"))
	f.want(own, "a", false, "a RECOVERY at its level ended it")

	f.slot(own, "g", opens("a"))
	f.slot(own, "g", recovers("a", at{1, unavailable}))
	f.slot(own, "g", opens("a"))
	f.now = f.now.Add(2 * RecoveredGrace)
	f.want(own, "a", true, "an ABNORMAL after the RECOVERY opened it again, with no grace running")

	// A close for its series' absence ends the alert at every level, the
	// standing one not among those it names.
	gone := recovers("a", at{2, recovery})
	gone.LevelResults[0].DecisionWindow.Recovery.EndedBy = contract.RecoveryEndedBySeriesAbsent
	f.slot(own, "g", gone)
	f.want(own, "a", false, "its series is gone, whatever level it stands at")
}

// An owner killed at any point leaves its alerts to the next one, which knows
// nothing but the Redis: killed before the broker had the ABNORMAL, after it,
// and with its RECOVERY taken and not yet settled the alert passes; settled,
// it is held.
func TestTheNextOwnerKnowsTheAlertsOfOneThatWasKilled(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	next := func() *Own {
		own := f.process()
		readied(own, "g", time.Minute, "1")
		return own
	}
	killed := f.process()
	killed.Load(ctx, "g", strategyKey("1"))
	killed.Opening(ctx, []contract.TriggerEventV1{opens("a")})
	f.want(next(), "a", true, "the ABNORMAL may have been sent")
	if got, want := f.entry("a"), "1,1,1800000000,0"; got != want {
		t.Fatalf("the alert's entry = %q, want %q: level, priority, last sent, no grace", got, want)
	}
	killed.Acknowledged([]contract.TriggerEventV1{opens("a")})
	f.want(next(), "a", true, "the ABNORMAL was sent")
	killed.Acknowledged([]contract.TriggerEventV1{recovers("a")})
	f.want(next(), "a", true, "its end was not written: one RECOVERY too many, and never none")
	killed.Settle(ctx, []contract.TriggerEventV1{recovers("a")})
	f.want(next(), "a", false, "its end was written")
	if ttl := f.client.TTL(ctx, ownKey).Val(); ttl <= 7*24*time.Hour-time.Minute || ttl > 7*24*time.Hour {
		t.Fatalf("the record's life = %v, want 7 days", ttl)
	}

	// What the next owner takes is the alert as it stood: raised to level 1,
	// a RECOVERY at level 2 alone starts its grace, which runs on at the
	// owner after it.
	killed = f.process()
	f.slot(killed, "g", opens("b", at{2, abnormal}))
	f.slot(killed, "g", opens("b", at{1, abnormal}, at{2, abnormal}))
	second := next()
	f.slot(second, "g", recovers("b", at{2, recovery}))
	f.want(second, "b", true, "it stands at level 1")
	f.now = f.now.Add(RecoveredGrace - time.Minute)
	third := next()
	f.want(third, "b", true, "a minute of its grace is left")
	f.now = f.now.Add(2 * time.Minute)
	f.want(third, "b", false, "the grace began at the owner before")
}

// A strategy keeps its alerts between its Slots however far apart they are,
// evaluated rarely or its rounds lost.
func TestAnAlertOutlivesTheTimeBetweenTheSlotsOfAStrategyEvaluatedRarely(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own := f.process()
	f.slot(own, "g", opens("a"))
	for _, period := range []time.Duration{11 * time.Minute, time.Hour, 24 * time.Hour, 72 * time.Hour} {
		f.now = f.now.Add(period)
		own.Track(time.Minute, strategyKey("another"))
		readied(own, "g", time.Minute, "1")
		f.want(own, "a", true, fmt.Sprintf("its strategy was only not due for %v", period))
	}
}

// The grace after a RECOVERY without the standing level is rounds for the
// standing level's own RECOVERY to come: for a strategy evaluated every hour
// its next rounds, not thirty minutes that end before the first of them. Of
// its items the one evaluated least often says how long.
func TestTheGraceOfAStrategyOfALongPeriodSpansItsNextRounds(t *testing.T) {
	for _, test := range []struct {
		periods      []time.Duration
		within, past time.Duration
	}{
		{periods: []time.Duration{time.Minute}, within: 29 * time.Minute, past: 31 * time.Minute},
		{periods: []time.Duration{time.Hour}, within: 3*time.Hour + time.Minute, past: 4*time.Hour + time.Minute},
		{periods: []time.Duration{24 * time.Hour, time.Minute}, within: 72*time.Hour + time.Minute, past: 96*time.Hour + time.Minute},
	} {
		t.Run(fmt.Sprint(test.periods), func(t *testing.T) {
			f := newOwnFixture(t)
			f.recorded("1")
			own := f.process()
			for _, period := range test.periods {
				readied(own, "g", period, "1")
			}
			events := []contract.TriggerEventV1{opens("a", at{1, abnormal}), recovers("a", at{2, recovery})}
			own.Acknowledged(events)
			own.Settle(context.Background(), events)
			start := f.now
			f.now = start.Add(test.within)
			own.Track(time.Minute, strategyKey("another"))
			f.want(own, "a", true, "its rounds are not over")
			f.now = start.Add(test.past)
			f.want(own, "a", false, "its rounds are over")
		})
	}
}

// The items of a strategy are evaluated in several processes, each every
// period of its own. The grace of an alert of one evaluated every hour is that
// hour's in every one of them: a process that evaluates another every minute
// neither ends it nor takes it out of the record.
func TestAGraceIsAsLongInEveryProcess(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	hourly, minutely := f.process(), f.process()
	readied(hourly, "g1", time.Hour, "1")
	events := []contract.TriggerEventV1{opens("a", at{1, abnormal}), recovers("a", at{2, recovery})}
	hourly.Opening(context.Background(), events)
	hourly.Acknowledged(events)
	hourly.Settle(context.Background(), events)
	for range 3 * 60 {
		f.now = f.now.Add(time.Minute)
		f.slot(minutely, "g2", opens("b"))
	}
	next := f.process()
	readied(next, "g1", time.Hour, "1")
	f.want(next, "a", true, "three hours into a grace of four, whoever read the record meanwhile")
	f.now = f.now.Add(time.Hour + time.Minute)
	f.slot(minutely, "g2")
	if entry := f.entry("a"); entry != "" {
		t.Fatalf("the entry is still %q after the grace", entry)
	}
}

// A strategy its Query Group evaluates no more, though the Query Group stays,
// is let go of.
func TestAStrategyNoLongerEvaluatedIsLetGoOf(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1", "2")
	own := f.process()
	f.slot(own, "g", opens("a"))
	own.Import("g", []OwnRecord{{TenantID: "t", StrategyID: "2", Fingerprint: "handed", LevelID: 1, LevelPriority: 1, LastSentMs: f.now.UnixMilli()}})
	for range 49 {
		f.now = f.now.Add(time.Hour)
		readied(own, "g", time.Minute, "3")
	}
	if stats := own.Stats(); stats.Known != 1 {
		t.Fatalf("%d alerts held two days on, want the one alone whose strategy has yet to be evaluated here", stats.Known)
	}
	if f.entry("a") == "" {
		t.Fatal("it is another process's now: the record keeps it")
	}
}

// An alert that only repeats its ABNORMAL asks nothing of the Redis, Slot
// after Slot, and is written once a day; one that changes level is written
// then.
func TestARepeatedAbnormalIsWrittenOnceADay(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own := f.process()
	f.slot(own, "g", opens("a", at{2, abnormal}))
	f.commands.Store(0)
	for range 100 {
		f.now = f.now.Add(time.Minute)
		f.slot(own, "g", opens("a", at{2, abnormal}))
	}
	if got := f.commands.Load(); got != 0 {
		t.Fatalf("100 Slots repeating an ABNORMAL asked the Redis %d times, want none", got)
	}
	f.slot(own, "g", opens("a", at{1, abnormal}))
	if got, want := f.entry("a"), fmt.Sprintf("1,1,%d,0", f.now.Unix()); got != want || f.commands.Load() != 1 {
		t.Fatalf("raised to level 1: entry %q in %d round trips, want %q in one", got, f.commands.Load(), want)
	}
	for range 24 * 6 {
		f.now = f.now.Add(10 * time.Minute)
		f.slot(own, "g", opens("a", at{1, abnormal}))
	}
	if got, want := f.entry("a"), fmt.Sprintf("1,1,%d,0", f.now.Unix()); got != want {
		t.Fatalf("a day later: entry %q, want %q", got, want)
	}
}

// Moved away and back, a Query Group's alerts are what the owner between left:
// the one it ended is held here, the one it opened passes.
func TestAQueryGroupThatComesBackIsReadAgain(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	a, b := f.process(), f.process()
	f.slot(a, "g", opens("ended"), opens("kept"))
	if !a.Leave(context.Background(), "g") {
		t.Fatal("nothing was unwritten: all of it must have landed")
	}
	b.TakenOver("g")
	f.slot(b, "g", recovers("ended"), opens("opened"))
	b.Leave(context.Background(), "g")
	a.TakenOver("g")
	f.slot(a, "g")
	f.want(a, "ended", false, "the owner between ended it")
	f.want(a, "opened", true, "the owner between opened it")
	f.want(a, "kept", true, "it is still open")

	// Taken from here without this process letting go of it - its lease ran
	// out - and back.
	f.slot(b, "g", recovers("kept"))
	a.TakenOver("g")
	f.slot(a, "g")
	f.want(a, "kept", false, "the owner between ended it, unknown to this process until it read")
}

// An owner that lost its lease with its RECOVERY on the way ends the alert it
// knew, not the one the next owner opened since: removing that would leave it
// to no one.
func TestALateRemovalLeavesTheAlertAnotherOwnerOpenedSince(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	a, b := f.process(), f.process()
	f.slot(a, "g", opens("a"))
	a.Acknowledged([]contract.TriggerEventV1{recovers("a")})

	f.now = f.now.Add(time.Minute)
	b.TakenOver("g")
	f.slot(b, "g", recovers("a"))
	f.now = f.now.Add(time.Minute)
	f.slot(b, "g", opens("a"))

	a.Settle(ctx, []contract.TriggerEventV1{recovers("a")})
	if got, want := f.entry("a"), fmt.Sprintf("1,1,%d,0", f.now.Unix()); got != want {
		t.Fatalf("after the late removal the entry is %q, want the next owner's %q", got, want)
	}
	c := f.process()
	c.Load(ctx, "g", strategyKey("1"))
	f.want(c, "a", true, "it is open since the second owner opened it")
}

// A strategy with no record may have alerts from before it: each series'
// RECOVERY passes once in the record's first day, counted by the broker's
// taking it - one sent again after a failed Slot passes - and an alert opened
// in it is known as any other. The day over, nothing unknown passes.
func TestWithoutARecordEverySeriesRecoveryPassesOnceForADay(t *testing.T) {
	f := newOwnFixture(t)
	own := f.process()
	f.slot(own, "g")
	if since := f.entry("_since"); since != "1800000000" {
		t.Fatalf("the record began at %q, want now", since)
	}
	f.want(own, "a", true, "it may have been open before the record")
	f.want(own, "a", true, "the RECOVERY was not taken: the Slot is run again")
	f.slot(own, "g", recovers("a"))
	f.want(own, "a", false, "its RECOVERY was taken")
	f.want(own, "b", true, "its RECOVERY was not said yet")

	// A RECOVERY that leaves a level out may not have ended the alert: the
	// next ones pass until one says every level, or for the grace.
	f.slot(own, "g", recovers("c", at{1, unavailable}, at{2, recovery}), recovers("d", at{1, unavailable}, at{2, recovery}))
	f.want(own, "c", true, "level 1 did not recover")
	f.slot(own, "g", recovers("c", at{1, recovery}, at{2, recovery}))
	f.want(own, "c", false, "every level recovered")
	f.now = f.now.Add(RecoveredGrace + time.Second)
	f.want(own, "d", false, "its grace is over")

	f.now = f.now.Add(23 * time.Hour)
	f.slot(own, "g")
	f.want(own, "b", true, "the day is not over")
	f.now = f.now.Add(time.Hour)
	f.want(own, "b", false, "the day is over")

	// The day is the record's, not a process's.
	late := f.process()
	late.Load(context.Background(), "g", strategyKey("1"))
	f.want(late, "b", false, "the record began more than a day ago")
	if got := own.Stats().Outcomes[OwnPassedUnknown]; got != 3 {
		t.Fatalf("passed unknown %d times, want 3: a, c and d once each", got)
	}
}

// A record that does not read passes nothing this process does not know, and
// is read again at the next Slot; the alerts it knows pass. A daily read that
// fails changes nothing.
func TestARecordThatDoesNotReadHoldsUntilItDoes(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	f.slot(f.process(), "g", opens("a"))

	own := f.process()
	f.fail(errors.New("unanswered"))
	own.Load(ctx, "g", strategyKey("1"))
	f.want(own, "a", false, "nothing is known of it yet, and its next Slot says RECOVERY again")
	f.fail(nil)
	own.Load(ctx, "g", strategyKey("1"))
	f.want(own, "a", true, "the record was read at the next Slot")

	f.evaluated(own, 24*time.Hour)
	f.fail(errors.New("unanswered"))
	own.Load(ctx, "g", strategyKey("1"))
	f.want(own, "a", true, "a daily read that failed takes nothing away")
	f.want(own, "b", false, "and makes nothing unknown")
	if got := own.Stats().Outcomes[OwnReadFailed]; got != 2 {
		t.Fatalf("read_failed = %d, want 2", got)
	}
}

// A Redis that does not answer is asked once by a Slot, however many
// strategies it has; one that answers with an error is asked for each.
func TestASlotWaitsOnceForARedisThatDoesNotAnswer(t *testing.T) {
	keys := []StrategyKey{strategyKey("1"), strategyKey("2"), strategyKey("3")}
	for name, test := range map[string]struct {
		err  error
		want int64
	}{"unanswered": {context.DeadlineExceeded, 1}, "refused": {ownServerError("OOM command not allowed"), 3}} {
		f := newOwnFixture(t)
		own := f.process()
		f.fail(test.err)
		own.Load(context.Background(), "g", keys...)
		if got := f.commands.Load(); got != test.want {
			t.Fatalf("%s: a Slot of 3 strategies asked %d times, want %d", name, got, test.want)
		}
		f.fail(nil)
		own.Load(context.Background(), "g", keys...)
		if stats := own.Stats(); stats.Outcomes[OwnAbsent] != 3 || stats.Outcomes[OwnReadFailed] != 3 {
			t.Fatalf("%s: then read %v, want each strategy failed once and read at the next Slot", name, stats.Outcomes)
		}
	}
}

type ownServerError string

func (err ownServerError) Error() string { return string(err) }

func (ownServerError) RedisError() {}

// A write that does not land stops nothing and is not lost: it is made again
// once the events were taken, then at the strategy's next Slot. Still
// unwritten as the Query Group leaves, it is given up, and Leave says so.
func TestAWriteThatDoesNotLandIsMadeAgain(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	own := f.process()
	own.Load(ctx, "g", strategyKey("1"))
	f.fail(errors.New("unanswered"))
	own.Opening(ctx, []contract.TriggerEventV1{opens("a")})
	own.Acknowledged([]contract.TriggerEventV1{opens("a")})
	f.want(own, "a", true, "this process knows it")
	if stats := own.Stats(); stats.Unwritten != 1 || stats.Outcomes[OwnWriteFailed] != 1 || f.entry("a") != "" {
		t.Fatalf("after a failed write: %+v and entry %q, want it counted and unwritten", stats, f.entry("a"))
	}
	f.fail(nil)
	own.Settle(ctx, []contract.TriggerEventV1{opens("a")})
	if stats := own.Stats(); stats.Unwritten != 0 || stats.Outcomes[OwnWritten] != 1 || f.entry("a") == "" {
		t.Fatalf("once the events were taken: %+v and entry %q, want it written", stats, f.entry("a"))
	}

	f.fail(errors.New("unanswered"))
	f.slot(own, "g", recovers("a"), opens("b"))
	f.fail(nil)
	own.Load(ctx, "g", strategyKey("1"))
	if a, b := f.entry("a"), f.entry("b"); a != "" || b == "" {
		t.Fatalf("at the next Slot the entries are %q and %q, want a removed and b written", a, b)
	}

	f.fail(errors.New("unanswered"))
	f.slot(own, "g", opens("c"))
	if own.Leave(ctx, "g") {
		t.Fatal("c did not land: Leave must say so")
	}
	if stats := own.Stats(); stats.Outcomes[OwnGivenUp] != 1 || stats.Known != 0 || stats.Unwritten != 0 {
		t.Fatalf("left with c unwritten: %+v, want it given up and nothing held", stats)
	}
}

// An alert changed while its write is on the way is written again as it is
// then, and a removal after it names the entry that landed.
func TestAnAlertChangedDuringItsWriteIsWrittenAsItIsThen(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	own := f.process()
	own.Load(ctx, "g", strategyKey("1"))
	during := &duringPipeline{do: func() { own.Acknowledged([]contract.TriggerEventV1{recovers("a")}) }}
	own.store.client.(*redis.Client).AddHook(during)
	own.Opening(ctx, []contract.TriggerEventV1{opens("a")})
	if stats := own.Stats(); f.entry("a") == "" || stats.Unwritten != 1 {
		t.Fatalf("ended as it was written: entry %q, %+v, want it there and its removal unwritten", f.entry("a"), stats)
	}
	own.Settle(ctx, []contract.TriggerEventV1{recovers("a")})
	if got := f.entry("a"); got != "" || own.Stats().Unwritten != 0 {
		t.Fatalf("settled: entry %q, want it removed", got)
	}
}

// duringPipeline runs do once, as a pipeline is about to be sent.
type duringPipeline struct {
	ran atomic.Bool
	do  func()
}

func (*duringPipeline) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (*duringPipeline) AfterProcess(context.Context, redis.Cmder) error { return nil }

func (d *duringPipeline) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	if d.ran.CompareAndSwap(false, true) {
		d.do()
	}
	return ctx, nil
}

func (*duringPipeline) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

// The daily read removes the alerts nothing was said of for 30 days and the
// ones whose grace is over, from the record as from the process, and keeps
// the rest.
func TestTheDailyReadRemovesWhatIsOver(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	day := 24 * time.Hour
	fields := map[string]any{
		"silent": fmt.Sprintf("1,1,%d,0", f.now.Add(-30*day-time.Second).Unix()),
		"kept":   fmt.Sprintf("1,1,%d,0", f.now.Add(-30*day+time.Hour).Unix()),
		"over":   fmt.Sprintf("1,1,%d,%d", f.now.Add(-day).Unix(), f.now.Add(-time.Second).Unix()),
		"grace":  fmt.Sprintf("1,1,%d,%d", f.now.Add(-day).Unix(), f.now.Add(time.Minute).Unix()),
	}
	if err := f.client.HSet(context.Background(), ownKey, fields).Err(); err != nil {
		t.Fatal(err)
	}
	own := f.process()
	f.slot(own, "g")
	for fingerprint, open := range map[string]bool{"silent": false, "kept": true, "over": false, "grace": true} {
		f.want(own, fingerprint, open, "the daily read's word")
		if there := f.entry(fingerprint) != ""; there != open {
			t.Fatalf("%s is in the record = %t, want %t", fingerprint, there, open)
		}
	}
	f.now = f.now.Add(day)
	f.slot(own, "g")
	f.want(own, "kept", false, "it has been silent for 30 days since")
	if got := own.Stats().Outcomes[OwnExpired]; got != 2 {
		t.Fatalf("expired = %d, want 2", got)
	}
}

// A grace over in a process that only read the alert does not remove the one
// another Query Group's owner opened again since.
func TestAGraceOverHereRemovesNothingAnotherProcessOpened(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	theirs, ours := f.process(), f.process()
	f.slot(theirs, "g1", opens("a"))
	f.slot(theirs, "g1", recovers("a", at{1, unavailable}))
	f.slot(ours, "g2")
	f.now = f.now.Add(time.Minute)
	f.slot(theirs, "g1", opens("a"))
	f.now = f.now.Add(RecoveredGrace)
	f.slot(ours, "g2", opens("b"))
	if f.entry("a") == "" {
		t.Fatal("g2's owner removed the alert g1's owner has open")
	}
}

// An entry that does not read is an open alert: it passes, ends with the
// first RECOVERY at every level, and is gone from the record then.
func TestAnUnreadableEntryIsAnOpenAlert(t *testing.T) {
	for _, value := range []string{"", "1,1,x,0", "1,1,1800000000", "-1,1,1800000000,0"} {
		f := newOwnFixture(t)
		f.recorded("1")
		if err := f.client.HSet(context.Background(), ownKey, "a", value).Err(); err != nil {
			t.Fatal(err)
		}
		own := f.process()
		f.slot(own, "g")
		f.want(own, "a", true, "its entry is there")
		f.slot(own, "g", recovers("a", at{1, recovery}, at{2, recovery}))
		f.want(own, "a", false, "every level recovered")
		if exists := f.client.HExists(context.Background(), ownKey, "a").Val(); exists {
			t.Fatalf("%q: the entry is still there after its RECOVERY", value)
		}
	}
}

// What the version before hands over in the ledger is an alert as it held it,
// and lands in the Redis at the strategy's first Slot here, or as the Query
// Group leaves before one: the owner after it needs no ledger. One the record
// holds from a later ABNORMAL is kept, and what is exported reads back.
func TestAlertsHandedOverInALedgerAreKeptInTheRecord(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	previous := f.process()
	previous.Acknowledged([]contract.TriggerEventV1{opens("a", at{2, abnormal}), opens("a", at{1, abnormal}), opens("b"),
		recovers("b", at{2, recovery}), ownTestEvent(contract.TriggerEventAbnormal, "2", "c", at{1, abnormal})})
	records := previous.Export([]StrategyKey{strategyKey("1")})
	if len(records) != 2 || f.entry("a") != "" {
		t.Fatalf("exported %+v with entry %q, want strategy 1's two alerts, in no Redis", records, f.entry("a"))
	}
	for _, record := range records {
		// When it recovered, for a version before 019 to count its own grace from.
		if want := map[string]int64{"a": 0, "b": f.now.UnixMilli()}[record.Fingerprint]; record.RecoveredAtMs != want {
			t.Fatalf("%s is exported as recovered at %d, want %d", record.Fingerprint, record.RecoveredAtMs, want)
		}
	}

	f.now = f.now.Add(time.Minute)
	for _, leaves := range []bool{true, false} {
		f.client.HDel(ctx, ownKey, "a", "b")
		next := f.process()
		if taken := next.Import("g", records); taken != 2 {
			t.Fatalf("took %d alerts, want 2", taken)
		}
		f.want(next, "a", true, "it was handed over")
		if leaves {
			if !next.Leave(ctx, "g") {
				t.Fatal("the alerts taken must land as the Query Group leaves")
			}
		} else {
			next.Load(ctx, "g", strategyKey("1"))
		}
		if a, b := f.entry("a"), f.entry("b"); a != "1,1,1800000000,0" || b != "1,1,1800000000,0" {
			t.Fatalf("leaves %t: the entries are %q and %q, want both, a at level 1", leaves, a, b)
		}
		if !leaves {
			// b's grace is counted here, by how often its series is judged.
			readied(next, "g", time.Hour, "1")
			f.slot(next, "g", recovers("b", at{2, recovery}))
			if got, want := f.entry("b"), fmt.Sprintf("1,1,1800000000,%d", f.now.Add(4*time.Hour).Unix()); got != want {
				t.Fatalf("b's entry is %q, want %q: a grace of four of its rounds", got, want)
			}
		}
	}

	f.client.HDel(ctx, ownKey, "a", "b")
	later := f.process()
	f.slot(later, "g", opens("a", at{2, abnormal}))
	if taken := later.Import("g", records); taken != 1 {
		t.Fatalf("took %d alerts, want only b: a was sent here later", taken)
	}
}

// Two Query Groups of one strategy, on one process, leave each other's alerts
// alone; one leaving keeps the strategy for the other.
func TestTwoQueryGroupsOfAStrategyShareItsRecord(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own := f.process()
	f.slot(own, "g1", opens("a"))
	f.slot(own, "g2", opens("b"))
	own.Leave(context.Background(), "g1")
	f.want(own, "b", true, "g2 is still here")
	own.Leave(context.Background(), "g2")
	if stats := own.Stats(); stats.Known != 0 {
		t.Fatalf("both left: %d alerts held, want none", stats.Known)
	}

	// Side by side, every write lands as the last change left it.
	own = f.process()
	var running sync.WaitGroup
	for _, group := range []string{"g1", "g2", "g3", "g4"} {
		running.Add(1)
		go func() {
			defer running.Done()
			for round := range 50 {
				events := []contract.TriggerEventV1{opens(group + "-open"), opens(group + "-ended")}
				if round%2 == 1 {
					events = []contract.TriggerEventV1{opens(group + "-open"), recovers(group + "-ended")}
				}
				f.slot(own, group, events...)
			}
		}()
	}
	running.Wait()
	for _, group := range []string{"g1", "g2", "g3", "g4"} {
		if f.entry(group+"-open") == "" || f.entry(group+"-ended") != "" {
			t.Fatalf("%s: open %q, ended %q, want the first alone in the record", group, f.entry(group+"-open"), f.entry(group+"-ended"))
		}
	}
	if stats := own.Stats(); stats.Unwritten != 0 {
		t.Fatalf("%d alerts unwritten after every Slot settled", stats.Unwritten)
	}
}

// A strategy one Query Group here has read is read again for another that
// comes from elsewhere, whose alerts this process does not know, and until
// that read succeeds.
func TestAQueryGroupTakenOverIsReadWhateverTheOthersOfItsStrategyRead(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own, before := f.process(), f.process()
	f.slot(own, "g2")
	f.slot(before, "g1", opens("a"))
	own.TakenOver("g1")
	f.fail(errors.New("unanswered"))
	f.slot(own, "g1")
	f.want(own, "a", false, "the record did not read")
	f.fail(nil)
	f.slot(own, "g1")
	f.want(own, "a", true, "g1's last owner opened it")
}

// A strategy that left its Query Group and came back - an edit undone - was
// another owner's meanwhile, though the Query Group stayed here: its record is
// read again.
func TestAStrategyThatWasAwayFromItsQueryGroupIsReadAgain(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own, other := f.process(), f.process()
	f.slot(own, "g", opens("ended"), opens("kept"))
	f.slot(other, "edited", recovers("ended"), opens("opened"))
	f.now = f.now.Add(11 * time.Minute)
	readied(own, "g", time.Minute, "1")
	f.want(own, "ended", false, "the owner between ended it")
	f.want(own, "opened", true, "the owner between opened it")
	f.want(own, "kept", true, "it is still open")
}

// A record the Redis lost is written again from what this process holds, by
// its next change and its daily read, with the record's life; what this
// process knows stays known, and the next owner has a record that begins now.
func TestARecordTheRedisLostIsWrittenAgain(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	own := f.process()
	f.slot(own, "g", opens("a"))
	f.client.Del(ctx, ownKey)
	f.slot(own, "g", opens("b"))
	if ttl := f.client.TTL(ctx, ownKey).Val(); f.entry("b") == "" || ttl <= 0 {
		t.Fatalf("b's entry is %q and the record's life %v, want both", f.entry("b"), ttl)
	}
	f.evaluated(own, 24*time.Hour)
	f.slot(own, "g")
	if a, b := f.entry("a"), f.entry("b"); a == "" || b == "" {
		t.Fatalf("after the daily read the entries are %q and %q, want both", a, b)
	}
	f.want(own, "c", false, "this process read the record before it was lost")
	next := f.process()
	next.Load(ctx, "g", strategyKey("1"))
	f.want(next, "a", true, "it is in the record")
	f.want(next, "c", true, "the record begins now: it may have been in the one lost")
}

// Of two writes of a strategy at once, the one that began later lands later.
func TestTheWritesOfAStrategyLandInTheirOrder(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	ctx := context.Background()
	own := f.process()
	own.Load(ctx, "g", strategyKey("1"))
	landed := make(chan struct{})
	own.store.client.(*redis.Client).AddHook(&duringPipeline{do: func() {
		raised := []contract.TriggerEventV1{opens("a", at{1, abnormal})}
		own.Acknowledged(raised)
		go func() { own.Settle(ctx, raised); close(landed) }()
		// The second is not to land while the first is on its way: given the
		// time to, it does not.
		select {
		case <-landed:
		case <-time.After(200 * time.Millisecond): // fixed-wait: the time a second write not held back would land in; nothing says it is held back
		}
	}})
	own.Opening(ctx, []contract.TriggerEventV1{opens("a", at{2, abnormal})})
	<-landed
	if got, want := f.entry("a"), "1,1,1800000000,0"; got != want || own.Stats().Unwritten != 0 {
		t.Fatalf("the entry is %q, want the later %q", got, want)
	}
}

// More alerts than a command carries go in several, and come back whole.
func TestAStrategyWithMoreAlertsThanACommandCarries(t *testing.T) {
	f := newOwnFixture(t)
	f.recorded("1")
	own := f.process()
	var opened, ended []contract.TriggerEventV1
	for i := range 2500 {
		fingerprint := fmt.Sprintf("%032x", i)
		opened, ended = append(opened, opens(fingerprint)), append(ended, recovers(fingerprint))
	}
	f.slot(own, "g", opened...)
	next := f.process()
	next.Load(context.Background(), "g", strategyKey("1"))
	if got := next.Stats().Known; got != 2500 {
		t.Fatalf("the next owner knows %d alerts, want 2500", got)
	}
	f.slot(next, "g", ended...)
	if fields := f.client.HKeys(context.Background(), ownKey).Val(); strings.Join(fields, ",") != "_since" {
		t.Fatalf("all ended: %d fields left, want the start alone", len(fields))
	}
}

// The removal, each way a script meets a server: the entry that is still the
// one named goes, the other stays.
func TestTheRemovalScriptRunsAsTheStoreCallsIt(t *testing.T) {
	stands := ownRecord{standing: standingLevel{1, 1}, lastSent: time.Unix(1_800_000_000, 0), kept: time.Unix(1_800_000_000, 0)}
	redistest.CheckScriptSite(t, redistest.ScriptSite{
		Prepare: func(t *testing.T, client *redis.Client) {
			if err := client.HSet(context.Background(), ownKey, "a", "1,1,1800000000,0", "b", "1,1,1800000060,0").Err(); err != nil {
				t.Fatal(err)
			}
		},
		Call: func(client *redis.Client) error {
			store, err := NewOwnStore(client, "alarmd:test")
			if err != nil {
				return err
			}
			return store.write(context.Background(), strategyKey("1"), nil, map[string]string{"a": stands.entry(), "b": stands.entry()})
		},
		Written: func(t *testing.T, client *redis.Client) {
			if got := client.HGetAll(context.Background(), ownKey).Val(); len(got) != 1 || got["b"] != "1,1,1800000060,0" {
				t.Fatalf("left %v, want b alone: its entry is another's", got)
			}
		},
	})
}
