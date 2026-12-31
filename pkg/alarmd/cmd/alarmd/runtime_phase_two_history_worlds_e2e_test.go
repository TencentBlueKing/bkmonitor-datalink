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
	"maps"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The points settled for the comparisons whose history the storage refuses (017) are held to one rule: what is decided
// from them is what the same history decides when the storage reads it back, and a round short of one of its points is
// decided as today, not at all. A world is run twice. In the first the storage refuses every window past a quarter of
// an hour or so, and the process settles its points. In the second nothing is settled: the storage reads a window back
// with the values it had eighteen minutes past its end, or refuses it when by the design a point of it was never settled.
// What was settled is worked out here from the world alone (settled). The two write the same events.

const (
	historyDay = int64(1440) // rounds a day
	// historySettles, historySettledAgain and historyReadable are the design's: a window is read again 10 minutes past
	// its end and, unsettled still, until 20 minutes past it; and once more at 18, whose answer is the one kept.
	historySettles, historySettledAgain, historyReadable = 600, 1080, 1200
	// historyStep is how long after a round's evaluation time its process begins to look for windows to settle: once the
	// round is done with, and before the next.
	historyStep = 82
)

// historyPoint is what the storage holds of a host in a minute: a number, "null", or "" for no point; how long past the
// minute's end it arrives, and what of it is there before that, other from some time past the end on when it comes in
// two parts; and what it is from half an hour past it on, when that is something else.
type historyPoint struct {
	value     string
	late      int64
	early     string
	part      string
	partAfter int64
	revised   string
}

// historyRound is a round the process runs, in order, and what befalls it.
type historyRound struct {
	round int64
	// starts has a process open before the round, the one before it closed.
	starts bool
	// down has the query service answer nothing in the round's minute.
	down bool
	// reads has the storage read any window back in the round's minute, as it does now and then.
	reads bool
	// early has the storage refuse, in the round's minute, windows of less than ten minutes back too.
	early bool
}

type historyWorld struct {
	strategy lifecycleStrategy
	// offsets are the comparisons' that lie days back, in rounds, and behind is how many rounds behind its own minute a
	// round reads: a log's strategy is delayed by one.
	offsets []int64
	behind  int64
	points  map[string]map[int64]historyPoint
	rounds  []historyRound
	// damaged are the points damaged in the store once their day is over: "gone", or "cut" short.
	damaged map[int64]string
	// evicted is the day, from one, after which the store loses all it has of the queries, zero for never.
	evicted int64
	// edited is the round after which the strategy is edited into change, zero for never. An edit of what it asks is not
	// one of these: another query is another Query Group, with points of its own.
	edited int64
	change lifecycleStrategy
}

// at is host's point of a round's window as a read at now, in the fixture's seconds, finds it. A Slot's own window has
// no null: the query service leaves such a point out.
func (world historyWorld) at(host string, round, end, now int64) string {
	point, has := world.points[host][round]
	if !has {
		return "100"
	}
	switch {
	case now < end+point.late && point.part != "" && now >= end+point.partAfter:
		return point.part
	case now < end+point.late:
		return point.early
	case point.revised != "" && now >= end+1800:
		return point.revised
	}
	return point.value
}

// settled is whether by the design the point of a round's window is one the store has days later. The process hears the first refusal of a query and from then on reads the query's windows again, the
// ones of the last 20 minutes too: once they are 10 minutes past their end and no more than 20, with the query service
// answering. An answer that refuses it is that process's last word. Later is by how many rounds the first refusal is
// taken to be heard late: a point one or none decides is not one to hold the store to.
func (world historyWorld) settled(round int64, later int) bool {
	if world.damaged[round] != "" {
		return false
	}
	// What has not all arrived as the window is read for the last time is not settled: half a value is no point.
	for _, points := range world.points {
		if points[round].late > historySettledAgain {
			return false
		}
	}
	heard, refused := -1, false
	for _, run := range world.rounds {
		if run.starts {
			heard, refused = -1, false
		}
		if run.down {
			continue
		}
		if heard < 0 && !run.reads {
			heard = later
		} else if heard > 0 {
			heard--
		}
		if past := (run.round-round)*60 + historyStep; heard != 0 || refused || past < historySettles || past > historyReadable {
			continue
		}
		if !run.early {
			return true
		}
		refused = true
	}
	return false
}

// asks is the rounds whose points a round's comparisons read of the days before.
func (world historyWorld) asks(round int64) []int64 {
	asked := make([]int64, 0, len(world.offsets))
	for _, offset := range world.offsets {
		asked = append(asked, round-world.behind-offset)
	}
	return asked
}

// decidable is whether the world leaves no doubt which points are settled: no point a round reads hangs on the round
// the first refusal is heard in, and the rounds one query asks for again together - lost ones and the one after them -
// have all of an offset's points or none.
func (world historyWorld) decidable() bool {
	together := map[int64]bool{}
	for index, run := range world.rounds {
		if run.starts || index > 0 && !world.rounds[index-1].down {
			clear(together)
		}
		for _, asked := range world.asks(run.round) {
			has, offset := world.settled(asked, 0), run.round-asked
			if has != world.settled(asked, 1) {
				return false
			}
			if before, seen := together[offset]; seen && before != has {
				return false
			}
			together[offset] = has
		}
	}
	return true
}

func (world historyWorld) say(host string) string {
	var said strings.Builder
	for _, run := range world.rounds {
		if run.starts {
			fmt.Fprintf(&said, "\n  from %d: ", run.round)
		}
		point, has := world.points[host][run.round]
		if !has {
			point.value = "100"
		}
		if point.value == "" {
			point.value = "-"
		}
		said.WriteString(point.value)
		for mark, on := range map[string]bool{"!": run.down, "r": run.reads, "e": run.early, "d": world.damaged[run.round] != ""} {
			if on {
				said.WriteString(mark)
			}
		}
		if point.revised != "" {
			said.WriteString(">" + point.revised)
		}
		said.WriteString(" ")
	}
	return said.String()
}

// historyResult is what a run wrote, and what became of its points.
type historyResult struct {
	events  []string
	raised  map[int64]int
	points  map[string]int
	settled map[string]int
	// refused is how many windows days back the storage refused.
	refused int
	// stored are the rounds whose points the store holds at the end.
	stored map[int64]bool
	// said is what was asked days back and written in each round's minute.
	said []string
}

