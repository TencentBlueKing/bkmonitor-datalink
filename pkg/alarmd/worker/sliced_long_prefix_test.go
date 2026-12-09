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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// hostRangePrefix is what the addresses of a business's hosts in one range
// share: the 24 hosts of longPrefixFixture are hostRangePrefix and two digits.
const hostRangePrefix = "198.51.100.0"

// longPrefixFixture is cloudZeroFixture with its 24 hosts in one address
// range, 198.51.100.000 to 198.51.100.023: cloud "0" throughout, and the
// hosts sharing hostRangePrefix, 12 characters, where node- shares 5. Three
// hosts more, 203.0.113.0 to 2, are in another range: a slice of host's
// first level that holds series and is read whole in every Slot, the ones
// that fail out of time further down included.
func longPrefixFixture(t *testing.T, holding int) *slicedFixture {
	t.Helper()
	fixture := hostRangeFixture(t, holding)
	for index := 0; index < 3; index++ {
		other := fixture.source.series[0]
		other.host = fmt.Sprintf("203.0.113.%d", index)
		fixture.source.series = append(fixture.source.series, other)
	}
	return fixture
}

// hostRangeFixture is cloudZeroFixture with its 24 hosts in the one address
// range alone, 198.51.100.000 to 198.51.100.023, sharing hostRangePrefix.
func hostRangeFixture(t *testing.T, holding int) *slicedFixture {
	t.Helper()
	fixture := cloudZeroFixture(t, holding)
	for index := range fixture.source.series {
		fixture.source.series[index].host = fmt.Sprintf("198.51.100.%03d", index)
	}
	return fixture
}

// cloudZoneHostFacts is cloudHostFacts grouped by zone too, between cloud and
// host: the order the tree cuts a slice's other dimensions in.
func cloudZoneHostFacts() *execution.QueryPlanFacts {
	return &execution.QueryPlanFacts{Provider: execution.ProviderUQ, QueryList: []execution.QueryClause{{
		TableID: "system.cpu_summary", Dimensions: []string{"cloud", "zone", "host"},
		Functions: []execution.QueryFunction{{Method: "mean", Dimensions: []string{"cloud", "zone", "host"}}},
	}}}
}

// A Query Group of hosts never read, its first dimension of one value and its
// hosts sharing a long prefix - the host-shaped group a cold start meets on a
// general cluster - the provider timing out a read of 13 series or more. Read
// whole and timed out, it is cut by prefix on cloud, then host a character a
// Slot, as node- is (TestAFirstDimensionOfOneValueTimedOutWholeIsReadOnceItsHostsAreCut),
// but twelve characters down rather than five. Were the leaves of cloud's
// splits not folded for the next Slot - the root's, and the split whose rest,
// holding all of it, timed out - the shape would grow a leaf a level past the
// leaves a Slot starts in, be dropped as the next starts, and that one start
// over from the root: cut down again, dropped again, never read (015 C2
// section 4.9; on d.com the same loop, refused INPUT_SLICE_LEAVES_EXHAUSTED
// on the way). Within cloud's two levels, the prefix's characters and three
// Slots more, a Slot completes with every query answered, none after the
// first starting over from the root, and each series read once.
func TestHostsSharingALongPrefixAreReadWithoutStartingOverFromTheRoot(t *testing.T) {
	fixture := longPrefixFixture(t, 13)
	fixture.source.queryMillis = 1_000
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	readDownALongPrefix(t, fixture, request, 1+2+len(hostRangePrefix)+3)
}

// The same Query Group grouped by zone too, between cloud and host, zone of
// one value as cloud is: two dimensions to cut through before host, each of
// two levels whose rest holds all of it, times out and is cut further on the
// next dimension. Their empty slices fold into those rests for the next read
// (015 C2 section 4.9, f1'); kept, each such level holds 41 leaves no read
// folds, and two of them with host's chain pass the leaves a Slot starts in.
// Within cloud's and zone's two levels each, the prefix's characters and
// three Slots more, it completes as the Query Group of one such dimension
// does.
func TestHostsUnderTwoDimensionsOfOneValueSharingALongPrefixAreRead(t *testing.T) {
	fixture := longPrefixFixture(t, 13)
	for index := range fixture.source.series {
		fixture.source.series[index].zone = "a"
	}
	fixture.source.facts = cloudZoneHostFacts()
	fixture.source.queryMillis = 1_000
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	readDownALongPrefix(t, fixture, request, 1+2+2+len(hostRangePrefix)+3)
}

