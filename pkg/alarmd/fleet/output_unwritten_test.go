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
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// unwrittenRounds drives a tracker through the observations a round of a Query
// Group makes, as the coordinator and the executor make them.
type unwrittenRounds struct {
	t       *testing.T
	at      *clock
	tracker *Tracker
}

func newUnwrittenRounds(t *testing.T) *unwrittenRounds {
	at := &clock{at: now}
	return &unwrittenRounds{t: t, at: at, tracker: newTracker(t, at)}
}

// write is one batch of a strategy: events anomalies of format, not written
// when kind says why. as shapes it into another than a Slot's own.
func (rounds *unwrittenRounds) write(queryGroup string, slot int64, strategy, format string, events int64, kind, text string,
	as ...func(*observability.Observation)) {
	observation := observability.Observation{Component: observability.ComponentOutput, Stage: observability.StageEventACKed,
		Result:           observability.ResultSuccess,
		OutputEventKinds: observability.OutputEventKindCounts{{Format: format, EventKind: contract.TriggerEventAbnormal}: events},
		OutputWrite:      &observability.OutputWriteFacts{Published: events},
		Trace:            observability.TraceFields{QueryGroupKey: queryGroup, EvaluationTime: slot, StrategyID: strategy, BusinessID: "2"}}
	if kind != "" {
		observation.Result, observation.ReasonCode, observation.Err = observability.ResultFailed, "OUTPUT_ACK_UNKNOWN", errors.New(text)
		observation.OutputFailureKind, observation.OutputUnwritten = kind, events
	}
	for _, shape := range as {
		shape(&observation)
	}
	rounds.tracker.Observe(context.Background(), observation)
}

// supplement makes a write one of a supplement: a late series', or a missed
// round's inside the attempt at the round it is judged in.
func supplement(observation *observability.Observation) {
	observation.Operation = observability.OperationSupplement
}

// evaluate is a strategy's evaluation line, which says the format its events
// are published as.
func (rounds *unwrittenRounds) evaluate(queryGroup string, slot int64, strategy, format string) {
	rounds.tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentEvaluation,
		Stage: observability.StageEvaluationCompleted, Result: observability.ResultSuccess, OutputWireFormat: format,
		Trace: observability.TraceFields{QueryGroupKey: queryGroup, EvaluationTime: slot, StrategyID: strategy, BusinessID: "2"}})
}

// complete is the Slot's Progress committed as kind.
func (rounds *unwrittenRounds) complete(queryGroup string, slot int64, kind string) {
	rounds.tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentProgress,
		Stage: observability.StageProgressCommitted, Result: observability.ResultSuccess, ProgressCompletionKind: kind,
		Trace: observability.TraceFields{QueryGroupKey: queryGroup, EvaluationTime: slot}})
}

// end is the attempt over.
func (rounds *unwrittenRounds) end(queryGroup string, slot int64) {
	rounds.tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentScheduler,
		Stage: observability.StageSlotCompleted, Result: observability.ResultSuccess, ExecuteOutcome: "success",
		Trace: observability.TraceFields{QueryGroupKey: queryGroup, EvaluationTime: slot}})
}

func (rounds *unwrittenRounds) want(when string, want ...OutputUnwrittenFacts) {
	rounds.t.Helper()
	got := rounds.tracker.OutputUnwritten()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		rounds.t.Fatalf("%s: unwritten = %+v\nwant %+v", when, got, want)
	}
}

// stands is the one failure there is, since when it is said to be.
func (rounds *unwrittenRounds) stands(when string, since time.Time) {
	rounds.t.Helper()
	if facts := rounds.tracker.OutputUnwritten(); len(facts) != 1 || !facts[0].Since.Equal(since) {
		rounds.t.Fatalf("%s: unwritten = %+v, want one cause since %s", when, facts, since)
	}
}

const (
	standardEvent   = contract.WireFormatStandardRawEvent
	compatibleEvent = contract.WireFormatPythonCompatible
	brokersGone     = "client has run out of available brokers"
)

