// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

// The read hold across more than one cutover: a seed refused before it takes, and a lease confirmed behind the record.
// The acceptance asks, for each cutover: the successor takes its predecessor's hold
// (read_hold_predecessor_total{reason="inherited"} +1, record_unreadable / record_open / record_corrupt +0), no
// ownership_rejected, no CONTENT_SCOPE_MOVED refusal, and no freeze at the bound (MaxHold).

// counterOrZero is a counter's value as /metrics serves it, zero for a series not served.
func counterOrZero(t *testing.T, recorder *metric.Recorder, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, sample := range family.Metric {
			if sampleHasLabels(sample, labels) && sample.Counter != nil {
				return sample.Counter.GetValue()
			}
		}
	}
	return 0
}

// cutoverCounts is what the acceptance reads across cutovers, from /metrics and from the read hold controller.
type cutoverCounts struct {
	served    map[string]float64 // alarmd_read_hold_predecessor_total by reason
	stats     map[string]uint64  // the controller's own predecessor counts
	degraded  map[string]float64 // alarmd_read_hold_degraded_total by reason
	rejected  float64            // alarmd_run_one_return_total{outcome="ownership_rejected"}
	movedSeen int                // observations whose reason is CONTENT_SCOPE_MOVED
}

func readCutoverCounts(t *testing.T, f *cutoverStallFixture) cutoverCounts {
	t.Helper()
	counts := cutoverCounts{served: map[string]float64{}, stats: map[string]uint64{}, degraded: map[string]float64{}}
	stats := f.bundle.dependencies.ReadHolds.controller.Stats()
	for _, reason := range readhold.PredecessorReasons {
		counts.served[reason] = counterOrZero(t, f.recorder, "alarmd_read_hold_predecessor_total", map[string]string{"reason": reason})
		counts.stats[reason] = stats.Predecessors[reason]
	}
	for _, reason := range []string{readhold.DegradedSpecUnreadable, readhold.DegradedPreviousUnreadable,
		readhold.DegradedPredecessorsUnreadable, readhold.DegradedSpecRejected, readhold.DegradedCloseFailed,
		readhold.DegradedStaleSegment, readhold.DegradedHoldFailed, readhold.DegradedRecordUnreadable} {
		counts.degraded[reason] = counterOrZero(t, f.recorder, "alarmd_read_hold_degraded_total", map[string]string{"reason": reason})
	}
	counts.rejected = counterOrZero(t, f.recorder, "alarmd_run_one_return_total", map[string]string{"outcome": "ownership_rejected"})
	for _, observation := range f.observed() {
		if string(observation.ReasonCode) == "CONTENT_SCOPE_MOVED" || strings.Contains(string(observation.ReasonCode), "CONTENT_SCOPE_MOVED") {
			counts.movedSeen++
		}
	}
	return counts
}

// wantOneMoreInheritedEach wants, between before and after, exactly inherited more inherited predecessors and nothing
// else: no record_open, record_corrupt or record_unreadable, no degraded freeze, no ownership_rejected and no
// CONTENT_SCOPE_MOVED, both as /metrics serves it and as the controller counts it.
func wantInheritedOnly(t *testing.T, before, after cutoverCounts, inherited int) {
	t.Helper()
	for _, reason := range readhold.PredecessorReasons {
		want := 0
		if reason == readhold.PredecessorInherited {
			want = inherited
		}
		if got := int(after.stats[reason] - before.stats[reason]); got != want {
			t.Errorf("controller predecessors %s +%d, want +%d (before %v after %v)", reason, got, want, before.stats, after.stats)
		}
		if got := int(after.served[reason] - before.served[reason]); got != want {
			t.Errorf("/metrics read_hold_predecessor_total{reason=%q} +%d, want +%d (before %v after %v)", reason, got, want,
				before.served, after.served)
		}
	}
	for reason, value := range after.degraded {
		if value != before.degraded[reason] {
			t.Errorf("read_hold_degraded_total{reason=%q} %v -> %v, want no degraded freeze", reason, before.degraded[reason], value)
		}
	}
	if after.rejected != before.rejected {
		t.Errorf("run_one_return_total{outcome=ownership_rejected} %v -> %v, want unchanged", before.rejected, after.rejected)
	}
	if after.movedSeen != before.movedSeen {
		t.Errorf("CONTENT_SCOPE_MOVED observations %d -> %d, want none", before.movedSeen, after.movedSeen)
	}
}

