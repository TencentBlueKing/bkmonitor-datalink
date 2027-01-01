// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package contract_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

func eqScope(groups ...[][2]string) [][]contract.RealtimeConditionV2 {
	scope := make([][]contract.RealtimeConditionV2, len(groups))
	for index, group := range groups {
		for _, condition := range group {
			scope[index] = append(scope[index], contract.RealtimeConditionV2{Key: condition[0], Method: contract.RealtimeConditionEq,
				Values: []string{condition[1]}})
		}
	}
	return scope
}

// The scope is the space route's filters as the unified query reads them (query/structured/query_ts.go: a key with an
// empty value dropped, a group left with none dropped and never read as matching everything, no group left no
// filter), in one form whatever order they were written in.
func TestARealtimeScopeIsTheRoutesFiltersAsTheUnifiedQueryReadsThem(t *testing.T) {
	for name, test := range map[string]struct {
		filters []map[string]string
		want    [][]contract.RealtimeConditionV2
	}{
		"one group one key":          {[]map[string]string{{"bk_biz_id": "2"}}, eqScope([][2]string{{"bk_biz_id", "2"}})},
		"one group two keys, sorted": {[]map[string]string{{"namespace": "a", "bcs_cluster_id": "c"}}, eqScope([][2]string{{"bcs_cluster_id", "c"}, {"namespace", "a"}})},
		"an empty group is dropped, not everything": {[]map[string]string{{"bk_biz_id": "2"}, {}},
			eqScope([][2]string{{"bk_biz_id", "2"}})},
		"a group empty once its empty values are dropped": {[]map[string]string{{"bk_biz_id": "2"}, {"bk_biz_id": ""}},
			eqScope([][2]string{{"bk_biz_id", "2"}})},
		"an empty value is dropped from its group": {[]map[string]string{{"bk_biz_id": "2", "namespace": ""}},
			eqScope([][2]string{{"bk_biz_id", "2"}})},
		"no filters":                {nil, nil},
		"an empty list":             {[]map[string]string{}, nil},
		"one empty group":           {[]map[string]string{{}}, nil},
		"one group of empty values": {[]map[string]string{{"bk_biz_id": ""}}, nil},
		"groups sorted, a repeat dropped": {[]map[string]string{{"c": "2", "n": "a"}, {"c": "1", "n": "b"}, {"n": "a", "c": "2"}},
			eqScope([][2]string{{"c", "1"}, {"n", "b"}}, [][2]string{{"c", "2"}, {"n", "a"}})},
	} {
		if got := contract.NormalizeRealtimeScope(test.filters); !reflect.DeepEqual(got, test.want) {
			t.Fatalf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

// A Plan carries its scope only in the normal form: any other is refused, as it would read the same filter under
// another revision; and a Plan without one serializes as it did before the scope was a field.
func TestAPlanCarriesItsScopeOnlyInTheNormalForm(t *testing.T) {
	item := contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: 1, ItemID: 1, QueryMD5: "md5"}, Metric: "usage"}
	for name, scope := range map[string][][]contract.RealtimeConditionV2{
		"groups out of order":     eqScope([][2]string{{"c", "2"}}, [][2]string{{"c", "1"}}),
		"keys out of order":       eqScope([][2]string{{"n", "a"}, {"c", "1"}}),
		"a repeated group":        eqScope([][2]string{{"c", "1"}}, [][2]string{{"c", "1"}}),
		"a repeated key":          eqScope([][2]string{{"c", "1"}, {"c", "2"}}),
		"an empty group":          {{}},
		"an empty value":          eqScope([][2]string{{"c", ""}}),
		"another method":          {{{Key: "c", Method: contract.RealtimeConditionNeq, Values: []string{"1"}}}},
		"two values":              {{{Key: "c", Method: contract.RealtimeConditionEq, Values: []string{"1", "2"}}}},
		"a condition with no key": {{{Method: contract.RealtimeConditionEq, Values: []string{"1"}}}},
	} {
		item.Scope = scope
		if err := item.Validate(); err == nil {
			t.Fatalf("%s: a scope not in the normal form was accepted", name)
		}
	}
	item.Scope = eqScope([][2]string{{"c", "1"}, {"n", "b"}}, [][2]string{{"c", "2"}, {"n", "a"}})
	if err := item.Validate(); err != nil {
		t.Fatalf("the normal form refused: %v", err)
	}
	item.Scope = nil
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "scope") {
		t.Fatalf("a Plan with no scope serializes as %s, want no scope field", encoded)
	}
}
