// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package systemlabel

import (
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

// Switchover is one salt switchover interval of a table, as metadata publishes it with the table's route
// (result_table_detail.salt_switchovers): From and To are Unix seconds, To is nil until the attempt is closed.
type Switchover = influxdb.SaltSwitchover

// KindDisable is the switchover that stops the ingestion writing Salt.
const KindDisable = "disable"

// Window is the time a query reads from storage: [Start, End], or all time when Unbounded.
type Window struct {
	Start     time.Time
	End       time.Time
	Unbounded bool
}

// ReadWindow is the time expr reads when evaluated over [start, end] with step (0 for an instant query) and the given
// lookback delta. A range query's start is first taken down to a multiple of step and one step further back. Each
// selector then reaches back by its own range and offset plus the range and offset of every subquery around it - added
// up, not the largest of them: max_over_time(rate(x[1h])[1d:5m]) reads 1d + 1h back - the deepest reach of all
// selectors is taken, and the lookback delta is added on top. An @ modifier or a negative offset on a selector or a
// subquery lets the expression read outside [start, end] in either direction, so the window is then unbounded.
func ReadWindow(expr parser.Expr, start, end time.Time, step, lookbackDelta time.Duration) Window {
	w := Window{Start: start, End: end}
	if ms := step.Milliseconds(); ms > 0 {
		w.Start = time.UnixMilli(start.UnixMilli() - start.UnixMilli()%ms).In(start.Location()).Add(-step)
	}
	var reach time.Duration
	if expr != nil {
		parser.Inspect(expr, func(node parser.Node, path []parser.Node) error {
			switch n := node.(type) {
			case *parser.SubqueryExpr:
				if n.Timestamp != nil || n.StartOrEnd != 0 || n.OriginalOffset < 0 {
					w.Unbounded = true
				}
			case *parser.VectorSelector:
				if n.Timestamp != nil || n.StartOrEnd != 0 || n.OriginalOffset < 0 {
					w.Unbounded = true
				}
				back := n.OriginalOffset
				for _, ancestor := range path {
					switch a := ancestor.(type) {
					case *parser.MatrixSelector:
						back += a.Range
					case *parser.SubqueryExpr:
						back += a.Range + a.OriginalOffset
					}
				}
				reach = max(reach, back)
			}
			return nil
		})
	}
	w.Start = w.Start.Add(-reach - lookbackDelta)
	return w
}

// MaySalt tells whether a table with these switchovers may hold Salt in w. It may once it has a switchover and the
// window ends no earlier than the first switchover's From less the late margin: Salt is written as the data arrives,
// so a point that comes late (a host buffer, a resend, the backlog replayed after the switchover) carries a timestamp
// before From. An attempt that did not take effect counts as well, since it may have written part of its data. The one
// exception is a table whose last switchover is a disable that took effect, read from no earlier than its To plus the
// clock skew margin. An unbounded window may always hold Salt once the table has a switchover.
func MaySalt(switchovers []Switchover, w Window) bool {
	if len(switchovers) == 0 {
		return false
	}
	if w.Unbounded {
		return true
	}
	first, last := switchovers[0], switchovers[0]
	for _, s := range switchovers[1:] {
		if s.From < first.From {
			first = s
		}
		if s.From >= last.From {
			last = s
		}
	}
	if w.End.Before(time.Unix(first.From, 0).Add(-LateMargin())) {
		return false
	}
	if last.Kind == KindDisable && last.Applied && last.To != nil &&
		!w.Start.Before(time.Unix(*last.To, 0).Add(ClockSkewMargin())) {
		return false
	}
	return true
}

// Active is the decision a request makes once: the switch is on and at least one of the tables it reads may hold Salt
// in w. Every part of the request that hides Salt - rewriting the expression, stripping and merging result series,
// leaving it out of series and label listings - follows this one decision; a request for which it is false runs
// exactly as before the system label existed.
func Active(tables map[string][]Switchover, w Window) bool {
	if !Enabled() {
		return false
	}
	for _, switchovers := range tables {
		if MaySalt(switchovers, w) {
			return true
		}
	}
	return false
}
