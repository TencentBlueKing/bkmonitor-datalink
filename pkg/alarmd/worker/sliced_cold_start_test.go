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
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// coldStart is a Query Group too large to read whole, on a replica that
// remembers nothing of it - restarted, or just handed it - with the times a
// production one had: read whole the provider times it out at its 30 s; of
// its slices by first character two are slow, "1" 27.7 s and "5" 18.5 s, the
// rest a tenth of a second to one. An attempt has 40 s to read in, what its
// slow reads take one after another: what is out as they end is answered no
// more, and what is asked after is asked of no one - a normal attempt's read
// fails on its permit, a retry's completes as out of budget.
type coldStart struct {
	*slicedFixture
	t *testing.T
	// slow is a backend slow as a whole: every read that holds a series times
	// out at the 30 s, or, all, every one of any.
	slow, all bool

	mu sync.Mutex
	// elapsed is what the reads took so far, the slow ones one after another
	// or, abreast, every one of them four at once: the coordinator's clock.
	elapsed atomic.Int64
	abreast bool
	// began is when the attempt being read began, and takes how long a slice
	// of so many hosts takes; limited is a host whose slice the provider
	// times out, none when empty.
	began   time.Time
	takes   func(held int) time.Duration
	limited string
	// ranOut is the elapsed at which the first slice holding limited was read.
	ranOut int64
	// asked is the reads sent to the provider, by how many series each
	// holds; -1 is the whole Query Group.
	asked []int
}

const (
	coldStartOnes, coldStartFives = 30, 20
	coldStartWindow               = 40 * time.Second
	coldStartProviderLimit        = 30 * time.Second
	coldStartSlow                 = 3 * time.Second
)

func coldStartTakes(held int) time.Duration {
	return 100*time.Millisecond + time.Duration(held)*920*time.Millisecond
}

func newColdStart(t *testing.T) *coldStart {
	t.Helper()
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	var series []slicedSeries
	for index := range coldStartOnes {
		series = append(series, slicedSeries{host: "1" + string(alphabet[index]) + "a", padding: 1 << 10})
	}
	for index := range coldStartFives {
		series = append(series, slicedSeries{host: "5" + string(alphabet[index]) + "a", padding: 1 << 10})
	}
	series = append(series, slicedSeries{host: "2aa", padding: 1 << 10}, slicedSeries{host: "3aa", padding: 1 << 10})
	return newColdStartOf(t, series, coldStartTakes)
}

func newColdStartOf(t *testing.T, series []slicedSeries, takes func(held int) time.Duration) *coldStart {
	t.Helper()
	start := &coldStart{t: t, slicedFixture: newSlicedFixture(t, series, sliceableFacts(), 200), takes: takes}
	// Four slices read at once, as production's permits give.
	start.queryPermits = 8
	base := time.Now()
	start.now = func() time.Time { return base.Add(time.Duration(start.elapsed.Load())) }
	start.restart()
	start.source.millisOf = func(_ execution.InputSlice, delivered int) uint64 {
		return uint64(takes(delivered).Milliseconds())
	}
	start.source.ends = start.ends
	return start
}

// restart gives the Query Group a replica that remembers nothing of it, over
// the same store.
func (start *coldStart) restart() {
	start.coordinator = start.build(start.t, workerPortsOf(start.slicedFixture), 200)
}

