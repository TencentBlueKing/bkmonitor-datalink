// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet_test

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// The ledger keeps each realtime Query Group's last split, its earlier ones replaced, the latest first (016 B9 section
// 11, 3c). Other groups' later splits do not crowd a group's last one out while the groups split fit the bound; past
// it, the group split longest ago goes first.
func TestThePieceSplitLedgerKeepsEachGroupsLastSplitWithinTheBound(t *testing.T) {
	var ledger fleet.RealtimePieceSplitLedger
	if facts := ledger.Facts(); facts != nil {
		t.Fatalf("an empty ledger's facts %+v, want none", facts)
	}
	start := time.Unix(1_700_000_000, 0).UTC()
	ledger.Note([]fleet.RealtimePieceSplitFacts{
		{QueryGroup: "qg-a", From: 1, To: 2, Reason: "observed", At: start},
		{QueryGroup: "qg-b", From: 1, To: 4, Reason: "observed", At: start},
	})
	ledger.Note([]fleet.RealtimePieceSplitFacts{{QueryGroup: "qg-a", From: 2, To: 4, Reason: "n_max_zero", At: start.Add(time.Minute)}})
	want := []fleet.RealtimePieceSplitFacts{
		{QueryGroup: "qg-a", From: 2, To: 4, Reason: "n_max_zero", At: start.Add(time.Minute)},
		{QueryGroup: "qg-b", From: 1, To: 4, Reason: "observed", At: start},
	}
	if facts := ledger.Facts(); !reflect.DeepEqual(facts, want) {
		t.Fatalf("facts %+v, want %+v", facts, want)
	}
	for index := 0; index < fleet.MaxRealtimePieceSplits-2; index++ {
		ledger.Note([]fleet.RealtimePieceSplitFacts{{QueryGroup: fmt.Sprintf("qg-%03d", index), From: 1, To: 2, Reason: "observed",
			At: start.Add(2*time.Minute + time.Duration(index)*time.Second)}})
	}
	kept := func(group string) bool {
		for _, split := range ledger.Facts() {
			if split.QueryGroup == group {
				return true
			}
		}
		return false
	}
	if facts := ledger.Facts(); len(facts) != fleet.MaxRealtimePieceSplits || !kept("qg-b") {
		t.Fatalf("%d groups' splits, qg-b kept %t; want the bound's %d with qg-b among them", len(facts), kept("qg-b"),
			fleet.MaxRealtimePieceSplits)
	}
	ledger.Note([]fleet.RealtimePieceSplitFacts{{QueryGroup: "qg-z", From: 1, To: 2, Reason: "observed", At: start.Add(time.Hour)}})
	if facts := ledger.Facts(); len(facts) != fleet.MaxRealtimePieceSplits || kept("qg-b") || !kept("qg-a") || !kept("qg-z") {
		t.Fatalf("%d groups' splits past the bound, qg-b %t, qg-a %t, qg-z %t; want qg-b, split longest ago, gone alone",
			len(facts), kept("qg-b"), kept("qg-a"), kept("qg-z"))
	}
}
