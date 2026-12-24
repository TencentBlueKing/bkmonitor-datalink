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
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// listingSlicedSource is a slicedSource that lists a Query Group's
// dimension values by list (execution.DimensionValuesSource).
type listingSlicedSource struct {
	*slicedSource
	list func(ctx context.Context, dimensions []string, limit int, budget time.Duration) (map[string][]string, error)
}

func (source listingSlicedSource) DimensionValues(ctx context.Context, _ execution.QueryExecutionRequest, dimensions []string, limit int,
	budget time.Duration) (map[string][]string, error) {
	return source.list(ctx, dimensions, limit, budget)
}

// listingCalls is a listing that answers values, or err, and counts what it
// was asked.
type listingCalls struct {
	mu         sync.Mutex
	asked      int
	dimensions []string
	limit      int
	budget     time.Duration
}

// answering is a listing that answers values, or err; outlived, its budget
// passed - the source bounds it on its queries' clock - as a provider whose
// answer did not come in time.
func (calls *listingCalls) answering(values map[string][]string, err error, outlived bool) func(context.Context, []string, int, time.Duration) (map[string][]string, error) {
	return func(_ context.Context, dimensions []string, limit int, budget time.Duration) (map[string][]string, error) {
		calls.mu.Lock()
		calls.asked++
		calls.dimensions, calls.limit, calls.budget = dimensions, limit, budget
		calls.mu.Unlock()
		if outlived {
			return nil, fmt.Errorf("fixture: the listing outlived its %v: %w", budget, context.DeadlineExceeded)
		}
		return values, err
	}
}

// listedOutcomes is the outcome and the cut of each listing the coordinator
// said (observability.StageInputSliceValuesListed), "outcome/cut", in order.
func listedOutcomes(fixture *slicedFixture) []string {
	slicedObservationsMu.Lock()
	defer slicedObservationsMu.Unlock()
	var outcomes []string
	for _, observation := range *fixture.observations {
		if observation.Stage == observability.StageInputSliceValuesListed && observation.InputSliceValues != nil {
			outcomes = append(outcomes, observation.InputSliceValues.Outcome+"/"+observation.InputSliceValues.Cut)
		}
	}
	return outcomes
}

// pastTheLimit is a dimension's list the provider cut short: as many values
// as the limit less one, past the limit less two.
func pastTheLimit() []string {
	values := make([]string, 9_999)
	for index := range values {
		values[index] = fmt.Sprintf("10.0.%d.%d", index/250, index%250)
	}
	return values
}

// hostRangeValues is what a provider lists for hostRangeFixture: cloud of
// one value, the 24 addresses.
func hostRangeValues(fixture *slicedFixture) map[string][]string {
	values := map[string][]string{"cloud": {"0"}}
	for _, series := range fixture.source.series {
		values["host"] = append(values["host"], series.host)
	}
	return values
}

