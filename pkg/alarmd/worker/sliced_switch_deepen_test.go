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
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// switchingLongPrefixFixture is longPrefixFixture of 160 KiB series: a slice
// of three of them is past the 384 KiB a slice may retain and let go for its
// size, as a slice of 13 or more times out at the provider.
func switchingLongPrefixFixture(t *testing.T) *slicedFixture {
	t.Helper()
	fixture := longPrefixFixture(t, 13)
	for index := range fixture.source.series {
		fixture.source.series[index].padding = 160 << 10
	}
	fixture.source.queryMillis = 1_000
	return fixture
}

// The long prefix's Query Group of 160 KiB series: in each Slot a slice of
// the prefix holding most of it times out at the provider and is split a
// level deeper, while a slice beside it holding a few is let go for its size
// and splits the tree by its values' ends - the tree switched (015 C2
// section 4.8). Kept as the Slot started, its retry lost the split for the
// timeout with the switch, and read the same slices every Slot: on the code
// before, 29 Slots in a row each failed on the same slice (d.com, 11-29).
// Keeping that split with the switch left out, the Query Group is read down
// the prefix within cloud's two levels, the prefix's characters and three
// Slots more, each series read once, as one that does not switch is
// (TestHostsSharingALongPrefixAreReadWithoutStartingOverFromTheRoot).
func TestALongPrefixWhoseSliceSwitchesAsAnotherTimesOutIsReadDown(t *testing.T) {
	fixture := switchingLongPrefixFixture(t)
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	readDownALongPrefix(t, fixture, request, 1+2+len(hostRangePrefix)+3)
}

// Every failed attempt of that Query Group says on its line what it read
// (worker.SliceAttemptOf): the slices it read and started in, the timeout
// it split and the slice the provider timed out; read down the prefix, no
// three in a row time out on the same slice - what a Query Group failing
// the same way every Slot shows, beside the same leaves started in (015 C2
// section 4.9). The leaves started in alone tell nothing: compacted for the
// next read, a shape read down a level keeps as many. A Slot that completes
// carries none: its usage says it.
func TestAFailedAttemptReadInSlicesSaysWhatItRead(t *testing.T) {
	fixture := switchingLongPrefixFixture(t)
	request := windowedRequest()
	readWholeTimedOut(t, fixture, request)
	var timedOut []string
	for slot := 2; slot <= 1+2+len(hostRangePrefix)+3; slot++ {
		result, err := fixture.coordinator.Execute(context.Background(), request)
		facts := worker.SliceAttemptOf(err)
		if err == nil {
			if facts != nil || !result.Completed {
				t.Fatalf("Slot %d completed %v with %+v, want completed and no attempt's facts", slot, result.Completed, facts)
			}
			return
		}
		if facts == nil {
			t.Fatalf("Slot %d failed (%v) saying nothing it read in slices", slot, err)
		}
		if facts.InputSlices == 0 || facts.ShapeLeaves == 0 || facts.InputSliceTimeouts != 1 || facts.TimedOutSlice == "" ||
			facts.TimedOutSliceTruncated || facts.TimedOutSliceBytes != len(facts.TimedOutSlice) {
			t.Fatalf("Slot %d failed saying %+v, want its slices read and started in, one timeout split and the slice timed out", slot, facts)
		}
		if !strings.HasPrefix(facts.TimedOutSlice, "cloud req ^0(?s:.*)$") {
			t.Fatalf("Slot %d: timed out slice %q, want its conditions from cloud's", slot, facts.TimedOutSlice)
		}
		timedOut = append(timedOut, facts.TimedOutSlice)
		if n := len(timedOut); n >= 3 && timedOut[n-1] == timedOut[n-2] && timedOut[n-2] == timedOut[n-3] {
			t.Fatalf("three failed attempts in a row timed out on %q: %q", timedOut[n-1], timedOut)
		}
	}
	t.Fatalf("still not read, its attempts timing out on %q", timedOut)
}
