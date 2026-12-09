// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

func watermarkFacts(strategy string, confirmed int64, reason string) observability.CrossPieceWatermarkFacts {
	facts := observability.CrossPieceWatermarkFacts{TenantID: "system", BusinessID: "2", StrategyID: strategy, Generation: "g-1",
		Pieces: 4, Confirmed: confirmed}
	if reason != "" {
		facts.StuckSince, facts.StuckPiece, facts.StuckReason = confirmed+60, 2, reason
	}
	return facts
}

// A replica keeps each split's latest watermark as its piece 0 wrote it, one row a split, those standing first and
// then the latest, with the object and Slot it was written in and when it was seen; past MaxCrossPieceSplitsKept
// splits it pushes the one written longest ago out, and counts it (016 B9 section 6.2, item 4).
func TestAReplicaKeepsEachSplitsLatestWatermark(t *testing.T) {
	base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	at := &clock{at: base}
	tracker := newTracker(t, at)
	if rows, evicted := tracker.CrossPieceSplits(); rows != nil || evicted != 0 {
		t.Fatalf("a replica that wrote no watermark: %+v, %d pushed out", rows, evicted)
	}
	write := func(index int, facts observability.CrossPieceWatermarkFacts) {
		at.at = base.Add(time.Duration(index) * time.Second)
		observability.ObserveCrossPieceWatermark(context.Background(), tracker,
			observability.TraceFields{QueryGroupKey: fmt.Sprintf("qg-%02d", index), EvaluationTime: 1_700_000_060},
			observability.OperationNormal, facts)
	}
	for index := 0; index < MaxCrossPieceSplitsKept+2; index++ {
		write(index, watermarkFacts(fmt.Sprint(100+index), 1_700_000_000, ""))
	}
	// Split 120 stands now: written again, its row is its latest and goes first.
	write(MaxCrossPieceSplitsKept+2, watermarkFacts("120", 1_700_000_000, "record_missing"))
	rows, evicted := tracker.CrossPieceSplits()
	if len(rows) != MaxCrossPieceSplitsKept || evicted != 2 {
		t.Fatalf("kept %d, %d pushed out; want %d kept and the 2 written longest ago out", len(rows), evicted, MaxCrossPieceSplitsKept)
	}
	want := CrossPieceSplitFacts{At: base.Add(time.Duration(MaxCrossPieceSplitsKept+2) * time.Second),
		QueryGroup: fmt.Sprintf("qg-%02d", MaxCrossPieceSplitsKept+2), EvaluationTime: 1_700_000_060,
		CrossPieceWatermarkFacts: watermarkFacts("120", 1_700_000_000, "record_missing")}
	if !reflect.DeepEqual(rows[0], want) || rows[1].StrategyID != fmt.Sprint(100+MaxCrossPieceSplitsKept+1) {
		t.Fatalf("first %+v, then %s; want split 120 standing first, then the latest written", rows[0], rows[1].StrategyID)
	}
	for _, row := range rows {
		if row.StrategyID == "100" || row.StrategyID == "101" {
			t.Fatalf("a split written longest ago is kept: %+v", row)
		}
	}
}

// The deployment's health names each split once, by the watermark written latest across the replicas - its piece 0
// may have moved from one to another - those standing first, each naming its replica, within MaxCrossPieceSplits; the
// public summary leaves them out.
func TestTheDeploymentsHealthNamesEachSplitsLatestWatermark(t *testing.T) {
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	var ids []string
	snapshot := func(replica string, rows []CrossPieceSplitFacts) Snapshot {
		held := replica + "-held"
		ids = append(ids, held)
		return Snapshot{Replica: replica, TakenAt: at, Owned: 1, Determined: 1, OwnedObjects: []string{held}, CrossPieceSplits: rows,
			CrossPieceSplitsEvicted: 1}
	}
	row := func(strategy string, age time.Duration, reason string) CrossPieceSplitFacts {
		return CrossPieceSplitFacts{At: at.Add(-age).Truncate(time.Second), QueryGroup: "qg-" + strategy, EvaluationTime: 1_700_000_060,
			CrossPieceWatermarkFacts: watermarkFacts(strategy, 1_700_000_000, reason)}
	}
	snapshots := []Snapshot{
		snapshot("pod-a", []CrossPieceSplitFacts{row("7", 3*time.Minute, "record_missing"), row("8", 30*time.Second, "")}),
		snapshot("pod-b", []CrossPieceSplitFacts{row("7", time.Minute, ""), row("9", 2*time.Minute, "piece_incomplete")}),
	}
	health := healthFromSummaries(t, snapshots, Expectation{QueryGroups: len(ids), Known: true, IDs: ids}, []string{"pod-a", "pod-b"},
		at, time.Minute)
	encoded, err := json.Marshal(health)
	if err != nil {
		t.Fatal(err)
	}
	var read struct {
		CrossPieceSplits        []CrossPieceSplitFacts `json:"cross_piece_splits"`
		CrossPieceSplitsEvicted uint64                 `json:"cross_piece_splits_evicted"`
	}
	if err := json.Unmarshal(encoded, &read); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, split := range read.CrossPieceSplits {
		got = append(got, split.Replica+"/"+split.StrategyID+"/"+split.StuckReason)
	}
	// 7 is pod-b's now, and moving: pod-a's older account of it standing is not named.
	if want := "pod-b/9/piece_incomplete pod-a/8/ pod-b/7/"; strings.Join(got, " ") != want || read.CrossPieceSplitsEvicted != 2 {
		t.Fatalf("health names %q (%d not named), want %q and 2", strings.Join(got, " "), read.CrossPieceSplitsEvicted, want)
	}
	if public, _ := json.Marshal(PublicHealth(health)); strings.Contains(string(public), "cross_piece") {
		t.Fatalf("the public summary names splits: %s", public)
	}
}
