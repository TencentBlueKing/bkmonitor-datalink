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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/racedetector"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// slicedOutage is what one run of the sliced case left: the alerts written,
// by Slot and series, the queries of its rounds from before the Slot that
// asked them, and what each missed read said.
type slicedOutage struct {
	alerts map[[2]string]int
	late   []outageQuery
	reads  []observability.MissedRoundsReadFacts
	// slices is the most slices a Slot was read in.
	slices int
}

// slicedOutageSeries are read in five slices in a pool of slicedOutagePool, and
// so few that a slice's read, which may wait for the slice before it to be
// judged, takes a fraction of execution.MissedReadMost on any host. A smaller
// pool has no room for the lost rounds beside the round, and in a larger one
// the Query Group is read whole.
const (
	slicedOutageSeries = 1_500
	slicedOutagePool   = 8 << 20
)

// runSlicedOutage runs the Slots 0 to end of a Query Group read in slices,
// one series of ten over its threshold throughout, the service down for the
// Slots first to last - or, with inPart, answering the first slice read for them
// in part, with nothing in it, and, with othersDown, only that one. Up, it refuses the queries of more than
// atOnce Slots for the samples they read, none for zero.
//
// It is evaluated every minute, and every ten under the race detector: whether
// the lost rounds fit in what is left of a round is told by what its slices
// took, which there is more than a minute leaves.
func runSlicedOutage(t *testing.T, first, last, end, atOnce int64, inPart, othersDown bool) slicedOutage {
	t.Helper()
	period := int64(60)
	if racedetector.Enabled {
		period = 600
	}
	var strategy map[string]any
	if err := json.Unmarshal(largeGroupStrategy(t), &strategy); err != nil {
		t.Fatal(err)
	}
	strategy["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)["agg_interval"] = period
	strategyJSON, err := json.Marshal(strategy)
	if err != nil {
		t.Fatal(err)
	}
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategyJSON, 0).Err(); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Unix() + 3600
	base -= base % period
	var clock atomic.Int64
	clock.Store(base * 1000)

	var mu sync.Mutex
	var run slicedOutage
	var ended = map[int64]string{}
	var down atomic.Bool
	firstSlice, newest := "", int64(-1)
	// The slices are cut by the last character of a series' name: the ones
	// over the threshold end in each.
	answers := windowMeasureAnswers{series: slicedOutageSeries, step: period, value: func(index int, at int64) string { return windowMeasureValue(index/10, at) }}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		var payload struct {
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
		}
		if err != nil || json.Unmarshal(body, &payload) != nil {
			http.Error(writer, "no body", http.StatusBadRequest)
			return
		}
		start, _ := strconv.ParseInt(payload.StartTime, 10, 64)
		until, _ := strconv.ParseInt(payload.EndTime, 10, 64)
		slotOf := func(point int64) int64 { return (point + period - base) / period }
		asked := outageQuery{first: slotOf((start + period - 1) / period * period),
			last: slotOf((askedWindowEnd(until, false) - 1) / period * period), down: down.Load()}
		// A slice is known by its query less the time it asks for.
		var shape map[string]any
		_ = json.Unmarshal(body, &shape)
		delete(shape, "start_time")
		delete(shape, "end_time")
		slice, _ := json.Marshal(shape)
		// The lookback's loop runs on the host's clock: its later read of a
		// round is no round's own, and names itself.
		lookback := strings.Contains(request.UserAgent(), "lookback=")
		mu.Lock()
		if newest = max(newest, asked.last); !lookback && (asked.first != asked.last || inPart && asked.last < newest) {
			run.late = append(run.late, asked)
		}
		short := inPart && newest >= first && newest <= last
		if short && !lookback && firstSlice == "" {
			firstSlice = string(slice)
		}
		part := short && string(slice) == firstSlice
		asked.down = asked.down || short && !part && othersDown
		mu.Unlock()
		if asked.down {
			writer.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if atOnce > 0 && asked.last-asked.first >= atOnce {
			http.Error(writer, sampleLimitAnswer, http.StatusBadRequest)
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if !part {
			answers.ServeHTTP(writer, request)
			return
		}
		nothing, held := answers, httptest.NewRecorder()
		nothing.series, nothing.format = 0, windowMeasureUQFormatJSON
		nothing.ServeHTTP(held, request)
		whole := held.Body.String()
		if strings.Count(whole, `"is_partial":false`) != 1 {
			t.Errorf("the answer does not say once that it is whole")
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, strings.Replace(whole, `"is_partial":false`, `"is_partial":true`, 1))
	}))
	defer server.Close()

	cfg := largeGroupConfig(t, address, server.URL)
	cfg.Redis.StatePrefix = "alarmd-sliced-outage"
	cfg.PhaseTwo.Coordinator.MaxRetainedBytes = slicedOutagePool
	week := config.Duration(7 * 24 * time.Hour)
	cfg.PhaseTwo.Worker.RegistrationTTL, cfg.PhaseTwo.Ownership.ControlLeaderTTL, cfg.PhaseTwo.Ownership.LeaseTTL = week, week, week
	sink := &recordingPhaseTwoEventSink{}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: func() time.Time { return time.UnixMilli(clock.Load()) }, HTTPClient: http.DefaultClient,
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				mu.Lock()
				defer mu.Unlock()
				if read := observation.MissedRoundsRead; read != nil {
					run.reads = append(run.reads, *read)
				}
				if observation.Stage != observability.StageSlotCompleted || observation.Result == "retrying" {
					return
				}
				ended[(observation.Trace.EvaluationTime-base)/period] = observation.SlotCompletionKind + "/" + string(observation.ReasonCode)
				if usage := observation.SlotBudgetUsage; usage != nil {
					run.slices = max(run.slices, int(usage.InputSlices))
				}
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return sink, nil
			}),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := bundle.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bundle.Shutdown(ctx) }()
	if err := settleExecutableView(t, ctx, bundle, settleBound); err != nil {
		t.Fatal(err)
	}
	bundle.mu.RLock()
	groups := append([]execution.QueryGroupIdentity(nil), bundle.queryGroups...)
	bundle.mu.RUnlock()
	if len(groups) != 1 {
		t.Fatalf("%d Query Groups, want the one", len(groups))
	}
	endingOf := func(slot int64) string {
		mu.Lock()
		defer mu.Unlock()
		return ended[slot]
	}
	for slot := int64(0); slot <= end; slot++ {
		down.Store(!inPart && slot >= first && slot <= last)
		runner := settledRunner(t, bundle, groups[0])
		at, next := firstRoundAtMillis(cfg, groups[0], base+slot*period, period), firstRoundAtMillis(cfg, groups[0], base+(slot+1)*period, period)
		for at = max(at, clock.Load()); at < next; at = max(clock.Load()+1000, runner.NextReadyAt().UnixMilli()+1) {
			clock.Store(at)
			if _, _, err := runner.RunOne(ctx); err != nil {
				t.Logf("Slot %d: %v", slot, err)
			}
			if ending := endingOf(slot); ending != "" && !strings.HasPrefix(ending, "/") {
				break
			}
		}
		// A trigger window not full yet ends HISTORY_WARMING: judged all the
		// same.
		if ending := endingOf(slot); slot < first && ending != fullEnding && !strings.HasSuffix(ending, "/HISTORY_WARMING") {
			t.Fatalf("Slot %d ended %q with the service up, want it judged", slot, ending)
		}
	}
	if endingOf(end) == "" {
		t.Fatalf("Slot %d, the last after the outage, did not end: %v", end, ended)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	run.alerts = map[[2]string]int{}
	for _, event := range sink.events {
		run.alerts[[2]string{strconv.FormatInt((event.EvaluationTime-base)/period, 10) + " " + event.EventKind, event.RecordRef.DimensionIdentityDigest}]++
	}
	return run
}

