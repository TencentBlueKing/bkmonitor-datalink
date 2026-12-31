// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// The space filter is judged before the item's conditions and counted apart from them: a point outside the space is
// scope_rejected whatever its conditions say, one inside it and failing the conditions condition_rejected; and two
// Plans on one table, of two spaces, each judge by their own filter.
func TestTheSpaceFilterIsJudgedBeforeTheConditionsAndCountedApart(t *testing.T) {
	scopeOf := func(biz string) *admission.RealtimeScope {
		scope, err := admission.NewRealtimeScope(contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": biz}}))
		if err != nil {
			t.Fatal(err)
		}
		return scope
	}
	conditions, err := admission.NewRealtimeConditions([][]contract.RealtimeConditionV2{{{Key: "device", Method: contract.RealtimeConditionEq,
		Values: []string{"cpu0"}}}})
	if err != nil {
		t.Fatal(err)
	}
	point := func(biz, device string) realtimeinput.Point {
		return realtimeinput.Point{Metric: "usage", Labels: []realtimeinput.Label{{Name: "bk_biz_id", Value: biz}, {Name: "device", Value: device}}}
	}
	runtime := &Runtime{}
	of6, of2 := &heldPlan{scope: scopeOf("6"), conditions: conditions}, &heldPlan{scope: scopeOf("2"), conditions: conditions}
	for name, test := range map[string]struct {
		plan  *heldPlan
		point realtimeinput.Point
		want  string
	}{
		"outside the space, failing the conditions too": {of6, point("2", "cpu1"), PointScopeRejected},
		"outside the space":                             {of6, point("2", "cpu0"), PointScopeRejected},
		"inside the space, failing the conditions":      {of6, point("6", "cpu1"), PointConditionRejected},
		"the other space's Plan, by its own filter":     {of2, point("6", "cpu0"), PointScopeRejected},
		"the other space's Plan, inside its space":      {of2, point("2", "cpu1"), PointConditionRejected},
		"no label of the filter at all": {of6, realtimeinput.Point{Metric: "usage",
			Labels: []realtimeinput.Label{{Name: "device", Value: "cpu0"}}}, pointScopeLabelMissing},
	} {
		if got := runtime.admit(test.plan, test.point); got != test.want {
			t.Fatalf("%s: %q, want %q", name, got, test.want)
		}
	}
}

// The points a group's space filter turned away are counted by the group as they are routed, those carrying none of
// the filter's labels apart and every one reported scope_rejected, and the census names them for the groups held
// only.
func TestTheGroupsScopeRejectionsReachTheCensus(t *testing.T) {
	runtime := &Runtime{groups: map[execution.QueryGroupIdentity]*holding{"held": {settled: true, held: true}, "let-go": {settled: true}}}
	scope, err := admission.NewRealtimeScope(contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}}))
	if err != nil {
		t.Fatal(err)
	}
	group := func(identity execution.QueryGroupIdentity) *heldGroup {
		return &heldGroup{queryGroup: identity, byMetric: map[string][]*heldPlan{"usage": {{scope: scope}}}}
	}
	other := realtimeinput.Point{Metric: "usage", Labels: []realtimeinput.Label{{Name: "bk_biz_id", Value: "2"}}}
	bare := realtimeinput.Point{Metric: "usage", Labels: []realtimeinput.Label{{Name: "ip", Value: "a"}}}
	for _, routed := range []string{runtime.routeCounted(group("held"), other), runtime.routeCounted(group("held"), bare),
		runtime.routeCounted(group("let-go"), bare)} {
		if routed != PointScopeRejected {
			t.Fatalf("routed %q, want scope_rejected", routed)
		}
	}
	census := runtime.Census()
	if got := census.ScopeRejected; len(got) != 1 || got["held"] != (ScopeRejected{Points: 2, LabelMissing: 1}) {
		t.Fatalf("census %+v, want the held group's two points, one carrying none of the labels", got)
	}
}
