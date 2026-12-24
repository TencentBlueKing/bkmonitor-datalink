// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A round's split of a group is the pieces it publishes (016 B9 section 11, 3c): none where a group split by salt keeps
// its pieces while a soft condition fails, whatever its readings call for, and the pieces its salt takes where those
// are more than its readings call for. A group sent back by series hash is split into the pieces called for.
func TestARoundsSplitOfAGroupSplitBySaltIsThePiecesItPublishes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	// published is a group split by salt into pieces over partitions, its pieces' readings calling for eight.
	published := func(pieces int, partitions int32) (*PublishedSnapshot, map[execution.QueryGroupIdentity]SeriesPlanReading) {
		snapshot := &PublishedSnapshot{}
		readings := map[execution.QueryGroupIdentity]SeriesPlanReading{}
		for index := 0; index < pieces; index++ {
			shard, identity := execution.SaltShard(index, pieces), execution.QueryGroupIdentity(fmt.Sprintf("piece-%d", index))
			snapshot.QueryGroups = append(snapshot.QueryGroups, QueryGroup{Identity: identity, QueryPlan: execution.QueryPlanFacts{
				TenantID: "t", Shard: &shard, Realtime: &execution.RealtimeInputFacts{ResultTableID: "x", Partitions: partitions}}})
			readings[identity] = SeriesPlanReading{Observed: uint64(600_000 / pieces), Bound: 100_000}
		}
		return snapshot, readings
	}
	allows := func(partitions int32) RealtimeSaltInput {
		return RealtimeSaltInput{Known: true, Acks: true, Tables: map[string]RealtimeSaltTable{"t|x": {
			Windows:    []RealtimeSaltWindow{{Kind: SaltWindowEnable, From: now.Unix() - 3700, To: now.Unix() - 3600, Applied: true}},
			Partitions: partitions, SaltedSince: now.Add(-time.Hour)}}}
	}
	unaware := func(partitions int32) RealtimeSaltInput {
		salt := allows(partitions)
		salt.Unaware = []string{"worker-b"}
		return salt
	}
	for _, c := range []struct {
		name       string
		pieces     int
		partitions int32
		salt       RealtimeSaltInput
		// count and partitions are what the round publishes; split, From to To, what it says it split, none where zero.
		count    int
		salted   int32
		from, to int
	}{
		{name: "P 6, its six pieces kept, the switchovers not read", pieces: 6, partitions: 6,
			salt: RealtimeSaltInput{Tables: allows(6).Tables}, count: 6, salted: 6},
		{name: "P 12, its four pieces kept, a worker not declaring it", pieces: 4, partitions: 12, salt: unaware(12),
			count: 4, salted: 12},
		{name: "P 12, twelve by salt for the eight called for", pieces: 4, partitions: 12, salt: allows(12),
			count: 12, salted: 12, from: 4, to: 12},
		{name: "P 6, eight by series hash, too few partitions", pieces: 6, partitions: 6, salt: unaware(6),
			count: 8, from: 6, to: 8},
	} {
		snapshot, readings := published(c.pieces, c.partitions)
		input := RealtimeInput{SeriesPlans: readings, Pieces: PieceSplitAdmission{Known: true, Ready: 2}, Salt: c.salt, Now: now}
		decided, err := input.piecesOf(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		base, err := unsplitQueryGroupIdentity(snapshot.QueryGroups[0].QueryPlan)
		if err != nil {
			t.Fatal(err)
		}
		if decided.count[base] != c.count || decided.salt[base] != c.salted {
			t.Errorf("%s: %d pieces, partitions %d; want %d and %d", c.name, decided.count[base], decided.salt[base], c.count,
				c.salted)
		}
		var want map[execution.QueryGroupIdentity]RealtimePieceSplit
		if c.to > 0 {
			want = map[execution.QueryGroupIdentity]RealtimePieceSplit{base: {QueryGroup: base, From: c.from, To: c.to,
				Reason: RealtimePieceSplitObserved}}
		}
		if got := decided.splits; len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
			t.Errorf("%s: splits %+v; want %+v", c.name, got, want)
		}
	}
}
