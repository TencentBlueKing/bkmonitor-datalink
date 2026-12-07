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
	"sort"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel/systemlabeltest"
)

// The states a table read by a request can be in, as its switchovers put it; the engine's data starts at Unix 0 and the
// queries read around 600-1500 s (engineInstant, engineRange).
const (
	stateUnsalted  = "unsalted"  // no switchover
	stateSalted    = "salted"    // enabled long before the read window
	stateSwitching = "switching" // enabling within the read window, not closed yet
	stateDisabled  = "disabled"  // enabled, then disabled (applied) long before the read window: still decides on it
	stateMixed     = "mixed"     // one table the expression reads is salted, the others have no switchover
)

const day = int64(86400)

// switchoversIn gives a table the switchovers of a state, relative to t0, where the data starts; the read windows are
// 10-25 minutes after it.
func switchoversIn(state string, t0 time.Time) []Switchover {
	at := func(offset int64) int64 { return t0.Unix() + offset }
	switch state {
	case stateSalted:
		return []Switchover{{Kind: "enable", From: at(-10 * day), To: ptr(at(-10*day + 300)), Applied: true}}
	case stateSwitching:
		return []Switchover{{Kind: "enable", From: at(900)}}
	case stateDisabled:
		return []Switchover{
			{Kind: "enable", From: at(-10 * day), To: ptr(at(-10*day + 300)), Applied: true},
			{Kind: "disable", From: at(-5 * day), To: ptr(at(-5*day + 300)), Applied: true},
		}
	}
	return nil
}

// metricsOf lists the metrics an expression reads, sorted.
func metricsOf(t *testing.T, qs string) []string {
	expr, err := parser.ParseExpr(qs)
	require.NoError(t, err)
	seen := map[string]bool{}
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if vs, ok := node.(*parser.VectorSelector); ok {
			seen[vs.Name] = true
		}
		return nil
	})
	var out []string
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// keptLabels is a result as the query path returns it for a request that did not decide on the label: each series'
// labels built with keep set.
func keptLabels(m promql.Matrix) promql.Matrix {
	out := make(promql.Matrix, 0, len(m))
	for _, s := range m {
		ls, _ := Labels(s.Metric.Map(), true)
		out = append(out, promql.Series{Metric: ls, Points: s.Points})
	}
	return out
}

// mixedData is matrixData with only metric's series carrying the label.
func mixedData(metric string) []oracleSeries {
	out := make([]oracleSeries, 0, len(matrixData))
	for _, s := range matrixData {
		if s.metric != metric {
			s.salt = ""
		}
		out = append(out, s)
	}
	return out
}

// matrixInterface is one way a construct is evaluated: run evaluates qs on one copy of the data ("plain", "salted", or
// "mixed:<metric>", only that metric salted), over [start, end] with step (0 for an instant query).
type matrixInterface struct {
	name       string
	run        func(t *testing.T, data, qs string) (promql.Matrix, string)
	start, end time.Time
	step       time.Duration
}

// The construct matrix with a dimension for the state of the tables (016 §11.6). Unsalted: the request does not decide
// on the label, so the expression goes out as written and its result keeps every label, exactly as before the system
// label existed. Salted, switching and disabled (a table once salted stays decided on): the request decides on it, and
// the #1637 criterion holds (classifyCell). Mixed: the request decides for the whole expression though only one table
// is salted, and the rewritten statement on that data equals the statement as written on an unsalted copy.
func perTableMatrix(t *testing.T, t0 time.Time, ifaces []matrixInterface) {
	for _, iface := range ifaces {
		for _, c := range systemlabeltest.Constructs() {
			qs, err := c.Expand(matrixNames)
			require.NoError(t, err)
			metrics := metricsOf(t, qs)
			for _, state := range []string{stateUnsalted, stateSalted, stateSwitching, stateDisabled, stateMixed} {
				if state == stateMixed && len(metrics) < 2 {
					continue
				}
				t.Run(c.Name+"/"+iface.name+"/"+state, func(t *testing.T) {
					tables := map[string][]Switchover{}
					for i, metric := range metrics {
						switch {
						case state == stateMixed && i == 0:
							tables[metric] = switchoversIn(stateSalted, t0)
						case state != stateMixed:
							tables[metric] = switchoversIn(state, t0)
						}
					}
					expr, err := parser.ParseExpr(qs)
					require.NoError(t, err)
					active := Active(tables, ReadWindow(expr, iface.start, iface.end, iface.step, 5*time.Minute))

					// An expression reading no table (pi(), time(), scalar arithmetic) cannot read the label.
					wantActive := len(metrics) > 0 && state != stateUnsalted
					require.Equal(t, wantActive, active)
					on := func(data string) func(string) (promql.Matrix, string) {
						return func(q string) (promql.Matrix, string) { return iface.run(t, data, q) }
					}
					switch {
					case !active:
						// Sent as written, every label kept: on the unsalted data the result is the statement's own,
						// as before the system label existed.
						want, wantErr := iface.run(t, "plain", qs)
						if wantErr != "" {
							return
						}
						require.Equal(t, canonical(want), canonical(keptLabels(want)), qs)
					case state == stateMixed:
						want, wantErr := iface.run(t, "plain", qs)
						if wantErr != "" {
							return
						}
						rewritten, res := Rewrite(expr, nil)
						if res.Explicit {
							return
						}
						got, gotErr := iface.run(t, "mixed:"+metrics[0], rewritten.String())
						require.Empty(t, gotErr, "rewritten %s", rewritten)
						require.Equal(t, canonical(want), canonical(asQueryPathFor(got, res)),
							"%s salted only: rewritten %s must equal %s on the unsalted copy", metrics[0], rewritten, qs)
					default:
						classifyCell(t, c, on("plain"), on("salted"))
					}
				})
			}
		}
	}
}

// The per table matrix on the embedded engine, in every gate; vm_per_table_test.go runs it on VictoriaMetrics.
func TestPerTableMatrixEmbeddedEngine(t *testing.T) {
	engines := map[string]*promql.Test{
		"plain":  newOracleTest(t, oracleLoad(false, matrixData)),
		"salted": newOracleTest(t, oracleLoad(true, matrixData)),
	}
	for _, metric := range matrixNames {
		engines["mixed:"+metric] = newOracleTest(t, oracleLoad(true, mixedData(metric)))
	}
	on := func(run engineRun) func(t *testing.T, data, qs string) (promql.Matrix, string) {
		return func(t *testing.T, data, qs string) (promql.Matrix, string) { return run(t, engines[data], qs) }
	}
	perTableMatrix(t, time.Unix(0, 0), []matrixInterface{
		{"query", on(engineInstant), time.Unix(1200, 0), time.Unix(1200, 0), 0},
		{"query_range", on(engineRange), time.Unix(600, 0), time.Unix(1500, 0), time.Minute},
	})
}