// A round whose write fails is done again: the failure is of its first try, says
// what the latest was told, and is over once a try writes the events.
func TestAFailureLastsUntilItsRoundIsWritten(t *testing.T) {
	rounds, first := newUnwrittenRounds(t), now
	for try := 0; try < 3; try++ {
		text := fmt.Sprintf("%s, try %d", brokersGone, try+1)
		rounds.write("qg-1", 60, "41", standardEvent, 5, "ack_unknown", text)
		rounds.write("qg-1", 60, "42", standardEvent, 2, "ack_unknown", text)
		rounds.end("qg-1", 60)
		rounds.want(text, OutputUnwrittenFacts{Cause: "ack_unknown", Objects: 1, Since: first, LastAt: rounds.at.at, Text: text,
			Format: standardEvent, StrategiesTotal: 2, Strategies: []StrategyRef{{StrategyID: "41", BusinessID: "2"}, {StrategyID: "42", BusinessID: "2"}}})
		rounds.at.at = rounds.at.at.Add(time.Minute)
	}
	rounds.write("qg-1", 60, "41", standardEvent, 5, "", "")
	rounds.write("qg-1", 60, "42", standardEvent, 2, "", "")
	rounds.stands("the try under way", first)
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	rounds.want("written")
}

// A round over with its events not written ends no failure, whichever way it is
// over: given up on its own or in a range, or completed by the name of the
// refusal. The failure keeps its start over the rounds after, and ends with one
// written.
func TestARoundOverUnwrittenDoesNotEndTheFailure(t *testing.T) {
	over := map[string]func(rounds *unwrittenRounds, slot int64){
		"given up": func(rounds *unwrittenRounds, slot int64) {
			rounds.end("qg-1", slot)
			rounds.complete("qg-1", slot, "GAP_SKIPPED")
			rounds.end("qg-1", slot)
		},
		"given up past its recovery": func(rounds *unwrittenRounds, slot int64) {
			rounds.end("qg-1", slot)
			rounds.complete("qg-1", slot, "SNAPSHOT_UNAVAILABLE")
			rounds.end("qg-1", slot)
		},
		"given up in a range": func(rounds *unwrittenRounds, slot int64) {
			rounds.end("qg-1", slot)
			rounds.tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentScheduler,
				Stage: observability.StageExpiredRangeReturned, ExpiredRange: &observability.ExpiredRangeFacts{Kind: "GAP_SKIPPED",
					Result: "committed", FirstSlot: slot, LastSlot: slot, CommittedSlots: 1},
				Trace: observability.TraceFields{QueryGroupKey: "qg-1", EvaluationTime: slot}})
			rounds.end("qg-1", slot)
		},
		"completed by the refusal": func(rounds *unwrittenRounds, slot int64) {
			rounds.complete("qg-1", slot, "FULL_COMPLETED")
			rounds.end("qg-1", slot)
		},
	}
	for name, end := range over {
		t.Run(name, func(t *testing.T) {
			rounds, first := newUnwrittenRounds(t), now
			for round := int64(1); round <= 3; round++ {
				rounds.write("qg-1", 60*round, "41", standardEvent, 5, "broker_too_old", "no headers")
				end(rounds, 60*round)
				rounds.at.at = rounds.at.at.Add(time.Minute)
				// The broker takes another object's meanwhile: this one's failed.
				rounds.write("qg-2", 60*round, "51", standardEvent, 1, "", "")
				rounds.stands(fmt.Sprintf("round %d over", round), first)
			}
			rounds.write("qg-1", 240, "41", standardEvent, 1, "", "")
			rounds.complete("qg-1", 240, "FULL_COMPLETED")
			rounds.end("qg-1", 240)
			rounds.want("written")
		})
	}
}

