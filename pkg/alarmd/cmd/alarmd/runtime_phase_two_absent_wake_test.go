// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/absentalerts"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/memoryline"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// A source round whose publication took a strategy out on the writer's word - its statement, the removal every
// deployment that closes absent alerts makes, or its mark - wakes the absent close; one that took strategies out only
// as their grace ran out does not: that is a writer without the statement, whose rounds the absent close refuses.
// Wakes that come before the loop takes one are one wake, and asking never blocks the source's round.
func TestASourceRoundThatTookAStrategyOutOnTheWritersWordWakesTheAbsentClose(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	for name, test := range map[string]struct {
		removals []controlplane.StrategyRemoval
		wakes    int
	}{
		"its statement": {[]controlplane.StrategyRemoval{{StrategyID: "1", Cause: controlplane.RemovalCauseWriterStatement}}, 1},
		"its mark":      {[]controlplane.StrategyRemoval{{StrategyID: "2", Cause: controlplane.RemovalCauseDepartedMark}}, 1},
		"its grace": {[]controlplane.StrategyRemoval{{StrategyID: "1", Cause: controlplane.RemovalCauseGraceExpired},
			{StrategyID: "3", Cause: controlplane.RemovalCauseGraceExpired}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
				{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication,
					Removals: test.removals},
			}}
			repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
				snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
			activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
			var observations []observability.Observation
			control, _ := newProductionControlWithRecorder(t, reconciler, repository, activator, &observations)
			wake := newAbsentCloseWake()
			control.dependencies.WakeAbsentClose = wake.departed
			if _, err := control.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh() error = %v", err)
			}
			if len(wake) != test.wakes {
				t.Fatalf("%d wakes pending, want %d", len(wake), test.wakes)
			}
		})
	}
	wake := newAbsentCloseWake()
	wake.departed()
	wake.departed()
	if len(wake) != 1 {
		t.Fatalf("%d wakes pending after two asks, want them as one", len(wake))
	}
	var none absentCloseWake
	none.departed()
}

// A wake runs the fast path at once: a strategy the writer marked after the loop's first timed round is closed within
// the test's wait, five minutes before the next timed round, and the woken round is not a timed one.
func TestAWokenRoundClosesAMarkedStrategyAtOnce(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	client := withMarks(t, fixture)
	fixture.loop.wake = newAbsentCloseWake()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); fixture.loop.run(ctx) }()
	defer func() { cancel(); <-done }()
	testwait.Until(t, "the loop's first timed round ran", func() bool { return fixture.loop.Rounds()[absentalerts.RefusalNone] >= 1 })
	if len(fixture.link.closed()) != 0 {
		t.Fatalf("closed on the first round with no mark: %+v", fixture.loop.Stats())
	}
	markStrategy(t, client, "10", absentalerts.MarkDisabled, 3)
	fixture.loop.wake.departed()
	testwait.Until(t, "the woken round closed the marked strategy", func() bool { return fixture.link.closed()["alert-1"] == 1 })
	if rounds, stats := fixture.loop.Rounds()[absentalerts.RefusalNone], fixture.loop.Stats(); rounds != 1 ||
		stats[absentalerts.OutcomeDepartedCloseDecided] != 1 || fixture.reason("alert-1") != "alarmd: strategy 10 absent" {
		t.Fatalf("%d timed rounds, stats %+v: want the first timed round alone and the close decided on the fast path", rounds, stats)
	}
	if woken := fixture.loop.RoundsOf(absentalerts.TriggerWake)[absentalerts.RefusalNone]; woken != 1 {
		t.Fatalf("%d woken rounds counted, want the one", woken)
	}
}

