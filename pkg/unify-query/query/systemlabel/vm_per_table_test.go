// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build vmoracle

package systemlabel

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql"
)

// The per table matrix (perTableMatrix) on VictoriaMetrics, which evaluates the expressions in production: the copies of
// the data are datasets of one empty instance. Run with -tags vmoracle and VM_URL.
func TestVMPerTableMatrix(t *testing.T) {
	base := vmURL(t)
	t0 := time.Now().Truncate(time.Minute).Add(-3 * time.Hour)
	datasets := map[string]string{"plain": "tplain", "salted": "tsalted"}
	vmImport(t, base, "tplain", false, matrixData, t0)
	vmImport(t, base, "tsalted", true, matrixData, t0)
	for _, metric := range matrixNames {
		ds := "tmixed_" + metric
		vmImport(t, base, ds, true, mixedData(metric), t0)
		datasets["mixed:"+metric] = ds
	}
	for _, ds := range datasets {
		vmWaitFor(t, base, fmt.Sprintf(`count({%s=%q})`, vmDataset, ds), t0.Add(10*time.Minute))
	}

	start, end := t0.Add(10*time.Minute), t0.Add(25*time.Minute)
	run := func(instant bool) func(t *testing.T, data, qs string) (promql.Matrix, string) {
		return func(t *testing.T, data, qs string) (promql.Matrix, string) {
			q := inDataset(t, qs, datasets[data])
			if instant {
				m, err := vmInstant(t, base, q, end)
				return dropDataset(m), err
			}
			r := vmQueryRange(t, base, q, start, end)
			return dropDataset(r.Matrix), r.Err
		}
	}
	perTableMatrix(t, t0, []matrixInterface{
		{"query", run(true), end, end, 0},
		{"query_range", run(false), start, end, time.Minute},
	})
}
