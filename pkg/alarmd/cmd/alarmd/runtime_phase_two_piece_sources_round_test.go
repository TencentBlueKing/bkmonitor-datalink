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
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// A Leader round that reads a re-split publication in the round its source leaves the roster places the pieces at
// the source's peak: the round names them before it lets go of what left (016 B9 3). A round that could not read the
// publication lets the source go unnamed; the round that reads it next counts the pieces at the estimate, and its
// byte-constraint line names them. A Leader that gave up its term and took a new one reads the split publication as
// the first of the term, and names none of it.
func TestALeaderRoundPlacesThePiecesOfASourceLeavingInItAtItsPeak(t *testing.T) {
	for _, test := range []struct {
		name      string
		readFails bool
		newTerm   bool
	}{{name: "read in the round the source leaves"}, {name: "unread in the round the source leaves", readFails: true},
		{name: "read first in a new term", newTerm: true}} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			const pool = uint64(1 << 30)
			peak := pool / 100 * 35
			worker := func(id string) ownership.WorkerRegistration {
				return ownership.WorkerRegistration{
					WorkerID: id, AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
					DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities", ExpiresAt: now.Add(time.Hour),
					Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilitySeriesHashPieces},
					Load:         &ownership.WorkerLoad{RetainedPoolBytes: pool},
				}
			}
			store := &rebalanceOwnershipStore{
				fakePhaseTwoOwnershipStore: &fakePhaseTwoOwnershipStore{now: now, renewed: make(chan struct{})},
				workers:                    []ownership.WorkerRegistration{worker("worker-1"), worker("worker-2")},
				assignments: map[execution.QueryGroupIdentity]ownership.AssignmentRecord{"rt": {
					QueryGroup: "rt", DesiredWorkerID: "worker-1", AssignmentGeneration: 1, RecordRevision: 1,
					ControlEpoch: 1, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now,
				}},
				holderKind: ownership.HolderUnderSession,
			}
			limits := validGoAccessRuntimeConfig().PhaseTwo.Scheduler.RecoveryLimits()
			flights, err := scheduler.NewFlightCoordinatorWithRecovery(limits, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			placement := &realtimePlacement{}
			eligibility, err := phaseTwoWorkerEligibility(ownership.WorkerCompatibility{DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities"},
				placement, nil)
			if err != nil {
				t.Fatal(err)
			}
			reconciler, err := scheduler.NewReconciler(scheduler.NewRouter(eligibility), store)
			if err != nil {
				t.Fatal(err)
			}
			whole := &realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-1", PublicationEpoch: 1},
				groups: map[execution.QueryGroupIdentity]bool{"rt": true}, plans: map[execution.QueryGroupIdentity][]execution.PlanKey{"rt": piecesOf(0)}}
			split := &realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-2", PublicationEpoch: 2},
				groups: map[execution.QueryGroupIdentity]bool{"rt-0": true, "rt-1": true},
				piece:  map[execution.QueryGroupIdentity]bool{"rt-0": true, "rt-1": true},
				plans:  map[execution.QueryGroupIdentity][]execution.PlanKey{"rt-0": piecesOf(0), "rt-1": piecesOf(1)}}
			reading, readErr := whole, error(nil)
			costs := scheduler.NewCostLedger(func() time.Time { return now })
			var observations []observability.Observation
			production, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
				Store: store, WorkerID: "worker-1", Catalog: unavailableSlotCatalog{},
				Progress: unavailableScheduleProgress{}, Executor: rejectingSlotExecutor{}, Now: func() time.Time { return now },
				ControlLeaderTTL: time.Hour, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
					observations = append(observations, observation)
				}), Reconcile: reconciler, Flights: flights, RecoveryLimits: limits, PostRecoveryTerminalDelay: time.Minute,
				QueryDeadlineReserve: 5 * time.Second, SnapshotRetention: time.Hour, PublicationDelayAllowance: time.Minute,
				SettlingWait: 30 * time.Second, LeaseTTL: 30 * time.Second, ReconcileInterval: 5 * time.Second, ContentScopes: noContentScopes,
				Costs: costs, RealtimePlacement: placement,
				RealtimeGroups: func(ctx context.Context) (placementGroups, error) {
					if readErr != nil {
						return placementGroups{}, readErr
					}
					return currentRealtimeGroups(reading)(ctx)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if leader, err := production.TryAcquireControlLeader(context.Background(), now, time.Hour); err != nil || !leader {
				t.Fatalf("TryAcquireControlLeader() leader=%v error=%v", leader, err)
			}
			costs.Record("worker-1", []scheduler.QueryGroupCostReport{{QueryGroup: "rt", RetainedBytesPeak: peak}})
			round := func(at time.Time, groups ...execution.QueryGroupIdentity) *observability.ByteConstraintFacts {
				t.Helper()
				if err := production.PublishAssignments(context.Background(), groups, at); err != nil {
					t.Fatalf("PublishAssignments(%v) error = %v", groups, err)
				}
				var found *observability.ByteConstraintFacts
				for _, observation := range observations {
					if observation.Stage == observability.StageRebalancePlanned && observation.Rebalance != nil && observation.Rebalance.Bytes != nil {
						found = observation.Rebalance.Bytes
					}
				}
				if found == nil {
					t.Fatal("no rebalance line with the byte-constraint facts")
				}
				return found
			}

			round(now, "rt")
			reading = split
			if test.readFails {
				readErr = errors.New("published content unavailable")
			}
			if test.newTerm {
				authority, err := production.ensureControlAuthority(context.Background(), now)
				if err != nil {
					t.Fatal(err)
				}
				production.clearControlAuthority(authority)
				store.leaderEpoch = 2
				if leader, err := production.TryAcquireControlLeader(context.Background(), now.Add(20*time.Second), time.Hour); err != nil || !leader {
					t.Fatalf("TryAcquireControlLeader(term 2) leader=%v error=%v", leader, err)
				}
			}
			round(now.Add(40*time.Second), "rt-0", "rt-1")
			readErr = nil
			facts := round(now.Add(80*time.Second), "rt-0", "rt-1")
			owners := map[execution.QueryGroupIdentity]string{}
			for queryGroup, record := range store.assignments {
				owners[queryGroup] = record.DesiredWorkerID
			}
			readings := costs.Readings(owners, store.workers)
			if test.newTerm {
				if len(readings.Cut) != 0 || len(readings.CutUnread) != 0 || facts.CutUnread != 0 {
					t.Fatalf("cut %v unread %v, line cut unread %d; want no piece named off the publication of the term before",
						readings.Cut, readings.CutUnread, facts.CutUnread)
				}
				return
			}
			if test.readFails {
				if _, read := readings.Peak["rt-0"]; read || facts.CutUnread != 2 || !reflect.DeepEqual(facts.CutUnreadSample, []string{"rt-0", "rt-1"}) {
					t.Fatalf("peaks %v, line cut unread %d %v; want the pieces unread and named on the line", readings.Peak,
						facts.CutUnread, facts.CutUnreadSample)
				}
				return
			}
			if readings.Peak["rt-0"] != peak || readings.Peak["rt-1"] != peak || facts.CutUnread != 0 {
				t.Fatalf("peaks %v, line cut unread %d; want each piece at rt's %d and none unread", readings.Peak, facts.CutUnread, peak)
			}
			if owners["rt-0"] == owners["rt-1"] {
				t.Fatalf("both pieces of rt on %s: each is rt's whole peak, and two do not fit one Worker's line", owners["rt-0"])
			}
		})
	}
}
