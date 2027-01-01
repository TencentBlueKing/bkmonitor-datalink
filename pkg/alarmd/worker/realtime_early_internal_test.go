// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

func earlyRoute(events map[string]execution.EarlyEventFact) execution.ProviderRouteFacts {
	return execution.ProviderRouteFacts{EarlyEvents: events}
}

// A Plan's primary queries hand the Slot the events written early for its
// records - each query's, its completion and its streamed binding alike -
// and whether any read the period PARTIAL; a dependency's query hands
// nothing (016 B5 section 3).
func TestAPrimaryQueryHandsTheSlotItsPlansEarlyEvents(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	var evidence queryAvailabilityEvidence
	evidence.observe(noDataBinding(plan, execution.InputRoleAlgorithmDependency), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessPartial, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"x": {EventID: "dependency"}})}, false, true)
	evidence.observe(noDataBinding(plan, execution.InputRolePrimary), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessFull, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}})}, false, true)
	if got := evidence.early[plan]; got.partial || !reflect.DeepEqual(got.events, map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}}) {
		t.Fatalf("after the primary's whole query %+v, want its one event, the period read whole", got)
	}
	evidence.observe(noDataBinding(plan, execution.InputRolePrimary), execution.PhysicalQueryCompletion{
		Completeness: execution.CompletenessPartial, RouteFacts: earlyRoute(map[string]execution.EarlyEventFact{"b": {EventID: "early-b"}})}, true, true)
	want := map[string]execution.EarlyEventFact{"a": {EventID: "early-a", SamePoint: true}, "b": {EventID: "early-b"}}
	if got := evidence.early[plan]; !got.partial || !reflect.DeepEqual(got.events, want) {
		t.Fatalf("after a PARTIAL primary query %+v, want %v and the period read PARTIAL", got, want)
	}
}

// Each record an event was written early for is held against the ABNORMAL
// event its record closed with: the same event matches; otherwise the
// record's point not the one judged says why first, then the period read
// PARTIAL, then no ABNORMAL at all, and another event id is other.
func TestAnEarlyEventIsHeldAgainstTheEventItsRecordClosedWith(t *testing.T) {
	early := planEarly{events: map[string]execution.EarlyEventFact{
		"same":      {EventID: "e-same", SamePoint: true},
		"other":     {EventID: "e-other", SamePoint: true},
		"absent":    {EventID: "e-absent", SamePoint: true},
		"moved":     {EventID: "e-moved"},
		"moved-too": {EventID: "e-moved-too"},
	}}
	written := map[string]string{"same": "e-same", "other": "e-another", "moved": "e-moved", "unrelated": "e-unrelated"}
	if got, want := earlyMismatches(early, written), map[string]uint64{
		observability.RealtimeEarlyMismatchOther: 1, observability.RealtimeEarlyMismatchClosingNotAbnormal: 1,
		observability.RealtimeEarlyMismatchLatePoint: 1,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read whole: %v, want %v", got, want)
	}
	early.partial = true
	if got, want := earlyMismatches(early, written), map[string]uint64{
		observability.RealtimeEarlyMismatchPeriodClosedPartial: 2, observability.RealtimeEarlyMismatchLatePoint: 1,
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("read PARTIAL: %v, want %v", got, want)
	}
	if got := earlyMismatches(planEarly{events: map[string]execution.EarlyEventFact{"same": {EventID: "e-same", SamePoint: true}}}, written); len(got) != 0 {
		t.Fatalf("every event matched: %v, want none", got)
	}
}

