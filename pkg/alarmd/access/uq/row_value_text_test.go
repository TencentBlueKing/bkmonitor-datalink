// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package uq

import (
	"encoding/json"
	"testing"
)

// unifyQueryValueTexts is a value unify-query answers and the text a row of it carries, as encoding/json writes a
// float64 - what unify-query's gin renderer writes a /query/ts table's values with: fixed notation from 1e-6 up to
// below 1e21, an exponent outside. The realtime path's records carry the same text for the same value
// (realtimeperiod TestAPointsRecordCarriesItsValueAsThePolledPathWritesIt).
var unifyQueryValueTexts = []struct {
	value float64
	text  string
}{
	{999999, "999999"}, {1000000, "1000000"}, {1000001, "1000001"}, {123456789, "123456789"},
	{0.5, "0.5"}, {0.0001, "0.0001"}, {0.00001234, "0.00001234"}, {-12.5, "-12.5"}, {-1e7, "-10000000"}, {0, "0"},
	{1e21, "1e+21"}, {1e-7, "1e-7"},
}

// A row's value is the text unify-query wrote for it, kept as written: the polled path's half of the two paths
// writing one value one way.
func TestARowsValueIsTheTextUnifyQueryWrites(t *testing.T) {
	columns := rowColumnsOf([]string{"_time", "_value"}, nil)
	for _, tc := range unifyQueryValueTexts {
		answered, err := json.Marshal([]any{int64(1_788_000_000_000), tc.value})
		if err != nil {
			t.Fatal(err)
		}
		var row []json.RawMessage
		if err := json.Unmarshal(answered, &row); err != nil {
			t.Fatal(err)
		}
		_, value, err := columns.facts(row)
		if err != nil || string(value) != tc.text {
			t.Fatalf("%v: unify-query answered %s and the row carries %q (%v), want %q", tc.value, answered, value, err, tc.text)
		}
	}
}
