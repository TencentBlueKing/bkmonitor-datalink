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
	"reflect"
	"strings"
	"testing"
	"time"
)

// A worker's realtime input is on its replica's row as it published it, not aliased, and it is a standing of the
// replica only once it has held RealtimeStandingReports reports in a row (016 B8 section 5): readers behind past the
// clock's limit two reports in a row degrade nothing, three do, the text saying how far and which partitions; groups
// refused three reports or more are a standing naming them, ten at most of the count, and fewer than three none.
func TestAWorkersRealtimeInputIsOnItsRowAndAStandingOnlyAfterThreeReports(t *testing.T) {
	refused := func(count int) []RealtimeRefusedGroup {
		var out []RealtimeRefusedGroup
		for index := range min(count, RealtimeRefusedListed) {
			out = append(out, RealtimeRefusedGroup{QueryGroup: "qg-" + string(rune('a'+index)), Detail: "realtime=cluster_unconfigured",
				Reports: 3})
		}
		return out
	}
	for _, arm := range []struct {
		name  string
		facts *RealtimeWorkerFacts
		want  []DegradationKind
		says  []string
	}{
		{name: "no facts (a worker reading none)", facts: nil},
		{name: "behind two reports", facts: &RealtimeWorkerFacts{Held: 2, LagSeconds: 75, LagMessages: 900, ClockLagSeconds: 60,
			LaggingReports: 2}},
		{name: "behind three reports", facts: &RealtimeWorkerFacts{Held: 2, LagSeconds: 75, LagMessages: 900, ClockLagSeconds: 60,
			LaggingReports: 3, Lagging: []RealtimePartitionLag{{Topic: "t1", Partition: 4, Messages: 900, Seconds: 75}}},
			want: []DegradationKind{DegradationRealtimeLagging}, says: []string{"behind 75 s and 900 messages", "60 s", "t1/4"}},
		{name: "refused, not long", facts: &RealtimeWorkerFacts{Refused: map[string]int{"realtime=cluster_unconfigured": 1}}},
		{name: "refused three reports, twelve groups", facts: &RealtimeWorkerFacts{Refused: map[string]int{"realtime=cluster_unconfigured": 12},
			RefusedStanding: refused(12), RefusedStandingCount: 12},
			want: []DegradationKind{DegradationRealtimeHoldRefused}, says: []string{"12 groups refused", "qg-a (realtime=cluster_unconfigured, 3 reports)", "and 2 more"}},
		// A topic whose stream fell short within the window, whole again now, is on the row and no standing; one short
		// of a group's period now is (016 B13 section 8).
		{name: "stalled in the window, whole now", facts: &RealtimeWorkerFacts{Held: 2,
			Stalls: []RealtimeTopicStall{{Topic: "t1", JudgedOnVM: 4}}, StallsCount: 1}},
		{name: "stalled now", facts: &RealtimeWorkerFacts{Held: 2, Stalls: []RealtimeTopicStall{
			{Cluster: "kafka-inner", Topic: "t1", Reason: "not_held", StalledGroups: 2, SinceUnix: 1_797_000_000, JudgedOnVM: 7, Unjudged: 1},
			{Topic: "t2", JudgedOnVM: 1}},
			StallsCount: 3},
			want: []DegradationKind{DegradationRealtimeStalled},
			says: []string{"t1 on kafka cluster kafka-inner (not_held): 2 groups since 2026-12-11T14:40:00Z", "7 periods judged on the aggregation link and 1 not judged", "and 1 more topics"}},
		// A table whose series the stream and the aggregation link name differently, confirmed (016 B14).
		{name: "identity mismatch", facts: &RealtimeWorkerFacts{Held: 2, IdentityMismatches: []RealtimeIdentityMismatch{
			{TenantID: "tenant", ResultTableID: "rt-a", Side: "vm_extra", Names: []string{"__bk_x__", "zone"}, SinceUnix: 60}},
			IdentityMismatchesCount: 2},
			want: []DegradationKind{DegradationRealtimeIdentityMismatch},
			says: []string{"rt-a (the aggregation link holds, __bk_x__,zone)", "two identities", "and 1 more tables"}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			snapshots := healthySnapshots()
			snapshots[1].RealtimeWorker = arm.facts
			view := Aggregate(Expectation{QueryGroups: 949, Known: true}, snapshots, replicas(), now, freshness)
			if len(view.Degradations) != len(arm.want) {
				t.Fatalf("degradations = %+v, want %v", view.Degradations, arm.want)
			}
			for index, kind := range arm.want {
				degradation := view.Degradations[index]
				if degradation.Kind != kind || degradation.Replica != "pod-b" {
					t.Fatalf("degradation %+v, want %s of pod-b", degradation, kind)
				}
				for _, part := range arm.says {
					if !strings.Contains(degradation.Text, part) {
						t.Fatalf("text %q, want it to say %q", degradation.Text, part)
					}
				}
			}
			if len(arm.want) == 0 && view.Health != HealthHealthy {
				t.Fatalf("health = %s, want healthy", view.Health)
			}
			if len(arm.want) > 0 && view.Health != HealthDegraded {
				t.Fatalf("health = %s, want degraded", view.Health)
			}
			var row *RealtimeWorkerFacts
			for _, replica := range view.PerReplica {
				if replica.Replica == "pod-b" {
					row = replica.RealtimeWorker
				}
			}
			if (row == nil) != (arm.facts == nil) {
				t.Fatalf("pod-b's row says %+v, want what it published, %+v", row, arm.facts)
			}
			if row != nil {
				if row.Held != arm.facts.Held || row.LaggingReports != arm.facts.LaggingReports || len(row.RefusedStanding) != len(arm.facts.RefusedStanding) {
					t.Fatalf("pod-b's row %+v, want %+v", row, arm.facts)
				}
				if len(arm.facts.Refused) > 0 {
					arm.facts.Refused["realtime=cluster_unconfigured"] = 99
					if row.Refused["realtime=cluster_unconfigured"] == 99 {
						t.Fatal("the replica row aliases the snapshot's realtime facts")
					}
				}
			}
		})
	}
}

