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
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// while is whether the newest round a storage was asked for is one of the Slots
// first to last, at each query: a round asked for again then is among them.
func while(first, last int64) func(outageQuery) bool {
	var mu sync.Mutex
	newest := int64(-1)
	return func(query outageQuery) bool {
		mu.Lock()
		defer mu.Unlock()
		newest = max(newest, query.last)
		return newest >= first && newest <= last
	}
}

// partIn is a storage that answers in part while the rounds are those from
// first to last, and whole before and after.
func partIn(first, last int64, part partOfAnswer) func(outageQuery) partOfAnswer {
	then := while(first, last)
	return func(query outageQuery) partOfAnswer {
		if !then(query) {
			return nil
		}
		return part
	}
}

// without is an answer that has nothing of the hosts named.
func without(hosts ...string) partOfAnswer {
	return func(host string, _ int64, value float64) (float64, bool) { return value, !slices.Contains(hosts, host) }
}

// saidOf is the Slots of the events said of kind for strategy and host.
func saidOf(t *testing.T, said []string, strategy int, kind, host string) []int64 {
	t.Helper()
	var slots []int64
	for _, event := range said {
		var slot int64
		var of int
		var what string
		if _, err := fmt.Sscanf(event, "slot %d strategy %d %s ", &slot, &of, &what); err != nil {
			t.Fatalf("%q: %v", event, err)
		}
		if of == strategy && what == kind && strings.Contains(event, `"`+host+`"`) {
			slots = append(slots, slot)
		}
	}
	slices.Sort(slots)
	return slots
}

// alertsOf is what the events said tell of the alerts: a series that has none
// is told so again by each process that takes the Query Group over, in the
// first round it judges, and those are left out.
func alertsOf(t *testing.T, said []string) []string {
	t.Helper()
	type alert struct {
		strategy int
		host     string
	}
	bySlot := map[alert]map[int64]string{}
	for _, event := range said {
		var slot int64
		var of int
		if _, err := fmt.Sscanf(event, "slot %d strategy %d ", &slot, &of); err != nil {
			t.Fatalf("%q: %v", event, err)
		}
		for _, host := range []string{"steady", "burst"} {
			if strings.Contains(event, `"`+host+`"`) {
				key := alert{of, host}
				if bySlot[key] == nil {
					bySlot[key] = map[int64]string{}
				}
				if other, twice := bySlot[key][slot]; twice {
					t.Errorf("two events of one series in one round:\n%s\n%s", other, event)
				}
				bySlot[key][slot] = event
			}
		}
	}
	var told []string
	for _, events := range bySlot {
		open := false
		for _, slot := range slices.Sorted(maps.Keys(events)) {
			event, abnormal := events[slot], strings.Contains(events[slot], " "+string(contract.TriggerEventAbnormal)+" level ")
			if abnormal || open {
				told = append(told, event)
			}
			open = abnormal
		}
	}
	slices.Sort(told)
	return told
}

