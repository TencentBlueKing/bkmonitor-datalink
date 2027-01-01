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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// saltWorker is a ready worker that read rows of the topic inner_system_cpu - salted, unsalted - listing partitions,
// declaring salt-pieces.v1 where declares.
func saltWorker(id string, partitions int32, salted, unsalted uint64, declares bool) ownership.WorkerRegistration {
	worker := ownership.WorkerRegistration{WorkerID: id, RealtimeSalt: []ownership.RealtimeSaltReading{{Cluster: "kafka-inner",
		Topic: "inner_system_cpu", Partitions: partitions, Salted: salted, Unsalted: unsalted}}}
	if declares {
		worker.Capabilities = []string{ownership.CapabilitySaltPieces}
	}
	return worker
}

// The Leader's salt input over a round's ready workers and channels (016 section 4): each table its switchovers, as
// metadata wrote them, the partitions every worker reading its topic lists - zero where two differ - and since when
// every row read of it carried a salt: from the first round whose new rows all did, back to zero at a round in which a
// worker read one without; a worker started since, its counts lower, read afresh. The ready workers not declaring
// salt-pieces.v1 are named; without switchovers to read nothing is known.
func TestTheLeadersSaltInputFollowsTheWorkersRowsRoundByRound(t *testing.T) {
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "System.CPU"}
	channels := map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel,
		Topic: "inner_system_cpu", KafkaCluster: "kafka-inner"}}
	windows := map[string][]saltswitch.Window{"tenant-a|system.cpu": {{Kind: saltswitch.KindEnable, From: 100, To: 200, Applied: true}}}
	salt := &saltInputs{windows: func(context.Context) map[string][]saltswitch.Window { return windows },
		acks: func(context.Context) bool { return true }}
	at := time.Unix(1_800_000_000, 0)
	round := func(minutes int, workers ...ownership.WorkerRegistration) controlplane.RealtimeSaltTable {
		t.Helper()
		input := salt.input(context.Background(), workers, channels, at.Add(time.Duration(minutes)*time.Minute))
		if !input.Known || !input.Acks {
			t.Fatalf("round %d: %+v, want known and waited for", minutes, input)
		}
		return input.Tables["tenant-a|system.cpu"]
	}
	first := round(0, saltWorker("a", 8, 10, 2, true), saltWorker("b", 8, 5, 0, true))
	wantWindows := []controlplane.RealtimeSaltWindow{{Kind: controlplane.SaltWindowEnable, From: 100, To: 200, Applied: true}}
	if !reflect.DeepEqual(first.Windows, wantWindows) || first.Partitions != 8 || !first.SaltedSince.IsZero() {
		t.Fatalf("the first round: %+v, want the switchovers, P 8, and no since: counts not yet compared", first)
	}
	if second := round(1, saltWorker("a", 8, 20, 2, true), saltWorker("b", 8, 9, 0, true)); !second.SaltedSince.Equal(at.Add(time.Minute)) {
		t.Fatalf("every new row salted: since %v, want the round's %v", second.SaltedSince, at.Add(time.Minute))
	}
	if third := round(2, saltWorker("a", 8, 30, 2, true), saltWorker("b", 8, 12, 0, true)); !third.SaltedSince.Equal(at.Add(time.Minute)) {
		t.Fatalf("salted still: since %v, want it kept at %v", third.SaltedSince, at.Add(time.Minute))
	}
	if restarted := round(3, saltWorker("a", 8, 3, 0, true), saltWorker("b", 8, 14, 0, true)); !restarted.SaltedSince.Equal(at.Add(time.Minute)) {
		t.Fatalf("a worker started since: since %v, want it kept, its counts read afresh", restarted.SaltedSince)
	}
	if unsalted := round(4, saltWorker("a", 8, 5, 1, true), saltWorker("b", 8, 20, 0, true)); !unsalted.SaltedSince.IsZero() {
		t.Fatalf("a row read without a salt: since %v, want none", unsalted.SaltedSince)
	}
	if differ := round(5, saltWorker("a", 8, 6, 1, true), saltWorker("b", 12, 21, 0, true)); differ.Partitions != 0 {
		t.Fatalf("workers listing 8 and 12 partitions: P %d, want none agreed", differ.Partitions)
	}
	input := salt.input(context.Background(), []ownership.WorkerRegistration{saltWorker("a", 8, 7, 1, true),
		saltWorker("c", 8, 1, 0, false)}, channels, at.Add(6*time.Minute))
	if !reflect.DeepEqual(input.Unaware, []string{"c"}) {
		t.Fatalf("unaware %v, want worker c, which does not declare salt-pieces.v1", input.Unaware)
	}
	if none := (&saltInputs{}).input(context.Background(), nil, channels, at); none.Known {
		t.Fatalf("no switchovers to read: %+v, want nothing known", none)
	}
}

