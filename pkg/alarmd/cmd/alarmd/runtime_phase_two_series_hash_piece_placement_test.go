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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// A piece of a realtime Query Group split by series hash is placed only on a worker that takes its piece's series
// alone (016 B9 section 5): read from the current publication, a worker reading realtime input that does not declare
// series-hash-pieces.v1 - one rolled back after the split, say - may not hold it, one that does may. A realtime Query
// Group that is no such piece is placed on any worker reading realtime input.
func TestASeriesHashPieceIsPlacedOnlyOnAWorkerTakingItsPiecesSeriesAlone(t *testing.T) {
	piecewise := ownership.WorkerRegistration{WorkerID: "worker-new",
		Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilitySeriesHashPieces}}
	whole := ownership.WorkerRegistration{WorkerID: "worker-old", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	source := realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-9", PublicationEpoch: 2},
		groups: map[execution.QueryGroupIdentity]bool{"series-piece": true, "realtime-unsplit": true},
		piece:  map[execution.QueryGroupIdentity]bool{"series-piece": true}}
	groups, err := currentRealtimeGroups(source)(context.Background())
	if err != nil {
		t.Fatalf("currentRealtimeGroups() error = %v", err)
	}
	placement := &realtimePlacement{}
	placement.replace(groups)
	for _, test := range []struct {
		group  execution.QueryGroupIdentity
		worker ownership.WorkerRegistration
		want   bool
	}{
		{"series-piece", piecewise, true}, {"series-piece", whole, false},
		{"realtime-unsplit", piecewise, true}, {"realtime-unsplit", whole, true},
	} {
		if got := placement.Eligible(test.group, test.worker, time.Now()); got != test.want {
			t.Errorf("Eligible(%s, %s) = %t, want %t", test.group, test.worker.WorkerID, got, test.want)
		}
	}
}
