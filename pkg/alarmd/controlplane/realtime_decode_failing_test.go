// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// A topic a ready worker reports failing to decode is held to polling for half an hour. No longer reported - its items
// polled, no worker reads it - it stays held until its hold ends: that is no sign it decodes again. Then it is let back.
// Reported again before a hold has passed, it is held for twice the hold before, at most four hours; not reported for a
// hold once let back, it is forgotten, and a later report holds it for half an hour again. Each hold begun is said, with
// the reason of the first worker by name, the workers by name and the earliest time any failed since.
func TestATopicFailingToDecodeIsHeldForAHoldThatDoublesEachTimeItFailsAgain(t *testing.T) {
	var holds controlplane.RealtimeDecodeHolds
	key := controlplane.RealtimeTopicKey{Cluster: "kafka-inner", Topic: "inner_system_cpu"}
	at := time.Unix(1_800_000_000, 0).UTC()
	reports := map[controlplane.RealtimeTopicKey][]controlplane.RealtimeDecodeReport{key: {
		{Worker: "worker-b", Reason: "schema_unsupported", Since: at.Add(-2 * time.Minute)},
		{Worker: "worker-a", Reason: "block_corrupt", Since: at.Add(-time.Minute)}}}
	held, begun := holds.Decide(at, reports)
	want := controlplane.RealtimeDecodeHold{Cluster: key.Cluster, Topic: key.Topic, Reason: "block_corrupt",
		Workers: []string{"worker-a", "worker-b"}, Since: at.Add(-2 * time.Minute), HeldAt: at, Until: at.Add(30 * time.Minute),
		Hold: 30 * time.Minute}
	if len(held) != 1 || !reflect.DeepEqual(held[key], want) || len(begun) != 1 || !reflect.DeepEqual(begun[0], want) {
		t.Fatalf("reported: held %+v, begun %+v; want %+v", held, begun, want)
	}
	if held, begun := holds.Decide(at.Add(29*time.Minute), nil); len(held) != 1 || len(begun) != 0 {
		t.Fatalf("no longer reported within its hold: held %+v, begun %+v; want it still held", held, begun)
	}
	if held, _ := holds.Decide(at.Add(30*time.Minute), nil); len(held) != 0 {
		t.Fatalf("its hold over: held %+v, want it let back", held)
	}
	if listed := holds.Holds(); len(listed) != 1 || !listed[0].LetBackAt.Equal(at.Add(30*time.Minute)) {
		t.Fatalf("listed %+v, want it let back at its hold's end", listed)
	}
	clock := at.Add(40 * time.Minute)
	for i, hold := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour} {
		held, begun := holds.Decide(clock, reports)
		if got := held[key]; len(held) != 1 || len(begun) != 1 || got.Hold != hold || got.Retries != i+1 || !got.HeldAt.Equal(clock) ||
			!got.Until.Equal(clock.Add(hold)) || !got.LetBackAt.IsZero() {
			t.Fatalf("failing again the %d time: held %+v, begun %d; want a hold of %v, retry %d", i+1, got, len(begun), hold, i+1)
		}
		clock = clock.Add(hold)
		if held, _ := holds.Decide(clock, nil); len(held) != 0 {
			t.Fatalf("hold %v over: held %+v, want it let back", hold, held)
		}
		clock = clock.Add(time.Minute)
	}
	if _, _ = holds.Decide(clock.Add(4*time.Hour), nil); len(holds.Holds()) != 0 {
		t.Fatalf("not reported for a hold once let back: %+v, want it forgotten", holds.Holds())
	}
	held, begun = holds.Decide(clock.Add(5*time.Hour), reports)
	if got := held[key]; len(begun) != 1 || got.Hold != 30*time.Minute || got.Retries != 0 {
		t.Fatalf("reported again once forgotten: %+v, want half an hour, no retry", got)
	}
}

// An item whose channel's topic is held as failing to decode is polled as REALTIME_DECODE_FAILING, the detail naming
// the reason, the workers and since when; an item of a channel on another topic is read in process. The topic held keys
// another round.
func TestAnItemOfATopicHeldAsFailingToDecodeIsPolled(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	since := time.Unix(1_700_000_000, 0).UTC()
	failing := admitted()
	failing.DecodeFailing = map[controlplane.RealtimeTopicKey]controlplane.RealtimeDecodeHold{
		{Cluster: "kafka-inner", Topic: "inner_system_cpu"}: {Cluster: "kafka-inner", Topic: "inner_system_cpu", Reason: "schema_unsupported",
			Workers: []string{"worker-a", "worker-b"}, Since: since}}
	input := routed(controlplane.RealtimeInput{Admission: failing, Channels: appliedChannel(strategy.ref())})
	catalog := buildRealtimeCatalog(t, input, realtimeNow, strategy)
	if notes := realtimeNotes(catalog); len(notes) != 1 || notes[controlplane.ReasonRealtimeDecodeFailing] != 1 {
		t.Fatalf("notes %v, want the item polled as failing to decode", notes)
	}
	for _, disposition := range catalog.Dispositions {
		if disposition.Reason == controlplane.ReasonRealtimeDecodeFailing &&
			!strings.Contains(disposition.Detail, "schema_unsupported by worker-a,worker-b since 2023-11-14T22:13:20Z") {
			t.Fatalf("detail %q, want the reason, the workers and since when", disposition.Detail)
		}
	}
	other := admitted()
	other.DecodeFailing = map[controlplane.RealtimeTopicKey]controlplane.RealtimeDecodeHold{
		{Cluster: "kafka-inner", Topic: "inner_system_mem"}: {Cluster: "kafka-inner", Topic: "inner_system_mem", Reason: "schema_unsupported"}}
	read := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: other, Channels: appliedChannel(strategy.ref())}), realtimeNow, strategy)
	if notes := realtimeNotes(read); len(notes) != 0 || len(read.QueryGroups) != 1 || read.QueryGroups[0].Plans[0].Plan.Realtime == nil {
		t.Fatalf("another topic held: notes %v, want the item read in process", notes)
	}
	plain := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())})
	if input.KeyForTest() == plain.KeyForTest() {
		t.Fatal("a topic held keyed the same round as none")
	}
}
