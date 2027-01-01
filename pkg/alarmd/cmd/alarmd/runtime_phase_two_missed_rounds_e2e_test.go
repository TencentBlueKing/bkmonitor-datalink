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
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// missedWorld is what the provider holds: a host's point at each round, by round, from round 1: 'n' under the
// threshold, 'A' over it, '.' no point.
type missedWorld map[string]string

func (world missedWorld) at(host string, round int64) byte {
	points := world[host]
	if round < 1 || round > int64(len(points)) {
		return 'n'
	}
	return points[round-1]
}

// say is a host's points with those of the lost rounds marked: 'x' and 'X'.
func (world missedWorld) say(host string, lost map[int64]bool) string {
	line := []byte(world[host])
	for round := range lost {
		if marked := map[byte]byte{'n': 'x', 'A': 'X'}[line[round-1]]; lost[round] && marked != 0 {
			line[round-1] = marked
		}
	}
	return string(line)
}

func (world missedWorld) rounds() int64 {
	longest := 0
	for _, points := range world {
		longest = max(longest, len(points))
	}
	return int64(longest)
}

// missedEvent is one event written: the round it is of, its host ("" for the whole item's) and kind.
type missedEvent struct {
	round  int64
	host   string
	noData bool
	kind   string
}

func (event missedEvent) String() string {
	family := "threshold"
	if event.noData {
		family = "no-data"
	}
	return fmt.Sprintf("%s %s of %q at round %d", family, event.kind, event.host, event.round)
}

// missedRun is one run over a world: the rounds the provider answers out of time, the Worker that takes the Query Group
// over before a round, by round - the same Worker's name is a restart - the rounds whose supplements run twice, as they
// do when the round they ran in fails before it commits, and the lost rounds that are given up: the provider refuses
// their query as it is written, and no later round asks for it.
type missedRun struct {
	strategy lifecycleStrategy
	world    missedWorld
	lost     map[int64]bool
	replaced map[int64]string
	again    map[int64]bool
	givenUp  map[int64]bool
	// itself says the rounds supplement what was lost before them on their own, as they do in production: nothing here
	// does it for them. ackLost is, by round, which batch of events it writes has its acknowledgement lost - a
	// supplemented round's or its own - so that the round fails between its events and their State and is tried again,
	// by the Worker retried names when it names one. ackDown has it and every batch after it not written
	// at all, until the round is tried again: the broker not reached rather than one answer lost.
	itself  bool
	ackLost map[int64]int
	ackDown bool
	retried map[int64]string
	// minutes runs whatever is due in each round's minute, as the scheduler does: a cooldown holds rounds past theirs.
	minutes bool
	// changed is the strategy as it is edited once changedAfter ended, nil for one never edited.
	changed      *lifecycleStrategy
	changedAfter int64
}

// missedResult is what a run wrote, in order, and what its supplements did.
type missedResult struct {
	events []missedEvent
	facts  map[int64]execution.SupplementFacts
	ids    map[string]int
	// redelivered says an acknowledgement was lost: its events are written again under their own ids.
	redelivered bool
	// changedFrom is the first round of the edited strategy.
	changedFrom int64
	// answered is the rounds whose own query was answered whole, at their time or later.
	answered map[int64]bool
	// ended is how many missed rounds the workers counted, by what became of them.
	ended map[execution.ReaskOutcome]int
	// recorded is how many series' State records each round left other than it found them.
	recorded map[int64]int
}

