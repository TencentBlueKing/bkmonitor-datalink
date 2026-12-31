// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"
)

// A round that is answered after an outage asks for the rounds it missed
// before it is judged (018), and every Query Group may be answered in the
// same minute: the one the query service has just come back in. A permit for
// such a read is granted behind every formal query - only when none is
// waiting for a permit, normal or recovery - and to no more than a share of
// the pool at once. It is waited for, unlike the lookback's: the round is
// judged once and what it did not ask for by then is not asked for again.
//
// Of the reads waiting the one that has to be sent first goes first. One
// granted runs to its end and does not yield.
//
// Like the lookback's it is no Operation: it has its own inflight count and
// held seconds, and the process total includes it.

// missedReadShare is the part of the process's query permits missed reads
// hold at once at most, one of so many. A round given no permit in its time
// is lost for good, a normal query that times out for one is missed itself
// and asked for by the round after: half of them, of what a load test of
// every Query Group back in one minute lost at an eighth, a quarter and half
// (018 section 5). The rest is the normal rounds' whatever is out.
const missedReadShare = 2

// MissedReadPermit is one missed read's share of the query budget.
type MissedReadPermit struct {
	coordinator *FlightCoordinator
	id          uint64
	once        sync.Once
}

// Release returns the permit; a second call does nothing.
func (permit *MissedReadPermit) Release() {
	if permit == nil || permit.coordinator == nil {
		return
	}
	permit.once.Do(func() { permit.coordinator.releaseMissedReadPermit(permit.id) })
}

type missedReadWaiter struct {
	deadline time.Time
	grant    chan *MissedReadPermit
}

// AcquireMissedReadPermit waits for a permit until deadline, and returns
// context.DeadlineExceeded when none came by then.
func (coordinator *FlightCoordinator) AcquireMissedReadPermit(ctx context.Context, deadline time.Time) (*MissedReadPermit, error) {
	if coordinator == nil || !coordinator.recoveryEnabled {
		return nil, ErrRecoveryLimitsInvalid
	}
	if deadline.IsZero() {
		return nil, errors.New("alarmd scheduler: a missed read's permit is waited for until a time")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !deadline.After(coordinator.now()) {
		return nil, context.DeadlineExceeded
	}
	waiter := &missedReadWaiter{deadline: deadline, grant: make(chan *MissedReadPermit, 1)}
	coordinator.mu.Lock()
	coordinator.missedWaiters = append(coordinator.missedWaiters, waiter)
	coordinator.dispatchQueryPermitsLocked()
	if coordinator.missedWaitingLocked(waiter) && coordinator.missedInflight < coordinator.missedReadsMostLocked() {
		coordinator.yieldLookbackLocked()
	}
	coordinator.mu.Unlock()
	timer := time.NewTimer(deadline.Sub(coordinator.now()))
	defer timer.Stop()
	var ended error
	select {
	case permit := <-waiter.grant:
		return permit, nil
	case <-ctx.Done():
		ended = ctx.Err()
	case <-timer.C:
		ended = context.DeadlineExceeded
	}
	coordinator.mu.Lock()
	waiting := coordinator.missedWaitingLocked(waiter)
	if waiting {
		coordinator.dropMissedWaiterLocked(waiter)
	}
	coordinator.mu.Unlock()
	if !waiting {
		(<-waiter.grant).Release()
	}
	return nil, ended
}

// missedReadsMostLocked is how many missed reads hold a permit at once at
// most.
func (coordinator *FlightCoordinator) missedReadsMostLocked() int {
	return max(coordinator.limits.ProcessQueryPermits/missedReadShare, 1)
}

func (coordinator *FlightCoordinator) missedWaitingLocked(waiter *missedReadWaiter) bool {
	for _, waiting := range coordinator.missedWaiters {
		if waiting == waiter {
			return true
		}
	}
	return false
}

func (coordinator *FlightCoordinator) dropMissedWaiterLocked(waiter *missedReadWaiter) {
	for index, waiting := range coordinator.missedWaiters {
		if waiting == waiter {
			coordinator.missedWaiters = append(coordinator.missedWaiters[:index], coordinator.missedWaiters[index+1:]...)
			return
		}
	}
}

// grantMissedReadLocked grants a free permit no formal query waits for to the
// missed read that has to be sent first, and is false when there is none to
// grant it to or their share is held.
func (coordinator *FlightCoordinator) grantMissedReadLocked() bool {
	if len(coordinator.missedWaiters) == 0 || coordinator.missedInflight >= coordinator.missedReadsMostLocked() {
		return false
	}
	first := coordinator.missedWaiters[0]
	for _, waiter := range coordinator.missedWaiters[1:] {
		if waiter.deadline.Before(first.deadline) {
			first = waiter
		}
	}
	coordinator.dropMissedWaiterLocked(first)
	coordinator.queryInflight++
	coordinator.heldPeak.Observe(coordinator.now(), coordinator.queryInflight)
	coordinator.missedInflight++
	coordinator.permitSequence++
	permit := &MissedReadPermit{coordinator: coordinator, id: coordinator.permitSequence}
	if coordinator.missedHeld == nil {
		coordinator.missedHeld = make(map[uint64]time.Time)
	}
	coordinator.missedHeld[permit.id] = coordinator.now()
	first.grant <- permit
	return true
}

func (coordinator *FlightCoordinator) releaseMissedReadPermit(id uint64) {
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.queryInflight > 0 {
		coordinator.queryInflight--
	}
	if coordinator.missedInflight > 0 {
		coordinator.missedInflight--
	}
	if since, ok := coordinator.missedHeld[id]; ok {
		delete(coordinator.missedHeld, id)
		if elapsed := coordinator.now().Sub(since); elapsed > 0 {
			coordinator.missedSeconds += elapsed.Seconds()
		}
	}
	coordinator.dispatchQueryPermitsLocked()
}
