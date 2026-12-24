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

// A piece of a split strategy that detects no-data is placed only on a worker that judges absence across pieces
// (016 B9 6.2): read from the current publication, a worker not declaring cross-piece-no-data.v1 may not hold it, one
// that does may - the realtime input is no stand-in for it. A piece judging thresholds alone, and an unsplit Query
// Group, are placed anywhere. The set is each round's, so a piece whose strategy turns no-data on is refused the
// worker it was on from the round that reads the edit - the question the holder's check asks too (016 B7).
func TestAPieceDetectingNoDataIsPlacedOnlyOnAWorkerJudgingAbsenceAcrossPieces(t *testing.T) {
	judging := ownership.WorkerRegistration{WorkerID: "worker-new", Capabilities: []string{ownership.CapabilityCrossPieceNoData}}
	silent := ownership.WorkerRegistration{WorkerID: "worker-old", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	source := realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-9", PublicationEpoch: 2},
		groups: map[execution.QueryGroupIdentity]bool{"series-piece": false, "host-piece": false, "threshold-piece": false, "unsplit": false},
		split:  map[execution.QueryGroupIdentity]bool{"series-piece": true, "host-piece": true}}
	placement := &realtimePlacement{}
	read := func(step string) {
		t.Helper()
		groups, err := currentRealtimeGroups(source)(context.Background())
		if err != nil {
			t.Fatalf("%s: currentRealtimeGroups() error = %v", step, err)
		}
		placement.replace(groups)
	}
	read("first round")
	for _, test := range []struct {
		group  execution.QueryGroupIdentity
		worker ownership.WorkerRegistration
		want   bool
	}{
		{"series-piece", judging, true}, {"series-piece", silent, false},
		{"host-piece", judging, true}, {"host-piece", silent, false},
		{"threshold-piece", silent, true}, {"unsplit", silent, true},
	} {
		if got := placement.Eligible(test.group, test.worker, time.Now()); got != test.want {
			t.Errorf("Eligible(%s, %s) = %t, want %t", test.group, test.worker.WorkerID, got, test.want)
		}
	}
	source.split["threshold-piece"] = true
	read("the strategy turns no-data on")
	if placement.Eligible("threshold-piece", silent, time.Now()) {
		t.Fatal("a piece whose strategy turned no-data on stays eligible on a worker that does not judge absence across pieces")
	}
	if !placement.Eligible("threshold-piece", judging, time.Now()) {
		t.Fatal("a piece whose strategy turned no-data on is refused a worker that judges absence across pieces")
	}
}
