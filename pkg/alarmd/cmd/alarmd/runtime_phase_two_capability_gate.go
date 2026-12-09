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
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// readyWorkersGate carries the ready set the round that reads the ready
// workers - the Leader's ownership round, every reconcile interval - read to
// the round that builds the Catalog, the source round, for the capabilities
// the Catalog is built by: items detected over several inputs (015 F1 6.2)
// are in it only while every ready worker declares
// ownership.CapabilityMultiDetect, a REAL_TIME item reads realtime input
// only while every ready worker declares ownership.CapabilityRealtimeInput
// (016 B7). A worker without the capability refuses what needs it, and with
// it the whole Slot of its Query Group.
//
// Until an ownership round of this process has recorded a ready set - a new
// Leader's source round may come first - or when the one it recorded is
// older than a Leader's ownership rounds come (fresh), the source round
// reads the registry itself once, rather than take no ready set for a fleet
// that cannot run them and withdraw every such item for a round on each
// failover, or take a ready set from before it last lost the Leader's place.
type readyWorkersGate struct {
	current atomic.Pointer[readyWorkersRecord]
	// owners is the Query Groups' owners the last ownership round settled,
	// whose readings of a group the source round takes (016 B9 section 11,
	// 3c).
	owners atomic.Pointer[ownersRecord]
	// list reads the ready workers when no ownership round has; now is the
	// clock their registrations are judged ready at.
	list func(context.Context, time.Time) ([]ownership.WorkerRegistration, ownership.ControlReadStats, error)
	now  func() time.Time
	// fresh is how old a record the source round takes: two reconcile
	// intervals, the time between two ownership rounds of a Leader with a
	// round to spare. Older, this process has not run one since - it lost
	// the Leader's place and may have it again - and the ready set it
	// recorded is another fleet's: a worker of the release before may have
	// joined meanwhile, and another Leader held the item for it. Zero takes
	// any record.
	fresh time.Duration
}

// readyWorkersRecord is one ready set, and when it was read.
type readyWorkersRecord struct {
	workers []ownership.WorkerRegistration
	at      time.Time
}

// ownersRecord is one round's owners, and when they were settled.
type ownersRecord struct {
	owners map[execution.QueryGroupIdentity]string
	at     time.Time
}

// recordOwners keeps the owners an ownership round settled, its final ones
// after its moves.
func (gate *readyWorkersGate) recordOwners(owners map[execution.QueryGroupIdentity]string) {
	if gate == nil {
		return
	}
	gate.owners.Store(&ownersRecord{owners: maps.Clone(owners), at: gate.clock()})
}

// currentOwners is the owners the last ownership round of this process
// settled; false before it has, or when that round is older than fresh: the
// owners are another term's, and no group's reading is taken by them.
func (gate *readyWorkersGate) currentOwners() (map[execution.QueryGroupIdentity]string, bool) {
	if gate == nil {
		return nil, false
	}
	current := gate.owners.Load()
	if current == nil || (gate.fresh > 0 && gate.clock().Sub(current.at) > gate.fresh) {
		return nil, false
	}
	return current.owners, true
}

// record keeps the ready set an ownership round read.
func (gate *readyWorkersGate) record(workers []ownership.WorkerRegistration) {
	if gate == nil {
		return
	}
	gate.current.Store(&readyWorkersRecord{workers: slices.Clone(workers), at: gate.clock()})
}

func (gate *readyWorkersGate) clock() time.Time {
	if gate.now != nil {
		return gate.now()
	}
	return time.Now()
}

// ready is the ready set for a source round: the last ownership round's,
// else the registry's now; false when neither is to be had - a registry it
// cannot read admits nothing, and the next round reads again.
func (gate *readyWorkersGate) ready(ctx context.Context) ([]ownership.WorkerRegistration, bool) {
	if gate == nil {
		return nil, false
	}
	at := gate.clock()
	if current := gate.current.Load(); current != nil && (gate.fresh <= 0 || at.Sub(current.at) <= gate.fresh) {
		return current.workers, true
	}
	if gate.list == nil {
		return nil, false
	}
	workers, _, err := gate.list(ctx, at)
	if err != nil {
		return nil, false
	}
	gate.record(workers)
	return gate.current.Load().workers, true
}

// realtimeInput is the realtime input gate for a source round: admitted while
// every ready worker declares ownership.CapabilityRealtimeInput (016 B7).
func (gate *readyWorkersGate) realtimeInput(ctx context.Context) controlplane.RealtimeInputAdmission {
	workers, known := gate.ready(ctx)
	if !known {
		return controlplane.RealtimeInputAdmission{}
	}
	decided := ownership.RealtimeInputAdmission(workers)
	return controlplane.RealtimeInputAdmission{Admitted: decided.Admitted, Known: true,
		Unaware: append([]string(nil), decided.Unaware...)}
}

// pieces is the split gates for a source round (016 B9 section 11, 3c): the
// workers of the ready set that do not declare the split contract, those
// that do not take their piece's series alone, and those that do not judge
// absence across pieces.
func (gate *readyWorkersGate) pieces(ctx context.Context) controlplane.PieceSplitAdmission {
	workers, known := gate.ready(ctx)
	if !known {
		return controlplane.PieceSplitAdmission{}
	}
	shard, piece := ownership.ShardSplitAdmission(workers), ownership.SeriesHashPiecesAdmission(workers)
	noData := ownership.CrossPieceNoDataAdmission(workers)
	return controlplane.PieceSplitAdmission{Known: true, Ready: shard.Ready, ShardUnaware: slices.Clone(shard.Unaware),
		PieceUnaware: slices.Clone(piece.Unaware), NoDataUnaware: slices.Clone(noData.Unaware)}
}

// multiDetect is the release of items detected over several inputs for a
// source round.
func (gate *readyWorkersGate) multiDetect(ctx context.Context) controlplane.MultiDetectAdmission {
	workers, known := gate.ready(ctx)
	if !known {
		return controlplane.MultiDetectAdmission{}
	}
	decided := ownership.MultiDetectAdmission(workers)
	return controlplane.MultiDetectAdmission{Admitted: decided.Admitted, Known: true,
		Unaware: append([]string(nil), decided.Unaware...)}
}
