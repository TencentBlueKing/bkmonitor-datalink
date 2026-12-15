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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The round key carries what decides a group's pieces - their count, and for a group split by salt its topic's
// partitions - and not why a group is or is not split by salt: a reason moving between rounds, the pieces the same,
// builds nothing again. A group not split by salt adds nothing to the key, as before salt was read.
func TestTheRoundKeyCarriesTheSaltPartitionsAndNoReason(t *testing.T) {
	base := execution.QueryGroupIdentity("group-a")
	unknown := realtimePieces{count: map[execution.QueryGroupIdentity]int{base: 4},
		saltHeld: map[execution.QueryGroupIdentity]string{base: SaltHeldUnknown}}
	unreported := realtimePieces{count: map[execution.QueryGroupIdentity]int{base: 4},
		saltHeld: map[execution.QueryGroupIdentity]string{base: SaltHeldPartitionsUnknown}}
	plain := realtimePieces{count: map[execution.QueryGroupIdentity]int{base: 4}}
	if unknown.key() != unreported.key() || unknown.key() != plain.key() || strings.Contains(plain.key(), "salt") {
		t.Fatalf("keys %q, %q and %q: want one key, naming no salt", unknown.key(), unreported.key(), plain.key())
	}
	salted := realtimePieces{count: map[execution.QueryGroupIdentity]int{base: 6},
		salt: map[execution.QueryGroupIdentity]int32{base: 6}}
	if key := salted.key(); !strings.Contains(key, "/salt6") {
		t.Fatalf("a group split by salt over 6 partitions: key %q, want it named", key)
	}
}

// A Query Group whose Plans are pieces of one split by salt names its table in the catalog index, as the salt input
// does; any other names none.
func TestAPieceSplitBySaltNamesItsTableInTheIndex(t *testing.T) {
	facts := execution.QueryPlanFacts{TenantID: "tenant-a", Realtime: &execution.RealtimeInputFacts{ResultTableID: "System.CPU"}}
	salt, hashed := execution.SaltShard(1, 4), execution.SeriesHashShard(1, 4)
	if table := saltTableOfObject(QueryGroupObject{QueryPlan: facts, Plans: []QueryGroupPlanObject{{Shard: &salt}}}); table != "tenant-a|system.cpu" {
		t.Fatalf("a piece split by salt names %q, want tenant-a|system.cpu", table)
	}
	if table := saltTableOfObject(QueryGroupObject{QueryPlan: facts, Plans: []QueryGroupPlanObject{{Shard: &hashed}}}); table != "" {
		t.Fatalf("a piece split by series hash names %q, want none", table)
	}
}

// A round's salt modes name each realtime group of more than one piece, or held out of salt mode, by its identity
// unsplit, in order of it: its table, cluster and topic, its topic's partitions where split by salt, its pieces and why
// a condition holds it. A group of one piece nothing holds is none.
func TestARoundsSaltModesNameEachSplitOrHeldGroup(t *testing.T) {
	facts := func(table string) execution.QueryPlanFacts {
		return execution.QueryPlanFacts{TenantID: "tenant-a", Realtime: &execution.RealtimeInputFacts{ResultTableID: table,
			Cluster: "kafka-inner", Topic: "inner_" + table}}
	}
	pieces := realtimePieces{
		count:    map[execution.QueryGroupIdentity]int{"b": 6, "c": 4},
		salt:     map[execution.QueryGroupIdentity]int32{"b": 6},
		saltHeld: map[execution.QueryGroupIdentity]string{"c": SaltHeldAcksOff, "d": SaltHeldNotSalted},
	}
	got := pieces.saltModesOf(map[execution.QueryGroupIdentity]execution.QueryPlanFacts{"a": facts("cpu"), "b": facts("mem"),
		"c": facts("disk"), "d": facts("net")})
	want := []RealtimeSaltMode{
		{QueryGroup: "b", Table: "tenant-a|mem", Cluster: "kafka-inner", Topic: "inner_mem", Partitions: 6, Pieces: 6},
		{QueryGroup: "c", Table: "tenant-a|disk", Cluster: "kafka-inner", Topic: "inner_disk", Pieces: 4, Reason: SaltHeldAcksOff},
		{QueryGroup: "d", Table: "tenant-a|net", Cluster: "kafka-inner", Topic: "inner_net", Pieces: 1, Reason: SaltHeldNotSalted},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("salt modes %+v, want %+v", got, want)
	}
}

