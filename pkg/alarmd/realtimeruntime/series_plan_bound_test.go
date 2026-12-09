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
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// A group's buckets are held under the (series, Plan) records its Slot fits, read from SeriesPlanBound as it is held
// (016 B9 section 3): under a bound of one, the second host's series is over_quota; without a bound the group is held
// by its share of bytes alone, which takes both.
func TestAGroupIsHeldUnderTheSeriesPlanBoundItsSlotFits(t *testing.T) {
	for name, test := range map[string]struct {
		bound func(execution.QueryGroupIdentity) uint64
		want  []string
	}{
		"a bound of one": {func(execution.QueryGroupIdentity) uint64 { return 1 }, []string{"accepted", "over_quota"}},
		"no bound":       {nil, []string{"accepted", "accepted"}},
	} {
		r := newRig(t, 0, func(config *realtimeruntime.Config) { config.SeriesPlanBound = test.bound })
		r.cmdb.learn("h1", host{})
		r.cmdb.learn("h2", host{})
		r.set("g1", next, delay, facts(t, input("t1"), nil), cpu)
		r.runtime.Held("g1", 1)
		r.heldOnce("g1")
		r.readerOf("t1").deliver(row("cpu_usage", 10, start+10, labels("h1")), row("cpu_usage", 10, start+15, labels("h2")))
		if got := r.snapshot(&r.points); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: points = %v, want %v", name, got, test.want)
		}
	}
}

// A group held again in place, for another Plan set a Slot froze, is held under the bound read for that Hold: the
// bound of a hundred it was held under first moved to one, so of a cpu point and then a mem point of a new series
// after it, the second is over_quota (016 B9 section 3).
func TestAGroupHeldAgainInPlaceIsHeldUnderTheBoundReadForIt(t *testing.T) {
	var bound atomic.Uint64
	bound.Store(100)
	r := newRig(t, 0, func(config *realtimeruntime.Config) {
		config.SeriesPlanBound = func(execution.QueryGroupIdentity) uint64 { return bound.Load() }
	})
	read := heldOn(t, r, "g51", "t51", cpu)
	r.cmdb.learn("h2", host{})
	bound.Store(1)
	r.set("g51", next, delay, facts(t, input("t51"), nil), cpu, mem)
	contractRef, frozen := r.slotOf("g51")
	r.runtime.SlotFrozen(under(1), "g51", contractRef, frozen)
	testwait.Until(t, "the group held again", func() bool { return r.count(&r.holds, realtimeruntime.HoldHeld) == 2 })
	read.deliver(row("cpu_usage", 10, start+10, labels("h1")), row("mem_usage", 10, start+15, labels("h2")))
	if got, want := r.snapshot(&r.points), []string{"accepted", "over_quota"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points after the group was held again = %v, want %v", got, want)
	}
}

// The bound a group's buckets are held under is read as each series enters a period, not at the Hold alone (016 B9
// section 3): moved from one to two once the group is held, a second host's series is taken in the same period.
func TestAGroupsSeriesPlanBoundIsReadAsSeriesArriveNotAtItsHoldAlone(t *testing.T) {
	var bound atomic.Uint64
	bound.Store(1)
	r := newRig(t, 0, func(config *realtimeruntime.Config) {
		config.SeriesPlanBound = func(execution.QueryGroupIdentity) uint64 { return bound.Load() }
	})
	read := heldOn(t, r, "g52", "t52", cpu)
	r.cmdb.learn("h2", host{})
	read.deliver(row("cpu_usage", 10, start+10, labels("h1")))
	bound.Store(2)
	read.deliver(row("cpu_usage", 10, start+15, labels("h2")))
	if got, want := r.snapshot(&r.points), []string{"accepted", "accepted"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("points = %v, want %v: the second host's series taken under the bound moved to two", got, want)
	}
}