// play runs the world's rounds one after another. A round the provider did not answer is supplemented over every series
// of its own window, oldest first, before the first round answered after it, on that round's process: what 018 has the
// round do itself, with one longer query in place of these reads.
func (run missedRun) play(t *testing.T) missedResult {
	t.Helper()
	fixture := startLifecycleFixture(t, run.strategy, nil)
	roundOf := func(at int64) int64 { return (at-fixture.base)/fixture.interval + 1 }
	var down, refused atomic.Bool
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		if refused.Load() {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":"the query does not parse"}`))
			return true
		}
		if down.Load() {
			writer.WriteHeader(http.StatusGatewayTimeout)
			_, _ = writer.Write([]byte(`{"error":"timeout"}`))
			return true
		}
		var payload struct {
			StartTime    string `json:"start_time"`
			EndTime      string `json:"end_time"`
			NotTimeAlign bool   `json:"not_time_align"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		start, startErr := strconv.ParseInt(payload.StartTime, 10, 64)
		end, endErr := strconv.ParseInt(payload.EndTime, 10, 64)
		if startErr != nil || endErr != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return true
		}
		end = askedWindowEnd(end, payload.NotTimeAlign)
		var series []string
		for _, host := range []string{lifecycleHostA, lifecycleHostB} {
			var values []string
			for bucket := start; bucket < end; bucket += fixture.interval {
				value := map[byte]string{'n': "5", 'A': "95"}[run.world.at(host, roundOf(bucket+fixture.interval))]
				if value != "" {
					values = append(values, `[`+strconv.FormatInt(bucket*1000, 10)+`,`+value+`]`)
				}
			}
			if len(values) > 0 {
				series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],`+
					`"group_keys":["bk_target_cloud_id","bk_target_ip"],"group_values":["0","`+host+`"],"values":[`+strings.Join(values, ",")+`]}`)
			}
		}
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") + `],"status":null,"trace_id":"missed-rounds",` +
			`"is_partial":false,"result_table_id":["system.cpu"]}`))
		return true
	})
	result := missedResult{facts: map[int64]execution.SupplementFacts{}, ids: map[string]int{}, redelivered: len(run.ackLost) > 0,
		recorded: map[int64]int{}}
	var missed []int64
	records := map[string]string{}
	for round := int64(1); round <= run.world.rounds(); round++ {
		if worker := run.replaced[round]; worker != "" {
			fixture.replace(worker)
			for fingerprint, open := range openFingerprints(fixture) {
				if open {
					fixture.waitOpenAlertJudged(round, fingerprint, true)
				}
			}
		}
		down.Store(run.lost[round])
		refused.Store(run.givenUp[round])
		if !run.lost[round] && !run.itself {
			fixture.clock.Store(roundReadAtMillis(fixture.cfg, fixture.queryGroup, fixture.evaluationAt(round), fixture.interval))
			for _, earlier := range missed {
				result.facts[earlier] = fixture.supplementWhole(earlier)
			}
			for _, earlier := range missed {
				if !run.again[round] {
					break
				}
				if facts := fixture.supplementWhole(earlier); facts.Admitted != 0 || facts.CrossedT != facts.Candidates {
					t.Fatalf("round %d supplemented again: %+v, want every series found decided", earlier, facts)
				}
			}
			missed = nil
		}
		fixture.sink.loseAck(run.ackLost[round], run.ackDown)
		if run.minutes {
			fixture.runMinute(round)
		} else {
			fixture.attemptHeld(round, 0)
		}
		fixture.sink.loseAck(0, false)
		for again := int64(1); run.ackLost[round] > 0 && again <= 3; again++ {
			if next, _ := fixture.progressSlots(); next == fixture.evaluationAt(round+1) {
				break
			}
			if worker := run.retried[round]; worker != "" && again == 1 {
				fixture.replace(worker)
			}
			fixture.attemptHeld(round, time.Duration(again)*(fixture.retry+time.Second))
		}
		now := fixture.stateRecords()
		for key, value := range now {
			if records[key] != value {
				result.recorded[round]++
			}
		}
		records = now
		if next, full := fixture.progressSlots(); run.minutes {
			if last := run.world.rounds(); round == last && next != fixture.evaluationAt(last+1) {
				t.Fatalf("after the last round %d the cursor is at round %d", last, roundOf(next))
			}
		} else if next != fixture.evaluationAt(round+1) || run.lost[round] == (full == fixture.evaluationAt(round)) {
			t.Fatalf("after round %d (lost %t) the cursor is at round %d, the last full one %d", round, run.lost[round], roundOf(next), roundOf(full))
		}
		if run.lost[round] && !run.givenUp[round] {
			missed = append(missed, round)
		}
		for fingerprint, open := range openFingerprints(fixture) {
			if open {
				fixture.publishOpenAlert(fingerprint)
			} else {
				fixture.withdrawOpenAlert(fingerprint)
			}
		}
		if run.changed != nil && round == run.changedAfter {
			result.changedFrom = fixture.change(*run.changed, round)
		}
		// The copy asks the link again every 10 s, several times between two rounds: a hit it is past the life of is
		// held one round, not for good.
		fixture.passActiveCopy()
	}
	result.ended, result.answered = fixture.missedRoundsEnded(), map[int64]bool{}
	fixture.observationsMu.Lock()
	for _, observation := range fixture.observations {
		if observation.Stage == observability.StageSlotCompleted && observation.SlotCompletionKind != "" {
			at := roundOf(observation.Trace.EvaluationTime)
			result.answered[at] = observation.SlotCompletionKind == string(execution.CompletionFull)
		}
	}
	fixture.observationsMu.Unlock()
	fixture.sink.mu.Lock()
	defer fixture.sink.mu.Unlock()
	for _, event := range fixture.sink.written {
		if result.ids[event.EventID]++; result.redelivered && result.ids[event.EventID] > 1 {
			continue
		}
		var host string
		_ = json.Unmarshal(event.RecordRef.Dimensions["bk_target_ip"], &host)
		result.events = append(result.events, missedEvent{round: roundOf(event.EvaluationTime), host: host, noData: noDataTagged(event), kind: event.EventKind})
	}
	return result
}

