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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// brokerAwayError is a write no broker acknowledged, as the Kafka sink's error
// says it: retried.
type brokerAwayError struct{ retryablePhaseTwoEventError }

func (*brokerAwayError) OutputFailureKind() string { return observability.OutputFailureAckUnknown }

// brokerTooOldError is a batch refused for the brokers' version, as the Kafka
// sink's error says it: for good.
type brokerTooOldError struct{}

func (*brokerTooOldError) Error() string {
	return "the brokers accept no Produce version that carries headers"
}

func (*brokerTooOldError) OutputRejectionReason() string { return contract.ReasonOutputClientRejected }

func (*brokerTooOldError) OutputFailureKind() string { return observability.OutputFailureBrokerTooOld }

// topicRefusedError is a batch the broker refused its account's right to the
// topic of, as the Kafka sink's error says it: another topic's are written.
type topicRefusedError struct{ retryablePhaseTwoEventError }

func (*topicRefusedError) OutputFailureKind() string { return observability.OutputFailureBrokerRefused }

// slotBatch is a Slot's batch of one strategy.
type slotBatch struct {
	slot     int64
	strategy string
}

// sinkAsked is what the sink was asked to write: of each batch refused last
// time it was tried, how many of its events are messages, and how often it was
// tried.
type sinkAsked struct {
	refused map[slotBatch]int64
	tries   map[slotBatch]int
}

func newSinkAsked() *sinkAsked {
	return &sinkAsked{refused: map[slotBatch]int64{}, tries: map[slotBatch]int{}}
}

func (asked *sinkAsked) note(slot int64, events []contract.TriggerEventV1, written bool) {
	batch := slotBatch{slot: slot, strategy: events[0].PlanRef.StrategyID}
	if delete(asked.refused, batch); written {
		return
	}
	for _, event := range events {
		if contract.EventHasMessage(event.WireFormat, event.EventKind) {
			asked.refused[batch]++
		}
	}
	asked.tries[batch]++
}

// neverWritten is the events of the batches refused to the last.
func (asked *sinkAsked) neverWritten() int64 {
	total := int64(0)
	for _, events := range asked.refused {
		total += events
	}
	return total
}

// roundsNotJudgedAgain is how many missed rounds the worker counts as never
// judged, whatever the reason.
func roundsNotJudgedAgain(t *testing.T, holder *workerOfTwo) int {
	t.Helper()
	rounds := 0.0
	for _, outcome := range execution.ReaskOutcomes {
		if outcome != execution.ReaskReasked {
			rounds += counterValue(t, holder.recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)})
		}
	}
	return int(rounds)
}

// withoutSlots is the events said that are of none of the Slots.
func withoutSlots(said []string, slots map[int64]int) []string {
	return slices.DeleteFunc(slices.Clone(said), func(event string) bool {
		for slot := range slots {
			if strings.HasPrefix(event, fmt.Sprintf("slot %d ", slot)) {
				return true
			}
		}
		return false
	})
}

// withoutCounts is the events said up to how many points each level counted.
func withoutCounts(said []string) []string {
	cut := make([]string, 0, len(said))
	for _, event := range said {
		of, _, _ := strings.Cut(event, " levels ")
		cut = append(cut, of)
	}
	return cut
}

