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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// outageUQ is a query service that is down or not: down, it answers every
// query 504; up, it answers a query with each minute of the range asked, so
// a query from earlier brings the minutes before with it, as the query
// service does. What a series has at a minute is the case's, by the Slot
// that judges it, counted from origin's.
type outageUQ struct {
	server *httptest.Server
	down   atomic.Bool
	origin atomic.Int64
	// refused says which queries are refused while it is up, for the samples
	// they read (sampleLimitAnswer).
	refused atomic.Pointer[func(outageQuery) bool]
	// part is what the storage has of a query it answers in part, nil of one
	// it answers whole: of the value of a host at a Slot, what it says it is,
	// and whether it says anything.
	part atomic.Pointer[func(outageQuery) partOfAnswer]
	// unanswered says which queries are answered 504 while it is up.
	unanswered atomic.Pointer[func(outageQuery) bool]
	values     map[string]func(slot int64) float64

	mu    sync.Mutex
	asked []outageQuery
}

// partOfAnswer is what an answer in part says of a host's value at a Slot.
type partOfAnswer func(host string, slot int64, value float64) (float64, bool)

// outageQuery is one query that arrived: the first and last Slot whose
// minutes it asked for, and whether the service was down.
type outageQuery struct {
	first, last int64
	down        bool
}

func startOutageUQ(t *testing.T, values map[string]func(slot int64) float64) *outageUQ {
	t.Helper()
	uq := &outageUQ{values: values}
	hosts := make([]string, 0, len(values))
	for host := range values {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	uq.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		start, startErr := strconv.ParseInt(payload.StartTime, 10, 64)
		end, endErr := strconv.ParseInt(payload.EndTime, 10, 64)
		if startErr != nil || endErr != nil {
			http.Error(writer, "no range", http.StatusBadRequest)
			return
		}
		end = askedWindowEnd(end, false)
		slotOf := func(minute int64) int64 { return (minute + 60 - uq.origin.Load()) / 60 }
		first, down := (start+59)/60*60, uq.down.Load()
		uq.mu.Lock()
		query := outageQuery{first: slotOf(first), last: slotOf((end - 1) / 60 * 60), down: down}
		uq.asked = append(uq.asked, query)
		uq.mu.Unlock()
		if unanswered := uq.unanswered.Load(); down || unanswered != nil && (*unanswered)(query) {
			writer.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if refused := uq.refused.Load(); refused != nil && (*refused)(query) {
			http.Error(writer, sampleLimitAnswer, http.StatusBadRequest)
			return
		}
		var part partOfAnswer
		if of := uq.part.Load(); of != nil {
			part = (*of)(query)
		}
		series := make([]string, 0, len(hosts))
		for _, host := range hosts {
			var points []string
			for minute := first; minute < end; minute += 60 {
				value, kept := values[host](slotOf(minute)), true
				if part != nil {
					value, kept = part(host, slotOf(minute), value)
				}
				if kept {
					points = append(points, fmt.Sprintf("[%d,%v]", minute*1000, value))
				}
			}
			if len(points) == 0 {
				continue
			}
			series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["`+
				host+`"],"values":[`+strings.Join(points, ",")+`]}`)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") +
			`],"status":null,"trace_id":"outage","is_partial":` + strconv.FormatBool(part != nil) + `,"result_table_id":["system.cpu"]}`))
	}))
	t.Cleanup(uq.server.Close)
	return uq
}

// queries is the queries that arrived so far.
func (uq *outageUQ) queries() []outageQuery {
	uq.mu.Lock()
	defer uq.mu.Unlock()
	return append([]outageQuery(nil), uq.asked...)
}

// abnormalAt is a series over the threshold at the Slots named and under it
// at every other.
func abnormalAt(slots ...int64) func(int64) float64 {
	return func(slot int64) float64 {
		for _, abnormal := range slots {
			if slot == abnormal {
				return aboveThreshold
			}
		}
		return belowThreshold
	}
}