// heldByMissedRound is in the error of an attempt that ended for a missed round it could not judge.
const heldByMissedRound = "of the Slot is not judged yet"

// attemptHeld attempts a round, which may end without judging it for a missed round's events the sink did not take.
func (fixture *lifecycleFixture) attemptHeld(round int64, delay time.Duration) {
	fixture.t.Helper()
	fixture.clock.Store(roundReadAtMillis(fixture.cfg, fixture.queryGroup, fixture.evaluationAt(round), fixture.interval) + delay.Milliseconds())
	waitSourceProbes(fixture.bundle)
	_, attempted, err := fixture.runner.RunOne(context.Background())
	if err != nil && !strings.Contains(err.Error(), heldByMissedRound) {
		fixture.t.Fatalf("round %d RunOne error = %v", round, err)
	}
	if err == nil && delay == 0 && !attempted {
		fixture.t.Fatalf("round %d was not attempted by %s", round, fixture.workerID)
	}
}

// runMinute runs what is due from the time round is read until the next one is, or until round has ended.
func (fixture *lifecycleFixture) runMinute(round int64) {
	fixture.t.Helper()
	ends := roundReadAtMillis(fixture.cfg, fixture.queryGroup, fixture.evaluationAt(round+1), fixture.interval)
	for at := ends - fixture.interval*1000; at < ends; {
		fixture.clock.Store(at)
		waitSourceProbes(fixture.bundle)
		if _, _, err := fixture.runner.RunOne(context.Background()); err != nil && !strings.Contains(err.Error(), heldByMissedRound) {
			fixture.t.Fatalf("in the minute of round %d RunOne error = %v", round, err)
		}
		if next, _ := fixture.progressSlots(); next > fixture.evaluationAt(round) {
			return
		}
		at = max(at+1000, fixture.runner.NextReadyAt().UnixMilli()+1)
	}
}

// missedRoundsEnded is the missed rounds every bundle of the fixture counted, by outcome, those with none left out.
func (fixture *lifecycleFixture) missedRoundsEnded() map[execution.ReaskOutcome]int {
	fixture.t.Helper()
	ended := map[execution.ReaskOutcome]int{}
	for _, recorder := range fixture.recorders {
		for _, outcome := range execution.ReaskOutcomes {
			if rounds := counterValue(fixture.t, recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)}); rounds > 0 {
				ended[outcome] += int(rounds)
			}
		}
	}
	return ended
}

// stateRecords is every series' State record as Redis holds it now.
func (fixture *lifecycleFixture) stateRecords() map[string]string {
	fixture.t.Helper()
	ctx, records := context.Background(), map[string]string{}
	keys, err := fixture.redis.Keys(ctx, fixture.cfg.Redis.StatePrefix+":*runtime3:*").Result()
	if err != nil {
		fixture.t.Fatal(err)
	}
	for _, key := range keys {
		if records[key], err = fixture.redis.Get(ctx, key).Result(); err != nil {
			fixture.t.Fatal(err)
		}
	}
	return records
}

// openFingerprints is each alert the written events name, and whether its last event leaves it open.
func openFingerprints(fixture *lifecycleFixture) map[string]bool {
	fixture.sink.mu.Lock()
	defer fixture.sink.mu.Unlock()
	open := map[string]bool{}
	for _, event := range fixture.sink.written {
		open[event.DedupeMD5] = event.EventKind == contract.TriggerEventAbnormal
	}
	return open
}

// raisedBefore is the last round before event's that raised its alert.
func (result missedResult) raisedBefore(event missedEvent) int64 {
	raised := int64(0)
	for _, before := range result.events {
		if before.host == event.host && before.noData == event.noData && before.kind == contract.TriggerEventAbnormal && before.round < event.round {
			raised = max(raised, before.round)
		}
	}
	return raised
}