// A supplement is no round of its object, and its events are alerts all the
// same: not written, they are a failure of the object's; written, the output is
// back.
func TestTheEventsOfASupplementAreAlerts(t *testing.T) {
	t.Run("not written, for an object without a round yet", func(t *testing.T) {
		rounds := newUnwrittenRounds(t)
		rounds.write("qg-1", 60, "41", standardEvent, 3, "ack_unknown", brokersGone, supplement)
		rounds.stands("its write failed", now)
	})
	t.Run("not written, and the round's own after it are", func(t *testing.T) {
		rounds := newUnwrittenRounds(t)
		rounds.write("qg-1", 60, "41", standardEvent, 3, "ack_unknown", brokersGone, supplement)
		rounds.write("qg-1", 120, "41", standardEvent, 1, "", "")
		rounds.complete("qg-1", 120, "FULL_COMPLETED")
		rounds.end("qg-1", 120)
		rounds.want("the output is back")
	})
	t.Run("not written, and the round has nothing to write", func(t *testing.T) {
		rounds := newUnwrittenRounds(t)
		rounds.write("qg-1", 60, "41", standardEvent, 3, "ack_unknown", brokersGone, supplement)
		rounds.complete("qg-1", 120, "FULL_COMPLETED")
		rounds.end("qg-1", 120)
		rounds.at.at = rounds.at.at.Add(time.Minute)
		rounds.stands("nobody's are written", now)
		rounds.write("qg-2", 120, "51", standardEvent, 1, "", "")
		rounds.want("another object's are")
	})
	// The attempt at the round ends there, however often it is made.
	t.Run("a missed round's, tried until they are written", func(t *testing.T) {
		rounds := newUnwrittenRounds(t)
		for try := 1; try <= 3; try++ {
			rounds.write("qg-1", 60, "41", standardEvent, 3, "ack_unknown", brokersGone, supplement)
			rounds.end("qg-1", 180)
			rounds.at.at = rounds.at.at.Add(time.Minute)
			rounds.stands(fmt.Sprintf("after try %d", try), now)
		}
		rounds.write("qg-1", 60, "41", standardEvent, 3, "", "", supplement)
		rounds.complete("qg-1", 180, "FULL_COMPLETED")
		rounds.end("qg-1", 180)
		rounds.want("written with the round")
	})
	t.Run("written, for another object", func(t *testing.T) {
		rounds := newUnwrittenRounds(t)
		rounds.write("qg-1", 60, "41", standardEvent, 1, "ack_unknown", brokersGone)
		rounds.complete("qg-1", 60, "FULL_COMPLETED")
		rounds.end("qg-1", 60)
		rounds.complete("qg-1", 120, "FULL_COMPLETED")
		rounds.end("qg-1", 120)
		rounds.at.at = rounds.at.at.Add(time.Minute)
		rounds.write("qg-2", 60, "51", standardEvent, 1, "", "", supplement)
		rounds.want("the output is back")
	})
}

// An attempt that ended before it completed its Slot does not end the failure,
// written though one strategy's events were: another's may not have been
// reached. Nor does the next one take that write, or that failure, for its own.
func TestAnAttemptThatDoesNotCompleteItsSlotEndsNoFailure(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 5, "ack_unknown", brokersGone)
	rounds.end("qg-1", 60)
	rounds.end("qg-1", 60)
	rounds.stands("ended before a write", now)
	rounds.write("qg-1", 60, "42", standardEvent, 1, "", "")
	rounds.end("qg-1", 60)
	rounds.stands("ended after one strategy's write", now)
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	rounds.stands("completed with nothing to write", now)
	rounds.write("qg-1", 120, "41", standardEvent, 5, "ack_unknown", brokersGone)
	rounds.end("qg-1", 120)
	rounds.write("qg-1", 120, "41", standardEvent, 5, "", "")
	rounds.complete("qg-1", 120, "FULL_COMPLETED")
	rounds.end("qg-1", 120)
	rounds.want("written at the next try")
}

// A strategy deleted, or moved to another object, leaves its failure to nobody:
// it ends once the object went on without it for as long as any is evaluated
// at, and not while it is only not due.
func TestAFailureOfAStrategyThatIsGoneEnds(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "broker_refused", "not authorized")
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	for hour := int64(1); hour <= 25; hour++ {
		rounds.at.at = now.Add(time.Duration(hour) * time.Hour)
		rounds.evaluate("qg-1", 60+3600*hour, "51", compatibleEvent)
		rounds.complete("qg-1", 60+3600*hour, "COMPLETED_WITH_TERMINAL")
		rounds.end("qg-1", 60+3600*hour)
		if got := rounds.tracker.OutputUnwritten(); (len(got) == 0) != (hour == 25) {
			t.Fatalf("%d hours on: unwritten = %+v, want it to end past a day", hour, got)
		}
	}
}