// Where the alerts decided while the output is away go. Back within the replay
// window, every one of them is written, once and as it would have been: the
// rounds waited. Away for longer, the rounds given up are judged again by the
// round that is written next, as those the query service did not answer are:
// every alert is still written, once and as it would have been. Away for more
// rounds than are judged again, those before the last of them lose theirs, and
// each such round is counted: an alert still true is sent when the output is back, and one that
// began and ended among them is not.
// A refusal for the brokers' version is never waited for: each round's are
// lost at once, until the brokers are upgraded, with a round that completes:
// none is missed.
func TestAlertsDecidedWhileTheOutputIsAway(t *testing.T) {
	const away, end = int64(2), int64(22)
	// The alert of Slot 2 ends with it; the one of Slot 4 lasts to the end.
	burst := func(slot int64) float64 {
		if slot == away || slot >= 4 {
			return aboveThreshold
		}
		return belowThreshold
	}
	want, _ := outageRun{end: end}.run(t, burst)
	for name, tc := range map[string]struct {
		back int64
		err  error
		// lost is the Slots whose events are never written, by how many: the
		// alert of 1001 at each Slot over the threshold, and of 1003 from Slot 5.
		lost map[int64]int
		// notJudged is how many rounds were given up and not judged again,
		// those with nothing to write among them: Slot 3 is one.
		notJudged int
	}{
		"back within the replay window": {back: 4, err: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}},
		"back after it":                 {back: 9, err: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}},
		// The round that waits then is Slot 14, and the window of 1003 has it
		// ask for the eight before it: from Slot 6 on.
		"back after more rounds than are judged again": {back: 16, err: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}},
			lost: map[int64]int{2: 1, 4: 1, 5: 2}, notJudged: 4},
		"brokers upgraded": {back: 6, err: &brokerTooOldError{},
			lost: map[int64]int{2: 1, 4: 1, 5: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			asked := newSinkAsked()
			var after []fleet.OutputUnwrittenFacts
			notJudged := 0
			got, queries := outageRun{last: 1, end: end, away: tc.err, back: tc.back, asked: asked.note, ended: func(holder *workerOfTwo) {
				after, notJudged = holder.bundle.fleetTracker.OutputUnwritten(), roundsNotJudgedAgain(t, holder)
				for group := range holder.holds() {
					t.Logf("endings of %s: %v", group, holder.slotEndings(group))
				}
			}}.run(t, burst)
			if len(asked.tries) == 0 {
				t.Fatal("no batch was refused: the case tests nothing")
			}
			t.Logf("refused by Slot %v; never written %v; %d rounds not judged again", asked.tries, asked.refused, notJudged)
			// Away since a Slot before, a round is tried at once and every
			// half a minute after: no more often is it asked for with the
			// missed ones, one query of more than one Slot each time.
			again := 0
			for _, query := range queries {
				if query.first != query.last {
					again++
				}
			}
			if most := 3 * int(tc.back-away+1); again > most {
				t.Errorf("%d queries for missed rounds in %d minutes, want %d at most", again, tc.back-away+1, most)
			}
			events := 0
			for _, of := range tc.lost {
				events += of
			}
			if never := asked.neverWritten(); never != int64(events) || notJudged != tc.notJudged {
				t.Errorf("the sink was left without %d events and %d rounds are counted not judged again, want %d and %d", never, notJudged, events, tc.notJudged)
			}
			if len(after) != 0 {
				t.Errorf("unwritten = %+v after the output is back, want none", after)
			}
			// What is written is what is without an outage, less those Slots.
			// The points of those Slots are in no later round's count, so there
			// an event is compared by what it is of, not by how many it counted.
			want, missing := want, map[int64]int{}
			if events > 0 {
				got, want = withoutCounts(got), withoutCounts(want)
			}
			for _, event := range want {
				if !slices.Contains(got, event) {
					var slot int64
					if _, err := fmt.Sscanf(event, "slot %d ", &slot); err != nil {
						t.Fatal(err)
					}
					missing[slot]++
				}
			}
			t.Logf("Slots without their events: %v", missing)
			if remaining := withoutSlots(want, missing); !reflect.DeepEqual(got, remaining) {
				t.Fatalf("the events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(remaining, "\n"))
			}
			if len(missing)+len(tc.lost) != 0 && !reflect.DeepEqual(missing, tc.lost) {
				t.Errorf("Slots without their events %v, want %v", missing, tc.lost)
			}
		})
	}
}

