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
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// missedReads is a source of missed rounds that takes so long over each read
// and has none of them for it.
type missedReads struct {
	start *coldStart
	takes func(read int64) time.Duration
	reads atomic.Int64
	// outcome is what became of the rounds, ask_failed when empty, and
	// slices what they were asked for in.
	outcome execution.ReaskOutcome
	mu      sync.Mutex
	slices  []execution.InputSlice
}

func (source *missedReads) ReadMissedRounds(_ context.Context, request execution.MissedReadRequest) execution.MissedRead {
	source.start.elapsed.Add(int64(source.takes(source.reads.Add(1))))
	source.mu.Lock()
	source.slices = append(source.slices, request.Slice)
	source.mu.Unlock()
	read := execution.MissedRead{Rounds: make([]execution.MissedRoundRead, len(request.Rounds))}
	for index := range read.Rounds {
		read.Rounds[index].Outcome = cmp.Or(source.outcome, execution.ReaskAskFailed)
	}
	return read
}

// missing has request ask for the round before it, which start's coordinator
// reads as takes says.
func (start *coldStart) missing(request execution.SlotExecutionRequest, takes func(read int64) time.Duration) (execution.SlotExecutionRequest, *missedReads) {
	start.t.Helper()
	reads := &missedReads{start: start, takes: takes}
	ports := workerPortsOf(start.slicedFixture)
	ports.MissedRounds = reads
	start.coordinator = start.build(start.t, ports, 200)
	round := request
	round.Contract.Slot.EvaluationTime -= 60
	round.ExpectedNextSlot -= 60
	round.Operation, round.Supplement = execution.OperationSupplement, &execution.SupplementScope{All: true}
	request.Contract.ScheduleSegmentStart = min(request.Contract.ScheduleSegmentStart, round.Contract.Slot.EvaluationTime)
	round.Contract.ScheduleSegmentStart = request.Contract.ScheduleSegmentStart
	at := round.Contract.Slot.EvaluationTime
	request.Reask = &execution.Reask{First: at, Last: at, Total: 1, Rounds: []execution.SlotExecutionRequest{round}}
	if err := request.Validate(); err != nil {
		start.t.Fatalf("fixture: %v", err)
	}
	return request, reads
}

// tenSlices is a Query Group of ten first characters, two hosts each.
func tenSlices(t *testing.T, takes func(held int) time.Duration) *coldStart {
	t.Helper()
	var series []slicedSeries
	for _, host := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"} {
		series = append(series, slicedSeries{host: host + "a", padding: 1 << 10}, slicedSeries{host: host + "b", padding: 1 << 10})
	}
	return newColdStartOf(t, series, takes)
}

// A Query Group read in slices has a round missed before it, and judging that
// takes most of an attempt's window for every slice. The slices after are the
// backend's to answer in a window of their own: the retry reads every one.
// Counted against them, the slice after the first would be asked with what
// was left and the rest of no one.
func TestJudgingAMissedRoundTakesNothingOfTheSlicesWindow(t *testing.T) {
	start := tenSlices(t, func(held int) time.Duration { return 100*time.Millisecond + time.Duration(held)*3700*time.Millisecond })
	request := windowedRequest()
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	// One slice at a time: the fixture's clock adds up what is spent at once.
	start.queryPermits = 2
	request, reads := start.missing(request, func(int64) time.Duration { return coldStartWindow * 9 / 10 })
	// The slices the Query Group is read in are the replica's to remember.
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the round on the replica asking for missed ones: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	result, asked, err := start.attemptOf(retryOf(request))
	if err != nil || !result.Completed || start.source.short(asked) || result.Usage.InputSlicesShort != 0 {
		t.Fatalf("the retry: completed %t, err=%v, reads %v, %d slices short; want every series read", result.Completed, err, asked, result.Usage.InputSlicesShort)
	}
	if count := reads.reads.Load(); count < 3 {
		t.Fatalf("the missed round was read %d times over the reads %v, want once a slice", count, asked)
	}
}