// One evaluated all along with nothing to write is not gone: its failure stands
// until its format is written.
func TestAFailureOfAStrategyStillEvaluatedStands(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "broker_refused", "not authorized")
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	for hour := int64(1); hour <= 30; hour++ {
		rounds.at.at = now.Add(time.Duration(hour) * time.Hour)
		rounds.evaluate("qg-1", 60+3600*hour, "41", standardEvent)
		rounds.complete("qg-1", 60+3600*hour, "FULL_COMPLETED")
		rounds.end("qg-1", 60+3600*hour)
	}
	rounds.stands("a day and more on", now)
}

// A strategy published another way writes no more of the format it left: its
// failure is over, and another strategy's stands.
func TestTheFailureOfAStrategyPublishedAnotherWayIsOver(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 2, "ack_unknown", brokersGone)
	rounds.write("qg-1", 60, "42", standardEvent, 1, "ack_unknown", brokersGone)
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	rounds.evaluate("qg-1", 120, "41", compatibleEvent)
	if facts := rounds.tracker.OutputUnwritten(); len(facts) != 1 || !reflect.DeepEqual(facts[0].Strategies, []StrategyRef{{StrategyID: "42", BusinessID: "2"}}) {
		t.Fatalf("unwritten = %+v, want the other strategy's", facts)
	}
	rounds.evaluate("qg-1", 120, "42", compatibleEvent)
	rounds.want("both published another way")
}

// The two formats of an object go to two topics, each with its own failure: one
// written ends its own and not the other's.
func TestTheFormatsOfAnObjectFailOnTheirOwn(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 3, "broker_too_old", "no headers")
	rounds.write("qg-1", 60, "51", compatibleEvent, 4, "snapshot_store", "dial tcp: refused")
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	causes := func() (causes []string) {
		for _, facts := range rounds.tracker.OutputUnwritten() {
			causes = append(causes, fmt.Sprintf("%s %d objects %s", facts.Cause, facts.Objects, facts.Format))
		}
		return causes
	}
	both := []string{"broker_too_old 1 objects standard_raw_event", "snapshot_store 1 objects python_compatible"}
	if got := causes(); !reflect.DeepEqual(got, both) {
		t.Fatalf("unwritten = %v, want %v", got, both)
	}
	rounds.write("qg-1", 120, "51", compatibleEvent, 1, "", "")
	rounds.complete("qg-1", 120, "FULL_COMPLETED")
	rounds.end("qg-1", 120)
	if got := causes(); !reflect.DeepEqual(got, both[:1]) {
		t.Fatalf("with the compatible events written: %v, want %v", got, both[:1])
	}
	// The strategies published the compatible way from here on write no more
	// standard events, and nobody else's would end the failure.
	rounds.evaluate("qg-1", 180, "41", compatibleEvent)
	rounds.want("its strategy is published another way")
}

// An object that writes neither of its formats for one cause is one object
// that cannot write, and one that fails for another cause than before is
// stopped by the later, since the first.
func TestAnObjectIsCountedOnceByItsLatestCause(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 3, "ack_unknown", brokersGone)
	rounds.write("qg-1", 60, "51", compatibleEvent, 4, "ack_unknown", brokersGone)
	rounds.end("qg-1", 60)
	if got := rounds.tracker.OutputUnwritten(); len(got) != 1 || got[0].Objects != 1 || got[0].StrategiesTotal != 2 {
		t.Fatalf("unwritten = %+v, want one object and its two strategies", got)
	}
	rounds = newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "ack_unknown", brokersGone)
	rounds.end("qg-1", 60)
	rounds.at.at = now.Add(time.Minute)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "broker_refused", "not authorized")
	rounds.end("qg-1", 60)
	rounds.want("the brokers are back and refuse the account", OutputUnwrittenFacts{Cause: "broker_refused", Objects: 1,
		Since: now, LastAt: now.Add(time.Minute), Text: "not authorized", Format: standardEvent,
		Strategies: []StrategyRef{{StrategyID: "41", BusinessID: "2"}}, StrategiesTotal: 1})
}

