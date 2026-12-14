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
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// A piece of a group split by salt, past its widening window, reads the progress of the partitions its salts are
// written to alone (016 section 4): another partition lagging holds none of its periods back, and one of its own the shared reader has not placed is
// listed not placed, so its period waits for it. The topic's shared reader is told to read the pieces' partitions,
// and every partition once a group on the topic reads them all.
func TestAPieceOfASaltSplitReadsItsOwnPartitionsAlone(t *testing.T) {
	r := newRig(t, 0)
	in := input("t70")
	in.Partitions = 4
	r.setPiece("g70-0", next, delay, facts(t, in, nil), execution.SaltShard(0, 2), cpu)
	r.runtime.Held("g70-0", 1)
	r.heldOnce("g70-0")
	// Past the window a piece put on a topic of no P known reads every partition in.
	period := int64(execution.RealtimePeriodSeconds)
	r.buckets.Commit("g70-0", (now.Unix()/period+1)*period)
	r.runtime.Refresh()
	read := r.mustReader("t70")
	behind := realtimeinput.PartitionProgress{MaxEventTimeMs: start * 1000, Ready: true}
	read.reads(map[int32]realtimeinput.PartitionProgress{0: ahead, 1: behind, 2: ahead, 3: behind}, nil)
	progress, known := r.runtime.Progress("g70-0", "inner", "t70")
	var partitions []int32
	for partition := range progress {
		partitions = append(partitions, partition)
	}
	slices.Sort(partitions)
	if !slices.Equal(partitions, []int32{0, 2}) {
		t.Fatalf("piece 0 of 2 of 4 partitions reads %v, want 0 and 2", partitions)
	}
	if got := closing(progress, known); !got.Closed || got.Partial != "" {
		t.Fatalf("its partitions ahead, the others behind: %+v, want its period closed whole", got)
	}
	read.reads(map[int32]realtimeinput.PartitionProgress{0: ahead, 1: ahead, 3: ahead}, nil)
	progress, known = r.runtime.Progress("g70-0", "inner", "t70")
	if placed := progress[2]; placed.Ready || len(progress) != 2 {
		t.Fatalf("partition 2 not placed by the shared reader: %+v, want it listed not placed", progress)
	}
	if got := closing(progress, known); got.Closed && got.Partial == "" {
		t.Fatalf("a partition of its own not placed: %+v, want its period not closed whole", got)
	}
	r.runtime.Refresh()
	if want, told := read.lastWanted(); !told || !reflect.DeepEqual(want, map[int32]bool{0: true, 2: true}) {
		t.Fatalf("the shared reader told to read %v (told %t), want partitions 0 and 2", want, told)
	}
	r.set("g70-whole", next, delay, facts(t, input("t70"), nil), mem)
	r.runtime.Held("g70-whole", 1)
	r.heldOnce("g70-whole")
	r.runtime.Refresh()
	if want, told := read.lastWanted(); !told || want != nil {
		t.Fatalf("a group reading every partition beside: the shared reader told %v (told %t), want every partition", want, told)
	}
}

// partitionsIn is the partitions a group's progress lists, in order.
func partitionsIn(progress map[int32]realtimeinput.PartitionProgress) []int32 {
	out := make([]int32, 0, len(progress))
	for partition := range progress {
		out = append(out, partition)
	}
	slices.Sort(out)
	return out
}

