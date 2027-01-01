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
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// mixedWorld is a worker's leases, judge and sink for several groups at
// once, each group in a condition of its own.
type mixedWorld struct {
	buckets *realtimeperiod.PeriodBuckets
	mu      sync.Mutex
	written map[string]int
	open    int
}

const (
	mixedWhole      = "whole"
	mixedDisabled   = "one strategy disabled while judged"
	mixedSwitched   = "just switched, none known committed"
	mixedGap        = "a gap whose window is not full"
	mixedHandedOver = "handed over to another worker"
	mixedWriteFails = "its write failing"
	mixedSinkPart   = "one event refused of its write"
)

func conditionOf(queryGroup execution.QueryGroupIdentity) string {
	condition, _, _ := strings.Cut(string(queryGroup), "#")
	return condition
}

func (world *mixedWorld) EnterLease(queryGroup execution.QueryGroupIdentity) (execution.LeaseAuthority, func(), bool) {
	if conditionOf(queryGroup) == mixedHandedOver {
		return nil, nil, false
	}
	world.mu.Lock()
	defer world.mu.Unlock()
	world.open++
	return earlyLease{deadline: earlyNow.Add(time.Minute)}, func() {
		world.mu.Lock()
		defer world.mu.Unlock()
		world.open--
	}, true
}

func mixedEventID(queryGroup execution.QueryGroupIdentity, plan execution.PlanIdentity, host string) string {
	return fmt.Sprintf("%s|%s|%s", queryGroup, plan.StrategyID, host)
}

func (world *mixedWorld) JudgeEarly(_ context.Context, requests []realtimeperiod.EarlyRequest) []realtimeperiod.EarlyJudged {
	queryGroup := requests[0].Point.QueryGroup
	answers := make([]realtimeperiod.EarlyJudged, len(requests))
	for index, request := range requests {
		if request.Point.QueryGroup != queryGroup || request.Point.PeriodStart != requests[0].Point.PeriodStart {
			answers[index] = realtimeperiod.EarlyJudged{Err: errors.New("points of two groups or periods judged together")}
			continue
		}
		host := hostOf(request)
		if conditionOf(queryGroup) == mixedGap && strings.HasSuffix(host, "0") {
			answers[index] = realtimeperiod.EarlyJudged{Verdict: realtimeperiod.EarlyVerdict{NotWritten: observability.RealtimeEarlyActivationNotSettled}}
			continue
		}
		answers[index] = realtimeperiod.EarlyJudged{Verdict: abnormalVerdict(mixedEventID(queryGroup, request.Point.Plan, host))}
	}
	if conditionOf(queryGroup) == mixedDisabled {
		if err := world.buckets.Hold(queryGroup, []realtimeperiod.HeldPlan{mixedPlans[1]}, 1<<24, time.Unix(periodStart, 0)); err != nil {
			panic(err)
		}
	}
	return answers
}

func (world *mixedWorld) WriteBatch(_ context.Context, events []contract.TriggerEventV1) error {
	failed, refused := false, refusedEvents{}
	for _, event := range events {
		switch condition, _, _ := strings.Cut(event.EventID, "#"); {
		case condition == mixedWriteFails:
			failed = true
		case condition == mixedSinkPart && strings.HasSuffix(event.EventID, "0"):
			refused = append(refused, event.EventID)
		}
	}
	if failed {
		return errors.New("no ACK")
	}
	world.mu.Lock()
	defer world.mu.Unlock()
	for _, event := range events {
		if !slices.Contains(refused, event.EventID) {
			world.written[event.EventID]++
		}
	}
	if len(refused) > 0 {
		return refused
	}
	return nil
}

// mixedPlans is the two strategies every group of the case holds.
var mixedPlans [2]realtimeperiod.HeldPlan

