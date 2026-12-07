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

// defaultSubqueryStep is a subquery's step when neither it nor the query gives one (Prometheus' default evaluation
// interval).
const defaultSubqueryStep = time.Minute

// ReadWindow is the time expr reads when evaluated over [start, end] with step (0 for an instant query) and the given
// lookback delta. It errs on the wide side of what VictoriaMetrics reads:
//   - a range query's start is taken down to a multiple of step and one step further back, and its end one step further
//     on (VM rounds the end up to the step when it returns many points);
//   - each selector reaches back by its own range and offset plus, for every subquery around it, that subquery's range,
//     offset and two of its steps (VM starts a subquery one of its steps early, and a selector without a range inside it
//     reads back one subquery step) - added up, not the largest of them: max_over_time(rate(x[1h])[1d:5m]) reads
//     1d + 1h + 10m back - and the deepest reach of all selectors is taken, with the lookback delta on top;
//   - a negative offset reads after the evaluation time, so the window's end moves on by the largest such offset (offsets
//     add up through subqueries too). Structured queries get one routinely: aligned time aggregations are rendered with
//     offset -(step-1ms);
//   - an @ modifier (a timestamp, start() or end()) on a selector or a subquery evaluates it at a fixed time, which may
//     lie anywhere, so the window is then unbounded.
func ReadWindow(expr parser.Expr, start, end time.Time, step, lookbackDelta time.Duration) Window {
	w := Window{Start: start, End: end}
	if ms := step.Milliseconds(); ms > 0 {
		w.Start = time.UnixMilli(start.UnixMilli() - start.UnixMilli()%ms).In(start.Location()).Add(-step)
		w.End = end.Add(step)
	}
	subqueryStep := func(s *parser.SubqueryExpr) time.Duration {
		switch {
		case s.Step > 0:
			return s.Step
		case step > 0:
			return step
		}
		return defaultSubqueryStep
	}
	var back, forward time.Duration
	if expr != nil {
		parser.Inspect(expr, func(node parser.Node, path []parser.Node) error {
			switch n := node.(type) {
			case *parser.SubqueryExpr:
				if n.Timestamp != nil || n.StartOrEnd != 0 {
					w.Unbounded = true
				}
			case *parser.VectorSelector:
				if n.Timestamp != nil || n.StartOrEnd != 0 {
					w.Unbounded = true
				}
				reach, offset := time.Duration(0), n.OriginalOffset
				for _, ancestor := range path {
					switch a := ancestor.(type) {
					case *parser.MatrixSelector:
						reach += a.Range
					case *parser.SubqueryExpr:
						reach += a.Range + 2*subqueryStep(a)
						offset += a.OriginalOffset
					}
				}
				back = max(back, reach+offset)
				forward = max(forward, -offset)
			}
			return nil
		})
	}
	w.Start = w.Start.Add(-back - lookbackDelta)
	w.End = w.End.Add(forward)
	return w
}

// MaySalt tells whether a table with these switchovers may hold Salt in w. It may once it has a switchover and the
// window ends no earlier than the first switchover's From less the late margin: Salt is written as the data arrives,
// so a point that comes late (a host buffer, a resend, the backlog replayed after the switchover) carries a timestamp
// before From. An attempt that did not take effect counts as well, since it may have written part of its data. The one
// exception is a table whose last switchover (by From) is a disable that took effect, with every switchover closed, read
// from no earlier than the latest To of them all plus the clock skew margin: attempts can overlap, and one that closes
// after the disable (a failed rekey) or has not closed may write Salt after it. An unbounded window may always hold Salt
// once the table has a switchover.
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
	if last.Kind == KindDisable && last.Applied {
		var latestTo int64
		for i, s := range switchovers {
			if s.To == nil {
				return true
			}
			if i == 0 || *s.To > latestTo {
				latestTo = *s.To
			}
		}
		if !w.Start.Before(time.Unix(latestTo, 0).Add(ClockSkewMargin())) {
			return false
		}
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
