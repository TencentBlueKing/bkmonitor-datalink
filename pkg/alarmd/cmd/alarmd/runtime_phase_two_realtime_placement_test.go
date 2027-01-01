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
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// A realtime Query Group is placed only on a worker that declares realtime-input.v1, on the round a worker that does
// not joins - before the source round has seen it and compiled the items polled again - in the placement of a Query
// Group without a record, in the check of its holder, and among the rebalance's destinations; a queried Query Group
// is placed on either (016 B7 section 3). Which groups are realtime is read from the publication each round; a round
// that cannot read it keeps the last it read rather than placing realtime groups anywhere.
func TestARealtimeQueryGroupIsPlacedOnlyOnAWorkerThatReadsRealtimeInput(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	worker := func(id string, capabilities ...string) ownership.WorkerRegistration {
		return ownership.WorkerRegistration{
			WorkerID: id, AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities", ExpiresAt: now.Add(time.Hour), Capabilities: capabilities,
		}
	}
	var groups []execution.QueryGroupIdentity
	realtime := map[execution.QueryGroupIdentity]struct{}{}
	for index := 0; index < 8; index++ {
		group := execution.QueryGroupIdentity(fmt.Sprintf("realtime-group-%d", index))
		realtime[group] = struct{}{}
		groups = append(groups, group, execution.QueryGroupIdentity(fmt.Sprintf("queried-group-%d", index)))
	}
	store := &rebalanceOwnershipStore{
		fakePhaseTwoOwnershipStore: &fakePhaseTwoOwnershipStore{now: now, renewed: make(chan struct{})},
		workers:                    []ownership.WorkerRegistration{worker("worker-new", ownership.CapabilityRealtimeInput), worker("worker-old")},
		assignments: map[execution.QueryGroupIdentity]ownership.AssignmentRecord{
			// Held by the worker that does not read it: the holder's check moves it.
			"realtime-group-0": {QueryGroup: "realtime-group-0", DesiredWorkerID: "worker-old", AssignmentGeneration: 1, RecordRevision: 1,
				ControlEpoch: 1, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now},
		},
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
	var readErr error
	var degraded []observability.Observation
	production, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
		Store: store, WorkerID: "worker-new", Catalog: unavailableSlotCatalog{},
		Progress: unavailableScheduleProgress{}, Executor: rejectingSlotExecutor{}, Now: func() time.Time { return now },
		ControlLeaderTTL: time.Hour, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Stage == observability.StageRealtimePlacementRead {
				degraded = append(degraded, observation)
			}
		}), Reconcile: reconciler, Flights: flights, RecoveryLimits: limits, PostRecoveryTerminalDelay: time.Minute,
		QueryDeadlineReserve: 5 * time.Second, SnapshotRetention: time.Hour, PublicationDelayAllowance: time.Minute,
		SettlingWait: 30 * time.Second, LeaseTTL: 30 * time.Second, ReconcileInterval: 5 * time.Second, ContentScopes: noContentScopes,
		Costs: scheduler.NewCostLedger(func() time.Time { return now }), RealtimePlacement: placement,
		RealtimeGroups: func(context.Context) (placementGroups, error) {
			if readErr != nil {
				return placementGroups{}, readErr
			}
			return placementGroups{Realtime: realtime}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if leader, err := production.TryAcquireControlLeader(context.Background(), now, time.Hour); err != nil || !leader {
		t.Fatalf("TryAcquireControlLeader() leader=%v error=%v", leader, err)
	}
	owners := func() (onOld, queriedOnOld int) {
		for _, group := range groups {
			record, placed := store.assignments[group]
			if !placed {
				t.Fatalf("%s was not placed: %v", group, store.assignments)
			}
			if record.DesiredWorkerID != "worker-old" {
				continue
			}
			if _, isRealtime := realtime[group]; isRealtime {
				onOld++
			} else {
				queriedOnOld++
			}
		}
		return onOld, queriedOnOld
	}
	if err := production.PublishAssignments(context.Background(), groups, now); err != nil {
		t.Fatalf("PublishAssignments() error = %v", err)
	}
	if onOld, queriedOnOld := owners(); onOld != 0 || queriedOnOld == 0 {
		t.Fatalf("%d realtime groups on the worker that does not read realtime input, %d queried ones: want none and some", onOld, queriedOnOld)
	}

	// The publication cannot be read and the worker that reads realtime input leaves: the realtime groups are
	// still kept off the one that does not, by the set the round before read.
	readErr = errors.New("catalog unreachable")
	store.workers = store.workers[1:]
	if err := production.PublishAssignments(context.Background(), groups, now.Add(5*time.Second)); err != nil {
		t.Fatalf("PublishAssignments() on an unreadable publication error = %v", err)
	}
	if onOld, _ := owners(); onOld != 0 {
		t.Fatalf("%d realtime groups on the worker that does not read realtime input after a round that could not read which are", onOld)
	}
	if len(degraded) != 1 || degraded[0].Result != observability.ResultDegraded || degraded[0].Err == nil {
		t.Fatalf("the round that could not read which groups are realtime reported %+v, want one degraded line with its error", degraded)
	}
}

