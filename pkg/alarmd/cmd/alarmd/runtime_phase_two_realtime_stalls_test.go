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
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A stall reads at once (016 B13 section 8): one line as a group's stream first falls short of a period - its topic,
// the period, why it was read and what it came to - and one as it is whole again, with since when and how its stalled
// periods came out; nothing on the periods between, nor on a group never stalled. A seed read failing after a take-over
// says nothing of the stream and is no stall. Each fleet publish reads, by topic, the groups stalled now and since when,
// and the stalled periods of the last ten minutes, judged on the aggregation link or not; past the window a topic whole
// again is gone.
func TestAStallIsALineAsItBeginsAndEndsAndItsTopicIsOnEachPublish(t *testing.T) {
	var written []observability.Observation
	now := time.Unix(1_800_000_000, 0)
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func() time.Time { return now })
	period := func(group string, k int64, trigger, result string) realtimeperiod.StallFacts {
		return realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity("qg-" + group), Topic: "topic-1", PeriodStart: 1_799_999_400 + 60*k,
			Trigger: trigger, Result: result}
	}
	stalls.observe(period("a", 0, "", ""))
	stalls.observe(period("a", 1, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.VMReadFailed))
	stalls.observe(period("b", 1, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.VMReadRealtimeKept))
	if len(written) != 0 {
		t.Fatalf("lines %+v of periods the stream was whole for, want none", written)
	}
	stalls.observe(period("a", 2, realtimeperiod.VMReadTriggerSeriesDrop, realtimeperiod.VMReadJudged))
	stalls.observe(period("a", 3, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.VMReadFailed))
	stalls.observe(period("a", 4, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.VMReadJudged))
	if len(written) != 1 {
		t.Fatalf("%d lines through the stall, want the one as it began", len(written))
	}
	entered := written[0]
	if entered.Stage != observability.StageRealtimeStallEntered || entered.Result != observability.ResultDegraded ||
		entered.ReasonCode != observability.ReasonRealtimeStalled || entered.Trace.QueryGroupKey != "qg-a" ||
		entered.Realtime.Topic != "topic-1" || entered.Realtime.PeriodStartUnixMilli != (1_799_999_400+120)*1000 ||
		entered.Realtime.Detail != "series_drop/vm_judged" {
		t.Fatalf("entered line %+v %+v", entered, entered.Realtime)
	}
	topics, count := stalls.facts()
	want := []fleet.RealtimeTopicStall{{Topic: "topic-1", Reason: "topic_silent", StalledGroups: 1, SinceUnix: 1_799_999_400 + 120, JudgedOnVM: 2, Unjudged: 1}}
	if count != 1 || !reflect.DeepEqual(topics, want) {
		t.Fatalf("topics %+v (%d), want %+v", topics, count, want)
	}
	stalls.observe(period("a", 5, "", ""))
	if len(written) != 2 {
		t.Fatalf("%d lines, want the one as the stream was whole again", len(written))
	}
	left := written[1]
	if left.Stage != observability.StageRealtimeStallLeft || left.Result != observability.ResultSuccess ||
		left.Realtime.PeriodStartUnixMilli != (1_799_999_400+300)*1000 || left.Realtime.SinceUnixMilli != (1_799_999_400+120)*1000 ||
		left.Realtime.JudgedOnVM != 2 || left.Realtime.Unjudged != 1 {
		t.Fatalf("left line %+v %+v", left, left.Realtime)
	}
	if topics, _ := stalls.facts(); len(topics) != 1 || topics[0].StalledGroups != 0 || topics[0].JudgedOnVM != 2 {
		t.Fatalf("topics after it ended %+v, want its periods of the window and no group stalled", topics)
	}
	now = now.Add(fleet.RealtimeStallWindow)
	if topics, count := stalls.facts(); count != 0 || len(topics) != 0 {
		t.Fatalf("topics past the window %+v (%d), want none", topics, count)
	}
	stalls.observe(period("b", 15, realtimeperiod.VMReadTriggerSeriesDrop, realtimeperiod.VMReadJudged))
	stalls.forget("qg-b")
	if topics, _ := stalls.facts(); len(topics) != 1 || topics[0].StalledGroups != 0 {
		t.Fatalf("topics after its stalled group was let go of %+v, want no group stalled", topics)
	}
}

