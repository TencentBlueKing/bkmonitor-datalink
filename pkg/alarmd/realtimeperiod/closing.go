// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"slices"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// Lateness is L, what a partition's watermark stays behind the latest event
// time it read (realtimeinput.Lateness, 016 section 3.3).
const Lateness = realtimeinput.Lateness

// ClockLag is Lmax: past its end and L by this, a period whose watermark has
// not come closes by the clock, read PARTIAL, rather than waiting on a
// partition behind without bound (016 section 3.3).
const ClockLag = 60 * time.Second

// Why a period is read PARTIAL as it closes, besides PeriodPartialOverQuota.
const (
	// PeriodPartialClosedByClock: its watermark had not come by the clock's
	// limit - a partition behind, not placed, or the topic's partitions not
	// known.
	PeriodPartialClosedByClock = "period_closed_by_clock"
	// PeriodPartialCoverageGap: a partition no longer holds some of its data
	// (realtimeinput.CoverageGap).
	PeriodPartialCoverageGap = "coverage_gap"
	// PeriodPartialDecodeFailed: a message of a partition that could not be
	// decoded may have held some of the period's points (a decode gap of it,
	// realtimeinput.PartitionProgress.DecodeGaps).
	PeriodPartialDecodeFailed = "decode_failed"
)

// Closing is whether a period may close now, why it is read PARTIAL when it
// does, and when it may close: by its watermark not before its end and L,
// by the clock at its end, L and ClockLag.
type Closing struct {
	Closed    bool
	Partial   string
	NotBefore time.Time
	ByClock   time.Time
}

// PeriodClosing is how the period starting at periodStart, in Unix seconds,
// may close at now, by its topic's partitions as read (TopicProgress): by
// its watermark when every partition's has passed its end, read PARTIAL
// when a partition no longer holds some of its data; else by the clock once
// now is at its end, L and Lmax, read PARTIAL as closed by the clock.
func PeriodClosing(partitions map[int32]realtimeinput.PartitionProgress, known bool, periodStart int64, now time.Time) Closing {
	start := time.Unix(periodStart, 0)
	end := start.Add(time.Duration(execution.RealtimePeriodSeconds) * time.Second)
	closing := Closing{NotBefore: end.Add(Lateness), ByClock: end.Add(Lateness + ClockLag)}
	switch {
	case watermarkPassed(partitions, known, end, now):
		closing.Closed = true
		switch {
		case coverageGapWithin(partitions, start, end):
			closing.Partial = PeriodPartialCoverageGap
		case decodeGapWithin(partitions, start, end):
			closing.Partial = PeriodPartialDecodeFailed
		}
	case !now.Before(closing.ByClock):
		closing.Closed, closing.Partial = true, PeriodPartialClosedByClock
	}
	return closing
}

// watermarkPassed is whether every partition's watermark has passed end:
// one not at its high watermark the latest event time it read less L, an
// idle one the later of that time and now less L. Not when the partitions
// are not known, none is listed, or one is not placed and read.
func watermarkPassed(partitions map[int32]realtimeinput.PartitionProgress, known bool, end, now time.Time) bool {
	if !known || len(partitions) == 0 {
		return false
	}
	for _, partition := range partitions {
		if !partition.Ready || watermarkOf(partition, now) < end.UnixMilli() {
			return false
		}
	}
	return true
}

// watermarkOf is a placed partition's watermark, in Unix milliseconds: the
// latest event time it read less L, and for one at its high watermark the
// later of that time and now, less L.
func watermarkOf(partition realtimeinput.PartitionProgress, now time.Time) int64 {
	latest := partition.MaxEventTimeMs
	if partition.CaughtUp {
		latest = max(latest, now.UnixMilli())
	}
	return latest - Lateness.Milliseconds()
}

// waitedOn is the partition a period not closed by its watermark waits on,
// and its watermark: the first, by partition, not placed and read - its
// watermark zero - else the one whose watermark is furthest behind; -1 and
// zero when the partitions are not known or none is listed.
func waitedOn(partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (int32, int64) {
	if !known || len(partitions) == 0 {
		return -1, 0
	}
	ids := make([]int32, 0, len(partitions))
	for id := range partitions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	waiting, lowest := int32(-1), int64(0)
	for _, id := range ids {
		partition := partitions[id]
		if !partition.Ready {
			return id, 0
		}
		if watermark := watermarkOf(partition, now); waiting < 0 || watermark < lowest {
			waiting, lowest = id, watermark
		}
	}
	return waiting, lowest
}

// decodeGapWithin is whether a message of a partition that could not be
// decoded may have held some of [start, end): a decode gap of the partition
// within it, an open one from its start on.
func decodeGapWithin(partitions map[int32]realtimeinput.PartitionProgress, start, end time.Time) bool {
	for _, partition := range partitions {
		for _, gap := range partition.DecodeGaps {
			if gap.From.Before(end) && (gap.To.IsZero() || gap.To.After(start)) {
				return true
			}
		}
	}
	return false
}

// coverageGapWithin is whether a partition no longer holds some of
// [start, end): a gap of the reader's own, or one the group carried in as it
// was taken over.
func coverageGapWithin(partitions map[int32]realtimeinput.PartitionProgress, start, end time.Time) bool {
	overlaps := func(gap realtimeinput.CoverageGap) bool { return gap.From.Before(end) && gap.To.After(start) }
	for _, partition := range partitions {
		if gap := partition.Gap; gap != nil && overlaps(*gap) {
			return true
		}
		for _, gap := range partition.Carried {
			if overlaps(gap) {
				return true
			}
		}
	}
	return false
}