// The long prefix's Slot taken over midway by another replica - or this one
// restarted, its memory of shapes gone - after its tree was compacted for
// the next read, the root's slices folded, and with the backend recovered:
// the replica reads the Slot cut otherwise, whole, and completes, each
// series read once, evaluated once and its State written once over every
// attempt of either. Nothing carried from one attempt to the next holds to
// a slice (015 C2 section 4.9); a state by slice across attempts added later
// would read a series twice or miss one here first: the first replica's
// failed attempts land the hosts of the other range, and apply them.
func TestALongPrefixSlotTakenOverByAnotherReplicaReadsEachSeriesOnce(t *testing.T) {
	fixture := longPrefixFixture(t, 13)
	fixture.source.queryMillis = 1_000
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	landed := 0
	for slot := 2; slot <= 5; slot++ {
		before := len(fixture.source.calls)
		if result, err := fixture.coordinator.Execute(context.Background(), request); err == nil {
			t.Fatalf("Slot %d on the first replica: result=%+v, want it failed out of time a level down", slot, result)
		}
		for _, call := range fixture.source.calls[before:] {
			if call.completed && len(call.delivered) > 0 {
				landed++
			}
		}
	}
	if landed == 0 {
		t.Fatal("the first replica landed no slice holding a series: nothing for the second to read twice")
	}
	if leaves := worker.SliceMemory(fixture.coordinator).LeavesMax; leaves == 0 || leaves > uint64(inputslice.MaxLeaves-3) {
		t.Fatalf("the first replica keeps a shape of %d leaves, want one within the %d a Slot starts in", leaves, inputslice.MaxLeaves-3)
	}
	fixture.source.mu.Lock()
	fixture.source.timeoutBySize = false
	fixture.source.mu.Unlock()
	other := fixture.build(t, worker.Ports{Activation: fixture.ports, State: fixture.state, GapGuard: fixture.ports,
		Events: fixture.ports}, 200)
	before := len(fixture.source.calls)
	result, err := other.Execute(context.Background(), request)
	if err != nil || !result.Completed || result.QueryAvailability != execution.QueryAvailabilityAvailable {
		t.Fatalf("the Slot on the second replica: result=%+v err=%v, want it completed, every query answered", result, err)
	}
	var reads [][]string
	for _, call := range fixture.source.calls[before:] {
		if call.completed {
			reads = append(reads, call.delivered)
		}
	}
	read, events, writes := countDigests(reads...), countDigests(fixture.ports.eventBatches...), fixture.stateWrites()
	for _, one := range fixture.source.series {
		digest := one.digest()
		if read[digest] != 1 || events[digest] != 1 || writes[digest] != 1 {
			t.Fatalf("series %s: read %d times by the second replica, %d events and %d State writes over both, want one of each",
				one.host, read[digest], events[digest], writes[digest])
		}
	}
}

// readDownALongPrefix runs request again from its second Slot to limit, each
// the provider timing out a slice the shape is cut a level deeper for, until
// one completes with every query answered: none after the second starting
// over from the root (a slice of the first dimension alone timed out), none
// refused, and the one that completes reading each series in exactly one
// slice, each series evaluated once and its State written once over every
// Slot run - the retries of a Slot whose slices changed under it neither
// miss a series nor repeat one.
func readDownALongPrefix(t *testing.T, fixture *slicedFixture, request execution.SlotExecutionRequest, limit int) {
	t.Helper()
	for slot := 2; slot <= limit; slot++ {
		before := len(fixture.source.calls)
		result, err := fixture.coordinator.Execute(context.Background(), request)
		var timedOut []string
		fromRoot := false
		for _, call := range fixture.source.calls[before:] {
			if call.timedOut {
				timedOut = append(timedOut, fmt.Sprintf("%v", call.slice.Conditions))
				fromRoot = fromRoot || len(call.slice.Conditions) == 1
			}
		}
		t.Logf("Slot %d: completed %v, slices %d, deepening %d, voided %d, asked %d, timed out %v, shape leaves %d, err %v", slot,
			result.Completed, result.Usage.InputSlices, result.Usage.InputSliceTimeoutDeepening, result.Usage.InputSliceShapeVoidedMaxLeaves,
			len(fixture.source.calls)-before, timedOut, worker.SliceMemory(fixture.coordinator).LeavesMax, err)
		if fromRoot && slot > 2 {
			t.Fatalf("Slot %d started over from the root: the shape cut down so far dropped, the Query Group cut down again", slot)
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
		t.Logf("completed in Slot %d, deepening %d, %d slices", slot, result.Usage.InputSliceTimeoutDeepening, result.Usage.InputSlices)
		var reads [][]string
		for _, call := range fixture.source.calls[before:] {
			if call.completed {
				reads = append(reads, call.delivered)
			}
		}
		read, events, writes := countDigests(reads...), countDigests(fixture.ports.eventBatches...), fixture.stateWrites()
		for _, one := range fixture.source.series {
			digest := one.digest()
			if read[digest] != 1 || events[digest] != 1 || writes[digest] != 1 {
				t.Fatalf("series %s: read in %d slices of the Slot that completed, %d events and %d State writes over every Slot, want one of each",
					one.host, read[digest], events[digest], writes[digest])
			}
		}
		return
	}
	t.Fatalf("still not read by Slot %d", limit)
}