// backBy is whether the host has a point after one round and by another.
func (world missedWorld) backBy(host string, after, by int64) bool {
	for round := after + 1; round <= by; round++ {
		if world.at(host, round) != '.' {
			return true
		}
	}
	return false
}

// supplementWhole supplements the completed round over every series the provider holds of its window now.
func (fixture *lifecycleFixture) supplementWhole(round int64) execution.SupplementFacts {
	fixture.t.Helper()
	client, err := accessuq.NewClient(fixture.cfg.PhaseTwo.Access.UQEndpoint, fixture.cfg.PhaseTwo.Access.QuerySource, http.DefaultClient)
	if err != nil {
		fixture.t.Fatal(err)
	}
	production := fixture.bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)
	hold := loadPhaseTwoProgress(fixture.t, context.Background(), production, fixture.queryGroup).LastCompletion.Contract.ReadHoldMillis
	runtime := fixture.runner.(*settlingRuntime).phaseTwoQueryGroupRuntime.(*productionPhaseTwoQueryGroup)
	// A round runs once the view is in place on its process, and its supplements run inside it.
	if err := settleExecutableView(fixture.t, context.Background(), fixture.bundle, settleBound); err != nil {
		fixture.t.Fatal(err)
	}
	facts, err := supplementOnceTheViewAllows(fixture.t, runtime, execution.WithKeptRead(testwait.Context(fixture.t), recheckedRead{client: client}),
		execution.EvaluationTime(fixture.evaluationAt(round)), hold, execution.SupplementScope{All: true})
	if err != nil {
		fixture.t.Fatalf("supplement round %d: %v", round, err)
	}
	return facts
}

// standing is an alert's kind as of a round, by the events written up to it: "" for none.
func (result missedResult) standing(host string, noData bool, round int64) string {
	kind, at := "", int64(0)
	for _, event := range result.events {
		if event.host == host && event.noData == noData && event.round <= round && event.round >= at {
			kind, at = event.kind, event.round
		}
	}
	return kind
}

// late is the threshold alerts of kept that recovered later here, by how many rounds: until the next is raised, or for
// good.
func (result missedResult) late(kept missedResult) (late []string) {
	for _, event := range kept.events {
		if event.kind != contract.TriggerEventRecovery || event.noData || slices.Contains(result.events, event) {
			continue
		}
		at := int64(0)
		for _, own := range result.events {
			if own.host == event.host && !own.noData && own.round > event.round && (at == 0 || own.round < at) {
				at = own.round
				if own.kind != event.kind {
					at = -own.round
				}
			}
		}
		late = append(late, fmt.Sprintf("%s: next said at round %d", event, at))
	}
	return late
}

// against is what the run did that the same world with its supplemented rounds never lost did not, the four kinds a
// supplement can get wrong: an event written twice, one raised that was not or not raised that was, a recovery of an
// alert that stands, and an alert left open that ended. A round given up is lost in both, so a supplement over the hole
// it leaves is held to what the round itself decides over it today.
func (result missedResult) against(kept missedResult, world missedWorld) (wrong []string) {
	for id, times := range result.ids {
		if times > 1 && !result.redelivered {
			wrong = append(wrong, fmt.Sprintf("event %s written %d times", id, times))
		}
	}
	count := func(events []missedEvent) map[missedEvent]int {
		counted := map[missedEvent]int{}
		for _, event := range events {
			counted[event]++
		}
		return counted
	}
	got, want := count(result.events), count(kept.events)
	for event, times := range got {
		if event.kind == contract.TriggerEventRecovery && times == 1 && result.standing(event.host, event.noData, event.round-1) != contract.TriggerEventAbnormal {
			// Said again of an alert already ended, as a process that knows it by the link's search does until it
			// searches again.
			continue
		}
		switch {
		case times > 1:
			wrong = append(wrong, fmt.Sprintf("%s, %d times", event, times))
		case event.kind == contract.TriggerEventAbnormal && !event.noData && want[event] == 0:
			wrong = append(wrong, "raised though never raised had it not been lost: "+event.String())
		case event.kind == contract.TriggerEventAbnormal && event.noData && kept.standing(event.host, true, event.round) != contract.TriggerEventAbnormal:
			wrong = append(wrong, "raised though not standing had it not been lost: "+event.String())
		case event.kind == contract.TriggerEventRecovery && !event.noData && kept.standing(event.host, false, event.round) != contract.TriggerEventRecovery:
			wrong = append(wrong, "recovered though standing had it not been lost: "+event.String())
		case event.kind == contract.TriggerEventRecovery && event.noData && event.host != "" && !world.backBy(event.host, result.raisedBefore(event), event.round):
			wrong = append(wrong, "recovered with no data back: "+event.String())
		}
	}
	for event := range want {
		if event.kind == contract.TriggerEventAbnormal && !event.noData && got[event] == 0 {
			wrong = append(wrong, "not raised: "+event.String())
		}
	}
	for _, host := range []string{lifecycleHostA, lifecycleHostB} {
		for _, noData := range []bool{false, true} {
			if last, end := kept.standing(host, noData, world.rounds()), result.standing(host, noData, world.rounds()); last == contract.TriggerEventRecovery && end == contract.TriggerEventAbnormal {
				wrong = append(wrong, fmt.Sprintf("the alert of %q (no-data %t) is open at the end, ended had none been lost", host, noData))
			}
		}
	}
	sort.Strings(wrong)
	return wrong
}

