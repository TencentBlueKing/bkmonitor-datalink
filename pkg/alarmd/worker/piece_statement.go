// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"

// openTakenUpScopes is statement, a Plan's gap statement this round, with
// every hole the Plan took up from its piece's sources opened in its first
// mutation where the statement names it nowhere (016 B9 6.1).
//
// The store applies a statement over the marker it holds, not over the one
// the round stood under: a piece's first statement lands on its own marker,
// none or an older one, and a round short of whole names only the scopes it
// was short of. Unopened, the holes it took up would be gone - and its own
// marker, newer than its sources from then on, would never read them again.
// So each is opened GAPPED, with the Required and reason it was taken up
// with: a WARMING one too, since a warmup would count this round, short of
// whole, as a full Slot - later release, never earlier. A scope over the
// whole Plan does not stand for a Level's: its Required may be shorter. A
// whole round's recovery names every scope it stood under, and is left as it
// is; so is any statement of a Plan that took up no hole.
func (apply *slotApply) openTakenUpScopes(due execution.DuePlan, statement []execution.PlanGapMutation) ([]execution.PlanGapMutation, error) {
	if len(statement) == 0 {
		return statement, nil
	}
	snapshot, found := apply.loadedGaps.Find(due.GapIdentity())
	if !found || snapshot.PieceSources == nil || !snapshot.PieceSources.Held {
		return statement, nil
	}
	named := make(map[execution.GapScope]bool)
	for _, mutation := range statement {
		for _, scope := range mutation.Scopes {
			named[scope.Scope] = true
		}
	}
	first := statement[0]
	opened := false
	for _, held := range snapshot.Scopes {
		if named[held.Scope] {
			continue
		}
		first.Scopes = append(first.Scopes, execution.GapScopeMutation{Scope: held.Scope, Kind: execution.GapOpen,
			ReasonCode: held.ReasonCode, RequiredFullSlots: held.RequiredFullSlots})
		opened = true
	}
	if !opened {
		return statement, nil
	}
	first.MutationDigest = ""
	rebuilt, err := execution.BuildPlanGapMutation(first)
	if err != nil {
		return nil, err
	}
	statement = append([]execution.PlanGapMutation{rebuilt}, statement[1:]...)
	return statement, nil
}
