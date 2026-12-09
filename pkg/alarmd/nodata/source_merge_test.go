// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package nodata

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The header a piece takes from its sources (016 B9 6.1, item 3): the latest PresentAsOf; a source exhausted and one
// empty from the start make a roster exhausted at the first's time, never one that held nothing.
func TestAPieceTakesItsSourcesHeadersAsOneRosterWould(t *testing.T) {
	exhausted := execution.NoDataMemorySnapshot{Status: execution.NoDataMemoryFound, PresentAsOf: 1000, TrackingExhaustedAt: 1060}
	empty := execution.NoDataMemorySnapshot{Status: execution.NoDataMemoryFound, PresentAsOf: 1120}
	got := MergeSourceHeaders([]execution.NoDataMemorySnapshot{exhausted, empty})
	if got.PresentAsOf != 1120 || got.TrackingExhaustedAt != 1060 {
		t.Fatalf("merged %+v; want present as of 1120, exhausted at 1060", got)
	}
	later := exhausted
	later.TrackingExhaustedAt = 1180
	if got := MergeSourceHeaders([]execution.NoDataMemorySnapshot{exhausted, later}); got.TrackingExhaustedAt != 1180 {
		t.Fatalf("two exhausted: at %d, want the later 1180", got.TrackingExhaustedAt)
	}
	if got := MergeSourceHeaders([]execution.NoDataMemorySnapshot{empty, empty}); got.TrackingExhaustedAt != 0 {
		t.Fatalf("neither exhausted: %+v; want not exhausted", got)
	}
}

// A group several sources hold is the entry last seen latest, the present one of entries seen as late; absent in
// every source, it starts where piece 0 took it over, or - not taken over - at the latest any source listed it, that
// source's suppression with it (016 B9 6.1, item 3).
func TestAGroupSeveralSourcesHoldIsTheOneLastSeenLatest(t *testing.T) {
	for name, test := range map[string]struct {
		entries []execution.NoDataGroupMemory
		judged  *execution.CrossPieceJudgedGroup
		want    execution.NoDataGroupMemory
	}{
		"seen later elsewhere": {entries: []execution.NoDataGroupMemory{{GroupKey: "g", LastSeen: 940, FirstAbsent: 1000},
			{GroupKey: "g", LastSeen: 1060}}, want: execution.NoDataGroupMemory{GroupKey: "g", LastSeen: 1060}},
		"seen as late, one absent": {entries: []execution.NoDataGroupMemory{{GroupKey: "g", LastSeen: 1000, FirstAbsent: 1060},
			{GroupKey: "g", LastSeen: 1000}}, want: execution.NoDataGroupMemory{GroupKey: "g", LastSeen: 1000}},
		"absent everywhere, taken over": {entries: []execution.NoDataGroupMemory{{GroupKey: "g", LastSeen: 880, FirstAbsent: 940},
			{GroupKey: "g", LastSeen: 940, FirstAbsent: 1000}}, judged: &execution.CrossPieceJudgedGroup{FirstAbsent: 1000, LastSeen: 940, SuppressedAt: 1240},
			want: execution.NoDataGroupMemory{GroupKey: "g", LastSeen: 940, FirstAbsent: 1000, SuppressedAt: 1240}},
		"absent everywhere, not taken over": {entries: []execution.NoDataGroupMemory{{GroupKey: "g", LastSeen: 940, FirstAbsent: 1000},
			{GroupKey: "g", LastSeen: 880, FirstAbsent: 1060, SuppressedAt: 1300}},
			want: execution.NoDataGroupMemory{GroupKey: "g", LastSeen: 940, FirstAbsent: 1060, SuppressedAt: 1300}},
		"one source": {entries: []execution.NoDataGroupMemory{{GroupKey: "g", LastSeen: 880, FirstAbsent: 940}},
			want: execution.NoDataGroupMemory{GroupKey: "g", LastSeen: 880, FirstAbsent: 940}},
	} {
		if got := MergeSourceGroup(test.entries, test.judged); got != test.want {
			t.Errorf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}
