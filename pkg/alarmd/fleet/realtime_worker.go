// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"fmt"
	"maps"
	"strings"
)

// RealtimeStandingReports is how many reports in a row a worker's realtime
// input stays behind, or a group of it refused, before it is a standing of
// the replica (016 B8 section 5): one report is a moment, three are a state.
const RealtimeStandingReports = 3

// RealtimeRefusedListed is how many of the groups refused that long a report
// names; the count says how many there are.
const RealtimeRefusedListed = 10

// RealtimeWorkerFacts is a worker's realtime input as it published (016 B8
// section 5): its holdings - held, not settled yet by the step each is tried
// again at, reading no realtime input, refused by detail - and its shared
// readers' lag, the partitions furthest behind and how many partitions the
// client closed by itself since the process started. LaggingReports is how
// many reports in a row the lag has been past the clock's limit a period
// closes by (realtimeperiod.ClockLag), and RefusedStanding the groups
// refused that many reports in a row or more, at most RealtimeRefusedListed
// of RefusedStandingCount.
type RealtimeWorkerFacts struct {
	Held                 int                    `json:"held"`
	Starting             int                    `json:"starting,omitempty"`
	Waiting              map[string]int         `json:"waiting,omitempty"`
	NotRealtime          int                    `json:"not_realtime,omitempty"`
	Refused              map[string]int         `json:"refused,omitempty"`
	LagMessages          int64                  `json:"lag_messages"`
	LagSeconds           float64                `json:"lag_seconds"`
	ClockLagSeconds      float64                `json:"clock_lag_seconds"`
	Lagging              []RealtimePartitionLag `json:"lagging,omitempty"`
	PartitionsClosed     uint64                 `json:"partitions_closed,omitempty"`
	LaggingReports       int                    `json:"lagging_reports,omitempty"`
	RefusedStanding      []RealtimeRefusedGroup `json:"refused_standing,omitempty"`
	RefusedStandingCount int                    `json:"refused_standing_count,omitempty"`
}

// RealtimePartitionLag is how far one partition of a shared reader is behind.
type RealtimePartitionLag struct {
	Topic     string  `json:"topic"`
	Partition int32   `json:"partition"`
	Messages  int64   `json:"messages"`
	Seconds   float64 `json:"seconds"`
}

// RealtimeRefusedGroup is a group refused, by the detail its Slots are read by.
type RealtimeRefusedGroup struct {
	QueryGroup string `json:"query_group"`
	Detail     string `json:"detail"`
	Reports    int    `json:"reports"`
}

// CopyRealtimeWorkerFacts copies facts, so a later read cannot alias the
// snapshot's.
func CopyRealtimeWorkerFacts(facts *RealtimeWorkerFacts) *RealtimeWorkerFacts {
	if facts == nil {
		return nil
	}
	copied := *facts
	copied.Waiting = maps.Clone(facts.Waiting)
	copied.Refused = maps.Clone(facts.Refused)
	copied.Lagging = append([]RealtimePartitionLag(nil), facts.Lagging...)
	copied.RefusedStanding = append([]RealtimeRefusedGroup(nil), facts.RefusedStanding...)
	return &copied
}

// realtimeDegradations are the standings a replica's realtime input is: its
// readers behind past the clock's limit RealtimeStandingReports reports in a
// row, every period of theirs closing by the clock and read PARTIAL; a group
// refused that long, its Slots read unavailable by their detail.
func realtimeDegradations(replica string, facts *RealtimeWorkerFacts) []Degradation {
	if facts == nil {
		return nil
	}
	var out []Degradation
	if facts.LaggingReports >= RealtimeStandingReports {
		text := fmt.Sprintf("behind %.0f s and %d messages, past the %.0f s a period closes by the clock after, %d reports in a row",
			facts.LagSeconds, facts.LagMessages, facts.ClockLagSeconds, facts.LaggingReports)
		for index, partition := range facts.Lagging {
			if index == 0 {
				text += "; furthest behind:"
			}
			text += fmt.Sprintf(" %s/%d (%.0f s, %d messages)", partition.Topic, partition.Partition, partition.Seconds, partition.Messages)
		}
		out = append(out, Degradation{Kind: DegradationRealtimeLagging, Replica: replica, Text: text})
	}
	if facts.RefusedStandingCount > 0 {
		named := make([]string, 0, len(facts.RefusedStanding))
		for _, group := range facts.RefusedStanding {
			named = append(named, fmt.Sprintf("%s (%s, %d reports)", group.QueryGroup, group.Detail, group.Reports))
		}
		text := fmt.Sprintf("%d groups refused %d reports in a row or more: %s", facts.RefusedStandingCount,
			RealtimeStandingReports, strings.Join(named, ", "))
		if more := facts.RefusedStandingCount - len(facts.RefusedStanding); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		out = append(out, Degradation{Kind: DegradationRealtimeHoldRefused, Replica: replica, Text: text})
	}
	return out
}
