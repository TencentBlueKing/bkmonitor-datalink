// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func shardSourcesPlan(sources [][]execution.ShardSource) execution.ActivatedPlan {
	plan := execution.ActivatedPlan{Identity: execution.PlanIdentity{TenantID: "t", BusinessID: "2", StrategyID: "1001"},
		StateGeneration: "g1", StateApplyEpoch: 3, ScheduleRevision: "s1", RequiredFullSlots: 1}
	if sources != nil {
		plan.ShardSources = &execution.ShardSourceLevels{Levels: sources, Since: 2, From: 120}
	}
	return plan
}

// An activation's sources are levels of pieces, each a Query Group and a piece
// or none: at most six levels, none of them empty, each source naming its
// group, and a piece given as no piece when it is none.
func TestAnActivationsShardSourcesAreHeldToTheirShape(t *testing.T) {
	piece := execution.SeriesHashShard(1, 2)
	zero := execution.ShardRef{}
	bad := execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 2, Count: 2, MatcherDigest: piece.MatcherDigest}
	source := execution.ShardSource{QueryGroup: "qg-a", Shard: &piece}
	unsplit := execution.ShardSource{QueryGroup: "qg-b"}
	levels := func(n int) [][]execution.ShardSource {
		out := make([][]execution.ShardSource, n)
		for i := range out {
			out[i] = []execution.ShardSource{source}
		}
		return out
	}
	since := func(epoch execution.StateApplyEpoch) execution.ActivatedPlan {
		plan := shardSourcesPlan([][]execution.ShardSource{{source}})
		plan.ShardSources.Since = epoch
		return plan
	}
	noBoundary := since(2)
	noBoundary.ShardSources.From = 0
	for name, plan := range map[string]execution.ActivatedPlan{"named at no epoch": since(0), "named after the activation": since(4),
		"named at no boundary": noBoundary} {
		if err := execution.ValidateShardSources(plan); err == nil {
			t.Errorf("sources %s validate", name)
		}
	}
	if err := execution.ValidateShardSources(since(3)); err != nil {
		t.Errorf("sources named at the activation's own epoch: %v", err)
	}
	for name, tc := range map[string]struct {
		sources [][]execution.ShardSource
		valid   bool
	}{
		"none":                     {sources: nil, valid: true},
		"a piece and the unsplit":  {sources: [][]execution.ShardSource{{source}, {unsplit}}, valid: true},
		"six levels":               {sources: levels(execution.MaxShardSourceLevels), valid: true},
		"seven levels":             {sources: levels(execution.MaxShardSourceLevels + 1)},
		"an empty level":           {sources: [][]execution.ShardSource{{source}, {}}},
		"no level":                 {sources: [][]execution.ShardSource{}},
		"a source of no group":     {sources: [][]execution.ShardSource{{{Shard: &piece}}}},
		"a zero piece":             {sources: [][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &zero}}}},
		"a piece out of its count": {sources: [][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &bad}}}},
	} {
		t.Run(name, func(t *testing.T) {
			err := execution.ValidateShardSources(shardSourcesPlan(tc.sources))
			if (err == nil) != tc.valid {
				t.Fatalf("sources %+v validate to %v, want valid %t", tc.sources, err, tc.valid)
			}
		})
	}
}

// Two activations that differ in their sources alone are two activations: the
// Worker reads its pieces' state from where they name.
func TestActivationsDifferingInTheirShardSourcesAreNotEqual(t *testing.T) {
	piece, other := execution.SeriesHashShard(0, 2), execution.SeriesHashShard(1, 2)
	one := shardSourcesPlan([][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &piece}}})
	two := shardSourcesPlan([][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &other}}})
	same := shardSourcesPlan([][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &execution.ShardRef{
		Dimension: piece.Dimension, Index: piece.Index, Count: piece.Count, MatcherDigest: piece.MatcherDigest}}}})
	if one.Equal(two) || one.Equal(shardSourcesPlan(nil)) {
		t.Fatalf("activations from pieces %v and %v, and from none, read as equal", piece, other)
	}
	later := shardSourcesPlan([][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &piece}}})
	later.ShardSources.Since = 3
	if one.Equal(later) {
		t.Fatal("activations from one piece named at two epochs read as equal")
	}
	elsewhere := shardSourcesPlan([][]execution.ShardSource{{{QueryGroup: "qg-a", Shard: &piece}}})
	elsewhere.ShardSources.From = 180
	if one.Equal(elsewhere) {
		t.Fatal("activations from one piece named at two boundaries read as equal")
	}
	if !one.Equal(same) {
		t.Fatal("activations from one piece at two addresses read as different")
	}
}

// An activation without sources serializes as it did before them.
func TestAnActivationWithoutShardSourcesSerializesWithoutThem(t *testing.T) {
	encoded, err := json.Marshal(shardSourcesPlan(nil))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "ShardSources") {
		t.Fatalf("an activation without sources serializes as %s", encoded)
	}
}
