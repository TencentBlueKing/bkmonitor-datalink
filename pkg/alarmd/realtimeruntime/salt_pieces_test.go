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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// saltedRow is row, written by the ingestion with salt.
func saltedRow(metric string, value float64, at int64, labels map[string]string, salt int64) realtimeinput.Row {
	out := row(metric, value, at, labels)
	out.Salt = &salt
	return out
}

// A point of a group split by salt is filed in the piece its row's salt falls in - the salt modulo the count, whether
// the count divides the 128 salts or not - and in no other, whatever its series' hash (016 section 4).
func TestAPointOfASaltSplitGroupIsFiledInThePieceItsSaltFallsIn(t *testing.T) {
	for _, count := range []int{4, 3} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			r := newRig(t, 0)
			topic := fmt.Sprintf("t60-%d", count)
			read := facts(t, input(topic), nil)
			salts := []int64{0, 5, 10, 127}
			for index := 0; index < count; index++ {
				group := execution.QueryGroupIdentity(fmt.Sprintf("g60-%d-%d", count, index))
				r.setPiece(group, next, delay, read, execution.SaltShard(index, count), cpu)
				r.runtime.Held(group, 1)
				r.heldOnce(group)
			}
			var rows []realtimeinput.Row
			want := map[int][]string{}
			for _, salt := range salts {
				name := fmt.Sprintf("h-salt-%d", salt)
				r.cmdb.learn(name, host{})
				rows = append(rows, saltedRow("cpu_usage", 10, start+1, labels(name), salt))
				want[int(salt)%count] = append(want[int(salt)%count], name)
			}
			r.deliver(topic, rows...)
			if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted", "accepted", "accepted", "accepted"}) {
				t.Fatalf("points = %v, want each filed once", got)
			}
			for index := 0; index < count; index++ {
				period, taken := r.buckets.Take(execution.QueryGroupIdentity(fmt.Sprintf("g60-%d-%d", count, index)), start)
				if !taken && len(want[index]) > 0 {
					t.Fatalf("piece %d's period not handed over", index)
				}
				var got []string
				for _, record := range period.Records[planOf("1001")] {
					got = append(got, labelOf(record.Point, "host"))
				}
				sort.Strings(got)
				sort.Strings(want[index])
				if len(got) != len(want[index]) || len(got) > 0 && !reflect.DeepEqual(got, want[index]) {
					t.Fatalf("piece %d of %d holds %v, want %v", index, count, got, want[index])
				}
			}
		})
	}
}

// A point of a group split by salt that has no salt, or one outside 0 to 127, is counted salt_invalid, once the split
// group, and filed in no piece; one whose piece is held elsewhere is not_owned, as a series hash split's is (016
// section 4).
func TestAPointOfASaltSplitGroupWithoutAValidSaltIsSaltInvalid(t *testing.T) {
	r := newRig(t, 0)
	read := facts(t, input("t61"), nil)
	for _, piece := range []int{0, 1} {
		group := execution.QueryGroupIdentity(fmt.Sprintf("g61-%d", piece))
		r.setPiece(group, next, delay, read, execution.SaltShard(piece, 4), cpu)
		r.runtime.Held(group, 1)
		r.heldOnce(group)
	}
	r.cmdb.learn("h61", host{})
	r.deliver("t61",
		row("cpu_usage", 10, start+1, labels("h61")),
		saltedRow("cpu_usage", 10, start+2, labels("h61"), -1),
		saltedRow("cpu_usage", 10, start+3, labels("h61"), 128),
		saltedRow("cpu_usage", 10, start+4, labels("h61"), 6),
		saltedRow("cpu_usage", 10, start+5, labels("h61"), 5),
	)
	want := []string{realtimeruntime.PointSaltInvalid, realtimeruntime.PointSaltInvalid, realtimeruntime.PointSaltInvalid,
		realtimeruntime.PointNotOwned, "accepted"}
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want %v", got, want)
	}
	if outcomes := realtimeruntime.PointOutcomes(); !containsOutcome(outcomes, realtimeruntime.PointSaltInvalid) {
		t.Fatalf("point outcomes %v, want salt_invalid among them", outcomes)
	}
}

func containsOutcome(outcomes []string, want string) bool {
	for _, outcome := range outcomes {
		if outcome == want {
			return true
		}
	}
	return false
}

// The runtime says, of each topic it reads, the rows of a metric a group reads its shared reader handed over with a
// salt and without, and the partitions the reader lists: what a worker reports for the Leader to split a group by salt
// on (016 section 4). A row of a metric no group reads says nothing of the groups' salt.
func TestTheRuntimeSaysTheRowsOfEachTopicItReadWithASaltAndWithout(t *testing.T) {
	r := newRig(t, 0)
	r.set("g62", next, delay, facts(t, input("t62"), nil), cpu)
	r.runtime.Held("g62", 1)
	r.heldOnce("g62")
	read := r.mustReader("t62")
	read.mu.Lock()
	read.listed = 8
	read.mu.Unlock()
	r.cmdb.learn("h62", host{})
	r.deliver("t62",
		saltedRow("cpu_usage", 10, start+1, labels("h62"), 3),
		saltedRow("cpu_usage", 10, start+2, labels("h62"), 4),
		row("cpu_usage", 10, start+3, labels("h62")),
		saltedRow("disk_usage", 10, start+4, labels("h62"), 5))
	want := []realtimeruntime.TopicSalt{{Cluster: "inner", Topic: "t62", Partitions: 8, Salted: 2, Unsalted: 1}}
	if got := r.runtime.SaltReadings(); !reflect.DeepEqual(got, want) {
		t.Fatalf("salt readings %+v, want %+v: the rows of the metric a group reads counted, the other's not", got, want)
	}
}
