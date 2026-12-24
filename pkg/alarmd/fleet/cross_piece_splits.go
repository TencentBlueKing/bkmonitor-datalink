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
	"cmp"
	"slices"
	"strconv"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// MaxCrossPieceSplitsKept is the most splits one replica keeps the watermark of; MaxCrossPieceSplits the most the
// deployment's health names across the replicas.
const (
	MaxCrossPieceSplitsKept = 32
	MaxCrossPieceSplits     = 64
)

// CrossPieceSplitFacts is one split's watermark as its piece 0 last wrote it on a replica (016 B9 section 6.2, item 4):
// the watermark line's facts, the object and Slot it was written in, when this replica saw it, and - on the
// deployment's list - the replica.
type CrossPieceSplitFacts struct {
	At             time.Time `json:"at"`
	QueryGroup     string    `json:"query_group"`
	EvaluationTime int64     `json:"evaluation_time"`
	observability.CrossPieceWatermarkFacts
	Replica string `json:"replica,omitempty"`
}

// crossPieceSplitKey names a split: its Plan, generation and pieces.
func crossPieceSplitKey(facts observability.CrossPieceWatermarkFacts) string {
	return facts.TenantID + "/" + facts.BusinessID + "/" + facts.StrategyID + "/" + facts.Generation + "/" + strconv.Itoa(facts.Pieces)
}

// noteCrossPieceWatermark keeps a split's watermark line's facts, its latest; past MaxCrossPieceSplitsKept splits it
// pushes the one written longest ago out, counting it. The caller holds tracker.mu.
func (tracker *Tracker) noteCrossPieceWatermark(queryGroup string, evaluationTime int64, facts *observability.CrossPieceWatermarkFacts) {
	if facts == nil {
		return
	}
	if tracker.crossPieceSplits == nil {
		tracker.crossPieceSplits = make(map[string]CrossPieceSplitFacts)
	}
	key := crossPieceSplitKey(*facts)
	if _, kept := tracker.crossPieceSplits[key]; !kept && len(tracker.crossPieceSplits) >= MaxCrossPieceSplitsKept {
		oldest := ""
		for other, row := range tracker.crossPieceSplits {
			if oldest == "" || cmp.Or(row.At.Compare(tracker.crossPieceSplits[oldest].At), cmp.Compare(other, oldest)) < 0 {
				oldest = other
			}
		}
		delete(tracker.crossPieceSplits, oldest)
		tracker.crossPieceSplitsEvicted++
	}
	tracker.crossPieceSplits[key] = CrossPieceSplitFacts{At: tracker.now(), QueryGroup: queryGroup, EvaluationTime: evaluationTime,
		CrossPieceWatermarkFacts: *facts}
}

// CrossPieceSplits is the splits this replica's pieces 0 wrote the watermark of, each its latest, those standing
// first and then the latest written, and how many it pushed out.
func (tracker *Tracker) CrossPieceSplits() ([]CrossPieceSplitFacts, uint64) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.crossPieceSplits) == 0 {
		return nil, tracker.crossPieceSplitsEvicted
	}
	rows := make([]CrossPieceSplitFacts, 0, len(tracker.crossPieceSplits))
	for _, row := range tracker.crossPieceSplits {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, standingCrossPieceSplitFirst)
	return rows, tracker.crossPieceSplitsEvicted
}

// standingCrossPieceSplitFirst orders splits whose watermark stands first, then the latest written, then by split
// and replica.
func standingCrossPieceSplitFirst(a, b CrossPieceSplitFacts) int {
	standing := func(row CrossPieceSplitFacts) int {
		if row.StuckReason != "" {
			return 0
		}
		return 1
	}
	return cmp.Or(cmp.Compare(standing(a), standing(b)), b.At.Compare(a.At),
		cmp.Compare(crossPieceSplitKey(a.CrossPieceWatermarkFacts), crossPieceSplitKey(b.CrossPieceWatermarkFacts)),
		cmp.Compare(a.Replica, b.Replica))
}

// aggregateCrossPieceSplits names each split once across the replicas, by the watermark written latest - its piece 0
// may have moved from one replica to another, and the one it left keeps its older account - naming the replica,
// those standing first, within MaxCrossPieceSplits. Evicted is what the replicas pushed out and the bound left out.
func aggregateCrossPieceSplits(view *View, snapshots []Snapshot) {
	latest := make(map[string]CrossPieceSplitFacts)
	var evicted uint64
	for _, snapshot := range snapshots {
		evicted += snapshot.CrossPieceSplitsEvicted
		for _, row := range snapshot.CrossPieceSplits {
			row.Replica = snapshot.Replica
			key := crossPieceSplitKey(row.CrossPieceWatermarkFacts)
			if kept, held := latest[key]; !held || row.At.After(kept.At) {
				latest[key] = row
			}
		}
	}
	all := make([]CrossPieceSplitFacts, 0, len(latest))
	for _, row := range latest {
		all = append(all, row)
	}
	slices.SortFunc(all, standingCrossPieceSplitFirst)
	if over := len(all) - MaxCrossPieceSplits; over > 0 {
		evicted += uint64(over)
		all = all[:MaxCrossPieceSplits]
	}
	if len(all) == 0 {
		all = nil
	}
	view.CrossPieceSplits, view.CrossPieceSplitsEvicted = all, evicted
}