// saidEvents is what the events say, each by its Slot counted from base, in
// order: all of what a consumer reads that does not name the run it came
// from.
func saidEvents(t *testing.T, base int64, events []contract.TriggerEventV1) []string {
	t.Helper()
	said := make([]string, 0, len(events))
	for _, event := range events {
		levels := make([]string, 0, len(event.LevelResults))
		for _, level := range event.LevelResults {
			trigger, recovery := level.DecisionWindow.Trigger, level.DecisionWindow.Recovery
			began := int64(-1)
			if trigger.AnomalyBeginTime != 0 {
				began = (trigger.AnomalyBeginTime - base) / 60
			}
			levels = append(levels, fmt.Sprintf("%d=%s %d of %d in minutes %d to %d from %d, %d misses", level.LevelID, level.Result,
				trigger.ObservedAnomalies, trigger.RequiredAnomalies, (trigger.WindowStart-base)/60, (trigger.WindowEnd-base)/60, began,
				recovery.ObservedConsecutiveMisses))
		}
		said = append(said, fmt.Sprintf("slot %d strategy %s %s level %d series %s point of minute %d observed %s levels %s",
			(event.EvaluationTime-base)/60, event.PlanRef.StrategyID, event.EventKind, event.PrimaryLevelID, event.RecordRef.Dimensions,
			(event.RecordRef.SourceTime-base)/60, event.Observed.Values, strings.Join(levels, ",")))
	}
	sort.Strings(said)
	return said
}

// runMinute runs the worker's rounds of the Query Group that are due before
// the Slot after slot is, and returns how slot ended: not at all while its
// cooldown holds it.
func (fixture *twoWorkerFixture) runMinute(worker *workerOfTwo, queryGroup execution.QueryGroupIdentity, slot execution.EvaluationTime) string {
	fixture.t.Helper()
	ended, _ := fixture.runMinuteUntil(worker, queryGroup, slot, func(execution.SlotExecutionResult, error) bool { return false })
	return ended
}

// runMinuteUntil is runMinute left at the first attempt stop is true for, by
// what it returned, and says whether one was.
func (fixture *twoWorkerFixture) runMinuteUntil(worker *workerOfTwo, queryGroup execution.QueryGroupIdentity, slot execution.EvaluationTime,
	stop func(execution.SlotExecutionResult, error) bool) (string, bool) {
	fixture.t.Helper()
	runner := settledRunner(fixture.t, worker.bundle, queryGroup)
	end := firstRoundAtMillis(fixture.cfg, queryGroup, int64(slot)+60, 60)
	at := max(fixture.now().UnixMilli(), firstRoundAtMillis(fixture.cfg, queryGroup, int64(slot), 60))
	for at < end {
		fixture.clock.Store(at)
		result, _, err := runner.RunOne(context.Background())
		if err != nil && !errors.Is(err, errOutageSink) && !strings.Contains(err.Error(), notJudgedYet) {
			fixture.t.Fatalf("%s RunOne in the minute of Slot %d: %v", worker.id, slot, err)
		}
		if stop(result, err) {
			return "", true
		}
		if ended := worker.slotEndings(queryGroup)[slot]; ended != "" && !strings.HasPrefix(ended, "/") {
			return ended, false
		}
		at = max(fixture.now().UnixMilli()+1000, runner.NextReadyAt().UnixMilli()+1)
	}
	return "", false
}

