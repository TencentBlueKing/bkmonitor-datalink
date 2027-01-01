// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
)

// missedGrant is what a missed read waiting for a permit came to.
type missedGrant struct {
	permit *MissedReadPermit
	err    error
}

// waitForMissed has a missed read wait for a permit for within, and returns
// once it does, or was granted one.
func waitForMissed(t *testing.T, ctx context.Context, flights *FlightCoordinator, clock *mutableClock, within time.Duration) chan missedGrant {
	t.Helper()
	before := missedReads(flights)
	granted := make(chan missedGrant, 1)
	go func() {
		permit, err := flights.AcquireMissedReadPermit(ctx, clock.Now().Add(within))
		granted <- missedGrant{permit, err}
	}()
	until(t, "the missed read neither waits nor holds a permit", func() bool { return missedReads(flights) == before+1 })
	return granted
}

// missedReads is how many missed reads wait for a permit or hold one.
func missedReads(flights *FlightCoordinator) int {
	occupancy := flights.QueryPermitOccupancy()
	return occupancy.Waiting["missed"] + occupancy.MissedInflight
}

func until(t *testing.T, failing string, done func() bool) {
	t.Helper()
	for deadline := testwait.Deadline(t); !done(); {
		if time.Now().After(deadline) {
			t.Fatal(failing)
		}
		time.Sleep(time.Millisecond) // fixed-wait: the poll interval of a condition wait bounded by the test deadline
	}
}

func grantedMissed(t *testing.T, waiting chan missedGrant) *MissedReadPermit {
	t.Helper()
	select {
	case granted := <-waiting:
		if granted.permit == nil || granted.err != nil {
			t.Fatalf("a missed read got %v, %v; want a permit", granted.permit, granted.err)
		}
		return granted.permit
	case <-testwait.Expired(t):
		t.Fatal("a missed read was granted no permit")
	}
	return nil
}

func notGranted(t *testing.T, why string, waiting chan missedGrant) {
	t.Helper()
	select {
	case granted := <-waiting:
		t.Fatalf("%s: a missed read got %v, %v; want it waiting", why, granted.permit, granted.err)
	default:
	}
}

// waitForFormal has a formal query of operation wait for a permit.
func waitForFormal(t *testing.T, flights *FlightCoordinator, clock *mutableClock, group string, operation execution.Operation, channel string) chan *QueryPermit {
	t.Helper()
	before := flights.QueryPermitOccupancy().Waiting[channel]
	granted := make(chan *QueryPermit, 1)
	go func() {
		permit, err := flights.AcquireQueryPermit(context.Background(), execution.SlotIdentity{QueryGroup: execution.QueryGroupIdentity(group), EvaluationTime: 60},
			operation, clock.Now().Add(time.Minute))
		if err != nil {
			t.Error(err)
		}
		granted <- permit
	}()
	until(t, "the formal query never queued", func() bool { return flights.QueryPermitOccupancy().Waiting[channel] == before+1 })
	return granted
}

