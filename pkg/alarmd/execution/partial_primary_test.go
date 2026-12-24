// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// provableProof is the proof the test Plan's Level registers.
var provableProof = execution.PartialProofRef{EvidenceKind: execution.PartialEvidenceOmissionStable, EvidenceVersion: 1,
	RuleID: "realtime_point_threshold", RuleVersion: 1, ProofDigest: strings.Repeat("e", 64)}

func provablePlan(t *testing.T, capabilities ...execution.LevelPartialCapability) execution.DuePlan {
	t.Helper()
	return execution.DuePlan{
		Identity:            planOf,
		CompiledPlan:        compiledPlanForTest(t),
		PartialCapabilities: capabilities,
	}
}

func provableCapability() execution.LevelPartialCapability {
	proof := provableProof
	return execution.LevelPartialCapability{LevelID: 5, Policy: execution.PartialProvableAbnormalOnly, Proof: &proof}
}

// planOf is the test Plan's identity, and consumer its Level 5's.
var (
	planOf   = execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	consumer = execution.ConsumerRef{Plan: planOf, LevelID: 5, HasLevel: true}
)

func partialPrimary() execution.NamedInputBinding {
	return execution.NamedInputBinding{Consumer: consumer, RequirementID: "main", DatasetName: "main", Role: execution.InputRolePrimary,
		Completeness: execution.CompletenessPartial, DataState: execution.DataStateData, Disposition: execution.AccessDegraded,
		ReasonCode: execution.ReasonCode(contract.ReasonQueryPartial),
		PartialEvidence: &execution.PartialEvidence{Kind: execution.PartialEvidenceOmissionStable, Version: 1,
			EvidenceDigest: strings.Repeat("d", 64), OmissionOnly: true, ReturnedRecordsStable: true}}
}

func wholeDependency() execution.NamedInputBinding {
	return execution.NamedInputBinding{Consumer: consumer, RequirementID: "history", DatasetName: "history", Role: execution.InputRoleAlgorithmDependency,
		Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Disposition: execution.AccessAvailable}
}

// A series whose PRIMARY came back PARTIAL is evaluated when every Level of
// its Plan is registered to prove an abnormal outcome from that input's
// evidence, every other input whole; and set aside as incomplete otherwise -
// a Level not so registered, one that requires the input whole, evidence
// missing, of another kind or not omission only and stable, a PRIMARY not
// PARTIAL but unavailable or whole, another input not whole, two PRIMARY of
// the one Level, a PRIMARY of another Plan's alone.
func TestAPartialPrimaryIsProvableOnlyWhenEveryLevelIsRegisteredForItsEvidence(t *testing.T) {
	if !execution.PartialPrimaryProvable(provablePlan(t, provableCapability()), []execution.NamedInputBinding{partialPrimary(), wholeDependency()}) {
		t.Fatal("a PARTIAL PRIMARY whose evidence every Level is registered for, beside a whole input: not provable")
	}
	requiresFull := provableCapability()
	requiresFull.Policy = execution.PartialRequiresFull
	noProof := provableCapability()
	noProof.Proof = nil
	otherKind := partialPrimary()
	otherKind.PartialEvidence.Kind = "OTHER"
	notOmissionOnly := partialPrimary()
	notOmissionOnly.PartialEvidence.OmissionOnly = false
	noEvidence := partialPrimary()
	noEvidence.PartialEvidence = nil
	unavailable := partialPrimary()
	unavailable.Completeness, unavailable.Disposition = execution.CompletenessUnavailable, execution.AccessUnavailable
	whole := partialPrimary()
	whole.Completeness, whole.Disposition, whole.PartialEvidence = execution.CompletenessFull, execution.AccessAvailable, nil
	otherPlans := partialPrimary()
	otherPlans.Consumer.Plan.StrategyID = "8"
	incompleteDependency := wholeDependency()
	incompleteDependency.Completeness, incompleteDependency.Disposition = execution.CompletenessPartial, execution.AccessDegraded
	for name, cell := range map[string]struct {
		plan   execution.DuePlan
		inputs []execution.NamedInputBinding
	}{
		"no Level registered":          {provablePlan(t), []execution.NamedInputBinding{partialPrimary()}},
		"a Level requiring it whole":   {provablePlan(t, requiresFull), []execution.NamedInputBinding{partialPrimary()}},
		"a Level registered no proof":  {provablePlan(t, noProof), []execution.NamedInputBinding{partialPrimary()}},
		"evidence of another kind":     {provablePlan(t, provableCapability()), []execution.NamedInputBinding{otherKind}},
		"evidence not omission only":   {provablePlan(t, provableCapability()), []execution.NamedInputBinding{notOmissionOnly}},
		"no evidence":                  {provablePlan(t, provableCapability()), []execution.NamedInputBinding{noEvidence}},
		"a PRIMARY unavailable":        {provablePlan(t, provableCapability()), []execution.NamedInputBinding{unavailable}},
		"a PRIMARY whole":              {provablePlan(t, provableCapability()), []execution.NamedInputBinding{whole}},
		"another input not whole":      {provablePlan(t, provableCapability()), []execution.NamedInputBinding{partialPrimary(), incompleteDependency}},
		"two PRIMARY":                  {provablePlan(t, provableCapability()), []execution.NamedInputBinding{partialPrimary(), partialPrimary()}},
		"another Plan's PRIMARY alone": {provablePlan(t, provableCapability()), []execution.NamedInputBinding{otherPlans}},
		"no input":                     {provablePlan(t, provableCapability()), nil},
	} {
		if execution.PartialPrimaryProvable(cell.plan, cell.inputs) {
			t.Errorf("%s: provable, want the series set aside as incomplete", name)
		}
	}
}

// A provable PARTIAL round runs under a guard its proofs can stand on only
// when the Plan's gap marker is missing or cleared, or holds its scopes for
// QUERY_PARTIAL; open for another reason, unreadable, terminal or not loaded,
// it cannot.
func TestAPartialRoundsGuardIsOneItsProofsStandOnOnlyWhenHeldForThePartial(t *testing.T) {
	plan := provablePlan(t, provableCapability())
	marker := func(status execution.GapLoadStatus, reasons ...string) execution.GapLoadResult {
		snapshot := execution.GapGuardSnapshot{Identity: plan.GapIdentity(), Status: status}
		for _, reason := range reasons {
			snapshot.Scopes = append(snapshot.Scopes, execution.GapScopeState{Status: execution.GapStatusGapped,
				ReasonCode: execution.ReasonCode(reason), RequiredFullSlots: 1})
		}
		return execution.GapLoadResult{Items: []execution.GapGuardSnapshot{snapshot}}
	}
	for name, cell := range map[string]struct {
		gaps execution.GapLoadResult
		want bool
	}{
		"missing":                 {marker(execution.GapMissing), true},
		"cleared":                 {marker(execution.GapClearedTombstone), true},
		"open for QUERY_PARTIAL":  {marker(execution.GapFound, contract.ReasonQueryPartial), true},
		"open for another reason": {marker(execution.GapFound, contract.ReasonQueryTimeout), false},
		"open for both":           {marker(execution.GapFound, contract.ReasonQueryPartial, contract.ReasonQueryTimeout), false},
		"unreadable":              {marker(execution.GapUnavailable), false},
		"terminal":                {marker(execution.GapTerminal), false},
		"not loaded":              {execution.GapLoadResult{}, false},
	} {
		if got := execution.PartialGuardCompatible(plan, cell.gaps); got != cell.want {
			t.Errorf("the Plan's marker %s: %v, want %v", name, got, cell.want)
		}
	}
}
