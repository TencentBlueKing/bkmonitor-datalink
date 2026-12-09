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
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// recordingHoldings is the realtime input runtime as the bundle asks it, each ask kept as "held g/l" or "released g/l".
type recordingHoldings struct {
	mu    sync.Mutex
	asked []string
}

func (holdings *recordingHoldings) Held(queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle) {
	holdings.record("held", queryGroup, lifecycle)
}

func (holdings *recordingHoldings) Released(queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle) {
	holdings.record("released", queryGroup, lifecycle)
}

func (holdings *recordingHoldings) record(what string, queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle) {
	holdings.mu.Lock()
	defer holdings.mu.Unlock()
	holdings.asked = append(holdings.asked, what+" "+string(queryGroup)+"/"+string(rune('0'+lifecycle)))
}

func (holdings *recordingHoldings) snapshot() []string {
	holdings.mu.Lock()
	defer holdings.mu.Unlock()
	return append([]string(nil), holdings.asked...)
}

// realtimeBundle is a bundle holding group g under lifecycle, its realtime input asked of holdings, the groups the
// query port forgot kept.
func realtimeBundle(holdings *recordingHoldings, lifecycle realtimeruntime.Lifecycle) (*phaseTwoWorkerBundle,
	*phaseTwoQueryGroupLifecycle, *[]execution.QueryGroupIdentity) {
	forgotten := &[]execution.QueryGroupIdentity{}
	current := &phaseTwoQueryGroupLifecycle{realtime: lifecycle}
	bundle := &phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{"g": current},
		dependencies: phaseTwoWorkerBundleDependencies{RealtimeHoldings: holdings,
			RealtimeForget: func(queryGroup execution.QueryGroupIdentity) { *forgotten = append(*forgotten, queryGroup) }}}
	return bundle, current, forgotten
}

// A group's realtime input is held once a lifecycle, by the first realtime Slot of its Runner, under the lifecycle
// the Slot's ctx carries; a Slot of another lifecycle, or of none, holds nothing (016 B6 section 7b).
func TestARunnersRealtimeInputIsHeldOnceALifecycleByItsOwnSlot(t *testing.T) {
	holdings := &recordingHoldings{}
	bundle, _, _ := realtimeBundle(holdings, 3)
	bundle.holdRealtime(realtimeruntime.WithLifecycle(context.Background(), 2), "g")
	bundle.holdRealtime(context.Background(), "g")
	for range 3 {
		bundle.holdRealtime(realtimeruntime.WithLifecycle(context.Background(), 3), "g")
	}
	if got := holdings.snapshot(); !reflect.DeepEqual(got, []string{"held g/3"}) {
		t.Fatalf("asked %v, want held once under the Runner's own lifecycle", got)
	}
}

// A Slot still running as its group was detached - its lease lost, the handover not waiting for it - holds nothing:
// the Runner table no longer has its lifecycle, and the Released after the detach would never let it go.
func TestASlotOfADetachedRunnerHoldsNothing(t *testing.T) {
	holdings := &recordingHoldings{}
	bundle, _, _ := realtimeBundle(holdings, 3)
	bundle.mu.Lock()
	delete(bundle.runners, "g")
	bundle.mu.Unlock()
	bundle.holdRealtime(realtimeruntime.WithLifecycle(context.Background(), 3), "g")
	if got := holdings.snapshot(); len(got) != 0 {
		t.Fatalf("asked %v, want nothing of a detached Runner", got)
	}
}

// A detached Runner's lifecycle lets go of what it held, once; one that held nothing lets go of nothing. Either way
// the query port forgets the group.
func TestADetachedRunnerLetsGoOfWhatItsLifecycleHeld(t *testing.T) {
	holdings := &recordingHoldings{}
	bundle, current, forgotten := realtimeBundle(holdings, 3)
	bundle.releaseRealtime("g", current)
	bundle.holdRealtime(realtimeruntime.WithLifecycle(context.Background(), 3), "g")
	bundle.releaseRealtime("g", current)
	bundle.releaseRealtime("g", current)
	if got := holdings.snapshot(); !reflect.DeepEqual(got, []string{"held g/3", "released g/3"}) {
		t.Fatalf("asked %v, want released once, and only what was held", got)
	}
	if !reflect.DeepEqual(*forgotten, []execution.QueryGroupIdentity{"g", "g", "g"}) {
		t.Fatalf("forgotten %v, want the group forgotten at each release", *forgotten)
	}
}

// A group whose Slot reads realtime input no more is let go of under the Slot's lifecycle, and held again should a
// later Slot read it again; a Slot of another lifecycle lets go of nothing.
func TestAGroupNoLongerReadingRealtimeInputIsLetGoOfUnderItsLifecycle(t *testing.T) {
	holdings := &recordingHoldings{}
	bundle, _, _ := realtimeBundle(holdings, 3)
	own := realtimeruntime.WithLifecycle(context.Background(), 3)
	bundle.holdRealtime(own, "g")
	bundle.unholdRealtime(realtimeruntime.WithLifecycle(context.Background(), 2), "g")
	bundle.unholdRealtime(own, "g")
	bundle.holdRealtime(own, "g")
	if got := holdings.snapshot(); !reflect.DeepEqual(got, []string{"held g/3", "released g/3", "held g/3"}) {
		t.Fatalf("asked %v, want let go of under its own lifecycle and held again", got)
	}
}

