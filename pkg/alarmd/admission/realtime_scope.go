// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package admission

import (
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// RealtimeScope is a realtime item's space filter (contract.RealtimeItemV2.Scope, 016 B15), compiled once for its
// Plan: the groups by the set of labels they name, each set with the values its groups require, so a point is
// judged by one lookup a set of labels - one, for a route of one shape - and not group by group.
type RealtimeScope struct {
	sets []realtimeScopeSet
}

type realtimeScopeSet struct {
	keys   []string
	values map[string]struct{}
}

// NewRealtimeScope compiles groups, nil for none: no filter passes every point.
func NewRealtimeScope(groups [][]contract.RealtimeConditionV2) (*RealtimeScope, error) {
	if err := contract.ValidateRealtimeScope(groups); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	scope := &RealtimeScope{}
	at := map[string]int{}
	for _, group := range groups {
		keys, values := make([]string, len(group)), make([]string, len(group))
		for index, condition := range group {
			keys[index], values[index] = condition.Key, condition.Values[0]
		}
		name := scopeTuple(keys)
		index, seen := at[name]
		if !seen {
			index = len(scope.sets)
			at[name] = index
			scope.sets = append(scope.sets, realtimeScopeSet{keys: keys, values: map[string]struct{}{}})
		}
		scope.sets[index].values[scopeTuple(values)] = struct{}{}
	}
	return scope, nil
}

// Decides is whether a point, or a no-data group, whose labels dimension reads is in scope, and whether its labels
// decide it at all: they do when they carry every label of some group of the filter, and it is in scope when it
// passes one group whose labels it carries - a whole group matched, never values of different groups taken
// together. One that carries the labels of no group is not decided: a point turned away for it, a no-data group
// judged as before. No filter is every point in scope.
func (scope *RealtimeScope) Decides(dimension func(key string) (string, bool)) (in, decided bool) {
	if scope == nil {
		return true, true
	}
	for _, set := range scope.sets {
		values := make([]string, len(set.keys))
		carried := true
		for index, key := range set.keys {
			value, found := dimension(key)
			if !found {
				carried = false
				break
			}
			values[index] = value
		}
		if !carried {
			continue
		}
		decided = true
		if _, in := set.values[scopeTuple(values)]; in {
			return true, true
		}
	}
	return false, decided
}

func scopeTuple(parts []string) string {
	quoted := make([]string, len(parts))
	for index, part := range parts {
		quoted[index] = strconv.Quote(part)
	}
	return strings.Join(quoted, ",")
}
