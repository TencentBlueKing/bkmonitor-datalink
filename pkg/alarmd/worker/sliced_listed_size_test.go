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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// listedHostsFixture is a Query Group of hosts never read, cloud "0"
// throughout and the hosts named, each padded to padding bytes, the provider
// timing out a read of 13 series or more, and listing cloud and the hosts as
// its tag_values does: the cold start a listing cuts (015 C2 section 4.9, (d)).
func listedHostsFixture(t *testing.T, hosts []string, padding int) *slicedFixture {
	t.Helper()
	series := make([]slicedSeries, len(hosts))
	for index, host := range hosts {
		series[index] = slicedSeries{host: host, cloud: "0", padding: padding}
	}
	fixture := newSlicedFixture(t, series, cloudHostFacts(), 200)
	fixture.source.queryMillis = 1_000
	fixture.source.timeoutBySize, fixture.source.timeoutHolding = true, 13
	calls := &listingCalls{}
	fixture.listing = calls.answering(map[string][]string{"cloud": {"0"}, "host": hosts}, nil, false)
	return fixture
}

// buildListed builds fixture's coordinator with its listing, queryPermits the
// process's query permits: the slices read at once, min(4, permits/2) - 2
// for none set.
func buildListed(t *testing.T, fixture *slicedFixture, queryPermits int) {
	t.Helper()
	fixture.queryPermits = queryPermits
	fixture.coordinator = fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports}, 200)
}

// numberedHosts is count hosts 198.51.100.000 on: sharing the prefix
// 198.51.100.0 for the first hundred, ten to each next character.
func numberedHosts(count int) []string {
	hosts := make([]string, count)
	for index := range hosts {
		hosts[index] = fmt.Sprintf("198.51.100.%03d", index)
	}
	return hosts
}

// groupedHosts is the hosts of groups groups of three, 198.51.100.a0 to
// .a2, .b0 to .b2, ...: the listing cuts them past 198.51.100. into one
// slice of three for each group.
func groupedHosts(groups int) []string {
	hosts := make([]string, 0, 3*groups)
	for group := range groups {
		for index := range 3 {
			hosts = append(hosts, fmt.Sprintf("198.51.100.%c%d", 'a'+group, index))
		}
	}
	return hosts
}

// slotAfterReadWhole runs fixture's Slot after its read whole timed out, the
// cold start its listing cuts, and returns its result and the reads it made.
func slotAfterReadWhole(t *testing.T, fixture *slicedFixture) (execution.SlotExecutionResult, []slicedCall) {
	t.Helper()
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	before := len(fixture.source.calls)
	result, err := fixture.coordinator.Execute(context.Background(), request)
	if err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
		t.Fatalf("the Slot after the read whole: result=%+v err=%v, want it completed, every query answered", result, err)
	}
	return result, append([]slicedCall(nil), fixture.source.calls[before:]...)
}

// readOnceWhole fails unless every read of calls completed - none let go -
// and every series of fixture was read in exactly one of them.
func readOnceWhole(t *testing.T, fixture *slicedFixture, calls []slicedCall) {
	t.Helper()
	var reads [][]string
	for _, call := range calls {
		if !call.completed {
			t.Fatalf("the read of %v did not complete (let go or failed: %v), want every slice read whole", call.slice.Conditions, call.err)
		}
		reads = append(reads, call.delivered)
	}
	read := countDigests(reads...)
	for _, one := range fixture.source.series {
		if read[one.digest()] != 1 {
			t.Fatalf("series %s read in %d slices, want one", one.host, read[one.digest()])
		}
	}
}

// A cold start cut by the values its provider lists starts in slices of few
// of them (015 C2 section 4.10): the first slices it reads at once are read
// before any value's bytes are known, so each holds at most ⌈V/(4w)⌉ of the
// V values, w the slices read at once. 24 hosts, read two at once, are cut
// past 198.51.100.0 by their next character and each of those further: no
// read holds more than ⌈24/8⌉ = 3 hosts. Cut past the common prefix only,
// ten hosts a slice, it would read ten at once.
func TestAColdStartCutByItsListedValuesStartsInSlicesOfFewValues(t *testing.T) {
	fixture := listedHostsFixture(t, numberedHosts(24), 1<<10)
	buildListed(t, fixture, 0)
	_, calls := slotAfterReadWhole(t, fixture)
	for _, call := range calls {
		if len(call.delivered) > 3 {
			t.Fatalf("a read of %v delivered %d hosts, want at most 3 of the 24 read two at once", call.slice.Conditions, len(call.delivered))
		}
	}
	readOnceWhole(t, fixture, calls)
}

// A slice of a cold start cut by its listed values that its values would
// take past half its limit, as a slice read before it says a value takes,
// is split before it is read (015 C2 section 4.10). 24 hosts of 120 KiB, read
// one at once, start in single hosts but for 198.51.100.02, four of them,
// 480 KiB - past the slice limit of 384 KiB at most (slicedLimit). The
// slices with fewest values are read first; once one host has landed, the
// four are split before they are read, every slice read whole and none let
// go. Read as it is, the slice of four is let go for its size.
func TestASliceItsListedValuesWouldTakePastItsLimitIsSplitBeforeItIsRead(t *testing.T) {
	fixture := listedHostsFixture(t, numberedHosts(24), 120<<10)
	buildListed(t, fixture, 2)
	result, calls := slotAfterReadWhole(t, fixture)
	readOnceWhole(t, fixture, calls)
	if result.Usage.InputSliceShapePresplitForSize == 0 {
		t.Fatalf("no slice was split before it was read (presplit_for_size 0), want the four hosts of 198.51.100.02 split")
	}
}