// A period read from the aggregation link for its stream looking short that is not judged on the link - the stream's
// records kept, or the link holding none of it - is a line each, with its group, topic, period and why it was read and
// what it came to, so that a count of either reads back to them. A period judged on the link writes the stall's lines
// and no other, a period not read writes none, and a seed read after a take-over says nothing of the stream.
func TestAReadNotJudgedOnTheLinkIsALineEach(t *testing.T) {
	var written []observability.Observation
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func() time.Time { return time.Unix(1_800_000_000, 0) })
	period := func(group string, k int64, trigger, result string) realtimeperiod.StallFacts {
		return realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity("qg-" + group), Topic: "topic-" + group,
			PeriodStart: 1_799_999_400 + 60*k, Trigger: trigger, Result: result}
	}
	stalls.observe(period("a", 0, "", ""))
	stalls.observe(period("a", 1, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.VMReadRealtimeKept))
	stalls.observe(period("a", 2, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.VMReadAbsent))
	if len(written) != 0 {
		t.Fatalf("lines %+v of a period not read and of seed reads, want none", written)
	}
	stalls.observe(period("a", 3, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.VMReadRealtimeKept))
	stalls.observe(period("b", 3, realtimeperiod.VMReadTriggerSeriesDrop, realtimeperiod.VMReadAbsent))
	stalls.observe(period("c", 3, realtimeperiod.VMReadTriggerPhaseNotOK, realtimeperiod.VMReadRealtimeKept))
	if len(written) != 3 {
		t.Fatalf("%d lines, want one for each read not judged on the link", len(written))
	}
	for index, want := range []struct{ group, detail string }{
		{"a", "topic_silent/realtime_kept"}, {"b", "series_drop/vm_absent"}, {"c", "phase_not_ok/realtime_kept"},
	} {
		line := written[index]
		if line.Stage != observability.StageRealtimeVMReadConcluded || line.Result != observability.ResultSuccess ||
			line.Trace.QueryGroupKey != "qg-"+want.group || line.Realtime.Topic != "topic-"+want.group ||
			line.Realtime.PeriodStartUnixMilli != (1_799_999_400+180)*1000 || line.Realtime.Detail != want.detail {
			t.Fatalf("line %d %+v %+v, want %s %s", index, line, line.Realtime, want.group, want.detail)
		}
	}
	// Judged on the link: the stall's line as it begins, and no line of this kind.
	stalls.observe(period("d", 4, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.VMReadJudged))
	stalls.observe(period("d", 5, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.VMReadJudged))
	if len(written) != 4 || written[3].Stage != observability.StageRealtimeStallEntered {
		t.Fatalf("lines after periods judged on the link: %d, the last %+v; want the stall's line alone", len(written), written[len(written)-1])
	}
}

