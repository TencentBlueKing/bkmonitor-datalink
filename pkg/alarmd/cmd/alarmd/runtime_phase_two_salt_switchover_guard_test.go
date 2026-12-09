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
	"bytes"
	"context"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// saltGuard is a series of the cutover fixture, warm, whose round a salt switchover under way has just skipped, its
// data crossing; the switchover since written behind every read. value is what the query service answers from here.
type saltGuard struct {
	t        *testing.T
	fixture  *cutoverStallFixture
	value    *atomic.Value
	skipped  int64
	required int
}

// skipUnderSaltSwitchover warms a series under a trigger window of three, has a rekey under way skip its next round, and
// writes the rekey ended. The skipped round decides nothing and moves nothing on (016 section 5.7): no query, no event
// though its data crosses, the series' State as it was, and a guard on the Level under SALT_SWITCHOVER requiring as many
// whole rounds as the Level decides over - the trigger window and the recovery window, less one: three.
func skipUnderSaltSwitchover(t *testing.T) *saltGuard {
	t.Helper()
	previousWindow := cutoverStallTriggerWindow
	cutoverStallTriggerWindow = 3
	t.Cleanup(func() { cutoverStallTriggerWindow = previousWindow })
	fixture := startCutoverFixture(t, nil)
	ctx := context.Background()
	guard := &saltGuard{t: t, fixture: fixture, value: &atomic.Value{}}
	guard.value.Store(float64(5))
	fixture.uqValue = func(int64) float64 { return guard.value.Load().(float64) }
	guard.required = int(fixture.requiredFullSlots(ctx))
	if guard.required != 3 {
		t.Fatalf("RequiredFullSlots = %d, want 3: a trigger window of three and a recovery window of one", guard.required)
	}
	key := fixture.cfg.PhaseTwo.Control.StrategyCachePrefix + saltswitch.Suffix
	write := func(record string) {
		t.Helper()
		if err := fixture.redisClient.HSet(ctx, key, "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
			t.Fatal(err)
		}
	}
	state := func() map[string]string {
		t.Helper()
		keys := fixture.stateOf(ctx, "1001")
		sort.Strings(keys)
		held := map[string]string{}
		for _, stateKey := range keys {
			dumped, err := fixture.redisClient.Dump(ctx, stateKey).Result()
			if err != nil {
				t.Fatal(err)
			}
			held[stateKey] = dumped
		}
		return held
	}
	// Normal until the series is warm: a whole round decided.
	slot := fixture.base + 60
	for warm := false; !warm; slot += 60 {
		if slot > fixture.base+600 {
			t.Fatal("not warm in nine Slots")
		}
		result, _, _ := guard.round(slot)
		warm = result.CompletionKind == execution.CompletionFull
	}
	// A rekey under way, the data crossing.
	write(fmt.Sprintf(`[{"kind":"rekey","from":%d,"to":null,"applied":false}]`, fixture.base-3600))
	guard.value.Store(float64(90))
	before := state()
	guard.skipped = slot
	if _, _, queries := guard.round(slot); queries != 0 {
		t.Fatalf("Slot %d sent %d queries, want it skipped", slot, queries)
	}
	if got := guard.kinds(slot); len(got) != 0 {
		t.Fatalf("the skipped Slot %d wrote %v, want nothing", slot, got)
	}
	if after := state(); len(after) == 0 || !equalDumps(before, after) {
		t.Fatalf("the skipped Slot %d moved the series' State: %d keys before, %d after", slot, len(before), len(after))
	}
	if observed, wanted, standing := fixture.levelGuard(ctx); !standing || observed != 0 || int(wanted) != guard.required {
		t.Fatalf("the Level guard after the skipped Slot %d: standing %t, observed %v of %v; want it standing, none of %d",
			slot, standing, observed, wanted, guard.required)
	}
	if envelope, _ := fixture.readPlanGapMarker(ctx); !gapReasonIs(envelope, contract.ReasonSaltSwitchover) {
		t.Fatalf("the gap after the skipped Slot %d: %v, want it under %s", slot, envelope, contract.ReasonSaltSwitchover)
	}
	write(fmt.Sprintf(`[{"kind":"rekey","from":%d,"to":%d,"applied":true}]`, fixture.base-3600, fixture.base-600))
	return guard
}

