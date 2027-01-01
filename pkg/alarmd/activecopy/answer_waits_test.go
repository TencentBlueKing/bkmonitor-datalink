// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// gateOverTime drives one strategy with one open alert through its rounds, the copy's passes running every
// PassInterval between them as its loop does.
type gateOverTime struct {
	link *fakeSearch
	clk  *clock
	copy *Copy
	key  StrategyKey
}

func newGateOverTime(t *testing.T, options ...func(*Options)) *gateOverTime {
	link := newFakeSearch(t)
	link.open("t", "1", fp(1))
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	settings := Options{Link: link, EventSourceID: source, Now: clk.now}
	for _, option := range options {
		option(&settings)
	}
	c, err := New(settings)
	if err != nil {
		t.Fatal(err)
	}
	return &gateOverTime{link: link, clk: clk, copy: c, key: StrategyKey{TenantID: "t", StrategyID: "1"}}
}

func (g *gateOverTime) pass(length time.Duration) {
	for end := g.clk.at.Add(length); g.clk.at.Before(end); g.clk.at = g.clk.at.Add(PassInterval) {
		g.copy.Pass(context.Background())
	}
}

func (g *gateOverTime) send(kind string) {
	result := contract.LevelResultAbnormal
	if kind == contract.TriggerEventRecovery {
		result = contract.LevelResultRecovery
	}
	event := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(1), StrategyRef: &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1},
		EventKind: kind, LevelResults: []contract.LevelResultV1{{LevelID: 1, Result: result}}}
	event.PlanRef.StrategyID = "1"
	g.copy.Acknowledged([]contract.TriggerEventV1{event})
}

// An open alert's RECOVERY passes in the round that says it when this process opened the alert, and in the next one
// when the process before it did - one round to ask the link, however far apart the rounds are: every minute or every
// day, two rounds lost in a row between them, or a series with a point now and then of a strategy evaluated every
// minute. The rounds are counted here by hand, not read from the copy.
func TestTheRecoveryOfAnOpenAlertPassesHoweverFarApartItsRoundsAre(t *testing.T) {
	type cadence struct {
		name string
		// period is the strategy's; every is how often the series is judged, and silent whether the strategy is
		// evaluated all the same in between. asked is how many of those rounds after a point ask about its alert and
		// have no RECOVERY to send: an event count's, which is zero until the point leaves the range it reads.
		period, every time.Duration
		silent        bool
		asked         int
	}
	var cadences []cadence
	for _, period := range []time.Duration{time.Minute, 5 * time.Minute, 6 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 24 * time.Hour} {
		cadences = append(cadences, cadence{name: "every " + period.String(), period: period, every: period},
			cadence{name: "every " + period.String() + ", two rounds lost each time", period: period, every: 3 * period})
	}
	for _, every := range []time.Duration{6 * time.Minute, 11 * time.Minute, time.Hour, 30 * time.Hour} {
		cadences = append(cadences, cadence{name: "every 1m0s, a point every " + every.String(), period: time.Minute, every: every, silent: true},
			cadence{name: "every 1m0s, a point every " + every.String() + " and asked about after it", period: time.Minute, every: every, silent: true, asked: 4})
	}
	for _, cadence := range cadences {
		for _, opened := range []struct {
			by   string
			want int
		}{{by: "this process", want: 1}, {by: "the process before", want: 2}} {
			if cadence.period < time.Hour && cadence.every > OwnLife {
				// A send of a day ago answers no more: this process asks the link as the next would.
				opened.want = 2
			}
			t.Run(cadence.name+", opened by "+opened.by, func(t *testing.T) {
				gate := newGateOverTime(t)
				gate.copy.Track(cadence.period, gate.key)
				if opened.by == "this process" {
					gate.send(contract.TriggerEventAbnormal)
				}
				for round := 1; round <= 4; round++ {
					if cadence.silent {
						for silent := 1; time.Duration(silent)*cadence.period <= cadence.every; silent++ {
							gate.pass(cadence.period)
							gate.copy.Track(cadence.period, gate.key)
							if round > 1 && silent <= cadence.asked {
								gate.copy.Holds("t", "1", fp(1))
							}
						}
					} else {
						gate.pass(cadence.every)
						gate.copy.Track(cadence.period, gate.key)
					}
					gate.clk.at = gate.clk.at.Add(time.Second)
					if gate.copy.Contains("t", "1", fp(1)) {
						if round != opened.want {
							t.Fatalf("passed in round %d, want %d", round, opened.want)
						}
						return
					}
				}
				t.Fatalf("held in every one of four rounds, want it passed in round %d", opened.want)
			})
		}
	}
}