// The same of slices judged side by side: two are at their missed round as
// judging it takes more than a window, and the slices after are read in one
// that begins as it ends.
func TestJudgingAMissedRoundTakesNothingOfTheSlicesReadBesideIt(t *testing.T) {
	start := tenSlices(t, func(held int) time.Duration { return 100*time.Millisecond + time.Duration(held)*3700*time.Millisecond })
	request := windowedRequest()
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	start.queryPermits = 2
	var reads *missedReads
	judged := make(chan struct{})
	// The fixture's clock is every slice's: it moves once no read is out.
	// The first two slices may hold no series, and the window begins at the
	// first that does. The first two are held to be read side by side: with
	// the third slice read before the second, the read held for the fourth
	// would be the second's, which the other consumer waits for to complete.
	request, reads = start.missing(request, func(read int64) time.Duration {
		switch read {
		case 1:
			testwait.Until(t, "the other consumer's first slice at its missed round", func() bool { return reads.reads.Load() >= 2 })
		case 3:
			testwait.Until(t, "the other consumer's slice at its missed round", func() bool { return reads.reads.Load() >= 4 })
			start.elapsed.Add(int64(coldStartWindow + time.Second))
			close(judged)
		case 4:
			<-judged
		}
		return 0
	})
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the round on the replica asking for missed ones: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	worker.SetSliceConsumersForTest(t, 2)
	start.takes = func(int) time.Duration { return 100 * time.Millisecond }
	result, asked, err := start.attemptOf(retryOf(request))
	if err != nil || !result.Completed || start.source.short(asked) || result.Usage.InputSlicesShort != 0 {
		t.Fatalf("the retry: completed %t, err=%v, reads %v, %d slices short; want every series read", result.Completed, err, asked, result.Usage.InputSlicesShort)
	}
}

// Of two slices read side by side one runs out of time, and the one beside it
// ends its missed round after. The attempt's window ended with the first: the
// slices after are asked of no one, and wait for the round after as they do
// without a missed round.
func TestAMissedRoundBeginsNoWindowOnceASliceRanOutOfTime(t *testing.T) {
	start := tenSlices(t, func(held int) time.Duration { return 100*time.Millisecond + time.Duration(held)*3700*time.Millisecond })
	request := windowedRequest()
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	start.queryPermits = 2
	var out atomic.Bool
	var after, sent atomic.Int64
	beside, spent := make(chan struct{}), make(chan struct{})
	// The missed round begun while the slice out of time is out takes the
	// rest of the window, once that slice is back and the read after it asked.
	request, _ = start.missing(request, func(int64) time.Duration {
		if !out.CompareAndSwap(true, false) {
			return 0
		}
		close(beside)
		testwait.Until(t, "the read after the slice out of time", func() bool { return after.Load() > 0 })
		start.mu.Lock()
		sent.Store(int64(len(start.asked)))
		start.mu.Unlock()
		start.elapsed.Add(int64(coldStartWindow))
		close(spent)
		return 0
	})
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the round on the replica asking for missed ones: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	worker.SetSliceConsumersForTest(t, 2)
	start.takes = func(int) time.Duration { return 100 * time.Millisecond }
	start.limited = "3a"
	var limited, ended atomic.Bool
	start.source.ends = func(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error, bool) {
		if start.source.holdsHost(request.Slice, start.limited) && limited.CompareAndSwap(false, true) {
			out.Store(true)
			<-beside
			defer ended.Store(true)
			return start.ends(ctx, request, consumer)
		}
		if ended.Load() && after.Add(1) == 1 {
			// Until the slice beside has landed too: only then is there a
			// second read after.
			<-spent
			testwait.Until(t, "the read after the missed round", func() bool { return after.Load() > 1 })
		}
		return start.ends(ctx, request, consumer)
	}
	result, asked, err := start.attemptOf(retryOf(request))
	if err != nil || !result.Completed || !start.source.short(asked) || result.Usage.InputSlicesShort == 0 {
		t.Fatalf("the retry: completed %t, err=%v, reads %v, %d slices short; want it completed with the slices after left unread",
			result.Completed, err, asked, result.Usage.InputSlicesShort)
	}
	if int64(len(asked)) != sent.Load() {
		t.Fatalf("reads %v, %d of them sent before the window ended; want none after", asked, sent.Load())
	}
}

