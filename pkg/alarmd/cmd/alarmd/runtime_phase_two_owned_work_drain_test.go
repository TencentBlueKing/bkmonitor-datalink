// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
)

// supplementingPhaseTwoQueryGroup is a fake Query Group whose supplement
// holds until the test lets it go, as one would while its events are on
// their way to the broker.
type supplementingPhaseTwoQueryGroup struct {
	*fakePhaseTwoQueryGroup
	started chan struct{}
	finish  chan struct{}
	mu      sync.Mutex
	calls   int
}

func newSupplementingPhaseTwoQueryGroup() *supplementingPhaseTwoQueryGroup {
	return &supplementingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(),
		started: make(chan struct{}, 1), finish: make(chan struct{})}
}

func (runner *supplementingPhaseTwoQueryGroup) Supplement(
	context.Context, execution.EvaluationTime, int64, execution.SupplementScope,
) (execution.SupplementFacts, error) {
	runner.mu.Lock()
	runner.calls++
	runner.mu.Unlock()
	runner.started <- struct{}{}
	<-runner.finish
	return execution.SupplementFacts{}, nil
}

func (runner *supplementingPhaseTwoQueryGroup) supplementCalls() int {
	runner.mu.Lock()
	defer runner.mu.Unlock()
	return runner.calls
}

func supplementJobFor(queryGroup execution.QueryGroupIdentity) lookback.SupplementJob {
	return lookback.SupplementJob{QueryGroup: queryGroup, EvaluationTime: 1_799_999_940,
		Series: []execution.SeriesIdentityDigest{"a"}, Read: &lookback.KeptRead{}, Deadline: time.Now().Add(time.Minute)}
}

// supplementRefusedWithin runs a supplement that should be refused, and
// fails the test if it is still running after the signal bound - one that
// ran would hold on the test's fake until the test let it go, and the test
// would wait on itself.
func supplementRefusedWithin(t *testing.T, supplement func(context.Context, lookback.SupplementJob) lookback.SupplementOutcome,
	job lookback.SupplementJob, what string,
) lookback.SupplementOutcome {
	t.Helper()
	got := make(chan lookback.SupplementOutcome, 1)
	go func() { got <- supplement(context.Background(), job) }()
	select {
	case outcome := <-got:
		return outcome
	case <-testwait.Expired(t):
		t.Fatalf("%s ran instead of being refused", what)
		return lookback.SupplementOutcome{}
	}
}

func drainingNow(bundle *phaseTwoWorkerBundle) bool {
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	return bundle.draining
}

func waitForRelease(t *testing.T, runner *fakePhaseTwoQueryGroup) int {
	t.Helper()
	deadline := testwait.Deadline(t)
	for runner.releaseCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond) // fixed-wait: the poll interval of a condition wait bounded by the test deadline
	}
	return runner.releaseCount()
}

// A supplement writes its events under the Query Group's lease, as a Slot
// does, so a Query Group moved away while one is mid-send is released only
// after it returns: released before, the next owner could take the lease at
// once and send the same window again. And once the move is applied, no
// supplement starts on the Query Group here.
func TestAReassignedQueryGroupIsReleasedOnlyAfterItsSupplementReturns(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	control := &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{queryGroup}}
	first := newSupplementingPhaseTwoQueryGroup()
	owner := &fakePhaseTwoOwnership{
		assigned: []execution.QueryGroupIdentity{queryGroup},
		runners:  map[execution.QueryGroupIdentity]phaseTwoQueryGroupRuntime{queryGroup: first},
	}
	bundle := mustPhaseTwoWorkerBundle(t, validGoAccessRuntimeConfig(), newPhaseTwoApplicationHealth(), control, owner)
	if err := bundle.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = bundle.Shutdown(context.Background()) }()
	var finishOnce sync.Once
	letSupplementFinish := func() { finishOnce.Do(func() { close(first.finish) }) }
	defer letSupplementFinish()
	waitSignal(t, first.leaseStarted, "lease maintenance")

	ownership := &lookbackOwnership{}
	ownership.bind(bundle)
	supplement := lookbackSupplement(ownership, nil, time.Now, waitWithin)
	outcome := make(chan lookback.SupplementOutcome, 1)
	go func() { outcome <- supplement(context.Background(), supplementJobFor(queryGroup)) }()
	waitSignal(t, first.started, "the supplement mid-send")

	control.queryGroups = nil
	owner.setAssigned(nil)
	if err := bundle.refreshAndReconcile(context.Background(), true); err != nil {
		t.Fatalf("refreshAndReconcile() error = %v", err)
	}
	if heldRunner(bundle, queryGroup) != nil {
		t.Fatal("the moved Query Group is still a current runner")
	}
	if refused := supplementRefusedWithin(t, supplement, supplementJobFor(queryGroup), "a supplement after the move"); refused.Ran || refused.Refused != lookback.DirectedFailed {
		t.Fatalf("a supplement after the move = %+v, want it refused without running", refused)
	}
	if calls := first.supplementCalls(); calls != 1 {
		t.Fatalf("supplements run = %d, want only the one in flight", calls)
	}
	time.Sleep(100 * time.Millisecond) // fixed-wait: the lease must not be released while the supplement sends; 100 ms is many release checks
	if released := first.releaseCount(); released != 0 {
		t.Fatalf("lease released %d time(s) while its supplement was still sending", released)
	}
	letSupplementFinish()
	if got := <-outcome; !got.Ran {
		t.Fatalf("the supplement in flight = %+v, want it run", got)
	}
	if released := waitForRelease(t, first.fakePhaseTwoQueryGroup); released != 1 {
		t.Fatalf("release calls after the supplement returned = %d, want exactly 1", released)
	}
}

