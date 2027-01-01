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
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// startLongPeriodFixture is the lifecycle fixture for a strategy of a long period: its leases outlast the days its
// clock is moved by.
func startLongPeriodFixture(t *testing.T, strategy lifecycleStrategy) *lifecycleFixture {
	return startLifecycleFixtureWith(t, strategy, nil, func(cfg *config.Config) {
		week := config.Duration(7 * 24 * time.Hour)
		cfg.PhaseTwo.Worker.RegistrationTTL = week
		cfg.PhaseTwo.Ownership.ControlLeaderTTL = week
		cfg.PhaseTwo.Ownership.LeaseTTL = week
	})
}

// attemptAfterPasses runs round n after the time since the clock's has gone by, the open alert copy's passes and the
// episode record's running through it as their loops do: a minute apart, or five over a longer wait.
func (fixture *lifecycleFixture) attemptAfterPasses(round int64) {
	fixture.t.Helper()
	at, until := fixture.clock.Load(), (fixture.evaluationAt(round)+fixture.interval)*1000
	step := max(time.Minute.Milliseconds(), min((until-at)/60, (5*time.Minute).Milliseconds()))
	for at += 15_000; at < until; at += step {
		fixture.clock.Store(at)
		fixture.passActiveCopy()
		fixture.activeCopyPort().episodes.Pass(context.Background())
	}
	fixture.mustAttempt(round)
}

// The alert of a strategy evaluated every minute up to every day recovers in the first round under the threshold,
// whichever process opened it: one that took over - a restart, a move to another worker - reads what it left open. Held
// a round to ask the link, the alert of a strategy evaluated once a day would stay open a day. Before that, a period of
// ten minutes held every RECOVERY for good, and one of six those of alerts opened before the process started.
func TestTheAlertOfAStrategyOfALongPeriodRecovers(t *testing.T) {
	for _, period := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 24 * time.Hour} {
		for _, test := range []struct {
			name, worker string
		}{
			{name: "the same process"},
			{name: "the worker restarted", worker: "alarmd-worker-0"},
			{name: "moved to another worker", worker: "alarmd-worker-1"},
		} {
			t.Run(period.String()+" "+test.name, func(t *testing.T) {
				fixture := startLongPeriodFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, interval: int64(period / time.Second)})
				fixture.serve(false, 90, lifecycleHostA)
				fixture.mustAttempt(1)
				opened := fixture.thresholdEventsFor(lifecycleHostA)
				if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
					t.Fatalf("round 1 sent %+v, want one ABNORMAL", opened)
				}
				fixture.publishOpenAlert(opened[0].DedupeMD5)
				if test.worker != "" {
					fixture.replace(test.worker)
				}
				fixture.serve(false, 5, lifecycleHostA)
				for round := int64(2); round <= 5; round++ {
					fixture.attemptAfterPasses(round)
					recovered := recoveriesOf(fixture.thresholdEventsFor(lifecycleHostA))
					if len(recovered) == 0 {
						continue
					}
					if round != 2 || recovered[0].DedupeMD5 != opened[0].DedupeMD5 {
						t.Fatalf("recovered in round %d under %s, want round 2 under the alert's %s", round, recovered[0].DedupeMD5,
							opened[0].DedupeMD5)
					}
					return
				}
				t.Fatalf("not recovered in four rounds under the threshold, want it in the first; held %+v",
					fixture.activeCopyPort().copy.Stats().Held)
			})
		}
	}
}

// The alert opened by a process as it stops - its loops ended, the record not written yet - recovers in the next
// process's first round under the threshold too.
func TestTheAlertOpenedAsAProcessStopsRecoversInTheNextOnesFirstRound(t *testing.T) {
	fixture := startLongPeriodFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, interval: 24 * 3600})
	fixture.serve(false, 90, lifecycleHostA)
	requireSettledView(t, context.Background(), fixture.bundle)
	fixture.bundle.cancelMaintain()
	fixture.mustAttempt(1)
	opened := fixture.thresholdEventsFor(lifecycleHostA)
	if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round 1 sent %+v, want one ABNORMAL", opened)
	}
	fixture.publishOpenAlert(opened[0].DedupeMD5)
	fixture.replace("alarmd-worker-1")
	fixture.serve(false, 5, lifecycleHostA)
	fixture.mustAttempt(2)
	if recovered := recoveriesOf(fixture.thresholdEventsFor(lifecycleHostA)); len(recovered) != 1 || recovered[0].DedupeMD5 != opened[0].DedupeMD5 {
		t.Fatalf("round 2 sent %+v, want the alert's RECOVERY", recovered)
	}
}

// asEvents makes the item a custom event's count, by the same dimensions and under the same thresholds.
func asEvents(item map[string]any) {
	query := item["query_configs"].([]any)[0].(map[string]any)
	query["data_source_label"], query["data_type_label"] = "custom", "event"
	query["result_table_id"], query["custom_event_name"], query["agg_method"] = "host_event", "ProcessRestarted", "COUNT"
	delete(query, "metric_field")
}