// randomMissedWorld is a world of two hosts crossing the threshold and going quiet at random, and the rounds lost: one
// or two in a row - a third puts the Query Group in the query cooldown, another case's - and, apart, none within quiet
// rounds of a point missing, whose no-data memory the caller's supplements do not read. The last rounds are quiet and
// answered, long enough for what stands to end.
func randomMissedWorld(random *rand.Rand, length, tail int, apart bool) (missedWorld, map[int64]bool) {
	const quiet = 4
	lost := map[int64]bool{}
	for round := int64(3); round <= int64(length); round++ {
		if random.Intn(5) == 0 {
			lost[round] = true
			if round < int64(length) && random.Intn(2) == 0 {
				round++
				lost[round] = true
			}
			round += 2
		}
	}
	near := func(round int64) bool {
		for at := round - quiet; at <= round+quiet; at++ {
			if lost[at] {
				return true
			}
		}
		return false
	}
	world := missedWorld{}
	for _, host := range []string{lifecycleHostA, lifecycleHostB} {
		points := make([]byte, 0, length+tail)
		over := false
		for round := int64(1); round <= int64(length); round++ {
			if over = over != (random.Intn(3) == 0); over {
				points = append(points, 'A')
			} else {
				points = append(points, 'n')
			}
			if (!apart || !near(round)) && random.Intn(4) == 0 {
				points[len(points)-1] = '.'
			}
		}
		world[host] = string(points) + strings.Repeat("n", tail)
	}
	return world, lost
}

// missedWorlds is how many random worlds a case plays: ALARMD_MISSED_WORLDS, a change to missed rounds' own check, or a
// few of them - each is a process's worth of Redis and Workers, and forty at once hold 5 GB.
func missedWorlds() int64 {
	if worlds, err := strconv.ParseInt(os.Getenv("ALARMD_MISSED_WORLDS"), 10, 64); err == nil && worlds > 0 {
		return worlds
	}
	if testing.Short() {
		return 3
	}
	return 10
}

