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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// A point is in scope as the unified query's space filter lets it through (query/structured/query_ts.go): every key
// of some group equal - and within one group, never values of different groups taken together; a missing label is
// the empty string; no filter is every point. The filters are normalized as a Plan carries them.
func TestAPointIsInScopeAsTheUnifiedQuerysSpaceFilterLetsItThrough(t *testing.T) {
	point := func(labels map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) { value, found := labels[key]; return value, found }
	}
	for name, test := range map[string]struct {
		filters []map[string]string
		in      []map[string]string
		out     []map[string]string
	}{
		"one group one key (bkcc)": {[]map[string]string{{"bk_biz_id": "6"}},
			[]map[string]string{{"bk_biz_id": "6", "ip": "a"}}, []map[string]string{{"bk_biz_id": "2"}, {"ip": "a"}}},
		"one group two keys (bkci)": {[]map[string]string{{"bcs_cluster_id": "c", "namespace": "n"}},
			[]map[string]string{{"bcs_cluster_id": "c", "namespace": "n"}},
			[]map[string]string{{"bcs_cluster_id": "c", "namespace": "m"}, {"bcs_cluster_id": "c"}}},
		"two groups, or": {[]map[string]string{{"bk_biz_id": "2"}, {"bk_biz_id": "3"}},
			[]map[string]string{{"bk_biz_id": "2"}, {"bk_biz_id": "3"}}, []map[string]string{{"bk_biz_id": "4"}}},
		"two groups of other labels, or": {[]map[string]string{{"bk_biz_id": "2"}, {"c": "1", "n": "a"}},
			[]map[string]string{{"bk_biz_id": "2", "c": "9", "n": "x"}, {"bk_biz_id": "7", "c": "1", "n": "a"}},
			[]map[string]string{{"bk_biz_id": "7", "c": "9", "n": "x"}}},
		"an empty group does not widen it": {[]map[string]string{{"bk_biz_id": "2"}, {}},
			[]map[string]string{{"bk_biz_id": "2"}}, []map[string]string{{"bk_biz_id": "3"}, {}}},
		"a group of empty values does not widen it": {[]map[string]string{{"bk_biz_id": "2"}, {"bk_biz_id": ""}},
			[]map[string]string{{"bk_biz_id": "2"}}, []map[string]string{{"bk_biz_id": "3"}, {}}},
		"groups of one shape are judged group by group, not crosswise": {
			[]map[string]string{{"c": "1", "n": "a"}, {"c": "1", "n": "b"}, {"c": "2", "n": "a"}},
			[]map[string]string{{"c": "1", "n": "b"}, {"c": "2", "n": "a"}}, []map[string]string{{"c": "2", "n": "b"}}},
		"no filters":                {nil, []map[string]string{{}, {"bk_biz_id": "2"}}, nil},
		"an empty list":             {[]map[string]string{}, []map[string]string{{}}, nil},
		"one empty group":           {[]map[string]string{{}}, []map[string]string{{}}, nil},
		"one group of empty values": {[]map[string]string{{"bk_biz_id": ""}}, []map[string]string{{"bk_biz_id": "9"}}, nil},
	} {
		scope, err := NewRealtimeScope(contract.NormalizeRealtimeScope(test.filters))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, labels := range test.in {
			if in, _ := scope.Decides(point(labels)); !in {
				t.Fatalf("%s: %v turned away", name, labels)
			}
		}
		for _, labels := range test.out {
			if in, _ := scope.Decides(point(labels)); in {
				t.Fatalf("%s: %v let through", name, labels)
			}
		}
	}
	if _, err := NewRealtimeScope([][]contract.RealtimeConditionV2{{{Key: "c", Method: contract.RealtimeConditionNeq, Values: []string{"1"}}}}); err == nil {
		t.Fatal("a scope not in its normal form compiled")
	}
}

// A no-data group's dimensions decide it when they carry every label of some group of the filter, in scope when one
// such group passes; dimensions that carry no group's labels do not say which space they were read in.
func TestAGroupsDimensionsDecideItWhenTheyCarryAGroupsLabels(t *testing.T) {
	scope, err := NewRealtimeScope(contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}, {"c": "1", "n": "a"}}))
	if err != nil {
		t.Fatal(err)
	}
	dims := func(labels map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) { value, found := labels[key]; return value, found }
	}
	for name, test := range map[string]struct {
		labels      map[string]string
		in, decided bool
	}{
		"its space":                    {map[string]string{"bk_biz_id": "6", "ip": "x"}, true, true},
		"another space":                {map[string]string{"bk_biz_id": "2"}, false, true},
		"another, by the second group": {map[string]string{"c": "1", "n": "b"}, false, true},
		"half a group's labels":        {map[string]string{"c": "1"}, false, false},
		"no label of the filter":       {map[string]string{"ip": "x"}, false, false},
	} {
		if in, decided := scope.Decides(dims(test.labels)); in != test.in || decided != test.decided {
			t.Fatalf("%s: in %v decided %v, want %v %v", name, in, decided, test.in, test.decided)
		}
	}
	var none *RealtimeScope
	if in, decided := none.Decides(dims(nil)); !in || !decided {
		t.Fatal("no filter does not pass every group")
	}
}