// A batch written but for an event refused for what is in it was written: the
// output is back.
func TestABatchWrittenButForARefusedEventEndsTheFailure(t *testing.T) {
	for name, test := range map[string]struct {
		refused int64
		ends    bool
	}{"one of ten refused": {refused: 1, ends: true}, "all refused": {refused: 10}} {
		t.Run(name, func(t *testing.T) {
			rounds := newUnwrittenRounds(t)
			rounds.write("qg-1", 60, "41", standardEvent, 5, "ack_unknown", brokersGone)
			rounds.end("qg-1", 60)
			rounds.write("qg-1", 60, "41", standardEvent, 10, "client_rejected", "message too large",
				func(observation *observability.Observation) { observation.OutputUnwritten = test.refused })
			rounds.complete("qg-1", 60, "COMPLETED_WITH_TERMINAL")
			rounds.end("qg-1", 60)
			if got := rounds.tracker.OutputUnwritten(); (len(got) == 0) != test.ends {
				t.Fatalf("unwritten = %+v, want the failure ended: %v", got, test.ends)
			}
		})
	}
}

// An object that went on with nothing to write says nothing of the output:
// the failure stands until events of the same format are written, any
// object's. Another format is another topic, and says nothing either.
func TestAFailureStandsUntilItsFormatIsWrittenAgain(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "broker_refused", "not authorized")
	rounds.complete("qg-1", 60, "FULL_COMPLETED")
	rounds.end("qg-1", 60)
	later := func() { rounds.at.at = rounds.at.at.Add(10 * time.Minute) }
	standing := func(when string, want int) {
		t.Helper()
		if got := StandingUnwritten(rounds.tracker.OutputUnwritten(), rounds.at.at); len(got) != want {
			t.Fatalf("%s: standing = %+v, want %d", when, got, want)
		}
	}
	later()
	rounds.complete("qg-1", 120, "FULL_COMPLETED")
	rounds.end("qg-1", 120)
	standing("the object goes on without events", 1)
	rounds.write("qg-2", 120, "51", compatibleEvent, 1, "", "")
	rounds.end("qg-2", 120)
	standing("another format is written", 1)
	rounds.write("qg-2", 180, "51", standardEvent, 1, "", "")
	rounds.end("qg-2", 180)
	standing("its own format is written", 0)
	// The next failure is dated from itself.
	later()
	rounds.write("qg-1", 240, "41", standardEvent, 1, "broker_refused", "not authorized")
	if got := rounds.tracker.OutputUnwritten(); len(got) != 1 || !got[0].Since.Equal(rounds.at.at) {
		t.Fatalf("unwritten = %+v, want a failure since %s", got, rounds.at.at)
	}
}

// One partition of the topic without its broker: an alert is always written to
// the same one, so its object fails round after round while the others' go
// out, and theirs do not end its failure or date it anew.
func TestAnObjectThatAloneCannotWriteStandsBesideTheOthers(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	for round := int64(1); round <= 6; round++ {
		rounds.write("qg-1", 60*round, "41", standardEvent, 1, "ack_unknown", "leader not available")
		rounds.end("qg-1", 60*round)
		rounds.write("qg-2", 60*round, "51", standardEvent, 1, "", "")
		rounds.complete("qg-2", 60*round, "FULL_COMPLETED")
		rounds.end("qg-2", 60*round)
		rounds.complete("qg-1", 60*round, "GAP_SKIPPED")
		rounds.at.at = rounds.at.at.Add(time.Minute)
	}
	got := StandingUnwritten(rounds.tracker.OutputUnwritten(), rounds.at.at)
	if len(got) != 1 || got[0].Objects != 1 || !got[0].Since.Equal(now) {
		t.Fatalf("standing = %+v, want qg-1 alone, since %s", got, now)
	}
}

// Objects one cause stops at different times are one standing, as old as the
// first of them and saying what the latest was told.
func TestACauseIsAsOldAsTheFirstObjectItStopped(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	for minute, queryGroup := range []string{"qg-1", "qg-2", "qg-3"} {
		rounds.at.at = now.Add(time.Duration(minute) * time.Minute)
		rounds.write(queryGroup, 60, "4"+queryGroup[3:], standardEvent, 2, "ack_unknown", "said to "+queryGroup)
		rounds.end(queryGroup, 60)
	}
	rounds.want("three objects, a minute apart", OutputUnwrittenFacts{Cause: "ack_unknown", Objects: 3,
		Since: now, LastAt: now.Add(2 * time.Minute), Text: "said to qg-3", Format: standardEvent,
		Strategies:      []StrategyRef{{StrategyID: "41", BusinessID: "2"}, {StrategyID: "42", BusinessID: "2"}, {StrategyID: "43", BusinessID: "2"}},
		StrategiesTotal: 3})
}

