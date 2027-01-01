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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// Each fleet publish reads the worker's realtime input once (016 B8 section 5): its census and its readers' lag as
// they are, and the standings counted across publishes. Lag past the clock's limit counts a publish in a row - 1, 2, 3 -
// and a publish within it starts again at 0; lag at the limit is within it. A group refused counts its own publishes
// in a row and is named once it reaches three, the longest first; one no longer refused is forgotten, and refused again
// starts from one.
func TestAWorkersRealtimeFleetFactsCountTheirStandingsAcrossPublishes(t *testing.T) {
	census := realtimeruntime.Census{Held: 3, Starting: 1, NotRealtime: 2, Waiting: map[string]int{realtimeruntime.StepPrime: 1},
		Refused: map[execution.QueryGroupIdentity]string{}}
	counts := realtimeinput.CountsSnapshot{Closed: map[string]uint64{"out_of_range": 2, "other": 1}}
	facts := newRealtimeFleetFacts(func() realtimeruntime.Census { return census }, func() realtimeinput.CountsSnapshot { return counts },
		realtimeperiod.ClockLag, nil, nil, nil)
	detail := realtimeperiod.RealtimeClusterUnconfiguredDetail
	publish := func(lag float64, refused ...execution.QueryGroupIdentity) *fleet.RealtimeWorkerFacts {
		counts.LagSeconds, counts.LagMessages = lag, int64(lag)*10
		counts.Lagging = []realtimeinput.PartitionLag{{Topic: "t1", Partition: 2, Messages: int64(lag) * 10, Seconds: lag}}
		census.Refused = map[execution.QueryGroupIdentity]string{}
		for _, queryGroup := range refused {
			census.Refused[queryGroup] = detail
		}
		return facts.read()
	}
	var lagging []int
	var standing [][]fleet.RealtimeRefusedGroup
	for _, step := range []struct {
		lag     float64
		refused []execution.QueryGroupIdentity
	}{
		{75, []execution.QueryGroupIdentity{"g1"}}, {75, []execution.QueryGroupIdentity{"g1", "g2"}},
		{75, []execution.QueryGroupIdentity{"g1", "g2"}}, {60, []execution.QueryGroupIdentity{"g1", "g2"}},
		{75, []execution.QueryGroupIdentity{"g2"}}, {75, []execution.QueryGroupIdentity{"g1", "g2"}},
	} {
		out := publish(step.lag, step.refused...)
		lagging = append(lagging, out.LaggingReports)
		standing = append(standing, out.RefusedStanding)
		if out.RefusedStandingCount != len(out.RefusedStanding) {
			t.Fatalf("%d groups standing counted, %d named, want all named under the ten", out.RefusedStandingCount, len(out.RefusedStanding))
		}
	}
	if want := []int{1, 2, 3, 0, 1, 2}; !reflect.DeepEqual(lagging, want) {
		t.Fatalf("lagging reports %v, want %v", lagging, want)
	}
	want := [][]fleet.RealtimeRefusedGroup{nil, nil,
		{{QueryGroup: "g1", Detail: detail, Reports: 3}},
		{{QueryGroup: "g1", Detail: detail, Reports: 4}, {QueryGroup: "g2", Detail: detail, Reports: 3}},
		{{QueryGroup: "g2", Detail: detail, Reports: 4}},
		{{QueryGroup: "g2", Detail: detail, Reports: 5}},
	}
	if !reflect.DeepEqual(standing, want) {
		t.Fatalf("refused standing %+v, want %+v", standing, want)
	}
	out := publish(30)
	if out.Held != 3 || out.Starting != 1 || out.NotRealtime != 2 || out.Waiting[realtimeruntime.StepPrime] != 1 ||
		out.PartitionsClosed != 3 || out.LagSeconds != 30 || out.LagMessages != 300 || out.ClockLagSeconds != 60 ||
		len(out.Lagging) != 1 || out.Lagging[0] != (fleet.RealtimePartitionLag{Topic: "t1", Partition: 2, Messages: 300, Seconds: 30}) ||
		out.Refused != nil {
		t.Fatalf("facts %+v, want the census and the readers' counts as they are", out)
	}
	census.Waiting[realtimeruntime.StepPrime] = 7
	if out.Waiting[realtimeruntime.StepPrime] != 1 {
		t.Fatal("the facts alias the census' waiting")
	}
}

// A fleet publish carries the worker's realtime input as its source reads it, once a publish: three publishes behind
// past the clock's limit are three in a row on the third snapshot. A publisher with no source - a worker reading no
// realtime input - carries none.
func TestEachFleetPublishCarriesTheWorkersRealtimeInputOnce(t *testing.T) {
	clock := &dueIndexClock{at: time.Unix(20_000, 0)}
	census := realtimeruntime.Census{Held: 2, Waiting: map[string]int{}, Refused: map[execution.QueryGroupIdentity]string{}}
	counts := realtimeinput.CountsSnapshot{LagSeconds: 75, LagMessages: 900}
	facts := newRealtimeFleetFacts(func() realtimeruntime.Census { return census }, func() realtimeinput.CountsSnapshot { return counts },
		realtimeperiod.ClockLag, nil, nil, nil)
	publisher := fleetPublisher{tracker: fleet.NewTracker(nil, "replica-1", clock.now), replica: "replica-1", now: clock.now,
		owned: func() []execution.QueryGroupIdentity { return nil }, realtimeWorker: facts.read}
	var published *fleet.RealtimeWorkerFacts
	for range 3 {
		published = publisher.snapshot(context.Background()).RealtimeWorker
	}
	if published == nil || published.Held != 2 || published.LagSeconds != 75 || published.LaggingReports != 3 {
		t.Fatalf("the third snapshot carries %+v, want the worker's realtime input, three publishes behind in a row", published)
	}
	publisher.realtimeWorker = nil
	if got := publisher.snapshot(context.Background()).RealtimeWorker; got != nil {
		t.Fatalf("a publisher with no source carries %+v, want none", got)
	}
}
