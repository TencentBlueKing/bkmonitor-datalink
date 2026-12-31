// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A point the writer counts judge_failed or refused_no_lease is heard with why, before its result, with its group and
// period and what failed (016 B5 section 9.5): a lease not held here; past its deadline and not confirmed on - one
// that cannot be confirmed, one the store refuses; a write the sink deferred, its lease too near its deadline; a
// judgement that failed, by the step it names - an error naming none, or a step the set does not hold, is other; a
// judge answering a reason the writer does not take, or no ABNORMAL event. A point written, or written nothing for by
// a reason of its own, is heard with none.
func TestAPointCountedJudgeFailedOrRefusedNoLeaseIsHeardWithWhy(t *testing.T) {
	failed := errors.New("fixture: the store did not answer")
	for _, cell := range []struct {
		name   string
		set    func(*earlyRig)
		result string
		cause  string
		err    error
	}{
		{name: "not held", set: func(r *earlyRig) { r.leases.held = false },
			result: observability.RealtimeEarlyRefusedNoLease, cause: observability.RealtimeEarlyCauseNotHeld},
		{name: "past its deadline, nothing to confirm it", set: func(r *earlyRig) { r.leases.authority = earlyLease{deadline: earlyNow} },
			result: observability.RealtimeEarlyRefusedNoLease, cause: observability.RealtimeEarlyCauseConfirmRefused},
		{name: "past its deadline, the fence refused", set: func(r *earlyRig) {
			r.leases.authority = &confirmingLease{deadline: earlyNow.Add(-time.Minute), err: ownership.ErrStaleFence}
		}, result: observability.RealtimeEarlyRefusedNoLease, cause: observability.RealtimeEarlyCauseConfirmRefused},
		{name: "the write deferred", set: func(r *earlyRig) { r.sink.err = fmt.Errorf("write: %w", leaseExpiring{}) },
			result: observability.RealtimeEarlyRefusedNoLease, cause: observability.RealtimeEarlyCauseSinkDeferred, err: leaseExpiring{}},
		{name: "a step named", set: func(r *earlyRig) {
			r.judge.err = realtimeperiod.EarlyStepFailed(observability.RealtimeEarlyCausePeriodSlot, failed)
		}, result: observability.RealtimeEarlyJudgeFailed, cause: observability.RealtimeEarlyCausePeriodSlot, err: failed},
		{name: "no step named", set: func(r *earlyRig) { r.judge.err = failed },
			result: observability.RealtimeEarlyJudgeFailed, cause: observability.RealtimeEarlyCauseOther, err: failed},
		{name: "a step the set does not hold", set: func(r *earlyRig) { r.judge.err = realtimeperiod.EarlyStepFailed("misnamed", failed) },
			result: observability.RealtimeEarlyJudgeFailed, cause: observability.RealtimeEarlyCauseOther, err: failed},
		{name: "a reason the writer does not take", set: func(r *earlyRig) {
			r.judge.verdict = realtimeperiod.EarlyVerdict{NotWritten: "misjudged"}
		}, result: observability.RealtimeEarlyJudgeFailed, cause: observability.RealtimeEarlyCauseVerdict},
		{name: "neither an event nor a reason", set: func(r *earlyRig) { r.judge.verdict = realtimeperiod.EarlyVerdict{} },
			result: observability.RealtimeEarlyJudgeFailed, cause: observability.RealtimeEarlyCauseVerdict},
		{name: "written", result: observability.RealtimeEarlyFired},
		{name: "a reason of its own", set: func(r *earlyRig) {
			r.judge.verdict = realtimeperiod.EarlyVerdict{NotWritten: observability.RealtimeEarlyStateUnread}
		}, result: observability.RealtimeEarlyStateUnread},
		{name: "the write failed", set: func(r *earlyRig) { r.sink.err = errors.New("no ACK") }, result: observability.RealtimeEarlyWriteFailed},
	} {
		t.Run(cell.name, func(t *testing.T) {
			r := newEarlyRig(t, heldPlan(t, "7", "cpu_usage"))
			if cell.set != nil {
				r.leases.mu.Lock()
				cell.set(r)
				r.leases.mu.Unlock()
			}
			add(t, r.buckets, planOf("7"), at("a", 95, periodStart, 10))
			if result := r.next(t); result != cell.result {
				t.Fatalf("went %q, want %q", result, cell.result)
			}
			select {
			case failure := <-r.failures:
				if cell.cause == "" {
					t.Fatalf("heard %+v, want no failure", failure)
				}
				if failure.Result != cell.result || failure.Cause != cell.cause || failure.QueryGroup != group || failure.PeriodStart != periodStart {
					t.Fatalf("heard %+v, want %s/%s of %s at %d", failure, cell.result, cell.cause, group, periodStart)
				}
				if cell.cause == observability.RealtimeEarlyCauseConfirmRefused {
					var short *execution.LeaseShortError
					if !errors.As(failure.Err, &short) || errors.Is(failure.Err, ownership.ErrStaleFence) {
						t.Fatalf("heard %v, want what left the lease short, no decision about the lease", failure.Err)
					}
					if short.Err != nil && !strings.Contains(failure.Err.Error(), short.Err.Error()) {
						t.Fatalf("heard %q, want the confirmation's own error said", failure.Err)
					}
				}
				if cell.err != nil && !errors.Is(failure.Err, cell.err) {
					t.Fatalf("heard %v, want it to keep %v", failure.Err, cell.err)
				}
			default:
				if cell.cause != "" {
					t.Fatalf("heard no failure, want %s/%s", cell.result, cell.cause)
				}
			}
		})
	}
}

// The (result, cause) cells are the two closed sets under their results, each once: what the family is pre-created
// with and counts.
func TestEveryEarlyFailureCellIsAResultAndACauseOfItsSet(t *testing.T) {
	seen := map[[2]string]bool{}
	for _, cell := range observability.RealtimeEarlyFailureCells() {
		if seen[cell] {
			t.Fatalf("%v twice", cell)
		}
		seen[cell] = true
	}
	for _, cause := range observability.RealtimeEarlyJudgeCauses() {
		if !seen[[2]string{observability.RealtimeEarlyJudgeFailed, cause}] {
			t.Fatalf("judge_failed/%s not a cell", cause)
		}
	}
	for _, cause := range observability.RealtimeEarlyRefusalCauses() {
		if !seen[[2]string{observability.RealtimeEarlyRefusedNoLease, cause}] {
			t.Fatalf("refused_no_lease/%s not a cell", cause)
		}
	}
	if len(seen) != len(observability.RealtimeEarlyJudgeCauses())+len(observability.RealtimeEarlyRefusalCauses()) {
		t.Fatalf("%d cells, want one a cause", len(seen))
	}
}
