// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"

type PartialPolicy string

const (
	PartialRequiresFull           PartialPolicy = "REQUIRES_FULL"
	PartialProvableAbnormalOnly   PartialPolicy = "PROVABLE_ABNORMAL_ONLY"
	PartialEvidenceOmissionStable string        = "OMISSION_ONLY_RETURNED_RECORDS_STABLE"
)

type PartialProofRef struct {
	EvidenceKind    string
	EvidenceVersion uint32
	RuleID          string
	RuleVersion     uint32
	ProofDigest     string
}

type LevelPartialCapability struct {
	LevelID uint32
	Policy  PartialPolicy
	Proof   *PartialProofRef
}

func partialCapability(plan DuePlan, levelID uint32) (LevelPartialCapability, bool) {
	for _, capability := range plan.PartialCapabilities {
		if capability.LevelID == levelID {
			return capability, true
		}
	}
	return LevelPartialCapability{}, false
}

func partialEvidenceSupports(capability LevelPartialCapability, evidence *PartialEvidence) bool {
	return capability.Policy == PartialProvableAbnormalOnly && capability.Proof != nil && evidence != nil &&
		capability.Proof.EvidenceKind == evidence.Kind && capability.Proof.EvidenceVersion == evidence.Version &&
		evidence.EvidenceDigest != "" && evidence.OmissionOnly && evidence.ReturnedRecordsStable
}

// PartialPrimaryProvable is whether a series of plan whose PRIMARY input came
// back PARTIAL may be evaluated rather than set aside as incomplete (016
// B3b). Each Level of the Plan is asked by the bindings that affect it, as
// the result contract counts them (affectedBindingsOf): one PRIMARY, either
// whole or PARTIAL with evidence the Level is registered to prove an
// abnormal outcome from, and every other binding whole. At least one
// PRIMARY came back PARTIAL. inputs are the series' bindings.
func PartialPrimaryProvable(plan DuePlan, inputs []NamedInputBinding) bool {
	if plan.CompiledPlan == nil || plan.CompiledPlan.Levels().Len() == 0 {
		return false
	}
	partial := false
	for _, level := range plan.CompiledPlan.Levels().All() {
		levelID := level.Definition().LevelID
		capability, registered := partialCapability(plan, levelID)
		primaries := 0
		for _, binding := range affectedBindingsOf(inputs, plan.Identity, levelID) {
			if binding.Role == InputRolePrimary {
				primaries++
			}
			switch {
			case binding.Completeness == CompletenessFull && binding.Disposition == AccessAvailable:
			case binding.Role == InputRolePrimary && binding.Completeness == CompletenessPartial && registered &&
				partialEvidenceSupports(capability, binding.PartialEvidence):
				partial = true
			default:
				return false
			}
		}
		if primaries != 1 {
			return false
		}
	}
	return partial
}

// PartialGuardCompatible is whether the gap guard a provable PARTIAL round of
// plan runs under is one its proofs stand on (016 B3b): each proof needs the
// guard on its Level, before and after the round's events, to be held for
// the PARTIAL input itself (validateDegradedGuardCoverage), and a marker
// already open for a stronger reason folds the round's into it. So the
// Plan's marker is absent or cleared, or every scope it holds is held for
// QUERY_PARTIAL; a marker not loaded, unreadable or terminal is not.
func PartialGuardCompatible(plan DuePlan, gaps GapLoadResult) bool {
	snapshot, loaded := gaps.Find(plan.GapIdentity())
	if !loaded {
		return false
	}
	switch snapshot.Status {
	case GapMissing, GapClearedTombstone:
		return true
	case GapFound:
		for _, scope := range snapshot.Scopes {
			if scope.ReasonCode != ReasonCode(contract.ReasonQueryPartial) {
				return false
			}
		}
		return true
	}
	return false
}
