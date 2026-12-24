// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// SlotInput is what a realtime group's Slot reads, as the period source reads it as the Slot closes its period: the
// start of that period, the group's realtime input, and each Plan's realtime facts. The point stream holds the group by
// it (016 B6): the period its takeover's replay begins at, the topic its points are read from, and the facts each
// Plan's points are filed by - from the code the period is closed by, so the two cannot read the Slot apart.
type SlotInput struct {
	PeriodStart int64
	Input       execution.RealtimeInputFacts
	Facts       map[execution.PlanIdentity]execution.QueryPlanFacts
}

// ReadsRealtime is whether frozen is a realtime group's Slot: a primary requirement read from a realtime input. A
// group whose Slot reads none is a queried one, and nothing of the point stream is its.
func ReadsRealtime(frozen access.FrozenPlan) bool {
	for _, requirement := range frozen.Requirements {
		facts, found := frozen.QueryFacts[requirement.LogicalQueryRef]
		if found && requirement.Role == execution.InputRolePrimary && facts.Provider == execution.ProviderRealtime &&
			facts.Realtime != nil {
			return true
		}
	}
	return false
}

// SlotInputOf is the input of the Slot contractRef freezes frozen for, refused where the period source would refuse
// to close its period: a requirement not read from a realtime input, one that is not primary, two that read apart, a
// window that is not one period on the minute, or a Plan frozen without its item.
func SlotInputOf(contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) (SlotInput, error) {
	period, err := slotPeriod(contractRef, frozen)
	if err != nil {
		return SlotInput{}, err
	}
	return SlotInput{PeriodStart: period.start, Input: period.input, Facts: period.facts}, nil
}
