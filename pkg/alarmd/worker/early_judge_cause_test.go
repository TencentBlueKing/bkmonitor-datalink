// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// failingDelivery fails every early point's delivery with err.
type failingDelivery struct{ err error }

func (delivery failingDelivery) DeliverEarly(context.Context, execution.FrozenExecutionContractRef, access.FrozenPlan,
	realtimeperiod.EarlyPoint, execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	return execution.QueryExecutionCompletion{}, delivery.err
}

// A judgement that fails names the step that failed, and keeps what failed: the Slot of the point's period not read,
// the point not delivered, the evaluation not asked - each the cause the writer counts the point under (016 B5 section
// 9.5).
func TestAFailedEarlyJudgementNamesTheStepThatFailed(t *testing.T) {
	delivered := errors.New("fixture: the delivery failed")
	evaluated := errors.New("fixture: the evaluation failed")
	for _, cell := range []struct {
		name      string
		configure func(*earlyJudgeRig)
		request   func(*earlyJudgeRig) realtimeperiod.EarlyRequest
		cause     string
		err       error
	}{
		{name: "the period's Slot", cause: observability.RealtimeEarlyCausePeriodSlot, request: func(r *earlyJudgeRig) realtimeperiod.EarlyRequest {
			request := r.request()
			request.Point.PeriodStart = earlyPeriod - 60
			return request
		}},
		{name: "the delivery", cause: observability.RealtimeEarlyCauseDelivery, err: delivered,
			configure: func(r *earlyJudgeRig) { r.delivery = failingDelivery{err: delivered} }},
		{name: "the evaluation", cause: observability.RealtimeEarlyCauseEvaluation, err: evaluated,
			configure: func(r *earlyJudgeRig) { r.early.err = evaluated }},
	} {
		t.Run(cell.name, func(t *testing.T) {
			r := newEarlyJudgeRig(t, cell.configure)
			request := r.request()
			if cell.request != nil {
				request = cell.request(r)
			}
			_, err := r.judge.JudgeEarly(context.Background(), request)
			if err == nil {
				t.Fatal("judged, want the step's failure")
			}
			if cause := realtimeperiod.EarlyStepOf(err); cause != cell.cause {
				t.Fatalf("named %q (%v), want %q", cause, err, cell.cause)
			}
			if cell.err != nil && !errors.Is(err, cell.err) {
				t.Fatalf("%v does not keep %v", err, cell.err)
			}
		})
	}
}