// alertedOnce holds the run to have been read in slices, and its alerts to be
// one of each of the eachSlot series over the threshold at every Slot from
// alerting to end.
func (run slicedOutage) alertedOnce(t *testing.T, alerting, end int64, eachSlot int) {
	t.Helper()
	if run.slices < 2 {
		t.Fatalf("the Query Group was read in %d slices: the case tests nothing", run.slices)
	}
	written := map[string]int{}
	for alert, count := range run.alerts {
		written[alert[0]]++
		if count != 1 {
			t.Errorf("%s of series %s was written %d times", alert[0], alert[1], count)
			break
		}
	}
	want := map[string]int{}
	for slot := alerting; slot <= end; slot++ {
		want[fmt.Sprintf("%d %s", slot, contract.TriggerEventAbnormal)] = eachSlot
	}
	if !reflect.DeepEqual(written, want) {
		t.Errorf("the series alerted for, by Slot, are %v; want %v", written, want)
	}
}

// A Query Group one slice of which is answered in part, with nothing in it, the
// others whole or not at all: what was not judged in the round is judged in the
// one after, which asks for it again. Each alert is written once.
func TestASliceAnsweredInPartIsAskedForAgain(t *testing.T) {
	const part, end = int64(5), int64(8)
	for name, othersDown := range map[string]bool{"the others whole": false, "the others not answered": true} {
		t.Run(name, func(t *testing.T) {
			run := runSlicedOutage(t, part, part, end, 0, true, othersDown)
			run.alertedOnce(t, 4, end, slicedOutageSeries/10)
			if len(run.late) == 0 {
				t.Error("no slice asked for the round again")
			}
			for _, query := range run.late {
				if query.first != part || query.last != part {
					t.Errorf("a query for the Slots %d to %d, want only the round answered in part asked for again", query.first, query.last)
				}
			}
		})
	}
}

