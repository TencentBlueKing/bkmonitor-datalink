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
	"strconv"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// leaseAdmittingSink writes to the sink it wraps what the lease a Slot runs
// under leaves time for, as the production sink admits a batch
// (kafka.TriggerEventSink.WriteBatch), on the fixture's clock.
type leaseAdmittingSink struct {
	productionPhaseTwoEventSink
	now func() time.Time
}

func (sink *leaseAdmittingSink) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	needed := enginekafka.OutputAdmissionMargin + enginekafka.OutputBatchBound
	if authority, ok := execution.LeaseAuthorityFromContext(ctx); ok {
		remaining := authority.Deadline().Sub(sink.now())
		if remaining < needed {
			if confirmer, ok := authority.(execution.LeaseConfirmer); ok && confirmer.Confirm(ctx, sink.now()) == nil {
				remaining = authority.Deadline().Sub(sink.now())
			}
		}
		if remaining < needed {
			return &enginekafka.OutputDeferredError{Remaining: remaining, Needed: needed}
		}
	}
	return sink.productionPhaseTwoEventSink.WriteBatch(ctx, events)
}

// startLeasedSharedGroupFixture is startSharedGroupFixture with a Query Group
// lease of 30 seconds and a sink that asks it before each batch. The worker
// session keeps the fixture's hours: it is renewed on the real clock, which
// the fixture's leaves behind at once.
func startLeasedSharedGroupFixture(t *testing.T) *cutoverStallFixture {
	t.Helper()
	return openCutoverFixtureSharing(t, nil, observability.Discard(observability.ComponentRuntime),
		func(ctx context.Context, client *redis.Client, _ config.Config) {
			installSharedGroup(t, ctx, client, sharedGroupOf(t, 1001, 1003))
		}, func(bundle *phaseTwoWorkerBundle) {
			shortQueryGroupLease(t, bundle)
		}, askingTheLease, 2)
}

// shortQueryGroupLease gives a Query Group's lease 30 seconds, its Worker's
// session as it was configured.
func shortQueryGroupLease(t *testing.T, bundle *phaseTwoWorkerBundle) {
	t.Helper()
	store := bundle.dependencies.Ownership.(*productionPhaseTwoOwnership).dependencies.Store.(*ownership.RedisStore)
	if err := store.ConfigureLeaseTTL(30 * time.Second); err != nil {
		t.Fatal(err)
	}
}

// askingTheLease has the sink ask the lease before each batch.
func askingTheLease(dependencies *phaseTwoProductionExternalDependencies) {
	prepare, now := dependencies.PrepareEvents, dependencies.Now
	dependencies.PrepareEvents = func(coordinates enginekafka.DecisionSinkConfig) (outputSinkOpener, error) {
		opener, err := prepare(coordinates)
		if err != nil {
			return nil, err
		}
		return outputSinkOpenerFunc(func() (productionPhaseTwoEventSink, error) {
			sink, err := opener.Open()
			if err != nil {
				return nil, err
			}
			return &leaseAdmittingSink{productionPhaseTwoEventSink: sink, now: now}, nil
		}), nil
	}
}

// pendingDueIn moves the time the record's pending content change takes
// effect to in from now on Redis's clock. Before now, it is as if the lease
// and the margin the change waits out had passed: due, and nobody has read it
// since.
func (fixture *cutoverStallFixture) pendingDueIn(ctx context.Context, in time.Duration) {
	fixture.t.Helper()
	key := fixture.production.dependencies.Store.(*ownership.RedisStore).AssignmentKey(fixture.queryGroup)
	pending, err := fixture.redisClient.HGet(ctx, key, "pending_content_scope").Result()
	if err != nil || pending == "" {
		fixture.t.Fatalf("the record after the cutover = (%q, %v), want a change pending under the live lease", pending, err)
	}
	now, err := fixture.redisClient.Time(ctx).Result()
	if err != nil {
		fixture.t.Fatal(err)
	}
	if err := fixture.redisClient.HSet(ctx, key, "effective_at_ms", strconv.FormatInt(now.Add(in).UnixMilli(), 10)).Err(); err != nil {
		fixture.t.Fatal(err)
	}
}

// settlePending lets the change still pending, if one is, take effect and be
// read, so the next cutover finds the record on the group's own content.
func (fixture *cutoverStallFixture) settlePending(ctx context.Context) {
	fixture.t.Helper()
	key := fixture.production.dependencies.Store.(*ownership.RedisStore).AssignmentKey(fixture.queryGroup)
	if pending, err := fixture.redisClient.HExists(ctx, key, "pending_content_scope").Result(); err != nil {
		fixture.t.Fatal(err)
	} else if !pending {
		return
	}
	fixture.pendingDueIn(ctx, -time.Millisecond)
	fixture.clock.Add(1)
	if err := fixture.session.Confirm(ctx, fixture.now()); err != nil {
		fixture.t.Fatal(err)
	}
}

// A Slot in flight when its Query Group's content changes runs again under a
// Segment closed by then, which declares no content: its events are written
// on that round, whether the change is due and nobody has read it since or
// is due too soon for a batch to land before it. Two cutovers in a row, a
// strategy of the group leaving and coming back: the one that stayed writes
// its events for every Slot, each on the Slot's own round. The one that came
// back warms up on its first Slot back and writes from the next.
func TestEveryCutoverLeavesTheInFlightSlotOfAGroupTimeToWriteItsEvents(t *testing.T) {
	for _, change := range []struct {
		name string
		in   time.Duration
	}{{"due, read by nobody", -time.Millisecond}, {"due before a batch would land", 10 * time.Second}} {
		t.Run(change.name, func(t *testing.T) { t.Parallel(); twoCutoversWriteEverySlot(t, change.in) })
	}
}

func twoCutoversWriteEverySlot(t *testing.T, dueIn time.Duration) {
	fixture := startLeasedSharedGroupFixture(t)
	ctx := context.Background()
	slot := execution.EvaluationTime(fixture.base + 60)
	for _, cutover := range []struct {
		name string
		left []int64
	}{{"1003 leaves", []int64{1001}}, {"1003 comes back", []int64{1001, 1003}}} {
		fixture.stallInFlight(ctx, slot)
		installSharedGroup(t, ctx, fixture.redisClient, sharedGroupOf(t, cutover.left...))
		fixture.cutOverAt(ctx, slot+1)
		fixture.pendingDueIn(ctx, dueIn)
		for _, at := range []execution.EvaluationTime{slot, slot + 60} {
			due := max(fixture.now().UnixMilli(), firstRoundAtMillis(fixture.cfg, fixture.queryGroup, int64(at), 60))
			ended := fixture.runUntilEnded(ctx, at)
			if events := fixture.eventsFor(at, "1001"); len(events) == 0 {
				t.Errorf("%s: strategy 1001 wrote no event for Slot %d, which ended %q", cutover.name, at, ended)
			}
			if late := fixture.now().UnixMilli() - due; late > 5000 {
				t.Errorf("%s: Slot %d ended %q %d ms after its round, want on it", cutover.name, at, ended, late)
			}
		}
		fixture.settlePending(ctx)
		slot += 120
	}
	if ended := fixture.runUntilEnded(ctx, slot); ended != fullEnding {
		t.Errorf("the second Slot after 1003 came back ended %q, want FULL_COMPLETED", ended)
	}
	fixture.wantEvents(slot, []string{"1001", "1003"}, nil)
}
