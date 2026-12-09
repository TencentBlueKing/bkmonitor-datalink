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
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// What a piece has seen of a group since a period never speaks for it: piece 0 judges a period behind, and a piece may
// have run past it (016 B9 section 6.2). A piece saw the group in the period only where its memory last saw it there
// or after and no gap it holds of it covers the period - its candidate entry's, or its returned entry's from the last
// sighting before to the return, from zero for a group new to it. Each piece is read on its own: a gap one piece holds
// does not unsee what another saw. A gap that began after the period names nothing for it. A target no piece's account
// of the period saw, none saw in it.
func TestWhatAPieceSawSinceAPeriodNeverSpeaksForIt(t *testing.T) {
	const period, step, g = int64(1180), int64(60), "host=g"
	back := func(at, since int64) map[string]execution.CrossPieceReturn {
		return map[string]execution.CrossPieceReturn{g: {At: execution.EvaluationTime(at), Since: execution.EvaluationTime(since)}}
	}
	for _, test := range []struct {
		name   string
		reads  []CrossPieceRead
		unseen map[string]bool
		named  bool
		seen   bool
		before int64
		starts []int64
	}{
		{name: "away a period in its one piece, back there after it: its listing gone, its gap kept",
			reads: []CrossPieceRead{{}, {Returned: back(1240, 1120), LastSeen: map[string]int64{g: 1240}}},
			named: true, before: 1120, starts: []int64{1180}},
		{name: "away in one piece, seen in the period by the other",
			reads: []CrossPieceRead{{LastSeen: map[string]int64{g: 1240}}, {Returned: back(1240, 1120), LastSeen: map[string]int64{g: 1240}}},
			named: true, seen: true},
		{name: "moved: listed in one piece, new to the other after the period",
			reads: []CrossPieceRead{
				{Candidates: map[string]int64{g: 1120}, LastSeen: map[string]int64{g: 1120}, FirstAbsent: map[string]int64{g: 1180}},
				{Returned: back(1240, 0), LastSeen: map[string]int64{g: 1240}}},
			named: true, before: 1120, starts: []int64{1180}},
		{name: "seen in the period by a piece that lost it after and saw it again",
			reads: []CrossPieceRead{
				{Candidates: map[string]int64{g: 1120}, LastSeen: map[string]int64{g: 1120}, FirstAbsent: map[string]int64{g: 1180}},
				{Returned: back(1300, 1180), LastSeen: map[string]int64{g: 1300}}},
			named: true, seen: true},
		{name: "seen in the period by its one piece, which lost it after and saw it again: nothing to read by name",
			reads: []CrossPieceRead{{}, {Returned: back(1300, 1240), LastSeen: map[string]int64{g: 1300}}},
			seen:  true},
		{name: "new to its one piece after the period, remembered by none: nothing to read by name",
			reads:  []CrossPieceRead{{}, {Returned: back(1240, 0), LastSeen: map[string]int64{g: 1240}}},
			before: 0},
		{name: "a target no account of the period saw, seen after it",
			reads: []CrossPieceRead{{LastSeen: map[string]int64{g: 1240}}}, unseen: map[string]bool{g: true}},
	} {
		names := CrossPieceNames(period, test.reads)
		if _, named := names[g]; named != test.named {
			t.Errorf("%s: named %t, want %t", test.name, named, test.named)
			continue
		}
		for target := range test.unseen {
			names[target] = 0
		}
		evidence := CrossPieceEvidenceOf(period, step, test.reads, names, test.unseen)
		if seen := evidence.SeenByName[g] >= period; seen != test.seen {
			t.Errorf("%s: seen in the period %t (by name %d), want %t", test.name, seen, evidence.SeenByName[g], test.seen)
			continue
		}
		if test.seen {
			continue
		}
		if evidence.SeenByName[g] != test.before || evidence.Candidates[g] != test.before {
			t.Errorf("%s: last seen before the period %d by name, %d listed; want %d", test.name, evidence.SeenByName[g],
				evidence.Candidates[g], test.before)
		}
		if got := evidence.AbsentByName[g]; !reflect.DeepEqual(got, test.starts) {
			t.Errorf("%s: absence starts %v, want %v", test.name, got, test.starts)
		}
	}
	evidence := CrossPieceEvidenceOf(period, step, []CrossPieceRead{{Returned: map[string]execution.CrossPieceReturn{
		"host=early": {At: 1180, Since: 1000}, "host=late": {At: 1240, Since: 1000}}}}, nil, nil)
	if !reflect.DeepEqual(evidence.Returned, map[string]int64{"host=early": 1180}) {
		t.Fatalf("returns %v; want the one at the period, not the one after it", evidence.Returned)
	}
}
