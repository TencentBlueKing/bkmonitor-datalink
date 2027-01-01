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
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// realtimeInputRound is what each source round reads of the realtime input
// (016 section 5.4): the channel records, read with the strategies from the
// strategy cache, and the admission. The admission is the capability gate's
// (016 section 7) on the ready set the last ownership round read
// (readyWorkersGate.realtimeInput): while a ready worker does not declare
// realtime-input.v1 every REAL_TIME item is read polled, noted
// REALTIME_INPUT_HELD with the workers that do not.
//
// A read that fails, or a hash of a schema this build does not read, keeps
// the records the last good read returned rather than reading every table as
// having none: one failed read would otherwise move every item that is read
// in process back to being polled for a round. Before any good read there is
// nothing to keep, and the round says so (ChannelsUnread): each item stays as
// it was published. A hash that is gone is no records.
type realtimeInputRound struct {
	reader controlplane.RealtimeChannelsHashReader
	prefix string
	// admission is the realtime input gate the round is read with (readyWorkersGate.realtimeInput); nil is no
	// worker known, and each item stays as it was published.
	admission func(context.Context) controlplane.RealtimeInputAdmission
	// observe hears each read's outcome and each record's it refused (controlplane.RealtimeChannelReadResults); nil
	// hears nothing.
	observe func(result string)
	// pieces is the split gates the round is read with (readyWorkersGate.pieces); nil splits nothing further.
	pieces func(context.Context) controlplane.PieceSplitAdmission
	// seriesPlans is where the round reads each realtime group's reading from its current owner
	// (withSeriesPlans); nil reads none, and no group is split further.
	seriesPlans atomic.Pointer[seriesPlanSource]
	// salt is the salt input of the round over the channels it read (saltInputs.input on the ready set), and now the
	// round's moment it is judged at; nil splits no group by salt.
	salt func(context.Context, map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel) controlplane.RealtimeSaltInput
	now  func() time.Time
	// acks writes the Leader's confirmations to metadata (saltAcks.write), each round whatever the admission: a
	// table's turning salt off waits on them; nil writes none.
	acks func(context.Context) error
	// spaceRoutes reads the space route for the spaces the last build named (016 B15); nil reads none, and every item
	// of a strategy scoped to a space keeps the filter it was published with.
	spaceRoutes func(context.Context) controlplane.RealtimeSpaceRoutes

	mu       sync.Mutex
	channels map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel
	// taken is that channels are a read's, a hash that is gone among them.
	taken bool
}

func newRealtimeInputRound(reader controlplane.RealtimeChannelsHashReader, prefix string,
	admission func(context.Context) controlplane.RealtimeInputAdmission, observe func(result string)) *realtimeInputRound {
	return &realtimeInputRound{reader: reader, prefix: prefix, admission: admission, observe: observe}
}

// seriesPlanStore is where the replicas' series plan readings are read (fleet.RedisStore.LoadSeriesPlans).
type seriesPlanStore interface {
	LoadSeriesPlans(ctx context.Context, replicas []string) (map[string]map[string]fleet.SeriesPlanReading, error)
}

// seriesPlanSource is the readings' store and the owners they are taken by.
type seriesPlanSource struct {
	store  seriesPlanStore
	owners func() (map[execution.QueryGroupIdentity]string, bool)
	// observe hears how each read went (controlplane.SeriesPlanReadResults); nil hears nothing.
	observe func(result string)
}

// withSeriesPlans has each round read every realtime group's reading from store, taken from the replica owners
// names for it alone (016 B9 section 11, 3c): a group just moved, its new owner not yet reporting, has none, whatever
// the replica it left still wrote. The fleet store opens with the control role, after the round. observe hears how
// each read went.
func (round *realtimeInputRound) withSeriesPlans(store seriesPlanStore, owners func() (map[execution.QueryGroupIdentity]string, bool),
	observe func(result string),
) {
	if round == nil || store == nil || owners == nil {
		return
	}
	round.seriesPlans.Store(&seriesPlanSource{store: store, owners: owners, observe: observe})
}

func (source *seriesPlanSource) heard(result string) {
	if source.observe != nil {
		source.observe(result)
	}
}

// readSeriesPlans is each realtime group's reading from its current owner, by the identity the group has now. No
// owners of this term, or a store it cannot read, is no reading of any group: a round splits none further on it, and
// joins none back (controlplane.RealtimeInput.SeriesPlans).
func (round *realtimeInputRound) readSeriesPlans(ctx context.Context) map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading {
	source := round.seriesPlans.Load()
	if source == nil {
		return nil
	}
	owners, known := source.owners()
	if !known {
		source.heard(controlplane.SeriesPlanReadOwnersUnknown)
		return nil
	}
	if len(owners) == 0 {
		source.heard(controlplane.SeriesPlanReadOK)
		return nil
	}
	replicas := make([]string, 0, len(owners))
	for _, owner := range owners {
		replicas = append(replicas, owner)
	}
	slices.Sort(replicas)
	lists, err := source.store.LoadSeriesPlans(ctx, slices.Compact(replicas))
	if err != nil {
		source.heard(controlplane.SeriesPlanReadFailed)
		return nil
	}
	source.heard(controlplane.SeriesPlanReadOK)
	readings := make(map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading)
	for group, owner := range owners {
		if reading, reported := lists[owner][string(group)]; reported {
			readings[group] = controlplane.SeriesPlanReading{Observed: reading.Observed, Bound: reading.Bound}
		}
	}
	return readings
}

func (round *realtimeInputRound) read(ctx context.Context) controlplane.RealtimeInput {
	// The gates first, outside the records' lock: they may read the registry.
	var admission controlplane.RealtimeInputAdmission
	if round.admission != nil {
		admission = round.admission(ctx)
	}
	var pieces controlplane.PieceSplitAdmission
	var readings map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading
	if admission.Admitted {
		if round.pieces != nil {
			pieces = round.pieces(ctx)
		}
		readings = round.readSeriesPlans(ctx)
	}
	read, err := controlplane.ReadRealtimeChannels(ctx, round.reader, round.prefix)
	if round.observe != nil {
		round.observe(read.Result)
		for _, refused := range read.Refused {
			round.observe(refused.Result)
		}
	}
	round.mu.Lock()
	switch {
	case err == nil && read.Result == controlplane.RealtimeChannelsOK:
		round.channels, round.taken = read.Channels, true
	case err == nil && read.Result == controlplane.RealtimeChannelsAbsent:
		round.channels, round.taken = nil, true
	}
	channels, taken := round.channels, round.taken
	round.mu.Unlock()
	if round.acks != nil {
		// A failed write is the next round's to make; past the hash's TTL metadata waits for none, and this Leader's
		// groups split by salt then leave by the switchover's own hard condition.
		_ = round.acks(ctx)
	}
	input := controlplane.RealtimeInput{Admission: admission, Channels: channels, ChannelsUnread: !taken, SeriesPlans: readings,
		Pieces: pieces}
	// A group split by salt is kept so while no worker is known, and its table's switchovers still send it back. While
	// the records are not read no table's are, and it is kept too: turning salt off waits for this Leader's word.
	if (admission.Admitted || !admission.Known) && taken && round.salt != nil {
		input.Salt = round.salt(ctx, channels)
	}
	if round.now != nil {
		input.Now = round.now()
	}
	if round.spaceRoutes != nil {
		input.SpaceRoutes = round.spaceRoutes(ctx)
	}
	return input
}