// The realtime placement admits every worker for a queried Query Group and, before any round has read which groups
// are realtime, for every Query Group; a realtime one only on a worker declaring realtime-input.v1.
func TestTheRealtimePlacementAsksOnlyOfRealtimeQueryGroups(t *testing.T) {
	declaring := ownership.WorkerRegistration{WorkerID: "worker-new", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	silent := ownership.WorkerRegistration{WorkerID: "worker-old"}
	placement := &realtimePlacement{}
	if !placement.Eligible("realtime-group", silent, time.Now()) {
		t.Fatal("before any round read the publication, a worker was refused")
	}
	placement.replace(placementGroups{Realtime: map[execution.QueryGroupIdentity]struct{}{"realtime-group": {}}})
	for _, test := range []struct {
		group  execution.QueryGroupIdentity
		worker ownership.WorkerRegistration
		want   bool
	}{
		{"realtime-group", declaring, true}, {"realtime-group", silent, false},
		{"queried-group", declaring, true}, {"queried-group", silent, true},
	} {
		if got := placement.Eligible(test.group, test.worker, time.Now()); got != test.want {
			t.Errorf("Eligible(%s, %s) = %t, want %t", test.group, test.worker.WorkerID, got, test.want)
		}
	}
}

// realtimeContentSource is a publication of the Query Groups given, realtime where marked, pieces detecting no-data
// where split marks them, pieces by series hash where piece does, each with the Plans plans gives it.
type realtimeContentSource struct {
	current controlplane.SnapshotPublicationRef
	groups  map[execution.QueryGroupIdentity]bool
	split   map[execution.QueryGroupIdentity]bool
	piece   map[execution.QueryGroupIdentity]bool
	salt    map[execution.QueryGroupIdentity]string
	plans   map[execution.QueryGroupIdentity][]execution.PlanKey
	err     error
}

func (source realtimeContentSource) LoadActivationHead(context.Context) (controlplane.ActivationState, error) {
	return controlplane.ActivationState{Current: source.current}, source.err
}

func (source realtimeContentSource) LoadPublishedContent(_ context.Context, publication controlplane.SnapshotPublicationRef) (controlplane.PublishedContent, error) {
	if publication != source.current {
		return controlplane.PublishedContent{}, fmt.Errorf("publication %+v, want the activation's current %+v", publication, source.current)
	}
	content := controlplane.PublishedContent{Publication: publication, Groups: map[execution.QueryGroupIdentity]controlplane.ContentEntry{}}
	for group, realtime := range source.groups {
		content.Groups[group] = controlplane.ContentEntry{Digest: "digest", Plans: source.plans[group], Realtime: realtime, Split: source.split[group],
			Piece: source.piece[group], SaltTable: source.salt[group]}
	}
	return content, nil
}

func (realtimeContentSource) ActivationBlocked(context.Context) ([]controlplane.BlockedQueryGroup, error) {
	return nil, nil
}

// The realtime Query Groups a Leader round reads are the realtime entries of the current publication; one it cannot
// read is an error, not an empty set.
func TestTheRealtimeQueryGroupsAreTheRealtimeEntriesOfTheCurrentPublication(t *testing.T) {
	source := realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-9", PublicationEpoch: 2},
		groups: map[execution.QueryGroupIdentity]bool{"realtime-a": true, "queried-b": false, "realtime-c": true}}
	groups, err := currentRealtimeGroups(source)(context.Background())
	if err != nil {
		t.Fatalf("currentRealtimeGroups() error = %v", err)
	}
	if _, a := groups.Realtime["realtime-a"]; !a || len(groups.Realtime) != 2 {
		t.Fatalf("realtime groups %v, want realtime-a and realtime-c", groups)
	}
	if _, c := groups.Realtime["realtime-c"]; !c {
		t.Fatalf("realtime groups %v, want realtime-a and realtime-c", groups)
	}
	source.err = errors.New("activation unavailable")
	if groups, err := currentRealtimeGroups(source)(context.Background()); err == nil {
		t.Fatalf("a failed activation read returned %v", groups)
	}
}