// A batch of points of many groups, each group in a condition of its own -
// a strategy disabled while it was judged, just switched with no period
// known committed, a gap, another worker's now, its write failing or
// refused in part - writes every event that is to be written once and no
// other, notes exactly those on their records, hears each point once by its
// own reason and lets go of every lease: no group's condition reaches
// another's points, whatever order they came in. What was not written is
// left to its period's Slot, whose record says so.
func TestABatchOfGroupsInDifferentConditionsWritesEachOfItsOwn(t *testing.T) {
	mixedPlans = [2]realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")}
	conditions := []string{mixedWhole, mixedDisabled, mixedSwitched, mixedGap, mixedHandedOver, mixedWriteFails, mixedSinkPart}
	for seed := int64(1); seed <= 20; seed++ {
		rng := rand.New(rand.NewSource(seed))
		world := &mixedWorld{written: map[string]int{}}
		world.buckets = realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{EarlyQueue: 4096})
		type arrival struct {
			group execution.QueryGroupIdentity
			host  string
		}
		var arrivals []arrival
		want, heardWant := map[string]int{}, map[string]int{}
		for _, condition := range conditions {
			for copy := 0; copy < 2; copy++ {
				queryGroup := execution.QueryGroupIdentity(fmt.Sprintf("%s#%d", condition, copy))
				from := time.Unix(periodStart, 0)
				if condition == mixedSwitched {
					from = time.Time{}
				}
				if err := world.buckets.Hold(queryGroup, mixedPlans[:], 1<<24, from); err != nil {
					t.Fatal(err)
				}
				hosts := 2 + rng.Intn(12)
				for host := 1; host <= hosts; host++ {
					name := fmt.Sprintf("host-%d", host%11)
					if slices.Contains(arrivals, arrival{queryGroup, name}) {
						continue
					}
					arrivals = append(arrivals, arrival{queryGroup, name})
					for _, plan := range mixedPlans {
						result := observability.RealtimeEarlyFired
						switch last := strings.HasSuffix(name, "0"); {
						case condition == mixedDisabled && plan.Identity == mixedPlans[0].Identity:
							result = observability.RealtimeEarlyPlanRevised
						case condition == mixedSwitched:
							result = observability.RealtimeEarlyDeferredOpenPeriod
						case condition == mixedGap && last:
							result = observability.RealtimeEarlyActivationNotSettled
						case condition == mixedHandedOver:
							result = observability.RealtimeEarlyRefusedNoLease
						case condition == mixedWriteFails, condition == mixedSinkPart && last:
							result = observability.RealtimeEarlyWriteFailed
						}
						heardWant[result]++
						if result == observability.RealtimeEarlyFired {
							want[mixedEventID(queryGroup, plan.Identity, name)] = 1
						}
					}
				}
			}
		}
		rng.Shuffle(len(arrivals), func(i, j int) { arrivals[i], arrivals[j] = arrivals[j], arrivals[i] })
		for _, each := range arrivals {
			if got := world.buckets.Add(each.group, []execution.PlanIdentity{mixedPlans[0].Identity, mixedPlans[1].Identity},
				at(each.host, 95, periodStart, 10)); got != realtimeperiod.AddAccepted {
				t.Fatalf("%+v: %q", each, got)
			}
		}
		var mu sync.Mutex
		heard, points := map[string]int{}, 0
		writer, err := realtimeperiod.NewEarlyWriter(world.buckets, realtimeperiod.EarlyWriterConfig{Leases: world, Judge: world, Sink: world,
			Now: func() time.Time { return earlyNow }, Observe: func(result string) {
				mu.Lock()
				defer mu.Unlock()
				heard[result]++
				points++
			}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			writer.Run(ctx)
		}()
		testwait.Until(t, "every point heard", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return points >= 2*len(arrivals)
		})
		cancel()
		<-stopped
		if fmt.Sprint(heard) != fmt.Sprint(heardWant) {
			t.Errorf("seed %d: heard %v, want %v", seed, heard, heardWant)
		}
		if fmt.Sprint(world.written) != fmt.Sprint(want) {
			t.Errorf("seed %d: %d events written %v, want each of %d once %v", seed, len(world.written), world.written, len(want), want)
		}
		if world.open != 0 {
			t.Errorf("seed %d: %d leases entered and not let go of", seed, world.open)
		}
		noted := map[string]int{}
		for _, condition := range conditions {
			for copy := 0; copy < 2; copy++ {
				queryGroup := execution.QueryGroupIdentity(fmt.Sprintf("%s#%d", condition, copy))
				input, ok := world.buckets.Take(queryGroup, periodStart)
				if !ok {
					t.Fatalf("%s: its period is not handed over", queryGroup)
				}
				for _, records := range input.Records {
					for _, record := range records {
						if record.Early != nil {
							noted[record.Early.EventID]++
						}
					}
				}
			}
		}
		if fmt.Sprint(noted) != fmt.Sprint(want) {
			t.Errorf("seed %d: noted %v, want what was written %v", seed, noted, want)
		}
	}
}