// A Query Group of hosts never read, cloud of one value and its 24 hosts
// sharing a 12-character prefix, a read of 13 series or more timed out: its
// read whole timed out by the provider, the Slot after asks its provider for
// its dimensions' values - once, cloud and host, ten thousand of each at most
// - and is cut past cloud at the hosts' common prefix, 198.51.100.0, by the
// characters that follow it, ten hosts a slice at most (015 C2 section 4.9,
// (d)). That Slot completes with every query answered, each series read
// once, its starting slices said cut on listed_values, the listing said
// complete. Cut by the fixed alphabet instead, it would have failed a level
// at a time down cloud and the prefix (TestHostsSharingALongPrefixAreReadWithoutStartingOverFromTheRoot).
func TestAColdStartIsCutByTheValuesItsProviderLists(t *testing.T) {
	fixture := hostRangeFixture(t, 13)
	fixture.source.queryMillis = 1_000
	calls := &listingCalls{}
	fixture.listing = calls.answering(hostRangeValues(fixture), nil, false)
	fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports}, 200)
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	before := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
		t.Fatalf("the Slot after the read whole: result=%+v err=%v, want it completed, every query answered", result, err)
	}
	if result.Usage.InputSliceCutOn != observability.InputSliceCutOnListedValues {
		t.Fatalf("its starting slices cut on %q, want %s", result.Usage.InputSliceCutOn, observability.InputSliceCutOnListedValues)
	}
	var reads [][]string
	for _, call := range fixture.source.calls[before:] {
		if call.timedOut {
			t.Fatalf("a slice %v timed out, want none: the listed cut holds at most ten hosts a slice", call.slice.Conditions)
		}
		if call.completed {
			reads = append(reads, call.delivered)
		}
	}
	read := countDigests(reads...)
	for _, one := range fixture.source.series {
		if read[one.digest()] != 1 {
			t.Fatalf("series %s read in %d slices, want one", one.host, read[one.digest()])
		}
	}
	if calls.asked != 1 || !reflect.DeepEqual(calls.dimensions, []string{"cloud", "host"}) || calls.limit != 10_000 || calls.budget != 2*time.Second {
		t.Fatalf("listed %d times, dimensions %v, limit %d, budget %v; want once, cloud and host, 10000, 2s", calls.asked, calls.dimensions,
			calls.limit, calls.budget)
	}
	if outcomes := listedOutcomes(fixture); !reflect.DeepEqual(outcomes, []string{"complete/listed"}) {
		t.Fatalf("listings said %v, want one complete, cut by it", outcomes)
	}
}

// The same Query Group, its hosts listed past the limit less two - cut short
// by the provider, as the hosts of a business past ten thousand are - and
// cloud listed whole of one value: each list is cut short on its own, so
// cloud is passed over and host, its values unknown, is cut at its root by
// the fixed alphabet. No slice of the Slots after the read whole is cut on
// cloud: the Query Group is read a character of host a Slot from the root,
// within the prefix's characters and three Slots, each series read once,
// where cut on cloud it would have spent two Slots more there (015 C2 section
// 4.9, (d)). The listing is said truncated, the slices cut by it.
func TestAColdStartPassesADimensionOfOneValueToCutTheOneCutShortAtItsRoot(t *testing.T) {
	fixture := hostRangeFixture(t, 13)
	fixture.source.queryMillis = 1_000
	calls := &listingCalls{}
	fixture.listing = calls.answering(map[string][]string{"cloud": {"0"}, "host": pastTheLimit()}, nil, false)
	fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports}, 200)
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	limit := 1 + len(hostRangePrefix) + 3
	for slot := 2; slot <= limit; slot++ {
		before := len(fixture.source.calls)
		result, err := fixture.coordinator.Execute(context.Background(), request)
		for _, call := range fixture.source.calls[before:] {
			for _, condition := range call.slice.Conditions {
				if condition.Dimension == "cloud" {
					t.Fatalf("Slot %d read a slice %v cut on cloud, want cloud passed over", slot, call.slice.Conditions)
				}
			}
		}
		if reason, refused := worker.InputSliceRefusal(err); refused {
			t.Fatalf("Slot %d refused %s, want it failed out of time or completed", slot, reason)
		}
		if err != nil {
			continue
		}
		if !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
			t.Fatalf("Slot %d: result=%+v, want it completed, every query answered", slot, result)
		}
		var reads [][]string
		for _, call := range fixture.source.calls[before:] {
			if call.completed {
				reads = append(reads, call.delivered)
			}
		}
		read := countDigests(reads...)
		for _, one := range fixture.source.series {
			if read[one.digest()] != 1 {
				t.Fatalf("series %s read in %d slices of the Slot that completed, want one", one.host, read[one.digest()])
			}
		}
		if outcomes := listedOutcomes(fixture); calls.asked != 1 || !reflect.DeepEqual(outcomes, []string{"truncated/listed"}) {
			t.Fatalf("listed %d times, said %v; want once, truncated, cut by it", calls.asked, outcomes)
		}
		return
	}
	t.Fatalf("still not read by Slot %d", limit)
}

