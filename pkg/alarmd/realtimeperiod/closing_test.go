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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// periodEnd is the end of the fixture's first period.
var periodEnd = time.Unix(periodStart+60, 0)

// busy is a partition read up to the event time given and not at its high
// watermark; idle one at it, its latest event time the one given.
func busy(latest time.Time) realtimeinput.PartitionProgress {
	return realtimeinput.PartitionProgress{MaxEventTimeMs: latest.UnixMilli(), Ready: true}
}

func idle(latest time.Time) realtimeinput.PartitionProgress {
	return realtimeinput.PartitionProgress{MaxEventTimeMs: latest.UnixMilli(), CaughtUp: true, Ready: true}
}

func closing(partitions map[int32]realtimeinput.PartitionProgress, now time.Time) realtimeperiod.Closing {
	return realtimeperiod.PeriodClosing(partitions, true, periodStart, now)
}

// A period closes when every partition's watermark - the latest event time
// read, less L - has passed its end; one partition still short of it holds
// it, by a millisecond. Closed by its watermark it is read whole.
func TestAPeriodClosesWhenEveryPartitionsWatermarkHasPassedItsEnd(t *testing.T) {
	L := realtimeperiod.Lateness
	now := periodEnd.Add(L)
	passed := busy(periodEnd.Add(L))
	if got := closing(map[int32]realtimeinput.PartitionProgress{0: passed, 1: passed}, now); !got.Closed || got.Partial != "" {
		t.Fatalf("both watermarks at the end: %+v, want closed, read whole", got)
	}
	short := busy(periodEnd.Add(L - time.Millisecond))
	if got := closing(map[int32]realtimeinput.PartitionProgress{0: passed, 1: short}, now.Add(time.Second)); got.Closed {
		t.Fatalf("a watermark a millisecond short of the end: %+v, want open", got)
	}
}

// A partition at its high watermark - idle - holds a period no longer than
// the wall clock: its watermark is the later of its latest event time and
// the clock, less L. So it does not hold back a period the busy partitions
// have passed, and a period whose partitions are all idle closes no earlier
// than the wall clock at its end and L - not with the clock 12 s past its
// end, the pause a rule change makes, whose late points it still takes.
func TestAnIdlePartitionFollowsTheWallClockAndAPeriodClosesNoEarlierThanItsEndAndL(t *testing.T) {
	L := realtimeperiod.Lateness
	stale := idle(periodEnd.Add(-50 * time.Second))
	passed := busy(periodEnd.Add(L))
	if got := closing(map[int32]realtimeinput.PartitionProgress{0: passed, 1: stale}, periodEnd.Add(L)); !got.Closed {
		t.Fatalf("an idle partition beside a busy one past the end, the clock at end and L: %+v, want closed", got)
	}
	all := map[int32]realtimeinput.PartitionProgress{0: stale, 1: stale}
	for _, offset := range []time.Duration{0, 12 * time.Second, L - time.Millisecond} {
		if got := closing(all, periodEnd.Add(offset)); got.Closed {
			t.Fatalf("all idle, the clock %v past the end: %+v, want open", offset, got)
		}
	}
	if got := closing(all, periodEnd.Add(L)); !got.Closed || got.Partial != "" {
		t.Fatalf("all idle, the clock at end and L: %+v, want closed, read whole", got)
	}
	// An idle partition's event time ahead of the clock - a skewed
	// collector - is not taken back to the clock.
	ahead := idle(periodEnd.Add(L + 10*time.Second))
	if got := closing(map[int32]realtimeinput.PartitionProgress{0: ahead}, periodEnd); !got.Closed {
		t.Fatalf("an idle partition whose event time is ahead of the clock: %+v, want closed by it", got)
	}
}

// A period its watermark has not passed closes by the clock at its end, L
// and Lmax, read PARTIAL as closed by the clock: a partition behind, one not
// placed, or the topic's partitions not known. Before that it stays open.
func TestAPeriodWhoseWatermarkHasNotComeClosesByTheClockReadPartial(t *testing.T) {
	L, Lmax := realtimeperiod.Lateness, realtimeperiod.ClockLag
	behind := busy(periodEnd.Add(-time.Second))
	unplaced := realtimeinput.PartitionProgress{MaxEventTimeMs: periodEnd.Add(time.Hour).UnixMilli()}
	for name, partitions := range map[string]map[int32]realtimeinput.PartitionProgress{
		"a partition behind":     {0: busy(periodEnd.Add(L)), 1: behind},
		"a partition not placed": {0: busy(periodEnd.Add(L)), 1: unplaced},
		"no partition listed":    {},
	} {
		if got := closing(partitions, periodEnd.Add(L+Lmax-time.Millisecond)); got.Closed {
			t.Fatalf("%s, before the clock's limit: %+v, want open", name, got)
		}
		got := closing(partitions, periodEnd.Add(L+Lmax))
		if !got.Closed || got.Partial != realtimeperiod.PeriodPartialClosedByClock {
			t.Fatalf("%s, at the clock's limit: %+v, want closed by the clock", name, got)
		}
	}
	unknown := realtimeperiod.PeriodClosing(map[int32]realtimeinput.PartitionProgress{0: busy(periodEnd.Add(time.Hour))}, false, periodStart,
		periodEnd.Add(L+Lmax))
	if !unknown.Closed || unknown.Partial != realtimeperiod.PeriodPartialClosedByClock {
		t.Fatalf("partitions not known, at the clock's limit: %+v, want closed by the clock", unknown)
	}
	if early := realtimeperiod.PeriodClosing(map[int32]realtimeinput.PartitionProgress{0: busy(periodEnd.Add(time.Hour))}, false, periodStart,
		periodEnd.Add(L)); early.Closed {
		t.Fatalf("partitions not known, before the clock's limit: %+v, want open", early)
	}
}