// A Query Group read in slices asks for the rounds an outage lost slice by
// slice, and judges them before the round in each: its alerts are those
// without an outage, each once, the lost rounds' own among them.
func TestTheRoundsOfAnOutageAreJudgedOnceInSlices(t *testing.T) {
	// Two rounds lost: a third would put the Query Group in the cooldown,
	// and the round that ends it be a probe.
	const first, last, end = int64(5), int64(6), int64(8)
	// Five points of five over the threshold alert: the series over it from
	// Slot 0 on do at every Slot from the fifth.
	const alerting, eachSlot = int64(4), slicedOutageSeries / 10
	run := runSlicedOutage(t, first, last, end, 0, false, false)
	run.alertedOnce(t, alerting, end, eachSlot)
	for _, query := range run.late {
		if query.down || query.first != first || query.last != last {
			t.Errorf("a query for the Slots %d to %d, service down %t, want the lost rounds', once it answers", query.first, query.last, query.down)
		}
	}
	reasked := 0
	for _, read := range run.reads {
		if reflect.DeepEqual(read.Outcomes, []string{fmt.Sprintf("%s:%d", execution.ReaskReasked, last-first+1)}) {
			reasked++
		}
	}
	if len(run.late) < 2 || reasked != len(run.late) || len(run.reads) != len(run.late) {
		t.Errorf("%d queries for the lost rounds, %d missed reads, %d of them judged every one: want one a slice, all judged; %+v",
			len(run.late), len(run.reads), reasked, run.reads)
	}
}

// The storage refuses the two lost rounds of a slice together, and takes the
// newest alone. What the first slice was refused the others are not asked again
// for: each asks for the newest at once, and says why the other is given up.
func TestTheLostRoundsRefusedInOneSliceAreAskedForInFewerInTheOthers(t *testing.T) {
	const first, last, end = int64(5), int64(6), int64(11)
	run := runSlicedOutage(t, first, last, end, 1, false, false)
	if run.slices < 2 {
		t.Fatalf("the Query Group was read in %d slices: the case tests nothing", run.slices)
	}
	if len(run.late) != 1 || run.late[0].first != first || run.late[0].last != last {
		t.Errorf("queries of more than one Slot: %+v, want one, of the first slice", run.late)
	}
	want := []string{fmt.Sprintf("%s:1", execution.ReaskReasked), fmt.Sprintf("%s:1", execution.ReaskAskFailed)}
	for _, read := range run.reads {
		if !reflect.DeepEqual(read.Outcomes, want) || read.Failure != "sample_limit" {
			t.Errorf("a slice's lost rounds came to %v, failure %q, want %v for sample_limit", read.Outcomes, read.Failure, want)
		}
	}
	if len(run.reads) != run.slices {
		t.Errorf("%d reads of the lost rounds, want one of each of %d slices", len(run.reads), run.slices)
	}
	// Five points of five over the threshold alert. Slot 5 was not judged:
	// the five from the one after it on do again, the last lost round's the
	// first of them.
	written := map[string]int{}
	for alert, count := range run.alerts {
		written[alert[0]] += count
	}
	alerts := map[string]int{}
	for _, slot := range []int64{first - 1, last + 4, end} {
		alerts[fmt.Sprintf("%d %s", slot, contract.TriggerEventAbnormal)] = slicedOutageSeries / 10
	}
	if !reflect.DeepEqual(written, alerts) {
		t.Errorf("the series alerted for, by Slot, are %v; want %v", written, alerts)
	}
}
