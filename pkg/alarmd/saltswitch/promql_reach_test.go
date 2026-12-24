// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package saltswitch

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A PromQL input reads, for each of its selectors, as far as its expression reaches from the provider window: a range
// selector its range before each time it is evaluated at, one of no range VM's lookback, moved back by its offset, and
// then by each subquery around it - that subquery's range and offset - or evaluated at a fixed time where @ says one,
// start() and end() the window's own. Each selector is held to its own table over its own seconds. An expression whose
// reach cannot be read is held over the window less VM's lookback, as before, and judged unresolved where its table
// switches outside that.
func TestAPromQLReadReachesBackByItsRangesAndIsMovedByItsOffsets(t *testing.T) {
	// The Slot's window is [199880, 199940]: VM's lookback reaches back to 199580.
	const slot = int64(200_000)
	const cpu = "bkmonitor:system:cpu_summary:usage"
	switching := func(table string, from, to int64) map[string]string {
		return map[string]string{"tenant|system." + table: fmt.Sprintf(`[{"kind":"enable","from":%d,"to":%d,"applied":true}]`, from, to)}
	}
	skipped, judged := []string{RoundSkipped}, []string(nil)
	for _, test := range []struct {
		name       string
		expression string
		values     map[string]string
		heard      []string
	}{
		{"a range reaches its range back", `rate(` + cpu + `[1h30m])`, switching("cpu_summary", 194400, 194480), skipped},
		{"and no farther", `rate(` + cpu + `[1h30m])`, switching("cpu_summary", 194400, 194479), judged},
		{"a selector of no range reaches VM's lookback back", cpu, switching("cpu_summary", 199500, 199580), skipped},
		{"an offset moves the read back", cpu + ` offset 1d`, switching("cpu_summary", 113500, 113560), skipped},
		{"off the window it was moved from", cpu + ` offset 1d`, switching("cpu_summary", 199900, 199960), judged},
		{"a subquery reaches its range back beside its selector's", `max_over_time(rate(` + cpu + `[5m])[1h:1m])`,
			switching("cpu_summary", 195900, 195980), skipped},
		{"a subquery's offset moves every read inside it", `max_over_time(rate(` + cpu + `[5m])[1h:1m] offset 1d)`,
			switching("cpu_summary", 109500, 109580), skipped},
		{"off the window the subquery was moved from", `max_over_time(rate(` + cpu + `[5m])[1h:1m] offset 1d)`,
			switching("cpu_summary", 199900, 199960), judged},
		{"@ evaluates at its time", cpu + ` @ 100000`, switching("cpu_summary", 99900, 99960), skipped},
		{"off the window @ took it from", cpu + ` @ 100000`, switching("cpu_summary", 199900, 199960), judged},
		{"@ end() at the window's end", cpu + `[10m] @ end()`, switching("cpu_summary", 199300, 199340), skipped},
		{"each selector its own table: the one moved back", cpu + ` - bkmonitor:system:mem:used offset 1d`,
			switching("mem", 199900, 199960), judged},
		{"each selector its own table: the one not moved", cpu + ` - bkmonitor:system:mem:used offset 1d`,
			switching("cpu_summary", 199900, 199960), skipped},
		{"a reach not read, inside the window less VM's lookback", `rate(` + cpu + `[$interval])`,
			switching("cpu_summary", 199900, 199960), skipped},
		{"a reach not read, outside it", `rate(` + cpu + `[$interval])`, switching("cpu_summary", 150000, 150060),
			[]string{RoundUnresolved}},
	} {
		h := &heard{}
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {execution.QueryPlanFacts{PromQL: &execution.PromQLQuery{Expression: test.expression}}, -120, -60}})
		got := skipsOver(t, test.values, h).PlanSkips(context.Background(), execution.EvaluationTime(slot), frozen, true)
		want := len(test.heard) == 1 && test.heard[0] == RoundSkipped
		if skipped := got[planA] != ""; skipped != want || !reflect.DeepEqual(h.results, test.heard) {
			t.Errorf("%s: skipped %t, heard %v; want %t, %v", test.name, skipped, h.results, want, test.heard)
		}
	}
}
