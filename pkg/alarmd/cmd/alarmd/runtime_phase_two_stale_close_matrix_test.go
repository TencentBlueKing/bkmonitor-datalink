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
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdoutput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// staleCell is one cell of the stale close's scenario matrix (016 B16 section 12): a time series written to recover,
// check_window 1 at one minute - span 1800 s, stride 300 s - whose hosts A and B open their alerts on round 1; from
// round 2 the hosts in reporting report, and at (before) a round each hook changes the world. Run on the production
// wiring - the worker bundle, its Redis, the link's stub - one real round a minute to the last round.
type staleCell struct {
	name      string
	strategy  func(*lifecycleStrategy)
	reporting []string
	hooks     map[int64]func(t *testing.T, fixture *lifecycleFixture)
	// probe answers every source probe from round 2 when set: the source shown alive, or not.
	probe string
	last  int64
	// closed is whether B's alert is closed by the last round, and from/to the window of its close past B's last
	// point; A's is closed when closedA.
	closed   bool
	from, to int64
	closedA  bool
	// fellBack is whether a close went ahead a day past its last point with its source not shown alive.
	fellBack bool
	// restartEvery restarts the process every that many rounds: the fixture's leases live six hours of its clock
	// and are renewed on the wall clock, so a day of rounds takes a new process - and a new lease - every five hours.
	restartEvery int64
}

// The scenario matrix: each cell's close, or none, and its window, against the platform's tolerance (span 1800 s
// here) and the day a source not shown alive is waited for. A close lands in [span, span + stride + a round].
func TestTheStaleCloseScenarioMatrix(t *testing.T) {
	const day = int64(86400)
	reporting := []string{lifecycleHostA}
	for _, cell := range []staleCell{
		{name: "baseline: closed past the tolerance, never before", reporting: reporting, last: 45, closed: true, from: 1800, to: 2160},
		{name: "the process restarts", reporting: reporting, last: 45, closed: true, from: 1800, to: 2160,
			hooks: map[int64]func(*testing.T, *lifecycleFixture){10: func(_ *testing.T, f *lifecycleFixture) { f.replace(f.workerID) }}},
		{name: "another worker takes the Query Group over", reporting: reporting, last: 45, closed: true, from: 1800, to: 2160,
			hooks: map[int64]func(*testing.T, *lifecycleFixture){10: func(_ *testing.T, f *lifecycleFixture) { f.replace("alarmd-worker-9") }}},
		{name: "B reports again inside the span", reporting: reporting, last: 60, closed: false,
			hooks: map[int64]func(*testing.T, *lifecycleFixture){20: func(_ *testing.T, f *lifecycleFixture) {
				f.serve(false, 90, lifecycleHostA, lifecycleHostB)
			}}},
		{name: "the strategy is edited into a new state generation", reporting: reporting, last: 50, closed: true, from: 1800, to: 2160,
			hooks: map[int64]func(*testing.T, *lifecycleFixture){10: func(t *testing.T, f *lifecycleFixture) {
				edited := lifecycleStrategy{revision: 8, noDataOff: true, statusSetter: "recovery", checkWindow: 2}
				f.change(edited, 9)
			}}},
		{name: "alarmd's record of its open episodes is lost", reporting: reporting, last: 45, closed: true, from: 1800, to: 2160,
			hooks: map[int64]func(*testing.T, *lifecycleFixture){10: func(t *testing.T, f *lifecycleFixture) {
				keys, err := f.redis.Keys(context.Background(), "*:openepisodes:v1:*").Result()
				if err != nil || len(keys) == 0 {
					t.Fatalf("the record's keys %v (%v), want the strategy's", keys, err)
				}
				f.redis.Del(context.Background(), keys...)
			}}},
		{name: "every series gone, the source shown alive: a target retired", last: 45, closed: true, from: 1800, to: 2160,
			closedA: true, probe: probeAlive},
		{name: "every series gone, the source not shown alive: a day, restarted every five hours", last: 1460, closed: true,
			from: day, to: day + 120, closedA: true, fellBack: true, restartEvery: 300},
		{name: "a source the probe cannot judge, A reporting: A's report is its life", reporting: reporting, last: 45, closed: true,
			from: 1800, to: 2160, strategy: dataLabelSource},
		{name: "a source the probe cannot judge, every series gone: a day, restarted every five hours", last: 1460, closed: true,
			from: day, to: day + 120, closedA: true, fellBack: true, strategy: dataLabelSource, restartEvery: 300},
	} {
		t.Run(cell.name, func(t *testing.T) { runStaleCell(t, cell) })
	}
}

// dataLabelSource reads a data label - a table name without its database - which the source probe cannot judge
// (sourceliveness ReasonDataLabel).
func dataLabelSource(strategy *lifecycleStrategy) {
	strategy.edit = func(item map[string]any) {
		item["query_configs"].([]any)[0].(map[string]any)["result_table_id"] = "cpu_summary"
	}
}

