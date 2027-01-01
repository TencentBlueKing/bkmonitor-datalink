// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

func TestRouterUsesStableReadyWorkerMembership(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	workers := []ownership.WorkerRegistration{
		{WorkerID: "worker-2", AssignmentReadiness: ownership.WorkerDraining, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute)},
		{WorkerID: "worker-1", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyDegraded,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute)},
		{WorkerID: "worker-expired", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(-time.Second)},
	}
	router := NewRouter(nil)
	selected, err := router.Select("query-group-1", workers, now)
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if selected.WorkerID != "worker-1" {
		t.Fatalf("Select() worker = %q, want worker-1", selected.WorkerID)
	}
}

func TestRouterAppliesAdditionalEligibilityWithoutChangingG1MembershipRules(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	workers := []ownership.WorkerRegistration{
		{WorkerID: "worker-standard", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute)},
		{WorkerID: "worker-large", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "large", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute)},
	}
	router := NewRouter(profileEligibility("large"))
	selected, err := router.Select("query-group-1", workers, now)
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	if selected.WorkerID != "worker-large" {
		t.Fatalf("Select() worker = %q, want worker-large", selected.WorkerID)
	}
}

func TestRouterUsesStaticProfileAndCapabilityBeforeStableRendezvous(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	required := ownership.WorkerCompatibility{DeploymentProfile: "standard", CapabilitiesDigest: "cap-v2"}
	eligibility, err := NewStaticWorkerEligibility(required)
	if err != nil {
		t.Fatalf("NewStaticWorkerEligibility() error = %v", err)
	}
	eligible := []ownership.WorkerRegistration{
		{WorkerID: "worker-a", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyDegraded,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v2", ExpiresAt: now.Add(time.Minute)},
		{WorkerID: "worker-b", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v2", ExpiresAt: now.Add(time.Minute)},
	}
	incompatible := []ownership.WorkerRegistration{
		{WorkerID: "worker-wrong-profile", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "large", CapabilitiesDigest: "cap-v2", ExpiresAt: now.Add(time.Minute)},
		{WorkerID: "worker-wrong-capability", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
			DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute)},
	}
	router := NewRouter(eligibility)
	want, err := router.Select("query-group-1", eligible, now)
	if err != nil {
		t.Fatalf("Select(eligible) error = %v", err)
	}
	for _, workers := range [][]ownership.WorkerRegistration{
		{incompatible[0], eligible[1], incompatible[1], eligible[0]},
		{eligible[0], incompatible[1], eligible[1], incompatible[0]},
	} {
		got, selectErr := router.Select("query-group-1", workers, now)
		if selectErr != nil {
			t.Fatalf("Select(mixed) error = %v", selectErr)
		}
		if got.WorkerID != want.WorkerID {
			t.Fatalf("Select(mixed) worker = %q, want stable %q", got.WorkerID, want.WorkerID)
		}
	}
	if _, err := router.Select("query-group-1", incompatible, now); err != ErrNoEligibleWorker {
		t.Fatalf("Select(incompatible) error = %v, want ErrNoEligibleWorker", err)
	}
}

func TestStaticWorkerEligibilityRejectsIncompleteRequirement(t *testing.T) {
	for _, required := range []ownership.WorkerCompatibility{
		{CapabilitiesDigest: "cap-v1"},
		{DeploymentProfile: "standard"},
	} {
		if _, err := NewStaticWorkerEligibility(required); err == nil {
			t.Fatalf("NewStaticWorkerEligibility(%#v) succeeded", required)
		}
	}
}

func TestRouterExecutionContractAllowsDifferentResourceBudgets(t *testing.T) {
	at := time.Unix(1700000000, 0)
	required := ownership.WorkerCompatibility{DeploymentProfile: "standard", CapabilitiesDigest: "small", ExecutionContractDigest: "execution-v1"}
	eligibility, err := NewStaticWorkerEligibility(required)
	if err != nil {
		t.Fatal(err)
	}
	worker := readyWorker("worker", at)
	worker.CapabilitiesDigest = "large"
	worker.ExecutionContractDigest = "execution-v1"
	router := NewRouter(eligibility)
	if got, err := router.Select("query-group", []ownership.WorkerRegistration{worker}, at); err != nil || got.WorkerID != worker.WorkerID {
		t.Fatalf("same execution contract = (%+v, %v)", got, err)
	}
	worker.CapabilitiesDigest = "small"
	worker.ExecutionContractDigest = "execution-v2"
	if _, err := router.Select("query-group", []ownership.WorkerRegistration{worker}, at); err != ErrNoEligibleWorker {
		t.Fatalf("different execution contract with equal legacy digest = %v", err)
	}
}

func TestReconcilerPublishesRouterDecisionWithControlAuthority(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	authority := ownership.PublicationAuthority{
		Fence: execution.OwnerFence{
			QueryGroup: ownership.ControlLeaderIdentity, OwnerID: "control-1", OwnerEpoch: 3, LeaseToken: "leader-token",
		},
		Deadline: now.Add(time.Minute),
	}
	store := &fakeAssignmentStore{workers: []ownership.WorkerRegistration{{
		WorkerID: "worker-1", AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
		DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute),
	}}}
	reconciler, err := NewReconciler(NewRouter(nil), store)
	if err != nil {
		t.Fatalf("NewReconciler() error = %v", err)
	}
	record, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if record.DesiredWorkerID != "worker-1" || store.publishedWorker != "worker-1" || store.publishedAuthority != authority || store.expectedRevision != 0 {
		t.Fatalf("published record=%+v worker=%q authority=%+v", record, store.publishedWorker, store.publishedAuthority)
	}
}

