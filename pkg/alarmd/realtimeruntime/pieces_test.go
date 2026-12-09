// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// pieceOf is the piece of count the series of a custom report point of metric on labels falls in, as B9 section 4 has
// it: its series identity digest under the group's facts, hashed (execution.SeriesHashPiece).
func pieceOf(t *testing.T, read execution.QueryPlanFacts, metric string, at map[string]string, count int) int {
	t.Helper()
	dimensions, err := realtimeperiod.PointDimensions(read, point(metric, 1, start, at))
	if err != nil {
		t.Fatal(err)
	}
	identity, err := execution.DeriveSeriesIdentity(read, dimensions)
	if err != nil {
		t.Fatal(err)
	}
	return execution.SeriesHashPiece(identity.Encoding.Digest, count)
}

// hostsOf are hosts whose series fall in each piece of count, two a piece.
func hostsOf(t *testing.T, read execution.QueryPlanFacts, count int) map[int][]string {
	t.Helper()
	hosts := map[int][]string{}
	for index := 0; len(hosts) < count || anyShort(hosts, count); index++ {
		host := fmt.Sprintf("h%03d", index)
		piece := pieceOf(t, read, "cpu_usage", labels(host), count)
		if len(hosts[piece]) < 2 {
			hosts[piece] = append(hosts[piece], host)
		}
	}
	return hosts
}

func anyShort(hosts map[int][]string, count int) bool {
	for piece := 0; piece < count; piece++ {
		if len(hosts[piece]) < 2 {
			return true
		}
	}
	return false
}

// A point of a split group is filed in the piece its series falls in - by the series identity digest its record and
// State key carry, so a point naming its host by an alias falls where the host's own does - and in no other piece
// (016 B9 sections 4 and 5).
func TestAPointOfASplitGroupIsFiledInThePieceItsSeriesFallsIn(t *testing.T) {
	r := newRig(t, 0)
	read := facts(t, input("t40"), map[string]string{"hostname": "host"})
	hosts := hostsOf(t, read, 2)
	for index := 0; index < 2; index++ {
		r.cmdb.learn(hosts[index][0], host{})
		r.cmdb.learn(hosts[index][1], host{})
		group := execution.QueryGroupIdentity(fmt.Sprintf("g40-%d", index))
		r.setPiece(group, next, delay, read, execution.SeriesHashShard(index, 2), cpu)
		r.runtime.Held(group, 1)
		r.heldOnce(group)
	}
	r.deliver("t40",
		row("cpu_usage", 10, start+1, labels(hosts[0][0])),
		row("cpu_usage", 20, start+2, labels(hosts[1][0])),
		row("cpu_usage", 30, start+3, map[string]string{"hostname": hosts[1][1]}),
	)
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted", "accepted"}) {
		t.Fatalf("points = %v, want each filed once", got)
	}
	for index, want := range map[int][]string{0: {hosts[0][0]}, 1: {hosts[1][0], hosts[1][1]}} {
		period, taken := r.buckets.Take(execution.QueryGroupIdentity(fmt.Sprintf("g40-%d", index)), start)
		if !taken {
			t.Fatalf("piece %d's period not handed over", index)
		}
		var got []string
		for _, record := range period.Records[planOf("1001")] {
			got = append(got, labelOf(record.Point, "host")+labelOf(record.Point, "hostname"))
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("piece %d holds %v, want %v", index, got, want)
		}
	}
}

// A point whose piece this worker does not hold is counted not_owned, once a split group however many of its pieces
// are held here, before its conditions are judged; a row of a metric the split group does not read is not_referenced
// once a split group; a group beside it that is no piece files its points as before (016 B9 section 5, cell 3).
func TestAPointOfAPieceNotHeldHereIsCountedOnceASplitGroup(t *testing.T) {
	r := newRig(t, 0)
	read := facts(t, input("t41"), nil)
	hosts := hostsOf(t, read, 4)
	for _, piece := range []int{0, 1} {
		group := execution.QueryGroupIdentity(fmt.Sprintf("g41-%d", piece))
		r.setPiece(group, next, delay, read, execution.SeriesHashShard(piece, 4), item{strategyID: "1001", metric: "cpu_usage",
			conditions: [][]contract.RealtimeConditionV2{{{Key: "module", Method: contract.RealtimeConditionEq, Values: []string{"db"}}}}})
		r.runtime.Held(group, 1)
		r.heldOnce(group)
	}
	r.set("g41-whole", next, delay, facts(t, input("t41"), nil), mem)
	r.runtime.Held("g41-whole", 1)
	r.heldOnce("g41-whole")
	r.cmdb.learn(hosts[2][0], host{})
	r.deliver("t41",
		row("cpu_usage", 10, start+1, map[string]string{"host": hosts[2][0], "module": "web"}),
		row("disk_usage", 10, start+2, labels(hosts[2][0])),
		row("mem_usage", 10, start+3, labels(hosts[2][0])),
	)
	want := []string{realtimeruntime.PointNotOwned, realtimeruntime.PointNotReferenced,
		realtimeruntime.PointNotReferenced, realtimeruntime.PointNotReferenced,
		realtimeruntime.PointNotReferenced, "accepted"}
	if got := r.snapshot(&r.points); !reflect.DeepEqual(sorted(got), sorted(want)) {
		t.Fatalf("points = %v, want %v", got, want)
	}
}

var _ = realtimeinput.Point{}

func sorted(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
