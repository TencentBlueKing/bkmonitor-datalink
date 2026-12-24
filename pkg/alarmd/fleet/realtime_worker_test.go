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
	"strings"
	"testing"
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
