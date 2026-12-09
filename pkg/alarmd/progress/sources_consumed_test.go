// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package progress

import (
	"context"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

var (
	sourcedPlanA = execution.PlanKey{PlanIdentity: execution.PlanIdentity{TenantID: "t", BusinessID: "2", StrategyID: "1"}, ShardIndex: 1}
	sourcedPlanB = execution.PlanKey{PlanIdentity: execution.PlanIdentity{TenantID: "t", BusinessID: "2", StrategyID: "2"}, ShardIndex: 1}
)

// sourcesHarness commits rounds of one Query Group saying what they say of its Plans' sources.
type sourcesHarness struct {
	t        *testing.T
	fake     *controlFake
	store    *Store
	identity execution.ProgressIdentity
	fence    execution.OwnerFence
}

func newSourcesHarness(t *testing.T) *sourcesHarness {
	t.Helper()
	fake := &controlFake{missing: true}
	return &sourcesHarness{t: t, fake: fake, store: mustStore(t, fake), identity: execution.ProgressIdentity{QueryGroup: "q"},
		fence: execution.OwnerFence{QueryGroup: "q", OwnerID: "worker", OwnerEpoch: 1, LeaseToken: "lease"}}
}

// commit commits the round at slot, a full one saying sources of its Plans, or one skipped before its query - which
// says nothing of them - when queryFree is set.
func (h *sourcesHarness) commit(slot execution.EvaluationTime, queryFree bool, sources *execution.SlotSourcesFact) error {
	completion := execution.SlotCompletion{Contract: progressContractAt(slot), Kind: execution.CompletionFull,
		Primary: &execution.PrimaryInputFact{Completeness: execution.CompletenessFull, DataState: execution.DataStateData},
		Result:  observability.ResultSuccess, Sources: sources}
	if queryFree {
		completion.Kind, completion.Primary = execution.CompletionGapSkipped, nil
		completion.Result, completion.ReasonCode = observability.ResultDegraded, execution.ReasonCode(contract.ReasonGapSkipped)
	}
	result, err := h.store.CommitProgress(context.Background(), execution.ProgressCommitRequest{
		Identity: h.identity, OwnerFence: h.fence, ExpectedNextSlot: slot, Completion: completion})
	if err == nil && result.Status != execution.ProgressCommitted {
		h.t.Fatalf("CommitProgress at %d = %+v, want committed", slot, result)
	}
	return err
}

// consumed has the group's record list want as the Plans that consumed their sources.
func (h *sourcesHarness) consumed(step string, want []execution.PlanSourcesFrom) {
	h.t.Helper()
	loaded, err := h.store.LoadProgress(context.Background(), h.identity)
	if err != nil || loaded.Progress == nil {
		h.t.Fatalf("LoadProgress(%s) = (%+v, %v)", step, loaded, err)
	}
	if !reflect.DeepEqual(loaded.Progress.SourcesConsumed, want) {
		h.t.Fatalf("%s: consumed %+v, want %+v", step, loaded.Progress.SourcesConsumed, want)
	}
}

// Progress keeps which of the group's Plans consumed their pieces' sources, by the cutover the sources were named at,
// across commits: a round says which it consumed, and of every Plan whose activation names sources, due or not. An
// entry goes when its Plan's activation no longer names those sources - named at another cutover, or none at all - and
// stays through a round that says nothing of sources, skipped before its query or past pruned Slots.
func TestProgressKeepsWhichPlansConsumedTheirSourcesWhileTheirActivationNamesThem(t *testing.T) {
	h := newSourcesHarness(t)
	a, b := execution.PlanSourcesFrom{Plan: sourcedPlanA, From: 60}, execution.PlanSourcesFrom{Plan: sourcedPlanB, From: 60}
	steps := []struct {
		name      string
		queryFree bool
		sources   *execution.SlotSourcesFact
		want      []execution.PlanSourcesFrom
	}{
		{"the first consumed its sources, the second not yet", false,
			&execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{a, b}, Consumed: []execution.PlanSourcesFrom{a}},
			[]execution.PlanSourcesFrom{a}},
		{"the second consumed its own: both kept", false,
			&execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{a, b}, Consumed: []execution.PlanSourcesFrom{b}},
			[]execution.PlanSourcesFrom{a, b}},
		{"a round skipped before its query says nothing of sources", true, nil, []execution.PlanSourcesFrom{a, b}},
		{"the second's sources named again at another cutover", false,
			&execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{a, {Plan: sourcedPlanB, From: 240}}, Consumed: []execution.PlanSourcesFrom{}},
			[]execution.PlanSourcesFrom{a}},
	}
	for index, step := range steps {
		if err := h.commit(execution.EvaluationTime(60*(index+1)), step.queryFree, step.sources); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		h.consumed(step.name, step.want)
	}
	if result, err := h.store.SkipPrunedRange(context.Background(), execution.ProgressSkipPrunedRequest{Identity: h.identity,
		OwnerFence: h.fence, ExpectedNextSlot: 300, ResumeAt: 600}); err != nil || result.Status != execution.ProgressCommitted {
		t.Fatalf("SkipPrunedRange() = (%+v, %v)", result, err)
	}
	h.consumed("past pruned Slots", []execution.PlanSourcesFrom{a})
	if err := h.commit(600, false, &execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{}, Consumed: []execution.PlanSourcesFrom{}}); err != nil {
		t.Fatal(err)
	}
	h.consumed("an activation naming no sources", nil)
}