// moveAgain edits strategy 1001 once more at the clock's second (the cutover's boundary), as editQuery did the first
// time, and opens the group its Plan moved to; groups already seen are not the one it moved to.
func (fixture *predecessorWaitFixture) moveAgain(updateTime int64, edit func(first map[string]any),
	seen ...execution.QueryGroupIdentity) execution.EvaluationTime {
	fixture.t.Helper()
	ctx := context.Background()
	boundary := execution.EvaluationTime(fixture.now().Unix())
	installEditedStrategies(fixture.t, ctx, fixture.redisClient, updateTime, edit)
	fixture.clock.Store(int64(boundary) * 1000)
	for round := 0; round < 2; round++ {
		if err := fixture.bundle.refreshAndReconcile(ctx, true); err != nil {
			fixture.t.Fatal(err)
		}
	}
	var moved execution.QueryGroupIdentity
	for _, candidate := range fixture.bundle.queryGroups {
		known := false
		for _, qg := range seen {
			known = known || qg == candidate
		}
		if known {
			continue
		}
		schedule, err := fixture.production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, candidate)
		if err == nil && len(schedule.Plans) == 1 && schedule.Plans[0].Key() == fixture.initialSchedule.Plans[0].Key() {
			moved = candidate
		}
	}
	if moved == "" {
		fixture.t.Fatal("the second edit did not move the Plan to a new Query Group")
	}
	fixture.next = moved
	fixture.queryGroup = moved
	fixture.runner = settledRunner(fixture.t, fixture.bundle, moved)
	return boundary
}

// holdNextSlotWith40sArrival makes the group now running (fixture.next) hold its reads 39.5 s, as the fixture's first
// group does, and freezes its next Slot with that hold and runs it to its end: the group then closes, on its
// release, a record that says 39.5 s for that Slot. It makes that group the predecessor of the next move.
func (fixture *predecessorWaitFixture) holdNextSlotWith40sArrival(last execution.EvaluationTime) {
	fixture.t.Helper()
	ctx := context.Background()
	holds := fixture.bundle.dependencies.ReadHolds
	progress := fixture.progress(ctx)
	if progress.LastCompletion == nil || progress.LastCompletion.Slot != last {
		fixture.t.Fatalf("the group's last completion %+v, want Slot %d", progress.LastCompletion, last)
	}
	if err := holds.controller.Observe(ctx, readhold.Evidence{Contract: progress.LastCompletion.Contract, ArrivalAge: 40 * time.Second,
		Rung: lookback.RungNames[0], Buckets: []int64{int64(last)}}); err != nil {
		fixture.t.Fatal(err)
	}
	if hold := holds.controller.ReadHold(fixture.next); hold != 39500*time.Millisecond {
		fixture.t.Fatalf("the group holds %s after a 40 s arrival, want 39.5 s", hold)
	}
	fixture.old, fixture.oldRunner, fixture.held = fixture.next, fixture.runner, last+60
	fixture.clock.Store(firstRoundAtMillis(fixture.cfg, fixture.old, int64(fixture.held), 60))
	if _, _, err := fixture.oldRunner.RunOne(ctx); err != nil {
		fixture.t.Fatal(err)
	}
	if unfinished := fixture.progress(ctx).UnfinishedSlot; unfinished == nil || unfinished.Contract.ReadHoldMillis != 39_500 {
		fixture.t.Fatalf("the group's Slot %d is not frozen with its 39.5 s hold: %+v", fixture.held, unfinished)
	}
	fixture.runOld()
}

// releaseGroup runs the leader's rounds until qg, drained, is let go by this Worker.
func (fixture *predecessorWaitFixture) releaseGroup(qg execution.QueryGroupIdentity) {
	fixture.t.Helper()
	testwait.Until(fixture.t, "the drained group is released", func() bool {
		if err := fixture.bundle.refreshAndReconcile(context.Background(), true); err != nil {
			fixture.t.Fatal(err)
		}
		fixture.bundle.mu.RLock()
		_, owned := fixture.bundle.runners[qg]
		fixture.bundle.mu.RUnlock()
		return !owned && !fixture.bundle.dependencies.ReadHolds.controller.Inspect(qg).Loaded
	})
}

