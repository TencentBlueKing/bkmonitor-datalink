// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package filterclose

import (
	"context"
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/editclose"
)

// regroupedPlan is the current Plans at version 5 after a compile-side
// change of the grouping the platform revision did not move: grouping by
// every dimension when dynamic (a REAL_TIME item identified by all its
// labels), by another key set otherwise.
func regroupedPlan(dynamic bool) editclose.Plan {
	plan := currentPlan()
	facts := *factsOf("m5")
	if dynamic {
		plan.DynamicDimensions, facts.DimensionDigest = true, ""
	} else {
		facts.DimensionDigest = "d2"
	}
	plan.Facts = &facts
	return plan
}

// An edit closes the current version's alerts raised under a grouping the
// Plans no longer have, alert by alert; it keeps the current version's
// alerts raised under the current facts, those opened without facts, and a
// no-data alert whose no-data grouping did not change.
func TestAnEditClosesTheCurrentVersionsAlertsRaisedUnderAGroupingThePlansNoLongerHave(t *testing.T) {
	for _, dynamic := range []bool{true, false} {
		t.Run(fmt.Sprint("dynamic ", dynamic), func(t *testing.T) {
			h := newHarness(t)
			plan := regroupedPlan(dynamic)
			raisedUnder := factsOf("m5")
			for _, alert := range []*fakeAlert{
				opened("g1", "5", raisedUnder, false, "critical", nil), opened("g2", "5", raisedUnder, false, "warning", nil),
				opened("gn", "5", raisedUnder, true, "warning", nil),
				opened("c1", "5", plan.Facts, false, "critical", nil),
				opened("n1", "5", nil, false, "critical", nil),
			} {
				h.link.add(alert)
			}
			closer := h.closer(t)
			if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
				t.Fatalf("word %s", word)
			}
			for id, want := range map[string]int{"g1": 1, "g2": 1, "gn": 0, "c1": 0, "n1": 0} {
				if got := h.link.alert(id).closes; got != want {
					t.Fatalf("%s closed %d times, want %d (stats %v)", id, got, want, nonZero(closer.Stats()))
				}
			}
			stats := closer.Stats()
			if stats["edit_"+editclose.NoteGroupingDrift] == 0 || stats[OutcomeGroupingDriftCapped] != 0 {
				t.Fatalf("stats %v", nonZero(stats))
			}
			// The current version's alerts raised under the current facts,
			// threshold and no-data, are not even found: no bucket of them
			// is decided as the current revision's.
			if got := stats["edit_"+editclose.OutcomeCurrentRevision]; got != 0 {
				t.Fatalf("%d buckets of the current facts were found (stats %v)", got, nonZero(stats))
			}
		})
	}
}

// More alerts raised under a drifted grouping than a turn may close that
// way: none is closed, the cap is counted, and the next round stops there
// again rather than remembering the walk.
func TestAGroupingDriftOfMoreAlertsThanATurnMayCloseClosesNone(t *testing.T) {
	h := newHarness(t)
	plan := regroupedPlan(true)
	raisedUnder := factsOf("m5")
	for i := 0; i <= maxGroupingDriftClosesPerTurn; i++ {
		h.link.add(opened(fmt.Sprintf("g%d", i), "5", raisedUnder, false, "critical",
			map[string]string{"bk_target_ip": fmt.Sprintf("192.0.2.%d", i+1)}))
	}
	// The workers' record of the version's episodes: without the routing
	// alert by alert, a bucket with a record would be closed whole by its
	// filter, past the cap.
	h.opened(t, "41", "5", nil, fingerprints(0, maxGroupingDriftClosesPerTurn+1)...)
	closer := h.closer(t)
	for round := 1; round <= 2; round++ {
		if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
			t.Fatalf("round %d: word %s", round, word)
		}
		for i := 0; i <= maxGroupingDriftClosesPerTurn; i++ {
			if got := h.link.alert(fmt.Sprintf("g%d", i)).closes; got != 0 {
				t.Fatalf("round %d: g%d closed %d times (stats %v)", round, i, got, nonZero(closer.Stats()))
			}
		}
		if got := closer.Stats()[OutcomeGroupingDriftCapped]; got != uint64(round) {
			t.Fatalf("round %d: capped %d times (stats %v)", round, got, nonZero(closer.Stats()))
		}
	}
}

// Two buckets raised under two drifted groupings share one turn's cap: the
// first, within it, closes; the second, past what is left, closes none.
func TestTwoDriftedBucketsShareOneTurnsCap(t *testing.T) {
	h := newHarness(t)
	plan := regroupedPlan(true)
	first, second := factsOf("m5"), factsOf("m5")
	second.DimensionDigest = "d3"
	half := maxGroupingDriftClosesPerTurn/2 + 1
	for i := 0; i < half; i++ {
		h.link.add(opened(fmt.Sprintf("a%d", i), "5", first, false, "critical", map[string]string{"bk_target_ip": fmt.Sprintf("192.0.2.%d", i+1)}))
		h.link.add(opened(fmt.Sprintf("b%d", i), "5", second, false, "critical", map[string]string{"bk_target_ip": fmt.Sprintf("198.51.100.%d", i+1)}))
	}
	closer := h.closer(t)
	if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
		t.Fatalf("word %s", word)
	}
	closed := map[string]int{}
	for i := 0; i < half; i++ {
		closed["a"] += h.link.alert(fmt.Sprintf("a%d", i)).closes
		closed["b"] += h.link.alert(fmt.Sprintf("b%d", i)).closes
	}
	if !(closed["a"] == half && closed["b"] == 0 || closed["a"] == 0 && closed["b"] == half) {
		t.Fatalf("closed %v of %d each, want one bucket whole and the other none (stats %v)", closed, half, nonZero(closer.Stats()))
	}
	if got := closer.Stats()[OutcomeGroupingDriftCapped]; got != 1 {
		t.Fatalf("capped %d times, want once (stats %v)", got, nonZero(closer.Stats()))
	}
}

// A strategy grouped by every dimension before and after an edit that only
// moved its version (a threshold or a notice changed): the older version's
// alerts, raised per series under the same dynamic grouping, state no
// grouping digest and are kept - the grouping did not change, their series
// are still the Plans'.
func TestAnEditKeepsTheOlderVersionsAlertsOfAnUnchangedDynamicGrouping(t *testing.T) {
	h := newHarness(t)
	plan := regroupedPlan(true)
	raisedUnder := *plan.Facts
	for _, alert := range []*fakeAlert{
		opened("s1", "4", &raisedUnder, false, "critical", map[string]string{"bk_target_ip": "192.0.2.1", "device": "a"}),
		opened("s2", "4", &raisedUnder, false, "warning", map[string]string{"bk_target_ip": "192.0.2.2", "device": "b"}),
	} {
		h.link.add(alert)
	}
	roster(t, h)
	closer := h.closer(t)
	if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
		t.Fatalf("word %s", word)
	}
	for _, id := range []string{"s1", "s2"} {
		if got := h.link.alert(id).closes; got != 0 {
			t.Fatalf("%s closed %d times (stats %v)", id, got, nonZero(closer.Stats()))
		}
	}
	if stats := closer.Stats(); stats["edit_"+editclose.OutcomeDimensionsChanged] != 0 || stats["edit_"+editclose.NoteGroupingDrift] != 0 {
		t.Fatalf("stats %v", nonZero(stats))
	}
}
