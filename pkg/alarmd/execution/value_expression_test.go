// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"math"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// What a storage answers an expression of one series and numbers with, a
// point at a time: the binding, the kept side of a comparison and the points
// left out are PromQL's.
func TestAValueExpressionIsWhatTheStorageMakesOfAPoint(t *testing.T) {
	nan := math.NaN()
	for _, test := range []struct {
		expression string
		of, want   float64
	}{
		{"a", 7, 7}, {" ( a ) ", -7, -7}, {"a", nan, nan},
		{"a + 2", 7, 9}, {"2 - a", 7, -5}, {"a * 2.5", 4, 10}, {"a / 10^9", 5e9, 5}, {"10 / a", 4, 2.5}, {"a % 4", 7, 3}, {"a % 4", -7, -3},
		{"a ^ 2", -3, 9}, {"2 ^ a", 3, 8}, {"2 ^ 3 ^ a", 2, 512}, {"(2 ^ 3) ^ a", 2, 64}, {"-a ^ 2", 3, -9}, {"2 ^ -a", 1, 0.5}, {"-a", 3, -3}, {"+a", 3, 3}, {"--a", 3, 3},
		{"a + 2 * 3", 1, 7}, {"a - 2 - 3", 10, 5}, {"a / 2 / 5", 10, 1}, {"2 * a + 3 * 4", 5, 22}, {"-1 * a", 5, -5}, {"1e3 * a", 2, 2000}, {"1e-3*a", 2000, 2}, {".5*a", 4, 2},
		{"a > 5", 6, 6}, {"a > 5", 5, nan}, {"a >= 5", 5, 5}, {"a < 5", 5, nan}, {"a <= 5", 5, 5}, {"a == 5", 5, 5}, {"a == 5", 6, nan}, {"a != 5", 6, 6}, {"a != 5", 5, nan},
		{"5 < a", 6, 6}, {"5 < a", 5, nan}, {"5 >= a", 3, 3}, {"5 >= a", 6, nan},
		{"a > bool 5", 6, 1}, {"a > bool 5", 5, 0}, {"5 < bool a", 6, 1}, {"5 < BOOL a", 5, 0}, {"a == bool 0", 0, 1},
		{"(a / 10^9) >= 5", 6e9, 6}, {"(a / 10^9) >= 5", 4e9, nan}, {"a / 10^9 >= 5", 6e9, 6}, {"(a > 5) * 2", 6, 12}, {"(a > 5) * 2", 4, nan}, {"(a > 5) + bool", 6, nan},
		{"a > 5 < 10", 7, 7}, {"a > 5 < 10", 12, nan}, {"a > 1 == bool 7", 7, 1}, {"(a > 5) == bool 0", 3, nan}, {"(a > 5) ^ 0", 3, 1},
		{"a / 0", 3, math.Inf(1)}, {"a / 0", -3, math.Inf(-1)}, {"a / 0", 0, nan}, {"0 / a", 0, nan}, {"a % 0", 3, nan}, {"a ^ 0.5", -4, nan},
		{"a + (2 > bool 1)", 5, 6}, {"a * (1 + 2) ^ 2", 2, 18}, {"((a))-1", 2, 1}, {"a-1", 2, 1}, {"a*-1", 2, -2},
	} {
		expression, ok := execution.ParseValueExpression(test.expression, "a")
		if test.expression == "(a > 5) + bool" {
			if ok {
				t.Errorf("%q was read", test.expression)
			}
			continue
		}
		if !ok {
			t.Errorf("%q was not read", test.expression)
			continue
		}
		got, there := expression.Of(test.of)
		if there != !math.IsNaN(test.want) || there && math.Abs(got-test.want) > 1e-12*math.Abs(test.want) {
			t.Errorf("%q of %v = %v, %t; want %v", test.expression, test.of, got, there, test.want)
		}
	}
	for _, expression := range []string{"", " ", "b", "a + b", "a + a", "a / a", "a > 5 and a < 10", "a or 5", "abs(a)", "topk(5, a)", "a{x=\"y\"}", "a[5m]", "a offset 5m",
		"a + on(x) 5", "5", "5 > 3", "a + (5 > 3)", "a +", "(a", "a)", "a 5", "a = 5", "a ! 5", "a > > 5", "a =~ 5", "1_000 * a", "0x1p4 * a", "nan * a", "Inf * a", "a.b", "a:b", "a5", "\"a\"", "a > 5 unless a"} {
		if _, ok := execution.ParseValueExpression(expression, "a"); ok {
			t.Errorf("%q was read as one of a series and numbers", expression)
		}
	}
}

// A minus turns nought into minus nought; what is divided by it is infinite,
// as in the storage, whose nought keeps its sign.
func TestASignOfNought(t *testing.T) {
	expression, _ := execution.ParseValueExpression("1 / -a", "a")
	if got, _ := expression.Of(0); !math.IsInf(got, -1) {
		t.Errorf("1 / -a of nought = %v, want minus infinity", got)
	}
}