// Rounds the provider answered out of time and supplemented before the next one leave the events of a run they were
// never lost in: no event twice, none more and none fewer raised, no recovery of an alert that stands, none left open.
// Random worlds, over trigger windows of one to four points, no-data on, and the Query Group restarted or moved between
// the lost round and its supplement, or its supplements run twice, in half of them each. The oldest of a run of lost
// rounds is refused in half of them, in both runs: the rest are supplemented over the hole it leaves, and decide over it
// what the rounds themselves do.
func TestRoundsLostAndSupplementedWriteWhatRoundsNeverLostDo(t *testing.T) {
	const length, tail = 16, 12
	for seed := int64(1); seed <= missedWorlds(); seed++ {
		t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewSource(seed))
			world, lost := randomMissedWorld(random, length, tail, true)
			window := 1 + random.Intn(4)
			strategy := lifecycleStrategy{revision: 7, continuous: 2, targets: []string{lifecycleHostA, lifecycleHostB},
				dimensions: lifecycleHostPair, checkWindow: window, triggerCount: 1 + random.Intn(window), recoveryWindow: 1 + random.Intn(3)}
			replaced, again, givenUp := map[int64]string{}, map[int64]bool{}, map[int64]bool{}
			for round := int64(1); round <= length; round++ {
				if lost[round] && random.Intn(2) == 0 {
					replaced[round+1] = "alarmd-worker-" + strconv.Itoa(random.Intn(2))
				}
				again[round+1] = lost[round] && random.Intn(2) == 0
				if lost[round] && !lost[round-1] && random.Intn(2) == 0 {
					givenUp[round] = true
				}
			}
			kept := missedRun{strategy: strategy, world: world, lost: givenUp, givenUp: givenUp}.play(t)
			broken := missedRun{strategy: strategy, world: world, lost: lost, replaced: replaced, again: again, givenUp: givenUp}.play(t)
			t.Logf("trigger %d of %d, recovery %d, replaced %v, given up %v\n%s\n%s\nfacts %+v", strategy.triggerCount, window, strategy.recoveryWindow, replaced, givenUp,
				world.say(lifecycleHostA, lost), world.say(lifecycleHostB, lost), broken.facts)
			if wrong := broken.against(kept, world); len(wrong) > 0 {
				t.Fatalf("%s\nkept %v\nbroken %v", strings.Join(wrong, "\n"), kept.events, broken.events)
			}
			raised := 0
			for _, event := range kept.events {
				if event.kind == contract.TriggerEventAbnormal && !event.noData && lost[event.round] && !givenUp[event.round] {
					raised++
				}
			}
			t.Logf("%d events of supplemented rounds had they not been lost", raised)
		})
	}
}

// The same with nothing done for the rounds: the first round answered after lost ones asks for them again and judges
// them before itself (018). Points are missing anywhere here, so a no-data alert stands over a lost round and the data
// comes back in it; in half of the worlds the acknowledgement of a batch of that round's is lost - of a supplemented
// round's events, or of its own - and it is tried again, on its Worker or on another. The oldest of a run of lost rounds
// is refused in a third of them, in both runs: no later read answers it, and the rest are judged over the hole it leaves.
func TestARoundJudgesTheRoundsLostBeforeIt(t *testing.T) {
	const length, tail = 16, 12
	for seed := int64(1); seed <= missedWorlds(); seed++ {
		t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewSource(seed))
			world, lost := randomMissedWorld(random, length, tail, false)
			window := 1 + random.Intn(4)
			strategy := lifecycleStrategy{revision: 7, continuous: 2, targets: []string{lifecycleHostA, lifecycleHostB},
				dimensions: lifecycleHostPair, checkWindow: window, triggerCount: 1 + random.Intn(window), recoveryWindow: 1 + random.Intn(3)}
			broken := missedRun{strategy: strategy, world: world, lost: lost, itself: true, replaced: map[int64]string{}, retried: map[int64]string{}}
			interrupted := random.Intn(2) == 0
			for round := int64(1); round <= length; round++ {
				if !lost[round] || lost[round+1] {
					continue
				}
				if random.Intn(2) == 0 {
					broken.replaced[round+1] = "alarmd-worker-" + strconv.Itoa(random.Intn(2))
				}
				if interrupted {
					if broken.ackLost == nil {
						broken.ackLost = map[int64]int{}
					}
					broken.ackLost[round+1] = 1 + random.Intn(3)
					if random.Intn(2) == 0 {
						broken.retried[round+1] = "alarmd-worker-" + strconv.Itoa(random.Intn(2))
					}
				}
			}
			broken.ackDown = random.Intn(2) == 0
			broken.givenUp = map[int64]bool{}
			for round := int64(1); round <= length; round++ {
				if lost[round] && !lost[round-1] && random.Intn(3) == 0 {
					broken.givenUp[round] = true
				}
			}
			kept := missedRun{strategy: strategy, world: world, lost: broken.givenUp, givenUp: broken.givenUp}.play(t)
			result := broken.play(t)
			t.Logf("trigger %d of %d, recovery %d, replaced %v, refused %v, acknowledgements lost %v (the broker not reached from there %t), retried on %v\n%s\n%s", strategy.triggerCount, window,
				strategy.recoveryWindow, broken.replaced, broken.givenUp, broken.ackLost, broken.ackDown, broken.retried, world.say(lifecycleHostA, lost), world.say(lifecycleHostB, lost))
			// The guard a lost round leaves stands over its supplement: a recovery is held as long as it is without one.
			t.Logf("recoveries not at their round: %q", result.late(kept))
			if wrong := result.against(kept, world); len(wrong) > 0 {
				t.Fatalf("%s\nkept %v\nbroken %v", strings.Join(wrong, "\n"), kept.events, result.events)
			}
			// Never more than two in a row: none is past the rounds one round asks for.
			want := map[execution.ReaskOutcome]int{execution.ReaskReasked: len(lost) - len(broken.givenUp), execution.ReaskNotTransient: len(broken.givenUp)}
			maps.DeleteFunc(want, func(_ execution.ReaskOutcome, rounds int) bool { return rounds == 0 })
			if !maps.Equal(result.ended, want) {
				t.Fatalf("the missed rounds counted %v, want %v", result.ended, want)
			}
		})
	}
}