// Rounds further apart than the copy keeps a strategy untracked - a query service down for hours - cost a RECOVERY
// one round and never more: what this process sent is let go of, as another owner may have acted since, but the link's
// answer to the round's question is there for the next, however late that comes.
func TestAnAnswerIsKeptForItsQuestionThoughTheStrategyWentUntracked(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Track(time.Minute, gate.key)
	gate.send(contract.TriggerEventAbnormal)
	for round, want := range []bool{false, true} {
		gate.pass(3 * time.Hour)
		gate.copy.Track(time.Minute, gate.key)
		if got := gate.copy.Contains("t", "1", fp(1)); got != want {
			t.Fatalf("round %d, three hours after the one before: passed %t, want %t", round+1, got, want)
		}
	}
}

// An answer past its life answers the questions of the round that finds it so, every one of them - a series asks once
// a Level - and has the link asked again: once the alert has ended there, the next round is held.
func TestALateAnswerServesItsRoundAndIsAskedAgain(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Track(time.Hour, gate.key)
	if gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("passed before the link said the alert is open")
	}
	gate.pass(time.Hour)
	gate.copy.Track(time.Hour, gate.key)
	for question := 1; question <= 3; question++ {
		if held, judged := gate.copy.Holds("t", "1", fp(1)); !held || !judged {
			t.Fatalf("question %d of the round: held %t judged %t, want the alert judged open", question, held, judged)
		}
	}
	if !gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("the RECOVERY of the same round did not pass")
	}
	gate.send(contract.TriggerEventRecovery)
	delete(gate.link.active, fp(1))
	gate.pass(time.Hour)
	gate.copy.Track(time.Hour, gate.key)
	if gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("passed after the alert ended at the link")
	}
}

// What the copy keeps of an answer no question comes for is bounded: an alert found open for HitWaits, one not open or
// sent by this process for its life or the strategy's next few rounds, whichever is longer.
func TestTheAnswersNoQuestionComesForAreLetGoOf(t *testing.T) {
	for _, test := range []struct {
		period, missed, sent time.Duration
	}{
		{period: time.Minute, missed: time.Hour, sent: 24 * time.Hour},
		{period: time.Hour, missed: 4 * time.Hour, sent: 24 * time.Hour},
		{period: 24 * time.Hour, missed: 96 * time.Hour, sent: 96 * time.Hour},
	} {
		t.Run("every "+test.period.String(), func(t *testing.T) {
			for _, kept := range []struct {
				what  string
				learn func(*gateOverTime)
				lasts time.Duration
			}{
				{"found open", func(gate *gateOverTime) { gate.copy.Holds("t", "1", fp(1)) }, 96 * time.Hour},
				{"found not open", func(gate *gateOverTime) { gate.copy.Holds("t", "1", fp(2)) }, test.missed},
				{"sent", func(gate *gateOverTime) { gate.send(contract.TriggerEventAbnormal) }, test.sent},
			} {
				gate := newGateOverTime(t)
				gate.copy.Track(test.period, gate.key)
				kept.learn(gate)
				gate.copy.Pass(context.Background())
				learnt := gate.clk.at
				for _, at := range []struct {
					after time.Duration
					want  int
				}{{kept.lasts - time.Second, 1}, {kept.lasts + time.Second, 0}} {
					// Tracked all the while, so nothing is let go of for the strategy having gone untracked.
					for gate.clk.at.Before(learnt.Add(at.after)) {
						gate.clk.at = gate.clk.at.Add(min(5*time.Minute, learnt.Add(at.after).Sub(gate.clk.at)))
						gate.copy.Track(test.period, gate.key)
					}
					gate.copy.Pass(context.Background())
					if got := gate.copy.Stats().Known; got != at.want {
						t.Errorf("%s, %s after: %d kept, want %d", kept.what, at.after, got, at.want)
					}
				}
			}
		})
	}
}