// What is not the output's is not here: an event refused for what is in it,
// which its strategy's row and output_events_rejected_total say; a batch with
// nothing to send; and an object handed to another replica, which writes its
// round's events itself.
func TestWhatIsNotTheOutputsFailureIsNotUnwritten(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.write("qg-1", 60, "41", standardEvent, 1, "client_rejected", "message too large")
	rounds.want("refused for its content")
	rounds.write("qg-1", 60, "41", standardEvent, 0, "sink_not_open", "output sink is not open")
	rounds.want("nothing to send")
	rounds.write("qg-1", 60, "41", standardEvent, 1, "ack_unknown", brokersGone)
	rounds.end("qg-1", 60)
	rounds.tracker.Forget(map[string]struct{}{})
	rounds.want("handed over")
}

// Whether a replica needs brokers that carry the standard event is read from
// the strategies it evaluates.
func TestAReplicaPublishesStandardOnceItEvaluatesSuchAStrategy(t *testing.T) {
	rounds := newUnwrittenRounds(t)
	rounds.evaluate("qg-1", 60, "41", compatibleEvent)
	if rounds.tracker.PublishesStandard() {
		t.Fatal("publishes standard events with every strategy published the compatible way")
	}
	rounds.evaluate("qg-1", 60, "42", standardEvent)
	if !rounds.tracker.PublishesStandard() || (*Tracker)(nil).PublishesStandard() {
		t.Fatal("does not say it publishes standard events, or a process without a tracker does")
	}
}

// The replica says it after three minutes, once whatever the causes, with the
// cause, how many objects', of which strategies and since when; and the
// deployment is degraded for it.
func TestEventsUnwrittenForThreeMinutesAreAStanding(t *testing.T) {
	ref := func(ids ...string) (refs []StrategyRef) {
		for _, id := range ids {
			refs = append(refs, StrategyRef{StrategyID: id, BusinessID: "2"})
		}
		return refs
	}
	refused := OutputUnwrittenFacts{Cause: "broker_refused", Objects: 3, Since: now.Add(-12 * time.Minute), LastAt: now,
		Text: "The client is not authorized to access this topic", Format: standardEvent, Strategies: ref("41", "42"), StrategiesTotal: 7}
	recent := OutputUnwrittenFacts{Cause: "snapshot_store", Objects: 1, Since: now.Add(-179 * time.Second), LastAt: now,
		Text: "dial tcp: refused", Format: compatibleEvent, Strategies: ref("51"), StrategiesTotal: 1}
	older := recent
	older.Since = now.Add(-3 * time.Minute)
	for name, test := range map[string]struct {
		facts []OutputUnwrittenFacts
		says  []string
		not   string
		age   float64
	}{
		"nothing":               {},
		"for under the minutes": {facts: []OutputUnwrittenFacts{recent}},
		"one of the two": {facts: []OutputUnwrittenFacts{refused, recent}, age: 720, not: "snapshot_store",
			says: []string{"broker_refused", "of 3 query groups", "since 2", "(12m0s)", "strategies 41, 42 and 5 more", "not authorized"}},
		"both": {facts: []OutputUnwrittenFacts{refused, older}, age: 720, says: []string{"broker_refused", "snapshot_store", "of 1 query groups", "strategies 51"}},
	} {
		t.Run(name, func(t *testing.T) {
			snapshots := healthySnapshots()
			snapshots[1].OutputUnwritten = test.facts
			view := Aggregate(Expectation{QueryGroups: 949, Known: true}, snapshots, replicas(), now, freshness)
			var found []Degradation
			for _, degradation := range view.Degradations {
				if degradation.Kind == DegradationOutputUnwritten {
					found = append(found, degradation)
				}
			}
			if len(test.says) == 0 {
				if len(found) != 0 || view.Health != HealthHealthy {
					t.Fatalf("health %s, standing = %+v, want none", view.Health, found)
				}
				return
			}
			if view.Health != HealthDegraded || len(found) != 1 || found[0].Replica != "pod-b" || found[0].AgeSeconds == nil || *found[0].AgeSeconds != test.age {
				t.Fatalf("health %s, standing = %+v, want one of pod-b, %v seconds old", view.Health, found, test.age)
			}
			for _, words := range test.says {
				if !strings.Contains(found[0].Text, words) {
					t.Errorf("text %q does not say %q", found[0].Text, words)
				}
			}
			if test.not != "" && strings.Contains(found[0].Text, test.not) {
				t.Errorf("text %q says %q, not three minutes old", found[0].Text, test.not)
			}
		})
	}
}