// leaseBehindTheRecord leaves qg's lease confirmed under content steps behind what its record now holds, the record
// promoted to the content of qg's open Segment: the state a cutover's first writes meet before the next confirmation
// (a cutover's first Slots). steps is how many promotions the record went through after the lease's confirmation.
func leaseBehindTheRecord(t *testing.T, f *cutoverStallFixture, qg execution.QueryGroupIdentity, steps int) ownership.Lease {
	t.Helper()
	ctx := context.Background()
	schedule, err := f.production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, qg)
	if err != nil {
		t.Fatal(err)
	}
	digest := string(schedule.Segment.ObjectDigest)
	if schedule.Segment.End != nil || digest == "" {
		t.Fatalf("%s's Segment %+v, want it open and naming its content", qg, schedule.Segment)
	}
	key := f.production.dependencies.Store.(*ownership.RedisStore).AssignmentKey(qg)
	session := f.bundle.dependencies.ReadHolds.groups[qg].session
	effective := strconv.FormatInt(f.now().Add(time.Hour).UnixMilli(), 10)
	// The content the lease was confirmed under, and the promotions the record went through since: the last one to
	// the Segment's own content.
	contents := []string{"scope-left-" + strconv.Itoa(steps)}
	for step := steps - 1; step >= 1; step-- {
		contents = append(contents, "scope-between-"+strconv.Itoa(step))
	}
	contents = append(contents, digest)
	if err := f.redisClient.HSet(ctx, key, "content_scope", contents[0], "pending_content_scope", contents[1],
		"effective_at_ms", effective).Err(); err != nil {
		t.Fatal(err)
	}
	// A confirmation at the instant of the last one confirms nothing (Session.confirm): a moment on.
	f.clock.Add(1)
	if err := session.Confirm(ctx, f.now()); err != nil {
		t.Fatal(err)
	}
	for _, next := range contents[1:] {
		if err := f.redisClient.HSet(ctx, key, "content_scope", next).Err(); err != nil {
			t.Fatal(err)
		}
		if err := f.redisClient.HDel(ctx, key, "pending_content_scope", "effective_at_ms").Err(); err != nil {
			t.Fatal(err)
		}
	}
	lease, _ := session.Current()
	if lease.ContentScope != contents[0] || !session.Alive(f.now()) {
		t.Fatalf("the lease %+v, want it alive under %q, the record promoted %d times past it", lease, contents[0], steps)
	}
	return lease
}

