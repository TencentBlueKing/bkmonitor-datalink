// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// confirmingLease is a lease held under a worker session as the early
// writer sees one: its deadline the horizon of its last confirmation, which
// a confirmation at at moves to at plus its TTL, short of a cap the record
// puts on it (a move's grace), or refuses with err (a fence gone stale).
type confirmingLease struct {
	mu       sync.Mutex
	deadline time.Time
	capAt    time.Time
	err      error
	confirms int
}

const confirmingLeaseTTL = 30 * time.Second

func (lease *confirmingLease) Deadline() time.Time {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.deadline
}

func (lease *confirmingLease) Confirm(_ context.Context, at time.Time) error {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	lease.confirms++
	if lease.err != nil {
		return lease.err
	}
	lease.deadline = at.Add(confirmingLeaseTTL)
	if !lease.capAt.IsZero() && lease.capAt.Before(lease.deadline) {
		lease.deadline = lease.capAt
	}
	return nil
}

func (lease *confirmingLease) confirmed() int {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.confirms
}

// A lease held under a worker session has no renewal of its own: its
// deadline is its last fence check's horizon, and a group quiet for longer
// than that - no event its Slot wrote, nothing that checked its fence - has
// a deadline past when its first point crosses. The writer confirms the
// lease once, as the sink does before it defers a batch, and writes the
// point on the deadline the confirmation gives (016 B5 section 9). A lease
// whose deadline is ahead is not confirmed. A confirmation the fence refuses,
// one capped short of now - the group moved away, its grace over - and a
// past deadline with nothing to confirm it are refused before anything is
// read.
func TestAnEarlyPointOnALeaseQuietPastItsHorizonIsWrittenOnceTheLeaseIsConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lease    execution.LeaseAuthority
		want     string
		confirms int
	}{
		{name: "quiet past its horizon", lease: &confirmingLease{deadline: earlyNow.Add(-40 * time.Second)},
			want: observability.RealtimeEarlyFired, confirms: 1},
		{name: "at its horizon", lease: &confirmingLease{deadline: earlyNow}, want: observability.RealtimeEarlyFired, confirms: 1},
		{name: "its horizon ahead", lease: &confirmingLease{deadline: earlyNow.Add(time.Second)},
			want: observability.RealtimeEarlyFired},
		{name: "the fence refused", lease: &confirmingLease{deadline: earlyNow.Add(-40 * time.Second), err: ownership.ErrStaleFence},
			want: observability.RealtimeEarlyRefusedNoLease, confirms: 1},
		{name: "confirmed short of now, the grace over", lease: &confirmingLease{deadline: earlyNow.Add(-40 * time.Second),
			capAt: earlyNow}, want: observability.RealtimeEarlyRefusedNoLease, confirms: 1},
		{name: "past its deadline, nothing to confirm it", lease: earlyLease{deadline: earlyNow.Add(-40 * time.Second)},
			want: observability.RealtimeEarlyRefusedNoLease},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
			r.leases.mu.Lock()
			r.leases.authority = tc.lease
			r.leases.mu.Unlock()
			add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10))
			result := r.next(t)
			fired := tc.want == observability.RealtimeEarlyFired
			if judged, written := len(r.judge.requests()) == 1, r.sink.batches() == 1; result != tc.want || judged != fired ||
				written != fired || r.leases.inFlight() != 0 {
				t.Fatalf("went %q, judged %v, written %v, %d in flight: want %q, judged and written %v, none in flight",
					result, judged, written, r.leases.inFlight(), tc.want, fired)
			}
			if confirming, ok := tc.lease.(*confirmingLease); ok && confirming.confirmed() != tc.confirms {
				t.Fatalf("confirmed %d times, want %d", confirming.confirmed(), tc.confirms)
			}
			if fired && (r.sink.under[0] != tc.lease || !r.sink.under[0].Deadline().After(earlyNow)) {
				t.Fatalf("written under %v, deadline %v: want the group's lease, its deadline past now", r.sink.under[0],
					r.sink.under[0].Deadline())
			}
		})
	}
}

// heldLease is a Query Group's lease as the ownership store holds it under
// worker-1's session, opened at opened for a second.
type heldLease struct {
	store   *ownership.RedisStore
	session *ownership.Session
	opened  time.Time
	// letGo ends worker-1's session, as the worker sees it; moved has the
	// Leader move the group to worker-2 and returns once worker-2 took its
	// lease.
	letGo func()
	moved func()
}