// The Query Group moved, or its worker restarted, in the second round of an
// outage: the rounds due before the worker took over are not given up for
// their distance, so the first of them is tried until the outage is over and
// is completed then. The ones it kept waiting are too far behind and are given
// up without an attempt of their own, for the outage all the same: they are
// judged by the round after them, and every alert is written, once.
func TestTheRoundsHeldBehindOneThatOutlastsAnOutageAreJudged(t *testing.T) {
	const last, back, end = int64(8), int64(9), int64(18)
	burst := func(slot int64) float64 {
		if slot >= outageFirst {
			return aboveThreshold
		}
		return belowThreshold
	}
	want, _ := outageRun{end: end}.run(t, burst)
	for name, outage := range map[string]outageRun{
		"the output away":        {last: 1, back: back, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}},
		"the query service down": {last: last},
	} {
		for how, run := range map[string]outageRun{"moved": {movedAt: 3}, "restarted": {restartedAt: 3}} {
			t.Run(name+"/"+how, func(t *testing.T) {
				asked := newSinkAsked()
				run.last, run.back, run.away, run.end = outage.last, outage.back, outage.away, end
				if run.away != nil {
					run.asked = asked.note
				}
				skipped := 0
				run.ended = func(holder *workerOfTwo) {
					for group := range holder.holds() {
						endings := holder.slotEndings(group)
						for _, ending := range endings {
							if strings.Contains(ending, string(execution.CompletionGapSkipped)) {
								skipped++
							}
						}
						t.Logf("endings of %s: %v", group, endings)
					}
				}
				got, _ := run.run(t, burst)
				if skipped == 0 || run.away != nil && len(asked.tries) == 0 {
					t.Fatalf("%d rounds given up, %d batches refused: the case tests nothing", skipped, len(asked.tries))
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("the events:\n%s\nwant those without an outage:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			})
		}
	}
}

// One strategy's topic refused to the account for good, the other's written:
// the rounds are given up as ever and none is asked for again, which would have
// the other judged late in every round for events that are not going to be
// written. Nor does it wait where rounds are missed: the first refusal a write
// not acknowledged, that round is asked for again, and what is refused of it
// holds no round back. The other strategy is judged at every Slot, once, and
// the first is what the replica says it cannot write.
func TestOneTopicRefusedHoldsNoOtherStrategyBack(t *testing.T) {
	const refusedFrom, end = int64(2), int64(20)
	burst := func(slot int64) float64 {
		if slot >= refusedFrom {
			return aboveThreshold
		}
		return belowThreshold
	}
	all, _ := outageRun{end: end}.run(t, burst)
	for name, unacknowledged := range map[string]bool{"refused throughout": false, "not acknowledged once, then refused": true} {
		t.Run(name, func(t *testing.T) {
			asked, givenUp := newSinkAsked(), 0.0
			var after []fleet.OutputUnwrittenFacts
			// back: the last Slot waits, its events refused.
			got, queries := outageRun{last: refusedFrom - 1, end: end, back: end + 1, refuse: func(slot int64, events []contract.TriggerEventV1) error {
				refused := events[0].PlanRef.StrategyID == "1001"
				first := refused && len(asked.tries) == 0
				if asked.note(slot, events, !refused); first && unacknowledged {
					return &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}
				} else if refused {
					return &topicRefusedError{retryablePhaseTwoEventError{errOutageSink}}
				}
				return nil
			}, ended: func(holder *workerOfTwo) {
				after = holder.bundle.fleetTracker.OutputUnwritten()
				for group := range holder.holds() {
					t.Logf("endings of %s: %v", group, holder.slotEndings(group))
				}
				givenUp = counterValue(t, holder.recorder, "alarmd_replay_expired_total", map[string]string{"reason": string(scheduler.ReplayExpiredByDistance)})
			}}.run(t, burst)
			again := 0
			for _, query := range queries {
				if query.first != query.last {
					again++
				}
			}
			if (again > 0) != unacknowledged {
				t.Errorf("%d queries for missed rounds, want some: %t", again, unacknowledged)
			}
			t.Logf("refused by Slot %v; never written %v; %v given up", asked.tries, asked.refused, givenUp)
			if asked.neverWritten() == 0 || givenUp == 0 {
				t.Errorf("%d events never written, %v rounds given up, want some of each", asked.neverWritten(), givenUp)
			}
			if len(after) != 1 || after[0].Cause != observability.OutputFailureBrokerRefused || !reflect.DeepEqual(after[0].Strategies, []fleet.StrategyRef{{StrategyID: "1001", BusinessID: "2"}}) {
				t.Errorf("unwritten = %+v, want strategy 1001's under %s", after, observability.OutputFailureBrokerRefused)
			}
			// The rounds wait out the replay window of three, so the last of
			// them may not have come: up to the last one written none is short,
			// and that one is no further behind than the window.
			last := int64(0)
			for _, event := range got {
				var slot int64
				if _, err := fmt.Sscanf(event, "slot %d ", &slot); err != nil {
					t.Fatal(err)
				}
				last = max(last, slot)
			}
			want := slices.DeleteFunc(slices.Clone(all), func(event string) bool {
				var slot int64
				_, err := fmt.Sscanf(event, "slot %d ", &slot)
				return err != nil || slot > last || slot >= refusedFrom && !strings.Contains(event, "strategy 1003 ")
			})
			if last < end-3 || !reflect.DeepEqual(got, want) {
				t.Fatalf("the events, up to Slot %d:\n%s\nwant, to Slot %d at least:\n%s", last, strings.Join(got, "\n"), end-3, strings.Join(want, "\n"))
			}
		})
	}
}

// A round the query service did not answer is judged in the round that is
// answered next, and again in each after it while its alerts cannot be written:
// the round it is judged in may be given up, and it is then asked for once more.
// However often it was, it is counted once: judged again, or not and with its
// alerts never written.
func TestAMissedRoundGivenUpAgainWithTheOutputAwayIsCountedOnce(t *testing.T) {
	const end = int64(20)
	for back, notJudged := range map[int64]int{5: 0, 9: 0, 16: 4} {
		t.Run(fmt.Sprintf("back at Slot %d", back), func(t *testing.T) {
			asked := newSinkAsked()
			var after []fleet.OutputUnwrittenFacts
			counted := 0
			outageRun{last: outageFirst, end: end, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, back: back, asked: asked.note,
				ended: func(holder *workerOfTwo) {
					after, counted = holder.bundle.fleetTracker.OutputUnwritten(), roundsNotJudgedAgain(t, holder)
				}}.run(t, func(slot int64) float64 {
				if slot == outageFirst || slot > outageFirst+1 {
					return aboveThreshold
				}
				return belowThreshold
			})
			missed, slots := 0, map[int64]bool{}
			for batch, tries := range asked.tries {
				if batch.slot == outageFirst {
					missed += tries
				}
			}
			for batch := range asked.refused {
				slots[batch.slot] = true
			}
			t.Logf("refused by Slot %v; never written %v; %d rounds not judged again", asked.tries, asked.refused, counted)
			if missed == 0 {
				t.Fatal("no alert of the missed round was refused: the case tests nothing")
			}
			// Of the rounds not judged, the one after the first has no alert.
			if counted != notJudged || len(slots) != max(notJudged-1, 0) {
				t.Errorf("%d rounds are counted not judged again and the events of Slots %v were never written, want %d rounds, all but one with events", counted, slots, notJudged)
			}
			if len(after) != 0 {
				t.Errorf("unwritten = %+v after the output is back, want none", after)
			}
		})
	}
}

// What the replica cannot write, and whether it needs brokers that carry the
// standard event, are in what it publishes: the page is read from there.
func TestAReplicaPublishesWhatItCannotWrite(t *testing.T) {
	at := time.Unix(10_000, 0)
	clock := &dueIndexClock{at: at}
	tracker := fleet.NewTracker(nil, "replica-1", clock.now)
	trace := observability.TraceFields{QueryGroupKey: "qg", EvaluationTime: 60, StrategyID: "41", BusinessID: "2"}
	tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentEvaluation,
		Stage: observability.StageEvaluationCompleted, OutputWireFormat: contract.WireFormatStandardRawEvent, Trace: trace})
	tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentOutput,
		Stage: observability.StageEventACKed, Err: errOutageSink, OutputFailureKind: observability.OutputFailureAckUnknown, OutputUnwritten: 2,
		OutputEventKinds: observability.OutputEventKindCounts{{Format: contract.WireFormatStandardRawEvent, EventKind: contract.TriggerEventAbnormal}: 2}, Trace: trace})
	publisher := fleetPublisher{tracker: tracker, replica: "replica-1", now: clock.now,
		owned: func() []execution.QueryGroupIdentity { return []execution.QueryGroupIdentity{"qg"} }}
	snapshot := publisher.snapshot(context.Background())
	if len(snapshot.OutputUnwritten) != 1 || snapshot.OutputUnwritten[0].Objects != 1 || !snapshot.PublishesStandard {
		t.Fatalf("snapshot: unwritten %+v, publishes standard %t; want the one object's, and yes", snapshot.OutputUnwritten, snapshot.PublishesStandard)
	}
}