// A woken round counts no read of a candidate without a mark: five wakes, each after a source round with an
// observation of its own, leave its reads, its term's reads and its confirmation where the timed round put them, and
// it is not closed - while the marked strategy beside it is, on the first wake. The implicit path's grace stays the
// timed rounds' own.
func TestWakesDoNotCountTowardTheImplicitPathsReads(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-10", "10"), absentAlert("alert-11", "11")})
	client := withMarks(t, fixture)
	ctx := context.Background()
	fixture.loop.step(ctx)
	unmarked := absentalerts.Key{TenantID: "system", StrategyID: "10"}
	before, ok := fixture.loop.tracker.Absences()[unmarked]
	if !ok || before.Reads != 1 {
		t.Fatalf("after the timed round: %+v, want one read", before)
	}
	markStrategy(t, client, "11", absentalerts.MarkDeleted, 4)
	graced := fixture.loop.Stats()[absentalerts.OutcomeWithinGrace]
	for wake := 0; wake < 5; wake++ {
		fixture.control.snapshot = liveSnapshot("observation-wake-"+strconv.Itoa(wake), fixture.now, 100)
		fixture.loop.stepDeparted(ctx)
	}
	after := fixture.loop.tracker.Absences()[unmarked]
	if after.Reads != before.Reads || after.TermReads != before.TermReads || after.Confirmed != before.Confirmed {
		t.Fatalf("five wakes moved the unmarked candidate: %+v -> %+v", before, after)
	}
	closed := fixture.link.closed()
	if closed["alert-10"] != 0 || closed["alert-11"] != 1 || fixture.loop.Rounds()[absentalerts.RefusalNone] != 1 {
		t.Fatalf("closed %+v rounds %+v, want the marked strategy alone closed and no timed round added", closed, fixture.loop.Rounds())
	}
	if stats := fixture.loop.Stats(); stats[absentalerts.OutcomeWithinGrace] != graced ||
		fixture.loop.RoundsOf(absentalerts.TriggerWake)[absentalerts.RefusalNone] != 5 {
		t.Fatalf("stats %+v woken %+v, want no implicit outcome counted by the wakes and the five counted as woken rounds",
			stats, fixture.loop.RoundsOf(absentalerts.TriggerWake))
	}
}

// A woken round sends only past the fence, as a timed one does: a replica whose lease lapsed, another holding the
// term, is refused its fenced write - a write of nothing, its memory holding no candidate - and sends nothing.
func TestAReplacedReplicasWokenRoundSendsNothing(t *testing.T) {
	_, client := startPhaseTwoRedis(t)
	store, err := ownership.NewRedisStoreWithClient(client, "alarmd-test:ownership")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := store.AcquireControlLeader(ctx, "replica-a", time.Now(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	old := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	old.loop.memory = &redisAbsentMemory{store: store, fence: testFence{first.Fence}}
	marks := withMarks(t, old)
	// 10 is listed on the timed round: the memory holds no candidate.
	old.control.snapshot.Strategies = append(old.control.snapshot.Strategies,
		controlplane.DepartedStrategy{TenantID: "system", StrategyID: "10", BusinessID: 2})
	old.loop.step(ctx)
	if kept := old.loop.tracker.Absences(); len(kept) != 0 || !old.loop.wasLeader {
		t.Fatalf("after the timed round: memory %+v leader %v, want an empty memory under the term", kept, old.loop.wasLeader)
	}
	testwait.Until(t, "replica-b takes the term once replica-a's lease lapses", func() bool {
		_, err = store.AcquireControlLeader(ctx, "replica-b", time.Now(), time.Minute)
		return err == nil
	})
	// The writer disabled 10: out of the list, and marked.
	old.control.snapshot = liveSnapshot("observation-two", old.now, 100)
	markStrategy(t, marks, "10", absentalerts.MarkDisabled, 3)
	old.loop.stepDeparted(ctx)
	if len(old.link.closed()) != 0 || old.loop.Stats()[absentalerts.OutcomeMemoryFenced] != 1 || old.loop.wasLeader {
		t.Fatalf("closed %+v stats %+v leader %v, want nothing sent, the refused fence counted and the term ended",
			old.link.closed(), old.loop.Stats(), old.loop.wasLeader)
	}
}

// Wakes never move the timed rounds: under wakes that do not stop, the timed rounds keep coming at their interval.
func TestTimedRoundsKeepTheirIntervalUnderConstantWakes(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	fixture.loop.wake = newAbsentCloseWake()
	fixture.loop.interval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done, waking := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); fixture.loop.run(ctx) }()
	go func() {
		defer close(waking)
		for ctx.Err() == nil {
			fixture.loop.wake.departed()
			time.Sleep(time.Millisecond) // fixed-wait: wakes that never stop, at this pace, are the input under test
		}
	}()
	defer func() { cancel(); <-done; <-waking }()
	testwait.Until(t, "five timed rounds under constant wakes", func() bool { return fixture.loop.Rounds()[absentalerts.RefusalNone] >= 5 })
}