// A strategy judged on the query service for its realtime channel not being read says why, in how many of its objects
// and since when, whichever replica answers; one judged in process, or whose worker's build says nothing of it, does
// not; and one the worker's list was cut before is unknown on its standing and told as nothing on the drawer.
func TestAStrategyJudgedOffItsRealtimeChannelSaysWhyAndSinceWhen(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	groups := []string{"qg-a", "qg-b", "qg-c", "qg-d"}
	plans := StrategyLookupFacts{Found: true}
	for _, group := range groups {
		plans.Plans = append(plans.Plans, StrategyPlanRef{Tenant: "tenant", Business: "2", QueryGroup: group})
	}
	standing := func(worker *RealtimeWorkerFacts) StrategyStanding {
		view := Aggregate(Expectation{Known: true, IDs: groups, QueryGroups: 4}, []Snapshot{{Replica: "alice", TakenAt: now, Owned: 4,
			OwnedObjects: groups, RealtimeWorker: worker}}, []string{"alice"}, now, time.Minute)
		return StrategyStandingOf("101", "", "", "bob", plans, &view, now)
	}
	off := standing(&RealtimeWorkerFacts{OffChannelCount: 3, OffChannel: map[string]RealtimeOffChannel{
		"qg-a": {Reason: "closed_by_clock", SinceUnix: 1_799_999_400}, "qg-b": {Reason: "closed_by_clock", SinceUnix: 1_799_998_800},
		"qg-c": {Reason: "coverage_gap", SinceUnix: 1_799_999_700}}})
	want := []RealtimeByQuery{
		{Reason: "closed_by_clock", Word: "读取落后，到了该判定的时候还没读到", Objects: 2, Since: time.Unix(1_799_998_800, 0).UTC()},
		{Reason: "coverage_gap", Word: "topic 里有一段数据已经读不到（消息过期，或读取位置丢失）", Objects: 1, Since: time.Unix(1_799_999_700, 0).UTC()}}
	if got := ComposeStrategyView(StrategyViewActual{}, &off).Actual.RealtimeByQuery; !reflect.DeepEqual(got, want) {
		t.Fatalf("the drawer says %+v, want %+v", got, want)
	}
	if off.Plans[3].RealtimeOffChannel != nil {
		t.Fatalf("a group judged in process reads %+v, want nothing", off.Plans[3].RealtimeOffChannel)
	}
	for name, worker := range map[string]*RealtimeWorkerFacts{"judged in process": {Held: 4}, "a build before": nil} {
		if quiet := standing(worker); quiet.Plans[0].RealtimeOffChannel != nil || ComposeStrategyView(StrategyViewActual{}, &quiet).Actual.RealtimeByQuery != nil {
			t.Fatalf("%s: the standing says %+v, want nothing", name, quiet.Plans[0].RealtimeOffChannel)
		}
	}
	cut := standing(&RealtimeWorkerFacts{OffChannelCount: 2, OffChannel: map[string]RealtimeOffChannel{"qg-a": {Reason: "not_held", SinceUnix: 1_799_999_400}}})
	if first, second := cut.Plans[0].RealtimeOffChannel, cut.Plans[1].RealtimeOffChannel; first == nil || first.Unknown || second == nil || !second.Unknown {
		t.Fatalf("a cut list reads %+v and %+v, want the one it names and the other unknown", first, second)
	}
	if got := ComposeStrategyView(StrategyViewActual{}, &cut).Actual.RealtimeByQuery; len(got) != 1 || got[0].Objects != 1 {
		t.Fatalf("the drawer of a cut list says %+v, want the one it names", got)
	}
	if word := RealtimeOffChannelWord("a_reason_from_a_later_build"); !strings.Contains(word, "a_reason_from_a_later_build") {
		t.Fatalf("a reason with no words reads %q, want it named", word)
	}
}
