// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// The fleet's series plan readings are each observed group's Σ beside the bound one Slot of it holds, whatever the
// bound - zero says nothing fits, and is reported as such (016 B9 section 11, 3b).
func TestTheFleetsSeriesPlanReadingsPairWhatEachGroupObservedWithItsBound(t *testing.T) {
	bounds := map[execution.QueryGroupIdentity]uint64{"qg-a": 130_000, "qg-b": 0}
	got := realtimeSeriesPlans(map[execution.QueryGroupIdentity]uint64{"qg-a": 200_000, "qg-b": 12},
		func(group execution.QueryGroupIdentity) uint64 { return bounds[group] })
	want := map[string]fleet.SeriesPlanReading{"qg-a": {Observed: 200_000, Bound: 130_000}, "qg-b": {Observed: 12}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readings %v, want %v", got, want)
	}
}