func TestReconcilerKeepsReadyIncumbentWithoutRerunningRendezvous(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	authority := ownership.PublicationAuthority{
		Fence: execution.OwnerFence{
			QueryGroup: ownership.ControlLeaderIdentity, OwnerID: "control-1", OwnerEpoch: 3, LeaseToken: "leader-token",
		},
		Deadline: now.Add(time.Minute),
	}
	workers := []ownership.WorkerRegistration{readyWorker("worker-1", now), readyWorker("worker-2", now)}
	router := NewRouter(nil)
	rendezvous, err := router.Select("query-group-1", workers, now)
	if err != nil {
		t.Fatalf("Select() error = %v", err)
	}
	// The incumbent is the Worker Rendezvous would not pick, so a kept
	// Assignment proves the incumbent wins over a fresh Rendezvous pass.
	incumbent := "worker-1"
	if rendezvous.WorkerID == incumbent {
		incumbent = "worker-2"
	}
	current := ownership.AssignmentRecord{
		QueryGroup: "query-group-1", DesiredWorkerID: incumbent, AssignmentGeneration: 2, RecordRevision: 4,
		ControlEpoch: 2, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now.Add(-time.Minute),
	}
	store := &fakeAssignmentStore{workers: workers, current: current}
	reconciler, err := NewReconciler(router, store)
	if err != nil {
		t.Fatalf("NewReconciler() error = %v", err)
	}
	record, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now)
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if record != current || store.publishCalls != 0 {
		t.Fatalf("Reconcile(ready incumbent) record=%+v publishes=%d, want the current record and no publish", record, store.publishCalls)
	}
}