// A round's word on sources is refused out of its shape: a Plan consumed that its activation does not name sources
// for, or names at another cutover; either list out of PlanKey order or naming a Plan twice; or any word at all from a
// round skipped before its query, which applied no Plan. A record listing its consumed Plans out of order does not load.
func TestProgressRefusesAWordOnSourcesOutOfItsShape(t *testing.T) {
	a, b := execution.PlanSourcesFrom{Plan: sourcedPlanA, From: 60}, execution.PlanSourcesFrom{Plan: sourcedPlanB, From: 60}
	for name, sources := range map[string]execution.SlotSourcesFact{
		"consumed, not sourced":       {Sourced: []execution.PlanSourcesFrom{a}, Consumed: []execution.PlanSourcesFrom{b}},
		"consumed at another cutover": {Sourced: []execution.PlanSourcesFrom{a}, Consumed: []execution.PlanSourcesFrom{{Plan: sourcedPlanA, From: 120}}},
		"sourced out of order":        {Sourced: []execution.PlanSourcesFrom{b, a}, Consumed: []execution.PlanSourcesFrom{}},
		"sourced twice":               {Sourced: []execution.PlanSourcesFrom{a, a}, Consumed: []execution.PlanSourcesFrom{}},
		"consumed out of order":       {Sourced: []execution.PlanSourcesFrom{a, b}, Consumed: []execution.PlanSourcesFrom{b, a}},
		"sourced at no cutover":       {Sourced: []execution.PlanSourcesFrom{{Plan: sourcedPlanA}}, Consumed: []execution.PlanSourcesFrom{}},
	} {
		h := newSourcesHarness(t)
		if err := h.commit(60, false, &sources); err == nil {
			t.Errorf("%s: committed", name)
		}
	}
	h := newSourcesHarness(t)
	if err := h.commit(60, true, &execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{}, Consumed: []execution.PlanSourcesFrom{}}); err == nil {
		t.Errorf("a round skipped before its query committed a word on sources")
	}
	h = newSourcesHarness(t)
	if err := h.commit(60, false, &execution.SlotSourcesFact{Sourced: []execution.PlanSourcesFrom{a, b}, Consumed: []execution.PlanSourcesFrom{a}}); err != nil {
		t.Fatal(err)
	}
	stored, err := decode(h.fake.value)
	if err != nil {
		t.Fatal(err)
	}
	stored.SourcesConsumed = []execution.PlanSourcesFrom{b, a}
	if h.fake.value, err = encodeValidated(stored); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.LoadProgress(context.Background(), h.identity); err == nil {
		t.Errorf("a record listing its consumed Plans out of order loaded")
	}
}
