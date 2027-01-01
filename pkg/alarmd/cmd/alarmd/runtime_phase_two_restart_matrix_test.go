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
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// The Slot a row's process is cut in, counted from the world's base, and the
// last one run.
const (
	cutSlot     = int64(5)
	lastCutSlot = int64(10)
	// recoveryLate is how many Slots later than without the restart a
	// RECOVERY may go out: a process new to an alert asks the link whether it
	// is open, and holds its RECOVERY for the round it asks in.
	recoveryLate = int64(2)
)

// restartWorld is what one run of a row's processes run on: the store, the
// clock, and the Control Leader, which outlives them.
type restartWorld struct {
	t      *testing.T
	cfg    config.Config
	client *redis.Client
	// base is Slot 0's evaluation time, in seconds.
	base   int64
	group  execution.QueryGroupIdentity
	now    func() time.Time
	setNow func(time.Time)
	leader *phaseTwoWorkerBundle
	// place has the Leader place the Query Group on a process.
	place func(workerID string)
	// external adds what the row's processes read besides the query service.
	external func(*runningProcess, *phaseTwoProductionExternalDependencies)
	// before and after are how long before a Slot's evaluation time its
	// minute begins, its points on their way, and how long after it ends.
	before, after time.Duration
	link          *restartLink
	// configure is what the row's processes are configured with beside the
	// Leader's own configuration, nil for nothing.
	configure func(*config.Config)
	// rounds30 has the Leader run a round every half minute of the case's clock,
	// as its interval has it: what it publishes changes as Workers come and go.
	rounds30 bool
	// early says the row's events may be written before their Slot is judged.
	early bool
}

// restartRow is one kind of Query Group a process is judging as it goes.
type restartRow struct {
	name string
	open func(t *testing.T) *restartWorld
	// endings are the row's, nil for every one.
	endings []string
	// sliced says the row's rounds are each read in slices.
	sliced bool
}

// restartEnding is how the process ends.
type restartEnding struct {
	name string
	// kills cuts it off at once; otherwise it is told to stop there.
	kills bool
	// held keeps the effect it is stopped at unanswered past its drain
	// deadline: the Slot is cancelled and the process ends without it.
	held bool
	// back is how long after it the next process has the Query Group: past
	// the lease of one killed.
	back time.Duration
	// sameID has the next process run under the identity of the one before.
	sameID bool
	// nobody has the Leader run its rounds while no Worker is ready, as it does
	// in a deployment whose only one, or every one, is gone.
	nobody bool
}

// restartEvent is one event a consumer was sent, once however often.
type restartEvent struct {
	slot             int64
	strategy, series string
	recovery         bool
	said             string
}

// restartRun is what one run of a row left.
type restartRun struct {
	events []restartEvent
	// again is how many were sent more than once, changed those that said
	// another thing the second time, and fewer those of them first written
	// early, before every period they count was judged (toldFewer).
	again, fewer int
	changed      []string
	endings      map[int64]string
	effects      []string
	// left says a process told to stop ended with its leases not let go: the
	// next one has to wait until they are over.
	left bool
	// cut says the process reached the effect it was to be cut at, unapplied
	// is what its counter of events sent with no State written says, and
	// drain how its stop waited for its Slots.
	cut       bool
	unapplied float64
	drain     *observability.SlotDrainFacts
	// slices is how many slices each Slot was read in.
	slices map[int64]uint64
}

// restartSeries is the series of the rows of point values: each is what one
// way of losing the cut Slot, or of judging it twice, would show in.
func restartSeries() map[string]func(int64) float64 {
	return map[string]func(int64) float64{
		"steady":    abnormalAt(),
		"opens":     abnormalAt(cutSlot),
		"second":    abnormalAt(cutSlot-1, cutSlot),
		"straddles": abnormalAt(cutSlot, cutSlot+1),
		"apart":     abnormalAt(cutSlot-1, cutSlot+1),
		"open":      abnormalAt(cutSlot-2, cutSlot-1, cutSlot, cutSlot+1),
		"recovers":  abnormalAt(cutSlot-3, cutSlot-2, cutSlot-1),
	}
}

// absentAt is a series under the threshold with no point at the Slots from
// first to last.
func absentAt(first, last int64) func(int64) float64 {
	return func(slot int64) float64 {
		if slot >= first && slot <= last {
			return math.NaN()
		}
		return belowThreshold
	}
}