func TestReconcilerRerunsRendezvousWhenIncumbentIsNotReady(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	authority := ownership.PublicationAuthority{
		Fence: execution.OwnerFence{
			QueryGroup: ownership.ControlLeaderIdentity, OwnerID: "control-1", OwnerEpoch: 3, LeaseToken: "leader-token",
		},
		Deadline: now.Add(time.Minute),
	}
	current := ownership.AssignmentRecord{
		QueryGroup: "query-group-1", DesiredWorkerID: "worker-1", AssignmentGeneration: 2, RecordRevision: 4,
		ControlEpoch: 2, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now.Add(-time.Minute),
	}
	expired := readyWorker("worker-1", now)
	expired.ExpiresAt = now.Add(-time.Second)
	draining := readyWorker("worker-1", now)
	draining.AssignmentReadiness = ownership.WorkerDraining
	ineligible := readyWorker("worker-1", now)
	ineligible.DeploymentProfile = "standard"
	survivor := readyWorker("worker-2", now)
	survivor.DeploymentProfile = "large"
	for _, test := range []struct {
		name        string
		workers     []ownership.WorkerRegistration
		eligibility WorkerEligibility
	}{
		{name: "absent", workers: []ownership.WorkerRegistration{readyWorker("worker-2", now)}},
		{name: "expired", workers: []ownership.WorkerRegistration{expired, readyWorker("worker-2", now)}},
		{name: "draining", workers: []ownership.WorkerRegistration{draining, readyWorker("worker-2", now)}},
		{name: "ineligible", workers: []ownership.WorkerRegistration{ineligible, survivor}, eligibility: profileEligibility("large")},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeAssignmentStore{workers: test.workers, current: current}
			reconciler, err := NewReconciler(NewRouter(test.eligibility), store)
			if err != nil {
				t.Fatalf("NewReconciler() error = %v", err)
			}
			record, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now)
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			// The move names the worker it is taken from as the holder whose
			// session the publication reads.
			if record.DesiredWorkerID != "worker-2" || store.publishedWorker != "worker-2" || store.publishedHolder != "worker-1" ||
				store.expectedRevision != current.RecordRevision || store.publishCalls != 1 {
				t.Fatalf("Reconcile(%s incumbent) record=%+v published=%q revision=%d publishes=%d, want worker-2 at revision %d",
					test.name, record, store.publishedWorker, store.expectedRevision, store.publishCalls, current.RecordRevision)
			}
		})
	}
}

func readyWorker(workerID string, now time.Time) ownership.WorkerRegistration {
	return ownership.WorkerRegistration{
		WorkerID: workerID, AssignmentReadiness: ownership.WorkerReady, DependencyStatus: ownership.DependencyHealthy,
		DeploymentProfile: "standard", CapabilitiesDigest: "cap-v1", ExpiresAt: now.Add(time.Minute),
	}
}

type fakeAssignmentStore struct {
	publishedTimeline  uint64
	workers            []ownership.WorkerRegistration
	current            ownership.AssignmentRecord
	publishedWorker    string
	publishedHolder    string
	publishedAuthority ownership.PublicationAuthority
	expectedRevision   uint64
	publishCalls       int
	// holderKind is what every publication reports held the lease.
	holderKind ownership.HolderKind
}

type profileEligibility string

func (profile profileEligibility) Eligible(
	_ execution.QueryGroupIdentity,
	worker ownership.WorkerRegistration,
	_ time.Time,
) bool {
	return worker.DeploymentProfile == string(profile)
}

func (store *fakeAssignmentStore) ListReadyWorkers(
	context.Context, time.Time,
) ([]ownership.WorkerRegistration, ownership.ControlReadStats, error) {
	return append([]ownership.WorkerRegistration(nil), store.workers...),
		ownership.ControlReadStats{Keys: len(store.workers), RoundTrips: 1}, nil
}

// The batch answers from the same single current record the one-at-a-time
// read answers from, so a case written against either path sees the same
// store.
func (store *fakeAssignmentStore) ReadAssignments(
	_ context.Context,
	queryGroups []execution.QueryGroupIdentity,
) (map[execution.QueryGroupIdentity]ownership.AssignmentRecord, ownership.ControlReadStats, error) {
	found := make(map[execution.QueryGroupIdentity]ownership.AssignmentRecord, len(queryGroups))
	for _, queryGroup := range queryGroups {
		if store.current.QueryGroup == queryGroup {
			found[queryGroup] = store.current
		}
	}
	return found, ownership.ControlReadStats{Keys: len(queryGroups), RoundTrips: 1}, nil
}

// PublishAssignmentReporting is PublishAssignment with the holder this fake
// reports for it (holderKind, none when unset).
func (store *fakeAssignmentStore) PublishAssignmentReporting(ctx context.Context, authority ownership.PublicationAuthority, decision ownership.AssignmentDecision) (ownership.AssignmentRecord, ownership.HolderKind, error) {
	record, err := store.PublishAssignment(ctx, authority, decision)
	return record, store.holderKind, err
}