// outageRun is one run of the case: the service down for the Slots 2 to
// last, zero for never, the rounds after them up to end, and what happens
// to the worker before the service is up again.
type outageRun struct {
	last, end        int64
	moved, restarted bool
	// weekBack, when it is not nil, has a third strategy that compares with
	// the week before, and is what each series had then, by the Slot a week
	// on.
	weekBack func(slot int64) float64
	// recovers has the alerts of the strategies 1001 and 1004 end at the
	// first round that says so: the deployment is one without the link, whose
	// recoveries go out for the alerts the process opened.
	recovers bool
	// refused says which queries the service refuses, up.
	refused func(outageQuery) bool
	// unanswered says which queries the service does not answer in time, up.
	unanswered func(outageQuery) bool
	// ended is shown the worker that ran the last Slot.
	ended func(holder *workerOfTwo)
	// refuse is what the sink says of each batch, a Slot's, from the round
	// after the outage on.
	refuse func(slot int64, events []contract.TriggerEventV1) error
	// away is what the sink answers every batch with, from the round after
	// the outage on, until the minute of the Slot back; and asked is told of
	// each batch and whether it was written.
	away  error
	back  int64
	asked func(slot int64, events []contract.TriggerEventV1, written bool)
	// takes is how long writing the events of one of the outage's rounds
	// takes, by the workers' clock.
	takes time.Duration
	// movedOn moves the Query Group once an attempt of that round returned
	// what it is true for: begun on one worker, it is resumed on the other.
	movedOn func(execution.SlotExecutionResult, error) bool
	// movedAt moves the Query Group to the other worker before the minute of
	// that Slot, and restartedAt restarts the one that holds it.
	movedAt, restartedAt int64
	// part is what the storage answers in part (outageUQ.part), and edit
	// changes a strategy of the case before it is stored.
	part func(outageQuery) partOfAnswer
	edit func(id int64, strategy map[string]any)
}

// notJudgedYet is what the error of an attempt held for a lost round says.
const notJudgedYet = "of the Slot is not judged yet"

// errOutageSink is a sink's failure of the case's.
var errOutageSink = errors.New("the brokers did not acknowledge")

const outageFirst = int64(2)

// weekOfSlots is how many Slots a week is.
const weekOfSlots = int64(7 * 24 * 60)

