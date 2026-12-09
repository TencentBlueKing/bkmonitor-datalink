// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// A split's watermark line is a success where the watermark moved, degraded with CROSS_PIECE_STUCK where it stands,
// and says the split and the watermark under their own keys (016 B9 section 6.2, item 4).
func TestASplitsWatermarkLineSaysWhereItStands(t *testing.T) {
	var seen []Observation
	observer := ObserverFunc(func(_ context.Context, observation Observation) { seen = append(seen, observation) })
	moved := CrossPieceWatermarkFacts{TenantID: "system", BusinessID: "2", StrategyID: "7", Generation: "g-1", Pieces: 4, Confirmed: 1_700_000_000}
	stuck := moved
	stuck.StuckSince, stuck.StuckPiece, stuck.StuckReason = 1_700_000_060, 2, "record_missing"
	ObserveCrossPieceWatermark(context.Background(), observer, TraceFields{QueryGroupKey: "qg-1"}, OperationNormal, moved)
	ObserveCrossPieceWatermark(context.Background(), observer, TraceFields{QueryGroupKey: "qg-1"}, OperationNormal, stuck)
	if len(seen) != 2 || seen[0].Stage != StageRealtimeCrossPieceWatermark || seen[0].Result != ResultSuccess ||
		seen[1].Result != ResultDegraded || seen[1].ReasonCode != ReasonCrossPieceStuck || *seen[1].CrossPieceWatermark != stuck {
		t.Fatalf("lines %+v; want a success, then a degraded CROSS_PIECE_STUCK with its facts", seen)
	}
	var output bytes.Buffer
	rendererObserver{output: &output}.Observe(context.Background(), seen[1])
	var event map[string]any
	if err := json.Unmarshal(output.Bytes(), &event); err != nil {
		t.Fatalf("decode: %v; log=%s", err, output.String())
	}
	for key, want := range map[string]any{"cross_piece_strategy_id": "7", "cross_piece_pieces": float64(4),
		"cross_piece_confirmed": float64(1_700_000_000), "cross_piece_stuck_since": float64(1_700_000_060),
		"cross_piece_stuck_piece": float64(2), "cross_piece_stuck_reason": "record_missing"} {
		if event[key] != want {
			t.Fatalf("%s = %#v, want %#v; event=%#v", key, event[key], want, event)
		}
	}
}