// ends spends a read's time of its attempt's window, and ends the read the
// provider times out or the window does.
func (start *coldStart) ends(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error, bool) {
	held := start.source.holding(request.Slice)
	takes := start.takes(held)
	start.mu.Lock()
	now, began := start.now(), start.began
	switch {
	case !request.FollowingRead:
		start.began, began = now, now
	case request.Operation != execution.OperationNormal && request.AttemptStartedAt.IsZero():
		began = now
	case request.Operation != execution.OperationNormal:
		began = request.AttemptStartedAt
	}
	left := coldStartWindow - now.Sub(began)
	if left <= 0 {
		start.mu.Unlock()
		if request.Operation == execution.OperationNormal {
			return execution.QueryExecutionCompletion{}, fmt.Errorf("fixture: no permit within the window: %w", context.DeadlineExceeded), true
		}
		return start.unanswered(ctx, request, consumer, contract.ReasonExecutionBudgetExhausted, 0, nil)
	}
	if request.Slice.IsZero() {
		held = -1
	}
	start.asked = append(start.asked, held)
	if start.limited != "" && start.ranOut == 0 && start.source.holdsHost(request.Slice, start.limited) {
		start.ranOut = start.elapsed.Load()
	}
	if start.slow && (start.all || held > 0) || held < 0 {
		takes = coldStartProviderLimit
	}
	if start.limited != "" && !request.Slice.IsZero() && start.source.holdsHost(request.Slice, start.limited) {
		takes = coldStartProviderLimit
	}
	switch {
	case takes > left:
		start.elapsed.Add(int64(left))
	case start.abreast:
		start.elapsed.Add(int64(takes / 4))
	case takes >= coldStartSlow:
		start.elapsed.Add(int64(takes))
	}
	spent := coldStartWindow - left
	start.mu.Unlock()
	attempt := &execution.RouteAttemptFact{AttemptNo: 1, Endpoint: "http://uq", Result: execution.RouteAttemptFailed,
		ReasonCode: execution.ReasonCode(contract.ReasonQueryTimeout)}
	switch {
	case takes > left:
		attempt.Detail = execution.TransportRouteDetail(execution.TransportFailureTimeout)
		attempt.Timing = &execution.AttemptTiming{StartLateMillis: spent.Milliseconds(), BudgetMillis: left.Milliseconds(), ElapsedMillis: left.Milliseconds()}
		attempt.Request = &execution.RequestFacts{TimeoutSource: observability.QueryTimeoutSourceDeadlinePassed}
		return start.unanswered(ctx, request, consumer, contract.ReasonQueryTimeout, left, attempt)
	case takes == coldStartProviderLimit:
		attempt.Detail, attempt.HTTPStatus = execution.HTTPStatusRouteDetail(504), 504
		attempt.Request = &execution.RequestFacts{AnswerStatus: 504, TimeoutSource: observability.QueryTimeoutSourceProviderStatus}
		return start.unanswered(ctx, request, consumer, contract.ReasonQueryTimeout, takes, attempt)
	}
	return execution.QueryExecutionCompletion{}, nil, false
}

// unanswered is a read no answer came to, as access.Source completes it.
func (start *coldStart) unanswered(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer,
	reason string, took time.Duration, attempt *execution.RouteAttemptFact,
) (execution.QueryExecutionCompletion, error, bool) {
	header := start.source.headerFor(request)
	if err := consumer.Begin(ctx, header); err != nil {
		return execution.QueryExecutionCompletion{}, err, true
	}
	physical := execution.PhysicalQueryCompletion{Ref: "provider-result-1", PhysicalQuery: "physical-query-1",
		Range:         &execution.PhysicalQueryRange{Primary: true, AskedSeconds: 60, AcceptedSeconds: 60},
		QueryRevision: header.RequiredPhysicalQueries[0].QueryRevision, Completeness: execution.CompletenessUnavailable,
		DataState: execution.DataStateUnknown, Stats: execution.ProviderStats{QueryMillis: uint64(took.Milliseconds())}}
	if attempt != nil {
		physical.RouteFacts.Attempts = []execution.RouteAttemptFact{*attempt}
	}
	completion := execution.QueryExecutionCompletion{AllRequiredCompleted: true, PhysicalQueries: []execution.PhysicalQueryCompletion{physical}}
	completion.CompletionBindings = accessShapedCompletionBindings(start.t, header, completion.PhysicalQueries)
	for index := range completion.CompletionBindings {
		completion.CompletionBindings[index].ReasonCode = execution.ReasonCode(reason)
	}
	return completion, nil, true
}

// attemptOf runs one attempt and gives back the reads it sent.
func (start *coldStart) attemptOf(request execution.SlotExecutionRequest) (execution.SlotExecutionResult, []int, error) {
	start.mu.Lock()
	start.asked = nil
	start.mu.Unlock()
	result, err := start.coordinator.Execute(context.Background(), request)
	start.mu.Lock()
	defer start.mu.Unlock()
	return result, append([]int(nil), start.asked...), err
}

// slowOf is the reads of asked a slow backend spends its time on.
func (start *coldStart) slowOf(asked []int) int {
	if start.all {
		return len(asked)
	}
	return len(asked) - len(slices.DeleteFunc(slices.Clone(asked), func(held int) bool { return held != 0 }))
}