// run runs the Slots 1 to end and returns the events all the workers wrote,
// and the queries the service was asked.
func (run outageRun) run(t *testing.T, burst func(int64) float64) ([]string, []outageQuery) {
	t.Helper()
	series, plans := map[string]func(int64) float64{"burst": burst, "steady": abnormalAt()}, 2
	if run.weekBack != nil {
		plans = 3
		for host, now := range series {
			series[host] = func(slot int64) float64 {
				if slot < -weekOfSlots/2 {
					return run.weekBack(slot + weekOfSlots)
				}
				return now(slot)
			}
		}
	}
	uq := startOutageUQ(t, series)
	fixture := startTwoWorkerFixtureWith(t, func(cfg *config.Config) {
		cfg.PhaseTwo.Access.UQEndpoint = uq.server.URL
		if run.recovers {
			cfg.PhaseTwo.Linkd, cfg.PhaseTwo.Output.Protocol = config.LinkdConfig{}, config.OutputProtocolNative
		}
	},
		func(ctx context.Context, client *redis.Client, _ config.Config) {
			recovers := func(strategy map[string]any) {
				if !run.recovers {
					return
				}
				strategy["strategy_revision"] = 7
				for _, detect := range strategy["detects"].([]any) {
					detect.(map[string]any)["trigger_config"] = map[string]any{"count": 1, "check_window": 1}
				}
			}
			if stored, err := client.Get(ctx, "alarm-config.strategy_1002").Bytes(); run.recovers && err == nil {
				// The protocol takes a strategy with its revision: the
				// fixture's own strategy too.
				var strategy map[string]any
				if err := json.Unmarshal(stored, &strategy); err != nil {
					t.Fatal(err)
				}
				strategy["strategy_revision"] = 7
				revised, err := json.Marshal(strategy)
				if err != nil {
					t.Fatal(err)
				}
				client.Set(ctx, "alarm-config.strategy_1002", revised, 0)
			}
			strategies := map[int64][]byte{
				1001: sharedGroupStrategy(t, 1001, 1725000000, func(strategy map[string]any) {
					recovers(strategy)
					if run.edit != nil {
						run.edit(1001, strategy)
					}
				}),
				// Fires on what the outage's rounds, and the ones after,
				// had together; its window is how many rounds are judged
				// late at most.
				1003: sharedGroupStrategy(t, 1003, 1725000000, func(strategy map[string]any) {
					for _, detect := range strategy["detects"].([]any) {
						detect.(map[string]any)["trigger_config"] = map[string]any{"count": 4, "check_window": 8}
					}
					if run.recovers {
						strategy["strategy_revision"] = 7
					}
					if run.edit != nil {
						run.edit(1003, strategy)
					}
				}),
			}
			if run.weekBack != nil {
				strategies[1004] = sharedGroupStrategy(t, 1004, 1725000000, func(strategy map[string]any) {
					for _, algorithm := range strategy["items"].([]any)[0].(map[string]any)["algorithms"].([]any) {
						algorithm.(map[string]any)["type"] = "SimpleYearRound"
						algorithm.(map[string]any)["config"] = map[string]any{"floor": nil, "ceil": 50}
					}
					recovers(strategy)
				})
			}
			installSharedGroup(t, ctx, client, strategies)
		}, plans)
	uq.origin.Store(fixture.base)
	if run.refused != nil {
		uq.refused.Store(&run.refused)
	}
	if run.unanswered != nil {
		uq.unanswered.Store(&run.unanswered)
	}
	if run.part != nil {
		uq.part.Store(&run.part)
	}
	group, holder := fixture.queryGroup, fixture.a
	workers := []*workerOfTwo{fixture.a, fixture.b}
	slotAt := func(slot int64) execution.EvaluationTime { return execution.EvaluationTime(fixture.base + slot*60) }
	move := func(to *workerOfTwo, why string) {
		fixture.placement.pin(to.id, group)
		fixture.reconcile(why, func() bool { return to.holds()[group] && settledRunner(t, to.bundle, group) != nil })
		holder = to
	}
	if run.restarted || run.restartedAt > 0 {
		move(fixture.b, "the move before the case")
	}
	if ended := fixture.runMinute(holder, group, slotAt(1)); ended != fullEnding {
		t.Fatalf("Slot 1 ended %q, want FULL_COMPLETED", ended)
	}
	restart := func(why string) {
		if err := fixture.b.bundle.Shutdown(context.Background()); err != nil {
			t.Fatalf("shutdown of worker-b: %v", err)
		}
		fixture.b = fixture.openWorker("worker-b")
		workers = append(workers, fixture.b)
		move(fixture.b, why)
	}
	minute := int64(0)
	for slot := outageFirst; slot <= run.end; slot++ {
		minute = slot
		uq.down.Store(slot <= run.last)
		if slot == run.movedAt || slot == run.restartedAt {
			held := holder
			if slot == run.movedAt {
				other := fixture.a
				if holder == fixture.a {
					other = fixture.b
				}
				move(other, "the move at the case's Slot")
			} else {
				restart("the restart at the case's Slot")
			}
			holder.events.mu.Lock()
			holder.events.refuse = held.events.refuse
			holder.events.mu.Unlock()
		}
		if slot == run.last+1 {
			holder.events.mu.Lock()
			if run.refuse != nil || run.takes > 0 || run.asked != nil {
				holder.events.refuse = func(events []contract.TriggerEventV1) error {
					if len(events) == 0 {
						return nil
					}
					slot := (events[0].EvaluationTime - fixture.base) / 60
					if slot <= run.last {
						fixture.clock.Add(run.takes.Milliseconds())
					}
					if run.asked != nil {
						away := minute < run.back
						run.asked(slot, events, !away)
						if away {
							return run.away
						}
						return nil
					}
					if run.refuse == nil {
						return nil
					}
					return run.refuse(slot, events)
				}
			}
			holder.events.mu.Unlock()
			switch {
			case run.moved:
				move(fixture.b, "the move in the outage")
			case run.restarted:
				restart("the restart in the outage")
			case run.movedOn != nil:
				if ended, stopped := fixture.runMinuteUntil(holder, group, slotAt(slot), run.movedOn); !stopped {
					t.Fatalf("Slot %d ended %q, want an attempt of it to fail as the case has it: the case tests nothing", slot, ended)
				}
				move(fixture.b, "the move of the round begun")
			}
		}
		if ended := fixture.runMinute(holder, group, slotAt(slot)); run.last == 0 && run.part == nil && ended != fullEnding {
			t.Fatalf("Slot %d ended %q without an outage, want FULL_COMPLETED", slot, ended)
		}
	}
	if ended := holder.slotEndings(group)[slotAt(run.end)]; ended == "" && run.back <= run.end {
		t.Fatalf("Slot %d, the last after the outage, did not end; endings %v", run.end, holder.slotEndings(group))
	}
	if run.ended != nil {
		run.ended(holder)
	}
	var events []contract.TriggerEventV1
	for _, worker := range workers {
		if held := worker.bundle.dependencies.Flights.QueryPermitOccupancy(); held.MissedInflight != 0 {
			t.Errorf("%s holds %d permits of missed rounds with none being read", worker.id, held.MissedInflight)
		}
		events = append(events, worker.events.snapshot()...)
		for _, observation := range worker.observed() {
			if read := observation.MissedRoundsRead; read != nil {
				t.Logf("%s asked for the Slots %d to %d: %v in %d queries, waited %d ms, took %d ms, failure %q",
					worker.id, (read.First-fixture.base)/60, (read.Last-fixture.base)/60,
					read.Outcomes, read.Queries, read.WaitedMillis, read.TookMillis, read.Failure)
			}
		}
	}
	noAlertEndedByAnEarlierRound(t, fixture.base, events)
	return saidEvents(t, fixture.base, events), uq.queries()
}