// A stop waits for a supplement mid-send before releasing the lease it
// writes under, inside the stop's own bound, and refuses a new one once it
// is draining.
func TestAStopWaitsForTheSupplementMidSendBeforeReleasing(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	control := &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{queryGroup}}
	first := newSupplementingPhaseTwoQueryGroup()
	owner := &fakePhaseTwoOwnership{
		assigned: []execution.QueryGroupIdentity{queryGroup},
		runners:  map[execution.QueryGroupIdentity]phaseTwoQueryGroupRuntime{queryGroup: first},
	}
	cfg := validGoAccessRuntimeConfig()
	bundle := mustPhaseTwoWorkerBundle(t, cfg, newPhaseTwoApplicationHealth(), control, owner)
	if err := bundle.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var finishOnce sync.Once
	letSupplementFinish := func() { finishOnce.Do(func() { close(first.finish) }) }
	defer letSupplementFinish()
	waitSignal(t, first.leaseStarted, "lease maintenance")

	ownership := &lookbackOwnership{}
	ownership.bind(bundle)
	supplement := lookbackSupplement(ownership, nil, time.Now, waitWithin)
	go func() { _ = supplement(context.Background(), supplementJobFor(queryGroup)) }()
	waitSignal(t, first.started, "the supplement mid-send")

	bound := 2*cfg.ShutdownTimeout.Duration() + 3*time.Second
	stopCtx, cancel := context.WithTimeout(context.Background(), bound) // fixed-wait: the shutdown bound under test, derived from the configured shutdown timeout
	defer cancel()
	stopped := make(chan error, 1)
	began := time.Now()
	go func() { stopped <- bundle.Shutdown(stopCtx) }()
	deadline := testwait.Deadline(t)
	for !drainingNow(bundle) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond) // fixed-wait: the poll interval of a condition wait bounded by the test deadline
	}
	if refused := supplementRefusedWithin(t, supplement, supplementJobFor(queryGroup), "a supplement while draining"); refused.Ran {
		t.Fatalf("a supplement while draining = %+v, want it refused", refused)
	}
	time.Sleep(100 * time.Millisecond) // fixed-wait: the lease must not be released while the supplement sends; 100 ms is many release checks
	if released := first.releaseCount(); released != 0 {
		t.Fatalf("lease released %d time(s) while its supplement was still sending", released)
	}
	letSupplementFinish()
	if err := <-stopped; err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if took := time.Since(began); took > bound {
		t.Fatalf("the stop took %s, past its bound %s", took, bound)
	}
	if released := first.releaseCount(); released != 1 {
		t.Fatalf("release calls after the supplement returned = %d, want exactly 1", released)
	}
}

// releaseContextRunner keeps how its lease's release was asked for: under a
// context already over, the store is never asked and the lease is left to
// expire.
type releaseContextRunner struct {
	*fakePhaseTwoQueryGroup
	releasedUnder chan error
}

func (runner *releaseContextRunner) Release(ctx context.Context) error {
	runner.releasedUnder <- ctx.Err()
	return errors.Join(ctx.Err(), runner.fakePhaseTwoQueryGroup.Release(ctx))
}

// leaderOwnership holds the Control Leader lease, and keeps whether it was
// given back.
type leaderOwnership struct {
	*fakePhaseTwoOwnership
	leaderReleased atomic.Bool
}

func (owner *leaderOwnership) ReleaseControlLeader(ctx context.Context) error {
	owner.leaderReleased.Store(ctx.Err() == nil)
	return ctx.Err()
}

