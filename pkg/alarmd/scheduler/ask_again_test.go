// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// missedRoundUnwritten is the error of an attempt whose missed round's events
// were not written.
type missedRoundUnwritten struct{}

func (missedRoundUnwritten) Error() string { return "the missed round is not judged yet" }

func (missedRoundUnwritten) OutputAway() bool { return true }

// The output found away at a Slot is tried again soon, and from the next Slot
// on as seldom as an attempt ever is, whatever ends one of them, until a Slot
// completes by its query. One given up says nothing of the output.
func TestAnOutputAwaySinceASlotBeforeIsTriedAgainAtTheLongestDelay(t *testing.T) {
	limits, at := testRecoveryLimits(), time.Unix(102, 0)
	runner, _, _ := newShareRunner(t, newMutableClock(at))
	slot := func(at execution.EvaluationTime) FrozenSlot {
		return FrozenSlot{Contract: execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{EvaluationTime: at}}}
	}
	away := execution.SlotExecutionResult{Result: observability.ResultRetrying, OutputAway: true}
	other := execution.SlotExecutionResult{Result: observability.ResultRetrying}
	givenUp := execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess, QueryFreeCause: execution.CauseExpiredReplay}
	judged := execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess}
	for step, test := range []struct {
		slot   execution.EvaluationTime
		result execution.SlotExecutionResult
		err    error
		want   time.Duration
	}{
		{slot: 60, result: away, want: limits.RetryMinDelay},
		{slot: 60, result: givenUp},
		{slot: 120, result: away, want: limits.RetryMaxDelay},
		{slot: 120, result: other, want: limits.RetryMaxDelay},
		{slot: 120, result: givenUp},
		{slot: 180, err: missedRoundUnwritten{}, want: limits.RetryMaxDelay},
		{slot: 180, result: judged},
		{slot: 240, result: other, want: limits.RetryMinDelay},
		{slot: 240, result: judged},
		{slot: 300, err: missedRoundUnwritten{}, want: limits.RetryMinDelay},
		{slot: 300, result: givenUp},
		{slot: 360, err: errors.New("other"), want: limits.RetryMaxDelay},
	} {
		if test.err != nil {
			runner.recordExecutionFailure(slot(test.slot), test.err, at)
		} else {
			runner.recordResult(slot(test.slot), test.result, at)
		}
		got := time.Duration(0)
		if runner.attempt != nil {
			got = runner.attempt.nextAt.Sub(at)
		}
		if got != test.want {
			t.Errorf("step %d: the next attempt at Slot %d waits %v, want %v", step+1, test.slot, got, test.want)
		}
	}
}

// The output may be away for all a Runner knows until a Slot completes by its
// query under it, and from a Slot found so on, until another completes. One
// given up says nothing of it.
func TestARequestSaysTheOutputMayBeAway(t *testing.T) {
	away := retryPending{contract.ReasonOutputACKUnknown, true}
	clock := newMutableClock(time.Unix(102, 0))
	runner, executor, _ := newShareRunnerOver(t, clock, []int64{100, 160, 220}, errors.New("other"), nil, errors.New("other"), away, errors.New("other"))
	want := []bool{true, true, false, false, true, true, false}
	for range want {
		_, _, _ = runner.RunOne(context.Background())
		clock.Advance(testRecoveryLimits().RetryMaxDelay)
	}
	var got []bool
	for _, request := range executor.requests {
		got = append(got, request.OutputMayBeAway)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the attempts say %v, want %v", got, want)
	}
	slot := FrozenSlot{Contract: execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{EvaluationTime: 60}}}
	runner.recordResult(slot, execution.SlotExecutionResult{Result: observability.ResultRetrying, OutputAway: true}, clock.Now())
	runner.recordResult(slot, execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess, QueryFreeCause: execution.CauseExpiredReplay}, clock.Now())
	if runner.outputAwaySince == (execution.FrozenExecutionContractRef{}) {
		t.Error("a Slot given up has the output taken for back")
	}
}