// noAlertEndedByAnEarlierRound holds of events in the order they were written:
// once an alert is told of a round, no round before it tells the alert's end,
// which a reader of the events takes for the end of the alert it has open.
func noAlertEndedByAnEarlierRound(t *testing.T, base int64, events []contract.TriggerEventV1) {
	t.Helper()
	open := map[string]int64{}
	for _, event := range events {
		alert, slot := fmt.Sprintf("strategy %s series %s", event.PlanRef.StrategyID, event.RecordRef.Dimensions), (event.EvaluationTime-base)/60
		if last, alerted := open[alert]; alerted && slot < last && event.EventKind == contract.TriggerEventRecovery {
			t.Errorf("%s: %s of Slot %d was written after the alert of Slot %d", alert, event.EventKind, slot, last)
		}
		if event.EventKind == contract.TriggerEventAbnormal {
			open[alert] = max(open[alert], slot)
		}
	}
}

// A query service down for three rounds in a row puts the Query Group in the
// cooldown, and what runs first at its end is the held Slot's replay. The
// first round the service answers judges the rounds lost before it, oldest
// first, and then itself: what the workers wrote is what they write when the
// service was never down, each alert once and at the time of its own point.
// So it is when the outage outlasts the cooldown and rounds of it were given
// up without a query, with the Query Group on another worker by then, and
// with its worker restarted. It is one query more, asked once the service
// has answered, and none while it is down.
func TestTheRoundsOfAnOutageAreJudgedOnceByTheRoundThatEndsIt(t *testing.T) {
	for _, outage := range []struct {
		name     string
		last     int64
		gaveSome bool
	}{{"three rounds", 4, false}, {"past the cooldown", 8, true}} {
		end := outage.last + 5
		burst := abnormalAt(outage.last-1, outage.last, outage.last+1, outage.last+3)
		want, plain := outageRun{end: end}.run(t, burst)
		if len(want) == 0 {
			t.Fatal("the run without an outage wrote no event: the case tests nothing")
		}
		for name, run := range map[string]outageRun{
			"on the worker it failed on": {},
			"moved to another worker":    {moved: true},
			"on its worker restarted":    {restarted: true},
		} {
			run.last, run.end = outage.last, end
			t.Run(outage.name+"/"+name, func(t *testing.T) {
				got, queries := run.run(t, burst)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("the events after the outage:\n%s\nwant those without one:\n%s\nqueries %+v", strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
				}
				down, late := int64(0), 0
				for index, query := range queries {
					switch {
					case query.down:
						down++
						if query.first != query.last {
							t.Errorf("the service was asked for the Slots %d to %d while down, want one Slot a query", query.first, query.last)
						}
					case query.first == outageFirst:
						// Asked by the round answered just before, for every
						// round lost before it: in the case past the cooldown
						// that is the held Slot's replay, a round of the
						// outage itself.
						late++
						answered := queries[index-1]
						if answered.down || answered.first != answered.last || query.last != answered.first-1 {
							t.Errorf("the lost rounds were asked for as the Slots %d to %d after the query %+v, want every one before the Slot that was answered",
								query.first, query.last, answered)
						}
						if outage.gaveSome && answered.first > outage.last {
							t.Errorf("Slot %d was answered first, want one the cooldown held", answered.first)
						}
					case query.first != query.last:
						t.Errorf("the service was asked for the Slots %d to %d, want one Slot a query but for the lost rounds'", query.first, query.last)
					}
				}
				if rounds := outage.last - outageFirst + 1; (down < rounds) != outage.gaveSome {
					t.Errorf("%d queries over the %d rounds of the outage, some given up in the cooldown %t", down, rounds, outage.gaveSome)
				}
				if late != 1 {
					t.Errorf("the lost rounds were asked for %d times, want once", late)
				}
				if len(queries) > len(plain)+1 {
					t.Errorf("%d queries with the outage, %d without: more than one more", len(queries), len(plain))
				}
			})
		}
	}
}