// round runs the Slot at slot, read when its group's read wait has passed: its result, what it observed, and how many
// queries it sent.
func (guard *saltGuard) round(slot int64) (execution.SlotExecutionResult, []observability.Observation, int64) {
	guard.t.Helper()
	fixture := guard.fixture
	fixture.clock.Store(firstRoundAtMillis(fixture.cfg, fixture.queryGroup, slot, 60))
	before, queries := len(fixture.observed()), fixture.uqCalls.Load()
	result, attempted, err := fixture.runner.RunOne(context.Background())
	if err != nil || !attempted || !result.Completed {
		guard.t.Fatalf("Slot %d RunOne = (%+v, %t, %v), want a completed Slot", slot, result, attempted, err)
	}
	return result, fixture.observed()[before:], fixture.uqCalls.Load() - queries
}

// kinds is the kinds of the events strategy 1001 wrote for the Slot at slot.
func (guard *saltGuard) kinds(slot int64) []string {
	var kinds []string
	for _, event := range guard.fixture.eventsAt(execution.EvaluationTime(slot)) {
		kinds = append(kinds, event.EventKind)
	}
	return kinds
}

// The whole rounds after a round skipped for a salt switchover whose windows still hold the skipped period cannot say
// the Level normal - the skipped period might have crossed - and are held by the guard the skip opened: each completes
// GAP_GUARD_WARMING under SALT_SWITCHOVER with no event. The round that completes the guard's requirement is the first
// whose windows hold none, and is decided whole.
func TestTheRoundsAfterASaltSwitchoverAreHeldByTheGuardItsSkipOpens(t *testing.T) {
	guard := skipUnderSaltSwitchover(t)
	guard.value.Store(float64(5))
	for held := 1; held < guard.required; held++ {
		next := guard.skipped + int64(held)*60
		_, observed, queries := guard.round(next)
		cause, reason := committedCause(observed)
		if queries == 0 || cause != string(execution.CauseGapGuardWarming) || reason != contract.ReasonSaltSwitchover {
			t.Fatalf("Slot %d, round %d after the skip: %d queries, committed %s/%s; want it read and held, %s/%s",
				next, held, queries, cause, reason, execution.CauseGapGuardWarming, contract.ReasonSaltSwitchover)
		}
		if got := guard.kinds(next); len(got) != 0 {
			t.Fatalf("Slot %d, round %d after the skip, wrote %v; want nothing while held", next, held, got)
		}
	}
	decided := guard.skipped + int64(guard.required)*60
	result, _, _ := guard.round(decided)
	if got := guard.kinds(decided); result.CompletionKind != execution.CompletionFull || len(got) != 0 {
		t.Fatalf("Slot %d, round %d after the skip: %s, wrote %v; want it decided whole, normal", decided, guard.required,
			result.CompletionKind, got)
	}
	if _, _, standing := guard.fixture.levelGuard(context.Background()); standing {
		t.Fatalf("the Level guard still stands after the round %d that completes it", guard.required)
	}
}

// A crossing the first round after the skip reads proves the Level abnormal whatever the skipped period held: it is
// decided under the guard and alerts there. What the guard holds back is a normal and a recovery.
func TestACrossingAfterASaltSwitchoverAlertsUnderTheGuard(t *testing.T) {
	guard := skipUnderSaltSwitchover(t)
	guard.value.Store(float64(90))
	next := guard.skipped + 60
	guard.round(next)
	if got := guard.kinds(next); len(got) != 1 || got[0] != contract.TriggerEventAbnormal {
		t.Fatalf("Slot %d, the round after the skip reading a crossing, wrote %v; want it alerting", next, got)
	}
}

func equalDumps(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, dumped := range left {
		if !bytes.Equal([]byte(dumped), []byte(right[key])) {
			return false
		}
	}
	return true
}

// gapReasonIs says every scope of a persisted gap marker stands under reason.
func gapReasonIs(envelope map[string]any, reason string) bool {
	scopes, _ := envelope["scopes"].([]any)
	for _, entry := range scopes {
		scope, _ := entry.(map[string]any)
		if scope["ReasonCode"] != reason {
			return false
		}
	}
	return len(scopes) > 0
}
