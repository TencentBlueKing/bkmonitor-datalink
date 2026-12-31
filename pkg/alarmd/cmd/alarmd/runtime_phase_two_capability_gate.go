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
	"strings"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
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
//
// With no worker ready there is nobody to ask, and the source round is told
// so, as it is when the registry cannot be read: the Catalog keeps each item
// the way it was last published (ownership.CapabilityGate.Asked).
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
	// decodeHolds are the topics failing to decode the source round holds to
	// polling (016 section 5.6), decided on each round's ready set; observe,
	// when set, is told the holds each decision begins and how many it holds.
	decodeHolds        controlplane.RealtimeDecodeHolds
	observeDecodeHolds func(begun []controlplane.RealtimeDecodeHold, held int)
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
// else the registry's now; false when neither is to be had, and the next
// round reads again.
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
// every ready worker declares ownership.CapabilityRealtimeInput (016 B7), not
// known while none is ready. The topics' holds are decided on workers'
// reports, and stand as they are while there is no worker to report.
func (gate *readyWorkersGate) realtimeInput(ctx context.Context) controlplane.RealtimeInputAdmission {
	workers, known := gate.ready(ctx)
	if !known {
		return controlplane.RealtimeInputAdmission{}
	}
	decided, basereport := ownership.RealtimeInputAdmission(workers), ownership.RealtimeBasereportAdmission(workers)
	if !decided.Asked() {
		return controlplane.RealtimeInputAdmission{}
	}
	admission := controlplane.RealtimeInputAdmission{Admitted: decided.Admitted, Known: true,
		Unaware:            append([]string(nil), decided.Unaware...),
		BasereportAdmitted: basereport.Admitted, BasereportUnaware: append([]string(nil), basereport.Unaware...)}
	reports := map[controlplane.RealtimeTopicKey][]controlplane.RealtimeDecodeReport{}
	for _, worker := range workers {
		for _, failing := range worker.RealtimeDecodeFailing {
			if gate.clock().Sub(failing.Since) < controlplane.RealtimeDecodeHoldAfter {
				// It judges these periods on the query service meanwhile.
				continue
			}
			key := controlplane.RealtimeTopicKey{Cluster: failing.Cluster, Topic: failing.Topic}
			reports[key] = append(reports[key], controlplane.RealtimeDecodeReport{Worker: worker.WorkerID, Reason: failing.Reason,
				Since: failing.Since})
		}
	}
	fields := map[controlplane.RealtimeTopicKey][]controlplane.RealtimeMetricFieldsReport{}
	for _, worker := range workers {
		for _, topic := range worker.RealtimeMetricFields {
			key := controlplane.RealtimeTopicKey{Cluster: topic.Cluster, Topic: topic.Topic}
			fields[key] = append(fields[key], controlplane.RealtimeMetricFieldsReport{Worker: worker.WorkerID,
				Fields: slices.Sorted(slices.Values(topic.Fields))})
		}
	}
	for _, reports := range fields {
		slices.SortFunc(reports, func(left, right controlplane.RealtimeMetricFieldsReport) int {
			return strings.Compare(left.Worker, right.Worker)
		})
	}
	if len(fields) > 0 {
		admission.MetricFields = fields
	}
	held, begun := gate.decodeHolds.Decide(gate.clock(), reports)
	if len(held) > 0 {
		admission.DecodeFailing = held
	}
	if gate.observeDecodeHolds != nil {
		gate.observeDecodeHolds(begun, len(held))
	}
	return admission
}

// decodeFailingFacts are the topics held to polling as failing to decode, or let back, as the page shows them.
func (gate *readyWorkersGate) decodeFailingFacts() []fleet.RealtimeDecodeFailingFacts {
	if gate == nil {
		return nil
	}
	holds := gate.decodeHolds.Holds()
	if len(holds) == 0 {
		return nil
	}
	out := make([]fleet.RealtimeDecodeFailingFacts, 0, len(holds))
	for _, hold := range holds {
		facts := fleet.RealtimeDecodeFailingFacts{Cluster: hold.Cluster, Topic: hold.Topic, Reason: hold.Reason, Workers: hold.Workers,
			Since: hold.Since.UTC(), HeldAt: hold.HeldAt.UTC(), Until: hold.Until.UTC(), HoldSeconds: hold.Hold.Seconds(), Retries: hold.Retries}
		if !hold.LetBackAt.IsZero() {
			letBack := hold.LetBackAt.UTC()
			facts.LetBackAt = &letBack
		}
		out = append(out, facts)
	}
	return out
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
	return controlplane.PieceSplitAdmission{Known: true, Ready: shard.Ready, InitialBound: commonInitialBound(workers), ShardUnaware: slices.Clone(shard.Unaware),
		PieceUnaware: slices.Clone(piece.Unaware), NoDataUnaware: slices.Clone(noData.Unaware)}
}

// New pieces have no owners yet. Only use a bound common to the ready set:
// one small replica must not permanently multiply the pieces of every group.
func commonInitialBound(workers []ownership.WorkerRegistration) uint64 {
	var share uint64
	for i, w := range workers {
		if w.Load == nil || (i > 0 && w.Load.RetainedShareBytes != share) {
			return 0
		}
		share = w.Load.RetainedShareBytes
	}
	return worker.InitialSeriesPlanBound(share)
}

// multiDetect is the release of items detected over several inputs for a
// source round, not known while no worker is ready.
func (gate *readyWorkersGate) multiDetect(ctx context.Context) controlplane.MultiDetectAdmission {
	workers, known := gate.ready(ctx)
	if !known {
		return controlplane.MultiDetectAdmission{}
	}
	decided := ownership.MultiDetectAdmission(workers)
	if !decided.Asked() {
		return controlplane.MultiDetectAdmission{}
	}
	return controlplane.MultiDetectAdmission{Admitted: decided.Admitted, Known: true,
		Unaware: append([]string(nil), decided.Unaware...)}
}
