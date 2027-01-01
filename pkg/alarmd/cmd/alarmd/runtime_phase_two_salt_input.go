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
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// saltInputs is what the Leader's source rounds split realtime groups by salt on (016 section 4): the tables'
// switchovers, read by windows; whether metadata waits for this Leader's confirmation, by acks - nil, never; and what
// the ready workers read of each topic, folded round by round into since when every row of it carried a salt.
type saltInputs struct {
	windows func(context.Context) map[string][]saltswitch.Window
	acks    func(context.Context) bool

	mu     sync.Mutex
	topics map[controlplane.RealtimeTopicKey]*saltSeen
	// softFailing is since when a soft condition of each table has failed in a row (controlplane's splitBySalt).
	softFailing map[string]time.Time
}

// saltSeen is what the Leader saw of a topic across rounds: each worker's counts as last read; since when every row
// read of it carried a salt, zero while that is not known; whether the latest round a row was read in read one
// without; and when a worker last reported it.
type saltSeen struct {
	counts   map[string]ownership.RealtimeSaltReading
	since    time.Time
	unsalted bool
	reported time.Time
}

// ofReady is the salt input of each round over the workers ready names, at now. The registry not read is as no worker
// ready: the switchovers are read either way, and turning a table's salt off, which waits for its groups to leave it,
// does not wait for the registry.
func (salt *saltInputs) ofReady(ready func(context.Context) ([]ownership.WorkerRegistration, bool), now func() time.Time,
) func(context.Context, map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel) controlplane.RealtimeSaltInput {
	return func(ctx context.Context, channels map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel) controlplane.RealtimeSaltInput {
		workers, _ := ready(ctx)
		return salt.input(ctx, workers, channels, now())
	}
}

// input is the salt input of a round at now, over the ready workers and the channels the round read: unknown without
// switchovers to read. A worker's counts are compared with its last; a worker started since - a count lower - is
// judged by its counts since it started. A round in which a worker read a row without a salt marks the topic unsalted
// and sets its since to zero; one in which rows were read and every one carried a salt clears the mark and starts its
// since where it was zero. A topic no worker reports for a round keeps what was seen of it, up to the soft hold. The
// workers agree on the topic's partitions where every one that has listed them - a worker yet to refresh reports none -
// lists the same. With no worker ready there is none to fail a soft condition, and none is dated as failing: a group
// split by salt is kept so however long that lasts.
func (salt *saltInputs) input(ctx context.Context, workers []ownership.WorkerRegistration,
	channels map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel, now time.Time) controlplane.RealtimeSaltInput {
	if salt == nil || salt.windows == nil {
		return controlplane.RealtimeSaltInput{}
	}
	input := controlplane.RealtimeSaltInput{Known: true,
		Unaware: slices.Clone(ownership.SaltPiecesAdmission(workers).Unaware)}
	if salt.acks != nil {
		input.Acks = salt.acks(ctx)
	}
	partitions := map[controlplane.RealtimeTopicKey]int32{}
	reported := map[controlplane.RealtimeTopicKey]map[string]ownership.RealtimeSaltReading{}
	for _, worker := range workers {
		for _, reading := range worker.RealtimeSalt {
			key := controlplane.RealtimeTopicKey{Cluster: reading.Cluster, Topic: reading.Topic}
			if reported[key] == nil {
				reported[key] = map[string]ownership.RealtimeSaltReading{}
			}
			reported[key][worker.WorkerID] = reading
			if reading.Partitions <= 0 {
				continue
			}
			agreed, seen := partitions[key]
			switch {
			case !seen:
				partitions[key] = reading.Partitions
			case agreed != reading.Partitions:
				partitions[key] = -1
			}
		}
	}
	salt.mu.Lock()
	if salt.topics == nil {
		salt.topics = map[controlplane.RealtimeTopicKey]*saltSeen{}
	}
	for key, readings := range reported {
		seen := salt.topics[key]
		if seen == nil {
			seen = &saltSeen{counts: map[string]ownership.RealtimeSaltReading{}}
			salt.topics[key] = seen
		}
		var salted, unsalted bool
		for worker, reading := range readings {
			last, had := seen.counts[worker]
			switch {
			case !had:
				// Its first counts are of rows read before this Leader saw any: no round to judge them in.
			case reading.Salted < last.Salted || reading.Unsalted < last.Unsalted:
				salted, unsalted = salted || reading.Salted > 0, unsalted || reading.Unsalted > 0
			default:
				salted, unsalted = salted || reading.Salted > last.Salted, unsalted || reading.Unsalted > last.Unsalted
			}
		}
		seen.counts, seen.reported = readings, now
		switch {
		case unsalted:
			seen.since, seen.unsalted = time.Time{}, true
		case salted:
			seen.unsalted = false
			if seen.since.IsZero() {
				seen.since = now
			}
		}
	}
	for key, seen := range salt.topics {
		if now.Sub(seen.reported) > controlplane.RealtimeSaltSoftHold {
			delete(salt.topics, key)
		}
	}
	since := make(map[controlplane.RealtimeTopicKey]time.Time, len(salt.topics))
	unsalted := make(map[controlplane.RealtimeTopicKey]bool, len(salt.topics))
	for key, seen := range salt.topics {
		since[key], unsalted[key] = seen.since, seen.unsalted
	}
	salt.mu.Unlock()
	windows := salt.windows(ctx)
	input.Tables = make(map[string]controlplane.RealtimeSaltTable, len(channels))
	salt.mu.Lock()
	defer salt.mu.Unlock()
	failing := make(map[string]time.Time, len(channels))
	for _, channel := range channels {
		table := channel.Key.Tenant + "|" + strings.ToLower(channel.Key.ResultTable)
		topic := controlplane.RealtimeTopicKey{Cluster: channel.KafkaCluster, Topic: channel.Topic}
		read := controlplane.RealtimeSaltTable{Partitions: max(partitions[topic], 0), SaltedSince: since[topic],
			Unsalted: unsalted[topic]}
		for _, window := range windows[table] {
			read.Windows = append(read.Windows, controlplane.RealtimeSaltWindow{Kind: window.Kind, From: window.From,
				To: window.To, Applied: window.Applied})
		}
		// The soft conditions (016 section 4): every ready worker declaring salt-pieces.v1, the P agreed, every row
		// salted long enough. Failing, since when in a row.
		if len(workers) > 0 && (len(input.Unaware) > 0 || read.Partitions <= 0 || read.SaltedSince.IsZero() ||
			now.Sub(read.SaltedSince) < controlplane.RealtimeSaltedFor) {
			from, was := salt.softFailing[table]
			if !was {
				from = now
			}
			failing[table], read.SoftFailingSince = from, from
		}
		input.Tables[table] = read
	}
	salt.softFailing = failing
	return input
}