// The rounds a storage answers in part are judged on what came: a series over
// the threshold there alerts in its own minute. What one of them lacks is asked
// for again by the round after it, and once more by the one after that where
// it lacks some still - but for a process that does not know yet whether alerts
// can be written, which tries a round again to have the one before it answered
// whole. The alerts are those of the same run
// with every answer whole, begun and ended in the same rounds, each told once -
// on one worker, across a move and across a restart.
func TestAnAnswerInPartIsJudgedOnWhatCame(t *testing.T) {
	const end = int64(14)
	burst := func(slot int64) float64 {
		if slot >= 4 && slot <= 12 {
			return aboveThreshold
		}
		return belowThreshold
	}
	want, _ := outageRun{end: end, recovers: true}.run(t, burst)
	if want = alertsOf(t, want); len(saidOf(t, want, 1001, string(contract.TriggerEventAbnormal), "burst")) != 9 {
		t.Fatalf("with whole answers the events are:\n%s\nwant strategy 1001 to alert at the Slots 4 to 12", strings.Join(want, "\n"))
	}
	for name, test := range map[string]struct {
		first, last int64
		part        partOfAnswer
	}{
		"five rounds, nothing of the other host":      {4, 8, without("steady")},
		"one round, nothing of the host that burst":   {5, 5, without("burst")},
		"its first round, nothing of it":              {4, 4, without("burst")},
		"one round, nothing at all":                   {5, 5, without("steady", "burst")},
		"two rounds, nothing of the host that burst":  {5, 6, without("burst")},
		"its first two rounds, nothing of it":         {4, 5, without("burst")},
		"for good, nothing of the host that is quiet": {3, end, without("steady")},
	} {
		for where, run := range map[string]outageRun{"on one worker": {}, "moved": {movedAt: 6}, "restarted": {restartedAt: 6}} {
			t.Run(name+"/"+where, func(t *testing.T) {
				run.end, run.recovers, run.part = end, true, partIn(test.first, test.last, test.part)
				got, queries := run.run(t, burst)
				if got = alertsOf(t, got); !reflect.DeepEqual(got, want) {
					t.Errorf("the alerts:\n%s\nwant those with whole answers:\n%s\nqueries %+v", strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
				}
				if where != "on one worker" {
					return
				}
				asked := map[int64]int{}
				for _, query := range queries {
					for slot := query.first; slot <= query.last; slot++ {
						asked[slot]++
					}
				}
				for slot := int64(1); slot < end; slot++ {
					times := 1
					switch {
					case slot >= test.first && slot < test.last && slot < end-1:
						times = 3
					case slot >= test.first && slot <= test.last:
						times = 2
					}
					if asked[slot] != times {
						t.Errorf("Slot %d was asked for %d times, want %d; queries %+v", slot, asked[slot], times, queries)
					}
				}
			})
		}
	}
}

// Four points of eight over the threshold alert, and there are four, one or two
// of them left out of the answers of their own rounds: the alert is that of
// whole answers, which read the two rounds before once more.
func TestAPointLeftOutOfItsRoundStillCounts(t *testing.T) {
	const end = int64(12)
	burst := abnormalAt(4, 5, 6, 7)
	want, _ := outageRun{end: end, recovers: true}.run(t, burst)
	if said := saidOf(t, want, 1003, string(contract.TriggerEventAbnormal), "burst"); !reflect.DeepEqual(said, []int64{7}) {
		t.Fatalf("with whole answers strategy 1003 alerts at the Slots %v, want 7: the case tests nothing", said)
	}
	for _, left := range [][2]int64{{5, 5}, {6, 6}, {7, 7}, {4, 5}, {5, 6}, {6, 7}} {
		got, queries := outageRun{end: end, recovers: true, part: partIn(left[0], left[1], without("burst"))}.run(t, burst)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("with the Slots %v answered without the host the events are:\n%s\nwant:\n%s\nqueries %+v", left, strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
		}
	}
}

// Five points of five over the threshold alert, and the host is over it in
// every round: left out of the answers of one round, or of two in a row, its
// alert does not end, whichever window ends it. A round left out for good
// would read as one it was quiet in.
func TestAnAlertDoesNotEndForTheRoundsItsSeriesIsLeftOutOf(t *testing.T) {
	const end = int64(16)
	above := func(int64) float64 { return aboveThreshold }
	for _, recovery := range []int{1, 5} {
		edit := func(id int64, strategy map[string]any) {
			if id != 1003 {
				return
			}
			for _, detect := range strategy["detects"].([]any) {
				detect.(map[string]any)["trigger_config"] = map[string]any{"count": 5, "check_window": 5}
				detect.(map[string]any)["recovery_config"] = map[string]any{"check_window": recovery}
			}
		}
		for name, part := range map[string]func(outageQuery) partOfAnswer{
			"one round": partIn(7, 7, without("burst")), "two rounds": partIn(7, 8, without("burst")),
			"two rounds with nothing at all": partIn(7, 8, without("steady", "burst")),
		} {
			t.Run(fmt.Sprintf("%s, recovery window %d", name, recovery), func(t *testing.T) {
				got, queries := outageRun{end: end, recovers: true, edit: edit, part: part}.run(t, above)
				alerted := saidOf(t, got, 1003, string(contract.TriggerEventAbnormal), "burst")
				if len(alerted) == 0 || alerted[0] > 6 {
					t.Fatalf("strategy 1003 alerts at the Slots %v, want from before Slot 7 on: the case tests nothing", alerted)
				}
				// A process says RECOVERY of a series with no alert in its first
				// rounds: those before the alert are none of its own.
				for _, slot := range saidOf(t, got, 1003, string(contract.TriggerEventRecovery), "burst") {
					if slot > alerted[0] {
						t.Errorf("the alert ended at Slot %d, the host over the threshold throughout; queries %+v", slot, queries)
					}
				}
			})
		}
	}
}

// The storage answers nothing for some rounds and then in part, as the rounds
// lost are asked for too: they are judged on what came of them, before the
// State of a series that came is past them. So they are when one round among
// those in part is not answered. The alerts of a series that came are those of
// a run with every answer whole.
func TestRoundsNotAnsweredBeforeAnAnswerInPart(t *testing.T) {
	const end = int64(14)
	for burstOf, burst := range map[string]func(int64) float64{
		"over in the lost rounds only": abnormalAt(2, 3),
		"over from the lost rounds on": func(slot int64) float64 {
			if slot >= 2 {
				return aboveThreshold
			}
			return belowThreshold
		},
	} {
		want, _ := outageRun{end: end}.run(t, burst)
		for name, lost := range map[string]func() outageRun{
			"two not answered, then three in part": func() outageRun {
				return outageRun{last: 3, part: partIn(4, 6, without("steady"))}
			},
			"one of five in part not answered": func() outageRun {
				return outageRun{part: partIn(2, 6, without("steady")), unanswered: while(3, 3)}
			},
		} {
			for where, places := range map[string]outageRun{"on one worker": {}, "moved": {movedAt: 5}, "restarted": {restartedAt: 5}} {
				t.Run(burstOf+"/"+name+"/"+where, func(t *testing.T) {
					run := lost()
					run.end, run.movedAt, run.restartedAt = end, places.movedAt, places.restartedAt
					got, queries := run.run(t, burst)
					if !reflect.DeepEqual(got, want) {
						missing, twice := eventsMissing(want, got)
						t.Errorf("%d events missing, %d written twice; missing:\n%s\nqueries %+v", len(missing), twice, strings.Join(missing, "\n"), queries)
					}
				})
			}
		}
	}
}

// The output is away while the storage answers some of the rounds in part: the
// host that burst came in each, and once both are over its alerts are those of
// a run without either, each once - on one worker, across a move and across a
// restart.
func TestAnAnswerInPartWhileTheOutputIsAway(t *testing.T) {
	const back, end = int64(9), int64(18)
	burst := func(slot int64) float64 {
		if slot >= outageFirst {
			return aboveThreshold
		}
		return belowThreshold
	}
	want, _ := outageRun{end: end}.run(t, burst)
	for where, run := range map[string]outageRun{"on one worker": {}, "moved": {movedAt: 5}, "restarted": {restartedAt: 5}} {
		t.Run(where, func(t *testing.T) {
			asked := newSinkAsked()
			run.last, run.back, run.end, run.asked = 1, back, end, asked.note
			run.away = &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}
			run.part = partIn(4, 6, without("steady"))
			got, queries := run.run(t, burst)
			if len(asked.tries) == 0 {
				t.Fatal("no batch was refused: the case tests nothing")
			}
			if !reflect.DeepEqual(got, want) {
				missing, twice := eventsMissing(want, got)
				t.Errorf("%d events missing, %d written twice; missing:\n%s\nqueries %+v", len(missing), twice, strings.Join(missing, "\n"), queries)
			}
		})
	}
}