func runStaleCell(t *testing.T, cell staleCell) {
	strategy := lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery"}
	if cell.strategy != nil {
		cell.strategy(&strategy)
	}
	fixture := startLifecycleFixture(t, strategy, nil)
	fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
	fixture.mustAttempt(1)
	openedA, openedB := fixture.thresholdEventsFor(lifecycleHostA), fixture.thresholdEventsFor(lifecycleHostB)
	if len(openedA) != 1 || len(openedB) != 1 || openedB[0].EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round 1 sent A %+v and B %+v, want one ABNORMAL each", openedA, openedB)
	}
	lastPoint := openedB[0].RecordRef.SourceTime
	fixture.publishOpenAlert(openedA[0].DedupeMD5)
	fixture.publishOpenAlert(openedB[0].DedupeMD5)
	if cell.probe != "" {
		fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
			body, _ := io.ReadAll(request.Body)
			request.Body = io.NopCloser(bytes.NewReader(body))
			if !isSourceProbe(body) {
				return false
			}
			_, _ = writer.Write([]byte(cell.probe))
			return true
		})
		defer fixture.interceptQueries(nil)
	}
	fixture.serve(false, 90, cell.reporting...)
	closedAt := map[string]int64{}
	for round := int64(2); round <= cell.last; round++ {
		if hook := cell.hooks[round]; hook != nil {
			hook(t, fixture)
		}
		if cell.restartEvery > 0 && round%cell.restartEvery == 0 {
			fixture.replace(fixture.workerID)
		}
		// The copy's and the record's loops run every 10 s of wall time; the fixture runs them on its clock.
		fixture.waitOpenAlertSetRead(round - 1)
		fixture.activeCopyPort().episodes.Pass(context.Background())
		fixture.mustAttempt(round)
		for _, host := range []string{lifecycleHostA, lifecycleHostB} {
			if closes := staleClosesOf(fixture.thresholdEventsFor(host)); len(closes) > 0 && closedAt[host] == 0 {
				closedAt[host] = closes[0].RecordRef.SourceTime
			}
		}
		if closedAt[lifecycleHostB] != 0 && (!cell.closedA || closedAt[lifecycleHostA] != 0) {
			break
		}
	}
	closesB := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))
	if !cell.closed {
		if len(closesB) != 0 {
			t.Fatalf("B closed %d s past its last point, want it open", closedAt[lifecycleHostB]-lastPoint)
		}
		return
	}
	if len(closesB) != 1 {
		t.Fatalf("B's closes %+v by round %d, want one; outcomes %v", closesB, cell.last, fixture.noDataEndOutcomes())
	}
	if gone := closedAt[lifecycleHostB] - lastPoint; gone < cell.from || gone > cell.to {
		t.Fatalf("B closed %d s past its last point, want within [%d, %d]", gone, cell.from, cell.to)
	}
	if closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostA)); (len(closes) == 1) != cell.closedA {
		t.Fatalf("A's closes %+v, want closed %t", closes, cell.closedA)
	}
	if fellBack := fixture.noDataEndOutcomes()[observability.NoDataEndSourceFallback] > 0; fellBack != cell.fellBack {
		t.Fatalf("outcomes %v, want a close past the day %t", fixture.noDataEndOutcomes(), cell.fellBack)
	}
	assertStaleCloseWire(t, closesB[0], openedB[0].DedupeMD5)
}

// assertStaleCloseWire is the close as the link output writes it: B's alert, closed at every level, for the series'
// absence, in the words the alert center maps.
func assertStaleCloseWire(t *testing.T, event contract.TriggerEventV1, fingerprint string) {
	t.Helper()
	converter, err := linkdoutput.NewConverter(nil)
	if err != nil {
		t.Fatal(err)
	}
	message, err := converter.Convert(&event)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		AlertID     string `json:"alert_id"`
		Fingerprint string `json:"fingerprint"`
		Evaluations []struct {
			Severity     string `json:"severity"`
			Action       string `json:"action"`
			ActionReason string `json:"action_reason"`
		} `json:"evaluations"`
	}
	if err := json.Unmarshal(message.Payload, &wire); err != nil {
		t.Fatal(err)
	}
	want := "alarmd: strategy " + lifecycleStrategyID + " series absent"
	if len(wire.Evaluations) != 1 || wire.Evaluations[0].Severity != linkdoutput.SeverityAll ||
		wire.Evaluations[0].Action != linkdoutput.ActionClosed || wire.Evaluations[0].ActionReason != want ||
		(wire.Fingerprint != fingerprint && wire.AlertID != fingerprint) {
		t.Fatalf("the close on the wire: %s, want B's alert closed at every level for %q", message.Payload, want)
	}
}