// Two hosts normal long enough that a round writes nothing of them: their State stands where it was last written, and
// their Plan's stable segment says they were judged since. The rounds lost next are judged for each all the same - the
// one that crossed the threshold in them raises when it would have, and the one that did not is written for nothing.
func TestTheRoundsLostAreJudgedForSeriesNotWrittenBeforeThem(t *testing.T) {
	world := missedWorld{lifecycleHostA: "nnnnnnnnnnAAAnnnnnn", lifecycleHostB: "nnnnnnnnnnnnnnnnnnn"}
	const quiet, ends = int64(10), int64(13)
	for _, count := range []int{2, 3} {
		strategy := lifecycleStrategy{revision: 7, continuous: 2, targets: []string{lifecycleHostA, lifecycleHostB},
			dimensions: lifecycleHostPair, checkWindow: 3, triggerCount: count, recoveryWindow: 2,
			base: time.Now().Unix()/60*60 + 3600}
		kept := missedRun{strategy: strategy, world: world}.play(t)
		if kept.recorded[quiet] != 0 {
			// One round a day, at a time of day of its own, a Plan writes its State whole: an hour on is not it.
			strategy.base += 3600
			kept = missedRun{strategy: strategy, world: world}.play(t)
		}
		for name, replaced := range map[string]map[int64]string{"the same worker": nil, "another worker": {ends: "alarmd-worker-1"}} {
			t.Run(fmt.Sprintf("%d of 3, %s", count, name), func(t *testing.T) {
				result := missedRun{strategy: strategy, world: world, itself: true, replaced: replaced, lost: map[int64]bool{11: true, 12: true}}.play(t)
				if kept.recorded[1] == 0 || kept.recorded[quiet] != 0 || result.recorded[quiet] != 0 {
					t.Fatalf("State records written by round %v and %v, want some at first and none at round %d: the case is not its own", kept.recorded, result.recorded, quiet)
				}
				raised := result.raisedAt(lifecycleHostA, ends)
				if wrong := result.against(kept, world); len(wrong) > 0 || !raised {
					t.Fatalf("raised at round %d %t; %s\nkept %v\nbroken %v\nwritten %v, %v", ends, raised, strings.Join(wrong, "\n"), kept.events, result.events,
						kept.recorded, result.recorded)
				}
				if last := world.rounds(); result.recorded[last] != kept.recorded[last] {
					t.Fatalf("round %d writes %d State records, with none lost %d: %v, %v", last, result.recorded[last], kept.recorded[last], result.recorded, kept.recorded)
				}
			})
		}
	}
}