// A slice is split before it is read by the limit of the stream that reads
// it (015 C2 section 4.10): with two consumers each reads under half the
// limit one reads under. Eight groups of three hosts of 40 KiB, 120 KiB a
// slice, read two at once: under one consumer's limit, half of it 192 KiB at
// most, no slice is split and the slices of three are read so; under two
// consumers', 96 KiB at most, the slices read after the first wave - one
// for each consumer, no value's bytes known - are split into single hosts
// first. Each reads every series once and lets none go.
//
// The limit a slice is judged by is what the Slot leaves beside what it
// holds at that moment (sliceLimit), a slice read ahead among it, which a
// loaded process may have read further. So the slices are sized for one
// consumer's half to stay above a slice with a whole slice read ahead beside
// it, (768 - 120) / 4 = 162 KiB, and for two consumers' to stay below one
// with nothing beside it, 96 KiB.
func TestASliceIsSplitBeforeItIsReadByTheLimitOfTheConsumerThatReadsIt(t *testing.T) {
	for _, cell := range []struct {
		consumers int
		split     bool
	}{{1, false}, {2, true}} {
		t.Run(fmt.Sprintf("k=%d", cell.consumers), func(t *testing.T) {
			worker.SetSliceConsumersForTest(t, cell.consumers)
			fixture := listedHostsFixture(t, groupedHosts(8), 40<<10)
			buildListed(t, fixture, 0)
			result, calls := slotAfterReadWhole(t, fixture)
			readOnceWhole(t, fixture, calls)
			threes := 0
			for _, call := range calls {
				if len(call.delivered) > 1 {
					threes++
				}
			}
			switch {
			case !cell.split && (result.Usage.InputSliceShapePresplitForSize != 0 || threes != 8):
				t.Fatalf("k=1: %d slices split before they were read, %d reads of more than one host; want none split, the eight read as they are",
					result.Usage.InputSliceShapePresplitForSize, threes)
			case cell.split && (result.Usage.InputSliceShapePresplitForSize == 0 || threes > cell.consumers):
				t.Fatalf("k=2: %d slices split before they were read, %d reads of more than one host; want them split once the first wave landed, at most %d read whole",
					result.Usage.InputSliceShapePresplitForSize, threes, cell.consumers)
			}
		})
	}
}

// A slice read ahead is split before its read ahead starts, as one handed
// out is (015 C2 section 4.10). Eight groups of three hosts of 100 KiB, 300
// KiB a slice - within the 384 KiB limit, past half of it - read two at once
// on one stream: the first slice of three is read before any value's bytes
// are known, and each slice after it, read ahead as the one before
// completes, is split into single hosts first. Read ahead as it is, a slice
// of three is read whole while the one before completes.
func TestASliceReadAheadIsSplitBeforeItsReadStarts(t *testing.T) {
	worker.SetSliceConsumersForTest(t, 1)
	fixture := listedHostsFixture(t, groupedHosts(8), 100<<10)
	buildListed(t, fixture, 0)
	_, calls := slotAfterReadWhole(t, fixture)
	readOnceWhole(t, fixture, calls)
	threes := 0
	for _, call := range calls {
		if len(call.delivered) > 1 {
			threes++
		}
	}
	if threes > 1 {
		t.Fatalf("%d reads of more than one host, want only the first, read before any value's bytes were known", threes)
	}
}

// The bytes a value takes are the most any slice read so far says, not the
// least (015 C2 section 4.10): values of a Query Group take bytes unevenly,
// and a slice its few small values sized would be let go. Nine hosts read one
// at once, each slice holding at most ⌈9/4⌉ = 3: 198.51.100.a0 alone of 150
// KiB, read first as a slice of fewest values; then, in the tree's order once
// a value's bytes are known, .b0 alone of 10 KiB, read as it is - one value is
// no split; then .c0 to .c2 of 150 KiB, 450 KiB together, past the 384 KiB
// limit; .d0 to .d2 and .e0 of 10 KiB. Sized by a0, c's slice is split before
// it is read and none is let go; sized by b0, the least, it would be read as
// it is and let go.
func TestTheBytesAValueTakesAreTheMostASliceReadSays(t *testing.T) {
	sizes := map[string]int{"a": 150 << 10, "c": 150 << 10, "b": 10 << 10, "d": 10 << 10, "e": 10 << 10}
	var hosts []string
	for _, group := range []struct {
		name  string
		count int
	}{{"a", 1}, {"b", 1}, {"c", 3}, {"d", 3}, {"e", 1}} {
		for index := range group.count {
			hosts = append(hosts, fmt.Sprintf("198.51.100.%s%d", group.name, index))
		}
	}
	fixture := listedHostsFixture(t, hosts, 0)
	for index := range fixture.source.series {
		group := fixture.source.series[index].host[len("198.51.100.") : len("198.51.100.")+1]
		fixture.source.series[index].padding = sizes[group]
	}
	// A read of six series or more times out: the nine read whole do.
	fixture.source.timeoutHolding = 6
	buildListed(t, fixture, 2)
	result, calls := slotAfterReadWhole(t, fixture)
	readOnceWhole(t, fixture, calls)
	if result.Usage.InputSliceShapePresplitForSize == 0 {
		t.Fatal("no slice was split before it was read, want c's three hosts split by the 150 KiB a0 took")
	}
}
