// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// What a round judged late says of its series' alerts goes in the no-data end index as its series are written: an
// alert it opened is put, one there moved on and never back, and none removed - the rounds after say which leave. A
// Plan that has entries to take over takes them over with it, from the generation before; from its pieces' sources,
// which it reads only while its own index holds none, it puts nothing until it has.
func TestARoundJudgedLateKeepsItsAlertsInTheEndIndex(t *testing.T) {
	plan := internalCompiledPlanAtSnapshot(t, "311", 1, 60,
		json.RawMessage(`{"enabled":true,"consecutive_windows":2,"missing_data":"evaluate_as_zero"}`), 7)
	due := execution.DuePlan{Identity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "311"},
		CompiledPlan: plan, StateGeneration: "new"}
	const from = execution.EvaluationTime(1_788_000_000)
	split := due
	split.Shard = execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 0, Count: 2, MatcherDigest: "pieces"}
	split.ShardSources = &execution.ShardSourceLevels{Levels: [][]execution.ShardSource{{{QueryGroup: "unsplit"}}}, Since: 1, From: from}
	at := func(series string, last int64) execution.NoDataEndEntry {
		return noDataEndEntryFor(series, "f"+series, last)
	}
	open := func(entry execution.NoDataEndEntry) execution.NoDataEndUpdate {
		return execution.NoDataEndUpdate{Open: true, Judged: true, Entry: entry}
	}
	carried := &noDataEndCarry{from: execution.NoDataEndKey{Plan: due.Identity, StateGeneration: "old"},
		entries: []execution.NoDataEndEntry{at("b", 100), at("c", 100)}}
	for name, test := range map[string]struct {
		due      execution.DuePlan
		held     []execution.NoDataEndEntry
		carry    *noDataEndCarry
		consumed execution.EvaluationTime
		said     []execution.NoDataEndUpdate
		puts     []execution.NoDataEndEntry
		cleared  int
	}{
		"opened late":              {due: due, said: []execution.NoDataEndUpdate{open(at("a", 300))}, puts: []execution.NoDataEndEntry{at("a", 300)}},
		"there, from before":       {due: due, held: []execution.NoDataEndEntry{at("a", 100)}, said: []execution.NoDataEndUpdate{open(at("a", 300))}, puts: []execution.NoDataEndEntry{at("a", 300)}},
		"there, from after":        {due: due, held: []execution.NoDataEndEntry{at("a", 500)}, said: []execution.NoDataEndUpdate{open(at("a", 300))}, puts: []execution.NoDataEndEntry{at("a", 500)}},
		"there and recovered late": {due: due, held: []execution.NoDataEndEntry{at("a", 100)}, said: []execution.NoDataEndUpdate{{Judged: true, Entry: at("a", 300)}}},
		"of a series not written":  {due: due, said: []execution.NoDataEndUpdate{open(at("d", 300))}},
		"with entries to take over": {due: due, held: carried.entries, carry: carried, said: []execution.NoDataEndUpdate{open(at("a", 300)), open(at("b", 300))},
			puts: []execution.NoDataEndEntry{at("a", 300), at("b", 300), at("c", 100)}, cleared: 2},
		"a piece that has its sources' to take over": {due: split, said: []execution.NoDataEndUpdate{open(at("a", 300))}},
		"a piece that has taken over":                {due: split, consumed: from, said: []execution.NoDataEndUpdate{open(at("a", 300))}, puts: []execution.NoDataEndEntry{at("a", 300)}},
		"a piece with entries of its own":            {due: split, held: []execution.NoDataEndEntry{at("b", 100)}, said: []execution.NoDataEndUpdate{open(at("a", 300))}, puts: []execution.NoDataEndEntry{at("a", 300)}},
	} {
		t.Run(name, func(t *testing.T) {
			index, key := &fakeNoDataEndIndex{}, noDataEndKeyOf(test.due, "new")
			coordinator := &SlotExecutionCoordinator{ports: Ports{NoDataEnds: index, Observer: observability.NopObserver{}}}
			stream := &streamedExecution{slotStream: &slotStream{coordinator: coordinator,
				noDataEnds:     map[execution.PlanIdentity]execution.NoDataEndLoaded{test.due.Identity: {Key: key, Entries: test.held}},
				piecesConsumed: &piecesConsumedRead{consumed: map[execution.PlanKey]execution.EvaluationTime{}},
			}}
			if test.consumed != 0 {
				stream.piecesConsumed.consumed[test.due.Key()] = test.consumed
			}
			if test.carry != nil {
				stream.noDataEndCarries = map[execution.PlanIdentity]noDataEndCarry{test.due.Identity: *test.carry}
			}
			var written []execution.StateMutation
			for _, series := range []string{"a", "b"} {
				written = append(written, execution.StateMutation{Identity: execution.StateKeyIdentity{Plan: test.due.Identity,
					StateGeneration: "new", SeriesIdentityDigest: at(series, 0).Series}})
			}
			if err := coordinator.keepSupplementedEnds(context.Background(), execution.SlotExecutionRequest{}, stream, test.due, test.said, written); err != nil {
				t.Fatal(err)
			}
			var puts []execution.NoDataEndEntry
			cleared := 0
			for _, write := range index.writes {
				if write.Key == key && len(write.Deletes) != 0 {
					t.Errorf("removed %v of its own index, want none", write.Deletes)
				}
				if write.Key == key {
					puts = append(puts, write.Puts...)
				} else {
					cleared += len(write.Deletes)
				}
			}
			if !reflect.DeepEqual(puts, test.puts) || cleared != test.cleared {
				t.Errorf("put %+v and cleared %d of the old index, want %+v and %d", puts, cleared, test.puts, test.cleared)
			}
			if len(test.puts) == 0 {
				return
			}
			index.failWrites = "new"
			if err := coordinator.keepSupplementedEnds(context.Background(), execution.SlotExecutionRequest{}, stream, test.due, test.said, written); err == nil {
				t.Error("a write that failed was passed over: with the State written after it, no one would write it again")
			}
		})
	}
}
