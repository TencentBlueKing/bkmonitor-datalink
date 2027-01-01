// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The rounds of missedSliceRun: the first asks for the Query Group whole and
// has it cut for its size, the ones after ask in slices, and from
// missedSliceLost on one slice is not answered for as many rounds as the case
// says. A round judges the minute before the last whole one: the one
// missedSliceKinds has a character for each of.
const (
	missedSliceSeries = slicedOutageSeries
	missedSliceLost   = int64(5)
	missedSliceRounds = int64(8)
	// missedSliceOf is a series of the slice that is not answered.
	missedSliceOf = missedSliceSeries / 2
)

// missedSliceKinds is how each kind of series that is ever over the
// threshold goes, a character a round, 'A' over it: one series in seven, so
// that their names end in every digit and no slice holds them all.
// Two of three rounds over it raise the alert, so what a series does at the
// lost round is the alert's second round, or its first, or in its window.
var missedSliceKinds = []string{
	"nnAAnnn",
	"nnnAAnn",
	"nnAnAnn",
	"nnnAnnn",
	"nnAAAAn",
}

func missedSliceKind(index int) string {
	if index%7 != 0 {
		return strings.Repeat("n", len(missedSliceKinds[0]))
	}
	return missedSliceKinds[index/7%len(missedSliceKinds)]
}

// missedSliceEvent is one event as its consumer reads it.
type missedSliceEvent struct {
	series, round int64
	kind          string
}

// missedSliceSink is the events written, with the round they were written in.
type missedSliceSink struct {
	countingWindowEventSink
	mu      sync.Mutex
	base    int64
	running int64
	written map[missedSliceEvent][]int64
}

func (sink *missedSliceSink) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	if err := sink.countingWindowEventSink.WriteBatch(ctx, events); err != nil {
		return err
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, event := range events {
		var device string
		if err := json.Unmarshal(event.RecordRef.Dimensions["device_name"], &device); err != nil {
			return err
		}
		said := missedSliceEvent{round: (event.EvaluationTime - sink.base) / 60, kind: event.EventKind}
		if _, err := fmt.Sscanf(device, "device-%d", &said.series); err != nil {
			return err
		}
		sink.written[said] = append(sink.written[said], sink.running)
	}
	return nil
}

// missedSliceResult is what a run wrote, by the round that wrote it; and by
// round, the slice that was not answered, how many queries it sent for its
// own time and how many for a time before it, and how many slices it read.
type missedSliceResult struct {
	written     map[missedSliceEvent][]int64
	stuck       map[int64][][]windowMeasureCondition
	record      string
	asked, back map[int64]int
	slices      map[int64]uint64
}

// judgedIn is the round a series is judged in for one due in round in: that
// one, or the first after it the series' slice was answered in.
func (result missedSliceResult) judgedIn(series, in int64) int64 {
	values := windowMeasureSeriesValues(int(series))
	for result.stuck[in] != nil && windowMeasureSeriesIn(result.stuck[in], values) {
		in++
	}
	return in
}

func missedSliceRun(t *testing.T, lost int64) missedSliceResult {
	t.Helper()
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	if err := redisClient.Set(ctx, "alarm-config.strategy_ids", `[1001]`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(largeGroupStrategy(t), &document); err != nil {
		t.Fatal(err)
	}
	document["detects"].([]any)[0].(map[string]any)["trigger_config"] = map[string]any{"count": 2, "check_window": 3}
	strategy, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := redisClient.Set(ctx, "alarm-config.strategy_1001", strategy, 0).Err(); err != nil {
		t.Fatal(err)
	}
	// An hour ahead of the real clock: no deadline runs out in real time.
	base := time.Now().Unix() + 3600
	base -= base % 60
	var clock, running atomic.Int64
	clock.Store(base)
	var mu sync.Mutex
	result := missedSliceResult{asked: map[int64]int{}, back: map[int64]int{}, slices: map[int64]uint64{}, stuck: map[int64][][]windowMeasureCondition{}}
	ends := map[int64]int64{}
	server := httptest.NewServer(windowMeasureAnswers{series: missedSliceSeries,
		value: func(index int, at int64) string {
			// The minute before a round is the one it judges.
			if round := (at + 60 - base) / 60; round >= 1 && round <= int64(len(missedSliceKinds[0])) && missedSliceKind(index)[round-1] == 'A' {
				return "90"
			}
			return "12.5"
		},
		stuck: func(end int64, groups [][]windowMeasureCondition) bool {
			mu.Lock()
			defer mu.Unlock()
			// A round asks for its own time first.
			round := running.Load()
			if ends[round] == 0 {
				ends[round] = end
			}
			if end < ends[round] {
				result.back[round]++
			} else {
				result.asked[round]++
			}
			if round < missedSliceLost || round >= missedSliceLost+lost || !windowMeasureSeriesIn(groups, windowMeasureSeriesValues(missedSliceOf)) {
				return false
			}
			result.stuck[round] = groups
			return true
		}})
	defer server.Close()

	cfg := largeGroupConfig(t, address, server.URL)
	cfg.Redis.StatePrefix = "alarmd-missed-slice"
	cfg.PhaseTwo.Coordinator.MaxRetainedBytes = slicedOutagePool
	completed := map[int64]string{}
	observer := observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
		mu.Lock()
		defer mu.Unlock()
		if usage := observation.SlotBudgetUsage; observation.Stage == observability.StageSlotCompleted && usage != nil {
			completed[running.Load()] = string(observation.Result)
			result.slices[running.Load()] = usage.InputSlices
		}
	})
	sink := &missedSliceSink{base: base, written: map[missedSliceEvent][]int64{}}
	bundle, err := openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, metric.NewRecorder(metric.BuildInfo{}), observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		phaseTwoProductionExternalDependencies{
			Now: func() time.Time { return time.Unix(clock.Load(), 0) }, StreamClock: time.Now,
			HTTPClient: &http.Client{Transport: http.DefaultTransport}, AdditionalObserver: observer,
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
	for round := int64(1); round <= missedSliceRounds; round++ {
		running.Store(round)
		sink.mu.Lock()
		sink.running = round
		sink.mu.Unlock()
		said := ""
		for attempt := int64(0); said == "" && attempt < 6; attempt++ {
			clock.Store(base + round*60 + 1 + attempt*int64((cfg.PhaseTwo.Scheduler.RetryMinDelay.Duration()+time.Second)/time.Second))
			if err := bundle.runScheduledOnce(ctx); err != nil {
				t.Logf("round %d, attempt %d: %v", round, attempt+1, err)
			}
			mu.Lock()
			said = completed[round]
			mu.Unlock()
		}
		mu.Lock()
		t.Logf("round %d: %q in %d slices, %d queries of its own time, %d of a time before", round, said, result.slices[round], result.asked[round],
			result.back[round])
		mu.Unlock()
		if said == "" {
			t.Fatalf("round %d did not end", round)
		}
		if round == missedSliceLost {
			keys, err := redisClient.Keys(ctx, cfg.Redis.StatePrefix+":*:schedule:progress").Result()
			if err != nil || len(keys) != 1 {
				t.Fatalf("Progress keys %v, %v, want one", keys, err)
			}
			if result.record, err = redisClient.Get(ctx, keys[0]).Result(); err != nil {
				t.Fatal(err)
			}
		}
	}
	result.written = sink.written
	return result
}