// The matrix's seeded cells (016 B16 section 7): an alert whose index entry the round does not have - open before
// alarmd kept its entry, or its index lost - is seeded from alarmd's record of its open episodes, backfilled from the
// link, and timed from the round that seeds it: closed [span, span + stride] past it, with the alert's dimensions as
// the link holds them; from a new process's first round where one takes it over, which cannot say what the other's last
// rounds saw. A, reporting, is never seeded nor closed.
func TestTheStaleCloseScenarioMatrixSeededCells(t *testing.T) {
	hostDimensions := func(host string) map[string]any {
		return map[string]any{"bk_target_ip": host, "bk_target_cloud_id": "0"}
	}
	for _, cell := range []struct {
		name string
		// before publishes alerts before round 1; at changes the world before a round. B reports on round 1 when
		// reportsFirst.
		before       func(f *lifecycleFixture)
		reportsFirst bool
		at           map[int64]func(t *testing.T, f *lifecycleFixture)
		// from is the round the alert is timed from where that is not the one that seeds it.
		from int64
	}{
		{name: "an alert open before alarmd, its series already gone",
			before: func(f *lifecycleFixture) {
				f.publishOpenAlertOf(strings.Repeat("b0", 16), "7", hostDimensions(lifecycleHostB))
			}},
		{name: "the index is lost", reportsFirst: true,
			at: map[int64]func(*testing.T, *lifecycleFixture){10: func(t *testing.T, f *lifecycleFixture) {
				keys := f.noDataEndKeys()
				if len(keys) == 0 {
					t.Fatal("no index to lose")
				}
				f.redis.Del(context.Background(), keys...)
			}}},
		{name: "another worker takes the seeded alert over: watched absent by it from its first round", from: 20,
			before: func(f *lifecycleFixture) {
				f.publishOpenAlertOf(strings.Repeat("b0", 16), "7", hostDimensions(lifecycleHostB))
			},
			at: map[int64]func(*testing.T, *lifecycleFixture){20: func(_ *testing.T, f *lifecycleFixture) { f.replace("alarmd-worker-9") }}},
	} {
		t.Run(cell.name, func(t *testing.T) {
			fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery"}, nil)
			if cell.before != nil {
				cell.before(fixture)
			}
			first := []string{lifecycleHostA}
			if cell.reportsFirst {
				first = append(first, lifecycleHostB)
			}
			fixture.serve(false, 90, first...)
			fixture.mustAttempt(1)
			openedA := fixture.thresholdEventsFor(lifecycleHostA)
			if len(openedA) != 1 {
				t.Fatalf("round 1 sent A %+v, want one ABNORMAL", openedA)
			}
			fixture.publishOpenAlertOf(openedA[0].DedupeMD5, "7", hostDimensions(lifecycleHostA))
			fingerprintB := strings.Repeat("b0", 16)
			if cell.reportsFirst {
				openedB := fixture.thresholdEventsFor(lifecycleHostB)
				if len(openedB) != 1 {
					t.Fatalf("round 1 sent B %+v, want one ABNORMAL", openedB)
				}
				fingerprintB = openedB[0].DedupeMD5
				fixture.publishOpenAlertOf(fingerprintB, "7", hostDimensions(lifecycleHostB))
			}
			fixture.serve(false, 90, lifecycleHostA)
			seededAt, closedAt := int64(0), int64(0)
			for round := int64(2); round <= 70 && closedAt == 0; round++ {
				if hook := cell.at[round]; hook != nil {
					hook(t, fixture)
				}
				fixture.waitOpenAlertSetRead(round - 1)
				fixture.activeCopyPort().episodes.Pass(context.Background())
				fixture.mustAttempt(round)
				if seededAt == 0 && fixture.noDataEndOutcomes()[observability.NoDataEndSeeded] > 0 {
					seededAt = fixture.evaluationAt(round)
				}
				if closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB)); len(closes) > 0 {
					closedAt = fixture.evaluationAt(round)
				}
			}
			closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))
			if seededAt == 0 || len(closes) != 1 {
				t.Fatalf("seeded at %d, B's closes %+v: want B seeded and closed once; outcomes %v, record %v", seededAt, closes,
					fixture.noDataEndOutcomes(), fixture.activeCopyPort().episodes.Stats())
			}
			timedFrom, within := seededAt, int64(2160)
			if cell.from != 0 {
				// Due, it waits a round for the set to be read again and one for the source's first answer.
				timedFrom, within = fixture.evaluationAt(cell.from), 2220
			}
			if gone := closedAt - timedFrom; gone < 1800 || gone > within {
				t.Fatalf("B closed %d s past the round it is timed from, want within [1800, %d]", gone, within)
			}
			if got := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostA)); len(got) != 0 {
				t.Fatalf("A, reporting, was closed: %+v", got)
			}
			assertStaleCloseWire(t, closes[0], fingerprintB)
		})
	}
}
