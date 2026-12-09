// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import "context"

// StageRealtimeCrossPieceWatermark names piece 0's account of its split after its round (016 B9 section 6.2, item 4):
// the watermark it confirmed, and since when, at which piece and why it stands. The replica's fleet snapshot keeps
// each split's latest (fleet CrossPieceSplitFacts), for one read of the deployment to say where a split is held.
const StageRealtimeCrossPieceWatermark = "realtime_cross_piece_watermark"

// ReasonCrossPieceStuck is a watermark line's reason where the watermark stands; why is in its facts.
const ReasonCrossPieceStuck ReasonCode = "CROSS_PIECE_STUCK"

// CrossPieceReasons is the closed list of the reasons a split's watermark line names.
var CrossPieceReasons = []ReasonCode{ReasonCrossPieceStuck}

// CrossPieceWatermarkFacts is one split's watermark as its piece 0 wrote it: the Plan, its generation and how many
// pieces it is split into; the period confirmed, the period it stood since, the piece it stood at and why
// (nodata.CrossPieceStuckReasons). Not standing: no reason, and since and piece say nothing.
type CrossPieceWatermarkFacts struct {
	TenantID    string `json:"tenant_id"`
	BusinessID  string `json:"business_id"`
	StrategyID  string `json:"strategy_id"`
	Generation  string `json:"generation"`
	Pieces      int    `json:"pieces"`
	Confirmed   int64  `json:"confirmed,omitempty"`
	StuckSince  int64  `json:"stuck_since,omitempty"`
	StuckPiece  int    `json:"stuck_piece"`
	StuckReason string `json:"stuck_reason,omitempty"`
}

// ObserveCrossPieceWatermark writes one split's watermark line: a success where it moved, degraded where it stands.
func ObserveCrossPieceWatermark(ctx context.Context, observer Observer, trace TraceFields, operation Operation,
	facts CrossPieceWatermarkFacts,
) {
	if observer == nil {
		return
	}
	result, reason := Result(ResultSuccess), ReasonCode(ReasonNone)
	if facts.StuckReason != "" {
		result, reason = ResultDegraded, ReasonCrossPieceStuck
	}
	// Observability is a fail-open side channel, as at every other boundary.
	defer func() { _ = recover() }()
	observer.Observe(ctx, Observation{Component: ComponentState, Stage: StageRealtimeCrossPieceWatermark, Result: result,
		ReasonCode: reason, Operation: operation, Trace: trace, CrossPieceWatermark: &facts})
}