// A table's soft conditions failing in a row are dated from the first round they failed (controlplane's splitBySalt):
// rows not yet salted long enough, a worker not declaring salt-pieces.v1. Once they all hold, the date is gone; once
// one fails again, it starts at that round.
func TestTheLeadersSaltInputDatesATablesSoftConditionsFailing(t *testing.T) {
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	channels := map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel,
		Topic: "inner_system_cpu", KafkaCluster: "kafka-inner"}}
	salt := &saltInputs{windows: func(context.Context) map[string][]saltswitch.Window { return nil }}
	at := time.Unix(1_800_000_000, 0)
	round := func(minutes int, salted uint64, declares bool) time.Time {
		t.Helper()
		input := salt.input(context.Background(), []ownership.WorkerRegistration{saltWorker("a", 8, salted, 0, declares)}, channels,
			at.Add(time.Duration(minutes)*time.Minute))
		return input.Tables["tenant-a|system.cpu"].SoftFailingSince
	}
	if since := round(0, 1, true); !since.Equal(at) {
		t.Fatalf("counts not yet compared: soft failing since %v, want the round's %v", since, at)
	}
	if since := round(1, 2, true); !since.Equal(at) {
		t.Fatalf("salted a minute: soft failing since %v, want kept at %v", since, at)
	}
	if since := round(12, 3, true); !since.IsZero() {
		t.Fatalf("salted eleven minutes, every worker declaring: soft failing since %v, want none", since)
	}
	if since := round(13, 4, false); !since.Equal(at.Add(13 * time.Minute)) {
		t.Fatalf("a worker not declaring salt-pieces.v1: soft failing since %v, want the round's %v", since, at.Add(13*time.Minute))
	}
	// No worker ready: none fails a condition, however long, and what failed before is dated anew once one is.
	for minutes := 14; minutes <= 60; minutes += 23 {
		input := salt.input(context.Background(), nil, channels, at.Add(time.Duration(minutes)*time.Minute))
		if since := input.Tables["tenant-a|system.cpu"].SoftFailingSince; !input.Known || !since.IsZero() {
			t.Fatalf("no worker ready at minute %d: known %t, soft failing since %v, want the switchovers read and none failing", minutes, input.Known, since)
		}
	}
	if since := round(61, 5, false); !since.Equal(at.Add(61 * time.Minute)) {
		t.Fatalf("the worker back, not declaring it: soft failing since %v, want the round's %v", since, at.Add(61*time.Minute))
	}
}

// A registry not read is no worker ready to the salt input, not switchovers unknown: a table's salt being turned off
// sends its groups back by series hash on the Leader's next round all the same.
func TestTheLeadersSaltInputReadsTheSwitchoversWithTheRegistryUnread(t *testing.T) {
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	channels := map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel,
		Topic: "inner_system_cpu", KafkaCluster: "kafka-inner"}}
	off := saltswitch.Window{Kind: controlplane.SaltWindowDisable, From: 1_799_999_000, To: 0}
	salt := &saltInputs{windows: func(context.Context) map[string][]saltswitch.Window {
		return map[string][]saltswitch.Window{"tenant-a|system.cpu": {off}}
	}, acks: func(context.Context) bool { return true }}
	at := time.Unix(1_800_000_000, 0)
	unread := func(context.Context) ([]ownership.WorkerRegistration, bool) { return nil, false }
	input := salt.ofReady(unread, func() time.Time { return at })(context.Background(), channels)
	table := input.Tables["tenant-a|system.cpu"]
	if !input.Known || !input.Acks || len(table.Windows) != 1 || table.Windows[0].Kind != off.Kind || table.Windows[0].To != 0 {
		t.Fatalf("the registry unread: %+v, want the switchover being made and the acknowledgements read", input)
	}
	if !table.SoftFailingSince.IsZero() {
		t.Fatalf("the registry unread: soft failing since %v, want none: no worker was asked", table.SoftFailingSince)
	}
}

// A row read without a salt marks the table unsalted, a hard condition, until a round reads rows that all carry one;
// a worker yet to list its topic's partitions does not stand against the others' P; a topic no worker reports for a
// round keeps what was seen of it.
func TestTheLeadersSaltInputMarksUnsaltedRowsAndKeepsATopicAcrossAQuietRound(t *testing.T) {
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	channels := map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel,
		Topic: "inner_system_cpu", KafkaCluster: "kafka-inner"}}
	salt := &saltInputs{windows: func(context.Context) map[string][]saltswitch.Window { return nil }}
	at := time.Unix(1_800_000_000, 0)
	round := func(minutes int, workers ...ownership.WorkerRegistration) controlplane.RealtimeSaltTable {
		t.Helper()
		return salt.input(context.Background(), workers, channels, at.Add(time.Duration(minutes)*time.Minute)).Tables["tenant-a|system.cpu"]
	}
	round(0, saltWorker("a", 8, 10, 0, true))
	if unsalted := round(1, saltWorker("a", 8, 11, 1, true)); !unsalted.Unsalted || !unsalted.SaltedSince.IsZero() {
		t.Fatalf("a row read without a salt: %+v, want the table unsalted, no since", unsalted)
	}
	if quiet := round(2, saltWorker("a", 8, 11, 1, true)); !quiet.Unsalted {
		t.Fatalf("no row read since: %+v, want it still unsalted", quiet)
	}
	salted := round(3, saltWorker("a", 8, 12, 1, true), saltWorker("b", 0, 0, 0, true))
	if salted.Unsalted || !salted.SaltedSince.Equal(at.Add(3*time.Minute)) || salted.Partitions != 8 {
		t.Fatalf("every new row salted, a worker yet to list partitions beside: %+v, want salted since the round, P 8", salted)
	}
	if gone := round(4); !gone.SaltedSince.Equal(at.Add(3*time.Minute)) || gone.Unsalted {
		t.Fatalf("no worker reporting the topic for a round: %+v, want what was seen kept", gone)
	}
	if restarted := round(5, saltWorker("a", 8, 2, 1, true)); !restarted.Unsalted {
		t.Fatalf("a worker started since, a row without a salt among its counts: %+v, want the table unsalted", restarted)
	}
}