// The storage takes no query over the range of all the rounds lost, only over
// one of theirs: refused for the three, they are asked for again as the newest
// alone, which is judged. The two before it are given up, counted and said why,
// and the rounds after are judged as ever.
func TestTheLostRoundsTheStorageRefusesTogetherAreAskedForInFewer(t *testing.T) {
	const last, end = int64(4), int64(8)
	burst := abnormalAt(outageFirst, last, last+2)
	whole, _ := outageRun{end: end}.run(t, burst)
	want := withoutSlots(whole, map[int64]int{outageFirst: 1})
	if len(want) == len(whole) {
		t.Fatalf("no alert at Slot %d without an outage: the case tests nothing:\n%s", outageFirst, strings.Join(whole, "\n"))
	}
	var failures []string
	got, queries := outageRun{last: last, end: end, refused: func(query outageQuery) bool { return query.first != query.last }, ended: func(holder *workerOfTwo) {
		for outcome, rounds := range map[execution.ReaskOutcome]float64{execution.ReaskAskFailed: 2, execution.ReaskReasked: 1} {
			if got := counterValue(t, holder.recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)}); got != rounds {
				t.Errorf("%v lost rounds are counted %s, want %v", got, outcome, rounds)
			}
		}
		for _, observation := range holder.observed() {
			if read := observation.MissedRoundsRead; read != nil {
				failures = append(failures, fmt.Sprintf("%v %s", read.Outcomes, read.Failure))
			}
		}
	}}.run(t, burst)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the events after the outage:\n%s\nwant those without one, less Slot %d's:\n%s", strings.Join(got, "\n"), outageFirst, strings.Join(want, "\n"))
	}
	if !reflect.DeepEqual(failures, []string{"[reasked:1 ask_failed:2] sample_limit"}) {
		t.Errorf("the read of the lost rounds says %q", failures)
	}
	together := 0
	for index, query := range queries {
		if query.first == query.last {
			continue
		}
		together++
		if next := queries[index+1]; next.first != query.last || next.last != query.last {
			t.Errorf("refused for the Slots %d to %d, the service is asked for %d to %d next, want the newest alone", query.first, query.last, next.first, next.last)
		}
	}
	if together != 1 {
		t.Errorf("%d queries of more than one Slot, want the one refused; %+v", together, queries)
	}
}

