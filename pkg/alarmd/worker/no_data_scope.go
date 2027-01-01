// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
)

// noDataScopeOf is the space filter a realtime Plan's no-data groups are judged under (016 B15): its item's, nil for a
// polled Plan, whose answer the unified query already filtered, and for an item read under none.
func noDataScopeOf(due execution.DuePlan) *admission.RealtimeScope {
	item := due.CompiledPlan.Realtime()
	if item == nil || len(item.Scope) == 0 {
		return nil
	}
	scope, err := admission.NewRealtimeScope(item.Scope)
	if err != nil {
		// The compiled Plan was validated with its scope; one that does not compile here is judged as before.
		return nil
	}
	return scope
}

// outOfScope is whether a remembered group is one the Plan's space filter no longer reads: its dimensions carry the
// labels of a group of the filter and pass none. Such a group is judged as a host of another business is - not
// expected, its open absence closed - rather than reported absent for points the filter turns away. A group whose
// dimensions carry the labels of no group of the filter whole is not decided and is judged as before: its history is
// the known limit of a filter narrowed on a table no host label marks (b15 section 8).
func outOfScope(scope *admission.RealtimeScope, groupKey string) bool {
	if scope == nil {
		return false
	}
	group, ok := nodata.ParseGroupKey(groupKey)
	if !ok {
		return false
	}
	dimensions := group.Dimensions()
	in, decided := scope.Decides(func(key string) (string, bool) {
		for _, dimension := range dimensions {
			if dimension.Name == key {
				return dimension.Value, true
			}
		}
		return "", false
	})
	return decided && !in
}
