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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// fixedLease is a lease whose deadline does not move.
type fixedLease struct{ deadline time.Time }

func (lease fixedLease) Deadline() time.Time { return lease.deadline }

// leasingPhaseTwoQueryGroup is a Query Group runtime holding a lease, as
// the production one holds its session.
type leasingPhaseTwoQueryGroup struct {
	*fakePhaseTwoQueryGroup
	authority execution.LeaseAuthority
}

func (runtime *leasingPhaseTwoQueryGroup) earlyLeaseAuthority() (execution.LeaseAuthority, bool) {
	return runtime.authority, runtime.authority != nil
}

// An early write is handed the lease its Query Group's runtime holds and is
// counted in flight on the Query Group until done (016 B5 section 4).
func TestAnEarlyWriteIsHandedItsQueryGroupsLeaseCountedUntilDone(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	authority := fixedLease{deadline: time.Unix(1_788_000_000, 0)}
	lifecycle := &phaseTwoQueryGroupLifecycle{runner: &leasingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(), authority: authority}}
	bundle := &phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{queryGroup: lifecycle}}
	got, done, ok := bundle.EnterLease(queryGroup)
	if !ok || got != authority {
		t.Fatalf("EnterLease = %v, %v, want the runtime's lease", got, ok)
	}
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 1 {
		t.Fatalf("counted %d in flight, want the early write", counted)
	}
	done()
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 0 {
		t.Fatalf("counted %d in flight after done, want none", counted)
	}
}

// No lease is handed for a Query Group the replica does not hold, on a
// replica stopping, or from a runtime holding none - and nothing is counted.
func TestNoEarlyLeaseForAQueryGroupNotHeldStoppingOrWithoutOne(t *testing.T) {
	held, bare := execution.QueryGroupIdentity("held"), execution.QueryGroupIdentity("bare")
	leasing := &phaseTwoQueryGroupLifecycle{runner: &leasingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(),
		authority: fixedLease{deadline: time.Unix(1_788_000_000, 0)}}}
	without := &phaseTwoQueryGroupLifecycle{runner: newFakePhaseTwoQueryGroup()}
	// A runtime that holds leases but none now, as the production one with
	// no session.
	unleased := &phaseTwoQueryGroupLifecycle{runner: &leasingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup()}}
	bundle := &phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{held: leasing, bare: without,
		"unleased": unleased}}
	if _, _, ok := bundle.EnterLease(bare); ok {
		t.Fatal("a lease handed by a runtime holding none")
	}
	if _, _, ok := bundle.EnterLease("unleased"); ok {
		t.Fatal("a lease handed by a runtime with no lease now")
	}
	if _, _, ok := bundle.EnterLease("not-held"); ok {
		t.Fatal("a lease handed for a Query Group not held")
	}
	bundle.mu.Lock()
	bundle.draining = true
	bundle.mu.Unlock()
	if _, _, ok := bundle.EnterLease(held); ok {
		t.Fatal("a lease handed on a replica stopping")
	}
	for name, lifecycle := range map[string]*phaseTwoQueryGroupLifecycle{"held": leasing, "bare": without, "unleased": unleased} {
		if counted, _ := bundle.slotsInFlight(lifecycle); counted != 0 {
			t.Fatalf("%s: a refused lease was counted: %d", name, counted)
		}
	}
}

// A Query Group moved away is released only once the early write in flight
// under its lease is done, and none is handed after the move.
func TestAReassignedQueryGroupIsReleasedOnlyAfterItsEarlyWriteIsDone(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	control := &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{queryGroup}}
	first := &leasingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(), authority: fixedLease{deadline: time.Now().Add(time.Hour)}}
	owner := &fakePhaseTwoOwnership{
		assigned: []execution.QueryGroupIdentity{queryGroup},
		runners:  map[execution.QueryGroupIdentity]phaseTwoQueryGroupRuntime{queryGroup: first},
	}
	bundle := mustPhaseTwoWorkerBundle(t, validGoAccessRuntimeConfig(), newPhaseTwoApplicationHealth(), control, owner)
	if err := bundle.Start(context.Background()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer func() { _ = bundle.Shutdown(context.Background()) }()
	waitSignal(t, first.leaseStarted, "lease maintenance")
	_, done, ok := bundle.EnterLease(queryGroup)
	if !ok {
		t.Fatal("no lease for an early write on a held Query Group")
	}
	finished := false
	defer func() {
		if !finished {
			done()
		}
	}()
	control.queryGroups = nil
	owner.setAssigned(nil)
	if err := bundle.refreshAndReconcile(context.Background(), true); err != nil {
		t.Fatalf("refreshAndReconcile() error = %v", err)
	}
	if _, _, ok := bundle.EnterLease(queryGroup); ok {
		t.Fatal("a lease handed after the Query Group moved away")
	}
	time.Sleep(100 * time.Millisecond) // fixed-wait: the lease must not be released while the early write is in flight; 100 ms is many release checks
	if released := first.releaseCount(); released != 0 {
		t.Fatalf("lease released %d time(s) while its early write was in flight", released)
	}
	finished = true
	done()
	if released := waitForRelease(t, first.fakePhaseTwoQueryGroup); released != 1 {
		t.Fatalf("release calls after the early write was done = %d, want exactly 1", released)
	}
}

// An early write's done counts once however often it is called: a second
// call leaves the Query Group's in-flight count at zero, not below it, and
// the next write is counted one.
func TestAnEarlyWritesDoneCountsOnceHoweverOftenCalled(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	lifecycle := &phaseTwoQueryGroupLifecycle{runner: &leasingPhaseTwoQueryGroup{fakePhaseTwoQueryGroup: newFakePhaseTwoQueryGroup(),
		authority: fixedLease{deadline: time.Unix(1_788_000_000, 0)}}}
	bundle := &phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{queryGroup: lifecycle}}
	_, done, ok := bundle.EnterLease(queryGroup)
	if !ok {
		t.Fatal("no lease for a held Query Group")
	}
	done()
	done()
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 0 {
		t.Fatalf("counted %d in flight after done twice, want none", counted)
	}
	_, again, _ := bundle.EnterLease(queryGroup)
	defer again()
	if counted, _ := bundle.slotsInFlight(lifecycle); counted != 1 {
		t.Fatalf("counted %d in flight for the next write, want one", counted)
	}
}