// A timed round that is due goes before a wake ready beside it, every time, not by the select's chance: the wake
// waits for the next turn.
func TestADueTimedRoundGoesBeforeAWakeReadyBesideIt(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	fixture.loop.wake = newAbsentCloseWake()
	for turn := 0; turn < 20; turn++ {
		tick := make(chan time.Time, 1)
		tick <- fixture.now
		fixture.loop.wake.departed()
		if !fixture.loop.untilTick(context.Background(), tick) || len(fixture.loop.wake) != 1 {
			t.Fatalf("turn %d: the wake was taken before the due timed round", turn)
		}
		<-fixture.loop.wake
	}
}

// The two ends of the wake are one channel: what openPhaseTwoCoreResources gives the control runtime to send on is
// what the absent close the role assemblies build (newAbsentStrategyCloseOf) takes its wakes from.
func TestTheControlRuntimeAndTheAbsentCloseShareOneWake(t *testing.T) {
	address, client := startPhaseTwoRedis(t)
	ctx := context.Background()
	document, err := os.ReadFile("testdata/g1_full_threshold_strategy.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "alarm-config.strategy_1001", document, 0).Err(); err != nil {
		t.Fatal(err)
	}
	cfg := validGoAccessRuntimeConfig()
	cfg.Roles = roles.Set{roles.Control}
	cfg.Redis.Address = address
	cfg.Redis.StatePrefix = "absent-wake-test"
	cfg.PhaseTwo.Worker.ID = "control-1"
	withCompatibilityOutput(&cfg, address)
	cfg = cfg.WithResolvedRedisPoolSize()
	recorder := metric.NewRecorder(metric.BuildInfo{})
	logger := observability.Discard(observability.ComponentRuntime)
	wait := phaseTwoProductionExternalDependencies{Now: time.Now}.startupWaiter(recorder, logger, newPhaseTwoApplicationHealth())
	settings, err := buildPlatformSettings(ctx, cfg, client, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	memory := memoryline.New()
	t.Cleanup(memory.Close)
	core, err := openPhaseTwoCoreResources(ctx, cfg, recorder, observability.NopObserver{}, client, client, settings, time.Now, wait, memory,
		func(source redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(source, prefix)
		}, func() error { return nil }, spaceRouteReader{})
	if err != nil {
		t.Fatal(err)
	}
	loop := newAbsentStrategyCloseOf(&phaseTwoWorkerBundle{}, core, nil)
	if loop.wake == nil || core.Control.dependencies.WakeAbsentClose == nil {
		t.Fatal("an end of the wake is not wired")
	}
	core.Control.dependencies.WakeAbsentClose()
	if len(loop.wake) != 1 {
		t.Fatalf("%d wakes reached the absent close, want the control runtime's one", len(loop.wake))
	}
}

// Every absent close writes its own line, outside the sampled observations: the strategy, the path that decided it,
// the mark it was decided under (none on the implicit path) and the decision it was sent as.
func TestEveryAbsentCloseWritesItsPathAndMark(t *testing.T) {
	lines := func(buffer *bytes.Buffer) map[string]map[string]any {
		jobs := map[string]map[string]any{}
		for _, raw := range bytes.Split(buffer.Bytes(), []byte("\n")) {
			var line map[string]any
			if json.Unmarshal(raw, &line) == nil && line["stage"] == absentCloseJobStage {
				jobs[line["strategy_id"].(string)] = line
			}
		}
		return jobs
	}
	t.Run("departed", func(t *testing.T) {
		fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-10", "10"), absentAlert("alert-11", "11")})
		var buffer bytes.Buffer
		fixture.loop.logger = observability.New("alarmd", &buffer)
		client := withMarks(t, fixture)
		markStrategy(t, client, "10", absentalerts.MarkDisabled, 3)
		markStrategy(t, client, "11", absentalerts.MarkDeleted, 5)
		fixture.loop.step(context.Background())
		jobs := lines(&buffer)
		for id, want := range map[string][2]any{"10": {absentalerts.MarkDisabled, float64(3)}, "11": {absentalerts.MarkDeleted, float64(5)}} {
			line := jobs[id]
			if line == nil || line["path"] != absentalerts.PathDeparted || line["mark_state"] != want[0] || line["mark_revision"] != want[1] ||
				line["decision"] != want[0] || line["sent"] != true || line["tenant"] != "system" {
				t.Fatalf("strategy %s: job line %v, want the departed path under its %v mark", id, line, want)
			}
		}
	})
	t.Run("implicit", func(t *testing.T) {
		fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-10", "10")})
		var buffer bytes.Buffer
		fixture.loop.logger = observability.New("alarmd", &buffer)
		fixture.mature(context.Background())
		line := lines(&buffer)["10"]
		if line == nil || line["path"] != absentalerts.PathImplicit || line["mark_state"] != "" || line["decision"] != "absent" {
			t.Fatalf("job line %v, want the implicit path with no mark", line)
		}
	})
}

// keptMemory is an absent memory holding what a former term kept; it counts the recalls, the term starts.
type keptMemory struct {
	kept    map[absentalerts.Key]absentalerts.Absence
	recalls int
}

func (memory *keptMemory) Recall(context.Context) (map[absentalerts.Key]absentalerts.Absence, int, error) {
	memory.recalls++
	kept := make(map[absentalerts.Key]absentalerts.Absence, len(memory.kept))
	for key, absence := range memory.kept {
		kept[key] = absence
	}
	return kept, 0, nil
}

func (memory *keptMemory) Remember(context.Context, map[absentalerts.Key]absentalerts.Absence, []absentalerts.Key) error {
	return nil
}

// A replica that takes the lease between two timed rounds closes a strategy the writer marked on the first wake, not
// on its first timed round as leader up to absentCloseInterval later: the woken round takes the term as a timed round
// does (startTerm, the memory recalled once, what the former term kept restored), and the timed round after it goes
// on in that term, recalling nothing again.
func TestAReplicaThatJustTookTheLeaseClosesAMarkedStrategyOnTheFirstWake(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	client := withMarks(t, fixture)
	formerTerms := absentalerts.Key{TenantID: "system", StrategyID: "20"}
	memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{
		formerTerms: {Since: fixture.now.Add(-time.Hour), Observation: "observation-zero", Reads: 2},
	}}
	fixture.loop.memory = memory
	ctx := context.Background()
	fixture.loop.bundle.controlLeader = false
	fixture.loop.step(ctx)
	fixture.loop.bundle.controlLeader = true
	markStrategy(t, client, "10", absentalerts.MarkDisabled, 3)

	fixture.loop.stepDeparted(ctx)

	if closed := fixture.link.closed(); closed["alert-1"] != 1 {
		t.Fatalf("closed %+v stats %+v, want the marked strategy closed on the wake", closed, fixture.loop.Stats())
	}
	if woken := fixture.loop.RoundsOf(absentalerts.TriggerWake)[absentalerts.RefusalNone]; woken != 1 {
		t.Fatalf("%d woken rounds counted, want the one", woken)
	}
	if _, restored := fixture.loop.tracker.Absences()[formerTerms]; memory.recalls != 1 || !restored || !fixture.loop.wasLeader {
		t.Fatalf("recalls %d restored %v leader %v, want the term taken on the wake as a timed round takes it",
			memory.recalls, restored, fixture.loop.wasLeader)
	}
	fixture.loop.step(ctx)
	if memory.recalls != 1 {
		t.Fatalf("the timed round after the wake recalled the memory again (%d): it is the same term", memory.recalls)
	}
}