// retryOf is request's retry, as the scheduler sends one after a failure.
func retryOf(request execution.SlotExecutionRequest) execution.SlotExecutionRequest {
	request.Operation, request.AttemptNo = execution.OperationRetry, 2
	return request
}

// read fails the case unless the attempt completed with the Query Group
// answered, in slices each of fewer than under hosts: no read of it was made
// again as it had run out of time.
func (start *coldStart) read(attempt string, under int, result execution.SlotExecutionResult, asked []int, err error) {
	start.t.Helper()
	if err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
		start.t.Fatalf("%s: completed %t, availability %v, err=%v, reads holding %v; want it read", attempt, result.Completed, result.QueryAvailability, err, asked)
	}
	series := 0
	for _, held := range asked {
		if held < 0 || held >= under {
			start.t.Fatalf("%s read again what had run out of time: reads holding %v (-1 the whole Query Group)", attempt, asked)
		}
		series += held
	}
	if series != len(start.source.series) {
		start.t.Fatalf("%s read %d series of %d: %v", attempt, series, len(start.source.series), asked)
	}
	if limit := 125; len(asked) > limit {
		start.t.Fatalf("%s sent %d reads, want %d at most", attempt, len(asked), limit)
	}
}

// The round after a restart reads the Query Group whole and times out. The
// next reads it in slices, one slow slice taking most of its window, and ends
// before the other is back. What it learned is not lost with it: its retry
// reads neither the Query Group whole nor either slow slice as it was, the
// one that came back slow and the one cut short alike, and completes; so does
// the round after. The same with a provider that does not list the Query
// Group's values in time: cut by the alphabet, it is cut no worse.
func TestARestartedLargeQueryGroupIsReadWithinItsSecondRound(t *testing.T) {
	for _, listing := range []string{"none", "too slow"} {
		t.Run("listing "+listing, func(t *testing.T) {
			start := newColdStart(t)
			if listing == "too slow" {
				start.listing = (&listingCalls{}).answering(nil, nil, true)
				start.restart()
			}
			request := windowedRequest()
			if result, asked, err := start.attemptOf(request); err != nil || !result.Completed ||
				result.QueryAvailability != execution.QueryAvailabilityUnavailable || len(asked) != 1 || asked[0] != -1 {
				t.Fatalf("the first round: completed %t, availability %v, err=%v, reads %v; want one read whole, timed out", result.Completed, result.QueryAvailability, err, asked)
			}
			if result, asked, err := start.attemptOf(request); err == nil {
				t.Fatalf("the second round completed %t with reads %v; want it ended by its window", result.Completed, asked)
			}
			result, asked, err := start.attemptOf(retryOf(request))
			start.read("its retry", coldStartFives, result, asked, err)
			result, asked, err = start.attemptOf(request)
			start.read("the round after", coldStartFives, result, asked, err)
		})
	}
}

// Two slow slices are out together, one read ahead of the other, as the
// round's window ends the first: the round fails there, the second still out.
// Each has run too long to be asked as it was, and its retry asks neither so.
func TestARoundEndedWithSlowSlicesStillOutSplitsThemForItsRetry(t *testing.T) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	// The slices after the slow two may be out too as the round ends: those
	// come after them for what room the tree has.
	series := []slicedSeries{{host: "5aa", padding: 1 << 10}}
	for index := range coldStartOnes {
		series = append(series, slicedSeries{host: "1" + string(alphabet[index]) + "a", padding: 1 << 10})
	}
	for index := range coldStartFives {
		series = append(series, slicedSeries{host: "2" + string(alphabet[index]) + "a", padding: 1 << 10})
	}
	start := newColdStartOf(t, series, coldStartTakes)
	request := windowedRequest()
	if result, asked, err := start.attemptOf(request); err != nil || !result.Completed || len(asked) != 1 || asked[0] != -1 {
		t.Fatalf("the first round: completed %t, err=%v, reads %v; want one read whole, timed out", result.Completed, err, asked)
	}
	aheadOut := make(chan struct{})
	start.source.ends = func(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error, bool) {
		switch held := start.source.holding(request.Slice); {
		case held == coldStartFives:
			close(aheadOut)
			<-ctx.Done()
			return execution.QueryExecutionCompletion{}, ctx.Err(), true
		case held == coldStartOnes:
			select {
			case <-aheadOut:
			case <-testwait.Expired(t):
				t.Error("no slice was read ahead of the slow one")
			}
			start.elapsed.Add(int64(12 * time.Second))
			return execution.QueryExecutionCompletion{}, fmt.Errorf("fixture: the round's window ended: %w", context.DeadlineExceeded), true
		}
		return start.ends(ctx, request, consumer)
	}
	if result, asked, err := start.attemptOf(request); err == nil {
		t.Fatalf("the second round completed %t with reads %v; want it ended by its window", result.Completed, asked)
	}
	start.source.ends = start.ends
	result, asked, err := start.attemptOf(retryOf(request))
	start.read("its retry", coldStartFives, result, asked, err)
}

