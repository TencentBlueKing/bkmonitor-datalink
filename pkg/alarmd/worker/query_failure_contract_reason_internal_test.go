// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A query that failed on one of alarmd's own contracts - a named input, the completion's, an evaluation's - names its
// code as the line's reason, as a provider's, an admission's or a delivery's failure does: two raw series of one key
// read STREAMED_NAMED_INPUT_DUPLICATE, not internal_unknown (016 B11 section 2). A failure that names no code keeps
// internal_unknown.
func TestAQueryFailingOnAlarmdsOwnContractNamesItsCode(t *testing.T) {
	var got observability.Observation
	c := &SlotExecutionCoordinator{ports: Ports{Observer: observability.ObserverFunc(func(_ context.Context, o observability.Observation) {
		got = observability.NormalizeObservation(o)
	})}}
	for _, cell := range []struct {
		err      error
		category string
		code     string
	}{
		{fmt.Errorf("alarmd access: execute physical query: %w", namedInputError(codeStreamedNamedInputDuplicate, "alarmd worker: duplicate streamed named input")),
			observability.QueryFailureCategoryNamedInput, codeStreamedNamedInputDuplicate},
		{fmt.Errorf("alarmd worker: stream: %w", completionContractError(codeCompletionBindingMismatch, "alarmd worker: completion binding mismatch")),
			observability.QueryFailureCategoryCompletionContract, codeCompletionBindingMismatch},
		{wrapEvaluationError("EVALUATION_FAILED", errors.New("alarmd worker: evaluate series")),
			observability.QueryFailureCategoryEvaluation, "EVALUATION_FAILED"},
	} {
		c.observeQueryFailure(context.Background(), execution.OperationNormal, time.Now(), "stream_complete", cell.err)
		if got.QueryFailure == nil || got.QueryFailure.Category != cell.category || got.QueryFailure.Code != cell.code {
			t.Fatalf("%v: facts %+v, want %s/%s", cell.err, got.QueryFailure, cell.category, cell.code)
		}
		if got.ReasonCode != observability.ReasonCode(cell.code) {
			t.Fatalf("%v: reason %q, want the code %s rather than internal_unknown", cell.err, got.ReasonCode, cell.code)
		}
	}
	c.observeQueryFailure(context.Background(), execution.OperationNormal, time.Now(), "execute", errors.New("alarmd access: something else"))
	if got.ReasonCode != observability.ReasonInternalUnknown {
		t.Fatalf("an error naming no code: reason %q, want internal_unknown", got.ReasonCode)
	}
	// A contract error carrying a code this package does not name - an inner
	// error's - keeps the code on its facts and internal_unknown for its reason.
	c.observeQueryFailure(context.Background(), execution.OperationNormal, time.Now(), "stream_complete",
		completionContractError("COMPLETION_REF_MISMATCH", "alarmd worker: completion ref mismatch"))
	if got.QueryFailure == nil || got.QueryFailure.Code != "COMPLETION_REF_MISMATCH" || got.ReasonCode != observability.ReasonInternalUnknown {
		t.Fatalf("a code not named here: facts %+v, reason %q; want the code on the facts and internal_unknown", got.QueryFailure, got.ReasonCode)
	}
}

// The codes a query refused on alarmd's own contracts takes for its reason are
// the catalogue's copy of them, each once: a reason the line keeps exact, a
// bucket of the log limiter's, and contract_deterministic on a metric.
func TestTheContractCodesAreTheCataloguesQueryContractReasons(t *testing.T) {
	catalogued := map[observability.ReasonCode]bool{}
	for _, reason := range observability.QueryContractReasons {
		if catalogued[reason] {
			t.Fatalf("%s twice in the catalogue", reason)
		}
		catalogued[reason] = true
	}
	seen := map[string]bool{}
	for _, code := range contractCodes {
		if seen[code] {
			t.Fatalf("%s twice", code)
		}
		seen[code] = true
		reason := observability.ReasonCode(code)
		if !catalogued[reason] {
			t.Errorf("%s is not in observability.QueryContractReasons", code)
		}
		if got := observability.NormalizeReason(reason, observability.ResultFailed); got != reason {
			t.Errorf("%s normalizes to %q, want itself", code, got)
		}
		if got := observability.NormalizeMetricReason(observability.ComponentAccess, reason, observability.ResultFailed); got != observability.ReasonContractDeterministic {
			t.Errorf("%s reads %q on a metric, want %s", code, got, observability.ReasonContractDeterministic)
		}
	}
	if len(seen) != len(catalogued) {
		t.Fatalf("%d codes here, %d in the catalogue: the two lists differ", len(seen), len(catalogued))
	}
}