// Both roles' Leader rounds read which Query Groups are realtime on the production wiring: the Control role's
// beside a Worker, and a process of both (016 B7). The realtime input gate is closed - no worker of this build
// declares it yet - so none is.
func TestBothRolesLeaderRoundsReadWhichQueryGroupsAreRealtime(t *testing.T) {
	full := openSegmentSkipFull(t, nil)
	for round := 0; round < 4 && len(full.worker.queryGroups) == 0; round++ {
		full.round()
	}
	if len(full.worker.queryGroups) != 1 {
		t.Fatalf("the Worker holds %v, want the fixture's Query Group", full.worker.queryGroups)
	}
	groups := ownershipOf(t, full.control).dependencies.RealtimePlacement.groups.Load()
	if groups == nil || len(groups.Realtime) != 0 || len(groups.Split) != 0 {
		t.Fatalf("the Control role's realtime placement %v, want it read, with no realtime Query Group", groups)
	}
}

// The Control Leader counts the REAL_TIME items each successful publication switched, by direction, and writes its
// term's first publication - which counts nothing - as a baseline line with the items by route (016 B7 section 5).
func TestTheControlLeaderCountsRealtimeSwitchesAndWritesItsBaseline(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication,
			RealtimeSwitches: controlplane.RealtimeRouteSwitches{Baseline: true, Realtime: 3, Polled: 1}},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-2", Publication: publication, Latest: publication,
			RealtimeSwitches: controlplane.RealtimeRouteSwitches{ToRealtime: 1, ToPolled: 2, Realtime: 2, Polled: 2}},
	}}
	repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
		snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
	activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
	var observations []observability.Observation
	control, recorder := newProductionControlWithRecorder(t, reconciler, repository, activator, &observations)
	baselines := func() []observability.Observation {
		var found []observability.Observation
		for _, observation := range observations {
			if observation.Stage == observability.StageRealtimeRouteBaseline {
				found = append(found, observation)
			}
		}
		return found
	}
	if _, err := control.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if found := baselines(); len(found) != 1 || found[0].RealtimeRoutes == nil ||
		*found[0].RealtimeRoutes != (observability.RealtimeRouteFacts{Realtime: 3, Polled: 1}) {
		t.Fatalf("baseline lines after the term's first publication %+v, want one with 3 realtime and 1 polled", found)
	}
	if _, err := control.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if found := baselines(); len(found) != 1 {
		t.Fatalf("%d baseline lines after a publication that compared, want the first alone", len(found))
	}
	for direction, want := range map[string]float64{controlplane.RealtimeRouteToRealtime: 1, controlplane.RealtimeRouteToPolled: 2} {
		if got := counterValue(t, recorder, "alarmd_realtime_route_switches_total", map[string]string{"direction": direction}); got != want {
			t.Errorf("alarmd_realtime_route_switches_total{direction=%q} = %v, want %v", direction, got, want)
		}
	}
}

// A piece of a realtime Query Group split by salt is placed only on a worker that declares salt-pieces.v1, which reads
// its piece's partitions and claims its rows by their salt (016 section 4): the Leader enters salt mode only with every
// ready worker declaring it, and a worker without it that joins meanwhile holds none of the pieces before the mode is
// left. The pieces are the entries of the current publication naming a salt table.
func TestASaltPieceIsPlacedOnlyOnAWorkerThatSplitsBySalt(t *testing.T) {
	source := realtimeContentSource{current: controlplane.SnapshotPublicationRef{SnapshotRevision: "snap-9", PublicationEpoch: 2},
		groups: map[execution.QueryGroupIdentity]bool{"salt-piece": true, "hash-piece": true},
		salt:   map[execution.QueryGroupIdentity]string{"salt-piece": "tenant|2_system_cpu_summary"}}
	groups, err := currentRealtimeGroups(source)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, salted := groups.Salt["salt-piece"]; !salted || len(groups.Salt) != 1 {
		t.Fatalf("the salt pieces read %v, want salt-piece alone", groups.Salt)
	}
	placement := &realtimePlacement{}
	placement.replace(groups)
	realtime := ownership.WorkerRegistration{WorkerID: "worker-old", Capabilities: []string{ownership.CapabilityRealtimeInput}}
	salting := ownership.WorkerRegistration{WorkerID: "worker-new",
		Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilitySaltPieces}}
	for _, test := range []struct {
		group  execution.QueryGroupIdentity
		worker ownership.WorkerRegistration
		want   string
	}{
		{"salt-piece", realtime, ownership.CapabilitySaltPieces}, {"salt-piece", salting, ""},
		{"hash-piece", realtime, ""}, {"hash-piece", salting, ""},
	} {
		if got := placement.Missing(test.group, test.worker); got != test.want {
			t.Errorf("Missing(%s, %s) = %q, want %q", test.group, test.worker.WorkerID, got, test.want)
		}
	}
}

