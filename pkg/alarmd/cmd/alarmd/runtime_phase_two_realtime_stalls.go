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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// realtimeStalls is where a worker's realtime stream falls short of its groups' periods (016 B13 section 8), so a
// stall reads at once: a line as a group's stall begins and one as it ends (realtimeperiod's SourceConfig.ObserveStall),
// and, for each fleet publish, by topic, the groups stalled now and since when and the periods of the last
// fleet.RealtimeStallWindow judged on the aggregation link and not judged. A group is stalled from the first period
// its stream fell short of to the first it did not.
//
// Groups judged on the query service for their channels not being read, rather than for a series missing, are one line
// a Kafka cluster too, past realtimeChannelUnreadAfter (016 B17 section 6).
type realtimeStalls struct {
	lines realtimeLines
	now   func() time.Time

	mu     sync.Mutex
	groups map[execution.QueryGroupIdentity]*groupStall
	// recent is the stalled periods heard, oldest first, kept for the window.
	recent []stalledPeriod
	// unread is each Kafka cluster a line was written for as not read for long, and the end of the period it last was.
	unread map[string]int64
}

// realtimeChannelUnreadAfter is how long some group's periods on a Kafka cluster are judged on the query service for
// its channel not read, on end, before the cluster is written as such, and realtimeChannelUnreadEvery how often after.
const (
	realtimeChannelUnreadAfter = 10 * time.Minute
	realtimeChannelUnreadEvery = time.Hour
)

// groupStall is a group stalled now: its topic, on which cluster, its first stalled period and why its latest was, and
// how its stalled periods came out; unreadSince is the first of its latest periods on end judged off a channel not
// read, zero when the latest was not.
type groupStall struct {
	cluster     string
	topic       string
	since       int64
	reason      string
	unreadSince int64
	judgedOnVM  int
	unjudged    int
	// last is the latest period heard of it: one no period is heard of for the window is not judged here any more, its
	// last Slot having ended after the worker let go of it.
	last int64
}

// stalledPeriod is one period a group's stream fell short of.
type stalledPeriod struct {
	cluster string
	topic   string
	start   int64
	judged  bool
}

func newRealtimeStalls(lines realtimeLines, now func() time.Time) *realtimeStalls {
	return &realtimeStalls{lines: lines, now: now, groups: map[execution.QueryGroupIdentity]*groupStall{}, unread: map[string]int64{}}
}

// observe hears a period concluded, and writes the line of a stall begun or ended by it.
func (stalls *realtimeStalls) observe(facts realtimeperiod.StallFacts) {
	stalled := facts.Stalled()
	judged := facts.Result == realtimeperiod.VMReadJudged || facts.Result == realtimeperiod.VMReadShort
	stalls.mu.Lock()
	group := stalls.groups[facts.QueryGroup]
	var entered bool
	var left *groupStall
	switch {
	case stalled:
		stalls.recent = append(stalls.recent, stalledPeriod{cluster: facts.Cluster, topic: facts.Topic, start: facts.PeriodStart, judged: judged})
		if group == nil {
			group = &groupStall{cluster: facts.Cluster, topic: facts.Topic, since: facts.PeriodStart}
			stalls.groups[facts.QueryGroup], entered = group, true
		}
		if judged {
			group.judgedOnVM++
		} else {
			group.unjudged++
		}
		group.last = facts.PeriodStart
		switch group.reason = facts.Trigger; {
		case !facts.ChannelUnread():
			group.unreadSince = 0
		case group.unreadSince == 0:
			group.unreadSince = facts.PeriodStart
		}
	case group != nil:
		delete(stalls.groups, facts.QueryGroup)
		left = group
	}
	stalls.pruneLocked()
	cluster := stalls.clusterLocked(facts)
	stalls.mu.Unlock()
	if cluster != nil {
		cluster()
	}
	if entered {
		// Why it was read, what it was judged on, and - read and not answered whole - why not.
		detail := facts.Trigger + "/" + facts.Result
		if facts.Failure != "" {
			detail += "/" + facts.Failure
		}
		stalls.lines.write(facts.QueryGroup, observability.StageRealtimeStallEntered, observability.ResultDegraded,
			observability.ReasonRealtimeStalled, nil, observability.RealtimeHoldingFacts{Topic: facts.Topic,
				PeriodStartUnixMilli: facts.PeriodStart * 1000, Detail: detail})
	}
	if left != nil {
		stalls.lines.write(facts.QueryGroup, observability.StageRealtimeStallLeft, observability.ResultSuccess, "", nil,
			observability.RealtimeHoldingFacts{Topic: facts.Topic, PeriodStartUnixMilli: facts.PeriodStart * 1000,
				SinceUnixMilli: left.since * 1000, JudgedOnVM: left.judgedOnVM, Unjudged: left.unjudged})
	}
	// A read for the stream looking short that was not judged on the link is its own line: its count alone says
	// neither the group nor the period. A seed read after a take-over says nothing of the stream.
	if facts.Trigger != "" && facts.Trigger != realtimeperiod.VMReadTriggerTakeOver &&
		(facts.Result == realtimeperiod.VMReadRealtimeKept || facts.Result == realtimeperiod.VMReadAbsent) {
		stalls.lines.write(facts.QueryGroup, observability.StageRealtimeVMReadConcluded, observability.ResultSuccess, "", nil,
			observability.RealtimeHoldingFacts{Topic: facts.Topic, PeriodStartUnixMilli: facts.PeriodStart * 1000,
				Detail: facts.Trigger + "/" + facts.Result})
	}
}