// Only a Plan whose output was written is held against its events written
// early, by the ABNORMAL events written for the series accepted, each
// record counted matched or mismatched; a Plan whose output was withheld
// wrote nothing to hold them against and reports nothing, and one that
// resumed series an earlier attempt applied is counted resumed, not
// held.
func TestOnlyAPlanWhoseOutputWasWrittenIsHeldAgainstItsEarlyEvents(t *testing.T) {
	written := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	withheld := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "8"}
	resumed := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "9"}
	heard, compared := map[string]uint64{}, map[string]uint64{}
	apply := &slotApply{coordinator: &SlotExecutionCoordinator{ports: Ports{
		ObserveRealtimeEarlyMismatches: func(reason string, records uint64) { heard[reason] += records },
		ObserveRealtimeEarlyCompared:   func(result string, records uint64) { compared[result] += records }}}}
	state := func(series string) execution.StateKeyIdentity {
		return execution.StateKeyIdentity{Plan: written, StateGeneration: "g", SeriesIdentityDigest: execution.SeriesIdentityDigest(series)}
	}
	event := func(record, id, kind string) contract.TriggerEventV1 {
		return contract.TriggerEventV1{EventID: id, EventKind: kind, RecordRef: contract.TriggerRecordRefV1{RecordID: record}}
	}
	apply.noteWrittenAbnormal(written, []execution.StateMutation{{Identity: state("a")}, {Identity: state("b")}},
		map[execution.StateKeyIdentity][]contract.TriggerEventV1{
			state("a"): {event("ra", "e-a", contract.TriggerEventAbnormal)},
			state("b"): {event("rb", "e-b", contract.TriggerEventRecovery)},
			state("c"): {event("rc", "e-c", contract.TriggerEventAbnormal)},
		})
	// A Plan that resumed series an earlier attempt applied wrote what it
	// wrote, but not the resumed series' events.
	apply.noteWrittenAbnormal(resumed, nil, nil)
	apply.noteEarlyResumed(resumed)
	query := queryAvailabilityEvidence{early: map[execution.PlanIdentity]planEarly{
		resumed:  {events: map[string]execution.EarlyEventFact{"rr": {EventID: "e-r", SamePoint: true}}},
		written:  {events: map[string]execution.EarlyEventFact{"ra": {EventID: "e-a", SamePoint: true}, "rb": {EventID: "e-b", SamePoint: true}, "rc": {EventID: "e-c", SamePoint: true}}},
		withheld: {events: map[string]execution.EarlyEventFact{"rw": {EventID: "e-w", SamePoint: true}}},
	}}
	apply.reportEarlyMismatches(query)
	// rb closed RECOVERY, rc was not accepted: neither is an ABNORMAL written.
	if want := map[string]uint64{observability.RealtimeEarlyMismatchClosingNotAbnormal: 2}; !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %v, want %v: the written Plan's two records closed without the event, nothing of the withheld one", heard, want)
	}
	// Every record held is counted by how, the resumed Plan's as resumed.
	if want := map[string]uint64{observability.RealtimeEarlyMatched: 1, observability.RealtimeEarlyMismatched: 2,
		observability.RealtimeEarlyResumed: 1}; !reflect.DeepEqual(compared, want) {
		t.Fatalf("compared %v, want %v", compared, want)
	}
}

type alertReceiptReader struct {
	failures, calls int
	reply           []string
}

func (r *alertReceiptReader) SelectAlerts(ctx context.Context, w execution.AlertWindow, offers []execution.AlertChoice, seal bool) ([]string, bool, error) {
	r.calls++
	if r.calls <= r.failures {
		return nil, false, errors.New("read unavailable")
	}
	return r.reply, false, nil
}

func TestPriorReceiptReadIsNotAColdMiss(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     int
		reply    []string
		want     []int64
		attempts int
	}{
		{"cold", 0, []string{"", ""}, []int64{0, 0}, 1},
		{"transient", 1, []string{"120", ""}, []int64{120, 0}, 2},
		{"persistent", 2, nil, nil, 2},
		{"short", 0, []string{"120"}, nil, 1},
		{"malformed", 0, []string{"120", "bad"}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &alertReceiptReader{failures: tc.fail, reply: tc.reply}
			got, err := readPeerReceipts(context.Background(), s, execution.AlertWindow{}, []execution.AlertChoice{{Fingerprint: "one", ReadACK: true}, {Fingerprint: "two", ReadACK: true}})
			if (err != nil) != (tc.want == nil) || !reflect.DeepEqual(got, tc.want) || s.calls != tc.attempts {
				t.Fatalf("receipts %v err %v attempts %d", got, err, s.calls)
			}
		})
	}
}

