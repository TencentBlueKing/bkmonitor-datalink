// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
)

// refuseHistoryPast has the storage refuse every query whose window ended
// longer than readable before the fixture's now, for its samples, and answer
// any other with host's value at the start of the window's last bucket, where
// a storage labels it: a point a week back is looked up by that time.
func (fixture *lifecycleFixture) refuseHistoryPast(readable time.Duration, host string, value int) {
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			fixture.t.Errorf("read a query: %v", err)
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		var asked struct {
			EndTime      string `json:"end_time"`
			NotTimeAlign bool   `json:"not_time_align"`
		}
		_ = json.Unmarshal(body, &asked)
		end, _ := strconv.ParseInt(asked.EndTime, 10, 64)
		if end > 1_000_000_000_000 {
			end /= 1000
		}
		if end >= fixture.clock.Load()/1000-int64(readable/time.Second) {
			bucket := askedWindowEnd(end, asked.NotTimeAlign) - fixture.interval
			_, _ = fmt.Fprintf(writer, `{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],`+
				`"group_keys":["bk_target_cloud_id","bk_target_ip"],"group_values":["0",%q],"values":[[%d,%d]]}],`+
				`"status":null,"trace_id":"history","is_partial":false,"result_table_id":["system.cpu"]}`, host, bucket*1000, value)
			return true
		}
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(sampleLimitAnswer))
		return true
	})
}

// storedQuery is the one query the runtime Redis holds points of.
func (fixture *lifecycleFixture) storedQuery() historystore.Query {
	fixture.t.Helper()
	prefix := fixture.cfg.Redis.StatePrefix + ":hist:"
	keys, err := fixture.redis.Keys(context.Background(), prefix+"*:about").Result()
	if err != nil || len(keys) != 1 {
		fixture.t.Fatalf("queries settled = %v, %v; want one", keys, err)
	}
	named := strings.TrimSuffix(strings.TrimPrefix(keys[0], prefix), ":about")
	cut := strings.LastIndex(named, ":")
	return historystore.Query{QueryGroup: execution.QueryGroupIdentity(named[:cut]), Revision: execution.QueryRevision(named[cut+1:])}
}

// settling is how many rounds settlingYearRound plays: the first sample of how
// late the data comes is taken within an hour.
const settling = 90

// settlingYearRound is a strategy down by half on the week before, whose
// history the storage refuses, once its process has settled its windows of a
// hundred for some rounds.
func settlingYearRound(t *testing.T) *lifecycleFixture {
	t.Helper()
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, edit: func(item map[string]any) {
		item["algorithms"] = []any{map[string]any{"level": 1, "type": "SimpleYearRound", "config": map[string]any{"floor": 50, "ceil": nil}}}
	}}, nil)
	fixture.refuseHistoryPast(20*time.Minute, lifecycleHostA, 100)
	ctx := context.Background()
	engine := fixture.bundle.dependencies.Lookback
	for round := int64(1); round <= settling; round++ {
		fixture.mustAttempt(round)
		// The loops' own steps, at their moments on the fixture's clock: a
		// recheck of the lookback's is read inside its window or not at all.
		for next := roundReadAtMillis(fixture.cfg, fixture.queryGroup, fixture.evaluationAt(round+1), fixture.interval); fixture.clock.Load()+lookbackTick.Milliseconds() < next; {
			fixture.clock.Add(lookbackTick.Milliseconds())
			engine.Step(ctx)
			testwait.Until(t, "the lookback's reads", func() bool {
				busy, _ := engine.Busy(fixture.queryGroup)
				return busy.ReadsInFlight == 0
			})
		}
		fixture.bundle.dependencies.HistoryKeeper.Step(ctx)
	}
	return fixture
}

const week = 7 * 24 * time.Hour

