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
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// markUnaggregatedPrimaries marks every primary of the header as reading its source's raw series under identity, as
// the controlplane does for a REAL_TIME item grouped by agg_dimension (DataRequirement.UnaggregatedIdentity). The
// mark is observation only, so the header's digests stay what they are.
func markUnaggregatedPrimaries(header *execution.InternalExecutionHeader, identity ...string) {
	for index := range header.Requirements {
		if header.Requirements[index].Role == execution.InputRolePrimary {
			header.Requirements[index].UnaggregatedIdentity = identity
		}
	}
}

// A primary that reads its source's raw series under an identity of its own - a REAL_TIME item grouped by pod, two
// raw series of one pod - is refused by a name the strategy's owner can act on, not as alarmd's defect: the read
// goes on to its end counting what it met, and fails at its completion UNAGGREGATED_IDENTITY_NOT_UNIQUE with the
// identity and the counts in its detail, nothing evaluated, nothing written (016 B12 section 8).
func TestARawReadMeetingTwoSeriesOfOneIdentityIsRefusedByItsShape(t *testing.T) {
	header, batches := workerG4StreamFixture(t, strategy.DetectorKindSimpleRingRatio)
	markUnaggregatedPrimaries(&header, "host")
	primary, previous := shareFixtureQueries(t, header)
	// Two more raw series of the one host, each its own provider row.
	second, third := batches[primary.index], batches[primary.index]
	second.Delivery.Digest, third.Delivery.Digest = strings.Repeat("9", 64), strings.Repeat("8", 64)
	delivery := batches[primary.index].Delivery
	for _, more := range []execution.SeriesExecutionBatch{second, third} {
		var err error
		if delivery, err = execution.AccumulateSeriesDelivery(delivery, more.Delivery); err != nil {
			t.Fatal(err)
		}
	}
	completion := execution.QueryExecutionCompletion{AllRequiredCompleted: true, PhysicalQueries: []execution.PhysicalQueryCompletion{
		{Ref: batches[primary.index].CompletionRef, PhysicalQuery: primary.query.Digest, QueryRevision: primary.query.QueryRevision,
			Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: delivery},
		{Ref: batches[previous.index].CompletionRef, PhysicalQuery: previous.query.Digest, QueryRevision: previous.query.QueryRevision,
			Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: batches[previous.index].Delivery},
	}}
	completion.CompletionBindings = accessShapedCompletionBindings(t, header, completion.PhysicalQueries)
	recorder := &queryCompletedRecorder{}
	ports, evaluator, coordinator := workerG4CoordinatorWithObserver(t, recorder)
	ports.executeOverride = streamExecution(header, []execution.SeriesExecutionBatch{batches[primary.index], second, third, batches[previous.index]}, completion)

	result, err := coordinator.Execute(context.Background(), workerSlotRequest(header.Contract))
	if err == nil || result.Completed {
		t.Fatalf("Execute() result=%+v error=%v, want the read refused", result, err)
	}
	if len(evaluator.requests) != 0 || ports.stateApplyCalls != 0 || ports.eventCount != 0 {
		t.Fatalf("a refused read reached evaluation or side effects: evaluations=%d state=%d events=%d",
			len(evaluator.requests), ports.stateApplyCalls, ports.eventCount)
	}
	observation := recorder.last(t)
	if observation.QueryFailure == nil || observation.QueryFailure.Category != "named_input" ||
		observation.QueryFailure.Code != "UNAGGREGATED_IDENTITY_NOT_UNIQUE" {
		t.Fatalf("failure facts=%+v, want named_input UNAGGREGATED_IDENTITY_NOT_UNIQUE", observation.QueryFailure)
	}
	// One host met three times: its first series and two more.
	if want := "dims=host-identities=1-max_series=3"; observation.QueryFailure.Detail != want {
		t.Fatalf("failure detail %q, want %q", observation.QueryFailure.Detail, want)
	}
}

