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
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/editclose"
)

// excludingPlan is the current Plans at version 5 grouping by every dimension and leaving out the labels a REAL_TIME
// item's series identity does: their events state no grouping digest.
func excludingPlan() editclose.Plan {
	plan := currentPlan()
	facts := *factsOf("m5")
	facts.DimensionDigest = ""
	plan.DimensionFields, plan.DynamicDimensions, plan.Facts = nil, true, &facts
	plan.DynamicDimensionsExclude = []string{"__bk_db__", "__name__", "bk_cmdb_level", "bk_supplier_id", "db", "result_table_id"}
	return plan
}

// The production shape of the orphans: the current version's alerts, raised under the current facts, one per series
// identity - one opened while the series' identity still held __bk_db__ (the aggregation link's label, before the
// Plans left it out), the other under today's projection. An edit finds the first, though its version and facts are
// the current ones, and closes it as raised under another projection; it keeps the second, and a no-data alert of
// the same version.
func TestAnEditClosesTheCurrentVersionsAlertRaisedUnderALabelThePlansNowLeaveOut(t *testing.T) {
	h := newHarness(t)
	plan := excludingPlan()
	for _, alert := range []*fakeAlert{
		opened("orphan", "5", plan.Facts, false, "critical",
			map[string]string{"__bk_db__": "default", "bk_target_ip": "192.0.2.1", "device_name": "cpu0"}),
		opened("today", "5", plan.Facts, false, "critical", map[string]string{"bk_target_ip": "192.0.2.1", "device_name": "cpu0"}),
		opened("no-data", "5", plan.Facts, true, "warning", map[string]string{"__bk_db__": "default", "bk_target_ip": "192.0.2.1"}),
	} {
		h.link.add(alert)
	}
	closer := h.closer(t)
	if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
		t.Fatalf("word %s", word)
	}
	for id, want := range map[string]int{"orphan": 1, "today": 0, "no-data": 0} {
		if got := h.link.alert(id).closes; got != want {
			t.Fatalf("%s closed %d times, want %d (stats %v)", id, got, want, nonZero(closer.Stats()))
		}
	}
	if stats := closer.Stats(); stats["edit_"+editclose.NoteExcludedLabel] == 0 || stats["edit_"+editclose.NoteGroupingDrift] != 0 ||
		stats[OutcomeGroupingDriftCapped] != 0 {
		t.Fatalf("stats %v, want the close counted by its own note, apart from a grouping drift", nonZero(stats))
	}
	// A second turn finds nothing left to close.
	if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
		t.Fatalf("second turn: word %s", word)
	}
	if got := h.link.alert("orphan").closes; got != 1 {
		t.Fatalf("second turn: the orphan closed %d times, want once", got)
	}
}

// Without labels left out the enumeration is byte for byte the filter it was before them: the current version left
// out but for its alerts raised under facts the current Plans no longer carry, the buckets seen left out too. Every
// strategy grouping by a fixed key set, or by every dimension with nothing left out, sends what it sent.
func TestTheEnumerationWithoutLabelsLeftOutIsTheFilterItWasBefore(t *testing.T) {
	seen := []Bucket{{Version: "4", Digest: strings.Repeat("a", 64)}, {Version: "3", NoData: true}}
	for _, digests := range [][]string{nil, {strings.Repeat("b", 64), strings.Repeat("c", 64)}} {
		got, err := enumerationFilter(testScope, "5", digests, nil, seen)
		if err != nil {
			t.Fatal(err)
		}
		var currentVersion any = term(labelVersion, "5")
		if len(digests) > 0 {
			currentVersion = object{"bool": object{"filter": []any{term(labelVersion, "5")},
				"must_not": []any{object{"bool": object{"filter": []any{exists(labelDigest)},
					"must_not": []any{terms(labelDigest, digests)}}}}}}
		}
		mustNot := []any{currentVersion}
		for _, bucket := range seen {
			filter, not := bucket.clauses()
			inner := object{"filter": filter}
			if len(not) > 0 {
				inner["must_not"] = not
			}
			mustNot = append(mustNot, object{"bool": inner})
		}
		want, err := build(testScope, []any{exists(labelVersion)}, mustNot)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.JSON(), want.JSON()) {
			t.Fatalf("digests %v: the enumeration\n%s\nwant the filter it was\n%s", digests, got.JSON(), want.JSON())
		}
	}
}

// The orphans an upgrade leaves are every alert of the strategy at once, one per series - not the one or two alerts a
// drifted grouping digest leaves, which the turn's all-or-nothing drift cap is for. More of them than that cap are all
// closed in one turn, the strategy's alerts of today's projection kept, and nothing is counted capped.
func TestEveryOrphanOfAStrategyIsClosedPastTheGroupingDriftCap(t *testing.T) {
	h := newHarness(t)
	plan := excludingPlan()
	orphans := maxGroupingDriftClosesPerTurn*2 + 5
	for i := 0; i < orphans; i++ {
		h.link.add(opened(fmt.Sprintf("orphan-%d", i), "5", plan.Facts, false, "critical",
			map[string]string{"__bk_db__": "default", "bk_target_ip": fmt.Sprintf("192.0.2.%d", i+1), "device_name": "cpu0"}))
	}
	for i := 0; i < 3; i++ {
		h.link.add(opened(fmt.Sprintf("today-%d", i), "5", plan.Facts, false, "critical",
			map[string]string{"bk_target_ip": fmt.Sprintf("198.51.100.%d", i+1), "device_name": "cpu0"}))
	}
	closer := h.closer(t)
	if word, _ := closer.Edit(context.Background(), EditInput{Scope: testScope, Plan: plan}); word != "" {
		t.Fatalf("word %s", word)
	}
	for i := 0; i < orphans; i++ {
		if got := h.link.alert(fmt.Sprintf("orphan-%d", i)).closes; got != 1 {
			t.Fatalf("orphan-%d closed %d times, want once (stats %v)", i, got, nonZero(closer.Stats()))
		}
	}
	for i := 0; i < 3; i++ {
		if got := h.link.alert(fmt.Sprintf("today-%d", i)).closes; got != 0 {
			t.Fatalf("today-%d closed %d times, want none", i, got)
		}
	}
	if got := closer.Stats()[OutcomeGroupingDriftCapped]; got != 0 {
		t.Fatalf("capped %d times, want none (stats %v)", got, nonZero(closer.Stats()))
	}
}