// The output still away: the replica says why, since when and of which
// strategies, and stays ready with the reason beside it - not ready, no replica
// would hold a Query Group and none would write again.
func TestAReplicaWhoseAlertsCannotBeWrittenIsDegradedAndReady(t *testing.T) {
	const end = int64(16)
	asked := newSinkAsked()
	outageRun{last: 1, end: end, back: end + 1, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, asked: asked.note,
		ended: func(holder *workerOfTwo) {
			bundle := holder.bundle
			facts := bundle.fleetTracker.OutputUnwritten()
			if len(facts) != 1 || facts[0].Cause != "ack_unknown" || facts[0].Objects != 1 || facts[0].Text == "" {
				t.Fatalf("unwritten = %+v, want the one object under ack_unknown with the brokers' words", facts)
			}
			if want := []fleet.StrategyRef{{StrategyID: "1001", BusinessID: "2"}, {StrategyID: "1003", BusinessID: "2"}}; !reflect.DeepEqual(facts[0].Strategies, want) {
				t.Fatalf("strategies %+v, want %+v", facts[0].Strategies, want)
			}
			// Away since Slot 2, fourteen rounds of a minute ago.
			if seconds := counterValue(t, holder.recorder, "alarmd_output_unwritten_seconds", map[string]string{"cause": "ack_unknown"}); seconds < 13*60 || seconds > 15*60 {
				t.Fatalf("the metric says %v seconds, want about 14 minutes", seconds)
			}
			if bundle.askOutputAgain == nil {
				t.Fatal("nothing asks the output again for its brokers' version")
			}
			bundle.updateReadiness()
			health := bundle.dependencies.Health.HealthSnapshot()
			if !health.Ready || health.State != observability.HealthDegraded || !slices.Contains(health.Reasons, phaseTwoOutputSinkReason) {
				t.Fatalf("health = %+v, want ready and degraded for %s", health, phaseTwoOutputSinkReason)
			}
		}}.run(t, func(slot int64) float64 {
		if slot >= 2 {
			return aboveThreshold
		}
		return belowThreshold
	})
}