// The no-data end judges by the same answers: the alert of a series gone from an hourly strategy is judged open in the
// second round that asks, and one the link has no alert of not open in the third, two searches being its word.
func TestTheNoDataEndOfAStrategyOfALongPeriodIsJudged(t *testing.T) {
	gate := newGateOverTime(t)
	judged := map[int][2]bool{}
	for round := 1; round <= 3; round++ {
		gate.copy.Track(time.Hour, gate.key)
		heldOpen, judgedOpen := gate.copy.Holds("t", "1", fp(1))
		heldGone, judgedGone := gate.copy.Holds("t", "1", fp(2))
		if judgedOpen && !heldOpen || judgedGone && heldGone {
			t.Fatalf("round %d judged the open alert %t and the one that is not %t", round, heldOpen, heldGone)
		}
		judged[round] = [2]bool{judgedOpen, judgedGone}
		gate.pass(time.Hour)
	}
	if want := map[int][2]bool{1: {false, false}, 2: {true, false}, 3: {true, true}}; fmt.Sprint(judged) != fmt.Sprint(want) {
		t.Fatalf("judged by round (open, not open) = %v, want %v", judged, want)
	}
}

// The superseded-identity close reads the copy's word without asking for one: the answer another question had asked
// for is there for it too, however long the strategy's period is.
func TestAWaitingAnswerIsKnownWithoutBeingAsked(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Holds("t", "1", fp(1))
	gate.pass(time.Hour)
	if held, judged := gate.copy.Known("t", "1", fp(1)); !held || !judged {
		t.Fatalf("Known an hour after the search found the alert = held %t judged %t", held, judged)
	}
	if !gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("reading the answer used it up")
	}
}

// A RECOVERY of an alert another process opened is sent once: the link is asked again as soon as the broker took it,
// and has the alert no more. With the link down since, it is sent again for the five minutes a search's answer lasts,
// as it was before an answer waited for its question, and not every round until the link is back.
func TestARecoveryTakenIsNotSentAgainUntilTheLinkIsBack(t *testing.T) {
	for _, test := range []struct {
		period time.Duration
		// down is the most RECOVERYs sent in twelve rounds or twelve hours with the link down: the rounds of five
		// minutes after the search, and the one that found its answer.
		down int
	}{{time.Minute, 6}, {5 * time.Minute, 2}, {10 * time.Minute, 1}, {time.Hour, 1}, {24 * time.Hour, 1}} {
		for _, down := range []bool{false, true} {
			t.Run(fmt.Sprintf("every %s, link down %t", test.period, down), func(t *testing.T) {
				gate := newGateOverTime(t)
				sent := 0
				for range max(12, int(12*time.Hour/test.period)) {
					gate.copy.Track(test.period, gate.key)
					if gate.copy.Contains("t", "1", fp(1)) {
						sent++
						gate.link.active = nil
						if down {
							gate.link.errs = slices.Repeat([]error{errors.New("search failed")}, 100_000)
						}
						gate.send(contract.TriggerEventRecovery)
					}
					gate.pass(test.period)
				}
				if most := map[bool]int{false: 1, true: test.down}[down]; sent == 0 || sent > most {
					t.Fatalf("sent %d times, want once and at most %d", sent, most)
				}
			})
		}
	}
}

// An alert still open after a RECOVERY of it was taken - it stands at another Level than the one that recovered - is
// found so by the search that RECOVERY asks for, and the next RECOVERY passes in its round, as far apart as they are.
func TestAnAlertOpenAfterARecoveryIsFoundAgain(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Holds("t", "1", fp(1))
	for round := 1; round <= 3; round++ {
		gate.pass(time.Hour)
		gate.copy.Track(time.Hour, gate.key)
		if !gate.copy.Contains("t", "1", fp(1)) {
			t.Fatalf("held in round %d, the alert open at the link", round)
		}
		gate.send(contract.TriggerEventRecovery)
	}
}