// Scenario 1 (and 2 through the runner): two cutovers in a row on one chain, A -> B and, once B has held a Slot,
// B -> C. Each successor takes the hold its predecessor closed with - inherited, once each - and freezes its first
// Slot with what that hold leaves, not the bound; nothing is refused for ownership or as moved content, nothing is
// degraded. behind, when set, leaves each successor's lease behind its record's content when it first freezes.
func twoCutoversInARow(t *testing.T, behind int) {
	fixture := newPredecessorWaitFixture(t)
	start := readCutoverCounts(t, fixture.cutoverStallFixture)
	a := fixture.old
	fixture.runOld()
	fixture.clock.Store((int64(fixture.held) + 59) * 1000)
	boundary := fixture.editQuery()
	b := fixture.next
	fixture.releaseOld()
	if behind > 0 {
		leaseBehindTheRecord(t, fixture.cutoverStallFixture, b, behind)
	}
	first := fixture.first(boundary)
	fixture.clock.Store(firstRoundAtMillis(fixture.cfg, b, int64(first), 60))
	fixture.runNewUntil(first)
	ended, hold := fixture.completion(first)
	if want := fixture.inheritedHold(first, false); ended != fullEnding || hold != want {
		t.Fatalf("cutover 1: B's first Slot ended %q with a %d ms hold, want FULL with the %d ms A's hold leaves", ended, hold, want)
	}
	afterFirst := readCutoverCounts(t, fixture.cutoverStallFixture)
	wantInheritedOnly(t, start, afterFirst, 1)

	// B holds a Slot of its own, 39.5 s, and the Plan moves on.
	fixture.holdNextSlotWith40sArrival(first)
	fixture.clock.Store((int64(fixture.held) + 59) * 1000)
	boundary = fixture.moveAgain(1725001200, func(first map[string]any) {
		first["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)["agg_method"] = "min"
	}, a, b)
	c := fixture.next
	fixture.releaseGroup(b)
	if behind > 0 {
		leaseBehindTheRecord(t, fixture.cutoverStallFixture, c, behind)
	}
	first = fixture.first(boundary)
	fixture.clock.Store(firstRoundAtMillis(fixture.cfg, c, int64(first), 60))
	fixture.runNewUntil(first)
	ended, hold = fixture.completion(first)
	if want := fixture.inheritedHold(first, false); ended != fullEnding || hold != want {
		t.Fatalf("cutover 2: C's first Slot ended %q with a %d ms hold, want FULL with the %d ms B's hold leaves (bound would be ~600000)",
			ended, hold, want)
	}
	if plan := seededFrom(t, fixture.cutoverStallFixture, c); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 39_500 ||
		plan.ClosedQueryGroup != b {
		t.Fatalf("C seeded %+v, want B's 39500 ms as B closed it", plan)
	}
	wantInheritedOnly(t, afterFirst, readCutoverCounts(t, fixture.cutoverStallFixture), 1)
	wantInheritedOnly(t, start, readCutoverCounts(t, fixture.cutoverStallFixture), 2)
	// The Slots after each first Slot run on: none waits on the bound.
	last := first + 2*60
	fixture.runNewUntil(last)
	endings := fixture.slotEndings()
	for slot := first; slot <= last; slot += 60 {
		if endings[slot] != fullEnding {
			t.Fatalf("C's Slot %d ended %q, want FULL; endings %v", slot, endings[slot], endings)
		}
	}
}

func TestPreFailTwoCutoversInARowEachInheritsItsPredecessorsHold(t *testing.T) {
	twoCutoversInARow(t, 0)
}

// The same two cutovers, each successor's lease confirmed one promotion behind its record when it first freezes: the
// the shape a promotion past the lease's confirmation leaves, twice.
func TestPreFailTwoCutoversInARowWithTheLeaseOnePromotionBehindEachTime(t *testing.T) {
	twoCutoversInARow(t, 1)
}

// The same, two promotions behind each time.
func TestPreFailTwoCutoversInARowWithTheLeaseTwoPromotionsBehindEachTime(t *testing.T) {
	twoCutoversInARow(t, 2)
}

// Scenario 2: back to back promotions - the record promoted twice past the content the lease was last confirmed under
// - and then every fenced write of the read hold: the seed, the close of a Segment and a Slot's evidence. None is
// refused as moved. The next confirmation takes the lease to the record's content.
func TestPreFailBackToBackPromotionsRefuseNoReadHoldWrite(t *testing.T) {
	ctx := context.Background()
	f, old, next, link := delayEdited(t)
	holds := f.bundle.dependencies.ReadHolds
	schedule, at := closedPredecessor(t, f, old, next, link, 300_000)
	before := readCutoverCounts(t, f)
	lease := leaseBehindTheRecord(t, f, next, 2)

	if _, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence); err != nil {
		t.Fatalf("the seed two promotions past the lease: %v", err)
	}
	if plan := seededFrom(t, f, next); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 300_000 {
		t.Fatalf("seeded %+v, want the predecessor's 300000 ms written", plan)
	}
	// A Slot's evidence, by the wiring a replica's lookback uses.
	var options lookback.Options
	holds.bindLookback(&options)
	contract := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: next, EvaluationTime: at},
		SnapshotRevision: "snapshot", QueryRevision: schedule.Segment.QueryRevision, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, DuePlanSetDigest: "due"}
	stored := storedHoldRecord(t, f, next)
	options.OnWholeWindowReadEarly(lookback.ReadHoldEvidence{Contract: contract, ArrivalAge: 180 * time.Second,
		Rung: "rung", Buckets: []int64{int64(at)}})
	if after := storedHoldRecord(t, f, next); after.LastEarlyMillis == stored.LastEarlyMillis {
		t.Fatalf("stored %+v after the evidence, want it written two promotions past the lease", after)
	}
	// The close of the Segment.
	closed := schedule
	end := at + 60
	closed.Segment.End = &end
	if err := holds.controller.CloseSchedule(ctx, closed, lease.Fence); err != nil {
		t.Fatalf("the close two promotions past the lease: %v", err)
	}
	if record := storedHoldRecord(t, f, next); !record.Closed {
		t.Fatalf("stored %+v, want the Segment closed", record)
	}
	wantInheritedOnly(t, before, readCutoverCounts(t, f), 1)
	// The next confirmation catches the lease up.
	session := holds.groups[next].session
	f.clock.Add(1)
	if err := session.Confirm(ctx, f.now()); err != nil {
		t.Fatalf("the confirmation after two promotions: %v", err)
	}
	if caught, _ := session.Current(); caught.ContentScope != string(schedule.Segment.ObjectDigest) {
		t.Fatalf("the lease after its next confirmation %+v, want it on the record's content %s", caught, schedule.Segment.ObjectDigest)
	}
}

