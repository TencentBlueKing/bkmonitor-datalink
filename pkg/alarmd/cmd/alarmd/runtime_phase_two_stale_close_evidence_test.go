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
	"slices"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A stale close closes an alert because its series was not seen, so it goes only where the series would have been seen
// (016 B16): these run, on the production wiring, the worlds where not seeing it says nothing.

// staleMinute runs one round as a deployment's minute has it: the copy's search and the record of open episodes'
// pass, then the round.
func (fixture *lifecycleFixture) staleMinute(round int64) {
	fixture.t.Helper()
	fixture.waitOpenAlertSetRead(round - 1)
	fixture.activeCopyPort().episodes.Pass(context.Background())
	fixture.mustAttempt(round)
}

// linkClosed is the link having closed an alert: its search finds it no more, and no round waits to read it open.
func (fixture *lifecycleFixture) linkClosed(fingerprint string) {
	fixture.t.Helper()
	fixture.withdrawOpenAlert(fingerprint)
	fixture.published = slices.DeleteFunc(fixture.published, func(open string) bool { return open == fingerprint })
}

// A strategy of a threshold and no-data detection, B's alerts open through the whole tolerance and past it: the
// no-data one - with B never having reported, and with B's threshold alert open beside it - is not closed for B's
// absence, which is what raised it, nor ended and raised again; the threshold one is closed once, in its window. B
// back, the detection ends its no-data alert itself.
func TestAStaleCloseLeavesTheStrategysNoDataAlertAlone(t *testing.T) {
	for _, reportsFirst := range []bool{false, true} {
		name := map[bool]string{false: "its series never reported", true: "beside its series' threshold alert"}[reportsFirst]
		t.Run(name, func(t *testing.T) {
			fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, continuous: 3, statusSetter: "recovery",
				targets: []string{lifecycleHostA, lifecycleHostB}, dimensions: lifecycleHostPair}, nil)
			dimensions := map[string]any{"bk_target_ip": lifecycleHostB, "bk_target_cloud_id": "0"}
			fixture.serve(false, 90, lifecycleHostA)
			if reportsFirst {
				fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
			}
			fixture.mustAttempt(1)
			threshold, lastPoint, closedAt := "", int64(0), int64(0)
			if reportsFirst {
				opened := fixture.thresholdEventsFor(lifecycleHostB)
				if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
					t.Fatalf("round 1 sent B %+v, want its threshold alert", opened)
				}
				threshold, lastPoint = opened[0].DedupeMD5, opened[0].RecordRef.SourceTime
				fixture.publishOpenAlertOf(threshold, "7", dimensions)
			}
			fixture.serve(false, 90, lifecycleHostA)
			noData := ""
			for round := int64(2); round <= 60; round++ {
				fixture.staleMinute(round)
				if raised := fixture.noDataEventsFor(lifecycleHostB); noData == "" && len(raised) > 0 {
					noData = raised[0].DedupeMD5
					fixture.publishOpenAlertOf(noData, "7", map[string]any{"bk_target_ip": lifecycleHostB, "bk_target_cloud_id": "0",
						contract.NoDataDimensionTag: true})
				}
				if closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB)); closedAt == 0 && len(closes) > 0 {
					closedAt = closes[0].RecordRef.SourceTime
					fixture.linkClosed(threshold)
				}
			}
			if noData == "" || noData == threshold {
				t.Fatalf("B's no-data alert %q beside its threshold's %q: want one of its own raised", noData, threshold)
			}
			for _, event := range fixture.noDataEventsFor(lifecycleHostB) {
				if event.EventKind != contract.TriggerEventAbnormal || event.DedupeMD5 != noData {
					t.Fatalf("B, absent through the tolerance, had its no-data alert sent %s under %s: %+v; outcomes %v", event.EventKind, event.DedupeMD5,
						event.LevelResults, fixture.noDataEndOutcomes())
				}
			}
			closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))
			if !reportsFirst && len(closes) != 0 {
				t.Fatalf("B, with no threshold alert, was closed %+v", closes)
			}
			if gone := closedAt - lastPoint; reportsFirst && (len(closes) != 1 || gone < 1800 || gone > 2160) {
				t.Fatalf("B's threshold alert closed %d times, first %d s past its last point; want once within [1800, 2160]", len(closes), gone)
			}
			fixture.serve(false, 5, lifecycleHostA, lifecycleHostB)
			fixture.staleMinute(61)
			events := fixture.noDataEventsFor(lifecycleHostB)
			if last := events[len(events)-1]; last.EventKind != contract.TriggerEventRecovery || len(staleClosesOf(events)) != 0 {
				t.Fatalf("B back: its no-data alert's last event %s %+v, want the detection's own recovery", last.EventKind, last.LevelResults)
			}
		})
	}
}