// restartUQ answers each query the points values give its minutes, a series
// without one left out.
func restartUQ(t *testing.T, values map[string]func(slot int64) float64, base func() int64) *httptest.Server {
	t.Helper()
	hosts := make([]string, 0, len(values))
	for host := range values {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
			QueryList []struct {
				Conditions windowMeasureConditions `json:"conditions"`
			} `json:"query_list"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		var slice [][]windowMeasureCondition
		if len(payload.QueryList) > 0 {
			var err error
			if slice, err = payload.QueryList[0].Conditions.groups(); err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}
		}
		start, startErr := strconv.ParseInt(payload.StartTime, 10, 64)
		end, endErr := strconv.ParseInt(payload.EndTime, 10, 64)
		if startErr != nil || endErr != nil {
			http.Error(writer, "no range", http.StatusBadRequest)
			return
		}
		var series []string
		for _, host := range hosts {
			if !windowMeasureSeriesIn(slice, map[string]string{"host": host}) {
				continue
			}
			var points []string
			for minute := (start + 59) / 60 * 60; minute < askedWindowEnd(end, false); minute += 60 {
				if value := values[host]((minute + 60 - base()) / 60); !math.IsNaN(value) {
					points = append(points, fmt.Sprintf("[%d,%v]", minute*1000, value))
				}
			}
			if len(points) > 0 {
				series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["`+
					host+`"],"values":[`+strings.Join(points, ",")+`]}`)
			}
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") +
			`],"status":null,"trace_id":"restart","is_partial":false,"result_table_id":["system.cpu"]}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// restartLink is the alert link the events go to: an alert is active in it
// from its ABNORMAL to its RECOVERY.
type restartLink struct {
	url    string
	client *redis.Client
}

func startRestartLink(t *testing.T, client *redis.Client) *restartLink {
	t.Helper()
	server := httptest.NewServer(lifecycleLink(client))
	t.Cleanup(server.Close)
	return &restartLink{url: server.URL, client: client}
}

// configure has a deployment send its alerts to the link.
func (link *restartLink) configure(cfg *config.Config) {
	cfg.PhaseTwo.Output.Protocol = config.OutputProtocolNative
	cfg.PhaseTwo.Linkd.ControlPlane = config.LinkdControlPlaneConfig{URL: link.url, JWTSecret: "example-secret"}
}

func (link *restartLink) take(events []contract.TriggerEventV1) {
	for _, event := range events {
		key := lifecycleLinkPrefix + ":" + event.TenantID + ":" + event.PlanRef.StrategyID
		if event.EventKind == contract.TriggerEventRecovery {
			link.client.SRem(context.Background(), key, event.DedupeMD5)
		} else {
			link.client.SAdd(context.Background(), key, event.DedupeMD5)
		}
	}
}

// runningProcess is a Worker process running by itself, as production runs
// one: its own loops take the Query Groups placed on it over and dispatch
// their Slots on the clock.
type runningProcess struct {
	*workerOfTwo
	cut *processCut
	// stop tells it to stop, as SIGTERM does; ended is closed once it has.
	stop  context.CancelFunc
	ended chan struct{}
	err   error
	// address is where its registration says it is reached.
	address string
}

// startProcess starts a Worker process under workerID, everything it does
// outside itself going through its cut.
func (world *restartWorld) startProcess(workerID string, drain time.Duration) *runningProcess {
	t := world.t
	t.Helper()
	process := &runningProcess{cut: newProcessCut(), ended: make(chan struct{})}
	cfg := world.cfg
	cfg.PhaseTwo.Worker.ID, cfg.HTTP.Listen = workerID, reserveBundleAddress()
	cfg.Redis.Address = process.cut.redisProxy(t, world.cfg.Redis.Address, world.client)
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Hour)
	cfg.PhaseTwo.Control.ReconcileInterval = config.Duration(50 * time.Millisecond)
	cfg.PhaseTwo.Scheduler.TickInterval = config.Duration(20 * time.Millisecond)
	cfg.ShutdownTimeout = config.Duration(drain)
	if world.configure != nil {
		world.configure(&cfg)
	}
	events := &cutEvents{recordingPhaseTwoEventSink: &recordingPhaseTwoEventSink{}, cut: process.cut}
	if world.link != nil {
		events.taken = world.link.take
	}
	process.workerOfTwo = &workerOfTwo{id: workerID, recorder: metric.NewRecorder(metric.BuildInfo{}), events: events.recordingPhaseTwoEventSink}
	var mu sync.Mutex
	var observations []observability.Observation
	process.observed = func() []observability.Observation {
		mu.Lock()
		defer mu.Unlock()
		return append([]observability.Observation(nil), observations...)
	}
	external := phaseTwoProductionExternalDependencies{
		Now:        world.now,
		HTTPClient: &http.Client{Transport: cutQueries{cut: process.cut, transport: http.DefaultTransport}},
		PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
			return events, nil
		}),
		// Only what a cell asks about is kept: it asks every few milliseconds, and
		// going through everything a process observes was most of a cell.
		AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Stage != observability.StageSlotCompleted && observation.Stage != observability.StageShutdownDrainBegan {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			observations = append(observations, observation)
		}),
	}
	if world.external != nil {
		world.external(process, &external)
	}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		context.Background(), cfg, process.recorder, observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		}, external)
	if err != nil {
		t.Fatalf("open the process of %s: %v", workerID, err)
	}
	process.bundle, process.address = bundle, cfg.HTTP.Listen
	ctx, stop := context.WithCancel(context.Background())
	process.stop = stop
	go func() {
		defer close(process.ended)
		process.err = bundle.Run(ctx)
	}()
	end := func() {
		stop()
		process.cut.letGo()
		<-process.ended
		if process.err != nil && !process.cut.gone() {
			t.Errorf("the process of %s ended: %v", workerID, process.err)
		}
	}
	// A finished parallel case and its cleanups are kept until its parent
	// ends: the process is let go of with the case, not with the row.
	t.Cleanup(func() {
		end()
		end = nil
	})
	return process
}

// said is whether the process observed stage, one of those startProcess keeps.
func (process *runningProcess) said(stage string) bool {
	return slices.ContainsFunc(process.observed(), func(observation observability.Observation) bool {
		return string(observation.Stage) == stage
	})
}

// askLink runs the pass of the process's copy of the link's alerts its own
// loop runs every ten seconds of the wall clock.
func (process *runningProcess) askLink() {
	if port, ok := process.bundle.workerPorts.OpenAlerts.(*openAlertCopyPort); ok && port.copy != nil {
		port.copy.Pass(context.Background())
	}
}

// polledEnding is how the Slot at at ended in the Query Group the item was in
// while it was read by query: in full, or not at all.
func (process *runningProcess) polledEnding(at time.Time) string {
	for _, observation := range process.observed() {
		if observation.Stage == "slot_completed" && observation.Trace.EvaluationTime == at.Unix() && observation.SlotCompletionKind == string(execution.CompletionFull) {
			return observation.SlotCompletionKind + "/" + string(observation.ReasonCode)
		}
	}
	return ""
}

// slicesOf is the most slices the Slot at at was read in.
func (process *runningProcess) slicesOf(at time.Time) uint64 {
	most := uint64(0)
	for _, observation := range process.observed() {
		if usage := observation.SlotBudgetUsage; usage != nil && observation.Stage == observability.StageSlotCompleted && observation.Trace.EvaluationTime == at.Unix() {
			most = max(most, usage.InputSlices)
		}
	}
	return most
}

// lapse has the registration and the worker session a killed process left be
// over: the Redis counts the session down on its own clock, not the case's.
func (world *restartWorld) lapse(killed string) {
	world.t.Helper()
	cfg := world.cfg
	cfg.PhaseTwo.Worker.ID = killed
	gone, err := phaseTwoWorkerRegistration(cfg, ownership.WorkerDraining, world.now(), nil, nil, viewStreamIdentity{})
	if err != nil {
		world.t.Fatal(err)
	}
	store, err := ownership.NewRedisStoreWithClient(world.client, productionPhaseTwoPrefix(world.cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		world.t.Fatal(err)
	}
	if err := store.RegisterWorker(context.Background(), gone); err != nil {
		world.t.Fatal(err)
	}
	session := world.sessionKey(killed)
	if held, err := world.client.Exists(context.Background(), session).Result(); err != nil || held != 1 {
		world.t.Fatalf("the session %s left: %d, %v", killed, held, err)
	}
	if err := world.client.HSet(context.Background(), session, "deadline_ms", 1).Err(); err != nil {
		world.t.Fatal(err)
	}
}

// sessionKey is where the Redis has workerID's worker session.
func (world *restartWorld) sessionKey(workerID string) string {
	return productionPhaseTwoPrefix(world.cfg.Redis.StatePrefix, "ownership") + ":{" + ownership.ControlHashTag(ownership.WorkerSessionIdentity(workerID)) + "}:session"
}

// rounds has the Leader run its rounds with no process of the row's there.
func (world *restartWorld) rounds() {
	world.t.Helper()
	for range 3 {
		if err := world.leader.refreshAndReconcile(context.Background(), true); err != nil {
			world.t.Fatalf("the Leader's round: %v", err)
		}
	}
}

// take has the process take the Query Group over. A killed process before it
// left its lease, which lapses.
func (world *restartWorld) take(process *runningProcess, killed string) {
	t, ctx, group := world.t, context.Background(), world.group
	t.Helper()
	serveControlStreamForTest(world.leader)
	if world.place != nil {
		world.place(process.id)
	}
	prefix := productionPhaseTwoPrefix(world.cfg.Redis.StatePrefix, "ownership")
	store, err := ownership.NewRedisStoreWithClient(world.client, prefix)
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the process registers itself ready", func() bool {
		registration, found, err := store.ReadWorker(ctx, process.id)
		return err == nil && found && registration.AssignmentReadiness == ownership.WorkerReady && registration.Endpoint == process.address
	})
	record := prefix + ":{" + ownership.ControlHashTag(group) + "}:"
	for deadline := testwait.Deadline(t); ; time.Sleep(20 * time.Millisecond) { // fixed-wait: the poll interval of a condition wait bounded by the test deadline
		// After a time with nobody ready the item may be in another Query Group
		// for a while: the Leader's rounds bring it back.
		if (process.holds()[group] || world.rounds30 && len(process.holds()) != 0) && viewLacks(ctx, process.bundle, process.bundle.dependencies.Ownership.(*productionPhaseTwoOwnership)) == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not take the Query Group over by the test's deadline", process.id)
		}
		if err := world.leader.refreshAndReconcile(ctx, true); err != nil {
			t.Fatalf("reconcile the Leader: %v", err)
		}
		if killed == "" || process.holds()[group] {
			continue
		}
		// Its lease and the grace of a move are on the Redis's clock too.
		for key, field := range map[string]string{record + "ownership": "deadline_ms", record + "assignment": "effective_at_ms"} {
			if held, err := world.client.HGet(ctx, key, field).Result(); errors.Is(err, redis.Nil) || held == "1" {
				continue
			}
			if err := world.client.HSet(ctx, key, field, 1).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// at is Slot slot's evaluation time.
func (world *restartWorld) at(slot int64) time.Time { return time.Unix(world.base+slot*60, 0) }

// drive moves the clock through the minute of slot a second at a time, until
// done is true: false when the minute is over. The clock is not moved back.
func (world *restartWorld) drive(slot int64, done func() bool) bool {
	world.t.Helper()
	if begins := world.at(slot).Add(-world.before); world.now().Before(begins) {
		world.setNow(begins)
	}
	ends := world.at(slot).Add(world.after)
	for deadline := testwait.Deadline(world.t); time.Now().Before(deadline); {
		for step := time.Now().Add(150 * time.Millisecond); time.Now().Before(step); time.Sleep(5 * time.Millisecond) { // fixed-wait: how long a second of the case's clock lasts, for what is due in it to be done; the wait ends as soon as done is true
			if done() {
				return true
			}
		}
		next := world.now().Add(time.Second)
		if evaluated := world.at(slot).Add(time.Second); world.before > 0 && world.now().Before(evaluated) && !next.Before(world.at(slot).Add(4*time.Second-world.before)) {
			// Its points are in: on to the end of its period.
			next = evaluated
		}
		if next.After(ends) {
			return false
		}
		rounds := world.rounds30 && next.Unix()/30 != world.now().Unix()/30
		world.setNow(next)
		if rounds {
			if err := world.leader.refreshAndReconcile(context.Background(), true); err != nil {
				world.t.Fatalf("the Leader's round: %v", err)
			}
		}
	}
	return false
}

// run runs row's Slots 1 to lastCutSlot, the process that has the Query Group
// ended at its effect number at of cutSlot as ending says, and another taking
// it over; at 0 it is not ended.
func (row restartRow) run(t *testing.T, at int, ending restartEnding) restartRun {
	t.Helper()
	world := row.open(t)
	drain := 5 * time.Second
	if ending.held {
		drain = time.Second
	}
	first := world.startProcess("worker-before", drain)
	world.take(first, "")
	holder := first
	// kept is whether the process ended with the Slot's end committed and
	// nobody told of it.
	kept := false
	endedAt := func(slot int64) string {
		if kept && slot == cutSlot {
			return string(execution.CompletionFull) + "/none"
		}
		for _, process := range []*runningProcess{first, holder} {
			if how := process.slotEndings(world.group)[execution.EvaluationTime(world.at(slot).Unix())]; how != "" && !strings.HasPrefix(how, "/") {
				return how
			}
			if how := process.polledEnding(world.at(slot)); world.rounds30 && how != "" {
				return how
			}
		}
		return ""
	}
	run := restartRun{endings: map[int64]string{}, slices: map[int64]uint64{}}
	for slot := int64(1); slot <= lastCutSlot; slot++ {
		ended := func() bool { return endedAt(slot) != "" }
		if slot != cutSlot {
			world.drive(slot, ended)
			holder.askLink()
			continue
		}
		first.cut.arm(at, ending.kills)
		reached := func() bool {
			select {
			case <-first.cut.reached:
				return true
			default:
				return false
			}
		}
		world.drive(slot, func() bool { return reached() || ended() })
		// The Slot's last effects may come with its end already said.
		for wait := time.Now().Add(500 * time.Millisecond); !reached() && time.Now().Before(wait); time.Sleep(5 * time.Millisecond) { // fixed-wait: how long an effect of the Slot may come after its end was said
		}
		if at == 0 {
			run.effects = first.cut.disarm()
			holder.askLink()
			continue
		}
		if !reached() {
			// The round had fewer effects than the cell's number: what the process
			// writes of its own stop is none of them, and is answered.
			first.cut.disarm()
		}
		run.cut = reached()
		killed := ""
		first.stop()
		switch {
		case !run.cut:
			<-first.ended
		case ending.kills:
			killed = first.id
		case ending.held:
			<-first.ended
			first.cut.kill()
			// A stop that let its leases go let its session go last.
			if deadline, err := world.client.HGet(context.Background(), world.sessionKey(first.id), "deadline_ms").Result(); err != nil || deadline != "0" {
				run.left, killed = true, first.id
			}
		default:
			testwait.Until(t, "the stop waits for its Slot", func() bool { return first.said(string(observability.StageShutdownDrainBegan)) })
			first.cut.letGo()
			<-first.ended
		}
		run.effects = first.cut.disarm()
		if !ending.kills || !run.cut {
			run.unapplied, run.drain = float64(0), first.bundle.shutdownDrain()
			for _, refusal := range append(slices.Clone(ownership.RefusalReasons), string(observability.ReasonSlotCancelled)) {
				if value, served := servedSample(t, first.recorder, "alarmd_output_unapplied_total", map[string]string{"refusal": refusal}); served {
					run.unapplied += value
				}
			}
		}
		loaded, err := ownershipOf(t, world.leader).dependencies.Progress.LoadProgress(context.Background(), execution.ProgressIdentity{QueryGroup: world.group})
		if err != nil || loaded.Progress == nil {
			t.Fatalf("the Progress the process left: %+v, %v", loaded, err)
		}
		kept = !ended() && loaded.Progress.LastFullSlot == execution.EvaluationTime(world.at(slot).Unix())
		if killed != "" {
			world.lapse(killed)
		}
		if ending.nobody {
			world.rounds30 = true
			world.setNow(world.now().Add(ending.back / 2))
			world.rounds()
			world.setNow(world.now().Add(ending.back / 2))
		} else if run.left {
			world.setNow(world.now().Add(restartLeaseOver))
		} else {
			world.setNow(world.now().Add(ending.back))
		}
		id := "worker-after"
		if ending.sameID {
			id = first.id
		}
		holder = world.startProcess(id, drain)
		world.take(holder, killed)
		world.drive(slot, ended)
		holder.askLink()
	}
	// The last Slot is given the time the others have after them.
	world.drive(lastCutSlot+1, func() bool { return endedAt(lastCutSlot) != "" })
	for slot := cutSlot; slot <= lastCutSlot; slot++ {
		run.endings[slot] = endedAt(slot)
		run.slices[slot] = max(first.slicesOf(world.at(slot)), holder.slicesOf(world.at(slot)))
	}
	// What a consumer is left with: an event sent again is the one it has.
	said := map[string]int{}
	processes := []*runningProcess{first}
	if holder != first {
		processes = append(processes, holder)
	}
	for _, process := range processes {
		for _, event := range process.events.snapshot() {
			one := restartEvent{slot: (event.EvaluationTime - world.base) / 60, strategy: event.PlanRef.StrategyID,
				series: fmt.Sprint(event.RecordRef.Dimensions), recovery: event.EventKind == contract.TriggerEventRecovery,
				said: saidEvents(t, world.base, []contract.TriggerEventV1{event})[0]}
			if index, again := said[event.EventID]; again {
				run.again++
				switch before := run.events[index]; {
				case before.said == one.said:
				case world.early && toldFewer(before.said, one.said):
					// The Slot's own is what the round came to.
					run.fewer++
					run.events[index] = one
				default:
					run.changed = append(run.changed, before.said+" / "+one.said)
				}
				continue
			}
			said[event.EventID] = len(run.events)
			run.events = append(run.events, one)
		}
	}
	return run
}

// anomaliesSaid is where an event says how many anomalies its Level counted,
// and since when.
var anomaliesSaid = regexp.MustCompile(`(\d+) of (\d+) in minutes (-?\d+) to (-?\d+) from (-?\d+)`)

// toldFewer is whether before, an event written early, is after with fewer
// anomalies counted, or since a later minute, and the same otherwise: a period
// not judged as it was written counted none, and its judgement takes nothing
// said back.
func toldFewer(before, after string) bool {
	const rest = "# of $2 in minutes $3 to $4 from #"
	if anomaliesSaid.ReplaceAllString(before, rest) != anomaliesSaid.ReplaceAllString(after, rest) {
		return false
	}
	early, own := anomaliesSaid.FindAllStringSubmatch(before, -1), anomaliesSaid.FindAllStringSubmatch(after, -1)
	for level := range early {
		counted := func(said []string, field int) int { value, _ := strconv.Atoi(said[field]); return value }
		if counted(early[level], 1) > counted(own[level], 1) || counted(early[level], 5) < counted(own[level], 5) {
			return false
		}
	}
	return true
}

// Fewer anomalies, and since later, is told apart from more, from since
// earlier, and from anything else that is not the same.
func TestAnEventToldEarlyMayCountFewerAndNothingElse(t *testing.T) {
	const said = "slot 6 ABNORMAL level 1 levels 1=ABNORMAL %d of 2 in minutes 2 to 5 from %d, %d misses"
	early := fmt.Sprintf(said, 2, 4, 0)
	for name, test := range map[string]struct {
		own  string
		want bool
	}{"more, since earlier": {fmt.Sprintf(said, 3, 3, 0), true}, "fewer": {fmt.Sprintf(said, 1, 4, 0), false},
		"since later": {fmt.Sprintf(said, 3, 5, 0), false}, "another recovery": {fmt.Sprintf(said, 3, 3, 1), false}} {
		if got := toldFewer(early, test.own); got != test.want {
			t.Errorf("%s: %t, want %t", name, got, test.want)
		}
	}
}

// restartDifference is how what a run's consumer was left with differs from
// what it is without the restart.
type restartDifference struct {
	// missing and extra are what no rule below accounts for.
	missing, extra []string
	// late are the RECOVERYs within recoveryLate Slots of where they were, held
	// the RECOVERYs left out for an alert that was on again before that, and
	// closed the RECOVERYs of an alert that was not open any more: the consumer
	// keeps those as events of no alert, and changes nothing.
	late, held, closed int
}

// against compares run with whole, the run nothing ended.
func (run restartRun) against(whole restartRun) restartDifference {
	var difference restartDifference
	left := append([]restartEvent(nil), run.events...)
	take := func(match func(restartEvent) bool) bool {
		index := slices.IndexFunc(left, match)
		if index >= 0 {
			left = slices.Delete(left, index, index+1)
		}
		return index >= 0
	}
	ofOne := func(one, other restartEvent) bool {
		return one.strategy == other.strategy && one.series == other.series
	}
	var again []restartEvent
	for _, want := range whole.events {
		if !take(func(got restartEvent) bool { return got == want }) {
			again = append(again, want)
		}
	}
	for _, want := range again {
		within := func(slot int64) bool { return slot > want.slot && slot <= want.slot+recoveryLate }
		switch {
		case want.recovery && take(func(got restartEvent) bool { return got.recovery && ofOne(got, want) && within(got.slot) }):
			difference.late++
		case want.recovery && slices.ContainsFunc(whole.events, func(next restartEvent) bool {
			return !next.recovery && ofOne(next, want) && within(next.slot)
		}):
			difference.held++
		default:
			difference.missing = append(difference.missing, want.said)
		}
	}
	for _, got := range left {
		if got.recovery && !whole.open(got) {
			difference.closed++
			continue
		}
		difference.extra = append(difference.extra, got.said)
	}
	sort.Strings(difference.missing)
	sort.Strings(difference.extra)
	return difference
}

// open is whether the alert of one is open at one's Slot: the last of its
// events until then is an ABNORMAL.
func (run restartRun) open(one restartEvent) bool {
	last := restartEvent{recovery: true, slot: -1}
	for _, event := range run.events {
		if event.strategy == one.strategy && event.series == one.series && event.slot <= one.slot && event.slot > last.slot {
			last = event
		}
	}
	return !last.recovery
}

// restartPolled opens the world of a Query Group of polled strategies: the
// shared fixture, its own Worker the Control Leader and nothing else.
//
// revised, where it is not nil, is what strategy 1001 is once a Worker is
// ready: an item the Catalog takes only then.
func restartPolled(values map[string]func(slot int64) float64, strategies map[int64]func(strategy map[string]any), linked bool,
	revised func(strategy map[string]any)) func(*testing.T) *restartWorld {
	return func(t *testing.T) *restartWorld {
		t.Helper()
		// The fixture's own first Slot, run before the base it chose is
		// known here: Slot 0 of every series is under its threshold.
		base := time.Now().Unix()
		base += 60 - base%60
		uq := restartUQ(t, values, func() int64 { return base })
		var link *restartLink
		fixture := startRestartFixture(t, func(cfg *config.Config) {
			cfg.PhaseTwo.Access.UQEndpoint = uq.URL
			client := redis.NewClient(&redis.Options{Addr: cfg.Redis.Address})
			t.Cleanup(func() { _ = client.Close() })
			if linked {
				link = startRestartLink(t, client)
				link.configure(cfg)
			} else {
				cfg.PhaseTwo.Linkd, cfg.PhaseTwo.Output.Protocol = config.LinkdConfig{}, config.OutputProtocolNative
			}
		}, func(ctx context.Context, client *redis.Client, _ config.Config) {
			installed := map[int64][]byte{}
			for id, edit := range strategies {
				installed[id] = sharedGroupStrategy(t, id, 1725000000, edit)
			}
			reviseBesideStrategy(t, ctx, client)
			installSharedGroup(t, ctx, client, installed)
		}, len(strategies))
		base = fixture.base
		group := fixture.queryGroup
		if revised != nil {
			group, base = fixture.revise(sharedGroupStrategy(t, 1001, 1725000060, revised))
		}
		return &restartWorld{t: t, cfg: fixture.cfg, client: fixture.redisClient, base: base, group: group,
			now: fixture.now, setNow: func(at time.Time) { fixture.clock.Store(at.UnixMilli()) }, leader: fixture.bundle,
			place: func(workerID string) { fixture.placement.pin(workerID, group) },
			external: func(_ *runningProcess, external *phaseTwoProductionExternalDependencies) {
				external.Placement = fixture.placement
			},
			after: 58 * time.Second, link: link}
	}
}

// startRestartFixture is the two-worker fixture with its first Worker alone:
// a row starts the others itself.
func startRestartFixture(t *testing.T, configure func(*config.Config), before func(context.Context, *redis.Client, config.Config), plans int) *twoWorkerFixture {
	t.Helper()
	placement := &pinnedWorkers{pins: map[execution.QueryGroupIdentity]string{}}
	f := openCutoverFixtureSharing(t, func(cfg *config.Config) {
		cfg.PhaseTwo.Worker.ID = "worker-leader"
		configure(cfg)
	}, observability.Discard(observability.ComponentRuntime), before, nil,
		func(external *phaseTwoProductionExternalDependencies) { external.Placement = placement }, plans)
	fixture := &twoWorkerFixture{cutoverStallFixture: f, placement: placement}
	f.bundle.mu.RLock()
	placement.pin("worker-leader", f.bundle.queryGroups...)
	f.bundle.mu.RUnlock()
	return fixture
}

// revise has strategy 1001 be document from the next Slots on, and returns the
// Query Group it is in then and the Slot before its first.
func (fixture *twoWorkerFixture) revise(document []byte) (execution.QueryGroupIdentity, int64) {
	t, ctx := fixture.t, context.Background()
	t.Helper()
	installSharedGroup(t, ctx, fixture.redisClient, map[int64][]byte{1001: document})
	var group execution.QueryGroupIdentity
	var first int64
	testwait.Until(t, "the revised strategy's Query Group", func() bool {
		if err := fixture.bundle.refreshAndReconcile(ctx, true); err != nil {
			t.Fatal(err)
		}
		fixture.bundle.mu.RLock()
		groups := append([]execution.QueryGroupIdentity(nil), fixture.bundle.queryGroups...)
		fixture.bundle.mu.RUnlock()
		for _, candidate := range groups {
			schedule, err := fixture.production.dependencies.Catalog.ReadInitialFrozenSchedule(ctx, candidate)
			if err != nil || candidate == fixture.queryGroup {
				continue
			}
			for _, plan := range schedule.Plans {
				if plan.Identity.StrategyID == "1001" {
					group, first = candidate, int64(schedule.Segment.Start)
				}
			}
		}
		return group != ""
	})
	// Its schedule begins at the moment it was published at: its first Slot is
	// at the whole minute after.
	return group, (first+59)/60*60 - 60
}

// reviseBesideStrategy gives the fixture's own strategy, beside the row's, a
// revision: the consumer's protocol takes no strategy without one.
func reviseBesideStrategy(t *testing.T, ctx context.Context, client *redis.Client) {
	t.Helper()
	stored, err := client.Get(ctx, "alarm-config.strategy_1002").Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var strategy map[string]any
	if err := json.Unmarshal(stored, &strategy); err != nil {
		t.Fatal(err)
	}
	strategy["strategy_revision"] = 7
	revised, err := json.Marshal(strategy)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "alarm-config.strategy_1002", revised, 0).Err(); err != nil {
		t.Fatal(err)
	}
}

// triggering has every level alert on count points over in a window of the
// last window, with each edit after it, and gives the strategy its revision.
func triggering(count, window int, edits ...func(item map[string]any)) func(map[string]any) {
	return func(strategy map[string]any) {
		strategy["strategy_revision"] = 7
		for _, detect := range strategy["detects"].([]any) {
			detect.(map[string]any)["trigger_config"] = map[string]any{"count": count, "check_window": window}
		}
		for _, edit := range edits {
			edit(strategy["items"].([]any)[0].(map[string]any))
		}
	}
}

// overTwoInputs has the item detected over two inputs, each read by a query
// of its own and joined on the host (multiDetectStrategyDocument). The first
// is on another table than the item had, so the item is in a Query Group of
// its own (revise).
func overTwoInputs(item map[string]any) {
	second := item["query_configs"].([]any)[0].(map[string]any)
	first := map[string]any{}
	for key, value := range second {
		first[key] = value
	}
	first["result_table_id"], first["metric_field"], first["alias"] = "system.mem", "pct_used", "a"
	second["alias"] = "b"
	item["query_configs"] = []any{first, second}
	delete(item, "expression")
	input := func(ref, expression string) map[string]any {
		return map[string]any{"ref": ref, "display_name": ref, "expression": expression, "interval": first["agg_interval"], "unit": "percent"}
	}
	item["query_output_config"] = map[string]any{"response_contract": "multi_detect/v1", "common_dimensions": []any{"host"},
		"inputs": []any{input("memory", "a"), input("cpu", "b")}}
	threshold := func(ref string) map[string]any {
		return map[string]any{"level": 1, "type": "Threshold", "unit_prefix": "", "input_ref": ref,
			"config": []any{[]any{map[string]any{"method": "gte", "threshold": 1}}}}
	}
	item["algorithms"] = []any{threshold("memory"), threshold("cpu")}
}

// overLastWeek has the item compared with the week before.
func overLastWeek(item map[string]any) {
	for _, algorithm := range item["algorithms"].([]any) {
		algorithm.(map[string]any)["type"] = "SimpleYearRound"
		algorithm.(map[string]any)["config"] = map[string]any{"floor": nil, "ceil": 50}
	}
}

// withLastWeek is series with one of each a week before every Slot.
func withLastWeek(series map[string]func(int64) float64) map[string]func(int64) float64 {
	out := map[string]func(int64) float64{}
	for host, now := range series {
		out[host] = func(slot int64) float64 {
			if slot < -weekOfSlots/2 {
				return 1
			}
			return now(slot)
		}
	}
	return out
}

// onAbsence has the item alert on a series two rounds without a point.
func onAbsence(item map[string]any) {
	item["no_data_config"] = map[string]any{"is_enabled": true, "continuous": 2, "level": noDataConfiguredLevelID, "agg_dimension": []any{"host"}}
}

// restartTopic is the realtime topic as the brokers keep it: a message a
// Slot with a point of every series, there from two seconds after its event
// time on, for whichever process reads it.
type restartTopic struct {
	world  *restartWorld
	values map[string]func(int64) float64
	hosts  []string
}

// topicValue is a series' value on the scale of the realtime item's threshold.
func topicValue(value float64) float64 {
	if value == aboveThreshold {
		return 90
	}
	return 10
}

// restartReader is one process's reader of the topic: it reads from where the
// groups on it stand, and is caught up once it has read what is there.
type restartReader struct {
	switchReader
	next int64
}

func (reader *restartReader) Progress(time.Time, time.Duration) map[int32]realtimeinput.PartitionProgress {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: reader.maxEventMs, CaughtUp: !reader.behind, Ready: reader.maxEventMs > 0}}
}

func (topic *restartTopic) eventTime(slot int64) time.Time {
	return topic.world.at(slot).Add(-30 * time.Second)
}

func (topic *restartTopic) message(slot int64) realtimeinput.Message {
	rows := make([]realtimeinput.Row, 0, len(topic.hosts))
	for _, host := range topic.hosts {
		metric, dimensions, value, at := "usage", `{"host":"`+host+`"}`, topicValue(topic.values[host](slot)), topic.eventTime(slot).UnixMilli()
		rows = append(rows, realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &at, Dimensions: &dimensions})
	}
	return realtimeinput.Message{Partition: 0, Offset: 1000 + slot, CreateTime: topic.eventTime(slot), Rows: rows}
}

// read hands the topic's messages over to handle as they come, from from on,
// until the process is over.
func (topic *restartTopic) read(process *runningProcess, from func() time.Time, handle func(realtimeinput.Message)) *restartReader {
	reader := &restartReader{next: -10}
	reader.behind = true
	go func() {
		for start := from(); topic.eventTime(reader.next).Before(start); {
			reader.next++
		}
		for {
			select {
			case <-process.ended:
				return
			case <-time.After(5 * time.Millisecond): // fixed-wait: how often the reader looks for a message
			}
			for ; !process.cut.gone() && !topic.eventTime(reader.next).Add(2*time.Second).After(topic.world.now()); reader.next++ {
				handle(topic.message(reader.next))
				reader.mu.Lock()
				reader.maxEventMs = topic.eventTime(reader.next).UnixMilli()
				reader.mu.Unlock()
			}
			reader.mu.Lock()
			reader.behind = false
			reader.mu.Unlock()
		}
	}()
	return reader
}

// restartRealtime opens the world of a REAL_TIME item read in process: the
// full pipeline, its channel applied and its Query Group cut over to, with
// the Worker that did it gone.
func restartRealtime(t *testing.T) *restartWorld {
	t.Helper()
	values := restartSeries()
	hosts := make([]string, 0, len(values))
	for host := range values {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	var document map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	triggering(2, 3)(document)
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var link *restartLink
	// What the query service answers is what the topic says: an item read by
	// query for a while is judged on the same points. Before the item's first
	// realtime Slot no point is over its threshold.
	var base atomic.Int64
	base.Store(math.MaxInt64 / 2)
	asked := map[string]func(int64) float64{}
	for host, value := range values {
		asked[host] = func(slot int64) float64 { return topicValue(value(slot)) }
	}
	uq := restartUQ(t, asked, base.Load)
	full := openRealtimeSwitchFullOver(t, false, encoded, realtimeSwitchSeries{hosts: hosts,
		configure: func(full *realtimeSwitchFull, cfg *config.Config) {
			link = startRestartLink(t, full.redis)
			link.configure(cfg)
			cfg.PhaseTwo.Access.UQEndpoint = uq.URL
		}})
	full.warmPolled(full.onlyGroup())
	group, boundary := full.toRealtime()
	full.stop()
	base.Store(boundary - 60)
	world := &restartWorld{t: t, early: true, cfg: full.cfg, client: full.redis, base: boundary - 60, group: group,
		now:    func() time.Time { return time.Unix(full.clock.Load(), 0) },
		setNow: func(at time.Time) { full.clock.Store(at.Unix()) }, leader: full.control,
		before: 28 * time.Second, after: 31 * time.Second, link: link}
	topic := &restartTopic{world: world, values: values, hosts: hosts}
	world.external = func(process *runningProcess, external *phaseTwoProductionExternalDependencies) {
		external.OpenRealtimeReader = func(_, _ string, from func() time.Time, _ realtimeinput.Decoder, handle func(realtimeinput.Message)) (realtimeruntime.TopicReader, error) {
			return topic.read(process, from, handle), nil
		}
		external.OpenRealtimeCatchUp = func(string, string, time.Time, map[int32]realtimeinput.Position, realtimeinput.Decoder, func(realtimeinput.Message)) (realtimeruntime.CatchUpReader, error) {
			t.Error("a catch-up opened: a new process's reader reads from where its group stands")
			return nil, context.Canceled
		}
	}
	return world
}

// restartSliced is the world of a Query Group too large for its process's
// share to hold whole, read in slices round after round: the row's series and
// restartFillers under the threshold beside them, in a process with a pool of
// restartSlicedPool.
func restartSliced(t *testing.T) *restartWorld {
	t.Helper()
	values := restartSeries()
	for index := range restartFillers {
		// Of every first letter, so that the row's own are in slices apart.
		values[fmt.Sprintf("%c%03d-under", 'a'+index%26, index)] = func(int64) float64 { return belowThreshold }
	}
	world := restartPolled(values, map[int64]func(map[string]any){1001: triggering(2, 3)}, true, nil)(t)
	world.configure = func(cfg *config.Config) { cfg.PhaseTwo.Coordinator.MaxRetainedBytes = restartSlicedPool }
	return world
}

// Chosen by what a round of them is read in: 44 to 48 slices, its State
// written in 80 to 180 batches. 1250 series are 30 slices and one batch, and
// 3000 more than such a pool takes.
const (
	restartFillers    = 2500
	restartSlicedPool = 2 << 20
)

func restartRows() []restartRow {
	absent := map[string]func(int64) float64{
		"steady": abnormalAt(), "silent": absentAt(cutSlot-1, lastCutSlot+1), "gone": absentAt(cutSlot-2, lastCutSlot+1),
		"back": absentAt(cutSlot-2, cutSlot-1), "blinks": absentAt(cutSlot, cutSlot), "leaves": absentAt(cutSlot, lastCutSlot+1),
		"over": abnormalAt(cutSlot),
	}
	return []restartRow{
		{name: "polled", open: restartPolled(restartSeries(), map[int64]func(map[string]any){1001: triggering(1, 1), 1003: triggering(2, 3)}, true, nil)},
		{name: "polled without the link", open: restartPolled(restartSeries(),
			map[int64]func(map[string]any){1001: triggering(1, 1), 1003: triggering(2, 3)}, false, nil), endings: []string{"told to stop"}},
		{name: "realtime", open: restartRealtime},
		{name: "two inputs", open: restartPolled(restartSeries(), map[int64]func(map[string]any){1001: triggering(2, 3)}, true, triggering(2, 3, overTwoInputs))},
		{name: "week before", open: restartPolled(withLastWeek(restartSeries()), map[int64]func(map[string]any){1001: triggering(2, 3, overLastWeek)}, true, nil)},
		{name: "sliced", open: restartSliced, endings: []string{"killed", "told to stop", "told to stop and not answered"}, sliced: true},
		{name: "absence", open: restartPolled(absent, map[int64]func(map[string]any){1001: triggering(1, 1, onAbsence)}, true, nil)},
	}
}

// restartLeaseOver is past the lease of a process that did not let it go.
const restartLeaseOver = 40 * time.Second

var restartEndings = []restartEnding{
	{name: "killed", kills: true, back: restartLeaseOver},
	{name: "killed and nobody ready", kills: true, back: restartLeaseOver, nobody: true},
	{name: "killed and nobody ready till late", kills: true, back: 130 * time.Second, nobody: true},
	{name: "killed and back under its identity", kills: true, back: restartLeaseOver, sameID: true},
	{name: "told to stop", back: 5 * time.Second},
	{name: "told to stop and not answered", held: true, back: 5 * time.Second},
}

// cutsOf is the effects a row's cells end the process at, counted from one:
// every one, but of an effect a round has more than four of - a query of each
// of its slices - the first two, the middle one and the last.
func cutsOf(effects []string) []int {
	places := map[string][]int{}
	for index, effect := range effects {
		places[effect] = append(places[effect], index+1)
	}
	var cuts []int
	for _, at := range places {
		if len(at) > 4 {
			at = []int{at[0], at[1], at[len(at)/2], at[len(at)-1]}
		}
		cuts = append(cuts, at...)
	}
	slices.Sort(cuts)
	return cuts
}

// A process that has a Query Group ends at every moment of a round of it, the
// row's kind of round: the round is judged by the process after it, the
// alerts are those of a round nothing ended - none missing, none twice, no
// recovery that is not one - and so are the rounds' after it.
//
// It is run for a release and not with the package's tests: every cell runs
// two processes over ten Slots, close to a minute of it, and there are some
// six hundred. -run narrows it by row, ending and cell.
func TestARoundUnderWayIsJudgedWhereverItsProcessEnds(t *testing.T) {
	if os.Getenv("ALARMD_RESTART_MATRIX") == "" {
		t.Skip("run for a release: set ALARMD_RESTART_MATRIX=1")
	}
	for _, row := range restartRows() {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			whole := row.run(t, 0, restartEnding{})
			events := make([]string, 0, len(whole.events))
			for _, event := range whole.events {
				events = append(events, event.said)
			}
			t.Logf("a round's effects:\n%s\nits events:\n%s\nendings %v, slices %v", strings.Join(whole.effects, "\n"), strings.Join(events, "\n"), whole.endings, whole.slices)
			if len(whole.effects) == 0 || len(whole.events) == 0 {
				t.Fatal("the run nothing ended has no effect or no event: the row tests nothing")
			}
			for slot := cutSlot; slot <= lastCutSlot; slot++ {
				if whole.endings[slot] == "" {
					t.Errorf("the run nothing ended has no ending of Slot %d: the row compares none of it", slot)
				}
				if row.sliced && whole.slices[slot] < 2 {
					t.Errorf("Slot %d was read in %d slices, want more than one", slot, whole.slices[slot])
				}
			}
			if t.Failed() {
				return
			}
			for _, ending := range restartEndings {
				if row.endings != nil && !slices.Contains(row.endings, ending.name) {
					continue
				}
				for _, at := range cutsOf(whole.effects) {
					t.Run(fmt.Sprintf("%s/%02d", ending.name, at), func(t *testing.T) {
						t.Parallel()
						run := row.run(t, at, ending)
						what := "its end"
						if run.cut {
							what = run.effects[at-1]
						}
						difference := run.against(whole)
						t.Logf("CELL %s | %s | %02d | %s | endings %v | sent again %d, told fewer first %d | recoveries late %d, held %d, of none open %d | unapplied %v | leases left %t | drain %+v",
							row.name, ending.name, at, what, run.endings, run.again, run.fewer, difference.late, difference.held, difference.closed, run.unapplied, run.left, run.drain)
						if len(difference.missing)+len(difference.extra) != 0 {
							t.Errorf("ended at %q, missing:\n%s\nand not to have been:\n%s", what,
								strings.Join(difference.missing, "\n"), strings.Join(difference.extra, "\n"))
						}
						if len(run.changed) != 0 {
							t.Errorf("ended at %q, events sent again under their identity say another thing:\n%s", what, strings.Join(run.changed, "\n"))
						}
						if !reflect.DeepEqual(run.endings, whole.endings) {
							t.Errorf("ended at %q, the rounds ended %v, want %v", what, run.endings, whole.endings)
						}
					})
				}
			}
		})
	}
}
