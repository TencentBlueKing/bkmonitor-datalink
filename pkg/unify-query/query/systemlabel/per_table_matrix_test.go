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
	"strings"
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
	stateDisabled  = "disabled"  // enabled, then disabled (applied) long before the read window
	stateMixed     = "mixed"     // one table the expression reads is salted, the others have no switchover
)

const day = int64(86400)

func switchoversIn(state string) []Switchover {
	switch state {
	case stateSalted:
		return []Switchover{{Kind: "enable", From: -10 * day, To: ptr(-10*day + 300), Applied: true}}
	case stateSwitching:
		return []Switchover{{Kind: "enable", From: 900}}
	case stateDisabled:
		return []Switchover{
			{Kind: "enable", From: -10 * day, To: ptr(-10*day + 300), Applied: true},
			{Kind: KindDisable, From: -5 * day, To: ptr(-5*day + 300), Applied: true},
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

// The construct matrix with a dimension for the state of the tables (016 §11.6), on the embedded engine, instant and
// range. Unsalted and disabled: the request does not decide on the label, so the expression goes out as written, as
// before the system label existed - except for an expression with @ or a negative offset, which can read any time and
// so decides on it once a table has any switchover. Salted and switching: the request decides on it, and the #1637
// criterion holds (classifyCell). Mixed: the request decides for the whole expression though only one table is salted,
// and the rewritten statement on that data equals the statement as written on an unsalted copy.
func TestPerTableMatrixEmbeddedEngine(t *testing.T) {
	plain := newOracleTest(t, oracleLoad(false, matrixData))
	salted := newOracleTest(t, oracleLoad(true, matrixData))
	mixed := map[string]*promql.Test{}
	for _, metric := range matrixNames {
		mixed[metric] = newOracleTest(t, oracleLoad(true, mixedData(metric)))
	}
	for _, iface := range []struct {
		name       string
		run        engineRun
		start, end time.Time
		step       time.Duration
	}{
		{"query", engineInstant, time.Unix(1200, 0), time.Unix(1200, 0), 0},
		{"query_range", engineRange, time.Unix(600, 0), time.Unix(1500, 0), time.Minute},
	} {
		for _, c := range systemlabeltest.Constructs() {
			qs, err := c.Expand(matrixNames)
			require.NoError(t, err)
			metrics := metricsOf(t, qs)
			readsAnyTime := strings.Contains(qs, "@") || strings.Contains(qs, "offset -")
			for _, state := range []string{stateUnsalted, stateSalted, stateSwitching, stateDisabled, stateMixed} {
				if state == stateMixed && len(metrics) < 2 {
					continue
				}
				t.Run(c.Name+"/"+iface.name+"/"+state, func(t *testing.T) {
					tables := map[string][]Switchover{}
					for i, metric := range metrics {
						switch {
						case state == stateMixed && i == 0:
							tables[metric] = switchoversIn(stateSalted)
						case state != stateMixed:
							tables[metric] = switchoversIn(state)
						}
					}
					expr, err := parser.ParseExpr(qs)
					require.NoError(t, err)
					active := Active(tables, ReadWindow(expr, iface.start, iface.end, iface.step, 5*time.Minute))

					// An expression reading no table (pi(), time(), scalar arithmetic) cannot read the label.
					wantActive := len(metrics) > 0 && (state == stateSalted || state == stateSwitching || state == stateMixed ||
						(state == stateDisabled && readsAnyTime))
					require.Equal(t, wantActive, active)
					runOn := func(test *promql.Test) func(string) (promql.Matrix, string) {
						return func(q string) (promql.Matrix, string) { return iface.run(t, test, q) }
					}
					switch {
					case !active:
						// Sent as written: nothing to compare beyond the decision, the statement is the one base sent.
					case state == stateMixed:
						want, wantErr := iface.run(t, plain, qs)
						if wantErr != "" {
							return
						}
						rewritten, res := Rewrite(expr, nil)
						if res.Explicit {
							return
						}
						got, gotErr := iface.run(t, mixed[metrics[0]], rewritten.String())
						require.Empty(t, gotErr, "rewritten %s", rewritten)
						require.Equal(t, canonical(want), canonical(asQueryPathFor(got, res)),
							"%s salted only: rewritten %s must equal %s on the unsalted copy", metrics[0], rewritten, qs)
					default:
						classifyCell(t, c, runOn(plain), runOn(salted))
					}
				})
			}
		}
	}
}