// Groups judged on the query service for their channels not read are one line for their Kafka cluster once some of
// them have been for ten minutes on end - with the cluster, why, how many groups and since when - and one an hour after,
// however many groups and topics it has; and one as none is any more. Ten minutes are ten periods: nine and whole again
// writes none, and neither does a group whose stream only lacks series. The board has each topic with its cluster and
// why most of its groups are.
func TestAClustersChannelsNotReadForLongAreOneLine(t *testing.T) {
	const base = int64(1_799_999_400)
	var written []observability.Observation
	now := time.Unix(base, 0)
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Stage == observability.StageRealtimeChannelUnread || observation.Stage == observability.StageRealtimeChannelReadAgain {
				written = append(written, observation)
			}
		})}, func() time.Time { return now })
	type channel struct{ group, cluster, topic string }
	hear := func(k int64, trigger, result string, channels ...channel) {
		now = time.Unix(base+60*k+100, 0)
		for _, one := range channels {
			stalls.observe(realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity(one.group), Cluster: one.cluster, Topic: one.topic,
				PeriodStart: base + 60*k, Trigger: trigger, Result: result})
		}
	}
	a, b := channel{"qg-a", "kafka-down", "topic-1"}, channel{"qg-b", "kafka-down", "topic-2"}
	nine, series := channel{"qg-c", "kafka-nine", "topic-3"}, channel{"qg-d", "kafka-series", "topic-4"}
	for k := int64(0); k < 9; k++ {
		hear(k, "not_held", "vm_judged", a, nine)
		hear(k, "series_drop", "vm_judged", series)
	}
	hear(9, "", "", nine)
	hear(9, "series_drop", "vm_judged", series)
	if len(written) != 0 {
		t.Fatalf("%d lines through nine periods, want none", len(written))
	}
	// Written as the tenth ends for the first group heard of it: nine periods of qg-a and one of qg-b are judged by then.
	hear(9, "closed_by_clock", "vm_short", b)
	hear(9, "not_held", "vm_judged", a)
	hear(10, "closed_by_clock", "vm_failed", b)
	hear(10, "not_held", "vm_judged", a)
	if len(written) != 1 {
		t.Fatalf("%d lines after ten periods on end, want one for the cluster", len(written))
	}
	line := written[0]
	if line.Stage != observability.StageRealtimeChannelUnread || line.Result != observability.ResultDegraded ||
		line.ReasonCode != observability.ReasonRealtimeChannelUnread || line.Trace.QueryGroupKey != "" {
		t.Fatalf("line %+v", line)
	}
	if want := (observability.RealtimeHoldingFacts{Cluster: "kafka-down", Groups: 2, SinceUnixMilli: base * 1000,
		PeriodStartUnixMilli: (base + 540) * 1000, Reasons: map[string]int{"not_held": 1, "closed_by_clock": 1}, JudgedOnVM: 10}); !reflect.DeepEqual(*line.Realtime, want) {
		t.Fatalf("the line says %+v, want %+v", *line.Realtime, want)
	}
	topics, _ := stalls.facts()
	if len(topics) != 4 || topics[0].Cluster != "kafka-down" || topics[0].Topic != "topic-1" || topics[0].Reason != "not_held" ||
		topics[0].StalledGroups != 1 {
		t.Fatalf("the board has %+v, want the longest stalled topic first with its cluster and why", topics)
	}
	off, count := stalls.offChannel()
	if want := (map[string]fleet.RealtimeOffChannel{"qg-a": {Reason: "not_held", SinceUnix: base},
		"qg-b": {Reason: "closed_by_clock", SinceUnix: base + 540}}); count != 2 || !reflect.DeepEqual(off, want) {
		t.Fatalf("the groups judged off their channels are %+v (%d), want %+v", off, count, want)
	}
	for k := int64(11); k < 75; k++ {
		hear(k, "not_held", "vm_judged", a, b)
	}
	if len(written) != 2 || written[1].Stage != observability.StageRealtimeChannelUnread ||
		written[1].Realtime.PeriodStartUnixMilli-written[0].Realtime.PeriodStartUnixMilli != 3600*1000 {
		t.Fatalf("%d lines over the hour after, want one an hour after the first", len(written))
	}
	hear(75, "", "", b)
	if len(written) != 2 {
		t.Fatal("one group whole again, the other not: the cluster is written as read again")
	}
	hear(75, "series_drop", "vm_judged", a)
	if len(written) != 3 || written[2].Stage != observability.StageRealtimeChannelReadAgain ||
		written[2].Result != observability.ResultSuccess || written[2].Realtime.Cluster != "kafka-down" {
		t.Fatalf("%d lines once no group is judged off its channel, want the cluster read again", len(written))
	}
	// Groups let go of to another worker: this one says nothing of the cluster any more, and begins anew.
	for k := int64(80); k < 91; k++ {
		hear(k, "not_held", "vm_judged", a)
	}
	stalls.forget("qg-a")
	hear(91, "", "", b)
	if len(written) != 4 {
		t.Fatalf("%d lines, want the second outage's one and none for a group let go of", len(written))
	}
}

// A Slot that ends after its worker let go of the group says one more period of it. The group is not judged here any
// more: once none of its periods is within the window it is on no board, and its cluster is written as unread for it by
// no line.
func TestAGroupHeardOfOnceMoreAfterItIsLetGoOfIsNotStalledForGood(t *testing.T) {
	const base = int64(1_799_999_400)
	now := time.Unix(base, 0)
	unread := 0
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Stage == observability.StageRealtimeChannelUnread {
				unread++
			}
		})}, func() time.Time { return now })
	hear := func(k int64, group, trigger, result string) {
		now = time.Unix(base+60*k+100, 0)
		stalls.observe(realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity(group), Cluster: "kafka-down", Topic: "topic-1",
			PeriodStart: base + 60*k, Trigger: trigger, Result: result})
	}
	hear(0, "qg-gone", "not_held", "vm_judged")
	stalls.forget("qg-gone")
	hear(1, "qg-gone", "not_held", "vm_judged")
	for k := int64(2); k < 80; k++ {
		hear(k, "qg-here", "", "")
	}
	if _, count := stalls.offChannel(); count != 0 {
		t.Fatalf("%d groups judged off their channels, want none: the one that was is not judged here", count)
	}
	if topics, _ := stalls.facts(); len(topics) != 0 {
		t.Fatalf("the board has %+v, want no topic stalled", topics)
	}
	if unread != 0 {
		t.Fatalf("%d lines of the cluster not read, want none for a group not judged here", unread)
	}
}