// A listing that is no answer - nothing listed; the provider failing; the
// listing outliving its budget - cuts nothing: the Slot after the read whole
// is cut by the fixed alphabet on its first dimension, cloud, as before the
// listing, each said by its outcome. So is one whose first dimension is cut
// short: cut at its root by the fixed alphabet, said truncated and cut by the
// listing. It is asked once: the Slot after that, still at its cold start,
// asks nothing (015 C2 section 4.9, (d)).
func TestAColdStartsListingOfNoAnswerCutsByTheFixedAlphabet(t *testing.T) {
	for _, cell := range []struct {
		name    string
		values  map[string][]string
		err     error
		block   bool
		outcome string
	}{
		{"first cut short", map[string][]string{"cloud": pastTheLimit(), "host": {"a", "b"}}, nil, false, "truncated/listed"},
		{"empty", map[string][]string{"cloud": {}, "host": {}}, nil, false, "empty/fixed"},
		{"failed", nil, errors.New("fixture: the provider answered HTTP 502"), false, "failed/fixed"},
		{"timeout", nil, nil, true, "timeout/fixed"},
	} {
		t.Run(cell.name, func(t *testing.T) {
			fixture := hostRangeFixture(t, 13)
			fixture.source.queryMillis = 1_000
			calls := &listingCalls{}
			fixture.listing = calls.answering(cell.values, cell.err, cell.block)
			fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
				Events: fixture.ports}, 200)
			request := windowedRequest()
			readWholeTimedOut(t, fixture, request)
			for slot := 2; slot <= 3; slot++ {
				before := len(fixture.source.calls)
				_, _ = fixture.coordinator.Execute(context.Background(), request)
				if slot == 2 {
					if len(fixture.source.calls) == before || len(fixture.source.calls[before].slice.Conditions) == 0 ||
						fixture.source.calls[before].slice.Conditions[0].Dimension != "cloud" {
						t.Fatalf("Slot 2 began with %v, want a slice of cloud cut by the fixed alphabet",
							fixture.source.calls[before:min(before+1, len(fixture.source.calls))])
					}
				}
			}
			if calls.asked != 1 {
				t.Fatalf("listed %d times over two Slots, want once", calls.asked)
			}
			if outcomes := listedOutcomes(fixture); !reflect.DeepEqual(outcomes, []string{cell.outcome}) {
				t.Fatalf("listings said %v, want one %s", outcomes, cell.outcome)
			}
		})
	}
}

// A Query Group read whole that answered no series - its read did not run
// out of time, it holds no data - is read whole again, and asks for no
// values: the listing is for a cold start about to start in slices, not for
// every Query Group no read delivered a series of (015 C2 section 4.9, (d)).
func TestAQueryGroupThatAnsweredNoSeriesAsksForNoValues(t *testing.T) {
	fixture := newSlicedFixture(t, slicedHosts(4, 1<<10), sliceableFacts(), 200)
	fixture.source.series = nil
	calls := &listingCalls{}
	fixture.listing = calls.answering(map[string][]string{"host": {"a", "b"}}, nil, false)
	fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports}, 200)
	request := windowedRequest()
	for slot := 1; slot <= 2; slot++ {
		before := len(fixture.source.calls)
		if result, err := fixture.coordinator.Execute(context.Background(), request); err != nil || !result.Completed {
			t.Fatalf("Slot %d: result=%+v err=%v, want it completed with no series", slot, result, err)
		}
		for _, call := range fixture.source.calls[before:] {
			if !call.slice.IsZero() {
				t.Fatalf("Slot %d read a slice %v, want the Query Group read whole", slot, call.slice.Conditions)
			}
		}
	}
	if calls.asked != 0 {
		t.Fatalf("listed %d times, want none: the Query Group answered no series, it did not run out of time", calls.asked)
	}
}