// A search the link answered before the RECOVERY it finds the alert of was taken says nothing of the alert after it:
// it is asked again.
func TestASearchFromBeforeTheRecoveryIsAskedAgain(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Holds("t", "1", fp(1))
	gate.copy.Pass(context.Background())
	gate.clk.at = gate.clk.at.Add(HitLife + time.Second)
	if !gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("the alert the search found is held")
	}
	gate.link.during = func() {
		gate.clk.at = gate.clk.at.Add(time.Second)
		gate.send(contract.TriggerEventRecovery)
		gate.link.active = nil
	}
	gate.copy.Pass(context.Background())
	if queued := gate.copy.Stats().Queued; queued != 1 {
		t.Fatalf("%d queued after a search from before the RECOVERY, want the alert asked about again", queued)
	}
	gate.pass(PassInterval)
	if gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("passed again after the alert ended")
	}
}

// A strategy with an item evaluated every minute and one every day is given the day's: its own alert recovers in the
// day's next round, as one with that item alone, whichever of the two was tracked last. Once the day's item is gone
// for its four periods, the minute's is what counts.
func TestAStrategyIsGivenTheLongestPeriodOfItsItems(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Track(24*time.Hour, gate.key)
	gate.send(contract.TriggerEventAbnormal)
	everyMinute := func(length time.Duration) {
		for end := gate.clk.at.Add(length); gate.clk.at.Before(end); gate.clk.at = gate.clk.at.Add(time.Minute) {
			gate.copy.Track(time.Minute, gate.key)
			gate.copy.Pass(context.Background())
		}
	}
	everyMinute(24*time.Hour + time.Minute)
	gate.copy.Track(24*time.Hour, gate.key)
	gate.copy.Track(time.Minute, gate.key)
	if !gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("the RECOVERY of the alert opened a day ago is held")
	}
	everyMinute(97 * time.Hour)
	gate.send(contract.TriggerEventAbnormal)
	everyMinute(24*time.Hour + 2*time.Minute)
	if known := gate.copy.Stats().Known; known != 0 {
		t.Fatalf("%d kept a day after it was sent, the item of a day gone for four days", known)
	}
}

// What is held of a strategy evaluated here no more - deleted, or another owner's - is no RECOVERY this process has to
// send: it is let go of with the strategy, and the board says so no more.
func TestWhatIsHeldOfAStrategyGoneIsLetGoOf(t *testing.T) {
	gate := newGateOverTime(t)
	gate.link.errs = slices.Repeat([]error{errors.New("search failed")}, 100_000)
	for range 12 {
		gate.copy.Track(time.Minute, gate.key)
		gate.copy.Contains("t", "1", fp(1))
		gate.pass(time.Minute)
	}
	gate.link.errs = nil
	gate.pass(time.Minute)
	if held := gate.copy.Stats().Held; held.Again != 1 || held.AgainOpen != 1 {
		t.Fatalf("held of the strategy as it goes = %+v, want its one alert, open at the link", held)
	}
	gate.pass(untrackedGap)
	if held := gate.copy.Stats().Held; held.Held != 0 {
		t.Fatalf("held of a strategy not evaluated for ten minutes = %+v, want none", held)
	}
}

// What alarmd's record holds open of a strategy evaluated here for the first time answers its first question, and has
// the link asked: the next is answered by the link, that it has the alert or that it has none. The record says nothing
// of what this process or the link has said already.
func TestTheRecordAnswersTheFirstQuestionAndTheLinkTheNext(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Track(24*time.Hour, gate.key)
	gate.copy.Holds("t", "1", fp(3))
	gate.copy.Pass(context.Background())
	gate.copy.Recorded(gate.key, []string{fp(1), fp(2), fp(3)})
	for alert, want := range map[string]bool{fp(1): true, fp(2): true, fp(3): false, fp(4): false} {
		if got := gate.copy.Contains("t", "1", alert); got != want {
			t.Errorf("first question about %s: passed %t, want %t", alert, got, want)
		}
	}
	if answers := gate.copy.Stats().Answers; answers[AnswerRecorded] != 2 || answers[AnswerYoungMiss] != 1 {
		t.Errorf("answers = %v, want two by the record and one by the link's miss", answers)
	}
	gate.pass(24 * time.Hour)
	gate.copy.Track(24*time.Hour, gate.key)
	if !gate.copy.Contains("t", "1", fp(1)) || gate.copy.Contains("t", "1", fp(2)) {
		t.Fatal("the second question is not answered by the link: it has the first alert and not the second")
	}
	if held, _ := gate.copy.Known("t", "1", fp(1)); !held {
		t.Fatal("the link's alert is not known open")
	}
}

