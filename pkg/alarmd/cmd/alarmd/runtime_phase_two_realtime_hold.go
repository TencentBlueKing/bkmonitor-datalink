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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// phaseTwoRealtimeHoldings is the realtime input runtime as the bundle holds and lets go of its groups
// (realtimeruntime.Runtime).
type phaseTwoRealtimeHoldings interface {
	Held(queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle)
	Released(queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle)
}

// holdRealtime holds queryGroup's realtime input as its Runner reads a realtime Slot, once a lifecycle, under the
// lifecycle the Slot's ctx carries (realtimeruntime.WithLifecycle) and only while it is the group's current one: the
// Runner table is read under the bundle's lock, which a detach takes to take the Runner off it, so a Slot still
// running as its group was let go of - its lease lost, the handover not waiting for it - holds nothing that the
// Released after the detach would not let go of (016 B6 section 7b). Asking the runtime under the lock waits on
// nothing: Held holds in a goroutine of its own, and the runtime never takes the bundle's lock.
func (bundle *phaseTwoWorkerBundle) holdRealtime(ctx context.Context, queryGroup execution.QueryGroupIdentity) {
	holdings := bundle.dependencies.RealtimeHoldings
	lifecycle, ok := realtimeruntime.LifecycleOf(ctx)
	if holdings == nil || !ok {
		return
	}
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	current := bundle.runners[queryGroup]
	if current == nil || current.realtime != lifecycle || !current.realtimeHeld.CompareAndSwap(false, true) {
		return
	}
	holdings.Held(queryGroup, lifecycle)
}

// realtimeLifecycleCurrent says ctx's Slot is of the lifecycle queryGroup's Runner is held under now, as holdRealtime
// judges it: a Slot of a lifecycle before, or of none, is not.
func (bundle *phaseTwoWorkerBundle) realtimeLifecycleCurrent(ctx context.Context, queryGroup execution.QueryGroupIdentity) bool {
	lifecycle, ok := realtimeruntime.LifecycleOf(ctx)
	if !ok {
		return false
	}
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	current := bundle.runners[queryGroup]
	return current != nil && current.realtime == lifecycle
}

// unholdRealtime lets go of queryGroup's realtime input as a Slot of its current lifecycle reads it no more - its
// query revision moved it off realtime input - so its buckets stop filing points no Slot takes; a later realtime Slot
// holds it again.
func (bundle *phaseTwoWorkerBundle) unholdRealtime(ctx context.Context, queryGroup execution.QueryGroupIdentity) {
	holdings := bundle.dependencies.RealtimeHoldings
	lifecycle, ok := realtimeruntime.LifecycleOf(ctx)
	if holdings == nil || !ok {
		return
	}
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	current := bundle.runners[queryGroup]
	if current == nil || current.realtime != lifecycle || !current.realtimeHeld.CompareAndSwap(true, false) {
		return
	}
	holdings.Released(queryGroup, lifecycle)
}

// releaseRealtime lets go of the realtime input lifecycle held queryGroup's under, once its Runner is off the Runner
// table: after a handover's drain, so the Slot that was running took its period first, and at once on a lost lease.
// The query port forgets the group either way.
func (bundle *phaseTwoWorkerBundle) releaseRealtime(queryGroup execution.QueryGroupIdentity, lifecycle *phaseTwoQueryGroupLifecycle) {
	if forget := bundle.dependencies.RealtimeForget; forget != nil {
		forget(queryGroup)
	}
	holdings := bundle.dependencies.RealtimeHoldings
	if holdings == nil || lifecycle == nil || !lifecycle.realtimeHeld.Swap(false) {
		return
	}
	holdings.Released(queryGroup, lifecycle.realtime)
}