// A Query Group in the query cooldown as the replica restarts: the cooldown
// is carried over the restart, what the Query Group is read in is not. Its
// probe reads it whole, is timed out, and goes on in slices in the same Slot
// rather than leave it there for good; what the window leaves unread its
// retry reads, and the next probe.
func TestAProbeOfARestartedLargeQueryGroupFindsItCanBeRead(t *testing.T) {
	start := newColdStart(t)
	probe := windowedRequest()
	probe.QueryCooldownProbe = true
	if result, asked, err := start.attemptOf(probe); err == nil || asked[0] != -1 || len(asked) < 3 {
		t.Fatalf("the first probe: completed %t, availability %v, err=%v, reads %v; want it read whole, then in slices until its window ended",
			result.Completed, result.QueryAvailability, err, asked)
	}
	result, asked, err := start.attemptOf(retryOf(probe))
	// The window ended before "5" was asked: its first read is here.
	start.read("its retry", coldStartOnes, result, asked, err)
	result, asked, err = start.attemptOf(probe)
	start.read("the next probe", coldStartFives, result, asked, err)
}

// A backend slow as a whole answers no slice either. A round costs its
// attempt and one retry, both of them within a window's reads, and completes
// unanswered: three such rounds are what puts the Query Group in the query
// cooldown. A probe there costs the Query Group whole and one slice of it,
// and nothing of it is kept as the Query Group's size; and once the backend is
// back, the Query Group is read.
func TestABackendSlowAsAWholeCostsARoundTwoAttemptsAndAProbeTwoReads(t *testing.T) {
	for _, all := range []bool{true, false} {
		t.Run(fmt.Sprintf("a slice of no series too %t", all), func(t *testing.T) { backendSlowAsAWhole(t, all) })
	}
}

// backendSlowAsAWhole is the case with a slice that holds no series timed out
// too (all), or answered at once: those cost no backend anything, and say no
// more of it than nothing.
func backendSlowAsAWhole(t *testing.T, all bool) {
	start := newColdStart(t)
	start.slow, start.all = true, all
	request := windowedRequest()
	for round := 1; round <= 3; round++ {
		result, asked, err := start.attemptOf(request)
		total := start.slowOf(asked)
		if err != nil {
			if result, asked, err = start.attemptOf(retryOf(request)); err != nil {
				t.Fatalf("round %d: its retry failed too: %v, reads %v", round, err, asked)
			}
			total += start.slowOf(asked)
		}
		if !result.Completed || result.QueryAvailability != execution.QueryAvailabilityUnavailable ||
			result.QueryUnavailableReason != execution.ReasonCode(contract.ReasonQueryTimeout) {
			t.Fatalf("round %d: completed %t, availability %v, reason %q, reads %v; want it completed unanswered, timed out", round, result.Completed, result.QueryAvailability,
				result.QueryUnavailableReason, asked)
		}
		// Once cut, it is not read whole again: that is a provider's limit
		// spent to hear what the first round heard.
		if round > 1 && slices.Contains(asked, -1) {
			t.Fatalf("round %d read the Query Group whole again: %v", round, asked)
		}
		// Each attempt's window is a read and a third long at the provider's
		// limit, four read at once.
		if total > 2*(1+4) {
			t.Fatalf("round %d sent %d reads over its attempts, want 10 at most", round, total)
		}
	}
	probe := request
	probe.QueryCooldownProbe = true
	for index := range 3 {
		result, asked, err := start.attemptOf(probe)
		sent := start.slowOf(asked)
		if err != nil {
			result, asked, err = start.attemptOf(retryOf(probe))
			sent += start.slowOf(asked)
		}
		// The first may read it whole and find a slice given no time to
		// answer, its retry asking for that one; what it learned has the
		// next ask for a slice an attempt.
		t.Logf("probe %d: %d slow reads", index+1, sent)
		if limit := 3 - min(index, 1); err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityUnavailable || sent > limit {
			t.Fatalf("probe %d of a slow backend: completed %t, availability %v, err=%v, %d slow reads, the last %v; want it unanswered for %d at most",
				index+1, result.Completed, result.QueryAvailability, err, sent, asked, limit)
		}
	}
	start.slow = false
	for attempt := 1; attempt <= 3; attempt++ {
		result, asked, err := start.attemptOf(probe)
		if err != nil {
			result, asked, err = start.attemptOf(retryOf(probe))
		}
		if err == nil && result.QueryAvailability == execution.QueryAvailabilityAvailable && !start.source.short(asked) {
			return
		}
	}
	t.Fatal("the backend back, three probes read the Query Group in none of them")
}

