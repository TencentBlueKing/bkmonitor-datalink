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
	"sort"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// realtimeFleetFacts is a worker's realtime input as each fleet publish reads it (016 B8 section 5): the runtime's
// census and its shared readers' lag, with the standings counted across publishes - how many in a row the lag has been
// past the clock's limit a period closes by, and for each group refused, how many in a row it has been. A publish reads
// it once; the counts are of publishes, not of reads by anything else.
type realtimeFleetFacts struct {
	census   func() realtimeruntime.Census
	counts   func() realtimeinput.CountsSnapshot
	clockLag time.Duration
	// stalls is where the stream falls short of its groups' periods, by topic, and how many topics; nil reads none.
	stalls func() ([]fleet.RealtimeTopicStall, int)
	// offChannel is the groups judged on the query service for their channels not being read, and how many; nil reads
	// none.
	offChannel func() (map[string]fleet.RealtimeOffChannel, int)
	// identities is the tables confirmed as named differently by the stream and the aggregation link, and how many;
	// nil reads none.
	identities func() ([]fleet.RealtimeIdentityMismatch, int)

	mu      sync.Mutex
	lagging int
	refused map[execution.QueryGroupIdentity]int
}

func newRealtimeFleetFacts(census func() realtimeruntime.Census, counts func() realtimeinput.CountsSnapshot,
	clockLag time.Duration, stalls func() ([]fleet.RealtimeTopicStall, int), offChannel func() (map[string]fleet.RealtimeOffChannel, int),
	identities func() ([]fleet.RealtimeIdentityMismatch, int)) *realtimeFleetFacts {
	return &realtimeFleetFacts{census: census, counts: counts, clockLag: clockLag, stalls: stalls, offChannel: offChannel, identities: identities,
		refused: map[execution.QueryGroupIdentity]int{}}
}

// read is this publish's facts.
func (facts *realtimeFleetFacts) read() *fleet.RealtimeWorkerFacts {
	census, counts := facts.census(), facts.counts()
	out := &fleet.RealtimeWorkerFacts{Held: census.Held, Starting: census.Starting, NotRealtime: census.NotRealtime,
		LagMessages: counts.LagMessages, LagSeconds: counts.LagSeconds, ClockLagSeconds: facts.clockLag.Seconds()}
	if len(census.Waiting) > 0 {
		out.Waiting = make(map[string]int, len(census.Waiting))
		for step, groups := range census.Waiting {
			out.Waiting[step] = groups
		}
	}
	for _, partition := range counts.Lagging {
		out.Lagging = append(out.Lagging, fleet.RealtimePartitionLag{Topic: partition.Topic, Partition: partition.Partition,
			Messages: partition.Messages, Seconds: partition.Seconds})
	}
	for _, closed := range counts.Closed {
		out.PartitionsClosed += closed
	}
	if facts.stalls != nil {
		out.Stalls, out.StallsCount = facts.stalls()
	}
	if facts.offChannel != nil {
		out.OffChannel, out.OffChannelCount = facts.offChannel()
	}
	if facts.identities != nil {
		out.IdentityMismatches, out.IdentityMismatchesCount = facts.identities()
	}
	out.ScopeRejected, out.ScopeRejectedCount = realtimeScopeRejected(census.ScopeRejected)
	facts.mu.Lock()
	defer facts.mu.Unlock()
	if counts.LagSeconds > facts.clockLag.Seconds() {
		facts.lagging++
	} else {
		facts.lagging = 0
	}
	out.LaggingReports = facts.lagging
	for queryGroup := range facts.refused {
		if _, still := census.Refused[queryGroup]; !still {
			delete(facts.refused, queryGroup)
		}
	}
	var standing []fleet.RealtimeRefusedGroup
	for queryGroup, detail := range census.Refused {
		if out.Refused == nil {
			out.Refused = map[string]int{}
		}
		out.Refused[detail]++
		facts.refused[queryGroup]++
		if reports := facts.refused[queryGroup]; reports >= fleet.RealtimeStandingReports {
			standing = append(standing, fleet.RealtimeRefusedGroup{QueryGroup: string(queryGroup), Detail: detail, Reports: reports})
		}
	}
	// The longest refused first, then by name, so the groups named are the same from one publish to the next.
	sort.Slice(standing, func(i, j int) bool {
		if standing[i].Reports != standing[j].Reports {
			return standing[i].Reports > standing[j].Reports
		}
		return standing[i].QueryGroup < standing[j].QueryGroup
	})
	out.RefusedStandingCount = len(standing)
	out.RefusedStanding = standing[:min(len(standing), fleet.RealtimeRefusedListed)]
	return out
}

// realtimeScopeRejected is the groups whose space filter turned points away, as the fleet lists them: those whose
// points carried the labels of no group of the filter whole first, then by how many, at most
// fleet.RealtimeScopeRejectedListed.
func realtimeScopeRejected(groups map[execution.QueryGroupIdentity]realtimeruntime.ScopeRejected) ([]fleet.RealtimeScopeRejected, int) {
	if len(groups) == 0 {
		return nil, 0
	}
	listed := make([]fleet.RealtimeScopeRejected, 0, len(groups))
	for group, counts := range groups {
		listed = append(listed, fleet.RealtimeScopeRejected{QueryGroup: string(group), Points: counts.Points,
			LabelMissing: counts.LabelMissing})
	}
	sort.Slice(listed, func(i, j int) bool {
		if listed[i].LabelMissing != listed[j].LabelMissing {
			return listed[i].LabelMissing > listed[j].LabelMissing
		}
		if listed[i].Points != listed[j].Points {
			return listed[i].Points > listed[j].Points
		}
		return listed[i].QueryGroup < listed[j].QueryGroup
	})
	return listed[:min(len(listed), fleet.RealtimeScopeRejectedListed)], len(listed)
}
