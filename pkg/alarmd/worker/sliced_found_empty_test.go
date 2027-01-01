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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// quietGroup is a Query Group whose answers hold no series, over a storage
// that is well, stalls - every read runs out of the provider's time - or is
// just back from one: it answers, every fourth read slower than a slice is
// split for. One with scans reads those and delivers none, all of them past a
// threshold: whole it runs out of time on a storage that is well, and a slice
// takes what a slice of so many does (coldStartTakes).
type quietGroup struct {
	*coldStart
	storage string
	scans   *slicedSource
}

const (
	storageWell     = "well"
	storageStalled  = "stalled"
	storageJustBack = "just back"
)

func newQuietGroup(t *testing.T) *quietGroup {
	t.Helper()
	group := &quietGroup{coldStart: newColdStartOf(t, nil, func(int) time.Duration { return 100 * time.Millisecond }), storage: storageWell}
	group.source.millisOf = func(slice execution.InputSlice, _ int) uint64 {
		group.mu.Lock()
		defer group.mu.Unlock()
		if group.scans != nil {
			return uint64(coldStartTakes(group.scans.holding(slice)).Milliseconds())
		}
		if group.storage == storageJustBack && len(group.asked)%4 == 0 {
			return 9_000
		}
		return 100
	}
	group.source.ends = func(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error, bool) {
		group.mu.Lock()
		held := group.source.holding(request.Slice)
		if request.Slice.IsZero() {
			held = -1
		}
		group.asked = append(group.asked, held)
		stalled := group.storage == storageStalled || group.scans != nil && request.Slice.IsZero()
		group.mu.Unlock()
		if !stalled {
			return execution.QueryExecutionCompletion{}, nil, false
		}
		return group.unanswered(ctx, request, consumer, contract.ReasonQueryTimeout, coldStartProviderLimit,
			&execution.RouteAttemptFact{AttemptNo: 1, Endpoint: "http://uq", Result: execution.RouteAttemptFailed,
				ReasonCode: execution.ReasonCode(contract.ReasonQueryTimeout), Detail: execution.HTTPStatusRouteDetail(504), HTTPStatus: 504,
				Request: &execution.RequestFacts{AnswerStatus: 504, TimeoutSource: observability.QueryTimeoutSourceProviderStatus}})
	}
	return group
}

// round is the reads one round sent, its storage as given.
func (group *quietGroup) round(storage string) []int {
	group.t.Helper()
	group.storage = storage
	_, asked, err := group.attemptOf(windowedRequest())
	if err != nil {
		group.t.Fatalf("a round, the storage %s: %v", storage, err)
	}
	return asked
}

var readWhole = []int{-1}

// A Query Group with no series is one read a round. Its storage stalls for a
// round or two, and it is read in slices, its size not known to be small: that
// lasts until a round its slices are all answered in, and in little time - one
// more where the storage just back is slow for some - and the next reads it
// whole. Split finer in the slow round, it would be read in a slice or two fewer
// a round for twenty rounds and more, on a storage that has just come back.
func TestAQueryGroupFoundEmptyInSlicesIsReadWholeNext(t *testing.T) {
	for _, stalledFor := range []int{1, 2} {
		for _, back := range []string{storageWell, storageJustBack} {
			for _, readBefore := range []bool{true, false} {
				t.Run(fmt.Sprintf("stalled for %d, then %s, read before %t", stalledFor, back, readBefore), func(t *testing.T) {
					group := newQuietGroup(t)
					if readBefore {
						for range 2 {
							if asked := group.round(storageWell); !slices.Equal(asked, readWhole) {
								t.Fatalf("a round before the stall read %v, want it whole", asked)
							}
						}
					}
					for range stalledFor {
						group.round(storageStalled)
					}
					if asked := group.round(back); len(asked) < 2 {
						t.Fatalf("setup: the round after the stall read %v, not slices", asked)
					}
					if back == storageJustBack {
						if asked := group.round(storageWell); len(asked) < 2 {
							t.Fatalf("the round after a slow one read %v, want slices still", asked)
						}
					}
					for after := range 3 {
						if asked := group.round(storageWell); !slices.Equal(asked, readWhole) {
							t.Fatalf("round %d after every slice was answered in time sent %d reads, want the Query Group whole", after+1, len(asked))
						}
					}
				})
			}
		}
	}
}

// A Query Group that reads millions of series and delivers none is not read
// whole for having delivered none: whole it runs out of time every round, and
// in slices it is answered.
func TestAQueryGroupThatReadsMillionsAndDeliversNoneStaysInSlices(t *testing.T) {
	group := newQuietGroup(t)
	group.scans = &slicedSource{series: newColdStart(t).source.series}
	if asked := group.round(storageWell); !slices.Equal(asked, readWhole) {
		t.Fatalf("setup: the first round read %v, want it whole and out of time", asked)
	}
	for round := range 8 {
		if asked := group.round(storageWell); len(asked) < 2 || slices.Contains(asked, -1) {
			t.Fatalf("round %d in slices read %v, want slices and nothing whole", round+1, asked)
		}
	}
}