// countEvents answers the queries of the item asEvents makes, as Elasticsearch answers a grouped count: host A's group
// where the range asked holds a minute of counts, a count for every minute of it and zero where there was none; no
// group where it holds none. counts is by round: the minute before its evaluation time, which it is the first to read.
func (fixture *lifecycleFixture) countEvents(counts map[int64]int) {
	byMinute := map[int64]int{}
	for round, count := range counts {
		byMinute[fixture.evaluationAt(round)-fixture.interval] = count
	}
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		var asked struct {
			Start string `json:"start_time"`
			End   string `json:"end_time"`
		}
		_ = json.NewDecoder(request.Body).Decode(&asked)
		start, _ := strconv.ParseInt(asked.Start, 10, 64)
		end, _ := strconv.ParseInt(asked.End, 10, 64)
		var values []string
		found := false
		for minute := start; minute < end; minute += fixture.interval {
			count, any := byMinute[minute]
			found = found || any
			values = append(values, fmt.Sprintf("[%d,%d]", minute*1000, count))
		}
		series := ""
		if found {
			series = `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],` +
				`"group_keys":["bk_target_cloud_id","bk_target_ip"],"group_values":["0","` + lifecycleHostA + `"],"values":[` + strings.Join(values, ",") + `]}`
		}
		_, _ = writer.Write([]byte(`{"series":[` + series + `],"status":null,"trace_id":"sparse-events","is_partial":false}`))
		return true
	})
}

// A strategy evaluated every minute whose one series has a point every quarter of an hour: the rounds between read
// nothing, and its alert recovers on the first point under the threshold all the same, whichever process opened it.
// Before, the alert of an event strategy never recovered, as each point found the strategy untracked since the last.
func TestTheAlertOfASparseSeriesRecovers(t *testing.T) {
	// The other process takes over once the first point has left every range asked, so nothing asks for its alert but
	// what this case is about.
	const every, takeover = 15, 9
	for _, test := range []struct {
		name, worker string
		edit         func(map[string]any)
	}{
		{name: "a metric, the same process"},
		{name: "a metric, moved to another worker", worker: "alarmd-worker-1"},
		{name: "events, the same process", edit: asEvents},
		{name: "events, the worker restarted", worker: "alarmd-worker-0", edit: asEvents},
		{name: "events, moved to another worker", worker: "alarmd-worker-1", edit: asEvents},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := startLongPeriodFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, edit: test.edit})
			fixture.serve(false, 90, lifecycleHostA)
			if test.edit != nil {
				fixture.countEvents(map[int64]int{1: 90, 1 + every: 5, 1 + 2*every: 5, 1 + 3*every: 5})
			}
			fixture.mustAttempt(1)
			opened := fixture.thresholdEventsFor(lifecycleHostA)
			if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
				t.Fatalf("round 1 sent %+v, want one ABNORMAL", opened)
			}
			fixture.publishOpenAlert(opened[0].DedupeMD5)
			for round := int64(2); round <= 1+3*every; round++ {
				if test.worker != "" && round == takeover {
					fixture.replace(test.worker)
				}
				fixture.serve(false, 5)
				if (round-1)%every == 0 {
					fixture.serve(false, 5, lifecycleHostA)
				}
				fixture.attemptAfterPasses(round)
				if recovered := recoveriesOf(fixture.thresholdEventsFor(lifecycleHostA)); len(recovered) > 0 {
					if round != 1+every {
						t.Fatalf("recovered in round %d, want %d", round, 1+every)
					}
					return
				}
			}
			t.Fatalf("not recovered in three points under the threshold, want it in round %d; held %+v", 1+every,
				fixture.activeCopyPort().copy.Stats().Held)
		})
	}
}

// The alert of a series gone from a strategy evaluated every hour is closed once absence closes it, though the process
// that judges it did not open the alert: the close asks the link by the same answers as the RECOVERY.
func TestTheAlertOfASeriesGoneFromAStrategyOfALongPeriodIsClosed(t *testing.T) {
	fixture := startLongPeriodFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery", interval: 3600})
	fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
	fixture.mustAttempt(1)
	opened := fixture.thresholdEventsFor(lifecycleHostB)
	if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round 1 sent B %+v, want one ABNORMAL", opened)
	}
	for _, host := range []string{lifecycleHostA, lifecycleHostB} {
		fixture.publishOpenAlert(fixture.thresholdEventsFor(host)[0].DedupeMD5)
	}
	fixture.replace("alarmd-worker-1")
	fixture.serve(false, 90, lifecycleHostA)
	// The absence is max(5 periods, 30 minutes) = five hours of an hourly strategy (checker/close.py:316), and the
	// close a stride late at most, a sixth of it: within the round after the sixth hour.
	for round := int64(2); round <= 9; round++ {
		fixture.attemptAfterPasses(round)
		if closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB)); len(closes) > 0 {
			if gone := closes[0].RecordRef.SourceTime - opened[0].RecordRef.SourceTime; gone < 5*3600 || gone > 7*3600 {
				t.Fatalf("closed %d s after its last point, want within five to seven hours", gone)
			}
			return
		}
	}
	t.Fatal("not closed eight hours after its last point")
}