// The readiness reason names what is to be looked at: the brokers' version, the
// Redis the compatible event needs, or Kafka, and nothing in particular when
// the failure said nothing.
func TestTheReasonAlertsAreNotWrittenFor(t *testing.T) {
	want := map[string]string{
		"ack_unknown":    "KAFKA_UNAVAILABLE",
		"broker_refused": "KAFKA_UNAVAILABLE",
		"broker_too_old": "OUTPUT_CLIENT_REJECTED",
		"snapshot_store": "REDIS_UNAVAILABLE",
		"sink_not_open":  "KAFKA_UNAVAILABLE",
		"unknown":        "OUTPUT_ACK_UNKNOWN",
	}
	got := map[string]string{}
	for _, cause := range fleet.OutputUnwrittenCauses {
		got[cause] = string(unwrittenReason(cause))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reasons = %v, want %v", got, want)
	}
}

// The output away for longer than the replay window, and some of the reads of
// the rounds given up are not answered. The alert of 1004, which compares with
// the week before, is of one of those rounds alone; 1001 has one to write in
// every round, so each round after it is tried again and again. A round is not
// judged past the missed ones for one read not answered: 1004 has nothing to
// write in the round itself, waits for nothing, and would be past them. Both
// attempts of a round and it is: a read that is never answered is not to hold up
// the alerts there are now. What is lost then is counted, as rounds not judged.
func TestAMissedReadNotAnsweredWhileTheOutputIsAway(t *testing.T) {
	const away, back, end = int64(2), int64(9), int64(16)
	burst := func(slot int64) float64 {
		if slot >= away {
			return aboveThreshold
		}
		return belowThreshold
	}
	type unanswered struct {
		name   string
		read   func(read int, last int64) bool
		misses bool
	}
	reads := []unanswered{{name: "every read answered", read: func(int, int64) bool { return false }}}
	for _, one := range []int{1, 2, 3, 5} {
		reads = append(reads, unanswered{name: fmt.Sprintf("read %d", one), read: func(read int, _ int64) bool { return read == one }})
	}
	reads = append(reads,
		unanswered{name: "every other read", read: func(read int, _ int64) bool { return read%2 == 1 }},
		unanswered{name: "the last of one round and the first of the next", read: func(read int, _ int64) bool { return read == 2 || read == 3 }},
		unanswered{name: "both of a round", read: func(_ int, last int64) bool { return last == 4 }, misses: true},
		unanswered{name: "no read", read: func(int, int64) bool { return true }, misses: true})
	for _, only := range []int64{2, 3, 5} {
		weekBack := func(slot int64) float64 {
			if slot == only {
				return 1
			}
			return 10 * aboveThreshold
		}
		all, _ := outageRun{end: end, weekBack: weekBack}.run(t, burst)
		for _, tc := range reads {
			t.Run(fmt.Sprintf("alert at Slot %d, %s", only, tc.name), func(t *testing.T) {
				asked, read := newSinkAsked(), 0
				outcomes := map[execution.ReaskOutcome]int{}
				got, _ := outageRun{last: 1, end: end, weekBack: weekBack, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, back: back, asked: asked.note,
					unanswered: func(query outageQuery) bool {
						if query.first == query.last || query.first < 0 {
							return false
						}
						read++
						return tc.read(read, query.last)
					},
					ended: func(holder *workerOfTwo) {
						for _, outcome := range execution.ReaskOutcomes {
							if rounds := counterValue(t, holder.recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)}); rounds > 0 {
								outcomes[outcome] = int(rounds)
							}
						}
					}}.run(t, burst)
				want, missing := withoutCounts(all), map[int64]int{}
				got = withoutCounts(got)
				for index, event := range got {
					if index > 0 && got[index-1] == event {
						t.Errorf("written twice: %s", event)
					}
				}
				for _, event := range want {
					if !slices.Contains(got, event) {
						missing[slotOfEvent(t, event)]++
					}
				}
				given := 0
				for outcome, rounds := range outcomes {
					if outcome != execution.ReaskReasked {
						given += rounds
					}
				}
				t.Logf("%d reads; Slots without some of their events %v; missed rounds %v", read, missing, outcomes)
				if read < 3 {
					t.Fatalf("%d reads of more than one missed round: the case tests nothing", read)
				}
				if !tc.misses && (len(missing) != 0 || given != 0 || outcomes[execution.ReaskReasked] == 0) {
					t.Errorf("Slots without some of their events %v and missed rounds %v, want every event written and every round judged", missing, outcomes)
				}
				if len(missing) > given {
					t.Errorf("Slots %v are without some of their events, and %d missed rounds are counted not judged: %v", missing, given, outcomes)
				}
				if tc.misses && given == 0 {
					t.Error("no missed round is counted not judged, though the round was judged past them")
				}
				for slot := range missing {
					if slot >= back-1 {
						t.Errorf("the events of Slot %d are not all written, though the output is back by then", slot)
					}
				}
			})
		}
	}
}