func newHeldLease(t *testing.T) heldLease {
	t.Helper()
	ctx := context.Background()
	server := redistest.Start(t)
	store, err := ownership.NewRedisStore(ownership.RedisStoreOptions{Address: server.Addr, Prefix: "alarmd-early-confirm-test",
		DialTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, PoolSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for deadline := testwait.Deadline(t); store.Ping(ctx) != nil; {
		if !time.Now().Before(deadline) {
			t.Fatal("the store never answered")
		}
		time.Sleep(10 * time.Millisecond) // fixed-wait: the store's own connection to a server already up
	}
	if err := store.ConfigureLeaseTTL(time.Second); err != nil {
		t.Fatal(err)
	}
	authority, err := store.AcquireControlLeader(ctx, "control-1", time.Now(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.PublishAssignment(ctx, authority, ownership.AssignmentDecision{QueryGroup: group, DesiredWorkerID: "worker-1",
		PlacementReason: ownership.PlacementRendezvous, DecidedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := store.AcquireWorkerSession(ctx, "worker-1", time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	held := true
	under := func() (ownership.WorkerSession, bool) {
		mu.Lock()
		defer mu.Unlock()
		return worker, held
	}
	opened := time.Now()
	session, err := ownership.OpenSessionUnder(ctx, store, group, under, opened, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return heldLease{store: store, session: session, opened: opened, letGo: func() {
		mu.Lock()
		defer mu.Unlock()
		held = false
	}, moved: func() {
		next, err := store.AcquireWorkerSession(ctx, "worker-2", time.Now(), time.Minute)
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := store.PublishAssignment(ctx, authority, ownership.AssignmentDecision{QueryGroup: group, DesiredWorkerID: "worker-2",
			HolderWorkerID: "worker-1", ExpectedRecordRevision: record.RecordRevision, PlacementReason: ownership.PlacementRebalance,
			DecidedAt: time.Now()}); err != nil {
			t.Error(err)
			return
		}
		for deadline := testwait.Deadline(t); ; {
			_, err := store.AcquireUnder(ctx, group, next, time.Now(), time.Minute)
			if err == nil {
				return
			}
			if !errors.Is(err, ownership.ErrLeaseBusy) || !time.Now().Before(deadline) {
				t.Errorf("worker-2 did not take the group: %v", err)
				return
			}
			time.Sleep(20 * time.Millisecond) // fixed-wait: the pace of worker-2's tries while worker-1's lease runs out
		}
	}}
}

// The same over a lease the ownership store holds under a worker session,
// as a Worker holds its Query Groups: quiet past its horizon, the session
// still held, the point is written on the lease the writer confirmed with
// the store; once the session is let go, it is refused.
func TestAnEarlyPointOnAStoreLeaseQuietPastItsHorizonIsWrittenOnceConfirmed(t *testing.T) {
	lease := newHeldLease(t)
	session, idle := lease.session, lease.opened.Add(5*time.Second)
	if session.Deadline().After(idle) || !session.Alive(idle) {
		t.Fatalf("idle: Deadline() = %v, alive %t; want the horizon passed and the lease alive", session.Deadline(), session.Alive(idle))
	}
	r := newEarlyRigAt(t, func() time.Time { return idle }, time.Unix(periodStart, 0), heldPlan(t, "7", "cpu_usage"))
	r.leases.mu.Lock()
	r.leases.authority = session
	r.leases.mu.Unlock()
	add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10))
	if result := r.next(t); result != observability.RealtimeEarlyFired || r.sink.batches() != 1 || r.sink.under[0] != session {
		t.Fatalf("quiet past its horizon: went %q, %d written; want it written under the session's lease", result, r.sink.batches())
	}
	if !session.Deadline().After(idle) {
		t.Fatalf("Deadline() = %v, want it moved past %v by the confirmation", session.Deadline(), idle)
	}
	lease.letGo()
	add(t, r.buckets, planOf("7"), at("b", 95, periodStart, 10))
	if result := r.next(t); result != observability.RealtimeEarlyRefusedNoLease || r.sink.batches() != 1 || len(r.judge.requests()) != 1 {
		t.Fatalf("the session let go: went %q, %d written, %d judged; want refused, nothing more read or written",
			result, r.sink.batches(), len(r.judge.requests()))
	}
	if !errors.Is(session.Confirm(context.Background(), idle.Add(time.Second)), ownership.ErrStaleFence) {
		t.Fatal("the session let go still confirms")
	}
}
