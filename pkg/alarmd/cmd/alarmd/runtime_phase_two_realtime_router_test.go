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
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// routedSource is a source the router reads by, keeping the operations of the Slots it was asked to read.
type routedSource struct {
	mu   sync.Mutex
	read []execution.Operation
}

func (source *routedSource) Execute(_ context.Context, request execution.QueryExecutionRequest,
	_ execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.read = append(source.read, request.Operation)
	return execution.QueryExecutionCompletion{}, nil
}

func (source *routedSource) DimensionValues(context.Context, execution.QueryExecutionRequest, []string, int, time.Duration) (
	map[string][]string, error) {
	return map[string][]string{"host": {"listed"}}, nil
}

func (source *routedSource) reads() []execution.Operation {
	source.mu.Lock()
	defer source.mu.Unlock()
	return append([]execution.Operation(nil), source.read...)
}

// providerPlans resolves a group's Plan to one read by its query revision's provider, the case sets which, counting
// each resolve.
type providerPlans struct {
	mu       sync.Mutex
	realtime map[execution.QueryRevision]bool
	resolved int
	err      error
}

func (plans *providerPlans) ResolveFrozenPlan(_ context.Context, contractRef execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	plans.mu.Lock()
	defer plans.mu.Unlock()
	plans.resolved++
	if plans.err != nil {
		return access.FrozenPlan{}, plans.err
	}
	ref := execution.LogicalQueryRef(contractRef.QueryRevision)
	facts := execution.QueryPlanFacts{Provider: execution.ProviderUQ}
	if plans.realtime[contractRef.QueryRevision] {
		facts = execution.QueryPlanFacts{Provider: execution.ProviderRealtime, Realtime: &execution.RealtimeInputFacts{Topic: "t"}}
	}
	return access.FrozenPlan{Requirements: []execution.DataRequirement{{LogicalQueryRef: ref, Role: execution.InputRolePrimary}},
		QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{ref: facts}}, nil
}

func (plans *providerPlans) resolves() int {
	plans.mu.Lock()
	defer plans.mu.Unlock()
	return plans.resolved
}

// routerRig is a router over fake sources, keeping the groups it held and let go of.
type routerRig struct {
	router          *phaseTwoRealtimeRouter
	polled, periods *routedSource
	plans           *providerPlans
	mu              sync.Mutex
	held, released  []execution.QueryGroupIdentity
}

func newRouterRig(t *testing.T) *routerRig {
	t.Helper()
	rig := &routerRig{polled: &routedSource{}, periods: &routedSource{}, plans: &providerPlans{realtime: map[execution.QueryRevision]bool{}}}
	router, err := newPhaseTwoRealtimeRouter(rig.polled, rig.periods, rig.plans,
		func(_ context.Context, queryGroup execution.QueryGroupIdentity) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.held = append(rig.held, queryGroup)
		},
		func(_ context.Context, queryGroup execution.QueryGroupIdentity) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.released = append(rig.released, queryGroup)
		})
	if err != nil {
		t.Fatal(err)
	}
	rig.router = router
	return rig
}