// slotOfEvent is the Slot event is of, as saidEvents says it.
func slotOfEvent(t *testing.T, event string) int64 {
	t.Helper()
	var slot int64
	if _, err := fmt.Sscanf(event, "slot %d ", &slot); err != nil {
		t.Fatal(err)
	}
	return slot
}

// eventsMissing is the events of want that got has not, by what they are of,
// and how many got has more than once.
func eventsMissing(want, got []string) (missing []string, twice int) {
	want, got = withoutCounts(want), withoutCounts(got)
	for index, event := range got {
		if index > 0 && got[index-1] == event {
			twice++
		}
	}
	for _, event := range want {
		if !slices.Contains(got, event) {
			missing = append(missing, event)
		}
	}
	return missing, twice
}

// Review: the output away for longer than the replay window. The alert of 1004,
// which compares with the week before, is of one of the rounds given up alone;
// 1001 has one to write in every round, so each round after it is tried again
// and again. One of those attempts is not answered as it asks for the missed
// rounds, and the ones after it are.
func TestReviewAMissedReadNotAnsweredOnceWhileTheOutputIsAway(t *testing.T) {
	const away, back, end = int64(2), int64(9), int64(16)
	burst := func(slot int64) float64 {
		if slot >= away {
			return aboveThreshold
		}
		return belowThreshold
	}
	for _, only := range []int64{2, 3, 4, 5} {
		weekBack := func(slot int64) float64 {
			if slot == only {
				return 1
			}
			return 10 * aboveThreshold
		}
		want, _ := outageRun{end: end, weekBack: weekBack}.run(t, burst)
		for _, failsAt := range []int{0, 1, 3, 5} {
			t.Run(fmt.Sprintf("alert at Slot %d, missed read %d not answered", only, failsAt), func(t *testing.T) {
				asked, reads := newSinkAsked(), 0
				notJudged := 0
				got, _ := outageRun{last: 1, end: end, weekBack: weekBack, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, back: back, asked: asked.note,
					unanswered: func(query outageQuery) bool {
						if query.first == query.last || query.first < 0 {
							return false
						}
						reads++
						return reads == failsAt
					},
					ended: func(holder *workerOfTwo) { notJudged = roundsNotJudgedAgain(t, holder) }}.run(t, burst)
				missing, twice := eventsMissing(want, got)
				if len(missing) != 0 || twice != 0 {
					t.Errorf("SUMMARY only=%d fails=%d of %d reads: %d never written, %d rounds counted not judged again, %d twice:\n%s", only, failsAt, reads, len(missing), notJudged, twice, strings.Join(missing, "\n"))
				}
			})
		}
	}
}

