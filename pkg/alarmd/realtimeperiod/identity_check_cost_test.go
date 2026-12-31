// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// costShape is n series of one side: flat hosts, or pods each with three containers (nested), zone added on the VM
// side - the case the comparison is there to catch, no series alike.
func costShape(n int, nested, vm bool) []realtimeinput.Point {
	out := make([]realtimeinput.Point, 0, n)
	for i := 0; len(out) < n; i++ {
		var sets []string
		if nested {
			pod := "pod=p" + strconv.Itoa(i)
			sets = []string{pod, pod + ",container=c1", pod + ",container=c2", pod + ",container=c3"}
		} else {
			sets = []string{"host=h" + strconv.Itoa(i)}
		}
		for _, one := range sets {
			if len(out) == n {
				break
			}
			if vm {
				one += ",zone=z1"
			}
			out = append(out, series(one))
		}
	}
	return out
}

// The comparison's cost (016 B14 section 6, J6) on a piece of ten thousand series where no series is alike,
// timed against one of a thousand - bounded means near linear, well under a second.
func TestTheComparisonsCostIsBoundedAtTenThousandSeries(t *testing.T) {
	facts := perLabelSetFacts(t)
	for _, nested := range []bool{false, true} {
		took := map[int]time.Duration{}
		var last realtimeperiod.IdentityCheck
		for _, n := range []int{1000, 10000} {
			stream, vm := costShape(n, nested, false), costShape(n, nested, true)
			// The quickest of five: what the comparison costs, not what else
			// the host ran while one of them did.
			for range 5 { // fixed-wait: five runs of the comparison, nothing waited for
				start := time.Now()
				last = realtimeperiod.CompareIdentities(facts, stream, vm)
				if run := time.Since(start); took[n] == 0 || run < took[n] {
					took[n] = run
				}
			}
		}
		ratio := float64(took[10000]) / float64(took[1000])
		t.Logf("nested %v: 1k %v, 10k %v, ratio %.1f, result %s %v", nested, took[1000], took[10000], ratio, last.Result, last.Names)
		if took[10000] > time.Second || ratio > 30 {
			t.Errorf("nested %v: 10k series took %v (%.1f times 1k), want bounded: well under a second, near linear",
				nested, took[10000], ratio)
		}
	}
}