// refusedTwiceThenWritten refuses a successor's seed write two rounds in a row (F1's prepare-again, twice) and lets
// the third write. It returns the counts before the first round and after the third.
func refusedTwiceThenWritten(t *testing.T) (*cutoverStallFixture, execution.QueryGroupIdentity, execution.QueryGroupIdentity,
	cutoverCounts, cutoverCounts) {
	t.Helper()
	return refusedTwiceThenWrittenAt(t, 300_000)
}

// refusedTwiceThenWrittenAt is refusedTwiceThenWritten from a predecessor closed at hold milliseconds.
func refusedTwiceThenWrittenAt(t *testing.T, hold int64) (*cutoverStallFixture, execution.QueryGroupIdentity, execution.QueryGroupIdentity,
	cutoverCounts, cutoverCounts) {
	t.Helper()
	ctx := context.Background()
	f, old, next, link := delayEdited(t)
	holds := f.bundle.dependencies.ReadHolds
	schedule, at := closedPredecessor(t, f, old, next, link, hold)
	before := readCutoverCounts(t, f)
	lease, _ := holds.groups[next].session.Current()
	refused := lease.Fence
	refused.LeaseToken += "-not-held"
	for round := 1; round <= 2; round++ {
		hold, err := holds.SlotReadHold(ctx, schedule, at, refused)
		if err == nil {
			t.Fatalf("refused round %d was not refused (hold %s): the fixture refuses nothing", round, hold)
		}
		var awaiting *readhold.AwaitingPredecessorError
		if errors.As(err, &awaiting) {
			t.Fatalf("refused round %d waits on the predecessor: %v", round, err)
		}
		holds.mu.Lock()
		prepared := holds.groups[next].prepared
		holds.mu.Unlock()
		if !reflect.DeepEqual(prepared, execution.ScheduleSegmentFact{}) {
			t.Fatalf("refused round %d (%v) kept the Segment prepared: the next round would not read the predecessor again", round, err)
		}
	}
	if _, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence); err != nil {
		t.Fatalf("the round after two refusals: %v", err)
	}
	return f, old, next, before, readCutoverCounts(t, f)
}

// Scenario 3: a successor's seed write refused two rounds in a row and written on the third: each round reads the
// predecessor again, and the seed takes its hold as it closed - not the bound, nothing unreadable or open - and the
// predecessor is let go once the seed froze.
func TestPreFailASeedRefusedTwiceTakesItsPredecessorsHoldOnTheThirdRound(t *testing.T) {
	f, old, next, before, after := refusedTwiceThenWritten(t)
	if plan := seededFrom(t, f, next); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 300_000 {
		t.Fatalf("seeded %+v, want the predecessor's hold of 300000 ms as it closed, not the bound", plan)
	}
	for _, reason := range []string{readhold.PredecessorRecordOpen, readhold.PredecessorRecordCorrupt, readhold.PredecessorUnreadable} {
		if got := after.stats[reason] - before.stats[reason]; got != 0 {
			t.Errorf("predecessors %s +%d over the three rounds, want none (%v)", reason, got, after.stats)
		}
	}
	if after.rejected != before.rejected {
		t.Errorf("ownership_rejected %v -> %v", before.rejected, after.rejected)
	}
	t.Logf("inherited +%d (controller), +%v (/metrics) over two refused rounds and the written one",
		after.stats[readhold.PredecessorInherited]-before.stats[readhold.PredecessorInherited],
		after.served[readhold.PredecessorInherited]-before.served[readhold.PredecessorInherited])
	if f.bundle.dependencies.ReadHolds.controller.Inspect(old).Loaded {
		t.Fatal("the predecessor's record is still held after the seed froze")
	}
}

