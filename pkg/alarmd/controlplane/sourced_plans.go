// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"

// sourcedPlansOf is the Plans of a Segment's activation records whose
// activation names their piece's sources, each by the cutover they were named
// at, by PlanKey; none listed, not nil, where no record names any.
func sourcedPlansOf(records []PlanActivationRecord) *execution.PlansSourced {
	sourced := &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{}}
	for _, record := range records {
		if sources := record.Fact.Selected.ShardSources; sources != nil {
			sourced.Plans = append(sourced.Plans, execution.PlanSourcesFrom{Plan: record.Fact.Key(), From: sources.From})
		}
	}
	execution.SortPlanSourcesFrom(sourced.Plans)
	return sourced
}