// The answer for the lost rounds is in at once, and judging the first takes
// 2.2 seconds of the five to six there are. As long over each, the two left
// would take until 6.6: the older gives its place up, counted for want of
// time, the newer is judged by 4.4, and the round alerts for itself. At four
// seconds each there is time for neither. Two lost rounds have not put the
// Query Group in the cooldown: the attempt ends there instead, and the next has
// its time over and judges the second.
func TestTheLostRoundsJudgedSlowlyLeaveTheRoundItsTime(t *testing.T) {
	for _, tc := range []struct {
		last    int64
		takes   time.Duration
		alerted []string
	}{
		{4, 2200 * time.Millisecond, []string{"slot 2", "slot 4", "slot 5"}},
		{4, 4 * time.Second, []string{"slot 2", "slot 5"}},
		{3, 4 * time.Second, []string{"slot 2", "slot 3", "slot 4"}},
	} {
		t.Run(fmt.Sprintf("%d lost, %s", tc.last-outageFirst+1, tc.takes), func(t *testing.T) {
			last, end, lost := tc.last, tc.last+2, float64(tc.last-outageFirst+1)
			// The round's own alert is not a lost round's.
			judged := float64(len(tc.alerted) - 1)
			got, _ := outageRun{last: last, end: end, takes: tc.takes, ended: func(holder *workerOfTwo) {
				for outcome, want := range map[execution.ReaskOutcome]float64{execution.ReaskReasked: judged, execution.ReaskNoTime: lost - judged} {
					if got := counterValue(t, holder.recorder, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)}); got != want {
						t.Errorf("%v rounds are counted %s, want %v", got, outcome, want)
					}
				}
			}}.run(t, abnormalAt(2, 3, last, last+1))
			var alerted []string
			for _, event := range got {
				if slot, of, _ := strings.Cut(event, " strategy 1001 "); strings.HasPrefix(of, contract.TriggerEventAbnormal) {
					alerted = append(alerted, slot)
				}
			}
			if !slices.Equal(alerted, tc.alerted) {
				t.Errorf("the strategy alerted at %q, want %q; the events:\n%s", alerted, tc.alerted, strings.Join(got, "\n"))
			}
		})
	}
}

// A strategy that compares with the week before has a second query for each
// of its rounds, and so for the lost ones: each is sent once for all of them,
// and each round lost is compared with the week before of its own minute. The
// series is over what it had a week before in one of the outage's rounds and
// as high in the next, where the week before was higher still.
func TestTheLostRoundsAreComparedWithTheWeekBeforeTheirOwn(t *testing.T) {
	const last, end = int64(4), int64(8)
	burst := abnormalAt(last-1, last, last+2)
	weekBack := func(slot int64) float64 {
		if slot == last {
			return 10 * aboveThreshold
		}
		return 1
	}
	want, _ := outageRun{end: end, weekBack: weekBack}.run(t, burst)
	alerts := func(slot int64) bool {
		return slices.ContainsFunc(want, func(event string) bool {
			return strings.HasPrefix(event, fmt.Sprintf("slot %d strategy 1004 %s ", slot, contract.TriggerEventAbnormal))
		})
	}
	if !alerts(last-1) || alerts(last) {
		t.Fatalf("without an outage the comparison alerts at Slot %d %t and at Slot %d %t, want the first alone: the case tests nothing:\n%s",
			last-1, alerts(last-1), last, alerts(last), strings.Join(want, "\n"))
	}
	for name, run := range map[string]outageRun{"on the worker it failed on": {}, "moved to another worker": {moved: true}} {
		run.last, run.end, run.weekBack = last, end, weekBack
		t.Run(name, func(t *testing.T) {
			got, queries := run.run(t, burst)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("the events after the outage:\n%s\nwant those without one:\n%s\nqueries %+v", strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
			}
			var late []outageQuery
			for _, query := range queries {
				if query.first != query.last {
					late = append(late, query)
				}
			}
			slices.SortFunc(late, func(left, right outageQuery) int { return int(left.first - right.first) })
			if wanted := []outageQuery{{first: outageFirst - weekOfSlots, last: last - weekOfSlots}, {first: outageFirst, last: last}}; !slices.Equal(late, wanted) {
				t.Errorf("the lost rounds were asked for as %+v, want %+v", late, wanted)
			}
		})
	}
}

