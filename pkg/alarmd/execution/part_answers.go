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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// AnsweredInPart is whether a query's answer is the part of it the storage
// had: its own word that some of it is missing, with nothing said of what. A
// realtime read's PARTIAL says what is missing (PartialEvidence), and is
// judged by that.
func (completion PhysicalQueryCompletion) AnsweredInPart() bool {
	return completion.Completeness == CompletenessPartial && completion.PartialEvidence == nil
}

// JudgedInPart is the binding as a Plan that judges what the storage answered
// in part reads it: the records that came, whole and available to it, and
// AnsweredInPart beside them. Only a primary read from a query is judged so:
// what is compared with has to be whole, and any other binding is left as it
// is.
func (binding NamedInputBinding) JudgedInPart() NamedInputBinding {
	if binding.Role != InputRolePrimary || binding.Completeness != CompletenessPartial || binding.PartialEvidence != nil {
		return binding
	}
	binding.Completeness, binding.Disposition, binding.AnsweredInPart = CompletenessFull, AccessAvailable, true
	binding.ReasonCode = ReasonCode("")
	return binding
}

// ShortOfWhole is whether binding holds less than its query should have
// answered: it did not complete, or completed in part.
func (binding NamedInputBinding) ShortOfWhole() bool {
	return binding.Completeness != CompletenessFull || binding.AnsweredInPart
}

// inPartProjection reports whether binding is a PARTIAL completion's as
// JudgedInPart leaves it.
func inPartProjection(binding NamedInputBinding, completion PhysicalQueryCompletion) bool {
	return binding.AnsweredInPart && completion.AnsweredInPart() && binding.Role == InputRolePrimary &&
		binding.Completeness == CompletenessFull && binding.PartialEvidence == nil &&
		(binding.DataState == completion.DataState ||
			binding.DataState == DataStateEmpty && binding.Dataset != nil && binding.Dataset.Len() == 0 && binding.View != nil && binding.View.Len() == 0)
}

// ReasonAnsweredInPart is the reason a Plan's round carries that was judged on
// a part.
const ReasonAnsweredInPart = ReasonCode(contract.ReasonQueryPartial)