func (rig *routerRig) read(t *testing.T, queryGroup execution.QueryGroupIdentity, revision execution.QueryRevision,
	operation execution.Operation) {
	t.Helper()
	request := execution.QueryExecutionRequest{Operation: operation, Contract: execution.FrozenExecutionContractRef{
		Slot: execution.SlotIdentity{QueryGroup: queryGroup, EvaluationTime: 1_788_000_060}, QueryRevision: revision}}
	if _, err := rig.router.Execute(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
}

func (rig *routerRig) heldAndReleased() ([]execution.QueryGroupIdentity, []execution.QueryGroupIdentity) {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	return append([]execution.QueryGroupIdentity(nil), rig.held...), append([]execution.QueryGroupIdentity(nil), rig.released...)
}

// A realtime Slot is read by the period source and holds its group; any other by the polled source, holding nothing.
// A group's Plan is resolved once a query revision - its provider is in it - and not once a read (016 B6 section 7b).
func TestTheQueryPortReadsARealtimeSlotByThePeriodSource(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.realtime["q-realtime"] = true
	for range 3 {
		rig.read(t, "realtime-group", "q-realtime", execution.OperationNormal)
		rig.read(t, "polled-group", "q-polled", execution.OperationNormal)
	}
	if got := rig.periods.reads(); len(got) != 3 {
		t.Fatalf("the period source read %d Slots, want the realtime group's 3", len(got))
	}
	if got := rig.polled.reads(); len(got) != 3 {
		t.Fatalf("the polled source read %d Slots, want the polled group's 3", len(got))
	}
	if got := rig.plans.resolves(); got != 2 {
		t.Fatalf("Plans resolved %d times, want once a group's revision", got)
	}
	held, released := rig.heldAndReleased()
	if !reflect.DeepEqual(held, []execution.QueryGroupIdentity{"realtime-group", "realtime-group", "realtime-group"}) || len(released) != 0 {
		t.Fatalf("held %v, released %v; want the realtime group asked to be held at each of its Slots", held, released)
	}
}

// A realtime group's supplement is the period source's, which refuses it, never the polled source's: a realtime input
// is not asked of the query service.
func TestARealtimeSupplementIsThePeriodSources(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.realtime["q-realtime"] = true
	rig.read(t, "realtime-group", "q-realtime", execution.OperationSupplement)
	if got := rig.periods.reads(); !reflect.DeepEqual(got, []execution.Operation{execution.OperationSupplement}) || len(rig.polled.reads()) != 0 {
		t.Fatalf("period source read %v, polled %v; want the supplement the period source's", got, rig.polled.reads())
	}
}

// A group whose query revision changes is resolved again; one that read realtime input and reads it no more is let
// go of, and read by the polled source from then on.
func TestAGroupNoLongerRealtimeIsLetGoOf(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.realtime["q1"] = true
	rig.read(t, "g", "q1", execution.OperationNormal)
	rig.read(t, "g", "q2", execution.OperationNormal)
	if got := rig.plans.resolves(); got != 2 {
		t.Fatalf("Plans resolved %d times, want once each revision", got)
	}
	_, released := rig.heldAndReleased()
	if !reflect.DeepEqual(released, []execution.QueryGroupIdentity{"g"}) || len(rig.polled.reads()) != 1 {
		t.Fatalf("released %v, polled read %d; want the group let go of and read polled", released, len(rig.polled.reads()))
	}
}

// A group's Plan the router cannot resolve is the polled source's to read, as every Slot was before the router: its
// own resolve says why, and nothing is remembered of the group.
func TestASlotWhosePlanIsUnresolvedIsReadAsBefore(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.err = errors.New("fixture: Plans unread")
	rig.read(t, "g", "q1", execution.OperationNormal)
	rig.plans.err = nil
	rig.plans.realtime["q1"] = true
	rig.read(t, "g", "q1", execution.OperationNormal)
	if len(rig.polled.reads()) != 1 || len(rig.periods.reads()) != 1 || rig.plans.resolves() != 2 {
		t.Fatalf("polled %d, periods %d, resolved %d; want the unresolved Slot read polled and the group resolved again",
			len(rig.polled.reads()), len(rig.periods.reads()), rig.plans.resolves())
	}
}

// A group forgotten - let go of here - is resolved again when it comes back, and its dimension values are the polled
// source's.
func TestAGroupForgottenIsResolvedAgain(t *testing.T) {
	rig := newRouterRig(t)
	rig.read(t, "g", "q1", execution.OperationNormal)
	rig.router.Forget("g")
	rig.read(t, "g", "q1", execution.OperationNormal)
	if got := rig.plans.resolves(); got != 2 {
		t.Fatalf("Plans resolved %d times, want again after the group was forgotten", got)
	}
	values, err := rig.router.DimensionValues(context.Background(), execution.QueryExecutionRequest{}, []string{"host"}, 1, time.Second)
	if err != nil || !reflect.DeepEqual(values, map[string][]string{"host": {"listed"}}) {
		t.Fatalf("DimensionValues = %v, %v; want the polled source's", values, err)
	}
}

// A realtime Slot's contract is shown to the early judge as the Slot is read, so a group frozen for other revisions is
// judged early by its Plans as they are frozen now from its next point on (016 B6 section 7b); a polled Slot's is not.
func TestARealtimeSlotsContractIsShownToTheEarlyJudge(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.realtime["q-realtime"] = true
	var shown []execution.FrozenExecutionContractRef
	rig.router.contracts = func(_ context.Context, contract execution.FrozenExecutionContractRef) {
		shown = append(shown, contract)
	}
	rig.read(t, "realtime-group", "q-realtime", execution.OperationNormal)
	rig.read(t, "polled-group", "q-polled", execution.OperationNormal)
	if len(shown) != 1 || shown[0].Slot.QueryGroup != "realtime-group" || shown[0].QueryRevision != "q-realtime" {
		t.Fatalf("shown %+v, want the realtime Slot's contract alone", shown)
	}
}

// shownContracts is an early judge keeping the contracts it is shown, and the groups it is told to forget.
type shownContracts struct {
	groups    []execution.QueryGroupIdentity
	contracts []execution.FrozenExecutionContractRef
	forgotten []execution.QueryGroupIdentity
}

func (shown *shownContracts) Forget(queryGroup execution.QueryGroupIdentity) {
	shown.forgotten = append(shown.forgotten, queryGroup)
}

// realtimeBound is a realtime input bound to a bundle whose Runner table holds queryGroup under realtime lifecycle,
// and to judge as its early judge.
func realtimeBound(realtime *phaseTwoRealtime, queryGroup execution.QueryGroupIdentity, lifecycle realtimeruntime.Lifecycle,
	judge earlyContracts) {
	realtime.bundle.Store(&phaseTwoWorkerBundle{runners: map[execution.QueryGroupIdentity]*phaseTwoQueryGroupLifecycle{
		queryGroup: {realtime: lifecycle}}})
	realtime.early.Store(&earlyContractsBox{judge: judge})
}

func (shown *shownContracts) SlotContract(queryGroup execution.QueryGroupIdentity, contract execution.FrozenExecutionContractRef) {
	shown.groups = append(shown.groups, queryGroup)
	shown.contracts = append(shown.contracts, contract)
}

// The realtime input shows a Slot's contract to its early judge once one is bound to it - as the realtime input
// starts - and to none before; and only a Slot of the lifecycle its group is held under now, as a realtime Slot holds
// its group (holdRealtime): a Slot of the lifecycle before, still running as the group was taken again here, or one
// read by no lifecycle, would have the judge let go of the group's period's Slot, and take the revisions it was read
// with as the group's, its points read again until a Slot of the group's own came.
func TestTheEarlyJudgeIsShownASlotsContractOnceBoundAndOfItsLifecycle(t *testing.T) {
	realtime := &phaseTwoRealtime{}
	contract := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "realtime-group",
		EvaluationTime: 1_788_000_060}, QueryRevision: "q-realtime"}
	current := realtimeruntime.WithLifecycle(context.Background(), 7)
	realtime.showEarlyContract(current, contract)
	judge := &shownContracts{}
	realtimeBound(realtime, "realtime-group", 7, judge)
	realtime.showEarlyContract(realtimeruntime.WithLifecycle(context.Background(), 6), contract)
	realtime.showEarlyContract(context.Background(), contract)
	realtime.showEarlyContract(current, contract)
	if !reflect.DeepEqual(judge.groups, []execution.QueryGroupIdentity{"realtime-group"}) ||
		!reflect.DeepEqual(judge.contracts, []execution.FrozenExecutionContractRef{contract}) {
		t.Fatalf("the judge shown %v %+v, want the Slot's contract once, under its group, of its current lifecycle", judge.groups,
			judge.contracts)
	}
}