// A round of a Query Group read in slices, tried again, reads all but one
// slice: what it read is judged and written then, and what it did not, by
// the first round that reads it, for the round it was of. Between them they
// write what they would have had every slice been answered, each event once.
//
// The slices that are answered are asked for the missed rounds once as they are
// cut, however long the one is not: a provider in trouble is not sent two
// queries for one, round after round, for series already judged.
func TestASliceARoundCouldNotReadIsJudgedByTheNext(t *testing.T) {
	// Three: the slices are cut finer in the second, and as they were in the third.
	const lost = 3
	missedSliceCompare(t, missedSliceRun(t, 0), missedSliceRun(t, lost), lost)
}

func missedSliceCompare(t *testing.T, kept, broken missedSliceResult, lost int64) {
	t.Helper()
	if int64(len(broken.stuck)) != lost {
		t.Fatalf("a slice went unanswered in %d rounds, want %d: the case is not its own", len(broken.stuck), lost)
	}
	if !strings.Contains(broken.record, `"part_judged":true`) {
		t.Errorf("the record after the round does not say it judged a part: %s", broken.record)
	}
	var wrong []string
	ofUnread, ofRead := 0, 0
	for event, due := range kept.written {
		if len(due) != 1 {
			t.Fatalf("%+v written %d times with every slice answered", event, len(due))
		}
		in := broken.judgedIn(event.series, due[0])
		if due[0] >= missedSliceLost && due[0] < missedSliceLost+lost {
			if in > due[0] {
				ofUnread++
			} else {
				ofRead++
			}
		}
		if by := broken.written[event]; len(by) != 1 || by[0] != in {
			wrong = append(wrong, fmt.Sprintf("%s of series %d (%s) at round %d: written by %v, want once by %d", event.kind, event.series,
				missedSliceKind(int(event.series)), event.round, by, in))
		}
	}
	for event, by := range broken.written {
		if len(kept.written[event]) == 0 {
			wrong = append(wrong, fmt.Sprintf("%s of series %d (%s) at round %d: written by %v, want none", event.kind, event.series,
				missedSliceKind(int(event.series)), event.round, by))
		}
	}
	if ofUnread == 0 || ofRead == 0 {
		t.Fatalf("the rounds' events: %d of the slice not read, %d of the others; the case needs both", ofUnread, ofRead)
	}
	sort.Strings(wrong)
	t.Logf("%d events; the rounds' own: %d of the slice not read, %d of the others", len(kept.written), ofUnread, ofRead)
	if len(wrong) > 0 {
		t.Errorf("%d wrong, the first:\n%s", len(wrong), strings.Join(wrong[:min(len(wrong), 12)], "\n"))
	}
	asked := 0
	for round, back := range broken.back {
		asked += back
		switch {
		case round <= missedSliceLost || round > missedSliceLost+lost:
			t.Errorf("round %d sent %d queries of a time before it, with no round missed", round, back)
		case back > broken.asked[round]:
			t.Errorf("round %d sent %d queries of a time before it and %d of its own, want no more", round, back, broken.asked[round])
		case broken.slices[round] == broken.slices[round-1] && back > 1:
			t.Errorf("round %d, cut as the one before it, sent %d queries of a time before it, want the one of the slice not answered", round, back)
		}
	}
	if asked == 0 {
		t.Errorf("no query of a time before its round was sent over the %d rounds after", lost)
	}
}