// The acceptance reads read_hold_predecessor_total{reason="inherited"} +1 a cutover, and its HELP
// counts "moved Plans a successor Query Group seeded". A seed whose write was refused seeded nothing: one cutover whose
// seed was refused twice and written once is one Plan seeded, inherited +1.
func TestPreFailASeedRefusedTwiceCountsItsPredecessorOnce(t *testing.T) {
	_, _, _, before, after := refusedTwiceThenWritten(t)
	if got := after.stats[readhold.PredecessorInherited] - before.stats[readhold.PredecessorInherited]; got != 1 {
		t.Errorf("controller inherited +%d for one Plan seeded once (two writes refused before it), want +1", got)
	}
	if got := after.served[readhold.PredecessorInherited] - before.served[readhold.PredecessorInherited]; got != 1 {
		t.Errorf("/metrics read_hold_predecessor_total{reason=inherited} +%v for one Plan seeded once, want +1", got)
	}
}

// Scenario 4 with F2: the successor's first Slot finds its predecessor's record open and waits, its lease one
// promotion behind its record meanwhile; the predecessor's Slot completes and its next round closes the record. The
// successor's next look inherits the hold - the seed written under the lagging lease, not refused - and is never taken
// for unreadable or the bound.
func TestPreFailASuccessorWaitingOnAnOpenRecordUnderALaggingLeaseInheritsOnceItCloses(t *testing.T) {
	fixture := newPredecessorWaitFixture(t)
	start := readCutoverCounts(t, fixture.cutoverStallFixture)
	boundary := fixture.editQuery()
	first := fixture.first(boundary)
	leaseBehindTheRecord(t, fixture.cutoverStallFixture, fixture.next, 1)
	previous, offset := fixture.link()
	until := min(int64(previous)*1000+600_000+offset, int64(first)*1000+500+600_000)

	fixture.clock.Store(firstRoundAtMillis(fixture.cfg, fixture.next, int64(first), 60))
	if _, attempted := fixture.round(); attempted {
		t.Fatal("the new group's first Slot ran with its predecessor's record open")
	}
	fixture.awaiting(until)
	// Two more looks while it is still open: each waits, none reads it as unreadable.
	for look := 0; look < 2; look++ {
		fixture.clock.Store(fixture.now().Add(5 * time.Second).UnixMilli())
		if _, attempted := fixture.round(); attempted {
			t.Fatalf("look %d ran with the predecessor's record open", look)
		}
	}

	fixture.runOld()
	fixture.clock.Store(fixture.now().Add(time.Second).UnixMilli())
	if _, _, err := fixture.oldRunner.RunOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.runNewUntil(first)
	ended, hold := fixture.completion(first)
	if want := fixture.inheritedHold(first, true); ended != fullEnding || hold != want {
		t.Fatalf("the new group's first Slot ended %q with a %d ms hold, want FULL with the %d ms the old group's hold leaves", ended, hold, want)
	}
	wantInheritedOnly(t, start, readCutoverCounts(t, fixture.cutoverStallFixture), 1)
	_, waits := fixture.predecessorCounts()
	if waits[readhold.TransitionWaitInherited] != 1 || waits[readhold.TransitionWaitBounded] != 0 {
		t.Fatalf("waits %v, want the wait ended inherited, not bounded", waits)
	}
}

// A seed frozen at its hold's limit - its predecessor's hold past MaxHold - counts the clamp
// (read_hold_transition_clamped_total, "Slots frozen at the group's hold limit") once the freeze takes effect: one
// cutover whose seed write was refused twice and written once is one Slot frozen at the limit, clamped +1.
func TestASeedRefusedTwiceAtItsLimitCountsTheClampOnce(t *testing.T) {
	f, _, _, _, _ := refusedTwiceThenWrittenAt(t, 15*60*1000)
	clamped := f.bundle.dependencies.ReadHolds.controller.Stats().Clamped
	if got := clamped[readhold.ClampKnown] + clamped[readhold.ClampFallback]; got != 1 {
		t.Fatalf("clamped %v over two refused rounds and the written one, want one", clamped)
	}
}