// The mark changes nothing for a read whose identities are each one raw series: a REAL_TIME item grouped by a
// dimension that names its series alone is judged as ever (016 B12 section 8: what works today keeps working).
func TestARawReadWhoseIdentitiesAreEachOneSeriesIsJudgedAsEver(t *testing.T) {
	header, batches := workerG4StreamFixture(t, strategy.DetectorKindSimpleRingRatio)
	markUnaggregatedPrimaries(&header, "host")
	primary, previous := shareFixtureQueries(t, header)
	completion := execution.QueryExecutionCompletion{AllRequiredCompleted: true, PhysicalQueries: []execution.PhysicalQueryCompletion{
		{Ref: batches[primary.index].CompletionRef, PhysicalQuery: primary.query.Digest, QueryRevision: primary.query.QueryRevision,
			Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: batches[primary.index].Delivery},
		{Ref: batches[previous.index].CompletionRef, PhysicalQuery: previous.query.Digest, QueryRevision: previous.query.QueryRevision,
			Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: batches[previous.index].Delivery},
	}}
	completion.CompletionBindings = accessShapedCompletionBindings(t, header, completion.PhysicalQueries)
	recorder := &queryCompletedRecorder{}
	ports, evaluator, coordinator := workerG4CoordinatorWithObserver(t, recorder)
	ports.executeOverride = streamExecution(header, []execution.SeriesExecutionBatch{batches[primary.index], batches[previous.index]}, completion)

	result, err := coordinator.Execute(context.Background(), workerSlotRequest(header.Contract))
	if err != nil || !result.Completed || len(evaluator.requests) == 0 {
		t.Fatalf("Execute() result=%+v error=%v evaluations=%d, want the read judged as ever", result, err, len(evaluator.requests))
	}
}

// A marked primary whose algorithm declares a fold policy - ProcPort, a process's port rows finer than its identity -
// is folded and judged as ever: the fold is what the algorithm asked for, and the read is not refused by its shape
// (016 B12 section 8, the fold policy first).
func TestAMarkedPrimaryWithAFoldPolicyIsFoldedAsEver(t *testing.T) {
	header, batches := workerG4StreamFixture(t, strategy.DetectorKindProcPort)
	markUnaggregatedPrimaries(&header, "bk_target_cloud_id", "bk_target_ip", "display_name")
	rowBatches, delivery := procPortRowBatches(t, batches[0], []procPortRow{
		{value: `1`, nonListen: `"[]"`, notAccurateListen: `"[]"`, listen: `"[80]"`, protocol: `"tcp"`, bindIP: `"192.0.2.1"`},
		{value: `1`, nonListen: `"[]"`, notAccurateListen: `"null"`, listen: `"[53]"`, protocol: `"udp"`, bindIP: `"192.0.2.1"`},
	})
	completion := execution.QueryExecutionCompletion{AllRequiredCompleted: true, PhysicalQueries: []execution.PhysicalQueryCompletion{{
		Ref: batches[0].CompletionRef, PhysicalQuery: batches[0].PhysicalQuery, QueryRevision: batches[0].QueryRevision,
		Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Delivery: delivery,
	}}}
	completion.CompletionBindings = accessShapedCompletionBindings(t, header, completion.PhysicalQueries)
	recorder := &queryCompletedRecorder{}
	ports, evaluator, coordinator := workerG4CoordinatorWithObserver(t, recorder)
	ports.executeOverride = streamExecution(header, rowBatches, completion)

	result, err := coordinator.Execute(context.Background(), workerSlotRequest(header.Contract))
	if err != nil || !result.Completed || len(evaluator.requests) == 0 {
		t.Fatalf("Execute() result=%+v error=%v evaluations=%d, want the rows folded and judged", result, err, len(evaluator.requests))
	}
	for _, observation := range recorder.observations {
		if observation.QueryFailure != nil {
			t.Fatalf("query_completed reported a failure: %+v", observation.QueryFailure)
		}
	}
}
