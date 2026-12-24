// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ownership

import (
	"slices"
	"testing"
)

// The host basic gate opens only on a ready set every worker of which declares realtime-basereport.v1, and names the
// workers that do not; a worker reading realtime input without it is one that does not.
func TestTheHostBasicGateOpensOnlyOnAReadySetThatAllDeclaresIt(t *testing.T) {
	if CapabilityRealtimeBasereport != "realtime-basereport.v1" {
		t.Fatalf("contract word %q", CapabilityRealtimeBasereport)
	}
	declaring := func(id string) WorkerRegistration {
		return WorkerRegistration{WorkerID: id, Capabilities: []string{CapabilityRealtimeInput, CapabilityRealtimeBasereport}}
	}
	if gate := RealtimeBasereportAdmission(nil); gate.Admitted {
		t.Fatalf("an empty fleet admitted host basic tables: %+v", gate)
	}
	if gate := RealtimeBasereportAdmission([]WorkerRegistration{declaring("a"), declaring("b")}); !gate.Admitted || len(gate.Unaware) != 0 {
		t.Fatalf("a fleet that declares throughout was not admitted: %+v", gate)
	}
	reading := WorkerRegistration{WorkerID: "old", Capabilities: []string{CapabilityRealtimeInput}}
	gate := RealtimeBasereportAdmission([]WorkerRegistration{declaring("a"), reading})
	if gate.Admitted || gate.Ready != 2 || !slices.Equal(gate.Unaware, []string{"old"}) {
		t.Fatalf("gate = %+v, want held naming the worker reading realtime input without it", gate)
	}
}