// Brokers that cannot carry the standard event are a problem where strategies
// are published so, before one of their alerts is lost; where all are published
// the compatible way they are none, whatever their version.
func TestBrokersTooOldAreAStandingOnlyWhereStrategiesNeedMore(t *testing.T) {
	for name, test := range map[string]struct {
		protocol   string
		revisioned int
		headers    bool
		elsewhere  bool
		want       bool
	}{
		"strategies to publish so":       {protocol: "auto", revisioned: 3, want: true},
		"none of them on these replicas": {protocol: "auto", revisioned: 3, elsewhere: true},
		"none, all compatible":           {protocol: "auto"},
		"published compatible by choice": {protocol: "legacy", revisioned: 3},
		"brokers new enough":             {protocol: "auto", revisioned: 3, headers: true},
	} {
		t.Run(name, func(t *testing.T) {
			snapshots := healthySnapshots()
			for index := range snapshots {
				entry := outputEntry(true, 1, "")
				negotiated, headers := "0.10.2.0", test.headers
				entry.NegotiatedVersion, entry.HeadersSupported = negotiated, &headers
				entry.Checks = []EndpointCheck{{Name: EndpointCheckRecordHeaders, OK: headers,
					Detail: "192.0.2.1:9092 accepts Produce v0..v2; record headers need Produce v3 (0.11.0.0)"}}
				snapshots[index].Dependencies = []Endpoint{entry}
				snapshots[index].OutputProtocol = &OutputProtocolFacts{Configured: test.protocol}
				snapshots[index].PublishesStandard = !test.elsewhere
			}
			snapshots[0].Source = &SourceFacts{Plans: 9, RevisionedPlans: test.revisioned, PlansKnown: true}
			view := Aggregate(Expectation{QueryGroups: 949, Known: true}, snapshots, replicas(), now, freshness)
			var found []Degradation
			for _, degradation := range view.Degradations {
				if degradation.Kind == DegradationOutputBrokerTooOld {
					found = append(found, degradation)
				}
			}
			if !test.want {
				if len(found) != 0 {
					t.Fatalf("standing = %+v, want none", found)
				}
				return
			}
			if len(found) != len(snapshots) || view.Health != HealthDegraded {
				t.Fatalf("health %s, standing = %+v, want one a replica", view.Health, found)
			}
			for _, words := range []string{"3 of 9 strategies", "192.0.2.1:9092", "0.11.0.0"} {
				if !strings.Contains(found[0].Text, words) {
					t.Errorf("text %q does not say %q", found[0].Text, words)
				}
			}
		})
	}
}

func hashWrite(o *observability.Observation) { o.OutputSeriesHashPiece = true }

