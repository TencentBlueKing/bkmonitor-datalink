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
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// A source round's realtime admission carries the host basic gate beside the realtime input's, on the same ready set:
// open where every worker declares realtime-basereport.v1, closed naming those that do not - a worker reading realtime
// input without it among them.
func TestASourceRoundsRealtimeAdmissionCarriesTheHostBasicGate(t *testing.T) {
	both := ownership.WorkerRegistration{WorkerID: "worker-new",
		Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilityRealtimeBasereport}}
	inputOnly := ownership.WorkerRegistration{WorkerID: "worker-old", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	gate := &readyWorkersGate{now: time.Now}
	gate.record([]ownership.WorkerRegistration{both})
	if got := gate.realtimeInput(context.Background()); !got.Admitted || !got.BasereportAdmitted || len(got.BasereportUnaware) != 0 {
		t.Fatalf("a ready set declaring both: %+v, want both gates open", got)
	}
	gate.record([]ownership.WorkerRegistration{both, inputOnly})
	if got := gate.realtimeInput(context.Background()); !got.Admitted || got.BasereportAdmitted ||
		!slices.Equal(got.BasereportUnaware, []string{"worker-old"}) {
		t.Fatalf("a worker reading realtime input without the host basic source: %+v, want that gate closed naming it", got)
	}
}
