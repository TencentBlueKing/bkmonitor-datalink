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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// staleClosesOf is the events among events that close an alert because its series is gone.
func staleClosesOf(events []contract.TriggerEventV1) []contract.TriggerEventV1 {
	var found []contract.TriggerEventV1
	for _, event := range recoveriesOf(events) {
		for _, level := range event.LevelResults {
			if level.DecisionWindow.Recovery.EndedBy == contract.RecoveryEndedBySeriesAbsent {
				found = append(found, event)
				break
			}
		}
	}
	return found
}

// A time series written to recover (status_setter recovery, not -nodata), check_window 1, one-minute periods: two
// hosts over 80 open their alerts on round 1, then host B stops reporting. The platform closes such an alert once
// its dimension has had no check through max(max(T, 5) x period, 30 min) = 30 minutes (checker/close.py:316), and so
// does alarmd (016 B16): its index entry, written while B reported, times the absence from B's last real point, and
// the close goes out a stride (5 minutes, a sixth of the span) late at most - never before the 30 minutes, never
// past 35 and the round it falls in. Between round 2 and 3 the process is replaced: the new owner never sent B's
// ABNORMAL, so its copy cannot say which level the alert is at, and it times the absence by the longest of B's
// levels rather than waiting for a word that never comes. A, still reporting, is not closed.
func TestAnAbsentSeriesAlertIsClosedOnceGoneThroughThePlatformsTolerance(t *testing.T) {
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery"}, nil)
	fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
	fixture.mustAttempt(1)
	openedA, openedB := fixture.thresholdEventsFor(lifecycleHostA), fixture.thresholdEventsFor(lifecycleHostB)
	if len(openedA) != 1 || len(openedB) != 1 || openedB[0].EventKind != contract.TriggerEventAbnormal {
		t.Fatalf("round 1 sent A %+v and B %+v, want one ABNORMAL each", openedA, openedB)
	}
	if keys := fixture.noDataEndKeys(); len(keys) != 1 {
		t.Fatalf("index keys after round 1 = %v, want the Plan's one", keys)
	}
	lastPoint := openedB[0].RecordRef.SourceTime

	fixture.publishOpenAlert(openedA[0].DedupeMD5)
	fixture.publishOpenAlert(openedB[0].DedupeMD5)
	fixture.serve(false, 90, lifecycleHostA)
	fixture.mustAttempt(2)
	fixture.replace("alarmd-worker-1")
	fixture.mustAttempt(3)
	fixture.waitOpenAlertSetRead(3)
	closedAt := int64(0)
	for round := int64(4); round <= 45 && closedAt == 0; round++ {
		// The copy's own loop searches every 10 s of wall time, so a hit
		// stays current across the half hour (activecopy HitLife); the
		// fixture runs that pass on its clock.
		fixture.waitOpenAlertSetRead(round - 1)
		// So does the record of open episodes' gate (openepisodes Gate.Run).
		fixture.activeCopyPort().episodes.Pass(context.Background())
		fixture.mustAttempt(round)
		if closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB)); len(closes) > 0 {
			closedAt = closes[0].RecordRef.SourceTime
		}
	}
	closes := staleClosesOf(fixture.thresholdEventsFor(lifecycleHostB))
	if len(closes) != 1 {
		fixture.observationsMu.Lock()
		outcomes := map[string]int64{}
		for _, observation := range fixture.observations {
			if observation.NoDataEnd != "" {
				outcomes[observation.NoDataEnd] += observation.Counts.Keys
			}
		}
		fixture.observationsMu.Unlock()
		t.Fatalf("B's closes = %+v, want one within 45 rounds; no-data end outcomes %v, B's events %d", closes, outcomes,
			len(fixture.thresholdEventsFor(lifecycleHostB)))
	}
	end := closes[0]
	if !end.RecordRef.Absent || end.DedupeMD5 != openedB[0].DedupeMD5 || len(end.LevelResults) != 1 ||
		end.LevelResults[0].DecisionWindow.Recovery.End != contract.RecoveryEndClose {
		t.Fatalf("B's close = %+v, want an absent RECOVERY of one level, closed, under B's alert", end)
	}
	if gone := closedAt - lastPoint; gone < 1800 || gone > 2100+lifecycleInterval {
		t.Fatalf("B closed %d s after its last point, want within [1800, 2160]", gone)
	}
	if got := recoveriesOf(fixture.thresholdEventsFor(lifecycleHostA)); len(got) != 0 {
		t.Fatalf("A, reporting over the threshold, was ended: %+v", got)
	}
	// The record of open episodes, backfilled once the link's search could see what opened before it, gated the
	// rounds: B's alert among its episodes, its series tracked.
	if stats := fixture.activeCopyPort().episodes.Stats(); stats["backfilled"] == 0 || stats["read_known"] == 0 {
		t.Fatalf("the record of open episodes %v, want it backfilled and read known", stats)
	}
}