// clusterLocked is the line the cluster of a period just heard is due, nil for none: its channels not read for
// realtimeChannelUnreadAfter as the period ends, once and then every realtimeChannelUnreadEvery, and read again once no
// group is judged off one.
func (stalls *realtimeStalls) clusterLocked(facts realtimeperiod.StallFacts) func() {
	written, was := stalls.unread[facts.Cluster]
	line := observability.RealtimeHoldingFacts{Cluster: facts.Cluster, PeriodStartUnixMilli: facts.PeriodStart * 1000, Reasons: map[string]int{}}
	since := int64(0)
	for _, group := range stalls.groups {
		if group.cluster != facts.Cluster || group.unreadSince == 0 {
			continue
		}
		if since == 0 || group.unreadSince < since {
			since = group.unreadSince
		}
		line.Groups++
		line.Reasons[group.reason]++
		line.JudgedOnVM, line.Unjudged = line.JudgedOnVM+group.judgedOnVM, line.Unjudged+group.unjudged
	}
	line.SinceUnixMilli = since * 1000
	ended := facts.PeriodStart + execution.RealtimePeriodSeconds
	switch {
	case since == 0 && was:
		delete(stalls.unread, facts.Cluster)
		return func() {
			stalls.lines.write("", observability.StageRealtimeChannelReadAgain, observability.ResultSuccess, "", nil, line)
		}
	case since == 0 || ended-since < int64(realtimeChannelUnreadAfter/time.Second) ||
		was && ended-written < int64(realtimeChannelUnreadEvery/time.Second):
		return nil
	}
	stalls.unread[facts.Cluster] = ended
	return func() {
		stalls.lines.write("", observability.StageRealtimeChannelUnread, observability.ResultDegraded,
			observability.ReasonRealtimeChannelUnread, nil, line)
	}
}

// pruneLocked lets go of the stalled periods past the window, and of the groups none of whose periods is within it.
func (stalls *realtimeStalls) pruneLocked() {
	from := stalls.now().Add(-fleet.RealtimeStallWindow).Unix()
	kept := 0
	for kept < len(stalls.recent) && stalls.recent[kept].start < from {
		kept++
	}
	stalls.recent = stalls.recent[kept:]
	for queryGroup, group := range stalls.groups {
		if group.last < from {
			stalls.dropLocked(queryGroup)
		}
	}
}

// forget lets go of a group the worker let go of: it is no longer stalled here, and no line says it left. A cluster
// with no other group judged off its channel is let go of the same.
func (stalls *realtimeStalls) forget(queryGroup execution.QueryGroupIdentity) {
	if stalls == nil {
		return
	}
	stalls.mu.Lock()
	defer stalls.mu.Unlock()
	stalls.dropLocked(queryGroup)
}