func TestAlertWindowQuietPieceRequiresACompleteDecision(t *testing.T) {
	due := noDataWiredPlan(t)
	due.RealtimeItem = &contract.RealtimeItemKey{}
	due.Shard = execution.SeriesHashShard(0, 2)
	due.CompiledPlan = noDataPreflightPlanWithRef(t, contract.StrategyRefV2{TenantID: "tenant", StrategyID: "7", Revision: "strategy-v1", SnapshotRevision: 7}, nil)
	req := execution.SlotExecutionRequest{Operation: execution.OperationNormal}
	req.Contract.Slot = execution.SlotIdentity{QueryGroup: "piece", EvaluationTime: 120}
	for _, row := range []struct {
		name        string
		q           queryAvailabilityEvidence
		disposition execution.PlanDisposition
		tail        string
		want        bool
	}{
		{"complete", queryAvailabilityEvidence{}, execution.PlanDecided, "", true},
		{"mixed", queryAvailabilityEvidence{}, execution.PlanDecided, contract.TriggerEventAbnormal, false},
		{"short", queryAvailabilityEvidence{short: true}, execution.PlanDecided, "", false},
		{"sliced", queryAvailabilityEvidence{sliced: true}, execution.PlanDecided, "", false},
		{"partial", queryAvailabilityEvidence{inPart: true}, execution.PlanDecided, "", false},
		{"unanswered", queryAvailabilityEvidence{unanswered: true}, execution.PlanDecided, "", false},
		{"retry", queryAvailabilityEvidence{}, execution.PlanRetryPending, "", false},
		{"degraded", queryAvailabilityEvidence{}, execution.PlanDecidedDegraded, "", false},
	} {
		t.Run(row.name, func(t *testing.T) {
			store := &alertReceiptReader{}
			c := &SlotExecutionCoordinator{ports: Ports{Admission: admitEverything{}, AlertWindows: store}}
			low := execution.StateEvaluation{Events: []contract.TriggerEventV1{{EventKind: contract.TriggerEventRecovery}}}
			p := execution.PlanEvaluationResult{Plan: due.Identity, Disposition: row.disposition, StateResults: []execution.StateEvaluation{low}}
			if row.tail != "" {
				p.StateResults = append(p.StateResults, execution.StateEvaluation{Events: []contract.TriggerEventV1{{EventKind: row.tail}}})
			}
			result := execution.EvaluationResult{Plans: []execution.PlanEvaluationResult{p}}
			declared, err := c.declareQuietPiece(context.Background(), req, []execution.DuePlan{due}, result, row.q, time.Now())
			if err != nil || declared != row.want || (store.calls == 1) != row.want || store.calls > 1 {
				t.Fatalf("declared %v calls %d error %v", declared, store.calls, err)
			}
			if row.want {
				c.budget.MaxRetainedBytes = 400
				c.reservations.retainedBytes = 300
				store.calls = 0
				declared, err = c.declareQuietPiece(context.Background(), req, []execution.DuePlan{due}, result, row.q, time.Now().Add(-time.Hour))
				if err != nil || !declared || store.calls != 1 {
					t.Fatalf("pressured piece should declare once without waiting: %v %v calls %d", declared, err, store.calls)
				}
				c.ports.Admission = &ledgerAdmission{refuse: errors.New("deactivated")}
				declared, err = c.declareQuietPiece(context.Background(), req, []execution.DuePlan{due}, result, row.q, time.Now())
				if err != nil || declared || store.calls != 1 {
					t.Fatalf("changed Plan did not fall back to normal activation handling: %v %v calls %d", declared, err, store.calls)
				}
			}

		})
	}
}

