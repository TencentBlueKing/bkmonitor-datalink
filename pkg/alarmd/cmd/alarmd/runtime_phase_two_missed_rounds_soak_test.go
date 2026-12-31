// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build soak

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

func soakSetting(name string, otherwise int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return value
	}
	return otherwise
}

// strainedBackend is a query service of so many queries at once: past them
// each takes as much longer. Down, it holds a query for so long and answers
// it 504.
type strainedBackend struct {
	served, downFor int
	mu              sync.Mutex
	random          *rand.Rand
	down            bool
	inflight, late  int
	seconds         map[int64]*strainedSecond
}

// strainedSecond is a second of it: the queries that came, those for missed
// rounds among them, and the most it held.
type strainedSecond struct{ asked, late, most, mostLate int }

func (backend *strainedBackend) set(down bool) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.down = down
}

func (backend *strainedBackend) roundTrip(request *http.Request) (*http.Response, error) {
	payload, err := decodeControlledG4UQRequest(request)
	if err != nil {
		return nil, err
	}
	var periodSeconds, id int64
	table := payload.QueryList[0].TableID
	_, _ = fmt.Sscanf(table, "soak.p%d_%d", &periodSeconds, &id)
	start, _ := strconv.ParseInt(payload.StartTime, 10, 64)
	end, _ := strconv.ParseInt(payload.EndTime, 10, 64)
	late := end-start > periodSeconds
	backend.mu.Lock()
	second := backend.seconds[time.Now().Unix()]
	if second == nil {
		second = &strainedSecond{}
		backend.seconds[time.Now().Unix()] = second
	}
	second.asked++
	backend.inflight++
	if late {
		second.late++
		backend.late++
	}
	second.most, second.mostLate = max(second.most, backend.inflight), max(second.mostLate, backend.late)
	down := backend.down
	// 50 to 200 ms, one in ten a second and a half.
	latency := time.Duration(50+backend.random.Intn(150)) * time.Millisecond
	if backend.random.Intn(10) == 0 {
		latency = 1500 * time.Millisecond
	}
	if backend.inflight > backend.served {
		latency = latency * time.Duration(backend.inflight) / time.Duration(backend.served)
	}
	if down {
		latency = time.Duration(backend.downFor) * time.Millisecond
	}
	backend.mu.Unlock()
	defer func() {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		backend.inflight--
		if late {
			backend.late--
		}
	}()
	select {
	case <-time.After(latency): // fixed-wait: the simulated backend latency under test
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	respond := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
	}
	if down {
		return respond(http.StatusGatewayTimeout, nil)
	}
	points := []any{}
	for minute := start / periodSeconds * periodSeconds; minute < end; minute += periodSeconds {
		if minute >= start {
			points = append(points, []any{minute * 1000, 1.0})
		}
	}
	body, err := json.Marshal(map[string]any{"series": []any{map[string]any{"name": "_result0", "columns": []string{"_time", "_result"},
		"types": []string{"int64", "float64"}, "group_keys": []string{"host"}, "group_values": []string{"soak-host"}, "values": points}},
		"status": nil, "trace_id": "soak", "is_partial": false, "result_table_id": []string{table}})
	if err != nil {
		return nil, err
	}
	return respond(http.StatusOK, body)
}

