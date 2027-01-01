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
	"net/http"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The commit of a round says whether it is one to ask for again, by why its
// primary query failed; a round that was answered says nothing.
func TestACommitSaysWhetherItsRoundIsToBeAskedForAgain(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		want   bool
	}{{"timed out", http.StatusGatewayTimeout, true}, {"refused", http.StatusUnprocessableEntity, false}, {"answered", http.StatusOK, false}} {
		plans, requirements := baseDuePlanAndRequirements()
		fixture, request := newCompletionOnlyFixture(t, plans, requirements, func(completion *execution.QueryExecutionCompletion) {
			if test.status == http.StatusOK {
				return
			}
			physical := &completion.PhysicalQueries[0]
			physical.Completeness, physical.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
			reason := execution.ReasonCode(contract.ReasonQueryTimeout)
			physical.RouteFacts.Attempts = []execution.RouteAttemptFact{{AttemptNo: 1, Result: execution.RouteAttemptFailed, ReasonCode: reason,
				HTTPStatus: test.status, Detail: execution.HTTPStatusRouteDetail(test.status)}}
			for i := range completion.CompletionBindings {
				binding := &completion.CompletionBindings[i]
				binding.Dataset, binding.View = nil, nil
				binding.Completeness, binding.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
				binding.Disposition, binding.ReasonCode = execution.AccessUnavailable, reason
			}
		})
		// The word a request carries is of an attempt before this one: a
		// round with an answer of its own goes by that.
		request.AskAgain = !test.want
		if result, err := fixture.coordinator.Execute(context.Background(), request); err != nil || !result.Completed {
			t.Fatalf("%s: Execute() = (%+v, %v)", test.name, result, err)
		}
		if got := fixture.ports.lastProgress.Missed; got.Transient != test.want || got.PartJudged != (test.status == http.StatusOK) {
			t.Errorf("%s: the commit says %+v, want missed %t, and judged when it was answered alone", test.name, got, test.want)
		}
	}
}

// A realtime round whose period was read from the query service in place of its stream (016 B17) is to be asked for
// again when that was answered short, or not answered: the one ends the rounds missed before it, the other none. Of the
// one not answered nothing was judged here, nothing of its stream having been delivered.
func TestACommitTellsARoundNotAnsweredFromOneAnsweredShort(t *testing.T) {
	for _, test := range []struct {
		again execution.AskAgain
		want  execution.MissedRoundsMove
	}{
		{"", execution.MissedRoundsMove{PartJudged: true}},
		{execution.AskAgainShort, execution.MissedRoundsMove{PartJudged: true, Short: true}},
		{execution.AskAgainUnanswered, execution.MissedRoundsMove{Transient: true, Unanswered: true}},
	} {
		plans, requirements := baseDuePlanAndRequirements()
		fixture, request := newCompletionOnlyFixture(t, plans, requirements, func(completion *execution.QueryExecutionCompletion) {
			completion.PhysicalQueries[0].RouteFacts.AskAgain = test.again
		})
		if result, err := fixture.coordinator.Execute(context.Background(), request); err != nil || !result.Completed {
			t.Fatalf("%q: Execute() = (%+v, %v)", test.again, result, err)
		}
		if got := fixture.ports.lastProgress.Missed; got != test.want {
			t.Errorf("asked again %q: the commit says %+v, want %+v", test.again, got, test.want)
		}
	}
}

// A round given up without a query is to be asked for again when an attempt
// at it before failed one.
func TestARoundGivenUpIsMissedByTheAttemptBefore(t *testing.T) {
	for _, failed := range []bool{true, false} {
		fixture := newQueryFreeFixture(t, []execution.PlanActivationResult{activePlanResult("state-v2", 2)})
		fixture.ports.finalization.Mode = execution.FinalizationGapSkipped
		fixture.ports.finalization.ReasonCode = execution.ReasonCode(contract.ReasonGapSkipped)
		request := slotRequest(execution.OperationReplay)
		request.AskAgain = failed
		if result, err := fixture.coordinator.Execute(context.Background(), request); err != nil || !result.Completed {
			t.Fatalf("Execute() = (%+v, %v)", result, err)
		}
		if got := fixture.ports.lastProgress.Missed; got.Transient != failed || got.PartJudged {
			t.Errorf("an attempt before that failed its query = %t: the commit says %+v", failed, got)
		}
	}
}