// A replica without the lease does nothing on a wake: no term taken, no memory recalled, nothing closed and no woken
// round counted.
func TestAReplicaWithoutTheLeaseDoesNothingOnAWake(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	client := withMarks(t, fixture)
	memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{}}
	fixture.loop.memory = memory
	ctx := context.Background()
	fixture.loop.bundle.controlLeader = false
	fixture.loop.step(ctx)
	markStrategy(t, client, "10", absentalerts.MarkDisabled, 3)

	fixture.loop.stepDeparted(ctx)

	woken := uint64(0)
	for _, rounds := range fixture.loop.RoundsOf(absentalerts.TriggerWake) {
		woken += rounds
	}
	if closed := fixture.link.closed(); len(closed) != 0 || woken != 0 || memory.recalls != 0 || fixture.loop.wasLeader {
		t.Fatalf("closed %+v woken rounds %d recalls %d leader %v, want a follower's wake to do nothing",
			closed, woken, memory.recalls, fixture.loop.wasLeader)
	}
}

// A replica that lost the Control Leader lease and took it back between two of its rounds, another replica's term in
// between, starts a term of its own on the next round, timed or woken, as a timed round starts one: the memory is
// recalled again and the round goes on from what the term in between kept - here strategy 10 absent only since that
// term's later observation - not from the candidates this replica held before it; the term held is ended first, so
// nothing of it is shown as this term's: a woken round, which leaves the candidate page to the timed rounds, finds it
// with no round yet. A replica that read the lease as unchanged at every round, its bool alone saying it led, went on
// from its own and would close on an absence observed before the term in between, early.
func TestATermRegainedBetweenTwoRoundsStartsAgainFromTheMemory(t *testing.T) {
	for _, woken := range []bool{false, true} {
		t.Run(map[bool]string{false: "timed", true: "woken"}[woken], func(t *testing.T) {
			fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
			memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{}}
			fixture.loop.memory = memory
			ctx := context.Background()
			fixture.loop.bundle.controlEpoch = 1
			fixture.loop.step(ctx)
			key := absentalerts.Key{TenantID: "system", StrategyID: "10"}
			if _, held := fixture.loop.tracker.Absences()[key]; !held || memory.recalls != 1 {
				t.Fatalf("after the first term's round: held %v recalls %d, want 10 a candidate and one recall", held, memory.recalls)
			}
			later := fixture.now.Add(30 * time.Minute)
			memory.kept = map[absentalerts.Key]absentalerts.Absence{key: {Since: later, Observation: "observation-b", Reads: 1}}
			fixture.now = fixture.now.Add(time.Hour)
			fixture.loop.bundle.controlEpoch = 2
			if woken {
				fixture.loop.stepDeparted(ctx)
			} else {
				fixture.loop.step(ctx)
			}
			if got := fixture.loop.tracker.Absences()[key]; memory.recalls != 2 || !got.Since.Equal(later) {
				t.Fatalf("recalls %d, 10 absent since %v: want the term started again from the memory, since %v",
					memory.recalls, got.Since, later)
			}
			if _, _, header := fixture.loop.table.page(fleet.AbsentCandidateQuery{}); woken && header.State != fleet.AbsentStateNoRoundYet {
				t.Fatalf("candidate page %q after the woken round, want the term before it ended: no round yet in this one",
					header.State)
			}
		})
	}
}