// The output away, one read of the missed rounds is answered without the host
// that burst, and the ones after it whole: that read does not have the rounds
// taken for judged, and the attempt after asks for them again. The alert of
// 1004, which compares with the week before, is of one of those rounds alone.
func TestAMissedReadAnsweredInPartWhileTheOutputIsAway(t *testing.T) {
	const away, back, end = int64(2), int64(9), int64(16)
	burst := func(slot int64) float64 {
		if slot >= away {
			return aboveThreshold
		}
		return belowThreshold
	}
	for _, only := range []int64{3, 5} {
		weekBack := func(slot int64) float64 {
			if slot == only {
				return 1
			}
			return 10 * aboveThreshold
		}
		want, _ := outageRun{end: end, weekBack: weekBack}.run(t, burst)
		for _, at := range []int{1, 3, 5} {
			t.Run(fmt.Sprintf("alert at Slot %d, missed read %d", only, at), func(t *testing.T) {
				asked, reads := newSinkAsked(), 0
				got, _ := outageRun{last: 1, end: end, weekBack: weekBack, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, back: back, asked: asked.note,
					part: func(query outageQuery) partOfAnswer {
						if query.first == query.last || query.first < 0 {
							return nil
						}
						if reads++; reads != at {
							return nil
						}
						return without("burst")
					}}.run(t, burst)
				if reads < at {
					t.Fatalf("%d reads of missed rounds: the case tests nothing", reads)
				}
				if missing, twice := eventsMissing(want, got); len(missing) != 0 || twice != 0 {
					t.Errorf("%d events missing, %d written twice; missing:\n%s", len(missing), twice, strings.Join(missing, "\n"))
				}
			})
		}
	}
}