// Every reason a period is judged off its channel for has words on the strategy's drawer, and a worker with more groups
// than its list names keeps the longest judged so and counts them all.
func TestTheGroupsJudgedOffTheirChannelsAreNamedAndCounted(t *testing.T) {
	const base = int64(1_799_999_400)
	now := base
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1", observer: observability.NopObserver{}}, func() time.Time { return time.Unix(now, 0) })
	worded := 0
	for _, trigger := range realtimeperiod.VMReadTriggers() {
		if !(realtimeperiod.StallFacts{Trigger: trigger}).ChannelUnread() {
			continue
		}
		if word := fleet.RealtimeOffChannelWord(trigger); strings.Contains(word, trigger) {
			t.Errorf("%s reads %q on the page, want words", trigger, word)
		}
		worded++
	}
	if worded != 7 {
		t.Fatalf("%d reasons a period is judged off its channel for, want the seven of 016 B17", worded)
	}
	const groups = fleet.RealtimeOffChannelListed + 3
	for ago := groups - 1; ago >= 0; ago-- {
		now = base - 60*int64(ago)
		// The later a group is named, the longer it has been off its channel. Heard of every nine periods it is kept as
		// one heard of in each is.
		for group := ago; group < groups; group += 9 {
			stalls.observe(realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity(fmt.Sprintf("qg-%04d", group)), Cluster: "kafka-down",
				Topic: "topic-1", PeriodStart: now, Trigger: realtimeperiod.VMReadTriggerNotHeld, Result: realtimeperiod.VMReadJudged})
		}
	}
	off, count := stalls.offChannel()
	_, longest := off[fmt.Sprintf("qg-%04d", fleet.RealtimeOffChannelListed+2)]
	_, shortest := off["qg-0000"]
	if len(off) != fleet.RealtimeOffChannelListed || count != fleet.RealtimeOffChannelListed+3 || !longest || shortest {
		t.Fatalf("%d groups named of %d, the longest %t, the shortest %t; want the longest %d of %d", len(off), count, longest, shortest,
			fleet.RealtimeOffChannelListed, fleet.RealtimeOffChannelListed+3)
	}
}

// A read of the aggregation link that did not answer whole (VMReadFailed) is no concluded-read line (016 B13 section 8):
// read for the stream looking short or its channel not healthy, the period was judged on nothing and read PARTIAL, a
// stall, and the stall's line says so as it begins, with why it was read, that it failed and why; a seed read after a
// take-over that failed says nothing of the stream and writes no line of either kind.
func TestAReadThatDidNotAnswerWholeIsTheStallsLineAndNoConcludedLine(t *testing.T) {
	var written []observability.Observation
	stalls := newRealtimeStalls(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func() time.Time { return time.Unix(1_800_000_000, 0) })
	failed := func(group string, k int64, trigger string) realtimeperiod.StallFacts {
		return realtimeperiod.StallFacts{QueryGroup: execution.QueryGroupIdentity("qg-" + group), Topic: "topic-" + group,
			PeriodStart: 1_799_999_400 + 60*k, Trigger: trigger, Result: realtimeperiod.VMReadFailed,
			Failure: realtimeperiod.VMReadFailureUnavailable}
	}
	stalls.observe(failed("a", 1, realtimeperiod.VMReadTriggerTakeOver))
	if len(written) != 0 {
		t.Fatalf("lines %+v of a seed read that failed, want none", written)
	}
	triggers := []string{realtimeperiod.VMReadTriggerPhaseNotOK, realtimeperiod.VMReadTriggerTopicSilent,
		realtimeperiod.VMReadTriggerSeriesDrop}
	for index, trigger := range triggers {
		stalls.observe(failed(string(rune('b'+index)), 2, trigger))
	}
	if len(written) != len(triggers) {
		t.Fatalf("%d lines %+v, want the stall's line alone for each failed read", len(written), written)
	}
	for index, line := range written {
		group := string(rune('b' + index))
		if line.Stage != observability.StageRealtimeStallEntered || line.Trace.QueryGroupKey != "qg-"+group ||
			line.Realtime.Detail != triggers[index]+"/"+realtimeperiod.VMReadFailed+"/"+realtimeperiod.VMReadFailureUnavailable {
			t.Fatalf("line %d %+v %+v, want qg-%s's stall as it begins, %s read and failed", index, line, line.Realtime, group,
				triggers[index])
		}
	}
}