// A large Query Group whose backend answers every slice, over longer than one
// window in all: no slice is too slow, so none is cut finer. Its normal
// attempt runs out of its window; its retry reads it to the end, late, its
// window begun again by each slice that answers. Ended at one window it would
// leave the last slices in order unread every round. With one of its first
// slices timed out by the provider, the retry ends within a window of it, the
// slices left unread counted.
func TestARetryReadsToTheEndABackendThatAnswersEverySlice(t *testing.T) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	for _, limited := range []string{"", "3a"} {
		t.Run("timed out "+limited, func(t *testing.T) {
			var series []slicedSeries
			for index := range alphabet {
				series = append(series, slicedSeries{host: alphabet[index:index+1] + "a", padding: 1 << 10}, slicedSeries{host: alphabet[index:index+1] + "b", padding: 1 << 10})
			}
			start := newColdStartOf(t, series, func(held int) time.Duration { return 100*time.Millisecond + time.Duration(held)*3700*time.Millisecond })
			start.abreast = true
			request := windowedRequest()
			if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
				t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
			}
			if result, asked, err := start.attemptOf(request); err == nil {
				t.Fatalf("the second round completed %t with reads %v; want it ended by its window", result.Completed, asked)
			}
			began := start.now()
			start.limited, start.ranOut = limited, 0
			result, asked, err := start.attemptOf(retryOf(request))
			took := start.now().Sub(began)
			left := start.elapsed.Load() - start.ranOut
			if err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
				t.Fatalf("its retry: completed %t, availability %v, err=%v, reads %v", result.Completed, result.QueryAvailability, err, asked)
			}
			if limited == "" && (start.source.short(asked) || took < coldStartWindow*3/2 || took > 2*coldStartWindow) {
				t.Fatalf("its retry took %v over %v; want every series read, over a window and a half to two", took, asked)
			}
			if limited == "" && result.Usage.InputSlicesShort != 0 {
				t.Fatalf("its retry counts %d slices short, every one answered", result.Usage.InputSlicesShort)
			}
			// Some of the slice timed out is not read: the round says so,
			// and by how many slices, and is not a round that succeeded.
			if limited != "" && (result.Usage.InputSlicesShort == 0 || !result.PhysicalQueryLoss || result.Result == observability.ResultSuccess) {
				t.Fatalf("its retry, a slice of it not read: result %q, loss %t, %d slices short of %d", result.Result, result.PhysicalQueryLoss,
					result.Usage.InputSlicesShort, result.Usage.InputSlices)
			}
			// A window from the last slice answered before it is judged, which
			// is as it comes back, not as it is asked.
			if limited != "" && (time.Duration(left) > coldStartWindow+coldStartProviderLimit/2 || took > coldStartWindow*3/2) {
				t.Fatalf("its retry took %v, %v of it after a slice timed out; want a window after at most, and the slice among its first", took, time.Duration(left))
			}
		})
	}
}

// short is whether reads holding asked left a series unread.
func (source *slicedSource) short(asked []int) bool {
	series := 0
	for _, held := range asked {
		series += max(held, 0)
	}
	return series < len(source.series)
}