// A strategy the platform compares its sums twice for is not judged on a part:
// its alert comes with the whole answer, once, and the other strategies of the
// group are judged in time as ever.
func TestAStrategyThatWantsWholeAnswersWaitsForThem(t *testing.T) {
	const end = int64(12)
	burst := abnormalAt(4, 5, 6)
	want, _ := outageRun{end: end, recovers: true}.run(t, burst)
	listed := func(id int64, strategy map[string]any) {
		if id == 1001 {
			strategy["double_check_sum"] = true
		}
	}
	for _, last := range []int64{5, 6} {
		got, _ := outageRun{end: end, recovers: true, edit: listed, part: partIn(5, last, without("steady"))}.run(t, burst)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("answered in part from Slot 5 to %d, the events:\n%s\nwant those with whole answers:\n%s", last, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	got, _ := outageRun{end: end, recovers: true, edit: listed, part: partIn(3, end, without("steady"))}.run(t, burst)
	if said := saidOf(t, got, 1001, string(contract.TriggerEventAbnormal), "burst"); len(said) != 0 {
		t.Errorf("strategy 1001 alerts at the Slots %v on answers in part, want none", said)
	}
}

// Groups that did not come are not told to have no data, for as long as the
// storage answers in part.
func TestNoDataWaitsForAWholeAnswer(t *testing.T) {
	const end = int64(22)
	got, _ := outageRun{end: end, recovers: true, part: partIn(4, 17, without("steady")), edit: func(id int64, strategy map[string]any) {
		if id == 1001 {
			strategy["items"].([]any)[0].(map[string]any)["no_data_config"] =
				map[string]any{"is_enabled": true, "continuous": 2, "level": noDataConfiguredLevelID, "agg_dimension": []any{"host"}}
		}
	}}.run(t, abnormalAt())
	if said := strings.Join(got, "\n"); strings.Contains(said, " "+string(contract.TriggerEventAbnormal)+" ") {
		t.Errorf("the events, of hosts none of which went silent:\n%s\nwant no alert", said)
	}
}

// A history answered in part takes only the comparison with it: the threshold
// of the same Query Group is judged in its own round.
func TestAHistoryAnsweredInPartLeavesTheThresholdJudged(t *testing.T) {
	const end = int64(12)
	burst := abnormalAt(4, 5, 6)
	// Not zero: a week before of zero is nothing to compare with.
	weekBack := func(int64) float64 { return 1 }
	want, _ := outageRun{end: end, recovers: true, weekBack: weekBack}.run(t, burst)
	got, _ := outageRun{end: end, recovers: true, weekBack: weekBack, part: func(query outageQuery) partOfAnswer {
		if query.first == query.last && query.first < -weekOfSlots/2 && query.first+weekOfSlots >= 4 && query.first+weekOfSlots <= 6 {
			return without("steady")
		}
		return nil
	}}.run(t, burst)
	of := func(said []string, strategies ...string) []string {
		return slices.DeleteFunc(slices.Clone(said), func(event string) bool {
			return !slices.ContainsFunc(strategies, func(id string) bool { return strings.Contains(event, "strategy "+id+" ") })
		})
	}
	if len(of(want, "1001", "1003")) == 0 || !reflect.DeepEqual(of(got, "1001", "1003"), of(want, "1001", "1003")) {
		t.Errorf("the threshold strategies' events:\n%s\nwant those with a whole history:\n%s", strings.Join(of(got, "1001", "1003"), "\n"), strings.Join(of(want, "1001", "1003"), "\n"))
	}
}