// A partition that no longer holds some of a period's data - a coverage gap
// overlapping the period - has it read PARTIAL; one before or after it does
// not.
func TestAPeriodAPartitionNoLongerHoldsIsReadPartial(t *testing.T) {
	L := realtimeperiod.Lateness
	start := time.Unix(periodStart, 0)
	gapped := func(from, to time.Time) realtimeinput.PartitionProgress {
		progress := busy(periodEnd.Add(L))
		progress.Gap = &realtimeinput.CoverageGap{Partition: 1, From: from, To: to}
		return progress
	}
	for name, cell := range map[string]struct {
		gap     realtimeinput.PartitionProgress
		partial string
	}{
		"overlapping its start": {gapped(start.Add(-time.Minute), start.Add(time.Second)), realtimeperiod.PeriodPartialCoverageGap},
		"within it":             {gapped(start.Add(10*time.Second), start.Add(20*time.Second)), realtimeperiod.PeriodPartialCoverageGap},
		"ending at its start":   {gapped(start.Add(-time.Minute), start), ""},
		"starting at its end":   {gapped(periodEnd, periodEnd.Add(time.Minute)), ""},
	} {
		got := closing(map[int32]realtimeinput.PartitionProgress{0: busy(periodEnd.Add(L)), 1: cell.gap}, periodEnd.Add(L))
		if !got.Closed || got.Partial != cell.partial {
			t.Fatalf("a coverage gap %s: %+v, want closed, read %q", name, got, cell.partial)
		}
	}
}

// A coverage gap a group carried in as it was taken over - what its catch-up could not read - has a period it overlaps
// read PARTIAL as the reader's own does, beside one of the reader's own that does not overlap it (016 B6).
func TestAPeriodAGapCarriedInOverlapsIsReadPartial(t *testing.T) {
	L := realtimeperiod.Lateness
	start := time.Unix(periodStart, 0)
	carried := func(from, to time.Time) realtimeinput.PartitionProgress {
		progress := busy(periodEnd.Add(L))
		progress.Gap = &realtimeinput.CoverageGap{Partition: 1, From: start.Add(-time.Hour), To: start.Add(-50 * time.Minute)}
		progress.Carried = []realtimeinput.CoverageGap{{Partition: 1, From: from, To: to}}
		return progress
	}
	for name, cell := range map[string]struct {
		gap     realtimeinput.PartitionProgress
		partial string
	}{
		"overlapping its start": {carried(start.Add(-time.Minute), start.Add(time.Second)), realtimeperiod.PeriodPartialCoverageGap},
		"within it":             {carried(start.Add(10*time.Second), start.Add(20*time.Second)), realtimeperiod.PeriodPartialCoverageGap},
		"ending at its start":   {carried(start.Add(-time.Minute), start), ""},
	} {
		got := closing(map[int32]realtimeinput.PartitionProgress{0: busy(periodEnd.Add(L)), 1: cell.gap}, periodEnd.Add(L))
		if !got.Closed || got.Partial != cell.partial {
			t.Fatalf("a gap carried in %s: %+v, want closed, read %q", name, got, cell.partial)
		}
	}
}

// The moments a period may close at are its end and L by its watermark and
// its end, L and Lmax by the clock.
func TestAPeriodsClosingMomentsAreItsEndAndL(t *testing.T) {
	got := closing(map[int32]realtimeinput.PartitionProgress{}, periodEnd)
	if !got.NotBefore.Equal(periodEnd.Add(realtimeperiod.Lateness)) ||
		!got.ByClock.Equal(periodEnd.Add(realtimeperiod.Lateness+realtimeperiod.ClockLag)) {
		t.Fatalf("%+v, want not before %v and by the clock at %v", got, periodEnd.Add(realtimeperiod.Lateness),
			periodEnd.Add(realtimeperiod.Lateness+realtimeperiod.ClockLag))
	}
}