// aWeekLater has the store hold, for the rounds to come, what it settled a
// week before them: the newest point settled, at each of their times.
func (fixture *lifecycleFixture) aWeekLater() (store *historystore.Store, query historystore.Query, point historystore.Point) {
	t, ctx := fixture.t, context.Background()
	t.Helper()
	store, err := historystore.NewStore(fixture.redis, fixture.cfg.Redis.StatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	query = fixture.storedQuery()
	var times []int64
	for at := fixture.evaluationAt(1) - 4*fixture.interval; at <= fixture.evaluationAt(settling); at++ {
		times = append(times, at)
	}
	_, kept, _, err := store.Read(ctx, query, times, nil)
	if err != nil || len(kept) == 0 {
		t.Fatalf("read which points are settled: %d, %v", len(kept), err)
	}
	newest := slices.Max(kept)
	point = historystore.Point{}
	held, _, corrupt, err := store.Read(ctx, query, []int64{newest}, nil)
	if err != nil || corrupt != 0 {
		t.Fatalf("read the newest settled point: %d corrupt, %v", corrupt, err)
	}
	if err := held.Each(func(series execution.SeriesIdentityDigest, points []historystore.SeriesPoint) error {
		point[series] = points[0].Value
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	older := map[int64]historystore.Point{}
	for ahead := int64(0); ahead <= settling+4; ahead++ {
		older[newest+ahead*fixture.interval-int64(week/time.Second)] = point
	}
	if _, err := store.Write(ctx, query, week+time.Hour, older); err != nil {
		t.Fatal(err)
	}
	return store, query, point
}

// A year-on-year strategy whose window a week back the storage refuses is
// decided from the point settled a week before. The process settles its own
// windows from the first refusal on, by the lookback's measure of when its
// data arrives; and a point as it settles them, a week older, is what the
// comparison is answered - the same source time a week apart, the same
// series.
func TestAStrategyWhoseHistoryIsRefusedIsDecidedFromThePointsItSettled(t *testing.T) {
	fixture := settlingYearRound(t)
	keeper := fixture.bundle.dependencies.HistoryKeeper
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 0 {
		t.Fatalf("a series was decided against a week nobody has settled: %+v", events)
	}
	settled, points := keeper.Stats()
	if settled[historystore.SettleOK] == 0 || points[historystore.PointWarming] == 0 || points[historystore.PointServed]+points[historystore.PointMissing] != 0 {
		t.Fatalf("settled %v and points %v, want windows settled and every point asked warming", settled, points)
	}

	fixture.aWeekLater()
	fixture.refuseHistoryPast(20*time.Minute, lifecycleHostA, 5)
	fixture.mustAttempt(settling + 1)
	events := fixture.thresholdEventsFor(lifecycleHostA)
	if len(events) != 1 {
		t.Fatalf("events = %+v, want the one of a value down 95%% on the week before", events)
	}
	if _, points = keeper.Stats(); points[historystore.PointServed] == 0 {
		t.Fatalf("points %v, want the comparison served", points)
	}
	for outcome, want := range map[string]map[string]uint64{"settled": settled, "points": points} {
		for name, count := range want {
			if got := counterValue(t, fixture.bundle.dependencies.Recorder, "alarmd_history_store_"+outcome+"_total", map[string]string{"outcome": name}); got < float64(count) {
				t.Errorf("alarmd_history_store_%s_total{outcome=%q} = %v, want %d", outcome, name, got, count)
			}
		}
	}
}

// An alert stands while the points it is compared with are taken back: whole,
// or its series' value alone. Its rounds are not judged, which is neither an
// end nor another alert - and once a point is there again they are, and end it
// when its value is back.
func TestAnAlertStandsWhileThePointsItIsComparedWithAreTakenBack(t *testing.T) {
	fixture := settlingYearRound(t)
	ctx := context.Background()
	store, query, point := fixture.aWeekLater()
	fixture.refuseHistoryPast(20*time.Minute, lifecycleHostA, 5)
	round := int64(settling + 1)
	fixture.mustAttempt(round)
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 1 {
		t.Fatalf("setup: events = %+v, want an alert", events)
	}

	// Each longer than the strategy takes to recover, and the value back to a
	// hundred in them, which would end the alert were they judged.
	fixture.refuseHistoryPast(20*time.Minute, lifecycleHostA, 100)
	const rounds = 12
	comparedAt := func(round int64) int64 {
		return fixture.evaluationAt(round) - fixture.interval - int64(week/time.Second)
	}
	series := make(map[execution.SeriesIdentityDigest]bool, len(point))
	for digest := range point {
		series[digest] = true
	}
	for name, takeBack := range map[string]func(times []int64) (int, error){
		"points": func(times []int64) (int, error) { return store.Withdraw(ctx, query, times) },
		"values": func(times []int64) (int, error) { return store.Blank(ctx, query, times, series) },
	} {
		var times []int64
		for ahead := int64(1); ahead <= rounds; ahead++ {
			times = append(times, comparedAt(round+ahead))
		}
		if taken, err := takeBack(times); err != nil || taken != rounds {
			t.Fatalf("%s: %d taken back, %v; want %d", name, taken, err, rounds)
		}
		for range rounds {
			round++
			fixture.mustAttempt(round)
		}
		if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 1 {
			t.Fatalf("%s taken back: events = %+v, want the alert alone", name, events)
		}
	}
	for range rounds {
		round++
		fixture.mustAttempt(round)
	}
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 2 || events[0].EventKind != contract.TriggerEventAbnormal ||
		events[1].EventKind != contract.TriggerEventRecovery {
		t.Fatalf("events = %+v, want the alert ended by rounds that are judged", events)
	}
}

// The room of a Redis is what it says of itself: under four fifths of its
// maxmemory with the bytes added, or no maxmemory set; and one that says
// neither has none.
func TestTheRuntimeRedisHasRoomUnderItsShareOfMaxmemory(t *testing.T) {
	for raw, want := range map[string][2]uint64{
		"# Memory\r\nused_memory:700\r\nused_memory_human:700B\r\nmaxmemory:1000\r\nmaxmemory_policy:noeviction\r\n": {700, 1000},
		"used_memory:5\nmaxmemory:0\n": {5, 0},
	} {
		if used, limit, err := redisMemoryOf(raw); err != nil || used != want[0] || limit != want[1] {
			t.Errorf("redisMemoryOf(%q) = %d, %d, %v; want %v", raw, used, limit, err, want)
		}
	}
	for _, raw := range []string{"", "used_memory:5\n", "used_memory:many\nmaxmemory:0\n"} {
		if used, limit, err := redisMemoryOf(raw); err == nil {
			t.Errorf("redisMemoryOf(%q) = %d, %d, want an error", raw, used, limit)
		}
	}
}