// Every attempt at a Slot after one that ended for a reason a later read may
// answer, or with its events not written for the output being away, says so, the one that gives it up
// among them; the next Slot's do not. An attempt that failed for anything else
// says nothing.
func TestARequestSaysItsSlotIsToBeAskedForAgainIfGivenUp(t *testing.T) {
	for _, test := range []struct {
		name string
		errs []error
		want []bool
	}{
		{"timed out, then failed another way", []error{context.DeadlineExceeded, errors.New("other")}, []bool{false, true, true, false}},
		{"failed another way", []error{errors.New("other"), errors.New("other")}, []bool{false, false, false, false}},
		{"the output away, then failed another way", []error{retryPending{contract.ReasonOutputACKUnknown, true}, errors.New("other")}, []bool{false, true, true, false}},
		{"the output away, retried for another reason", []error{retryPending{contract.ReasonSegmentWriteFailed, true}}, []bool{false, true, false}},
		{"the output away as a missed round is judged", []error{missedRoundUnwritten{}}, []bool{false, true, false}},
		{"one topic refused", []error{retryPending{contract.ReasonOutputACKUnknown, false}}, []bool{false, false, false}},
		{"retried for its State", []error{retryPending{contract.ReasonSegmentWriteFailed, false}}, []bool{false, false, false}},
	} {
		clock := newMutableClock(time.Unix(102, 0))
		runner, executor, _ := newShareRunner(t, clock, test.errs...)
		for range test.want {
			_, _, _ = runner.RunOne(context.Background())
			clock.Advance(testRecoveryLimits().RetryMaxDelay)
		}
		if len(executor.requests) != len(test.want) {
			t.Fatalf("%s: %d attempts, want %d", test.name, len(executor.requests), len(test.want))
		}
		for index, request := range executor.requests {
			if request.AskAgain != test.want[index] {
				t.Errorf("%s: attempt %d says %t, want %t", test.name, index+1, request.AskAgain, test.want[index])
			}
		}
	}
}

// A Slot held for a reason a later read may answer keeps the ones after it
// waiting. Too late by the time it is done with, whatever it ended as, they are
// given up for that reason, and say so. One due after that is not, and neither
// is one given up behind a Slot held for anything else.
func TestASlotDueWhileAnotherWasHeldSaysItIsToBeAskedForAgain(t *testing.T) {
	slot := func(at execution.EvaluationTime, disposition ReplayDisposition) FrozenSlot {
		return FrozenSlot{Contract: execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{EvaluationTime: at}},
			Recovery: SlotRecoveryFacts{Disposition: disposition}}
	}
	judged := execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess}
	givenUp := execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess, QueryFreeCause: execution.CauseExpiredReplay}
	for _, test := range []struct {
		name  string
		held  error
		ended execution.SlotExecutionResult
		want  bool
	}{
		{"the output away, then judged", missedRoundUnwritten{}, judged, true},
		{"the output away, then given up", missedRoundUnwritten{}, givenUp, true},
		{"timed out, then judged", context.DeadlineExceeded, judged, true},
		{"failed another way, then judged", errors.New("other"), judged, false},
	} {
		runner, _, _ := newShareRunner(t, newMutableClock(time.Unix(102, 0)))
		if runner.asksAgain(slot(60, ReplayExpired)) {
			t.Fatalf("%s: a Slot is to be asked for again with none held before it", test.name)
		}
		runner.recordExecutionFailure(slot(60, ReplayLive), test.held, time.Unix(100, 0))
		runner.recordResult(slot(60, ReplayLive), test.ended, time.Unix(480, 0))
		runner.recordResult(slot(120, ReplayLive), judged, time.Unix(481, 0))
		ranged := slot(180, ReplayLive)
		ranged.ExpiredRange = &execution.ExpiredRangeProjectionV1{}
		if got := runner.asksAgain(slot(180, ReplayExpired)); got != test.want {
			t.Errorf("%s: a Slot due meanwhile and given up says %t, want %t", test.name, got, test.want)
		}
		if got := runner.asksAgain(ranged); got != test.want {
			t.Errorf("%s: a range of them says %t, want %t", test.name, got, test.want)
		}
		if runner.asksAgain(slot(180, ReplayLive)) || runner.asksAgain(slot(540, ReplayExpired)) {
			t.Errorf("%s: a Slot not given up, or due after it, says it is to be asked for again", test.name)
		}
	}
}
