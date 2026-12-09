// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// capabilityNeeds is an eligibility that needs a capability of the Query Groups it names and says which, and refuses
// others - on every worker, or on one - for something it does not say.
type capabilityNeeds struct {
	needs     map[execution.QueryGroupIdentity]string
	refuses   map[execution.QueryGroupIdentity]bool
	refusedOn map[execution.QueryGroupIdentity]string
}

func (gate capabilityNeeds) Eligible(queryGroup execution.QueryGroupIdentity, worker ownership.WorkerRegistration, _ time.Time) bool {
	return gate.Missing(queryGroup, worker) == "" && !gate.refuses[queryGroup] && gate.refusedOn[queryGroup] != worker.WorkerID
}

func (gate capabilityNeeds) Missing(queryGroup execution.QueryGroupIdentity, worker ownership.WorkerRegistration) string {
	if need, needed := gate.needs[queryGroup]; needed && !worker.Declares(need) {
		return need
	}
	return ""
}

// everyWorker is an eligibility that takes every worker and says nothing of capabilities.
type everyWorker struct{}

func (everyWorker) Eligible(execution.QueryGroupIdentity, ownership.WorkerRegistration, time.Time) bool {
	return true
}

// A Query Group no ready worker takes because each lacks a capability it needs is held for it, counted and named
// apart from the unplaceable, with what it waits for, and keeps the record it had (016 B9 section 11, 3e): a roll on
// its way, not a Query Group nothing can run. One refused for something else stays unplaceable; once a worker that
// declares the capability is ready, the held one is placed on it, and one that worker refuses for something else is
// unplaceable, not held: some ready worker lacks nothing for it.
func TestAQueryGroupHeldForACapabilityIsCountedApartFromTheUnplaceable(t *testing.T) {
	queryGroups := []execution.QueryGroupIdentity{"qg-realtime", "qg-mixed", "qg-refused", "qg-fine"}
	records := map[execution.QueryGroupIdentity]ownership.AssignmentRecord{}
	for _, queryGroup := range queryGroups {
		records[queryGroup] = ownership.AssignmentRecord{QueryGroup: queryGroup, DesiredWorkerID: "w1", AssignmentGeneration: 1,
			RecordRevision: 1, ControlEpoch: 1, PlacementReason: ownership.PlacementRendezvous, AssignedAt: rolloutNow}
	}
	workers := []ownership.WorkerRegistration{rolloutWorker("w1", "cap"), rolloutWorker("w2", "cap")}
	store := &countingAssignmentStore{workers: workers, records: records}
	gate := capabilityNeeds{needs: map[execution.QueryGroupIdentity]string{"qg-realtime": "realtime-input.v1", "qg-mixed": "realtime-input.v1"},
		refuses: map[execution.QueryGroupIdentity]bool{"qg-refused": true}, refusedOn: map[execution.QueryGroupIdentity]string{"qg-mixed": "w3"}}
	reconciler, err := NewReconciler(NewRouter(AllEligible(everyWorker{}, gate)), store)
	if err != nil {
		t.Fatal(err)
	}
	settlement, err := reconciler.ReconcileRoundSettling(context.Background(), ownership.PublicationAuthority{}, queryGroups, workers,
		rolloutNow, ContentScopes{})
	if err != nil {
		t.Fatal(err)
	}
	want := []CapabilityHeld{{QueryGroup: "qg-realtime", Missing: []string{"realtime-input.v1"}},
		{QueryGroup: "qg-mixed", Missing: []string{"realtime-input.v1"}}}
	if settlement.CapabilityHeld != 2 || !reflect.DeepEqual(settlement.CapabilityHeldSample, want) || settlement.Unplaceable != 1 {
		t.Fatalf("settlement held %d %+v, unplaceable %d; want qg-realtime and qg-mixed held for realtime-input.v1, qg-refused unplaceable",
			settlement.CapabilityHeld, settlement.CapabilityHeldSample, settlement.Unplaceable)
	}
	if got := settlement.Records["qg-realtime"].DesiredWorkerID; got != "w1" {
		t.Fatalf("qg-realtime held on %s, want the record it had kept", got)
	}
	reading := rolloutWorker("w3", "cap")
	reading.Capabilities = []string{"realtime-input.v1"}
	workers = append(workers, reading)
	store.workers = workers
	settlement, err = reconciler.ReconcileRoundSettling(context.Background(), ownership.PublicationAuthority{}, queryGroups, workers,
		rolloutNow, ContentScopes{})
	if err != nil {
		t.Fatal(err)
	}
	if settlement.CapabilityHeld != 0 || settlement.Unplaceable != 2 || settlement.Records["qg-realtime"].DesiredWorkerID != "w3" {
		t.Fatalf("a worker reading realtime input ready: held %d, unplaceable %d, qg-realtime on %s; want it placed there, "+
			"qg-mixed, refused there for something else, and qg-refused unplaceable, and none held",
			settlement.CapabilityHeld, settlement.Unplaceable, settlement.Records["qg-realtime"].DesiredWorkerID)
	}
}