// releaseOrderHoldings is the realtime input runtime keeping, at each Released, how many times the Runner's lease had
// been released by then.
type releaseOrderHoldings struct {
	recordingHoldings
	runner       *fakePhaseTwoQueryGroup
	leaseAtFirst int
}

func (holdings *releaseOrderHoldings) Released(queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle) {
	holdings.runner.mu.Lock()
	holdings.leaseAtFirst = holdings.runner.releaseCalls
	holdings.runner.mu.Unlock()
	holdings.recordingHoldings.Released(queryGroup, lifecycle)
}

// A group handed over lets go of what its lifecycle held of its realtime input once its Slot is drained, and before
// its lease is given back: the Slot that was running took its period first, and the next owner holds the group from
// where its Progress stands.
func TestAGroupHandedOverLetsGoOfItsRealtimeInputBeforeItsLease(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	cfg.ShutdownTimeout = config.Duration(50 * time.Millisecond)
	runner := newFakePhaseTwoQueryGroup()
	bundle := mustPhaseTwoWorkerBundle(t, cfg, newPhaseTwoApplicationHealth(), &fakePhaseTwoControl{}, &fakePhaseTwoOwnership{runner: runner})
	holdings := &releaseOrderHoldings{runner: runner, leaseAtFirst: -1}
	bundle.dependencies.RealtimeHoldings = holdings
	lifecycle := &phaseTwoQueryGroupLifecycle{runner: runner, cancel: func() {}, done: make(chan struct{}), realtime: 5}
	close(lifecycle.done)
	lifecycle.realtimeHeld.Store(true)
	bundle.maintenanceWG.Add(1)
	bundle.handOverQueryGroup("query-group-1", lifecycle)
	if got := holdings.snapshot(); !reflect.DeepEqual(got, []string{"released query-group-1/5"}) || holdings.leaseAtFirst != 0 {
		t.Fatalf("asked %v with the lease released %d times by then, want released once before the lease", got, holdings.leaseAtFirst)
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.releaseCalls != 1 {
		t.Fatalf("lease released %d times, want 1", runner.releaseCalls)
	}
}

// Each Runner the bundle starts is given a realtime lifecycle of its own, from one: a Slot of one is never compared
// with, nor holds under, another's (016 B6 section 7b).
func TestEachRunnerIsGivenARealtimeLifecycleOfItsOwn(t *testing.T) {
	first, second := newFakePhaseTwoQueryGroup(), newFakePhaseTwoQueryGroup()
	bundle := mustPhaseTwoWorkerBundle(t, validGoAccessRuntimeConfig(), newPhaseTwoApplicationHealth(), &fakePhaseTwoControl{},
		&fakePhaseTwoOwnership{runner: first})
	ctx, cancel := context.WithCancel(context.Background())
	bundle.maintenanceCtx = ctx
	bundle.assigned = map[execution.QueryGroupIdentity]struct{}{"g1": {}, "g2": {}}
	started := bundle.startQueryGroup(ctx, "g1", first) && bundle.startQueryGroup(ctx, "g2", second)
	bundle.mu.RLock()
	one, two := bundle.runners["g1"], bundle.runners["g2"]
	bundle.mu.RUnlock()
	cancel()
	bundle.maintenanceWG.Wait()
	if !started || one == nil || two == nil || one.realtime == 0 || two.realtime == 0 || one.realtime == two.realtime {
		t.Fatalf("started %v, lifecycles %v and %v; want each Runner its own, from one", started, one, two)
	}
}

// A group whose lease is lost lets go of what its lifecycle held of its realtime input once it is off the Runner
// table, at once and before its lease is released - a lost lease waits for no Slot - on either path a lost lease
// takes.
func TestALostGroupLetsGoOfItsRealtimeInputAtOnce(t *testing.T) {
	for name, lose := range map[string]func(*phaseTwoWorkerBundle, *phaseTwoQueryGroupLifecycle){
		"lease ended": func(bundle *phaseTwoWorkerBundle, lifecycle *phaseTwoQueryGroupLifecycle) {
			bundle.detachLostQueryGroup("g", lifecycle, errors.New("fixture: lease lost"))
		},
		"stopped": func(bundle *phaseTwoWorkerBundle, lifecycle *phaseTwoQueryGroupLifecycle) {
			bundle.stopLostQueryGroup("g", lifecycle, errors.New("fixture: lease lost"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validGoAccessRuntimeConfig()
			cfg.ShutdownTimeout = config.Duration(50 * time.Millisecond)
			runner := newFakePhaseTwoQueryGroup()
			bundle := mustPhaseTwoWorkerBundle(t, cfg, newPhaseTwoApplicationHealth(), &fakePhaseTwoControl{}, &fakePhaseTwoOwnership{runner: runner})
			holdings := &releaseOrderHoldings{runner: runner, leaseAtFirst: -1}
			bundle.dependencies.RealtimeHoldings = holdings
			lifecycle := &phaseTwoQueryGroupLifecycle{runner: runner, cancel: func() {}, done: make(chan struct{}), realtime: 4}
			close(lifecycle.done)
			lifecycle.realtimeHeld.Store(true)
			bundle.mu.Lock()
			bundle.setRunnerLocked("g", lifecycle)
			bundle.mu.Unlock()
			lose(bundle, lifecycle)
			if got := holdings.snapshot(); !reflect.DeepEqual(got, []string{"released g/4"}) || holdings.leaseAtFirst != 0 {
				t.Fatalf("asked %v with the lease released %d times by then, want released once before the lease", got, holdings.leaseAtFirst)
			}
		})
	}
}