func (store *fakeAssignmentStore) PublishAssignment(
	_ context.Context,
	authority ownership.PublicationAuthority,
	decision ownership.AssignmentDecision,
) (ownership.AssignmentRecord, error) {
	store.publishedAuthority = authority
	store.publishedWorker = decision.DesiredWorkerID
	store.publishedHolder = decision.HolderWorkerID
	store.expectedRevision = decision.ExpectedRecordRevision
	store.publishedTimeline = decision.TimelineRecordRevision
	store.publishCalls++
	return ownership.AssignmentRecord{
		QueryGroup: decision.QueryGroup, DesiredWorkerID: decision.DesiredWorkerID, AssignmentGeneration: 1, RecordRevision: 1,
		ControlEpoch: authority.Fence.OwnerEpoch, PlacementReason: decision.PlacementReason, AssignedAt: decision.DecidedAt,
	}, nil
}

func (store *fakeAssignmentStore) ReadAssignment(
	context.Context,
	execution.QueryGroupIdentity,
) (ownership.AssignmentRecord, error) {
	if store.current.QueryGroup == "" {
		return ownership.AssignmentRecord{}, ownership.ErrAssignmentAbsent
	}
	return store.current, nil
}

type scriptedTimelines struct {
	revisions map[execution.QueryGroupIdentity]uint64
	asked     int
}

func (source *scriptedTimelines) TimelineRecordRevision(_ context.Context, queryGroup execution.QueryGroupIdentity) (uint64, error) {
	source.asked++
	return source.revisions[queryGroup], nil
}

// A placement names the Query Group's timeline revision; a record that
// already says it is not asked about again, and one that does not say gets
// one publish that says it and nothing else.
func TestAPlacementNamesTheTimelineRevisionAndARecordThatSaysItIsLeftAlone(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	authority := ownership.PublicationAuthority{
		Fence: execution.OwnerFence{
			QueryGroup: ownership.ControlLeaderIdentity, OwnerID: "control-1", OwnerEpoch: 3, LeaseToken: "leader-token",
		},
		Deadline: now.Add(time.Minute),
	}
	timelines := &scriptedTimelines{revisions: map[execution.QueryGroupIdentity]uint64{"query-group-1": 12}}
	store := &fakeAssignmentStore{workers: []ownership.WorkerRegistration{readyWorker("worker-1", now)}}
	reconciler, err := NewReconciler(NewRouter(nil), store)
	if err != nil {
		t.Fatal(err)
	}
	reconciler.WithTimelineRevisions(timelines)
	if _, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now); err != nil {
		t.Fatal(err)
	}
	if store.publishCalls != 1 || store.publishedTimeline != 12 {
		t.Fatalf("placement published %d time(s) naming timeline revision %d, want once naming 12", store.publishCalls, store.publishedTimeline)
	}

	// The record from before the field: kept worker, one publish that says
	// the revision, and no rendezvous rerun.
	current := ownership.AssignmentRecord{
		QueryGroup: "query-group-1", DesiredWorkerID: "worker-1", AssignmentGeneration: 2, RecordRevision: 4,
		ControlEpoch: 2, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now.Add(-time.Minute),
	}
	store = &fakeAssignmentStore{workers: []ownership.WorkerRegistration{readyWorker("worker-1", now)}, current: current}
	reconciler, _ = NewReconciler(NewRouter(nil), store)
	reconciler.WithTimelineRevisions(timelines)
	if _, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now); err != nil {
		t.Fatal(err)
	}
	if store.publishCalls != 1 || store.publishedTimeline != 12 || store.publishedWorker != "worker-1" || store.expectedRevision != 4 {
		t.Fatalf("a record that did not say got publishes=%d timeline=%d worker=%q expected=%d; want one publish naming 12 for the incumbent at revision 4",
			store.publishCalls, store.publishedTimeline, store.publishedWorker, store.expectedRevision)
	}

	// A record that says is not asked about and not published.
	current.TimelineRecordRevision = 12
	asked := timelines.asked
	store = &fakeAssignmentStore{workers: []ownership.WorkerRegistration{readyWorker("worker-1", now)}, current: current}
	reconciler, _ = NewReconciler(NewRouter(nil), store)
	reconciler.WithTimelineRevisions(timelines)
	if _, err := reconciler.Reconcile(context.Background(), authority, "query-group-1", now); err != nil {
		t.Fatal(err)
	}
	if store.publishCalls != 0 || timelines.asked != asked {
		t.Fatalf("a record that already says the revision got publishes=%d and %d more timeline reads; want neither",
			store.publishCalls, timelines.asked-asked)
	}
}