// The service is back and the sink away: the lost rounds have an alert to
// send, the round that judges them none - the series was over its threshold
// in the outage alone. The round waits for them as it does for its own
// events, attempt after attempt, and nothing is lost however many it takes:
// what is written is what is without an outage, each event once.
//
// A failure that is not the sink's being away is waited for once: the round
// then gives the lost round up, and is judged itself.
func TestTheLostRoundsWaitForTheirEventsToBeWritten(t *testing.T) {
	const last, end = int64(4), int64(8)
	burst := abnormalAt(last - 1)
	want, _ := outageRun{end: end}.run(t, burst)
	inOutage := fmt.Sprintf("slot %d ", last-1)
	if !slices.ContainsFunc(want, func(event string) bool { return strings.HasPrefix(event, inOutage) }) {
		t.Fatalf("the run without an outage alerts nothing at Slot %d: the case tests nothing:\n%s", last-1, strings.Join(want, "\n"))
	}
	for _, away := range []int{1, 4} {
		t.Run(fmt.Sprintf("away for %d batches", away), func(t *testing.T) {
			left := away
			got, queries := outageRun{last: last, end: end, refuse: func(int64, []contract.TriggerEventV1) error {
				if left == 0 {
					return nil
				}
				left--
				return &retryablePhaseTwoEventError{err: errOutageSink}
			}}.run(t, burst)
			if left != 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("%d batches not refused; the events:\n%s\nwant those without an outage:\n%s\nqueries %+v", left,
					strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
			}
		})
	}
	// The sink is away for the worker that held it alone: what the other one
	// plans is what is at stake.
	t.Run("moved while it waits", func(t *testing.T) {
		held := func(_ execution.SlotExecutionResult, err error) bool {
			if err == nil || !strings.Contains(err.Error(), notJudgedYet) {
				return false
			}
			// What it waits for is the sink, as when its own events are.
			if step := worker.SlotStepOf(err); step != execution.SlotNotCommittedOutputFailed {
				t.Errorf("the held round failed in the step %q, want %q", step, execution.SlotNotCommittedOutputFailed)
			}
			if !execution.OutputAway(err) {
				t.Errorf("the held round does not say the output is away: %v", err)
			}
			return true
		}
		got, queries := outageRun{last: last, end: end, movedOn: held, refuse: func(int64, []contract.TriggerEventV1) error {
			return &retryablePhaseTwoEventError{err: errOutageSink}
		}}.run(t, burst)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("the events:\n%s\nwant those without an outage:\n%s\nqueries %+v", strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
		}
	})
	// The lost rounds' alert is written and the round's own is not: the
	// worker it goes on at asks for the lost rounds again, knowing nothing
	// of them, and what was judged is not judged a second time.
	t.Run("moved with them judged", func(t *testing.T) {
		burst := abnormalAt(last-1, last+1)
		want, _ := outageRun{end: end}.run(t, burst)
		own := func(result execution.SlotExecutionResult, err error) bool {
			return err == nil && !result.Completed && result.ReasonCode == execution.ReasonCode(contract.ReasonOutputACKUnknown)
		}
		got, queries := outageRun{last: last, end: end, movedOn: own, refuse: func(slot int64, _ []contract.TriggerEventV1) error {
			if slot <= last {
				return nil
			}
			return &retryablePhaseTwoEventError{err: errOutageSink}
		}}.run(t, burst)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("the events:\n%s\nwant those without an outage:\n%s\nqueries %+v", strings.Join(got, "\n"), strings.Join(want, "\n"), queries)
		}
		// The queries of more than one Slot are the lost rounds'.
		asked := 0
		for _, query := range queries {
			if query.first != query.last {
				asked++
			}
		}
		if asked != 2 {
			t.Fatalf("the lost rounds were asked for %d times, want once a worker: the case tests nothing; queries %+v", asked, queries)
		}
	})
	t.Run("a failure of another kind", func(t *testing.T) {
		refused := 0
		got, _ := outageRun{last: last, end: end, refuse: func(_ int64, events []contract.TriggerEventV1) error {
			// The lost round's alert is the only one there is to write.
			if !slices.ContainsFunc(events, func(event contract.TriggerEventV1) bool { return event.EventKind == contract.TriggerEventAbnormal }) {
				return nil
			}
			refused++
			return errOutageSink
		}}.run(t, burst)
		if refused != 2 {
			t.Fatalf("the lost round was tried %d times, want twice", refused)
		}
		for _, event := range got {
			if strings.HasPrefix(event, inOutage) {
				t.Fatalf("the lost round given up wrote %s", event)
			}
		}
		t.Logf("written past it:\n%s\nwithout an outage:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	})
}
