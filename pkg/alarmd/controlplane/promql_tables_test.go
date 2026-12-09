// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"reflect"
	"testing"
)

// A PromQL expression reads the tables its selectors name as [source:]<db>:<table>:<metric>; a selector of another
// source names none of the deployment's; one naming a data label, a database alone, or no route leaves its tables
// unknown, as does an expression that does not read.
func TestAPromQLExpressionsTablesAreThoseItsSelectorsName(t *testing.T) {
	for _, test := range []struct {
		expression string
		tables     []string
		known      bool
	}{
		{`sum(rate(bkmonitor:system:cpu_summary:usage[1m]))`, []string{"system.cpu_summary"}, true},
		{`system:cpu_summary:usage / on(ip) bkmonitor:System:Mem:used`, []string{"system.cpu_summary", "system.mem"}, true},
		{`sum(bkdata:some_db:some_table:value) + bkmonitor:system:disk:in_use`, []string{"system.disk"}, true},
		{`sum(rate(bkmonitor:mylabel:usage[1m]))`, nil, false},
		{`up + bkmonitor:system:disk:in_use`, nil, false},
		{`sum(`, nil, false},
	} {
		tables, known := PromQLTables(test.expression)
		if known != test.known || !reflect.DeepEqual(tables, test.tables) {
			t.Errorf("%s: tables %v known %t, want %v %t", test.expression, tables, known, test.tables, test.known)
		}
	}
}