// A round under the term it started, timed or woken, does not start it again: the memory is recalled once, and the
// candidates go on from the term's own rounds.
func TestARoundUnderTheSameTermDoesNotStartItAgain(t *testing.T) {
	fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
	memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{}}
	fixture.loop.memory = memory
	ctx := context.Background()
	fixture.loop.bundle.controlEpoch = 1
	fixture.loop.step(ctx)
	key := absentalerts.Key{TenantID: "system", StrategyID: "10"}
	since := fixture.loop.tracker.Absences()[key].Since
	memory.kept = map[absentalerts.Key]absentalerts.Absence{key: {Since: since.Add(time.Hour), Observation: "observation-b", Reads: 1}}
	fixture.readAgain()
	fixture.loop.stepDeparted(ctx)
	if got := fixture.loop.tracker.Absences()[key]; memory.recalls != 1 || !got.Since.Equal(since) {
		t.Fatalf("recalls %d, 10 absent since %v: want the term's one recall and its own candidate, since %v",
			memory.recalls, got.Since, since)
	}
}

// losableControlLease is the Ownership Store as startControlMaintenance holds the Control Leader lease through it:
// each maintenance holds until its context ends or the fixture loses the lease (lose), which ends that maintenance as
// a lost lease ends it.
type losableControlLease struct {
	*fakePhaseTwoOwnership
	mu   sync.Mutex
	lost chan struct{}
}

func (lease *losableControlLease) MaintainControlLeader(ctx context.Context, _, _ time.Duration) error {
	lost := make(chan struct{})
	lease.mu.Lock()
	lease.lost = lost
	lease.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-lost:
		return errors.New("fixture: the Control Leader lease was lost")
	}
}