// stoppingWorker is a started Worker of two Query Groups, busy and idle, whose
// releases tell under what context they were asked for.
func stoppingWorker(t *testing.T) (bundle *phaseTwoWorkerBundle, owner *leaderOwnership, busy, idle *releaseContextRunner) {
	t.Helper()
	runner := func() *releaseContextRunner {
		return &releaseContextRunner{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(), releasedUnder: make(chan error, 2)}
	}
	busy, idle = runner(), runner()
	owner = &leaderOwnership{fakePhaseTwoOwnership: &fakePhaseTwoOwnership{
		assigned: []execution.QueryGroupIdentity{"query-group-busy", "query-group-idle"},
		runners:  map[execution.QueryGroupIdentity]phaseTwoQueryGroupRuntime{"query-group-busy": busy, "query-group-idle": idle}}}
	bundle = mustPhaseTwoWorkerBundle(t, validGoAccessRuntimeConfig(), newPhaseTwoApplicationHealth(),
		&fakePhaseTwoControl{queryGroups: owner.assigned}, owner)
	if err := bundle.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	return bundle, owner, busy, idle
}

// What a stop waits for before it releases its leases may not return in the
// stop's time: brokers that do not answer hold a send, and a send does not
// watch its context. Every lease of the process is still released while its
// store can be asked, the Query Group's the work is on and the others': none
// is left to expire, with its next owner kept out until it has. What did not
// return is said, by what it was.
func TestAStopReleasesItsLeasesWhenWorkOnThemDoesNotReturn(t *testing.T) {
	for name, test := range map[string]struct {
		hold func(*testing.T, *phaseTwoWorkerBundle) (letGo func())
		said string
	}{
		"an early write": {said: "wait early write on 1 Query Groups: ", hold: func(t *testing.T, bundle *phaseTwoWorkerBundle) func() {
			lifecycle, owned := bundle.enterOwnedWork("query-group-busy", workEarlyWrite)
			if !owned {
				t.Fatal("the busy Query Group is not held")
			}
			return func() { bundle.exitOwnedWork(lifecycle, workEarlyWrite) }
		}},
		"a maintenance's send": {said: "wait maintenance: ", hold: func(_ *testing.T, bundle *phaseTwoWorkerBundle) func() {
			bundle.maintenanceWG.Add(1)
			return bundle.maintenanceWG.Done
		}},
		"a Slot's send": {said: "wait in-flight: ", hold: func(_ *testing.T, bundle *phaseTwoWorkerBundle) func() {
			bundle.inflightWG.Add(1)
			return bundle.inflightWG.Done
		}},
	} {
		t.Run(name, func(t *testing.T) {
			bundle, _, busy, idle := stoppingWorker(t)
			defer test.hold(t, bundle)()
			stop, cancel := context.WithTimeout(context.Background(), 2*time.Second) // fixed-wait: the stop's bound under test, the work never returning in it
			defer cancel()
			if err := bundle.Shutdown(stop); err == nil || !strings.Contains(err.Error(), test.said) {
				t.Errorf("Shutdown() error = %v, want it to say %q", err, test.said)
			}
			for name, runner := range map[string]*releaseContextRunner{"busy": busy, "idle": idle} {
				select {
				case err := <-runner.releasedUnder:
					if err != nil {
						t.Errorf("the %s Query Group's release was asked for after the stop's time was over: %v", name, err)
					}
				default:
					t.Errorf("the %s Query Group was not asked for its release", name)
				}
				if released := runner.releaseCount(); released != 1 {
					t.Errorf("the %s Query Group was released %d times, want once", name, released)
				}
			}
		})
	}
}

// A Query Group whose send does not return keeps back its own lease alone: the
// others' go before it is waited for.
func TestAStopReleasesALeaseWithNoWorkOnItBeforeItWaitsForAnothers(t *testing.T) {
	bundle, _, busy, idle := stoppingWorker(t)
	lifecycle, owned := bundle.enterOwnedWork("query-group-busy", workEarlyWrite)
	if !owned {
		t.Fatal("the busy Query Group is not held")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- bundle.Shutdown(context.Background()) }()
	select {
	case <-idle.releasedUnder:
	case <-testwait.Expired(t):
		bundle.exitOwnedWork(lifecycle, workEarlyWrite)
		t.Fatal("the idle Query Group's lease waited for the other's early write")
	}
	if released := busy.releaseCount(); released != 0 {
		t.Errorf("the busy Query Group was released %d times with its early write under way", released)
	}
	bundle.exitOwnedWork(lifecycle, workEarlyWrite)
	if err := <-stopped; err != nil {
		t.Errorf("Shutdown() error = %v", err)
	}
	if released := busy.releaseCount(); released != 1 {
		t.Errorf("the busy Query Group was released %d times, want once its early write was back", released)
	}
}