// A Query Group with series is not read whole for its slices having been quick:
// it is folded back over the rounds its shape is judged by, as one always was.
func TestAQueryGroupWithSeriesIsNotReadWholeForQuickSlices(t *testing.T) {
	start := newColdStartOf(t, newColdStart(t).source.series, func(held int) time.Duration {
		return 100*time.Millisecond + time.Duration(held)*10*time.Millisecond
	})
	if _, asked, err := start.attemptOf(windowedRequest()); err != nil || !slices.Equal(asked, readWhole) {
		t.Fatalf("setup: the first round read %v, err=%v; want it whole and out of time", asked, err)
	}
	for round := range 2 {
		if _, asked, err := start.attemptOf(windowedRequest()); err != nil || len(asked) < 2 || slices.Contains(asked, -1) {
			t.Fatalf("round %d in slices read %v, err=%v; want slices and nothing whole", round+1, asked, err)
		}
	}
}

// A slice answered in part, or by evidence no Level is registered for, holds no
// series for all that is known: the Query Group is not found empty by it, and
// is read in slices until a round that has every one answered whole.
func TestASliceAnsweredShortDoesNotFindItsQueryGroupEmpty(t *testing.T) {
	for _, inPart := range []bool{true, false} {
		t.Run(fmt.Sprintf("the storage's own word %t", inPart), func(t *testing.T) {
			group := newQuietGroup(t)
			group.round(storageWell)
			group.round(storageStalled)
			short := 1
			group.source.inPart = inPart
			group.source.completenessOf = func([]string) execution.Completeness {
				group.mu.Lock()
				defer group.mu.Unlock()
				if short > 0 {
					short--
					return execution.CompletenessPartial
				}
				return execution.CompletenessFull
			}
			if asked := group.round(storageWell); len(asked) < 2 || short != 0 {
				t.Fatalf("setup: read %v with %d slices to be answered short left", asked, short)
			}
			if asked := group.round(storageWell); len(asked) < 2 {
				t.Fatalf("a round with one slice answered short had the next read %v, want slices still", asked)
			}
			if asked := group.round(storageWell); !slices.Equal(asked, readWhole) {
				t.Fatalf("a round with every slice answered whole had the next send %d reads, want the Query Group whole", len(asked))
			}
		})
	}
}

// A Query Group too large to read whole, whose slices hold series from the
// first round they are answered in, stays in them. Its data gone for one
// round, it stays in them too. Gone for two, it is as one with no series, and
// is read whole; the data back, that round runs out of time, to be asked for
// again by the next, which reads it in slices.
func TestALargeQueryGroupIsReadInSlicesUntilItIsEmptyForTwoRounds(t *testing.T) {
	start := newColdStart(t)
	request := windowedRequest()
	inSlices := func(round string) {
		t.Helper()
		result, asked, err := start.attemptOf(request)
		if err != nil {
			result, asked, err = start.attemptOf(retryOf(request))
		}
		// Never whole: its largest slice may be answered in time.
		start.read(round, coldStartOnes+1, result, asked, err)
	}
	if _, asked, err := start.attemptOf(request); err != nil || !slices.Equal(asked, readWhole) {
		t.Fatalf("setup: the first round read %v, err=%v; want it whole and out of time", asked, err)
	}
	for _, round := range []string{"the second round", "the third", "the fourth", "the fifth"} {
		inSlices(round)
	}
	series := start.source.series
	empty := func(round string) {
		t.Helper()
		start.source.series = nil
		if _, asked, err := start.attemptOf(request); err != nil || len(asked) < 2 {
			t.Fatalf("%s sent reads %v, err=%v; want its slices", round, asked, err)
		}
		start.source.series = series
	}
	empty("a round with no data")
	inSlices("the data back after one")
	empty("the first of two rounds with no data")
	empty("the second")
	if result, asked, err := start.attemptOf(request); err != nil || !slices.Equal(asked, readWhole) ||
		result.QueryUnavailableReason != execution.ReasonCode(contract.ReasonQueryTimeout) {
		t.Fatalf("the data back after two: reads %v, reason %q, err=%v; want it whole and out of time", asked, result.QueryUnavailableReason, err)
	}
	if missed := start.ports.lastProgress.Missed; !missed.Transient || missed.PartJudged {
		t.Fatalf("that round is committed as %+v, want it one the next asks for again", missed)
	}
	inSlices("the round after")
}