// The round's window ends as its missed round is judged for the first of its
// slices, and the slices after are read by its retry: in the slices the round
// was read in, neither whole nor cut anew.
func TestARoundEndedInItsMissedRoundsKeepsItsSlices(t *testing.T) {
	start := newColdStart(t)
	request, reads := start.missing(windowedRequest(), func(read int64) time.Duration {
		if read == 1 {
			return coldStartWindow
		}
		return 0
	})
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 || asked[0] != -1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	result, asked, err := start.attemptOf(request)
	if err == nil || reads.reads.Load() == 0 {
		t.Fatalf("the second round completed %t with reads %v and %d of its missed round; want it ended by its window in those", result.Completed, asked, reads.reads.Load())
	}
	result, asked, err = start.attemptOf(retryOf(request))
	start.read("its retry", coldStartOnes+1, result, asked, err)
}

// A slice the attempt's window left unread was asked of no one: it says
// nothing of the backend, and its series are not judged all the same. The
// round is one to ask for again, a part of it judged.
func TestARoundWithASliceLeftUnreadIsMissed(t *testing.T) {
	start := tenSlices(t, func(int) time.Duration { return 100 * time.Millisecond })
	request := windowedRequest()
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	start.source.ends = func(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error, bool) {
		if request.FollowingRead && start.source.holdsHost(request.Slice, "7a") {
			return start.unanswered(ctx, request, consumer, contract.ReasonExecutionBudgetExhausted, 0, nil)
		}
		return start.ends(ctx, request, consumer)
	}
	result, asked, err := start.attemptOf(retryOf(request))
	if err != nil || !result.Completed || !start.source.short(asked) {
		t.Fatalf("the retry: completed %t, err=%v, reads %v; want it completed with a slice left unread", result.Completed, err, asked)
	}
	if missed := start.ports.lastProgress.Missed; !missed.Transient || !missed.PartJudged {
		t.Fatalf("the round is committed as %+v, want it missed, a part of it judged", missed)
	}
}

// A round's missed round is judged in the first of its slices, and the round
// runs out of time in the slice after. Its retry reads finer slices: every
// series is in one the missed round was asked for in, by one attempt or the
// other, and no slice is asked for it twice.
func TestARetryInFinerSlicesAsksEverySeriesForItsMissedRound(t *testing.T) {
	start := newColdStart(t)
	// One slice at a time: the slow two are not out together.
	start.queryPermits = 2
	request, reads := start.missing(windowedRequest(), func(int64) time.Duration { return 0 })
	reads.outcome = execution.ReaskReasked
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 || asked[0] != -1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	result, asked, err := start.attemptOf(request)
	first := slices.Clone(reads.slices)
	if err == nil || len(first) == 0 {
		t.Fatalf("the second round completed %t with reads %v, its missed round asked for in %d slices; want some, and it out of time", result.Completed, asked, len(first))
	}
	result, asked, err = start.attemptOf(retryOf(request))
	start.read("its retry", coldStartOnes+1, result, asked, err)
	times, left := map[string]int{}, 0
	for _, slice := range reads.slices {
		times[slice.Digest()]++
	}
	for digest, count := range times {
		if count > 1 {
			t.Errorf("the missed round is asked for %d times in the slice %s", count, digest)
		}
	}
	for _, series := range start.source.series {
		before, after := 0, 0
		for index, slice := range reads.slices {
			switch held := start.source.holdsHost(slice, series.host); {
			case held && index < len(first):
				before++
			case held:
				after++
			}
		}
		if before+after == 0 {
			t.Errorf("the missed round is never asked for of %s", series.host)
		}
		if before == 0 && after > 0 {
			left++
		}
	}
	if left == 0 {
		t.Fatalf("the first attempt asked for the missed round of every series: the case tests nothing")
	}
}