// A maintenance back only after the leases had to go, and within the stop's
// time, leaves the Control Leader lease given back as one back at once does:
// left to expire, the next Leader would be kept out until it had.
func TestAStopGivesTheLeaderLeaseBackOnceASlowMaintenanceIsBack(t *testing.T) {
	bundle, owner, busy, _ := stoppingWorker(t)
	bundle.maintenanceWG.Add(1)
	stop, cancel := context.WithTimeout(context.Background(), 4*time.Second) // fixed-wait: the stop's bound under test, half of which the maintenance outlasts
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- bundle.Shutdown(stop) }()
	select {
	case <-busy.releasedUnder:
	case <-testwait.Expired(t):
		t.Error("the leases waited for the maintenance")
	}
	bundle.maintenanceWG.Done()
	if err := <-stopped; err != nil {
		t.Errorf("Shutdown() error = %v", err)
	}
	if !owner.leaderReleased.Load() {
		t.Error("the Control Leader lease was left to expire")
	}
}

// An inactive-time close is the other send on the lease outside a Slot:
// counted the same way, and refused, unsent, for a Query Group this replica
// no longer holds.
func TestAnInactiveCloseIsCountedOnItsQueryGroupAndRefusedOnceItIsNotHeld(t *testing.T) {
	f := newMaintenanceTestFixture(t, maintenanceReadySnapshot, maintenanceTime(8, 0), maintenanceMatches)
	var queryGroup execution.QueryGroupIdentity
	var lifecycle *phaseTwoQueryGroupLifecycle
	for held, current := range f.m.bundle.runners {
		queryGroup, lifecycle = held, current
	}
	var countedDuringSend int
	f.stub.onClose = func() { countedDuringSend, _ = f.m.bundle.slotsInFlight(lifecycle) }
	f.m.step(context.Background())
	if len(f.closed()) != 1 || countedDuringSend != 1 {
		t.Fatalf("closes=%v counted during the send=%d, want one close sent while counted", f.closed(), countedDuringSend)
	}
	if counted, _ := f.m.bundle.slotsInFlight(lifecycle); counted != 0 {
		t.Fatalf("still counted after the send: %d", counted)
	}

	f.m.bundle.mu.Lock()
	delete(f.m.bundle.runners, queryGroup)
	f.m.bundle.mu.Unlock()
	f.matchAgain("late")
	word, err := f.m.sendClose(context.Background(), queryGroup, f.runner, f.m.catalog.(*maintenanceTestCatalog).plans[0],
		inactiveKey{tenantID: "tenant-a", strategyID: "123", revision: 4}, f.at)
	if word != "" || !errors.Is(err, errClosePrecheck) || !errors.Is(err, errCloseNotHeld) || len(f.closed()) != 1 {
		t.Fatalf("a close for a Query Group no longer held: word=%q err=%v closes=%d, want refused before the send",
			word, err, len(f.closed()))
	}
}

// Work on a lease starts only on a Query Group held here by a replica that
// is not stopping: draining, the Slots in flight are finishing and nothing
// new is to begin before the leases go; detached, the lease is on its way
// to another owner. Each start is counted on the lifecycle, and the last
// one out closes idle.
func TestOwnedWorkStartsOnlyOnAHeldQueryGroupOfAReplicaNotStopping(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	lifecycle := &phaseTwoQueryGroupLifecycle{runner: newFakePhaseTwoQueryGroup()}
	bundle := &phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{queryGroup: lifecycle}}

	first, ok := bundle.enterOwnedWork(queryGroup, workEarlyWrite)
	if !ok || first != lifecycle {
		t.Fatal("work on a held Query Group was refused")
	}
	// A handover that began waiting with one piece of work in flight waits
	// on the channel it was handed, and a second start must not replace it.
	_, idle := bundle.slotsInFlight(lifecycle)
	second, _ := bundle.enterOwnedWork(queryGroup, workEarlyWrite)
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 2 || idle == nil {
		t.Fatalf("counted %d, want 2 with idle open", counted)
	}
	bundle.exitOwnedWork(first, workEarlyWrite)
	if channelClosed(idle) {
		t.Fatal("idle closed with work still counted")
	}
	bundle.exitOwnedWork(second, workEarlyWrite)
	if !channelClosed(idle) {
		t.Fatal("idle still open after the last work left")
	}

	bundle.mu.Lock()
	bundle.draining = true
	bundle.mu.Unlock()
	if _, ok := bundle.enterOwnedWork(queryGroup, workEarlyWrite); ok {
		t.Fatal("work started on a draining replica")
	}
	bundle.mu.Lock()
	bundle.draining = false
	delete(bundle.runners, queryGroup)
	bundle.mu.Unlock()
	if _, ok := bundle.enterOwnedWork(queryGroup, workEarlyWrite); ok {
		t.Fatal("work started on a detached Query Group")
	}
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 0 {
		t.Fatalf("a refused start was counted: %d", counted)
	}
}
