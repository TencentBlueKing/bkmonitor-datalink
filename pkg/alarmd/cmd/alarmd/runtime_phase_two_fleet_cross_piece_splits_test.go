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
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A replica's snapshot carries each split's watermark as its piece 0 reported it to the tracker the replica's
// observations pass through, and omits them before there is one (016 B9 section 6.2, item 4).
func TestTheSnapshotCarriesTheSplitsWatermarks(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Unix(20_000, 0) }
	tracker := fleet.NewTracker(nil, "replica-1", now)
	publisher := &fleetPublisher{tracker: tracker, replica: "replica-1", now: now,
		owned: func() []execution.QueryGroupIdentity { return nil }}
	if encoded, _ := json.Marshal(publisher.snapshot(ctx)); strings.Contains(string(encoded), "cross_piece") {
		t.Fatalf("a replica that wrote no watermark: %s", encoded)
	}
	facts := observability.CrossPieceWatermarkFacts{TenantID: "system", BusinessID: "2", StrategyID: "7", Generation: "g-1", Pieces: 4,
		Confirmed: 19_880, StuckSince: 19_940, StuckPiece: 2, StuckReason: "record_missing"}
	observability.ObserveCrossPieceWatermark(ctx, tracker, observability.TraceFields{QueryGroupKey: "qg-1", EvaluationTime: 20_000},
		observability.OperationNormal, facts)
	snapshot := publisher.snapshot(ctx)
	want := []fleet.CrossPieceSplitFacts{{At: now(), QueryGroup: "qg-1", EvaluationTime: 20_000, CrossPieceWatermarkFacts: facts}}
	if !reflect.DeepEqual(snapshot.CrossPieceSplits, want) || snapshot.CrossPieceSplitsEvicted != 0 {
		t.Fatalf("snapshot carries %+v (%d pushed out), want %+v", snapshot.CrossPieceSplits, snapshot.CrossPieceSplitsEvicted, want)
	}
}