// Every Query Group may ask for its missed rounds in the minute the service
// is back: half of the pool is what they hold at once, however much of it is
// free, and one of a pool of one. One given back goes to the next.
func TestMissedReadsHoldNoMoreThanTheirShareAtOnce(t *testing.T) {
	for _, pool := range []struct{ permits, most int }{{16, 8}, {3, 1}, {1, 1}} {
		clock := newMutableClock(time.Unix(300, 0))
		limits := testRecoveryLimits()
		limits.ProcessQueryPermits, limits.RecoveryQueryPermits, limits.ReadyQueueCapacity = pool.permits, 0, 32
		flights, err := NewFlightCoordinatorWithRecovery(limits, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		var held []*MissedReadPermit
		for range pool.most {
			held = append(held, grantedMissed(t, waitForMissed(t, context.Background(), flights, clock, time.Minute)))
		}
		next := waitForMissed(t, context.Background(), flights, clock, time.Minute)
		notGranted(t, "their share held", next)
		if inflight := flights.queryPermitSnapshot().Inflight; inflight != pool.most {
			t.Fatalf("of %d permits missed reads hold %d, want %d", pool.permits, inflight, pool.most)
		}
		held[0].Release()
		held[0].Release() // a second release changes nothing
		held[0] = grantedMissed(t, next)
		for _, permit := range held {
			permit.Release()
		}
		if inflight := flights.queryPermitSnapshot().Inflight; inflight != 0 {
			t.Fatalf("after every release %d permits are still held", inflight)
		}
	}
}

// A missed read waits behind every formal query, a round's and a recovery's
// alike, one that came after it too.
func TestAMissedReadIsGrantedBehindEveryFormalQuery(t *testing.T) {
	clock := newMutableClock(time.Unix(300, 0))
	flights := lookbackFlights(t, clock)
	held := holdNormal(t, flights, clock, 16)
	missed := waitForMissed(t, context.Background(), flights, clock, time.Minute)
	formal := []chan *QueryPermit{
		waitForFormal(t, flights, clock, "round", execution.OperationNormal, "normal"),
		waitForFormal(t, flights, clock, "replay", execution.OperationReplay, "recovery"),
	}
	for index := range formal {
		held[index].Release()
	}
	for _, waiting := range formal {
		select {
		case permit := <-waiting:
			defer permit.Release()
		case <-testwait.Expired(t):
			t.Fatal("a permit given back went to no formal query waiting")
		}
	}
	notGranted(t, "two permits given back to two formal queries", missed)
	held[2].Release()
	grantedMissed(t, missed).Release()
	for _, permit := range held[3:] {
		permit.Release()
	}
}

// Of the missed reads waiting the one that has to be sent first is granted
// first, whichever came first.
func TestTheMissedReadToBeSentFirstIsGrantedFirst(t *testing.T) {
	clock := newMutableClock(time.Unix(300, 0))
	flights := lookbackFlights(t, clock)
	held := holdNormal(t, flights, clock, 16)
	later := waitForMissed(t, context.Background(), flights, clock, time.Minute)
	sooner := waitForMissed(t, context.Background(), flights, clock, 50*time.Second)
	held[0].Release()
	first := grantedMissed(t, sooner)
	notGranted(t, "the one permit given back", later)
	first.Release()
	grantedMissed(t, later).Release()
	for _, permit := range held[1:] {
		permit.Release()
	}
}

// A missed read whose time is up, or whose round ended, waits no more, and
// takes no permit given back after.
func TestAMissedReadStopsWaitingAtItsTime(t *testing.T) {
	clock := newMutableClock(time.Unix(300, 0))
	flights := lookbackFlights(t, clock)
	held := holdNormal(t, flights, clock, 16)
	if permit, err := flights.AcquireMissedReadPermit(context.Background(), clock.Now()); permit != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a missed read whose time is up got %v, %v", permit, err)
	}
	if permit, err := flights.AcquireMissedReadPermit(context.Background(), clock.Now().Add(10*time.Millisecond)); permit != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a missed read that waited to its time got %v, %v", permit, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	waiting := waitForMissed(t, ctx, flights, clock, time.Minute)
	cancel()
	select {
	case ended := <-waiting:
		if ended.permit != nil || !errors.Is(ended.err, context.Canceled) {
			t.Fatalf("the missed read of a round ended got %v, %v", ended.permit, ended.err)
		}
	case <-testwait.Expired(t):
		t.Fatal("the missed read of a round ended still waits")
	}
	for _, permit := range held {
		permit.Release()
	}
	if count, inflight := missedReads(flights), flights.queryPermitSnapshot().Inflight; count != 0 || inflight != 0 {
		t.Fatalf("%d missed reads wait or hold and %d permits are held, want none", count, inflight)
	}
}

// The lookback gives way to a missed read that waits for a permit it could
// have - and not to one its share keeps waiting, which would take none of it.
func TestTheLookbackYieldsToAMissedReadThatCouldRun(t *testing.T) {
	clock := newMutableClock(time.Unix(300, 0))
	flights := lookbackFlights(t, clock)
	var missed []*MissedReadPermit
	for range 8 {
		missed = append(missed, grantedMissed(t, waitForMissed(t, context.Background(), flights, clock, time.Minute)))
	}
	lookback, refused := flights.TryAcquireLookbackPermit()
	if lookback == nil {
		t.Fatalf("a pool with permits free refused the lookback: %q", refused)
	}
	held := holdNormal(t, flights, clock, 7) // the pool of 16 is full
	kept := waitForMissed(t, context.Background(), flights, clock, time.Minute)
	select {
	case <-lookback.Yield():
		t.Fatal("the lookback was asked to yield to a missed read its share keeps waiting")
	default:
	}
	missed[0].Release()
	missed[0] = grantedMissed(t, kept)
	missed[1].Release()
	held = append(held, holdNormal(t, flights, clock, 1)...) // full again, the share not
	could := waitForMissed(t, context.Background(), flights, clock, time.Minute)
	select {
	case <-lookback.Yield():
	case <-testwait.Expired(t):
		t.Fatal("a missed read waits for a permit and the lookback was not asked to yield")
	}
	lookback.Release()
	missed[1] = grantedMissed(t, could)
	for _, permit := range missed {
		permit.Release()
	}
	for _, permit := range held {
		permit.Release()
	}
}
