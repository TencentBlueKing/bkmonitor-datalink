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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// The eligibility the router places by says which capability a worker lacks for a Query Group of the publication
// (016 B9 section 11, 3e): realtime input for a realtime one, judging absence across pieces for a piece detecting
// no-data, taking its series alone for a piece of a series hash split - the first it needs - and none for a worker
// declaring them all, or before the publication is read.
func TestThePlacementEligibilitySaysWhichCapabilityAWorkerLacks(t *testing.T) {
	placement := &realtimePlacement{}
	eligibility, err := phaseTwoWorkerEligibility(ownership.WorkerCompatibility{DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities"},
		placement, nil)
	if err != nil {
		t.Fatal(err)
	}
	explainer, says := eligibility.(scheduler.CapabilityExplainer)
	if !says {
		t.Fatalf("the production eligibility %T says nothing of capabilities", eligibility)
	}
	bare := ownership.WorkerRegistration{WorkerID: "worker-old"}
	if missing := explainer.Missing("rt", bare); missing != "" {
		t.Fatalf("before the publication is read: missing %q, want none", missing)
	}
	set := func(groups ...execution.QueryGroupIdentity) map[execution.QueryGroupIdentity]struct{} {
		members := map[execution.QueryGroupIdentity]struct{}{}
		for _, group := range groups {
			members[group] = struct{}{}
		}
		return members
	}
	placement.replace(placementGroups{Realtime: set("rt", "split", "piece"), Split: set("split"), Piece: set("piece")})
	reading := ownership.WorkerRegistration{WorkerID: "worker-reading", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	every := ownership.WorkerRegistration{WorkerID: "worker-new", Capabilities: []string{ownership.CapabilityRealtimeInput,
		ownership.CapabilityCrossPieceNoData, ownership.CapabilitySeriesHashPieces}}
	for _, test := range []struct {
		group  execution.QueryGroupIdentity
		worker ownership.WorkerRegistration
		want   string
	}{
		{"rt", bare, ownership.CapabilityRealtimeInput},
		{"split", reading, ownership.CapabilityCrossPieceNoData},
		{"piece", reading, ownership.CapabilitySeriesHashPieces},
		{"piece", every, ""},
		{"queried", bare, ""},
	} {
		if missing := explainer.Missing(test.group, test.worker); missing != test.want {
			t.Errorf("Missing(%s, %s) = %q, want %q", test.group, test.worker.WorkerID, missing, test.want)
		}
	}
}

// The round's capability-held Query Groups are on the rebalance line and the fleet page apart from the unplaceable,
// with what each waits for (016 B9 section 11, 3e).
func TestTheCapabilityHeldQueryGroupsAreOnTheFleetPage(t *testing.T) {
	var lines []observability.RebalanceFacts
	runtime := &productionPhaseTwoOwnership{dependencies: productionPhaseTwoOwnershipDependencies{Observer: observability.ObserverFunc(
		func(_ context.Context, observation observability.Observation) {
			if observation.Rebalance != nil {
				lines = append(lines, *observation.Rebalance)
			}
		})}}
	settlement := scheduler.RoundSettlement{Unplaceable: 1, CapabilityHeld: 2, CapabilityHeldSample: []scheduler.CapabilityHeld{
		{QueryGroup: "qg-a", Missing: []string{ownership.CapabilityRealtimeInput}},
		{QueryGroup: "qg-b", Missing: []string{ownership.CapabilityCrossPieceNoData, ownership.CapabilitySeriesHashPieces}},
	}}
	runtime.observeRebalance(context.Background(), scheduler.RebalancePlan{Owned: map[string]int{}}, rebalanceOutcome{},
		scheduler.BytePlan{}, rebalanceOutcome{}, ownership.ShardSplitGate{}, ownership.CapabilityGate{}, ownership.CapabilityGate{}, observability.SegmentSkipFacts{},
		settlement, time.Now())
	runtime.mu.Lock()
	published := runtime.lastRebalance
	runtime.mu.Unlock()
	want := []observability.CapabilityHeldSample{
		{QueryGroup: "qg-a", Missing: []string{ownership.CapabilityRealtimeInput}},
		{QueryGroup: "qg-b", Missing: []string{ownership.CapabilityCrossPieceNoData, ownership.CapabilitySeriesHashPieces}},
	}
	if published == nil || published.CapabilityHeld != 2 || published.Unplaceable != 1 || !reflect.DeepEqual(published.CapabilityHeldSample, want) {
		t.Fatalf("published %+v, want 2 held named %+v beside 1 unplaceable", published, want)
	}
	if len(lines) != 1 || lines[0].CapabilityHeld != 2 || lines[0].Unplaceable != 1 || !reflect.DeepEqual(lines[0].CapabilityHeldSample, want) {
		t.Fatalf("rebalance lines %+v, want one with 2 held named %+v beside 1 unplaceable", lines, want)
	}
}
