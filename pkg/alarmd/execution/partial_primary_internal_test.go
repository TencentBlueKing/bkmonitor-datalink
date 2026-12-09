// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// Every Level of the Plan is asked, not its first alone, each by the
// PRIMARY it reads: a Plan of two Levels, each reading a PRIMARY of its own
// come back PARTIAL, is provable with both registered and not with one of
// them; and a Level whose PRIMARY came back whole asks nothing of it.
func TestAPartialPrimaryIsProvableOnlyWhenEachOfItsLevelsIsRegistered(t *testing.T) {
	compiled := compiledPlanForContractTest(t, func(plan *contract.EvaluationPlanV2) {
		second := plan.StrategyIR.Levels[0]
		second.Definition = contract.LevelDefinitionV2{LevelID: 6, Priority: 2}
		plan.StrategyIR.Levels = append(plan.StrategyIR.Levels, second)
	})
	if compiled.Levels().Len() != 2 {
		t.Fatalf("fixture: %d Levels compiled, want 2", compiled.Levels().Len())
	}
	registered := func(levelID uint32) LevelPartialCapability {
		return LevelPartialCapability{LevelID: levelID, Policy: PartialProvableAbnormalOnly, Proof: &PartialProofRef{
			EvidenceKind: PartialEvidenceOmissionStable, EvidenceVersion: 1, RuleID: "realtime_point_threshold", RuleVersion: 1,
			ProofDigest: strings.Repeat("e", 64)}}
	}
	identity := PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}
	primaryOf := func(levelID uint32) NamedInputBinding {
		return NamedInputBinding{Consumer: ConsumerRef{Plan: identity, LevelID: levelID, HasLevel: true},
			RequirementID: "main", DatasetName: "main", Role: InputRolePrimary,
			Completeness: CompletenessPartial, DataState: DataStateData, Disposition: AccessDegraded,
			ReasonCode: ReasonCode(contract.ReasonQueryPartial),
			PartialEvidence: &PartialEvidence{Kind: PartialEvidenceOmissionStable, Version: 1, EvidenceDigest: strings.Repeat("d", 64),
				OmissionOnly: true, ReturnedRecordsStable: true}}
	}
	primary := []NamedInputBinding{primaryOf(5), primaryOf(6)}
	plan := func(capabilities ...LevelPartialCapability) DuePlan {
		return DuePlan{Identity: identity, CompiledPlan: compiled, PartialCapabilities: capabilities}
	}
	if !PartialPrimaryProvable(plan(registered(5), registered(6)), primary) {
		t.Fatal("both Levels registered, each reading a PRIMARY of its own: not provable")
	}
	if PartialPrimaryProvable(plan(registered(5)), primary) || PartialPrimaryProvable(plan(registered(6)), primary) {
		t.Fatal("one of the two Levels registered: provable, want the series set aside as incomplete")
	}
	whole := primaryOf(6)
	whole.Completeness, whole.Disposition, whole.ReasonCode, whole.PartialEvidence = CompletenessFull, AccessAvailable, "", nil
	if !PartialPrimaryProvable(plan(registered(5)), []NamedInputBinding{primaryOf(5), whole}) {
		t.Fatal("the Level whose PRIMARY came back whole asked for a registration: not provable")
	}
}