func (stalls *realtimeStalls) dropLocked(queryGroup execution.QueryGroupIdentity) {
	group := stalls.groups[queryGroup]
	if group == nil {
		return
	}
	delete(stalls.groups, queryGroup)
	for _, other := range stalls.groups {
		if other.cluster == group.cluster && other.unreadSince != 0 {
			return
		}
	}
	delete(stalls.unread, group.cluster)
}

// offChannel is the groups whose latest period was judged on the query service for their channel not being read, for a
// fleet publish: at most fleet.RealtimeOffChannelListed, the longest first, and how many there are.
func (stalls *realtimeStalls) offChannel() (map[string]fleet.RealtimeOffChannel, int) {
	if stalls == nil {
		return nil, 0
	}
	stalls.mu.Lock()
	defer stalls.mu.Unlock()
	stalls.pruneLocked()
	var groups []execution.QueryGroupIdentity
	for queryGroup, group := range stalls.groups {
		if group.unreadSince != 0 {
			groups = append(groups, queryGroup)
		}
	}
	sort.Slice(groups, func(i, j int) bool {
		left, right := stalls.groups[groups[i]].unreadSince, stalls.groups[groups[j]].unreadSince
		if left != right {
			return left < right
		}
		return groups[i] < groups[j]
	})
	if len(groups) == 0 {
		return nil, 0
	}
	listed := make(map[string]fleet.RealtimeOffChannel, min(len(groups), fleet.RealtimeOffChannelListed))
	for _, queryGroup := range groups[:min(len(groups), fleet.RealtimeOffChannelListed)] {
		group := stalls.groups[queryGroup]
		listed[string(queryGroup)] = fleet.RealtimeOffChannel{Reason: group.reason, SinceUnix: group.unreadSince}
	}
	return listed, len(groups)
}

// facts is the stalls by topic for a fleet publish: each topic with a group stalled now or a stalled period in the
// window, the stalled ones first - the most groups, then the longest stalled - then by name, at most
// fleet.RealtimeStallsListed, and how many there are.
func (stalls *realtimeStalls) facts() ([]fleet.RealtimeTopicStall, int) {
	if stalls == nil {
		return nil, 0
	}
	stalls.mu.Lock()
	defer stalls.mu.Unlock()
	stalls.pruneLocked()
	type channel struct{ cluster, topic string }
	byTopic := map[channel]*fleet.RealtimeTopicStall{}
	topic := func(cluster, name string) *fleet.RealtimeTopicStall {
		key := channel{cluster: cluster, topic: name}
		if byTopic[key] == nil {
			byTopic[key] = &fleet.RealtimeTopicStall{Cluster: cluster, Topic: name}
		}
		return byTopic[key]
	}
	reasons := map[*fleet.RealtimeTopicStall]map[string]int{}
	for _, group := range stalls.groups {
		entry := topic(group.cluster, group.topic)
		if reasons[entry] == nil {
			reasons[entry] = map[string]int{}
		}
		reasons[entry][group.reason]++
		if most := reasons[entry][entry.Reason]; entry.Reason == "" || reasons[entry][group.reason] > most ||
			reasons[entry][group.reason] == most && group.reason < entry.Reason {
			entry.Reason = group.reason
		}
		entry.StalledGroups++
		if entry.SinceUnix == 0 || group.since < entry.SinceUnix {
			entry.SinceUnix = group.since
		}
	}
	for _, period := range stalls.recent {
		entry := topic(period.cluster, period.topic)
		if period.judged {
			entry.JudgedOnVM++
		} else {
			entry.Unjudged++
		}
	}
	out := make([]fleet.RealtimeTopicStall, 0, len(byTopic))
	for _, entry := range byTopic {
		out = append(out, *entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StalledGroups != out[j].StalledGroups {
			return out[i].StalledGroups > out[j].StalledGroups
		}
		if out[i].SinceUnix != out[j].SinceUnix {
			return out[i].SinceUnix < out[j].SinceUnix
		}
		if out[i].Topic != out[j].Topic {
			return out[i].Topic < out[j].Topic
		}
		return out[i].Cluster < out[j].Cluster
	})
	return out[:min(len(out), fleet.RealtimeStallsListed)], len(out)
}
