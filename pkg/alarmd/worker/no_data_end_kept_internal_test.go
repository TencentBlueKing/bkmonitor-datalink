// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The index is decided by what a Slot keeps of its series' updates as by the
// updates whole: of a Plan whose alerts end on no data and of one whose are
// closed as their series go; with the series' own entry, another's of its
// alert, both or none; the alert judged open, judged not, not judged, or one
// after another by the series' records of the round; in a round that says who is
// absent and one that does not; with room in the index and none.
func TestTheIndexIsDecidedByWhatIsKeptOfTheUpdatesAsByThemWhole(t *testing.T) {
	ended := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "301"},
		CompiledPlan: internalCompiledPlanRecovering(t, "301", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`))}
	entry := func(series, fingerprint string, last int64) execution.NoDataEndEntry {
		of := noDataEndEntryFor(series, fingerprint, last)
		of.Dimensions = map[string]json.RawMessage{"host": json.RawMessage(`"` + series + `"`)}
		of.AttributedBusinessID = "7"
		return of
	}
	own, sibling, gone := entry("a", "fa", staleNow-900), entry("b", "fa", staleNow-staleAfter), entry("c", "fc", staleNow-staleAfter)
	open, closed, unsaid := execution.NoDataEndUpdate{Open: true, Judged: true}, execution.NoDataEndUpdate{Judged: true}, execution.NoDataEndUpdate{}
	decided, cases := map[string]bool{}, 0
	for tracking, due := range map[string]execution.DuePlan{"ended on no data": ended, "closed as gone": staleCloseDue(t)} {
		for _, entries := range [][]execution.NoDataEndEntry{nil, {own}, {sibling, gone}, {own, sibling, gone}} {
			for _, said := range [][]execution.NoDataEndUpdate{{open}, {closed}, {unsaid}, {open, closed}, {closed, open}, {open, unsaid}, {unsaid, closed}} {
				for _, complete := range []bool{true, false} {
					for _, capacity := range []int{1, 10} {
						var updates []execution.NoDataEndUpdate
						for _, series := range [][2]string{{"a", "fa"}, {"d", "fd"}} {
							for index, one := range said {
								one.Entry = entry(series[0], series[1], staleNow-600*int64(len(said)-1-index))
								updates = append(updates, one)
							}
						}
						round := staleRound(nil, []string{"a", "d"}, entries...)
						round.complete = complete
						last := said[len(said)-1]
						judge := fakeOpenAlertJudge{held: map[string]bool{"fa": last.Open, "fc": true, "fd": last.Open}, judged: last.Judged}
						want := decideNoDataEnds(due, round, append([]execution.NoDataEndUpdate(nil), updates...), judge, staleNow, capacity)

						stream := &streamedExecution{slotStream: &slotStream{}}
						stream.noDataEnds = map[execution.PlanIdentity]execution.NoDataEndLoaded{due.Identity: round.loaded}
						stream.noteNoDataEndKeys()
						stream.keepNoDataEnds(execution.EvaluationResult{Plans: []execution.PlanEvaluationResult{{Plan: due.Identity, NoDataEnds: updates}}})
						got := decideNoDataEnds(due, round, updates, judge, staleNow, capacity)
						if !reflect.DeepEqual(got, want) {
							t.Errorf("%s, entries %d, said %+v, complete %t, capacity %d: decided\n%+v\nwant\n%+v", tracking, len(entries), said, complete, capacity, got, want)
						}
						cases++
						for what, some := range map[string]bool{"put": len(want.write.Puts) > 0, "removed": len(want.write.Deletes) > 0, "ended": len(want.ends) > 0, "over": want.overflow > 0} {
							decided[what] = decided[what] || some
						}
					}
				}
			}
		}
	}
	if len(decided) != 4 || !decided["put"] || !decided["removed"] || !decided["ended"] || !decided["over"] {
		t.Fatalf("the %d cases decided %v; want each of them somewhere", cases, decided)
	}
}

// What a Slot holds to its end of a series under its threshold does not grow
// with the series' dimensions, nor is it most of what the series held.
func TestWhatIsKeptOfASeriesWithNoAlertIsNotItsDimensions(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "301"}
	held := func(open bool, dimensions int) uint64 {
		entry := noDataEndEntryFor("a", strings.Repeat("f", 32), staleNow)
		entry.Dimensions = map[string]json.RawMessage{}
		for index := range dimensions {
			entry.Dimensions[fmt.Sprintf("dimension_%02d", index)] = json.RawMessage(`"some value of it"`)
		}
		stream := &streamedExecution{slotStream: &slotStream{}}
		stream.noDataEnds = map[execution.PlanIdentity]execution.NoDataEndLoaded{plan: {}}
		stream.noteNoDataEndKeys()
		result := execution.EvaluationResult{Plans: []execution.PlanEvaluationResult{{Plan: plan,
			NoDataEnds: []execution.NoDataEndUpdate{{Entry: entry, Open: open, Judged: true}}}}}
		stream.keepNoDataEnds(result)
		return retainedObjectBytes(result.Plans[0].NoDataEnds)
	}
	if few, many := held(false, 1), held(false, 20); few != many || few > 160 {
		t.Fatalf("a series with no alert is held in %d bytes with one dimension and %d with twenty; want the same, 160 at most", few, many)
	}
	if few, many := held(true, 1), held(true, 20); many <= few {
		t.Fatalf("a series with its alert open is held in %d bytes with one dimension and %d with twenty; want all of them kept", few, many)
	}
}

// A series merged into a Slot that has read the index leaves in its summary
// the update of an entry the index holds whole, and of one with no alert and
// no entry its alert and its last point alone.
func TestASeriesMergedLeavesTheSummaryWhatTheIndexReadIsDecidedBy(t *testing.T) {
	due, _, _ := carryFixture(t)
	due.CompiledPlan = internalCompiledPlanIdentified(t, "311", 1, 60, json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`), 7,
		&contract.MonitorOutputIdentity{DimensionFields: []string{"host"}})
	due.NoDataCarry = nil
	whole := func(series, fingerprint string) execution.NoDataEndEntry {
		entry := noDataEndEntryFor(series, fingerprint, staleNow)
		entry.Dimensions, entry.AttributedBusinessID = map[string]json.RawMessage{"host": json.RawMessage(`"` + series + `"`)}, "7"
		return entry
	}
	held, fresh := whole("a", "fa"), whole("b", "fb")
	index := &fakeNoDataEndIndex{held: map[execution.NoDataEndKey][]execution.NoDataEndEntry{noDataEndKeyOf(due, due.StateGeneration): {noDataEndEntryFor("a", "fa", 1)}}}
	stream := &streamedExecution{slotStream: &slotStream{header: execution.InternalExecutionHeader{DuePlans: []execution.DuePlan{due}},
		coordinator: &SlotExecutionCoordinator{budget: sideEffectTestBudget(""), ports: Ports{NoDataEnds: index, OpenAlerts: &levelCopy{}}}}}
	defer stream.releaseProvisional()
	if err := stream.loadNoDataEnds(context.Background()); err != nil {
		t.Fatal(err)
	}
	for position, entry := range []execution.NoDataEndEntry{held, fresh} {
		if err := stream.mergeEvaluatedSeries(context.Background(), position, execution.EvaluationResult{Result: observability.ResultSuccess,
			Plans: []execution.PlanEvaluationResult{{Plan: due.Identity, Disposition: execution.PlanDecided,
				NoDataEnds: []execution.NoDataEndUpdate{{Entry: entry, Judged: true}}}}}, 0, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := []execution.NoDataEndUpdate{{Entry: held, Judged: true}, {Entry: execution.NoDataEndEntry{Fingerprint: "fb", LastRealPoint: staleNow}}}
	if got := updatesOf(&stream.summary, due.Identity); !reflect.DeepEqual(got, want) {
		t.Fatalf("the summary keeps\n%+v\nwant\n%+v", got, want)
	}
}