func TestAlertWindowARefusedOwnerCannotChooseAHigh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		begin, low bool
	}{
		{"stale", false, false}, {"deferred", true, false}, {"readOnly", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &ledgerAdmission{refuse: ownership.ErrStaleFence}
			p := &ledgerProgress{status: execution.ProgressStaleOwner}
			c := ledgerCoordinator(a, p)
			s := &alertReceiptReader{reply: []string{"high"}}
			c.ports.AlertWindows = s
			req := shadowRequest(execution.OperationNormal, 60)
			ctx, writes := withSlotWrites(context.Background(), c, req)
			if tc.begin {
				writes.deferBegin(execution.ProgressBeginRequest{})
			}
			id := execution.StateKeyIdentity{SeriesIdentityDigest: "x"}
			kind := contract.TriggerEventAbnormal
			if tc.low {
				kind = contract.TriggerEventRecovery
			}
			events := map[execution.StateKeyIdentity][]contract.TriggerEventV1{id: {{DedupeMD5: "alert", EventID: "high", EvaluationTime: 60, EventKind: kind}}}
			_, err := c.selectPieceAlerts(ctx, req.Contract.Slot, execution.AlertWindow{At: 60}, []execution.StateMutation{{Identity: id}}, events)
			if tc.low {
				if err != nil || p.begins+a.fenceChecks != 0 || s.calls != 1 {
					t.Fatalf("pure lookup: err %v calls %d owner checks %d begins %d", err, s.calls, a.fenceChecks, p.begins)
				}
				return
			}
			if !errors.Is(err, ownership.ErrStaleFence) || s.calls != 0 || a.fenceChecks+p.begins != 1 {
				t.Fatalf("err %v store calls %d owner checks %d begins %d", err, s.calls, a.fenceChecks, p.begins)
			}
		})
	}
}

func TestAlertWindowRefusedPieceLeavesNoSeal(t *testing.T) {
	due := noDataWiredPlan(t)
	due.RealtimeItem = &contract.RealtimeItemKey{}
	due.Shard = execution.SeriesHashShard(0, 2)
	due.CompiledPlan = noDataPreflightPlanWithRef(t, contract.StrategyRefV2{TenantID: "tenant", StrategyID: "7", Revision: "strategy-v1", SnapshotRevision: 7}, nil)
	for _, step := range []string{"empty", "supplement", "afterWrite", "beforeSequence", "begin", "declined", "admitted"} {
		t.Run(step, func(t *testing.T) {
			a := &ledgerAdmission{}
			p := &ledgerProgress{status: execution.ProgressStaleOwner}
			c := ledgerCoordinator(a, p)
			store := &alertReceiptReader{}
			c.ports.AlertWindows = store
			req := shadowRequest(execution.OperationNormal, 60)
			ctx, writes := withSlotWrites(context.Background(), c, req)
			want := ownership.ErrStaleFence
			switch step {
			case "supplement":
				ctx = context.Background()
			case "begin":
				writes.deferBegin(execution.ProgressBeginRequest{})
			case "afterWrite":
				if _, err := c.beforeWrite(ctx, true); err != nil {
					t.Fatal(err)
				}
			case "declined":
				marker := &execution.StageMarker{}
				marker.Begin(execution.SlotStageEvaluate)
				now := time.Unix(60, 0)
				marker.Extend(now, now)
				if _, _, ok := marker.Decline(now.Add(time.Second), 0); !ok {
					t.Fatal("not declined")
				}
				ctx = execution.WithStageMarker(ctx, marker)
				want = execution.ErrExecutionDeclined
			case "admitted":
				want = nil
			}
			if errors.Is(want, ownership.ErrStaleFence) {
				a.refuse = want
			}
			var err error
			if step == "beforeSequence" {
				low := execution.StateEvaluation{Events: []contract.TriggerEventV1{{EventKind: contract.TriggerEventRecovery}}}
				plan := execution.PlanEvaluationResult{Plan: due.Identity, Disposition: execution.PlanDecided, StateResults: []execution.StateEvaluation{low}}
				_, err = c.declareQuietPiece(ctx, req, []execution.DuePlan{due}, execution.EvaluationResult{Plans: []execution.PlanEvaluationResult{plan}}, queryAvailabilityEvidence{}, time.Now())
			} else {
				err = c.sealAlertPieces(ctx, req, []execution.DuePlan{due})
			}
			if !errors.Is(err, want) || want != nil && store.calls != 0 || want == nil && store.calls != 1 {
				t.Fatalf("got %v, want %v, store calls %d", err, want, store.calls)
			}
		})
	}
}