func TestOutputHandoffRebalance(t *testing.T) {
	at := time.Unix(1800000000, 0)
	makeWorker := func(id string) ownership.WorkerRegistration {
		return ownership.WorkerRegistration{WorkerID: id, AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "v1", ExpiresAt: at.Add(time.Hour)}
	}
	good, bad := makeWorker("good"), makeWorker("bad")
	bad.Output = map[string]ownership.OutputPath{"standard_raw_event": {FailedGroups: map[string]ownership.OutputFailure{
		"p1": {Since: at.Unix() - 29, Failed: at.Unix() - 20}, "p2": {Since: at.Unix() - 29, Failed: at.Unix() - 20}, "p3": {Since: at.Unix() - 29, Failed: at.Unix() - 20},
	}}}
	owners := map[execution.QueryGroupIdentity]string{}
	groups := placementGroups{Piece: map[execution.QueryGroupIdentity]struct{}{}, Plans: map[execution.QueryGroupIdentity][]execution.PlanKey{}}
	for i := 0; i < 5; i++ {
		g := execution.QueryGroupIdentity(fmt.Sprintf("p%d", i))
		id := execution.PlanIdentity{TenantID: "t1", BusinessID: "2", StrategyID: "100"}
		if i == 4 {
			id.TenantID = "t2"
		}
		groups.Piece[g] = struct{}{}
		groups.Plans[g] = []execution.PlanKey{{PlanIdentity: id, ShardIndex: i % 4}}
		owners[g] = "good"
	}
	placement := &realtimePlacement{}
	placement.replace(groups)
	workers := placement.forOutput([]ownership.WorkerRegistration{bad, good}, at)
	router := scheduler.NewRouter(nil)
	if moves := router.PlanRebalance(owners, workers, at).Moves; len(moves) != 0 {
		t.Errorf("healthy tenant exposed to outage: %+v", moves)
	}
	owners["ordinary"] = "good"
	if moves := router.PlanRebalance(owners, workers, at).Moves; len(moves) != 0 {
		t.Errorf("ordinary query exposed to outage: %+v", moves)
	}
	loads := scheduler.ByteReadings{Pool: map[string]uint64{"good": 1000, "bad": 1000}, Peak: map[execution.QueryGroupIdentity]uint64{"ordinary": 220, "p4": 220, "p0": 220, "p1": 220, "p2": 220, "p3": 220}}
	if moves := router.PlanByteMoves(owners, workers, loads, at).Moves; len(moves) != 0 {
		t.Errorf("byte correction exposed healthy group: %+v", moves)
	}
	if w, err := router.Select("ordinary", workers[:1], at); err != nil || w.WorkerID != "bad" {
		t.Fatalf("sole ready worker unavailable after owner lost: %+v %v", w, err)
	}
	if moves := router.PlanByteMoves(owners, []ownership.WorkerRegistration{makeWorker("bad"), good}, loads, at).Moves; len(moves) == 0 {
		t.Fatal("byte control did not move")
	}
	if len(bad.Output["standard_raw_event"].FailedGroups) != 3 {
		t.Fatal("mutated heartbeat evidence")
	}

	// One probe, even across successive Leader rounds with a remaining gap.
	bad.Output["standard_raw_event"] = ownership.OutputPath{RetryGroup: "p2", FailedAt: at.Unix()}
	check := func(when time.Time, want string) {
		t.Helper()
		workers := placement.forOutput([]ownership.WorkerRegistration{bad, good}, when)
		moves := router.PlanRebalance(owners, workers, when).Moves
		if want == "" && len(moves) == 0 {
			return
		}
		if len(moves) != 1 || string(moves[0].QueryGroup) != want {
			t.Fatalf("at %v got %+v want %q", when, moves, want)
		}
	}
	check(at.Add(600*time.Second), "")
	after := at.Add(601 * time.Second)
	check(after, "p2")
	owners["p2"] = "bad"
	check(after, "")
	owners["p2"] = "good"
	delete(groups.Piece, "p2")
	placement.replace(groups)
	check(at.Add(time.Minute), "")
	check(after, "ordinary")
}
