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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A strategy that compares with the week before alerts at Slot 1, and its
// series is as it was a week before from Slot 2 on: with every query answered
// the alert ends at Slot 2. The service is down from Slot 2 to 4, and answers
// the series again before it answers the week before. A round lost and judged
// late without the week before has nothing to compare with: it says nothing
// of the alert, and ends it no more than it begins one. The alert ends at the
// first round that has the week before.
//
// The threshold beside it needs no history: what it says of the lost rounds is
// what it says without an outage.
func TestAnAlertIsNotEndedByRoundsJudgedWithoutTheWeekBefore(t *testing.T) {
	const last, end = int64(4), int64(8)
	burst := abnormalAt(1, last)
	weekBack := func(slot int64) float64 {
		if slot == last {
			// As high a week before: no alert of the comparison's.
			return aboveThreshold
		}
		return 1
	}
	of := func(events []string, strategy string) (picked []string) {
		for _, event := range events {
			if strings.Contains(event, "strategy "+strategy+" ") && strings.Contains(event, "burst") {
				picked = append(picked, event)
			}
		}
		return picked
	}
	said := func(events []string, kind string, from, to int64) bool {
		for slot := from; slot <= to; slot++ {
			if slices.ContainsFunc(events, func(event string) bool {
				return strings.HasPrefix(event, fmt.Sprintf("slot %d strategy 1004 %s ", slot, kind))
			}) {
				return true
			}
		}
		return false
	}
	whole, _ := outageRun{end: end, recovers: true, weekBack: weekBack}.run(t, burst)
	if !said(whole, contract.TriggerEventAbnormal, 1, 1) || !said(whole, contract.TriggerEventRecovery, 2, 2) {
		t.Fatalf("without an outage the comparison does not alert at Slot 1 and end at Slot 2: the case tests nothing:\n%s", strings.Join(whole, "\n"))
	}
	history := func(query outageQuery) bool { return query.last < -weekOfSlots/2 }
	for _, tc := range []struct {
		name    string
		refused func(outageQuery) bool
		// ends is the first round with the week before, without how many of
		// the lost rounds are judged without it, and asked whether the lost
		// rounds' week before is asked for.
		ends    int64
		without float64
		asked   bool
	}{
		// The round that asks for the lost ones has no answer to its own.
		{"nor has the round asking it", func(query outageQuery) bool {
			return history(query) && query.last >= outageFirst-weekOfSlots && query.last <= last+1-weekOfSlots
		}, last + 2, 3, false},
		// It has, and the range of all of them together is refused: the newest
		// of them has it alone.
		{"which the round asking has", func(query outageQuery) bool { return history(query) && query.first != query.last }, last, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, queries := outageRun{last: last, end: end, recovers: true, weekBack: weekBack, refused: tc.refused, ended: func(holder *workerOfTwo) {
				for family, want := range map[string]float64{"alarmd_missed_rounds_without_input_total": tc.without, "alarmd_dependency_failed_rounds_total": 0} {
					if got := counterValue(t, holder.recorder, family, nil); got != want {
						t.Errorf("%s is %v, want %v", family, got, want)
					}
				}
				if got := counterValue(t, holder.recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(execution.ReaskReasked)}); got != 3 {
					t.Errorf("%v rounds are counted asked for again, want 3", got)
				}
			}}.run(t, burst)
			if said(got, contract.TriggerEventRecovery, outageFirst, tc.ends-1) {
				t.Errorf("the alert was ended by a round without the week before it is compared with:\n%s", strings.Join(got, "\n"))
			}
			if !said(got, contract.TriggerEventRecovery, tc.ends, tc.ends) {
				t.Errorf("the alert did not end at Slot %d, the first with the week before:\n%s", tc.ends, strings.Join(got, "\n"))
			}
			if said(got, contract.TriggerEventAbnormal, outageFirst, end) {
				t.Errorf("the comparison alerted on a round it has nothing to compare with:\n%s", strings.Join(got, "\n"))
			}
			if threshold, want := of(got, "1001"), of(whole, "1001"); !slices.Equal(threshold, want) || len(want) < 3 {
				t.Errorf("the threshold said:\n%s\nwant what it says without an outage:\n%s", strings.Join(threshold, "\n"), strings.Join(want, "\n"))
			}
			together := slices.ContainsFunc(queries, func(query outageQuery) bool { return history(query) && query.first != query.last })
			if together != tc.asked {
				t.Errorf("the lost rounds' week before was asked for: %t, want %t; queries %+v", together, tc.asked, queries)
			}
		})
	}
}
