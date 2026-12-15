// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A message of a partition that could not be decoded may have held some of the period a decode gap of the partition is
// within: the period, its watermark passed, reads PARTIAL as decode_failed, not as a coverage gap - the data is not
// lost to retention, and its absence is no proof the series had none. One before or after the gap reads whole; an open
// gap, nothing decoded since its start, is within every period from its start on. A coverage gap beside reads first.
func TestAPeriodADecodeGapIsWithinIsReadDecodeFailed(t *testing.T) {
	L := realtimeperiod.Lateness
	start := time.Unix(periodStart, 0)
	gap := func(from, to time.Time) realtimeinput.CoverageGap {
		return realtimeinput.CoverageGap{Partition: 1, From: from, To: to}
	}
	gapped := func(gaps ...realtimeinput.CoverageGap) realtimeinput.PartitionProgress {
		progress := busy(periodEnd.Add(L))
		progress.DecodeGaps = gaps
		return progress
	}
	both := gapped(gap(start.Add(10*time.Second), start.Add(20*time.Second)))
	both.Gap = &realtimeinput.CoverageGap{Partition: 1, From: start.Add(-time.Minute), To: start.Add(time.Second)}
	failed := realtimeperiod.PeriodPartialDecodeFailed
	for name, cell := range map[string]struct {
		progress realtimeinput.PartitionProgress
		partial  string
	}{
		"overlapping its start": {gapped(gap(start.Add(-time.Minute), start.Add(time.Second))), failed},
		"within it":             {gapped(gap(start.Add(10*time.Second), start.Add(20*time.Second))), failed},
		"the second of two":     {gapped(gap(start.Add(-time.Hour), start.Add(-50*time.Minute)), gap(start.Add(5*time.Second), start.Add(6*time.Second))), failed},
		"open from before it":   {gapped(gap(start.Add(-time.Hour), time.Time{})), failed},
		"open from within it":   {gapped(gap(start.Add(30*time.Second), time.Time{})), failed},
		"open from its end":     {gapped(gap(periodEnd, time.Time{})), ""},
		"ending at its start":   {gapped(gap(start.Add(-time.Minute), start)), ""},
		"starting at its end":   {gapped(gap(periodEnd, periodEnd.Add(time.Minute))), ""},
		"beside a coverage gap": {both, realtimeperiod.PeriodPartialCoverageGap},
	} {
		got := closing(map[int32]realtimeinput.PartitionProgress{0: busy(periodEnd.Add(L)), 1: cell.progress}, periodEnd.Add(L))
		if !got.Closed || got.Partial != cell.partial {
			t.Fatalf("a decode gap %s: %+v, want closed, read %q", name, got, cell.partial)
		}
	}
	if !slices.Contains(realtimeperiod.PeriodPartialReasons(), failed) {
		t.Fatalf("partial reasons %v, want %s among them", realtimeperiod.PeriodPartialReasons(), failed)
	}
}

// A group's first period not committed is where it was taken over from, until a Slot says a later one committed: the
// period after the latest committed. A group not held has none.
func TestAGroupsFirstPeriodNotCommittedIsPastTheLatestCommitted(t *testing.T) {
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
	if _, held := buckets.UncommittedFrom(group); held {
		t.Fatal("a group not held has a first period not committed")
	}
	from := time.Unix(periodStart, 0)
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage")}, 1<<20, from); err != nil {
		t.Fatal(err)
	}
	if got, held := buckets.UncommittedFrom(group); !held || !got.Equal(from) {
		t.Fatalf("taken over from %v: %v (held %t), want it", from, got, held)
	}
	buckets.Commit(group, periodStart+60)
	if got, _ := buckets.UncommittedFrom(group); !got.Equal(from.Add(2 * time.Minute)) {
		t.Fatalf("committed through the period at %d: %v, want the one after it", periodStart+60, got)
	}
	buckets.Commit(group, periodStart-60)
	if got, _ := buckets.UncommittedFrom(group); !got.Equal(from.Add(2 * time.Minute)) {
		t.Fatalf("an earlier period said committed after: %v, want it still past the latest", got)
	}
	buckets.Release(group)
	if _, held := buckets.UncommittedFrom(group); held {
		t.Fatal("a group let go of has a first period not committed")
	}
}

// A topic none of whose messages decodes, before its items fall back to polling: its partition reads on to its end, so
// it is caught up and its watermark follows the clock while its latest event time stands. Each period is read PARTIAL as
// decode_failed by the partition's open decode gap - not asked of the crosscheck, which would take the topic for a
// silent one and ask VictoriaMetrics every period, nor judged whole, its series' no-data read from points the topic did
// hold.
func TestAPeriodOfATopicNothingDecodesOnIsReadDecodeFailedNotCrosschecked(t *testing.T) {
	buckets := crosscheckBuckets(t)
	check := &crosscheck{answer: func(int) (map[string]string, time.Time) {
		return map[string]string{"cpu_usage": realtimeperiod.PeriodPartialTopicSilentVMPresent,
			"mem_usage": realtimeperiod.PeriodPartialTopicSilentVMPresent}, time.Time{}
	}}
	failing := idle(time.Unix(periodStart-120, 0))
	failing.DecodeGaps = []realtimeinput.CoverageGap{{Partition: 0, From: time.Unix(periodStart-150, 0)}}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: failing}}
	var heard []realtimeperiod.PeriodFacts
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{Crosscheck: check,
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) }}, "7", "8")
	completion, consumer, err := r.read(slotAt, periodStart+91)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if got := completenessByPlan(completion, consumer); got["7"] != execution.CompletenessPartial || got["8"] != execution.CompletenessPartial {
		t.Fatalf("completeness by Plan %v, want both PARTIAL", got)
	}
	if len(check.asks) != 0 {
		t.Fatalf("asked the crosscheck %d times, want none: the period is PARTIAL by its decode gap", len(check.asks))
	}
	if len(heard) != 1 || len(heard[0].PartialPlans) != 1 || heard[0].PartialPlans[realtimeperiod.PeriodPartialDecodeFailed] != 2 ||
		heard[0].ClosedBy != realtimeperiod.ClosedByWatermark {
		t.Fatalf("periods heard %+v, want one closed by its watermark, both Plans PARTIAL as decode_failed", heard)
	}
}
