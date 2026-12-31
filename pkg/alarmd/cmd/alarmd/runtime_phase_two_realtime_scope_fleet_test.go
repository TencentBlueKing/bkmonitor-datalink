// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"strconv"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// The fleet names, by realtime Query Group, the points its space filter turned away (016 B15): a group whose points
// carried none of the filter's labels first - the stream not carrying what the route filters on - then the most, at
// most fleet.RealtimeScopeRejectedListed of how many groups there are.
func TestTheFleetNamesTheGroupsWhoseSpaceFilterTurnedPointsAway(t *testing.T) {
	if listed, count := realtimeScopeRejected(nil); listed != nil || count != 0 {
		t.Fatalf("no group: %v %d", listed, count)
	}
	groups := map[execution.QueryGroupIdentity]realtimeruntime.ScopeRejected{
		"missing": {Points: 5, LabelMissing: 5}, "most": {Points: 900}, "fewer": {Points: 30},
	}
	for index := 0; index < fleet.RealtimeScopeRejectedListed; index++ {
		groups[execution.QueryGroupIdentity("other-"+strconv.Itoa(index))] = realtimeruntime.ScopeRejected{Points: 1}
	}
	listed, count := realtimeScopeRejected(groups)
	if count != len(groups) || len(listed) != fleet.RealtimeScopeRejectedListed {
		t.Fatalf("listed %d of %d, want %d of %d", len(listed), count, fleet.RealtimeScopeRejectedListed, len(groups))
	}
	if listed[0].QueryGroup != "missing" || listed[0].LabelMissing != 5 || listed[1].QueryGroup != "most" || listed[2].QueryGroup != "fewer" {
		t.Fatalf("listed %+v, want the group missing the labels, then the most", listed[:3])
	}
}
