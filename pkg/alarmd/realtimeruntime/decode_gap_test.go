// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// The decode gaps of what a catch-up read are carried into its group's progress, as its coverage gaps are: once caught
// up, the group reads the shared reader's progress with them beside, and a period one is within reads PARTIAL as
// decode_failed. The group reading on carries none. A refresh keeps a carried gap until the group has committed past
// its end, and lets it go of then.
func TestADecodeGapOfACatchUpIsCarriedIntoItsGroupsProgress(t *testing.T) {
	r := newRig(t, 0)
	stops := map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}}
	caught := takenOver(t, r, "g32a", "g32b", "t32", map[int32]realtimeinput.PartitionProgress{0: ahead}, stops)
	gap := realtimeinput.CoverageGap{Partition: 0, From: time.Unix(start+5, 0), To: time.Unix(start+10, 0)}
	caught.reads(map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: (start + 50) * 1000, Ready: true,
		DecodeGaps: []realtimeinput.CoverageGap{gap}}})
	caught.finish(map[int32]realtimeinput.CatchUpResult{0: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	carried, known := r.runtime.Progress("g32b", "inner", "t32")
	if !reflect.DeepEqual(carried[0].DecodeGaps, []realtimeinput.CoverageGap{gap}) {
		t.Fatalf("decode gaps carried = %+v, want the catch-up's %+v", carried[0].DecodeGaps, gap)
	}
	if got := closing(carried, known); !got.Closed || got.Partial != realtimeperiod.PeriodPartialDecodeFailed {
		t.Fatalf("the group caught up past a decode gap: %+v, want its period closed PARTIAL as decode_failed", got)
	}
	if got := closing(r.runtime.Progress("g32a", "inner", "t32")); !got.Closed || got.Partial != "" {
		t.Fatalf("the group reading on: %+v, want its period closed whole", got)
	}
	r.runtime.Refresh()
	if kept, _ := r.runtime.Progress("g32b", "inner", "t32"); len(kept[0].DecodeGaps) != 1 {
		t.Fatalf("a refresh before the group committed past the gap: %+v, want it kept", kept[0].DecodeGaps)
	}
	r.buckets.Commit("g32b", start)
	r.runtime.Refresh()
	if kept, _ := r.runtime.Progress("g32b", "inner", "t32"); len(kept[0].DecodeGaps) != 0 {
		t.Fatalf("a refresh once the group committed past the gap: %+v, want it let go of", kept[0].DecodeGaps)
	}
}

// Each refresh lets the shared reader go of its decode gaps that ended at or before the first period not committed of
// the groups reading the topic, the earliest of them: no gap that ended before can be within a period still to be read.
func TestARefreshLetsGoOfTheDecodeGapsEveryGroupOnTheTopicCommittedPast(t *testing.T) {
	r := newRig(t, 0)
	read := heldOn(t, r, "g33a", "t33", cpu)
	r.runtime.Refresh()
	if got := read.forgot(); len(got) != 1 || !got[0].Equal(time.Unix(start, 0)) {
		t.Fatalf("let go of before %v, want before the period the group was taken over from, %v", got, time.Unix(start, 0))
	}
	r.buckets.Commit("g33a", start+60)
	r.runtime.Refresh()
	if got := read.forgot(); len(got) != 2 || !got[1].Equal(time.Unix(start+120, 0)) {
		t.Fatalf("let go of before %v, want before the period after the latest committed, %v", got, time.Unix(start+120, 0))
	}
	if heldOn(t, r, "g33b", "t33", cpu) != read {
		t.Fatal("a second group on the topic reads another reader")
	}
	r.runtime.Refresh()
	if got := read.forgot(); len(got) != 3 || !got[2].Equal(time.Unix(start, 0)) {
		t.Fatalf("let go of before %v, want before the earlier group's first period not committed, %v", got, time.Unix(start, 0))
	}
}

// A group on the topic its buckets do not hold - let go of there while the topic still hands it points, as a refresh
// reading the topic's groups unlocked sees as the group is let go of - counts from where it was held from: the shared
// reader still lets go of the decode gaps every group's first period not committed is past, the earliest of them. It
// used to let go of none while one group was not held, keeping every gap closed since for as long.
func TestARefreshLetsGoOfDecodeGapsWhileAGroupOnTheTopicIsNotHeld(t *testing.T) {
	r := newRig(t, 0)
	read := heldOn(t, r, "g36a", "t36", cpu)
	if heldOn(t, r, "g36b", "t36", cpu) != read {
		t.Fatal("a second group on the topic reads another reader")
	}
	r.buckets.Commit("g36a", start+60)
	r.buckets.Release("g36b")
	r.runtime.Refresh()
	if got := read.forgot(); len(got) != 1 || !got[0].Equal(time.Unix(start, 0)) {
		t.Fatalf("let go of before %v, want before the period the group not held was held from, %v", got, time.Unix(start, 0))
	}
}

// The runtime's topics failing to decode are those whose shared reader says so past the bounds, by cluster and topic:
// what the worker's registration names. A topic failing within the bounds is not among them.
func TestTheRuntimesTopicsFailingToDecodeAreThoseItsReadersSaySoPastTheBounds(t *testing.T) {
	r := newRig(t, 0)
	failing, within := heldOn(t, r, "g34", "t34", cpu), heldOn(t, r, "g35", "t35", cpu)
	since := time.Unix(start, 0)
	failing.fails(realtimeinput.DecodeFailing{Reason: realtimeinput.DecodeSchemaUnsupported, Since: since, Failures: 4}, true)
	within.fails(realtimeinput.DecodeFailing{Reason: realtimeinput.DecodeSchemaUnsupported, Since: since, Failures: 2}, false)
	want := []realtimeruntime.TopicDecodeFailing{{Cluster: failing.cluster, Topic: "t34",
		DecodeFailing: realtimeinput.DecodeFailing{Reason: realtimeinput.DecodeSchemaUnsupported, Since: since, Failures: 4}}}
	if got := r.runtime.DecodeFailing(); !reflect.DeepEqual(got, want) {
		t.Fatalf("topics failing to decode %+v, want %+v", got, want)
	}
}