// The record says an alert is open that the link has closed since - someone closed it there by hand while no process
// judged it: one RECOVERY of it is sent, which the link takes for an orphan and tells nobody of, and never another,
// whether the link answers from then on or not.
func TestAnAlertTheRecordHoldsAndTheLinkClosedIsRecoveredOnce(t *testing.T) {
	for _, period := range []time.Duration{time.Minute, 10 * time.Minute, 24 * time.Hour} {
		for _, down := range []bool{false, true} {
			t.Run(fmt.Sprintf("every %s, link down %t", period, down), func(t *testing.T) {
				gate := newGateOverTime(t)
				gate.link.active = nil
				if down {
					gate.link.errs = slices.Repeat([]error{errors.New("search failed")}, 100_000)
				}
				gate.copy.Track(period, gate.key)
				gate.copy.Recorded(gate.key, []string{fp(1)})
				var sent []int
				for round := 1; round <= 12; round++ {
					gate.copy.Track(period, gate.key)
					if gate.copy.Contains("t", "1", fp(1)) {
						sent = append(sent, round)
						gate.send(contract.TriggerEventRecovery)
					}
					gate.pass(period)
				}
				if fmt.Sprint(sent) != "[1]" {
					t.Fatalf("sent in rounds %v, want the first alone", sent)
				}
			})
		}
	}
}

// A recorded alert is one of those the strategy is known to have open, and is let go of with the rest once the strategy
// went untracked: another owner's record is read again then.
func TestARecordedAlertIsLetGoOfWithItsStrategy(t *testing.T) {
	gate := newGateOverTime(t)
	gate.copy.Track(time.Minute, gate.key)
	gate.copy.Recorded(gate.key, []string{fp(1)})
	if !gate.copy.KnowsOpen("t", "1") {
		t.Fatal("the strategy is not known to have an alert open")
	}
	gate.clk.at = gate.clk.at.Add(untrackedGap + time.Second)
	gate.copy.Track(time.Minute, gate.key)
	if gate.copy.Contains("t", "1", fp(1)) {
		t.Fatal("kept across a gap another owner may have changed")
	}
}