// Review: the Query Group moved, or its worker restarted, at each minute of the
// time the output is away and of the ones after it. The new holder does not
// give up by distance the rounds due before it took over, so the first round
// not written is tried until the output is back, and the ones behind it are
// given up by distance without an attempt of their own.
func TestReviewAMoveOrARestartWhileTheOutputIsAway(t *testing.T) {
	const away, back, end = int64(2), int64(9), int64(18)
	burst := func(slot int64) float64 {
		if slot >= away {
			return aboveThreshold
		}
		return belowThreshold
	}
	want, _ := outageRun{end: end}.run(t, burst)
	for at := away + 1; at <= back+3; at++ {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("restarted %t at Slot %d", restart, at), func(t *testing.T) {
				asked := newSinkAsked()
				notJudged := 0
				run := outageRun{last: 1, end: end, away: &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}, back: back, asked: asked.note,
					ended: func(holder *workerOfTwo) { notJudged = roundsNotJudgedAgain(t, holder) }}
				if restart {
					run.restartedAt = at
				} else {
					run.movedAt = at
				}
				got, _ := run.run(t, burst)
				if len(asked.tries) == 0 {
					t.Fatal("no batch was refused: the case tests nothing")
				}
				missing, twice := eventsMissing(want, got)
				if len(missing) != 0 || twice != 0 {
					t.Errorf("SUMMARY restart=%t at=%d: %d never written, %d rounds counted not judged again, %d twice:\n%s", restart, at, len(missing), notJudged, twice, strings.Join(missing, "\n"))
				}
			})
		}
	}
}