// Every Query Group of a worker loses the same rounds and is answered again
// in the same minute: what the query service is then asked, how late the
// rounds of that minute end, and how many missed rounds are judged. It is the
// measure the missed reads' share of the permits is set by (018), for the
// share the tree is built with; it holds that all of them are judged, and
// that the rounds after are no later than before the outage.
//
// It takes ten minutes and runs only with -tags soak.
func TestSoakEveryQueryGroupComesBackInOneMinute(t *testing.T) {
	groups, served := soakSetting("ALARMD_SOAK_GROUPS", 1000), soakSetting("ALARMD_SOAK_SERVED", 16)
	lost, permits := soakSetting("ALARMD_SOAK_LOST", 2), soakSetting("ALARMD_SOAK_PERMITS", 0)
	backend := &strainedBackend{served: served, downFor: soakSetting("ALARMD_SOAK_DOWN_MS", 2000), random: rand.New(rand.NewSource(1)),
		seconds: map[int64]*strainedSecond{}}
	address, client := startPhaseTwoRedis(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ids := soakRange(1, groups)
	encoded, _ := json.Marshal(ids)
	pipe := client.TxPipeline()
	pipe.Set(ctx, "alarm-config.strategy_ids", string(encoded), 0)
	for _, id := range ids {
		pipe.Set(ctx, "alarm-config.strategy_"+strconv.Itoa(id), soakStrategyDocument(t, int64(id), 60), 0)
	}
	pipe.Set(ctx, "alarm-config.last_updated", strconv.FormatInt(time.Now().Unix(), 10), 0)
	if _, err := pipe.Exec(ctx); err != nil {
		t.Fatal(err)
	}

	// How late each Slot ended and how, by its minute.
	type ending struct {
		lag  time.Duration
		kind string
	}
	var mu sync.Mutex
	endings := map[int64][]ending{}
	outcomes, waited, reads := map[string]int{}, []int64{}, 0
	recorder := metric.NewRecorder(metric.BuildInfo{})
	cfg := controlledG4RuntimeConfig(address, "http://soak-uq", "alarmd-missed-soak")
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(10 * time.Second)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(5 * time.Second)
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(5 * time.Second)
	if permits > 0 {
		cfg.PhaseTwo.Scheduler.ProcessQueryPermits = permits
	}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(ctx, cfg, recorder,
		observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		}, phaseTwoProductionExternalDependencies{
			Now: time.Now, HTTPClient: &http.Client{Transport: controlledRoundTripper(backend.roundTrip)},
			AdditionalObserver: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
				mu.Lock()
				defer mu.Unlock()
				if read := o.MissedRoundsRead; read != nil {
					reads++
					waited = append(waited, read.WaitedMillis)
					for _, outcome := range read.Outcomes {
						name, count, _ := strings.Cut(outcome, ":")
						rounds, _ := strconv.Atoi(count)
						outcomes[name] += rounds
					}
				}
				if o.Stage == observability.StageSlotCompleted && o.Result != observability.ResultRetrying {
					slot := o.Trace.EvaluationTime
					endings[slot/60] = append(endings[slot/60], ending{time.Since(time.Unix(slot, 0)), o.SlotCompletionKind})
				}
			}),
			PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
				return &recordingPhaseTwoEventSink{}, nil
			}),
		})
	if err != nil {
		t.Fatal(err)
	}
	serveControlStreamForTest(bundle)
	ran := make(chan error, 1)
	go func() { ran <- bundle.Run(ctx) }()

	// Three minutes up, down for the lost rounds, up for four.
	wait := func(until time.Time) (most int) {
		for time.Now().Before(until) { // fixed-wait: the soak runs for its set duration
			time.Sleep(200 * time.Millisecond) // fixed-wait: the soak sampling cadence
			most = max(most, bundle.shaper.flights.QueryPermitOccupancy().Waiting["normal"])
		}
		return most
	}
	downAt := time.Now().Truncate(time.Minute).Add(4 * time.Minute)
	upAt := downAt.Add(time.Duration(lost) * time.Minute)
	before := wait(downAt)
	backend.set(true)
	during := wait(upAt)
	backend.set(false)
	after := wait(upAt.Add(4 * time.Minute))
	shape := bundle.schedulerShape()
	cancel()
	<-ran

	mu.Lock()
	defer mu.Unlock()
	backend.mu.Lock()
	defer backend.mu.Unlock()
	t.Logf("%d Query Groups, a query service of %d at once, %d permits; most normal queries waiting for one: %d before, %d in, %d after the outage",
		groups, served, shape.ProcessQueryPermits, before, during, after)
	lagOf := func(minute int64) (int, time.Duration, time.Duration, time.Duration, map[string]int) {
		lags, kinds := []time.Duration{}, map[string]int{}
		for _, each := range endings[minute] {
			lags = append(lags, each.lag)
			kinds[each.kind]++
		}
		if len(lags) == 0 {
			return 0, 0, 0, 0, kinds
		}
		slices.Sort(lags)
		return len(lags), lags[len(lags)/2], lags[len(lags)*99/100], lags[len(lags)-1], kinds
	}
	for minute := downAt.Unix()/60 - 3; minute < upAt.Unix()/60+4; minute++ {
		sum := strainedSecond{}
		peak := 0
		for second, each := range backend.seconds {
			if second/60 == minute {
				sum.asked, sum.late = sum.asked+each.asked, sum.late+each.late
				sum.most, sum.mostLate = max(sum.most, each.most), max(sum.mostLate, each.mostLate)
				peak = max(peak, each.asked)
			}
		}
		ended, half, tail, last, kinds := lagOf(minute)
		t.Logf("minute %+d: %d queries, %d of them for missed rounds, %d in the busiest second, at most %d at once and %d for missed rounds; "+
			"its %d Slots ended after %.1f s, %.1f s at the 99th, %.1f s the last: %v", minute-upAt.Unix()/60, sum.asked, sum.late, peak, sum.most, sum.mostLate,
			ended, half.Seconds(), tail.Seconds(), last.Seconds(), kinds)
	}
	sort.Slice(waited, func(left, right int) bool { return waited[left] < waited[right] })
	if len(waited) == 0 {
		t.Fatal("no missed round was asked for")
	}
	t.Logf("%d missed reads, waiting %d ms for a permit, %d ms at the 99th and %d ms the last; the rounds: %v", reads, waited[len(waited)/2],
		waited[len(waited)*99/100], waited[len(waited)-1], outcomes)
	total := 0
	for _, rounds := range outcomes {
		total += rounds
	}
	if reasked := outcomes["reasked"]; reasked < total || total < groups*(lost-1) {
		t.Errorf("%d of %d missed rounds were judged, want every one of %d Query Groups' %d", reasked, total, groups, lost)
	}
	_, _, usual, _, _ := lagOf(downAt.Unix()/60 - 1)
	if _, _, tail, _, _ := lagOf(upAt.Unix()/60 + 2); tail > usual+5*time.Second {
		t.Errorf("two minutes after the outage the 99th Slot ended after %s, %s before it", tail, usual)
	}
}