// What the gate holds is readable: how many, how many past the one round it means to hold, whether the link has the
// alert active, since when and for how many rounds - and it is over once the RECOVERY passes, the alert opens again, a
// search finds none, or the Query Group is let go of.
func TestTheRecoveriesHeldAreReadable(t *testing.T) {
	var told []HeldRecoveries
	gate := newGateOverTime(t, func(options *Options) { options.Held = func(held HeldRecoveries) { told = append(told, held) } })
	start := gate.clk.at
	gate.link.errs = []error{errors.New("down"), errors.New("down"), errors.New("down")}
	gate.copy.Contains("t", "1", fp(1))
	gate.copy.Contains("t", "1", fp(2))
	if held := gate.copy.Stats().Held; held.Held != 2 || held.Again != 0 || len(held.Samples) != 0 {
		t.Fatalf("after one round = %+v, want two held and none past their round", held)
	}
	gate.copy.Pass(context.Background())
	if len(told) != 0 {
		t.Fatalf("told of recoveries held for their one round: %+v", told)
	}
	gate.clk.at = start.Add(time.Minute)
	gate.copy.Contains("t", "1", fp(1))
	gate.copy.Contains("t", "1", fp(2))
	gate.clk.at = start.Add(90 * time.Second)
	held := gate.copy.Stats().Held
	if held.Held != 2 || held.Again != 2 || held.AgainOpen != 0 || held.AgainOldest != 90*time.Second || len(held.Samples) != 2 {
		t.Fatalf("after two rounds of a link that does not answer = %+v", held)
	}
	if sample := held.Samples[0]; sample.StrategyID != "1" || sample.TenantID != "t" || sample.Fingerprint == "" || sample.Rounds != 2 ||
		!sample.Since.Equal(start) || sample.Open {
		t.Fatalf("sample = %+v", sample)
	}
	gate.copy.Pass(context.Background())
	gate.clk.at = gate.clk.at.Add(PassInterval)
	gate.copy.Pass(context.Background())
	if len(told) != 1 || told[0].Again != 2 {
		t.Fatalf("told %+v, want once in %s", told, HeldReportEvery)
	}
	// The link answers: one alert is active there, the other is not.
	gate.copy.Pass(context.Background())
	held = gate.copy.Stats().Held
	if held.Held != 1 || held.AgainOpen != 1 || !held.Samples[0].Open || held.Samples[0].Fingerprint != fp(1) {
		t.Fatalf("once the search found the alert = %+v, want it alone, active at the link", held)
	}
	if !gate.copy.Contains("t", "1", fp(1)) || gate.copy.Stats().Held.Held != 0 {
		t.Fatalf("after its RECOVERY passed = %+v, want none held", gate.copy.Stats().Held)
	}

	gate.copy.Contains("t", "1", fp(3))
	gate.send(contract.TriggerEventAbnormal)
	delete(gate.link.active, fp(1))
	gate.clk.at = gate.clk.at.Add(25 * time.Hour)
	if gate.copy.Contains("t", "1", fp(1)); gate.copy.Stats().Held.Held != 2 {
		t.Fatalf("a day after the alert opened again = %+v, want its RECOVERY held beside the other", gate.copy.Stats().Held)
	}
	if gate.send(contract.TriggerEventAbnormal); gate.copy.Stats().Held.Held != 1 {
		t.Fatalf("after its ABNORMAL was sent again = %+v, want the other alone", gate.copy.Stats().Held)
	}
	gate.copy.Contains("t", "2", fp(4))
	gate.copy.ForgetMisses([]string{"2"})
	if held := gate.copy.Stats().Held; held.Held != 1 {
		t.Fatalf("after letting strategy 2's Query Group go = %+v, want strategy 1's alone", held)
	}
}

// The samples are the longest held, at most MaxHeldSamples, of however many are held.
func TestTheHeldSamplesAreTheLongestHeld(t *testing.T) {
	gate := newGateOverTime(t)
	start := gate.clk.at
	for n := 40; n > 0; n-- {
		gate.clk.at = start.Add(time.Duration(n) * time.Second)
		gate.copy.Contains("t", "1", fp(n))
		gate.copy.Contains("t", "1", fp(n))
	}
	held := gate.copy.Stats().Held
	if held.Again != 40 || len(held.Samples) != MaxHeldSamples {
		t.Fatalf("held %d, %d samples", held.Again, len(held.Samples))
	}
	for at, sample := range held.Samples {
		if want := start.Add(time.Duration(at+1) * time.Second); !sample.Since.Equal(want) {
			t.Fatalf("sample %d held since %s, want %s", at, sample.Since, want)
		}
	}
}

func sendInHolding(g *gateOverTime, holding uint64, at int64, recovery bool) {
	e := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(1), UnsplitRealtime: true, StrategyRef: &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1}, EventKind: contract.TriggerEventAbnormal, LevelResults: []contract.LevelResultV1{{LevelID: 1, Result: contract.LevelResultAbnormal}}}
	e.PlanRef.StrategyID = "1"
	e.RecordRef.SourceTime = at
	if recovery {
		e.EventKind = contract.TriggerEventRecovery
		e.LevelResults[0].Result = contract.LevelResultRecovery
	}
	g.copy.AcknowledgedBy(holding, []contract.TriggerEventV1{e})
}