// Every reason splitBySalt gives is a word of RealtimeSaltHeldReasons, and every word of it is one splitBySalt gives:
// the metrics' reason label is a closed set, its series made up front, and a reason outside it would be dropped
// unseen.
func TestEveryReasonASplitBySaltGivesIsOneOfTheClosedSet(t *testing.T) {
	facts := execution.QueryPlanFacts{TenantID: "t", Realtime: &execution.RealtimeInputFacts{ResultTableID: "x"}}
	now := time.Unix(1_800_000_000, 0)
	over := []RealtimeSaltWindow{{Kind: SaltWindowEnable, From: 100, To: 200, Applied: true}}
	table := func(change func(*RealtimeSaltTable)) RealtimeSaltInput {
		read := RealtimeSaltTable{Windows: over, Partitions: 8, SaltedSince: now.Add(-time.Hour)}
		change(&read)
		return RealtimeSaltInput{Known: true, Acks: true, Tables: map[string]RealtimeSaltTable{"t|x": read}}
	}
	same := func(*RealtimeSaltTable) {}
	cases := []struct {
		want    string
		input   RealtimeSaltInput
		current int32
		wanted  int
	}{
		{SaltHeldUnknown, RealtimeSaltInput{}, 0, 4},
		{SaltHeldAcksOff, RealtimeSaltInput{Known: true, Tables: table(same).Tables}, 0, 4},
		{SaltHeldWindowOpen, table(func(read *RealtimeSaltTable) {
			read.Windows = append(read.Windows, RealtimeSaltWindow{Kind: SaltWindowRekey, From: 300})
		}), 0, 4},
		{SaltHeldNotSalted, table(func(read *RealtimeSaltTable) { read.Windows = nil }), 0, 4},
		{SaltHeldUnsalted, table(func(read *RealtimeSaltTable) { read.Unsalted = true }), 0, 4},
		{SaltHeldPartitionsChanged, table(func(read *RealtimeSaltTable) { read.Partitions = 12 }), 8, 4},
		{SaltHeldPartitionsTooFew, table(func(read *RealtimeSaltTable) { read.Partitions = 3 }), 0, 4},
		{SaltHeldVersionShort, func() RealtimeSaltInput {
			input := table(same)
			input.Unaware = []string{"worker-c"}
			return input
		}(), 0, 4},
		{SaltHeldPartitionsUnknown, table(func(read *RealtimeSaltTable) { read.Partitions = 0 }), 0, 4},
		{SaltHeldSaltedShort, table(func(read *RealtimeSaltTable) { read.SaltedSince = now.Add(-time.Minute) }), 0, 4},
	}
	given := map[string]bool{}
	for _, c := range cases {
		if _, _, why := c.input.splitBySalt(facts, now, c.current, c.wanted, c.wanted); why != c.want {
			t.Errorf("a case of %s: why %q", c.want, why)
		}
		given[c.want] = true
	}
	if partitions, pieces, why := table(same).splitBySalt(facts, now, 0, 4, 4); partitions != 8 || pieces != 4 || why != "" {
		t.Fatalf("every condition holding: P %d, %d pieces, why %q; want 8, 4 and none", partitions, pieces, why)
	}
	for _, reason := range RealtimeSaltHeldReasons() {
		if !given[reason] {
			t.Errorf("%s is in the closed set but no case gives it", reason)
		}
		delete(given, reason)
	}
	if len(given) > 0 {
		t.Fatalf("reasons given outside the closed set: %v", given)
	}
}

// A table's rows must have carried a salt for RealtimeSaltedFor since its latest applied switchover ended, not only
// since they first did: across a rekey every row carries a salt, so SaltedSince runs from before it, and a group split
// by salt at once after its to would read the backlog's rows of the old key into other pieces than their series' new
// rows. A group already split by salt is not held by it.
func TestAGroupEntersSaltModeOnlyRealtimeSaltedForAfterItsSwitchoverEnded(t *testing.T) {
	facts := execution.QueryPlanFacts{TenantID: "t", Realtime: &execution.RealtimeInputFacts{ResultTableID: "x"}}
	now := time.Unix(1_800_000_000, 0)
	for _, kind := range []string{SaltWindowRekey, SaltWindowEnable} {
		input := func(to time.Time) RealtimeSaltInput {
			return RealtimeSaltInput{Known: true, Acks: true, Tables: map[string]RealtimeSaltTable{"t|x": {
				Windows:    []RealtimeSaltWindow{{Kind: kind, From: to.Unix() - 60, To: to.Unix(), Applied: true}},
				Partitions: 8, SaltedSince: now.Add(-24 * time.Hour)}}}
		}
		if partitions, _, why := input(now.Add(-time.Minute)).splitBySalt(facts, now, 0, 4, 4); partitions != 0 || why != SaltHeldSaltedShort {
			t.Fatalf("%s over a minute ago, rows salted a day: P %d, why %q; want held salted_short", kind, partitions, why)
		}
		if partitions, pieces, why := input(now.Add(-RealtimeSaltedFor-time.Second)).splitBySalt(facts, now, 0, 4, 4); partitions != 8 ||
			pieces != 4 || why != "" {
			t.Fatalf("%s over past RealtimeSaltedFor: P %d, %d pieces, why %q; want split by salt", kind, partitions, pieces, why)
		}
		if partitions, _, why := input(now.Add(-time.Minute)).splitBySalt(facts, now, 8, 4, 4); partitions != 8 || why != "" {
			t.Fatalf("%s over a minute ago, the group split by salt: P %d, why %q; want it kept", kind, partitions, why)
		}
	}
}