// A group let go of is forgotten by the realtime input's query port and by its early judge alike.
func TestARealtimeGroupLetGoOfIsForgottenByItsEarlyJudge(t *testing.T) {
	rig := newRouterRig(t)
	rig.plans.realtime["q-realtime"] = true
	periods, err := realtimeperiod.NewSource(realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{}), realtimeperiod.SourceConfig{
		Plans: rig.plans, Progress: struct{ realtimeperiod.TopicProgress }{}, Channels: struct{ realtimeperiod.ChannelStates }{}})
	if err != nil {
		t.Fatal(err)
	}
	realtime := &phaseTwoRealtime{router: rig.router, periods: periods}
	judge := &shownContracts{}
	realtimeBound(realtime, "realtime-group", 7, judge)
	rig.read(t, "realtime-group", "q-realtime", execution.OperationNormal)
	realtime.forget("realtime-group")
	rig.read(t, "realtime-group", "q-realtime", execution.OperationNormal)
	if !reflect.DeepEqual(judge.forgotten, []execution.QueryGroupIdentity{"realtime-group"}) {
		t.Fatalf("the judge told to forget %v, want the group let go of", judge.forgotten)
	}
	if got := rig.plans.resolves(); got != 2 {
		t.Fatalf("Plans resolved %d times, want the group forgotten by the query port too and resolved again", got)
	}
}