// A piece of a group split by salt put on a topic this process knew no P of reads every partition for a window -
// the rows of its salts may sit in any the writer used before, and a piece claims its own salts alone - counted
// whole_topic, and partitions_mismatch once where its shared reader lists another number of partitions than its P;
// the window ends once its group committed past the window, and it reads its own partitions alone. A piece of the
// same P put on the topic after opens no window; one of another P reads that P's partitions of its salts beside its
// own, counted previous_partitions (016 section 4).
func TestAPieceOfASaltSplitReadsMoreThanItsOwnPartitionsForAWindow(t *testing.T) {
	r := newRig(t, 0)
	in := input("t71")
	in.Partitions = 4
	read := facts(t, in, nil)
	r.setPiece("g71-0", next, delay, read, execution.SaltShard(0, 2), cpu)
	r.runtime.Held("g71-0", 1)
	r.heldOnce("g71-0")
	reader := r.mustReader("t71")
	reader.reads(map[int32]realtimeinput.PartitionProgress{0: ahead, 1: ahead, 2: ahead}, nil)
	if got := r.snapshot(&r.widened); !reflect.DeepEqual(got, []string{realtimeruntime.SaltWidenWholeTopic}) {
		t.Fatalf("widened %v, want whole_topic: the process knew no P of the topic", got)
	}
	if progress, _ := r.runtime.Progress("g71-0", "inner", "t71"); !slices.Equal(partitionsIn(progress), []int32{0, 1, 2}) {
		t.Fatalf("in its window piece 0 reads %v, want every partition the shared reader lists", partitionsIn(progress))
	}
	r.runtime.Refresh()
	r.runtime.Refresh()
	if want, told := reader.lastWanted(); !told || want != nil {
		t.Fatalf("in its window the shared reader told %v (told %t), want every partition", want, told)
	}
	want := []string{realtimeruntime.SaltWidenWholeTopic, realtimeruntime.SaltWidenPartitionsMismatch}
	if got := r.snapshot(&r.widened); !reflect.DeepEqual(got, want) {
		t.Fatalf("widened %v, want %v: three partitions listed of P 4, counted once", got, want)
	}
	period := int64(execution.RealtimePeriodSeconds)
	r.buckets.Commit("g71-0", (now.Unix()/period-1)*period)
	r.runtime.Refresh()
	if want, _ := reader.lastWanted(); want != nil {
		t.Fatalf("committed short of the window: the shared reader told %v, want every partition still", want)
	}
	r.buckets.Commit("g71-0", (now.Unix()/period+1)*period)
	r.runtime.Refresh()
	if want, _ := reader.lastWanted(); !reflect.DeepEqual(want, map[int32]bool{0: true, 2: true}) {
		t.Fatalf("committed past the window: the shared reader told %v, want piece 0's partitions 0 and 2", want)
	}
	if progress, _ := r.runtime.Progress("g71-0", "inner", "t71"); !slices.Equal(partitionsIn(progress), []int32{0, 2}) {
		t.Fatalf("past its window piece 0 reads %v, want 0 and 2", partitionsIn(progress))
	}

	r.setPiece("g71-1", next, delay, read, execution.SaltShard(1, 2), cpu)
	r.runtime.Held("g71-1", 1)
	r.heldOnce("g71-1")
	if progress, _ := r.runtime.Progress("g71-1", "inner", "t71"); !slices.Equal(partitionsIn(progress), []int32{1, 3}) {
		t.Fatalf("a piece of the P the topic had reads %v, want its own 1 and 3 alone", partitionsIn(progress))
	}
	in6 := input("t71")
	in6.Partitions = 6
	r.setPiece("g72-0", next, delay, facts(t, in6, nil), execution.SaltShard(0, 3), mem)
	r.runtime.Held("g72-0", 1)
	r.heldOnce("g72-0")
	if progress, _ := r.runtime.Progress("g72-0", "inner", "t71"); !slices.Equal(partitionsIn(progress), []int32{0, 1, 2, 3}) {
		t.Fatalf("piece 0 of 3 of P 6 after P 4 reads %v, want its own 0 and 3 with P 4's 0, 1, 2 and 3", partitionsIn(progress))
	}
	want = append(want, realtimeruntime.SaltWidenPreviousPartitions)
	if got := r.snapshot(&r.widened); !reflect.DeepEqual(got, want) {
		t.Fatalf("widened %v, want %v", got, want)
	}
}

// A piece of a group split by salt taken over behind its topic's reader, past any widening window, catches up on its
// own partitions alone: its catch-up stops at where each of those stood as it registered and at no other partition's,
// and ends done once those are read, with no coverage gap of a partition another piece reads (016 section 4).
func TestAPieceOfASaltSplitCatchesUpOnItsOwnPartitionsAlone(t *testing.T) {
	r := newRig(t, 0)
	in := input("t73")
	in.Partitions = 4
	read := facts(t, in, nil)
	r.setPiece("g73-0", next, delay, read, execution.SaltShard(0, 2), cpu)
	r.setPiece("g73-1", next, delay, read, execution.SaltShard(1, 2), cpu)
	r.runtime.Held("g73-0", 1)
	r.heldOnce("g73-0")
	positions := map[int32]realtimeinput.Position{}
	progress := map[int32]realtimeinput.PartitionProgress{}
	for partition := int32(0); partition < 4; partition++ {
		positions[partition] = realtimeinput.Position{Next: 10, MaxEventTimeMs: (start + 50) * 1000}
		progress[partition] = ahead
	}
	r.mustReader("t73").reads(progress, positions)
	r.runtime.Held("g73-1", 1)
	r.heldOnce("g73-1")
	testwait.Until(t, "the catch-up of piece 1 opened", func() bool { return len(r.catchUpsOf("t73")) == 1 })
	caught := r.catchUpsOf("t73")[0]
	var stopped []int32
	for partition := range caught.stops {
		stopped = append(stopped, partition)
	}
	slices.Sort(stopped)
	if !slices.Equal(stopped, []int32{1, 3}) {
		t.Fatalf("piece 1's catch-up stops at %v, want its own partitions 1 and 3 alone", stopped)
	}
	caught.finish(map[int32]realtimeinput.CatchUpResult{1: {Read: true}, 3: {Read: true}})
	testwait.Until(t, "the catch-up done", func() bool { return r.count(&r.caught, realtimeruntime.CatchUpDone) == 1 })
	r.mu.Lock()
	gaps := append([]realtimeruntime.CoverageGapLine(nil), r.gaps...)
	r.mu.Unlock()
	if len(gaps) != 0 {
		t.Fatalf("coverage gaps %+v, want none: the partitions of piece 0 are none of piece 1's", gaps)
	}
	if got, _ := r.runtime.Progress("g73-1", "inner", "t73"); !slices.Equal(partitionsIn(got), []int32{1, 3}) {
		t.Fatalf("caught up, piece 1 reads %v, want 1 and 3", partitionsIn(got))
	}
}