// lose ends the maintenance holding the lease now, once it holds it.
func (lease *losableControlLease) lose(t *testing.T) {
	t.Helper()
	testwait.Until(t, "the maintenance holds the lease", func() bool {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		return lease.lost != nil
	})
	lease.mu.Lock()
	close(lease.lost)
	lease.lost = nil
	lease.mu.Unlock()
}

// leaseHeldByMaintenance wires fixture's bundle as a replica holds the Control Leader lease in production: not
// leading until startControlMaintenance takes it, and back to not leading when the maintenance ends. The returned stop
// ends the maintenance and waits for it.
func leaseHeldByMaintenance(t *testing.T, fixture *absentTestFixture) (*losableControlLease, func()) {
	t.Helper()
	lease := &losableControlLease{fakePhaseTwoOwnership: &fakePhaseTwoOwnership{}}
	ctx, cancel := context.WithCancel(context.Background())
	bundle := fixture.loop.bundle
	bundle.mu.Lock()
	bundle.controlLeader, bundle.maintenanceCtx, bundle.dependencies.Ownership = false, ctx, lease
	bundle.mu.Unlock()
	return lease, func() {
		cancel()
		bundle.maintenanceWG.Wait()
	}
}

// The absent close takes a term each time the Control Leader maintenance takes the lease
// (startControlMaintenance), by the epoch that maintenance counts: a replica whose lease was lost and taken again
// between two of its rounds - another replica's term in between, which kept strategy 10 absent only since later -
// recalls the memory on its next round, timed or woken, and goes on from that term's candidate; a replica that held
// the lease through several rounds of one maintenance recalls it once. The two tests above set the epoch by hand; this
// one takes it from the maintenance that counts it, so a change to that count cannot leave the absent close behind.
func TestTheAbsentCloseTakesATermEachTimeTheMaintenanceTakesTheLease(t *testing.T) {
	key := absentalerts.Key{TenantID: "system", StrategyID: "10"}
	for _, woken := range []bool{false, true} {
		t.Run(map[bool]string{false: "timed", true: "woken"}[woken], func(t *testing.T) {
			fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
			memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{}}
			fixture.loop.memory = memory
			lease, stop := leaseHeldByMaintenance(t, fixture)
			defer stop()
			ctx := context.Background()
			fixture.loop.bundle.startControlMaintenance()
			fixture.loop.step(ctx)
			if _, held := fixture.loop.tracker.Absences()[key]; !held || memory.recalls != 1 {
				t.Fatalf("after the first term's round: held %v recalls %d, want 10 a candidate and one recall", held, memory.recalls)
			}
			lease.lose(t)
			testwait.Until(t, "the lost lease ends the lead", func() bool { return !fixture.loop.leading() })
			later := fixture.now.Add(30 * time.Minute)
			memory.kept = map[absentalerts.Key]absentalerts.Absence{key: {Since: later, Observation: "observation-b", Reads: 1}}
			fixture.now = fixture.now.Add(time.Hour)
			fixture.loop.bundle.startControlMaintenance()
			if woken {
				fixture.loop.stepDeparted(ctx)
			} else {
				fixture.loop.step(ctx)
			}
			if got := fixture.loop.tracker.Absences()[key]; memory.recalls != 2 || !got.Since.Equal(later) {
				t.Fatalf("recalls %d, 10 absent since %v: want the lease taken again to start a term from the memory, since %v",
					memory.recalls, got.Since, later)
			}
		})
	}
	t.Run("one maintenance", func(t *testing.T) {
		fixture := newAbsentFixture(t, []*fakeLinkdAlert{absentAlert("alert-1", "10")})
		memory := &keptMemory{kept: map[absentalerts.Key]absentalerts.Absence{}}
		fixture.loop.memory = memory
		_, stop := leaseHeldByMaintenance(t, fixture)
		defer stop()
		ctx := context.Background()
		fixture.loop.bundle.startControlMaintenance()
		for round := 0; round < 3; round++ {
			fixture.loop.step(ctx)
			fixture.loop.stepDeparted(ctx)
			fixture.readAgain()
		}
		if memory.recalls != 1 {
			t.Fatalf("recalls %d over three rounds and three wakes of one maintenance, want the one", memory.recalls)
		}
	})
}
