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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// What every group observed is each group's that handed over a period, keyed by group; one held that handed over
// none is not among them (016 B9 section 11, 3b).
func TestWhatEveryGroupObservedLeavesOutAGroupThatHandedOverNoPeriod(t *testing.T) {
	cpu := heldPlan(t, "7", "cpu_usage")
	buckets := boundBuckets(t, 10, cpu)
	add(t, buckets, cpu.Identity, at("a", 10, periodStart, 1))
	take(t, buckets, periodStart)
	if err := buckets.Hold("never-taken", nil, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got, want := buckets.SeriesPlansObservedByGroup(), map[execution.QueryGroupIdentity]uint64{group: 1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("observed by group %v, want %v", got, want)
	}
}