func TestOutputHeartbeatUsesOnlyActualDelivery(t *testing.T) {
	r := newUnwrittenRounds(t)
	for _, kind := range []string{"client_rejected", "broker_too_old", "snapshot_store", "broker_refused"} {
		r.write("bad", 60, "41", standardEvent, 1, kind, "no local transfer")
	}
	if len(r.tracker.OutputPaths()) != 0 {
		t.Fatal("reported a content or snapshot error")
	}
	r.write("q", 60, "41", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
	r.at.at = r.at.at.Add(4 * time.Second)
	r.write("other", 60, "41", compatibleEvent, 1, "", "")
	r.write("q", 60, "41", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
	p := r.tracker.OutputPaths()[standardEvent].FailedGroups["q"]
	if p.FirstSlot != 60 || p.Failed-p.Since != 4 {
		t.Fatalf("fault %+v", p)
	}
	r.tracker.Forget(nil)
	if v := r.tracker.OutputPaths()[standardEvent]; len(v.FailedGroups) != 0 || v.RetryGroup != "q" {
		t.Fatal("a handoff is not proof of recovery")
	}
	r.write("q", 120, "41", standardEvent, 1, "", "")
	back := r.tracker.OutputPaths()[standardEvent]
	if len(back.FailedGroups) != 0 || back.ACKSlot != 120 || back.ACK != r.at.at.Unix() {
		t.Fatalf("after recovery %+v", back)
	}
	r.at.at = r.at.at.Add(121 * time.Second)
	if len(r.tracker.OutputPaths()) != 0 {
		t.Fatal("stale ACK")
	}
}

func TestOutputHeartbeatKeepsAlternatingFailures(t *testing.T) {
	r := newUnwrittenRounds(t)
	for i := 0; i < 2; i++ {
		for j := 0; j < outputGroupLimit+5; j++ {
			r.write(fmt.Sprint(j), 60, "41", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
		}
		r.at.at = r.at.at.Add(4 * time.Second)
	}
	groups := r.tracker.OutputPaths()[standardEvent].FailedGroups
	if len(groups) != outputGroupLimit {
		t.Fatalf("groups %v", groups)
	}
	for _, p := range groups {
		if p.Failed-p.Since != 4 {
			t.Fatalf("lost start %+v", p)
		}
	}
	delete(groups, "0")
	if len(r.tracker.OutputPaths()[standardEvent].FailedGroups) != outputGroupLimit {
		t.Fatal("snapshot shares mutable state")
	}
	r.at.at = r.at.at.Add(11 * time.Minute)
	if v := r.tracker.OutputPaths()[standardEvent]; len(v.FailedGroups) != 0 || v.RetryGroup == "" {
		t.Fatal("retain one probe, no stale handoff")
	}
}

func TestOutputHeartbeatPressureAndReturn(t *testing.T) {
	r := newUnwrittenRounds(t)
	const pieces = outputGroupLimit + 4
	last := fmt.Sprint(pieces - 1)
	for i := 0; i < 2; i++ {
		for j := 0; j < 2*outputGroupLimit; j++ {
			r.write(fmt.Sprintf("ordinary-%d", j), 60, "1", standardEvent, 1, "ack_unknown", brokersGone)
		}
		for j := 0; j < pieces; j++ {
			r.write(fmt.Sprint(j), 60, "1", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
		}
		r.at.at = r.at.at.Add(time.Second)
	}
	get := func() ownership.OutputPath { return r.tracker.OutputPaths()[standardEvent] }
	if p := get(); len(p.FailedGroups) != outputGroupLimit || p.RetryGroup != fmt.Sprint(outputGroupLimit-1) {
		t.Fatalf("first batch %+v", p)
	}
	kept := map[string]struct{}{}
	for j := outputGroupLimit; j < pieces; j++ {
		kept[fmt.Sprint(j)] = struct{}{}
	}
	r.tracker.Forget(kept)
	for i := 0; i < 2; i++ {
		for j := outputGroupLimit; j < pieces; j++ {
			r.write(fmt.Sprint(j), 60, "1", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
		}
		r.at.at = r.at.at.Add(time.Second)
	}
	if p := get(); len(p.FailedGroups) != 4 || p.RetryGroup != last {
		t.Fatalf("second batch %+v", p)
	}
	r.tracker.Forget(nil)
	r.at.at = r.at.at.Add(11 * time.Minute)
	r.write("other", 120, "1", compatibleEvent, 1, "", "")
	if p := get(); p.RetryGroup != last || len(p.FailedGroups) != 0 {
		t.Fatalf("idle or other format cleared hold %+v", p)
	}
	r.write(last, 120, "1", standardEvent, 1, "ack_unknown", brokersGone, hashWrite)
	if p := get(); p.FailedAt != r.at.at.Unix() || p.RetryGroup != last {
		t.Fatalf("trial did not restart cooldown %+v", p)
	}
	r.write("ordinary", 180, "1", standardEvent, 1, "", "")
	if p := get(); p.RetryGroup != "" || p.FailedAt != 0 || p.ACK == 0 {
		t.Fatalf("not cleared %+v", p)
	}
}
