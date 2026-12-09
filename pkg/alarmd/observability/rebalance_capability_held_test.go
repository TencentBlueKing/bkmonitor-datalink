// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"bytes"
	"strings"
	"testing"
)

// The rebalance line counts the round's capability-held Query Groups beside the unplaceable, zero included, so a round
// that held none reads apart from a build that does not say (016 B9 section 11, 3e).
func TestTheRebalanceLineCountsTheCapabilityHeld(t *testing.T) {
	t.Parallel()

	for _, held := range []int{2, 0} {
		var output bytes.Buffer
		renderTo(&output, Observation{
			Component: ComponentOwnership, Stage: StageRebalancePlanned, Result: ResultSuccess, Operation: OperationLoad,
			Rebalance: &RebalanceFacts{ReadyWorkers: 2, Unplaceable: 1, CapabilityHeld: held},
		})
		for _, want := range []string{`"rebalance_unplaceable":1`, `"rebalance_capability_held":` + string(rune('0'+held))} {
			if !strings.Contains(output.String(), want) {
				t.Fatalf("rebalance log %s does not contain %s", output.String(), want)
			}
		}
	}
}