// alarmd's record of its open episodes loses B's, whose alert stays open while B reports under the threshold with
// recovery switched off. B missing one period is not B gone: its alert is timed from B's last report whatever the
// record says, and closed only once gone through the tolerance from there.
func TestASeriesTheRecordLostIsTimedFromItsLastReport(t *testing.T) {
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery", disableRecovery: true}, nil)
	fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
	fixture.mustAttempt(1)
	opened := fixture.thresholdEventsFor(lifecycleHostB)
	if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round 1 sent B %+v, want one ABNORMAL", opened)
	}
	fixture.publishOpenAlert(opened[0].DedupeMD5)
	fixture.serve(false, 5, lifecycleHostA, lifecycleHostB)
	const lastReport = 46
	lost, closedAt := int64(0), int64(0)
	for round := int64(2); round <= 90 && closedAt == 0; round++ {
		if round == 6 {
			keys, err := fixture.redis.Keys(context.Background(), "*:openepisodes:v1:*").Result()
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				if !strings.HasSuffix(key, ":backfill") {
					lost += fixture.redis.HDel(context.Background(), key, opened[0].DedupeMD5).Val()
				}
			}
			if lost != 1 {
				t.Fatalf("fixture: %d episodes lost of %v, want B's one", lost, keys)
			}
		}
		if round == lastReport+1 {
			fixture.serve(false, 5, lifecycleHostA)
		}
		fixture.staleMinute(round)
		if len(staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))) > 0 {
			closedAt = round
		}
	}
	if gone := fixture.evaluationAt(closedAt) - fixture.evaluationAt(lastReport); closedAt == 0 || gone < 1800 || gone > 2160 {
		t.Fatalf("B's alert closed on round %d, %d s past its last report on round %d; want within [1800, 2160]; outcomes %v", closedAt, gone,
			lastReport, fixture.noDataEndOutcomes())
	}
	if outcomes := fixture.noDataEndOutcomes(); outcomes[observability.NoDataEndRecordMissing] == 0 ||
		outcomes[observability.NoDataEndStaleClosed] != 1 || outcomes[observability.NoDataEndClosedUnrecorded] != 1 {
		t.Fatalf("outcomes %v, want the record short of B's alert counted, and its close once as one the record did not hold", outcomes)
	}
}

// An index behind its series - its writes lost while B reported on - does not close B's alert once B misses a period:
// B's own State, asked before the close, says when it last reported. B gone for good is closed from there.
func TestAnIndexBehindItsSeriesDoesNotCloseItsAlert(t *testing.T) {
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery"}, nil)
	fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
	fixture.mustAttempt(1)
	opened := fixture.thresholdEventsFor(lifecycleHostB)
	keys := fixture.noDataEndKeys()
	if len(opened) != 1 || len(keys) != 1 {
		t.Fatalf("round 1 sent B %+v and wrote %v, want its alert and the one index", opened, keys)
	}
	fixture.publishOpenAlert(opened[0].DedupeMD5)
	behind, err := fixture.redis.Dump(context.Background(), keys[0]).Result()
	if err != nil {
		t.Fatal(err)
	}
	const lastReport = 40
	closedAt := int64(0)
	for round := int64(2); round <= 90 && closedAt == 0; round++ {
		if round == lastReport+1 {
			if err := fixture.redis.RestoreReplace(context.Background(), keys[0], 0, behind).Err(); err != nil {
				t.Fatal(err)
			}
			fixture.serve(false, 90, lifecycleHostA)
		}
		fixture.staleMinute(round)
		if len(staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))) > 0 {
			closedAt = round
		}
	}
	if outcomes := fixture.noDataEndOutcomes(); outcomes[observability.NoDataEndSeenSince] != 1 ||
		outcomes[observability.NoDataEndStaleClosed] != 1 || outcomes[observability.NoDataEndClosedUnrecorded] != 0 {
		t.Fatalf("outcomes %v, want B's entry found behind its State once and set right, and its close, which the record held, "+
			"counted as no other", outcomes)
	}
	if gone := fixture.evaluationAt(closedAt) - fixture.evaluationAt(lastReport); closedAt == 0 || gone < 1800 || gone > 2160 {
		t.Fatalf("B's alert closed on round %d, %d s past its last report on round %d; want within [1800, 2160]", closedAt, gone, lastReport)
	}
}

// An alert open before alarmd whose series is gone is seeded once and closed once: the close leaves alarmd's record of
// its open episodes with it, whether or not this process ever opened the alert, so it is not seeded again.
func TestAClosedAlertIsNotSeededAgain(t *testing.T) {
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery"}, nil)
	fingerprint := strings.Repeat("b0", 16)
	fixture.publishOpenAlertOf(fingerprint, "7", map[string]any{"bk_target_ip": lifecycleHostB, "bk_target_cloud_id": "0"})
	fixture.serve(false, 5, lifecycleHostA)
	fixture.mustAttempt(1)
	closed := false
	for round := int64(2); round <= 100; round++ {
		if closed {
			fixture.passActiveCopy()
		}
		fixture.staleMinute(round)
		if !closed && len(staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))) > 0 {
			closed = true
			fixture.linkClosed(fingerprint)
		}
	}
	if got := len(staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))); got != 1 {
		t.Errorf("closed %d times, want once", got)
	}
	if got := fixture.noDataEndOutcomes()[observability.NoDataEndSeeded]; got != 1 {
		t.Errorf("seeded %d times, want once", got)
	}
}