func TestOutputHandoffRequiresEvidence(t *testing.T) {
	at := time.Unix(1800000000, 0)
	now := at.Unix()
	const q = "piece"
	fail := ownership.OutputPath{FailedGroups: map[string]ownership.OutputFailure{q: {Since: now - 9, Failed: now - 5, FirstSlot: 600}}}
	good := ownership.OutputPath{ACK: now - 6, ACKSlot: 600}
	holder := readyWorker("source", at)
	holder.Output = map[string]ownership.OutputPath{"raw": fail}
	router := NewRouter(profileEligibility("standard"))
	peer := readyWorker("peer", at)
	peer.Output = map[string]ownership.OutputPath{"raw": good}
	t.Run("alone", func(t *testing.T) {
		if router.outputReplacement(q, holder, []ownership.WorkerRegistration{holder}, at, nil).WorkerID != "" {
			t.Fatal("moved without peer")
		}
	})
	for _, tc := range []struct {
		name string
		path ownership.OutputPath
		want string
	}{
		{"healthy", good, "peer"},
		{"opposite order", ownership.OutputPath{ACK: now - 10, ACKSlot: 600}, "peer"},
		{"old evidence", ownership.OutputPath{ACK: now - 10, ACKSlot: 540}, ""},
		{"common outage", fail, ""},
		{"old worker", ownership.OutputPath{}, ""},
		{"expired", ownership.OutputPath{ACK: now - 121, ACKSlot: 600}, ""},
		{"future", ownership.OutputPath{ACK: now + 1, ACKSlot: 600}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := peer
			w.Output = map[string]ownership.OutputPath{"raw": tc.path}
			got := router.outputReplacement(q, holder, []ownership.WorkerRegistration{holder, w}, at, nil)
			if got.WorkerID != tc.want {
				t.Fatalf("got %q", got.WorkerID)
			}
		})
	}
	for _, tc := range []string{"other group", "different format", "declined", "ineligible", "not enough room", "first attempt", "not ready"} {
		t.Run(tc, func(t *testing.T) {
			w, h, g := peer, holder, execution.QueryGroupIdentity(q)
			var projected *byteProjection
			switch tc {
			case "other group":
				g = "other"
			case "different format":
				w.Output = map[string]ownership.OutputPath{"other": good}
			case "declined":
				w.Declined = []ownership.DeclinedQueryGroup{{QueryGroup: q, Stage: "output"}}
			case "ineligible":
				w.DeploymentProfile = "wrong"
			case "not ready":
				w.AssignmentReadiness = ownership.WorkerDraining
			case "first attempt":
				v := ownership.OutputPath{FailedGroups: map[string]ownership.OutputFailure{q: {Since: now - 9, Failed: now - 9}}}
				h.Output = map[string]ownership.OutputPath{"raw": v}
			case "not enough room":
				projected = newByteProjection(map[execution.QueryGroupIdentity]string{q: h.WorkerID}, ByteReadings{Pool: map[string]uint64{w.WorkerID: 100}, Peak: map[execution.QueryGroupIdentity]uint64{q: 90}})
			}
			if router.outputReplacement(g, h, []ownership.WorkerRegistration{h, w}, at, projected).WorkerID != "" {
				t.Fatal("moved")
			}
		})
	}
	if !outputUnavailable(q, holder, at) || !outputUnavailable("other", holder, at) || outputUnavailable(q, holder, at.Add(11*time.Minute)) {
		t.Fatal("wrong return hold")
	}
}
