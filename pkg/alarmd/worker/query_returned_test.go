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
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// laterReadMillis is how long the fake source holds each read of a Slot
// after its first (slicedSource.beforeFirst): what the later slices of a
// Slot read in slices take, and what a post-query tail timed from the first
// slice would hold.
const laterReadMillis = 150

// timedEvaluator is an evaluator that says when it was first asked, and
// holds each evaluation for hold: the downstream a post-query tail is for.
type timedEvaluator struct {
	execution.Evaluator
	hold  time.Duration
	mu    sync.Mutex
	first time.Time
}

func (evaluator *timedEvaluator) Evaluate(ctx context.Context, request execution.EvaluationRequest) (execution.EvaluationResult, error) {
	evaluator.mu.Lock()
	if evaluator.first.IsZero() {
		evaluator.first = time.Now()
	}
	evaluator.mu.Unlock()
	time.Sleep(evaluator.hold) // fixed-wait: the downstream the tail measures
	return evaluator.Evaluator.Evaluate(ctx, request)
}

// queryReturned runs request on fixture under a stage marker, as the
// scheduler's runner does (execution.WithStageMarker), and returns when the
// marker says its query returned, and when the Slot started and returned.
func queryReturned(t *testing.T, fixture *slicedFixture, request execution.SlotExecutionRequest) (queried, started, returned time.Time) {
	t.Helper()
	marker := &execution.StageMarker{}
	ctx := execution.WithStageMarker(context.Background(), marker)
	started = time.Now()
	result, err := fixture.coordinator.Execute(ctx, request)
	returned = time.Now()
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v err=%v, want the Slot completed", result, err)
	}
	queried = marker.QueryReturnedAt()
	if queried.IsZero() || queried.Before(started) || queried.After(returned) {
		t.Fatalf("the query returned at %v, want it within the Slot, %v to %v", queried, started, returned)
	}
	return queried, started, returned
}

// A Slot read in slices returns its query as its last slice returns, its
// input whole: the post-query tail the scheduler measures from it - what a
// Query Group's live reserve is the longest of (execution.LiveReserve) - is
// what follows the input, not its later slices' reads. Timed from the first
// slice, a sliced Slot's tail held every later read, the reserve grew with
// its reads, and the next Slot's read window shrank until its later slices
// started past their query deadline and were refused at the permit,
// QUERY_PERMIT_DEADLINE (015 O5). So with one consumer and with two side by
// side, each read after the first held laterReadMillis: the query returns no
// sooner than a later read after the Slot started, and the Slot returns
// within one such read of it.
func TestASlicedSlotsQueryReturnsAsItsLastSliceDoes(t *testing.T) {
	for _, k := range []int{1, 2} {
		worker.SetSliceConsumersForTest(t, k)
		fixture := newSlicedFixture(t, slicedHosts(24, 40<<10), sliceableFacts(), 200)
		fixture.queryPermits = 2
		fixture.source.beforeFirst = laterReadMillis * time.Millisecond
		fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
			Events: fixture.ports}, 200)
		plans, requirements, request := withCompletionOnlyPlan(t)
		fixture.source.plans, fixture.source.requirements = plans, requirements
		queried, started, returned := queryReturned(t, fixture, request)
		if landed := len(fixture.source.landed()); landed < 3 {
			t.Fatalf("k=%d: landed %d slices, want the Slot read in three or more", k, landed)
		}
		if tail := returned.Sub(queried); tail >= laterReadMillis*time.Millisecond {
			t.Fatalf("k=%d: the Slot returned %v after its query, past a later slice's read %dms: the tail holds the slices read after it returned",
				k, tail, laterReadMillis)
		}
		if read := queried.Sub(started); read < laterReadMillis*time.Millisecond {
			t.Fatalf("k=%d: the query returned %v after the Slot started, before a later slice's read %dms: it returned at the first slice",
				k, read, laterReadMillis)
		}
	}
}

// A Slot read whole returns its query as its one read returns, before what
// follows it: its post-query tail holds its evaluation, as before slices.
// Its evaluation held, the query returned before evaluation was first asked,
// and the Slot returned no sooner than the hold after it.
func TestAnUnslicedSlotsQueryReturnsAsItsOneReadDoes(t *testing.T) {
	const hold = 100 * time.Millisecond
	fixture := newSlicedFixture(t, slicedHosts(4, 1<<10), sliceableFacts(), 200)
	evaluator := &timedEvaluator{Evaluator: fixture.ports, hold: hold}
	fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports, Evaluator: evaluator}, 200)
	queried, _, returned := queryReturned(t, fixture, windowedRequest())
	if calls := len(fixture.source.calls); calls != 1 || !fixture.source.calls[0].slice.IsZero() {
		t.Fatalf("read in %d calls, want the Slot read whole in one", calls)
	}
	evaluator.mu.Lock()
	evaluated := evaluator.first
	evaluator.mu.Unlock()
	if evaluated.IsZero() || queried.After(evaluated) {
		t.Fatalf("the query returned at %v, evaluation first asked at %v: want the query returned before what follows it", queried, evaluated)
	}
	if tail := returned.Sub(queried); tail < hold {
		t.Fatalf("the Slot returned %v after its query, within its evaluation's %v: want the tail to hold what follows the read", tail, hold)
	}
}
