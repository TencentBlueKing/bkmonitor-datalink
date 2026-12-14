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
	"context"
	"strings"
	"testing"
	"time"
)

// The rebalance line carries the candidates the count correction refused,
// in all and by reason, zero included, so a round that planned no move
// reads apart from one that found nothing to move.
func TestTheRebalanceLineCountsTheRefusedByReason(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer
	renderTo(&output, Observation{
		Component: ComponentOwnership, Stage: StageRebalancePlanned, Result: ResultSuccess, Operation: OperationLoad,
		Rebalance: &RebalanceFacts{ReadyWorkers: 2, Refused: map[string]int{"byte_held": 40, "declined": 2}},
	})
	for _, want := range []string{`"rebalance_refused":42`, `"rebalance_refused_by":{"byte_held":40,"declined":2}`} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("rebalance log %s does not contain %s", output.String(), want)
		}
	}

	output.Reset()
	renderTo(&output, Observation{
		Component: ComponentOwnership, Stage: StageRebalancePlanned, Result: ResultSuccess, Operation: OperationLoad,
		Rebalance: &RebalanceFacts{ReadyWorkers: 2},
	})
	if !strings.Contains(output.String(), `"rebalance_refused":0`) {
		t.Fatalf("rebalance log %s does not say it refused none", output.String())
	}
}

// A round whose refusal reasons changed writes its line, as a round that
// moved does; one refusing for the same reasons as the round before is
// counted, not written - an hour of refusals is the line it starts on and
// the one it ends on.
func TestARoundWhoseRefusalsChangedWritesItsLine(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		facts *RebalanceFacts
		lines int
	}{
		{&RebalanceFacts{Refused: map[string]int{"byte_held": 40}, RefusedChanged: true}, 1},
		{&RebalanceFacts{Refused: map[string]int{"byte_held": 40}}, 0},
		{&RebalanceFacts{RefusedChanged: true}, 1},
	} {
		var output bytes.Buffer
		now := time.Unix(1_000, 0)
		observer := levelObserver(t, &output, &now)
		observer.Observe(context.Background(), Observation{Component: ComponentOwnership, Stage: StageRebalancePlanned,
			Result: ResultSuccess, Rebalance: test.facts})
		if lines := decodeLines(t, &output); len(lines) != test.lines {
			t.Fatalf("a round with %+v wrote %v, want %d lines", test.facts, lines, test.lines)
		}
	}
}