// One lost round, as many as one round asks for, and one more, through the cooldown three in a row put the Query Group
// in: every one of them is answered later itself, asked for again, or given up by name - once, and none unsaid - and
// what is given up is all that is missing.
func TestTheRoundsLostInARowAreAllAccountedFor(t *testing.T) {
	const first = int64(5)
	// B is over its threshold for the second time at the first of them, A within those asked for.
	world := missedWorld{lifecycleHostA: "nnnnnnnAAnnnnnnnnnnnnnnnn", lifecycleHostB: "nnnAAnnnnnnnnnnnnnnnnnnnn"}
	strategy := lifecycleStrategy{revision: 7, continuous: 2, targets: []string{lifecycleHostA, lifecycleHostB},
		dimensions: lifecycleHostPair, checkWindow: 3, triggerCount: 2, recoveryWindow: 2}
	bound := int64(execution.ReaskRounds(3))
	for _, rounds := range []int64{1, 3, bound, bound + 1} {
		t.Run(strconv.FormatInt(rounds, 10), func(t *testing.T) {
			t.Parallel()
			lost := map[int64]bool{}
			for round := first; round < first+rounds; round++ {
				lost[round] = true
			}
			kept := missedRun{strategy: strategy, world: world, minutes: true}.play(t)
			if !kept.raisedAt(lifecycleHostB, first) || !kept.raisedAt(lifecycleHostA, 9) {
				t.Fatalf("with none lost the events are %v, want B raised at %d and A at 9: the case is not its own", kept.events, first)
			}
			result := missedRun{strategy: strategy, world: world, itself: true, minutes: true, lost: lost}.play(t)
			reasked, given, later := result.ended[execution.ReaskReasked], 0, 0
			for outcome, count := range result.ended {
				if outcome != execution.ReaskReasked {
					given += count
				}
			}
			for round := range lost {
				if result.answered[round] {
					later++
				}
			}
			t.Logf("of %d lost, %d answered later themselves; the rest %v", rounds, later, result.ended)
			if reasked+given+later != int(rounds) || given != int(max(rounds-bound, 0)) {
				t.Errorf("%d reasked, %d given up and %d answered later, want %d in all and %d given up", reasked, given, later, rounds, max(rounds-bound, 0))
			}
			if given > 0 {
				// The oldest is the one given up.
				kept.events = slices.DeleteFunc(kept.events, func(event missedEvent) bool { return event.host == lifecycleHostB })
			}
			if wrong := result.against(kept, world); len(wrong) > 0 {
				t.Fatalf("%s\nkept %v\nbroken %v", strings.Join(wrong, "\n"), kept.events, result.events)
			}
		})
	}
}

// raisedAt is whether host was raised at round.
func (result missedResult) raisedAt(host string, round int64) bool {
	return slices.Contains(result.events, missedEvent{round: round, host: host, kind: contract.TriggerEventAbnormal})
}

// Rounds lost before the strategy was edited are of a content no longer run: they are given up by that, each counted,
// and the ones lost after it are judged as the edited strategy judges them. What it judges is no different for the
// rounds given up before it.
func TestTheRoundsLostBeforeAnEditAreGivenUp(t *testing.T) {
	const after = int64(6)
	strategy := lifecycleStrategy{revision: 7, continuous: 2, targets: []string{lifecycleHostA, lifecycleHostB},
		dimensions: lifecycleHostPair, checkWindow: 3, triggerCount: 2, recoveryWindow: 2}
	edited := strategy
	edited.revision, edited.edit = 8, editThreshold
	length := int(after) + 20
	quiet := strings.Repeat("n", length)
	first := missedRun{strategy: strategy, world: missedWorld{lifecycleHostA: quiet, lifecycleHostB: quiet}, changed: &edited, changedAfter: after}.play(t).changedFrom
	over := func(from int64) string {
		points := []byte(quiet)
		points[from-1], points[from] = 'A', 'A'
		return string(points)
	}
	// B crosses in the last rounds of the strategy as it was, A in the first ones of it edited.
	world := missedWorld{lifecycleHostA: over(first), lifecycleHostB: over(first - 2)}
	kept := missedRun{strategy: strategy, world: world, changed: &edited, changedAfter: after}.play(t)
	if kept.changedFrom != first || !kept.raisedAt(lifecycleHostB, first-1) || !kept.raisedAt(lifecycleHostA, first+1) {
		t.Fatalf("with none lost, edited from round %d and then %d, the events are %v, want B raised at %d and A at %d: the case is not its own",
			first, kept.changedFrom, kept.events, first-1, first+1)
	}
	kept.events = slices.DeleteFunc(kept.events, func(event missedEvent) bool { return event.host == lifecycleHostB })
	// Two in a row: a third would put the Query Group in cooldown.
	for _, past := range []int64{0, 1} {
		t.Run(fmt.Sprintf("%d lost before it and %d after", 2-past, past), func(t *testing.T) {
			lost, want := map[int64]bool{}, map[execution.ReaskOutcome]int{execution.ReaskConfigChanged: int(2 - past)}
			for round := first - 2 + past; round < first+past; round++ {
				lost[round] = true
			}
			if past > 0 {
				want[execution.ReaskReasked] = int(past)
			}
			result := missedRun{strategy: strategy, world: world, itself: true, lost: lost, changed: &edited, changedAfter: after}.play(t)
			if wrong := result.against(kept, world); len(wrong) > 0 || !maps.Equal(result.ended, want) || result.changedFrom != first {
				t.Fatalf("edited from round %d, want %d; counted %v, want %v; %s\nkept %v\nbroken %v", result.changedFrom, first, result.ended, want,
					strings.Join(wrong, "\n"), kept.events, result.events)
			}
		})
	}
}
