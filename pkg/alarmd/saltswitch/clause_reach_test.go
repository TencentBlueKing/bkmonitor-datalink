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

// A structured query's clause reads as the query service evaluates it: each point of the window from the point back by
// its selector window - the longest of its time aggregation's and its functions' windows, and every subquery's window
// beside it - or by VM's lookback where that is longer, moved by its offset: back a day for a time_shift of a day,
// forward where offset_forward says. A clause shifted a day is skipped a day after its table's switchover and judged at
// the switchover itself. A clause whose offset or window cannot be read is held over the window less VM's lookback, as
// before, and judged unresolved where its table switches outside that.
func TestAStructuredReadReachesBackByItsWindowsAndIsMovedByItsOffset(t *testing.T) {
	// The Slot's window is [199880, 199940]: VM's lookback reaches back to 199580.
	const slot = int64(200_000)
	switching := func(from, to int64) map[string]string {
		return map[string]string{"tenant|system.cpu_summary": fmt.Sprintf(`[{"kind":"enable","from":%d,"to":%d,"applied":true}]`, from, to)}
	}
	clause := func(change func(*execution.QueryClause)) execution.QueryPlanFacts {
		query := execution.QueryClause{TableID: "system.cpu_summary", FieldName: "usage",
			TimeAggregation: execution.QueryFunction{Method: "avg_over_time", Window: "60s"}}
		change(&query)
		return execution.QueryPlanFacts{QueryList: []execution.QueryClause{query}}
	}
	shifted := clause(func(c *execution.QueryClause) { c.Offset = "86400s" })
	skipped, judged := []string{RoundSkipped}, []string(nil)
	for _, test := range []struct {
		name   string
		query  execution.QueryPlanFacts
		values map[string]string
		heard  []string
	}{
		{"a time_shift of a day reads a day back", shifted, switching(113500, 113560), skipped},
		{"and not the window it was moved from", shifted, switching(199900, 199960), judged},
		{"offset_forward moves it forward", clause(func(c *execution.QueryClause) { c.Offset, c.OffsetForward = "3600s", "true" }),
			switching(203500, 203560), skipped},
		{"an hour's time aggregation reaches an hour back", clause(func(c *execution.QueryClause) { c.TimeAggregation.Window = "1h" }),
			switching(196200, 196280), skipped},
		{"and no farther", clause(func(c *execution.QueryClause) { c.TimeAggregation.Window = "1h" }), switching(196200, 196279), judged},
		{"a function's window longer than the aggregation's", clause(func(c *execution.QueryClause) {
			c.Functions = []execution.QueryFunction{{Method: "rate", Window: "30m"}}
		}), switching(198000, 198080), skipped},
		{"a subquery's window beside the aggregation's", clause(func(c *execution.QueryClause) {
			c.TimeAggregation.Window = "5m"
			c.Functions = []execution.QueryFunction{{Method: "max_over_time", Window: "10m", Subquery: true, Step: "1m"}}
		}), switching(198900, 198980), skipped},
		// Two subqueries' windows are added, as each reaches back from the times the other evaluates at: a minute's
		// aggregation, ten minutes' and five minutes' subqueries reach sixteen minutes back.
		{"two subqueries' windows added", clause(func(c *execution.QueryClause) {
			c.Functions = []execution.QueryFunction{{Method: "max_over_time", Window: "10m", Subquery: true, Step: "1m"},
				{Method: "avg_over_time", Window: "5m", Subquery: true, Step: "1m"}}
		}), switching(198900, 198920), skipped},
		{"an offset not read, inside the window less VM's lookback", clause(func(c *execution.QueryClause) { c.Offset = "a day" }),
			switching(199900, 199960), skipped},
		{"an offset not read, outside it", clause(func(c *execution.QueryClause) { c.Offset = "a day" }),
			switching(113500, 113560), []string{RoundUnresolved}},
	} {
		h := &heard{}
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {test.query, -120, -60}})
		got := skipsOver(t, test.values, h).PlanSkips(context.Background(), execution.EvaluationTime(slot), frozen, true)
		want := len(test.heard) == 1 && test.heard[0] == RoundSkipped
		if skipped := got[planA] != ""; skipped != want || !reflect.DeepEqual(h.results, test.heard) {
			t.Errorf("%s: skipped %t, heard %v; want %t, %v", test.name, skipped, h.results, want, test.heard)
		}
	}
}