func TestRealtimeCloseRequiresTheSameHoldingAndANegativeRead(t *testing.T) {
	for name, tc := range map[string]struct {
		open, close, read uint64
		low               int64
		allow             bool
	}{
		"current":           {11, 11, 11, 120, true},
		"different opening": {10, 11, 11, 120, false},
		"different reader":  {11, 11, 12, 120, false},
		"no runner":         {0, 0, 0, 120, false},
		"stale low":         {11, 11, 11, 30, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateOverTime(t)
			g.copy.Track(time.Minute, g.key)
			sendInHolding(g, tc.open, 60, false)
			sendInHolding(g, tc.close, tc.low, true)
			until := g.clk.at.Add(10 * time.Minute)
			allow := func() bool { return g.copy.ExcludesRecovery(tc.read, "t", "1", fp(1), until) }
			if allow() {
				t.Fatal("pending search let the new high through")
			}
			g.copy.Pass(context.Background())
			if allow() {
				t.Fatal("in-flight close still active at the link")
			}
			delete(g.link.active, fp(1))
			g.clk.at = g.clk.at.Add(PassInterval)
			g.copy.Pass(context.Background())
			g.clk.at = g.clk.at.Add(80 * time.Second)
			if allow() != tc.allow {
				t.Fatalf("after one miss, want allowed=%t", tc.allow)
			}
			if _, known := g.copy.Known("t", "1", fp(1)); known {
				t.Fatal("young miss escaped the ordering check")
			}
			if !tc.allow {
				return
			}
			// The early event can already be in search while the older low
			// hasn't committed. A refresh must not make that low recover it.
			g.link.open("t", "1", fp(1))
			g.pass(time.Minute)
			if g.copy.Contains("t", "1", fp(1)) {
				t.Fatal("older low would close the new high")
			}
			if g.copy.Stats().Queued != 0 {
				t.Fatal("older low requested a refresh before its last retry")
			}
			sendInHolding(g, tc.read, 240, false)
			if allow() || !g.copy.Contains("t", "1", fp(1)) {
				t.Fatal("a new ACK must enable the next real recovery")
			}
		})
	}
}

func TestRealtimeRecordedCloseRechecksAnImmediateHit(t *testing.T) {
	for _, stillOpen := range []bool{true, false} {
		g := newGateOverTime(t)
		g.copy.Recorded(g.key, []string{fp(1)})
		sendInHolding(g, 11, 120, true)
		g.copy.Pass(context.Background())
		if !stillOpen {
			delete(g.link.active, fp(1))
		}
		g.clk.at = g.clk.at.Add(PassInterval)
		g.copy.Pass(context.Background())
		g.clk.at = g.clk.at.Add(40 * time.Second)
		if got := g.copy.Contains("t", "1", fp(1)); got != stillOpen {
			t.Fatalf("still open=%t, next low eligible=%t", stillOpen, got)
		}
		if g.copy.ExcludesRecovery(11, "t", "1", fp(1), g.clk.at.Add(time.Minute)) {
			t.Fatal("unknown opening treated as this runner's close")
		}
	}
}

// After a takeover the first successful search can still see the alert
// even when a full refresh interval has elapsed since the close ACK.
func TestRealtimeRecordedCloseRechecksTheFirstUsableHit(t *testing.T) {
	for _, result := range []string{"closed", "open", "unanswered", "new opening"} {
		t.Run(result, func(t *testing.T) {
			g := newGateOverTime(t)
			g.copy.Recorded(g.key, []string{fp(1)})
			sendInHolding(g, 11, 120, true)
			g.clk.at = g.clk.at.Add(PassInterval)
			g.copy.Pass(context.Background())
			if !g.copy.Contains("t", "1", fp(1)) {
				t.Fatal("the first usable hit must remain available")
			}
			switch result {
			case "closed":
				delete(g.link.active, fp(1))
			case "unanswered":
				g.link.errs = []error{errors.New("unavailable")}
			case "new opening":
				sendInHolding(g, 11, 180, false)
				delete(g.link.active, fp(1))
			}
			g.clk.at = g.clk.at.Add(PassInterval)
			g.copy.Pass(context.Background())
			if got := g.copy.Contains("t", "1", fp(1)); got != (result != "closed") {
				t.Fatalf("next low eligible=%t after %s", got, result)
			}
			if result == "open" && g.copy.Stats().Queued != 0 {
				t.Fatal("confirmed active alert kept polling")
			}
		})
	}
}