// play runs the world's rounds, with the store settling when stored.
func (world historyWorld) play(t *testing.T, stored bool) historyResult {
	t.Helper()
	fixture := startLifecycleFixture(t, world.strategy, nil)
	roundOf := func(bucket int64) int64 { return (bucket+fixture.interval-fixture.base)/fixture.interval + 1 }
	var mu sync.Mutex
	var minute historyRound
	var settling bool
	result := historyResult{raised: map[int64]int{}, points: map[string]int{}, settled: map[string]int{}}
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if minute.down {
			// Not a timeout: a second one of those has the group read in slices, which the store answers nothing of.
			writer.WriteHeader(http.StatusBadGateway)
			return true
		}
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		start, end := askedWindow(t, request)
		now := fixture.clock.Load() / 1000
		daysBack := now-end > 12*3600
		if bytes.Contains(body, []byte(`"req"`)) || bytes.Contains(body, []byte(`"reg"`)) {
			t.Errorf("round %d is read in slices, which this query service does not read by: %s", minute.round, body)
		}
		said := fmt.Sprintf("in %d: rounds %d to %d asked, days back %t", minute.round, roundOf(start), roundOf(end)-1, daysBack)
		defer func() { result.said = append(result.said, said) }()
		refuse := func() bool {
			said += ", refused"
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(sampleLimitAnswer))
			return true
		}
		asOf := func(int64) int64 { return now }
		switch {
		case daysBack && minute.reads:
		case daysBack && stored:
			result.refused++
			return refuse()
		case daysBack:
			for bucket := start; bucket+fixture.interval <= end; bucket += fixture.interval {
				if !world.settled(roundOf(bucket), 0) {
					result.refused++
					return refuse()
				}
			}
			asOf = func(end int64) int64 { return end + historySettledAgain }
		case minute.early && now-end >= historySettles:
			return refuse()
		}
		var series []string
		for _, host := range []string{lifecycleHostA, lifecycleHostB} {
			var values []string
			for bucket := start; bucket+fixture.interval <= end; bucket += fixture.interval {
				if value := world.at(host, roundOf(bucket), bucket+fixture.interval, asOf(bucket+fixture.interval)); value != "" && (value != "null" || daysBack || settling) {
					values = append(values, `[`+strconv.FormatInt(bucket*1000, 10)+`,`+value+`]`)
				}
			}
			if len(values) > 0 {
				series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],`+
					`"group_keys":["bk_target_cloud_id","bk_target_ip"],"group_values":["0","`+host+`"],"values":[`+strings.Join(values, ",")+`]}`)
			}
		}
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") + `],"status":null,"trace_id":"history-worlds",` +
			`"is_partial":false,"result_table_id":["system.cpu"]}`))
		return true
	})
	ctx := context.Background()
	store, err := historystore.NewStore(fixture.redis, fixture.cfg.Redis.StatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	queries := map[historystore.Query]bool{}
	// measured leaves how late the data comes, which takes a process up to an hour to measure, as one before this has.
	measured := func() {
		for query := range fixture.bundle.dependencies.HistoryKeeper.Readings() {
			queries[query] = true
		}
		for query := range queries {
			at := time.UnixMilli(fixture.clock.Load()).Add(-time.Minute)
			if err := store.KeepArrival(ctx, query, historystore.Arrival{Past: time.Minute, At: at, Confirmed: true}, 7*24*time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	readAt := func(round int64) int64 {
		return roundReadAtMillis(fixture.cfg, fixture.queryGroup, fixture.evaluationAt(round), fixture.interval)
	}
	written := 0
	for index, run := range world.rounds {
		mu.Lock()
		minute = run
		mu.Unlock()
		if run.starts && index > 0 {
			if run.round-world.rounds[index-1].round > historyDay/2 {
				world.damage(t, fixture, queries)
				if world.evicted != 0 && run.round/historyDay == world.evicted {
					evict(t, fixture)
				}
			}
			fixture.clock.Store(readAt(run.round) - 20_000)
			measured()
			fixture.replace("alarmd-worker-" + strconv.Itoa(index%2))
			for fingerprint, open := range openFingerprints(fixture) {
				if open {
					fixture.waitOpenAlertJudged(run.round, fingerprint, true)
				}
			}
		}
		for at := readAt(run.round); ; at += 1000 {
			fixture.clock.Store(at)
			waitSourceProbes(fixture.bundle)
			if _, _, err := fixture.runner.RunOne(ctx); err != nil && !strings.Contains(err.Error(), heldByMissedRound) {
				mu.Lock()
				defer mu.Unlock()
				t.Fatalf("stored %t: round %d RunOne error = %v\n%s", stored, run.round, err, strings.Join(result.said[max(0, len(result.said)-40):], "\n"))
			}
			mu.Lock()
			fixture.sink.mu.Lock()
			for _, event := range fixture.sink.written[written:] {
				var host string
				_ = json.Unmarshal(event.RecordRef.Dimensions["bk_target_ip"], &host)
				result.said = append(result.said, fmt.Sprintf("in %d: wrote round %d %s %s", run.round, (event.EvaluationTime-fixture.base)/fixture.interval+1, host, event.EventKind))
			}
			written = len(fixture.sink.written)
			fixture.sink.mu.Unlock()
			mu.Unlock()
			if next, _ := fixture.progressSlots(); next > fixture.evaluationAt(run.round) || at > readAt(run.round)+20_000 {
				break
			}
		}
		stepAt := (fixture.evaluationAt(run.round) + historyStep) * 1000
		if fixture.clock.Load() >= stepAt {
			t.Fatalf("round %d is done with at %d, past its step at %d", run.round, fixture.clock.Load(), stepAt)
		}
		mu.Lock()
		settling = true
		mu.Unlock()
		for step := int64(0); step < 3; step++ {
			fixture.clock.Store(stepAt + step*2000)
			if stored {
				fixture.bundle.dependencies.HistoryKeeper.Step(ctx)
			}
		}
		mu.Lock()
		settling = false
		mu.Unlock()
		for fingerprint, open := range openFingerprints(fixture) {
			if open {
				fixture.publishOpenAlert(fingerprint)
			} else {
				fixture.withdrawOpenAlert(fingerprint)
			}
		}
		if world.edited != 0 && run.round == world.edited {
			fixture.change(world.change, run.round)
		}
		fixture.passActiveCopy()
	}
	if stored {
		result.stored = world.stored(t, fixture, queries)
	}
	for _, recorder := range fixture.recorders {
		for _, outcome := range historystore.PointOutcomes {
			result.points[outcome] += int(counterValue(t, recorder, "alarmd_history_store_points_total", map[string]string{"outcome": outcome}))
		}
		for _, outcome := range historystore.SettleOutcomes {
			result.settled[outcome] += int(counterValue(t, recorder, "alarmd_history_store_settled_total", map[string]string{"outcome": outcome}))
		}
	}
	// A query the last round sent beside its own may still be being answered.
	mu.Lock()
	defer mu.Unlock()
	fixture.sink.mu.Lock()
	defer fixture.sink.mu.Unlock()
	seen := map[string]bool{}
	for _, event := range fixture.sink.written {
		if seen[event.EventID] {
			continue
		}
		seen[event.EventID] = true
		var host string
		_ = json.Unmarshal(event.RecordRef.Dimensions["bk_target_ip"], &host)
		round := (event.EvaluationTime-fixture.base)/fixture.interval + 1
		observed, _ := json.Marshal(event.Observed)
		result.events = append(result.events, fmt.Sprintf("round %d %s %s %s %s", round, host, event.EventKind, event.EventID, observed))
		if event.EventKind == contract.TriggerEventAbnormal {
			result.raised[round]++
		}
	}
	return result
}

// askedWindow is the window a query asks for, its end not in it.
func askedWindow(t *testing.T, request *http.Request) (start, end int64) {
	var asked struct {
		StartTime    string `json:"start_time"`
		EndTime      string `json:"end_time"`
		NotTimeAlign bool   `json:"not_time_align"`
	}
	_ = json.NewDecoder(request.Body).Decode(&asked)
	start, startErr := strconv.ParseInt(asked.StartTime, 10, 64)
	end, endErr := strconv.ParseInt(asked.EndTime, 10, 64)
	if startErr != nil || endErr != nil {
		t.Errorf("a query's window [%q, %q)", asked.StartTime, asked.EndTime)
	}
	return start, askedWindowEnd(end, asked.NotTimeAlign)
}

// damage has the world's damaged points of the day over damaged in the store, those it holds.
func (world historyWorld) damage(t *testing.T, fixture *lifecycleFixture, queries map[historystore.Query]bool) {
	t.Helper()
	ctx := context.Background()
	for round, how := range world.damaged {
		bucket := fixture.evaluationAt(round) - fixture.interval
		for query := range queries {
			key := fixture.cfg.Redis.StatePrefix + ":hist:" + string(query.QueryGroup) + ":" + string(query.Revision) + ":" + time.Unix(bucket, 0).UTC().Format("20060102")
			field := strconv.FormatInt(bucket, 10)
			value, err := fixture.redis.HGet(ctx, key, field).Result()
			if err != nil || value == "" {
				continue
			}
			if how == "gone" {
				err = fixture.redis.HDel(ctx, key, field).Err()
			} else {
				err = fixture.redis.HSet(ctx, key, field, value[:len(value)-1]).Err()
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// evict has the store lose every key it has, as a Redis short of memory may.
func evict(t *testing.T, fixture *lifecycleFixture) {
	t.Helper()
	keys, err := fixture.redis.Keys(context.Background(), fixture.cfg.Redis.StatePrefix+":hist:*").Result()
	if err != nil || len(keys) == 0 {
		t.Fatalf("the store's keys %v, error %v", keys, err)
	}
	if err := fixture.redis.Del(context.Background(), keys...).Err(); err != nil {
		t.Fatal(err)
	}
}

// stored are the rounds whose points the store holds, of the queries' together.
func (world historyWorld) stored(t *testing.T, fixture *lifecycleFixture, queries map[historystore.Query]bool) map[int64]bool {
	t.Helper()
	held := map[int64]bool{}
	for query := range queries {
		keys, err := fixture.redis.Keys(context.Background(), fixture.cfg.Redis.StatePrefix+":hist:"+string(query.QueryGroup)+":"+string(query.Revision)+":20[0-9][0-9][0-9][0-9][0-9][0-9]").Result()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			fields, err := fixture.redis.HKeys(context.Background(), key).Result()
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range fields {
				if bucket, err := strconv.ParseInt(field, 10, 64); err == nil {
					held[(bucket+fixture.interval-fixture.base)/fixture.interval+1] = true
				}
			}
		}
	}
	return held
}

// historyStrategy is a comparison with the days before, and how many days back each of its points is.
func historyStrategy(random *rand.Rand) (kind string, config map[string]any, days []int64, plus bool) {
	switch reach := 1 + random.Intn(2); random.Intn(6) {
	case 0:
		return "SimpleYearRound", map[string]any{"floor": 50, "ceil": 50}, []int64{7}, false
	case 1:
		config, plus = map[string]any{"ratio": 1, "shock": 50, "days": reach, "method": "gt"}, true
		kind = "YearRoundAmplitude"
		for day := 1; day <= reach; day++ {
			days = append(days, int64(day))
		}
		return kind, config, days, plus
	case 2:
		for day := 1; day <= reach; day++ {
			days = append(days, int64(day))
		}
		return "YearRoundRange", map[string]any{"ratio": 1.5, "shock": 0, "days": reach, "method": "gt"}, days, false
	default:
		for day := 1; day <= reach; day++ {
			days = append(days, int64(day))
		}
		return "AdvancedYearRound", map[string]any{"floor": 50, "ceil": []any{nil, 50}[random.Intn(2)], "floor_interval": reach, "ceil_interval": 1,
			"fetch_type": []string{"avg", "last"}[random.Intn(2)]}, days, false
	}
}

// countLogs has the item count the lines of a log, a minute behind: a minute without any is a zero.
func countLogs(item map[string]any) {
	query := item["query_configs"].([]any)[0].(map[string]any)
	query["data_source_label"], query["data_type_label"], query["agg_method"] = "bk_log_search", "log", "COUNT"
	query["index_set_id"], query["result_table_id"], query["query_string"], query["metric_field"] = "7", "", "*", ""
}

// randomHistoryWorld is a world of a few days of length rounds each, as far apart as the comparison reaches.
func randomHistoryWorld(random *rand.Rand, length int64) historyWorld {
	for {
		kind, config, days, plus := historyStrategy(random)
		world := historyWorld{points: map[string]map[int64]historyPoint{}, damaged: map[int64]string{}}
		for _, day := range days {
			world.offsets = append(world.offsets, day*historyDay)
			if plus {
				world.offsets = append(world.offsets, day*historyDay+1)
			}
		}
		asZero := random.Intn(3) == 0
		if asZero {
			world.behind = 1
		}
		algorithm := func(config map[string]any) func(map[string]any) {
			return func(item map[string]any) {
				item["algorithms"] = []any{map[string]any{"level": 1, "type": kind, "config": config}}
				if asZero {
					countLogs(item)
				}
			}
		}
		window := 1 + random.Intn(3)
		// Half of the worlds have a midnight in their days, and all of them lie ahead of the wall clock Redis goes by.
		base := (time.Now().Unix()/86400+1)*86400 + 6*3600
		if random.Intn(2) == 0 {
			base = (time.Now().Unix()/86400+2)*86400 - (3+random.Int63n(length))*60
		}
		world.strategy = lifecycleStrategy{revision: 7, noDataOff: true, edit: algorithm(config), checkWindow: window, triggerCount: 1 + random.Intn(window),
			recoveryWindow: 1 + random.Intn(2), base: base}
		starts := []int64{0}
		if days[0] == 7 {
			starts = append(starts, 7*historyDay)
		} else {
			for day := int64(1); day <= days[len(days)-1]+1; day++ {
				starts = append(starts, day*historyDay)
			}
		}
		for dayIndex, start := range starts {
			stopped, down := int64(0), 0
			for minute := int64(1); minute <= length; minute++ {
				run := historyRound{round: start + minute, starts: minute == 1 || dayIndex == 0 && minute == 2}
				if minute > 3 && stopped == 0 && random.Intn(25) == 0 {
					// The process is stopped for minutes, and another starts after them.
					minute += []int64{0, 2, 5, 8}[random.Intn(4)]
					if minute > length {
						break
					}
					stopped, run.round, run.starts = 1, start+minute, true
				}
				if longest := []int{6, 2}[min(dayIndex, 1)]; minute > 3 && minute < length && !run.starts {
					if down > 0 {
						down--
						run.down = true
					} else if random.Intn(12) == 0 && !world.rounds[len(world.rounds)-1].down {
						down = random.Intn(longest)
						run.down = true
					}
				}
				if !run.down {
					run.reads = dayIndex > 0 && minute > 2 && random.Intn(8) == 0
					run.early = random.Intn(12) == 0
				}
				world.rounds = append(world.rounds, run)
				if random.Intn(10) == 0 {
					world.damaged[run.round] = []string{"gone", "cut"}[random.Intn(2)]
				}
			}
			for _, host := range []string{lifecycleHostA, lifecycleHostB} {
				if world.points[host] == nil {
					world.points[host] = map[int64]historyPoint{}
				}
				for minute := int64(0); minute <= length; minute++ {
					var point historyPoint
					switch pick := random.Intn(20); {
					case pick < 8:
						continue
					case pick < 13:
						point.value = "30"
					case pick < 15:
						point.value = "0"
					case pick < 16:
						point.value = "null"
					case pick < 18:
						point.value = "260.5"
					}
					if random.Intn(8) == 0 {
						point.late = 60 * (1 + random.Int63n(8))
					}
					if random.Intn(6) == 0 {
						point.revised = []string{"10", "400", "null", "0"}[random.Intn(4)]
					}
					world.points[host][start+minute] = point
				}
			}
		}
		if world.decidable() {
			return world
		}
	}
}

func historyWorlds() int64 {
	if worlds, err := strconv.ParseInt(os.Getenv("ALARMD_HISTORY_WORLDS"), 10, 64); err == nil {
		return worlds
	}
	return 8
}

func historyFirstWorld() int64 {
	if first, err := strconv.ParseInt(os.Getenv("ALARMD_HISTORY_FIRST_WORLD"), 10, 64); err == nil {
		return first
	}
	return 1
}

func TestWhatIsDecidedFromSettledPointsIsWhatTheHistoryReadBackDecides(t *testing.T) {
	var mu sync.Mutex
	played, decided, served := 0, 0, 0
	t.Run("worlds", func(t *testing.T) {
		for seed := historyFirstWorld(); seed < historyFirstWorld()+historyWorlds(); seed++ {
			t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
				t.Parallel()
				world := randomHistoryWorld(rand.New(rand.NewSource(seed)), 22)
				t.Logf("trigger %d of %d, recovery %d, offsets %v, %d behind, damaged %v\nA %s\nB %s", world.strategy.triggerCount, world.strategy.checkWindow,
					world.strategy.recoveryWindow, world.offsets, world.behind, world.damaged, world.say(lifecycleHostA), world.say(lifecycleHostB))
				settled := world.play(t, true)
				read := world.play(t, false)
				t.Logf("points %v, settled %v, %d refused", settled.points, settled.settled, settled.refused)
				for _, run := range world.rounds {
					for _, asked := range world.asks(run.round) {
						if want := world.settled(asked, 0); world.damaged[asked] == "" && settled.stored[asked] != want {
							t.Errorf("round %d reads %d: stored %t, by the design %t", run.round, asked, settled.stored[asked], want)
						}
					}
				}
				if !slices.Equal(settled.events, read.events) {
					t.Logf("said from settled points:\n%s\nEND\nsaid from the history read back:\n%s\nEND", strings.Join(settled.said, "\n"), strings.Join(read.said, "\n"))
					t.Fatalf("decided from settled points:\n%s\nfrom the history read back:\n%s", strings.Join(settled.events, "\n"), strings.Join(read.events, "\n"))
				}
				if read.points[historystore.PointServed] != 0 {
					t.Fatalf("the run with nothing settled was served points: %v", read.points)
				}
				mu.Lock()
				defer mu.Unlock()
				played++
				served += settled.points[historystore.PointServed]
				for round := range maps.Keys(settled.raised) {
					decided += settled.raised[round]
				}
			})
		}
	})
	if !t.Failed() && played == 0 {
		t.Skip("no world was played: each was skipped for want of a Redis")
	}
	if !t.Failed() && (served == 0 || decided == 0) {
		t.Fatalf("%d points served and %d alerts raised over all worlds: the case holds the store to nothing", served, decided)
	}
	t.Logf("%d points served, %d alerts raised", served, decided)
}

// Data that comes late once - its minute's at 12 past its end, where the rest is there within one - is settled as what
// it came to, not as far as it had come at ten (P15): a day later the comparison with that minute is decided as when
// the storage reads it back. How late a query's data comes is measured about once an hour, and says a minute here
// throughout.
func TestAPointThatHadNotAllArrivedIsNotComparedWith(t *testing.T) {
	// The first day goes on until the late minute's window is read for the last time.
	const late, length = int64(8), int64(30)
	for name, value := range map[string]struct {
		early, today, before string
		log                  bool
		kind                 string
	}{
		// 100 yesterday, 10 of it there after ten minutes: 100 today is not nine times over.
		"no alert raised": {early: "10", today: "100", before: "100", kind: contract.TriggerEventAbnormal},
		// 100 yesterday, 260 of it counted twice until it was all there: 260 today is as far over as the minute before.
		"no alert ended": {early: "260", today: "260", before: "260", kind: contract.TriggerEventRecovery},
		// Nothing of a log's minute there after ten: no lines yesterday is not what it was either.
		"no alert raised over a log not there yet": {today: "100", before: "100", log: true, kind: contract.TriggerEventAbnormal},
	} {
		t.Run(name, func(t *testing.T) {
			var edits []func(map[string]any)
			if value.log {
				edits = append(edits, countLogs)
			}
			world := historyDays(overADay(50, edits...), length, "100", "100")
			if value.log {
				world.behind = 1
			}
			for _, host := range []string{lifecycleHostA, lifecycleHostB} {
				world.points[host][late] = historyPoint{value: "100", late: 720, early: value.early}
				for minute := int64(1); minute < late; minute++ {
					world.points[host][historyDay+minute] = historyPoint{value: value.before}
				}
				world.points[host][historyDay+late] = historyPoint{value: value.today}
			}
			settled := world.play(t, true)
			read := world.play(t, false)
			if !slices.Equal(settled.events, read.events) {
				t.Errorf("decided from settled points:\n%s\nfrom the history read back:\n%s", strings.Join(settled.events, "\n"), strings.Join(read.events, "\n"))
			}
			for _, event := range settled.events {
				if strings.HasPrefix(event, fmt.Sprintf("round %d %s %s", historyDay+late+world.behind, lifecycleHostA, value.kind)) {
					t.Errorf("%s: against what of yesterday's minute had come within ten minutes, %q of 100", event, value.early)
				}
			}
			if settled.points[historystore.PointServed] == 0 || len(settled.events) == 0 && value.kind == contract.TriggerEventRecovery {
				t.Fatalf("points %v, events %v: the case is not its own", settled.points, settled.events)
			}
		})
	}
}

// kindsOf are the events less what tells two of a round's apart: the round, the host and what was said of it.
func kindsOf(events []string) []string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, strings.Join(strings.Fields(event)[:4], " "))
	}
	return kinds
}

// A pile-up holds back all that comes in half an hour, or in two and a half, and lets it go at once, past when its first
// minutes are read again. A day later no alert is raised and none ended that the history as it came to be does not raise or end, and
// what came after the pile-up is decided as ever. A minute of the pile-up may go undecided.
func TestAPileUpRaisesAndEndsNothingADayLater(t *testing.T) {
	const from = int64(15)
	for name, value := range map[string]struct {
		held         int64
		early, today string
		log          bool
		// replaced is how many rounds after the pile-up began another process takes the Query Group over, zero for never.
		replaced int64
		// part is what there is of each minute from twenty rounds before the rest on.
		part string
	}{
		"nothing of a log's":             {held: 30, today: "100", log: true},
		"a part of a metric's":           {held: 30, early: "10", today: "100"},
		"more than it came to":           {held: 30, early: "260", today: "260"},
		"a part, for two hours and half": {held: 150, early: "10", today: "100"},
		"a part, let go in two":          {held: 60, early: "10", part: "50", today: "100"},
		"a part, taken over within it":   {held: 60, early: "10", today: "100", replaced: 30},
		"a part, taken over as it ends":  {held: 30, early: "10", today: "100", replaced: 32},
	} {
		t.Run(name, func(t *testing.T) {
			released := from + value.held
			spike, length := released+10, released+27
			var edits []func(map[string]any)
			if value.log {
				edits = append(edits, countLogs)
			}
			world := historyDays(overADay(50, edits...), length, "100", value.today)
			if value.log {
				world.behind = 1
			}
			for minute := int64(1); minute <= length; minute++ {
				world.points[lifecycleHostB][historyDay+minute] = historyPoint{value: value.today}
			}
			world.points[lifecycleHostA][historyDay+spike] = historyPoint{value: "400"}
			if value.replaced != 0 {
				world.rounds[from+value.replaced-1].starts = true
			}
			came := world
			came.points = map[string]map[int64]historyPoint{lifecycleHostA: maps.Clone(world.points[lifecycleHostA]), lifecycleHostB: maps.Clone(world.points[lifecycleHostB])}
			for minute := from; minute < released; minute++ {
				for _, host := range []string{lifecycleHostA, lifecycleHostB} {
					world.points[host][minute] = historyPoint{value: "100", late: (released - minute) * 60, early: value.early,
						part: value.part, partAfter: (released - 20 - minute) * 60}
				}
			}
			settled := world.play(t, true)
			said, want := kindsOf(settled.events), kindsOf(came.play(t, false).events)
			for _, event := range said {
				if !slices.Contains(want, event) {
					t.Errorf("%s: not of the history as it came to be", event)
				}
			}
			for _, event := range want {
				var round int64
				if _, err := fmt.Sscanf(event, "round %d", &round); err != nil {
					t.Fatal(err)
				}
				// The day's last points are not ten minutes past their end as it stops.
				if round > historyDay+released+world.behind && round < historyDay+length-20 && !slices.Contains(said, event) {
					t.Errorf("%s: not said, though the pile-up was over", event)
				}
			}
			if !slices.Contains(said, fmt.Sprintf("round %d %s %s", historyDay+spike+world.behind, lifecycleHostA, contract.TriggerEventAbnormal)) {
				t.Fatalf("said %v: the minutes past the pile-up are not decided and the case is not its own", said)
			}
		})
	}
}

// A comparison with the last periods reads them all at once, the nearest not ten minutes old: refused for the oldest, no
// store has the nearest and none ever answers it whole. It is not decided, as with no store, and costs nothing beside:
// no window of it is read again, and its points are told as recent, not as ones that were lost.
func TestAComparisonWithTheLastPeriodsIsNotSettled(t *testing.T) {
	const periods, refusesPast, rounds = 20, 15 * 60, int64(50)
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, checkWindow: 1, triggerCount: 1, recoveryWindow: 1, edit: func(item map[string]any) {
		item["algorithms"] = []any{map[string]any{"level": 1, "type": "AdvancedRingRatio", "config": map[string]any{
			"floor": nil, "ceil": 50, "floor_interval": 1, "ceil_interval": periods, "fetch_type": "avg"}}}
	}}, nil)
	var mu sync.Mutex
	refused, reads := 0, 0
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		start, end := askedWindow(t, request)
		reads++
		if fixture.clock.Load()/1000-start > refusesPast {
			refused++
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(sampleLimitAnswer))
			return true
		}
		var values []string
		for bucket := start; bucket+fixture.interval <= end; bucket += fixture.interval {
			value := "100"
			if bucket+fixture.interval == fixture.evaluationAt(rounds) {
				value = "300"
			}
			values = append(values, `[`+strconv.FormatInt(bucket*1000, 10)+`,`+value+`]`)
		}
		_, _ = writer.Write([]byte(`{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["bk_target_cloud_id","bk_target_ip"],` +
			`"group_values":["0","` + lifecycleHostA + `"],"values":[` + strings.Join(values, ",") + `]}],"status":null,"trace_id":"history-ring","is_partial":false,"result_table_id":["system.cpu"]}`))
		return true
	})
	ctx := context.Background()
	store, err := historystore.NewStore(fixture.redis, fixture.cfg.Redis.StatePrefix)
	if err != nil {
		t.Fatal(err)
	}
	keeper := fixture.bundle.dependencies.HistoryKeeper
	for round := int64(1); round <= rounds; round++ {
		fixture.mustAttempt(round)
		if round == 1 {
			for query := range keeper.Readings() {
				if err := store.KeepArrival(ctx, query, historystore.Arrival{Past: time.Minute, At: time.UnixMilli(fixture.clock.Load()), Confirmed: true}, 24*time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			fixture.replace("alarmd-worker-1")
			keeper = fixture.bundle.dependencies.HistoryKeeper
			continue
		}
		fixture.clock.Store((fixture.evaluationAt(round) + historyStep) * 1000)
		keeper.Step(ctx)
	}
	settled, points := keeper.Stats()
	if refused == 0 {
		t.Fatalf("none of %d reads was refused: the case is not its own", reads)
	}
	for outcome, windows := range settled {
		if windows != 0 {
			t.Errorf("%d windows were to be settled and came to %s, want none looked at", windows, outcome)
		}
	}
	for outcome, count := range points {
		if (count != 0) != (outcome == historystore.PointRecent) {
			t.Errorf("%d points %s, want all of them recent", count, outcome)
		}
	}
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 0 {
		t.Errorf("%d events of a comparison whose history nobody has", len(events))
	}
}

// overADay is a comparison of each minute with the one a day before, an alert at more than percent over it.
func overADay(percent int, edits ...func(map[string]any)) lifecycleStrategy {
	return lifecycleStrategy{revision: 7, noDataOff: true, checkWindow: 1, triggerCount: 1, recoveryWindow: 1, edit: both(append(edits, func(item map[string]any) {
		item["algorithms"] = []any{map[string]any{"level": 1, "type": "AdvancedYearRound", "config": map[string]any{
			"floor": nil, "ceil": percent, "floor_interval": 1, "ceil_interval": 1, "fetch_type": "avg"}}}
	})...)}
}

// historyDays is a world of days of length rounds, host A at the day's value throughout and host B at 100. A process
// is started with each day, and once more after the first round of the first, by when the refusal has been heard.
func historyDays(strategy lifecycleStrategy, length int64, values ...string) historyWorld {
	// One start for every play of the world: an event is named by when it is of, and a minute may pass between two.
	strategy.base = time.Now().Unix()/60*60 + 60
	world := historyWorld{strategy: strategy, offsets: []int64{historyDay}, damaged: map[int64]string{},
		points: map[string]map[int64]historyPoint{lifecycleHostA: {}, lifecycleHostB: {}}}
	for day, value := range values {
		start := int64(day) * historyDay
		for minute := int64(1); minute <= length; minute++ {
			world.rounds = append(world.rounds, historyRound{round: start + minute, starts: minute == 1 || day == 0 && minute == 2})
			world.points[lifecycleHostA][start+minute] = historyPoint{value: value}
		}
	}
	return world
}

// abnormalRounds are the rounds host A was found over in.
func abnormalRounds(events []string) (rounds []int64) {
	for _, event := range events {
		var round int64
		var host, kind string
		if _, err := fmt.Sscanf(event, "round %d %s %s", &round, &host, &kind); err == nil && host == lifecycleHostA && kind == contract.TriggerEventAbnormal {
			rounds = append(rounds, round)
		}
	}
	return rounds
}

// Three rounds lost together and judged with the one after them, the day before's point of the middle one gone from
// the store: the other two are decided by their own points, as they are when nothing is lost, and the middle one is
// not decided (P20).
func TestALostRoundShortOfItsPointLeavesTheOthersLostWithItDecided(t *testing.T) {
	const length, middle = int64(22), historyDay + 9
	whole := historyDays(overADay(50), length, "100", "300")
	whole.damaged[middle-historyDay] = "gone"
	lost := whole
	lost.rounds = slices.Clone(whole.rounds)
	for index := range lost.rounds {
		if round := lost.rounds[index].round; round >= middle-1 && round <= middle+1 {
			lost.rounds[index].down = true
		}
	}
	want := abnormalRounds(whole.play(t, true).events)
	if !slices.Contains(want, middle-1) || slices.Contains(want, middle) || !slices.Contains(want, middle+1) {
		t.Fatalf("with nothing lost A is over in rounds %v, want %d and %d with %d between them not decided", want, middle-1, middle+1, middle)
	}
	if got := abnormalRounds(lost.play(t, true).events); !slices.Equal(got, want) {
		t.Fatalf("with rounds %d to %d lost A is over in rounds %v, want %v as when they are not", middle-1, middle+1, got, want)
	}
}

// The query service answers nothing for minutes. A window is read for its points once a minute from ten minutes past its
// end to twenty, ten times, and the windows not settled yet are taken up by the first round answered again: up to nine
// minutes without an answer lose none, and longer ones those whose last read was before that round. It comes at once,
// or with the probe of a Query Group left alone for failing, five minutes on at most. A day later the minutes lost are
// not decided, and every other is (P18).
func TestAnOutageLosesOnlyTheMinutesItLeavesNoReadOf(t *testing.T) {
	const from, lastRead, probed = int64(14), int64(18), int64(5)
	for _, minutes := range []int64{5, 9, 10, 15, 30} {
		t.Run(fmt.Sprintf("%d minutes", minutes), func(t *testing.T) {
			// The first day goes on until the minutes after the outage are settled.
			length := from + minutes + probed + 14
			world := historyDays(overADay(50), length, "100", "300")
			for index := range world.rounds {
				if round := world.rounds[index].round; round >= from && round < from+minutes {
					world.rounds[index].down = true
				}
			}
			result := world.play(t, true)
			answered := int64(0)
			for _, said := range result.said {
				var minute int64
				if _, err := fmt.Sscanf(said, "in %d: rounds", &minute); err == nil && minute >= from && (answered == 0 || minute < answered) {
					answered = minute
				}
			}
			if late := answered - from - minutes; late < 0 || late > probed || minutes < 10 && late != 0 {
				t.Fatalf("the first round answered after the outage is %d, want %d or with a probe after it", answered, from+minutes)
			}
			lost := max(0, answered-lastRead-(from-9))
			var want, got []int64
			for minute := int64(3); minute <= length-9; minute++ {
				if first := from - 9; minute < first || minute >= first+lost {
					want = append(want, historyDay+minute)
				}
			}
			for _, round := range abnormalRounds(result.events) {
				if round >= historyDay+3 && round <= historyDay+length-9 {
					got = append(got, round)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("A is over in rounds %v, want %v: %d minutes lost", got, want, lost)
			}
			t.Logf("answered again %d minutes after the outage, %d minutes lost", answered-from-minutes, lost)
		})
	}
}

// A Redis short of memory drops every key of the store. Points it no longer has are not known, which is not that there
// was nothing: no comparison with them is decided, and the day after is by the points settled since (P6).
func TestAStoreThatLostItsKeysDecidesNothingFromThemAndGoesOn(t *testing.T) {
	const length = int64(22)
	for name, edits := range map[string][]func(map[string]any){"a metric": nil, "a log, whose missing minute is a zero": {countLogs}} {
		t.Run(name, func(t *testing.T) {
			world := historyDays(overADay(50, edits...), length, "100", "300", "900")
			world.evicted = 1
			if edits != nil {
				world.behind = 1
			}
			result := world.play(t, true)
			var decided []int64
			for _, round := range abnormalRounds(result.events) {
				if round <= historyDay+length+world.behind {
					t.Errorf("A is over in round %d, against points that are gone", round)
				} else if round >= 2*historyDay+3 && round <= 2*historyDay+length-9 {
					decided = append(decided, round)
				}
			}
			if want := length - 11; int64(len(decided)) != want {
				t.Errorf("A is over in rounds %v of the day after, want each of the %d whose points are settled", decided, want)
			}
		})
	}
}

// A strategy whose bound is edited while its history is refused is decided by the new one from the points settled before
// the edit: it asks what it asked.
func TestAnEditedBoundGoesOnFromThePointsSettledBefore(t *testing.T) {
	const length, after = int64(22), historyDay + 5
	// 100 yesterday and 170 today: over by more than 50 in a hundred, and not by more than 80.
	world := historyDays(overADay(50), length, "100", "170")
	world.edited, world.change = after, overADay(80)
	world.change.revision = 8
	for _, round := range []int64{historyDay + 11, historyDay + 12} {
		world.points[lifecycleHostA][round] = historyPoint{value: "190"}
	}
	settled := world.play(t, true)
	if over := abnormalRounds(settled.events); len(over) < 3 || !slices.Contains(over, after) || !slices.Equal(over[len(over)-2:], []int64{historyDay + 11, historyDay + 12}) ||
		slices.Contains(over, historyDay+10) || slices.Contains(over, historyDay+13) {
		t.Errorf("over the day before in rounds %v, want those to the edit after %d and then %d and %d", over, after, historyDay+11, historyDay+12)
	}
	if read := world.play(t, false); !slices.Equal(settled.events, read.events) {
		t.Errorf("decided from settled points:\n%s\nfrom the history read back:\n%s", strings.Join(settled.events, "\n"), strings.Join(read.events, "\n"))
	}
}

// manySeries is a Query Group of series series whose history is refused, and the process that runs it.
type manySeries struct {
	*lifecycleFixture
	store   *historystore.Store
	queries map[historystore.Query]bool
}

// startManySeries starts one after its first round, by when the refusal has been heard, at what each series is of a
// bucket at now.
func startManySeries(t *testing.T, strategy lifecycleStrategy, series int, value func(fixture *lifecycleFixture, index int, bucket, now int64) string) *manySeries {
	t.Helper()
	hosts := lifecycleHostRecords("")
	for index := range 256 {
		ip := windowMeasureSeriesValues(index)["bk_target_ip"]
		record := fmt.Sprintf(`{"bk_host_id":%d,"bk_host_innerip":%q,"bk_cloud_id":0,"bk_biz_id":2}`, 1000+index, ip)
		hosts[ip+"|0"], hosts[strconv.Itoa(1000+index)] = record, record
	}
	run := &manySeries{queries: map[historystore.Query]bool{},
		lifecycleFixture: startLifecycleFixtureWith(t, strategy, hosts, func(cfg *config.Config) { cfg.PhaseTwo.Coordinator.MaxRetainedBytes = 256 << 20 })}
	answers := windowMeasureAnswers{series: series, step: strategy.period(), value: func(index int, bucket int64) string {
		return value(run.lifecycleFixture, index, bucket, run.clock.Load()/1000)
	}}
	run.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		_, end := askedWindow(t, request)
		if run.clock.Load()/1000-end > 12*3600 {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(sampleLimitAnswer))
			return true
		}
		var query map[string]any
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		if err := decoder.Decode(&query); err != nil {
			t.Errorf("a query's body: %v", err)
		}
		query["end_time"] = strconv.FormatInt(end, 10)
		body, _ = json.Marshal(query)
		request.Body = io.NopCloser(bytes.NewReader(body))
		answers.ServeHTTP(writer, request)
		return true
	})
	var err error
	if run.store, err = historystore.NewStore(run.redis, run.cfg.Redis.StatePrefix); err != nil {
		t.Fatal(err)
	}
	run.round(1)
	for query := range run.bundle.dependencies.HistoryKeeper.Readings() {
		run.queries[query] = true
	}
	run.opened(2, "alarmd-worker-1")
	return run
}

// opened has another process run from round on, how late the data comes measured already.
func (run *manySeries) opened(round int64, worker string) {
	run.t.Helper()
	run.clock.Store((run.evaluationAt(round) - 20) * 1000)
	for query := range run.queries {
		at := time.UnixMilli(run.clock.Load()).Add(-time.Minute)
		if err := run.store.KeepArrival(context.Background(), query, historystore.Arrival{Past: time.Minute, At: at, Confirmed: true}, 7*24*time.Hour); err != nil {
			run.t.Fatal(err)
		}
	}
	run.replace(worker)
}

// round attempts a round until it has ended or its minute is over: how it ended, and the series it found over.
func (run *manySeries) round(round int64) (ended string, over []string) {
	run.t.Helper()
	run.observationsMu.Lock()
	before := len(run.observations)
	run.observationsMu.Unlock()
	run.sink.mu.Lock()
	written := len(run.sink.written)
	run.sink.mu.Unlock()
	readAt := roundReadAtMillis(run.cfg, run.queryGroup, run.evaluationAt(round), run.interval)
	for at := readAt; at < readAt+50_000; at += 1000 {
		run.clock.Store(at)
		waitSourceProbes(run.bundle)
		if _, _, err := run.runner.RunOne(context.Background()); err != nil {
			ended = "error: " + err.Error()
		}
		run.observationsMu.Lock()
		for _, observation := range run.observations[before:] {
			if observation.Stage == observability.StageSlotCompleted && observation.SlotCompletionKind != "" && observation.Trace.EvaluationTime == run.evaluationAt(round) {
				ended = observation.SlotCompletionKind
			}
		}
		run.observationsMu.Unlock()
		if next, _ := run.progressSlots(); next > run.evaluationAt(round) {
			break
		}
	}
	run.sink.mu.Lock()
	defer run.sink.mu.Unlock()
	for _, event := range run.sink.written[written:] {
		if event.EventKind == contract.TriggerEventAbnormal && event.EvaluationTime == run.evaluationAt(round) {
			var device string
			_ = json.Unmarshal(event.RecordRef.Dimensions["device_name"], &device)
			over = append(over, device)
		}
	}
	slices.Sort(over)
	return ended, slices.Compact(over)
}

// settle has the round's process settle what is due once the round is done with.
func (run *manySeries) settle(round int64) {
	for step := int64(0); step < 3; step++ {
		run.clock.Store((run.evaluationAt(round) + historyStep + step) * 1000)
		run.bundle.dependencies.HistoryKeeper.Step(context.Background())
	}
}

// byDevice has an item tell its series apart by device too.
func byDevice(item map[string]any) {
	item["query_configs"].([]any)[0].(map[string]any)["agg_dimension"] = []any{"bk_target_ip", "bk_target_cloud_id", "device_name"}
}

// pointsAside has the store hold none of its points, or all of them again.
func (run *manySeries) pointsAside(aside bool) {
	run.t.Helper()
	const mark = "aside:"
	ctx, from := context.Background(), run.cfg.Redis.StatePrefix+":hist:*:20[0-9][0-9][0-9][0-9][0-9][0-9]"
	if !aside {
		from = mark + from
	}
	keys, err := run.redis.Keys(ctx, from).Result()
	if err != nil || len(keys) == 0 {
		run.t.Fatalf("the store's points %v, %v, want some", keys, err)
	}
	for _, key := range keys {
		to := mark + key
		if !aside {
			to = strings.TrimPrefix(key, mark)
		}
		if err := run.redis.Rename(ctx, key, to).Err(); err != nil {
			run.t.Fatal(err)
		}
	}
}

// A few series' data comes late and the rest's does not: a day later the few are not found over for it, and every other
// is decided at every minute, those before the few came in too.
func TestAFewSeriesDataComingLateLeavesTheRestDecided(t *testing.T) {
	const series, few = 100, 2
	var want []string
	for index := 0; index < series; index += 10 {
		want = append(want, windowMeasureSeriesValues(index)["device_name"])
	}
	for name, late := range map[string]struct{ from, released, length int64 }{
		"by up to twelve minutes": {from: 12, released: 24, length: 34},
		"held for half an hour":   {from: 12, released: 42, length: 64},
	} {
		t.Run(name, func(t *testing.T) {
			run := startManySeries(t, overADay(50, byDevice), series, func(fixture *lifecycleFixture, index int, bucket, now int64) string {
				switch from, until := fixture.evaluationAt(late.from)-fixture.interval, fixture.evaluationAt(late.released)-fixture.interval; {
				case bucket > fixture.evaluationAt(historyDay)-3600:
					if index%10 == 0 {
						return "300"
					}
				case index%10 == 1 && index/10 < few && bucket >= from && bucket < until && now < until:
					return "10"
				}
				return "100"
			})
			for round := int64(2); round <= late.length; round++ {
				run.round(round)
				run.settle(round)
			}
			run.opened(historyDay+1, "alarmd-worker-0")
			for round := historyDay + 1; round <= historyDay+late.length-11; round++ {
				if ended, over := run.round(round); !slices.Equal(over, want) {
					t.Errorf("round %d, a day after the few were late from %d to %d, ended %s: over %v, want %v", round, late.from, late.released, ended, over, want)
				}
			}
		})
	}
}

// withEvents has an item of a metric count events beside it, by the same dimensions.
func withEvents(item map[string]any) {
	queries := item["query_configs"].([]any)
	item["query_configs"] = append(queries, map[string]any{"data_source_label": "custom", "data_type_label": "event",
		"result_table_id": "k8s_event", "custom_event_name": "PodError", "agg_method": "COUNT", "agg_interval": lifecycleInterval,
		"agg_dimension": queries[0].(map[string]any)["agg_dimension"], "agg_condition": []any{}, "alias": "b", "functions": []any{}})
	item["expression"] = "a + b"
}

// An item with events in it takes a history it has not for zero. A few series held up are then no series alone that
// nothing is said of, which would be up from zero a day later: no series is decided at the minutes in doubt, and at
// every one after them all are.
func TestAFewSeriesHeldUpAreNoZeroOfAnItemWithEvents(t *testing.T) {
	const series, from, released, length = 100, 12, 42, 64
	var want []string
	for index := 0; index < series; index += 10 {
		want = append(want, windowMeasureSeriesValues(index)["device_name"])
	}
	for name, part := range map[string]string{"half there": "50", "none there": ""} {
		t.Run(name, func(t *testing.T) {
			run := startManySeries(t, overADay(50, byDevice, withEvents), series, func(fixture *lifecycleFixture, index int, bucket, now int64) string {
				switch until := fixture.evaluationAt(released) - fixture.interval; {
				case bucket > fixture.evaluationAt(historyDay)-3600:
					if index%10 == 0 {
						return "300"
					}
				case index%50 == 1 && bucket >= fixture.evaluationAt(from)-fixture.interval && bucket < until && now < until:
					return part
				}
				return "100"
			})
			for round := int64(2); round <= length; round++ {
				run.round(round)
				run.settle(round)
			}
			run.opened(historyDay+1, "alarmd-worker-0")
			// The first window read again after the release is the one of nineteen rounds before it.
			for round := int64(1); round <= length-11; round++ {
				decided := want
				if round < released-19 {
					decided = nil
				}
				if ended, over := run.round(historyDay + round); !slices.Equal(over, decided) {
					t.Errorf("round %d, a day after two were held up from %d to %d, ended %s: over %v, want %v", round, from, released, ended, over, decided)
				}
			}
		})
	}
}

// A strategy of points five minutes apart is settled by windows as far apart, and a pile-up of an hour ends in any
// minute between two: a day later only what is over is found over, in every round whose window was read again after the
// pile-up. Points ten minutes apart are further than the two reads of a window are, and a pile-up could end between
// those of two: nothing of them is settled or judged, and they are told as coarse.
func TestAPileUpEndingAnyMinuteOfALongPeriodRaisesNothingADayLater(t *testing.T) {
	const series, from, released, length = 20, int64(6), int64(12), int64(18)
	over := []string{windowMeasureSeriesValues(0)["device_name"], windowMeasureSeriesValues(10)["device_name"]}
	for _, value := range []struct{ period, past int64 }{{300, 1}, {300, 2}, {300, 3}, {300, 4}, {600, 9}} {
		t.Run(fmt.Sprintf("%d minutes into one of %d", value.past, value.period/60), func(t *testing.T) {
			strategy, day := overADay(50, byDevice), 86400/value.period
			strategy.interval = value.period
			until := func(fixture *lifecycleFixture) int64 { return fixture.evaluationAt(released) + value.past*60 }
			run := startManySeries(t, strategy, series, func(fixture *lifecycleFixture, index int, bucket, now int64) string {
				switch {
				case bucket > fixture.evaluationAt(day)-7200:
					if index%10 == 0 {
						return "300"
					}
				case bucket >= fixture.evaluationAt(from)-value.period && now < until(fixture):
					return "10"
				}
				return "100"
			})
			counted := func() map[string]int {
				counts := map[string]int{}
				for _, outcome := range historystore.PointOutcomes {
					if count := counterValue(t, run.bundle.dependencies.Recorder, "alarmd_history_store_points_total", map[string]string{"outcome": outcome}); count > 0 {
						counts[outcome] = int(count)
					}
				}
				for _, outcome := range historystore.SettleOutcomes {
					if count := counterValue(t, run.bundle.dependencies.Recorder, "alarmd_history_store_settled_total", map[string]string{"outcome": outcome}); count > 0 {
						counts["settled "+outcome] = int(count)
					}
				}
				return counts
			}
			for round := int64(2); round <= length; round++ {
				run.round(round)
				for at := run.evaluationAt(round) + historyStep; at < run.evaluationAt(round+1); at += 60 {
					run.clock.Store(at * 1000)
					run.bundle.dependencies.HistoryKeeper.Step(context.Background())
				}
			}
			first := counted()
			run.opened(day+1, "alarmd-worker-0")
			for round := int64(1); round <= length-2; round++ {
				// A window is read again within a minute of eighteen past its end.
				var want []string
				if value.period == 300 && run.evaluationAt(round)+historySettledAgain+historyStep%60 >= until(run.lifecycleFixture) {
					want = over
				}
				if ended, found := run.round(day + round); !slices.Equal(found, want) {
					t.Errorf("round %d, a day after the pile-up from %d to %d, ended %s: over %v, want %v", round, from, released, ended, found, want)
				}
			}
			if value.period == 600 {
				for _, counts := range []map[string]int{first, counted()} {
					if len(counts) != 1 || counts[historystore.PointCoarse] == 0 {
						t.Errorf("counted %v, want points told as coarse and nothing else", counts)
					}
				}
			}
		})
	}
}

// The settled points of a history never cost a round it had the memory for without them (P19): as a process has less of
// it, a round is decided with all of its history, and then without, as it is with no point settled. A metric's Query
// Group too large for the memory is read in slices, which no store answers; a log's cannot be.
func TestARoundEndsAsItDoesWithNothingSettledHoweverLittleTheMemory(t *testing.T) {
	const series = 600
	for name, edits := range map[string][]func(map[string]any){"a metric's, which can be sliced": {byDevice}, "a log's, which cannot": {countLogs, byDevice}} {
		t.Run(name, func(t *testing.T) {
			run := startManySeries(t, overADay(50, edits...), series, func(fixture *lifecycleFixture, index int, bucket, _ int64) string {
				if index%10 == 0 && bucket > fixture.evaluationAt(historyDay)-3600 {
					return "300"
				}
				return "100"
			})
			for round := int64(2); round <= 30; round++ {
				run.round(round)
				run.settle(round)
			}
			points := func() map[string]int {
				counts := map[string]int{}
				for _, outcome := range historystore.PointOutcomes {
					if count := counterValue(t, run.bundle.dependencies.Recorder, "alarmd_history_store_points_total", map[string]string{"outcome": outcome}); count > 0 {
						counts[outcome] = int(count)
					}
				}
				return counts
			}
			whole, short := 0, 0
			round, nothingSettled := historyDay, func(round int64) (string, []string) {
				run.opened(round, "alarmd-worker-0")
				run.pointsAside(true)
				defer run.pointsAside(false)
				return run.round(round)
			}
			for memory := uint64(24 << 20); ; memory = memory * 2 / 3 {
				run.cfg.PhaseTwo.Coordinator.MaxRetainedBytes = memory
				round += 2
				without, overWithout := nothingSettled(round)
				run.opened(round+1, "alarmd-worker-1")
				with, overWith := run.round(round + 1)
				t.Logf("%5.1f MiB: %s and %d over, points %v; with nothing settled %s", float64(memory)/(1<<20), with, len(overWith), points(), without)
				// At the least its own reads take, whether a round has the memory for them is by how its slices came to be
				// cut: that it had not says nothing of the points, where one with nothing settled has not either.
				for again := 0; again < 8 && with == string(execution.CompletionGapSkipped) && without != with; again++ {
					round += 2
					without, overWithout = nothingSettled(round)
				}
				if without != string(execution.CompletionUnavailable) {
					// Too little for the round's own reads.
					break
				}
				if len(overWithout) != 0 {
					t.Fatalf("round %d is decided with nothing settled: %d over", round, len(overWithout))
				}
				switch {
				case with == string(execution.CompletionFull) && len(overWith) == series/10:
					whole++
				case with == without && len(overWith) == 0:
					short++
				default:
					t.Errorf("round %d in %d bytes ended %s with %d over, want all %d or as with nothing settled, %s with none", round+1, memory, with, len(overWith), series/10, without)
				}
			}
			if whole == 0 || short == 0 {
				t.Fatalf("%d rounds were decided with their history and %d without: the memories do not reach both", whole, short)
			}
		})
	}
}
