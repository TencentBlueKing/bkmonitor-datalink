// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"fmt"
	"testing"
)

// A Slot that holds its whole input before its first window lands, then gives
// input back window by window as its State grows - a realtime group read
// whole and applied in windows - reaches its peak when part of its input is
// already gone. The completion row reports each phase's own highest beside the
// phases' split at that peak: the input's is every series' input, held at
// once before the first merge, which the split at the peak is short of (016
// B9 3, the series bound is computed from the input's own highest).
func TestTheCompletionRowReportsEachPhasesOwnHighest(t *testing.T) {
	fixture := newWindowedFixture(t)
	stream, coordinator := fixture.stream, fixture.stream.coordinator
	// The first few series merge small and their window lands, giving their
	// input back; the rest merge large, and the windows they fill come up to
	// the share with less input beside them than the Slot first held - so
	// the Slot's peak is after its input began to go.
	const series, early = 20, 4
	const inputBytes, viewBytes, smallViewBytes = uint64(15_000), uint64(100_000), uint64(1_000)
	if series*(inputBytes+viewBytes) <= coordinator.qgShareBytes() {
		t.Fatalf("the Slot holds %d at most, under its share %d: nothing is applied in windows", series*(inputBytes+viewBytes),
			coordinator.qgShareBytes())
	}
	names := make([]string, series)
	for index := range names {
		names[index] = fmt.Sprintf("series-%02d", index)
		fixture.streamInput(t, names[index], inputBytes)
	}
	// What the State held after each merge, read off the phase the merge
	// charges its views to: a floor for the State's own highest.
	var stateSeen uint64
	for index, name := range names {
		bytes := viewBytes
		if index < early {
			bytes = smallViewBytes
		}
		fixture.mergeSeries(t, index, name, bytes)
		stateSeen = max(stateSeen, stream.phasesNow()[retainPhaseState])
		if index == early-1 {
			fixture.startWindows(t)
			if err := coordinator.applyWindow(context.Background(), stream, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := coordinator.applyWindow(context.Background(), stream, true); err != nil {
		t.Fatal(err)
	}
	if stream.windows.count < 2 {
		t.Fatalf("windows = %d, want the Slot cut by its bytes", stream.windows.count)
	}
	usage := stream.budgetUsage()
	if want := series * inputBytes; usage.RetainedInputPeakBytes != want {
		t.Fatalf("input peak %d, want %d: every series' input, held at once before the first merge", usage.RetainedInputPeakBytes, want)
	}
	if usage.RetainedInputBytes >= usage.RetainedInputPeakBytes {
		t.Fatalf("the input's share at the peak is %d, its own highest %d: this Slot does not tell the two apart",
			usage.RetainedInputBytes, usage.RetainedInputPeakBytes)
	}
	if usage.RetainedStatePeakBytes < stateSeen || usage.RetainedStatePeakBytes < usage.RetainedStateBytes ||
		usage.RetainedStatePeakBytes > coordinator.qgShareBytes() {
		t.Fatalf("State peak %d, want at least the %d seen after a merge and the %d at the Slot's peak, within the share %d",
			usage.RetainedStatePeakBytes, stateSeen, usage.RetainedStateBytes, coordinator.qgShareBytes())
	}
}

// A high only the apply side saw reaches the completion row: a slice read
// ahead lands beside the Slot's input on the read-ahead goroutine, which
// charges nothing to the Slot's side; the apply side holds while it is there,
// and it is let go before the Slot's side charges again. The input's highest
// the row carries is the apply side's, the input with that slice, joined
// into the Slot's when its goroutine ends (016 B9 3).
func TestAHighOnlyTheApplySideSawReachesTheCompletionRow(t *testing.T) {
	fixture := newWindowedFixture(t)
	stream, coordinator := fixture.stream, fixture.stream.coordinator
	const series, inputBytes, aheadBytes, heldBytes = 4, uint64(10_000), uint64(50_000), uint64(20_000)
	for index := range series {
		fixture.streamInput(t, fmt.Sprintf("series-%02d", index), inputBytes)
	}
	input := uint64(series) * inputBytes
	if total := input + aheadBytes + heldBytes; total > coordinator.qgShareBytes() {
		t.Fatalf("the case holds %d past the share %d", total, coordinator.qgShareBytes())
	}
	stream.aheadBytes.Add(aheadBytes)
	pipe := stream.applyPipeline(context.Background())
	if err := coordinator.holdRetained(pipe, heldBytes, "segment_book"); err != nil {
		t.Fatal(err)
	}
	coordinator.letGoRetained(pipe, heldBytes)
	stream.aheadBytes.Add(^(aheadBytes - 1))
	stream.peakMu.Lock()
	ownSide := stream.phasePeak
	stream.peakMu.Unlock()
	if ownSide[retainPhaseInput] >= input+aheadBytes || ownSide[retainPhaseState] >= heldBytes {
		t.Fatalf("the Slot's side saw input %d, State %d before the join: the apply side's high is not its alone",
			ownSide[retainPhaseInput], ownSide[retainPhaseState])
	}
	stream.joinApply(context.Background())
	usage := stream.budgetUsage()
	if usage.RetainedInputPeakBytes != input+aheadBytes || usage.RetainedStatePeakBytes != heldBytes {
		t.Fatalf("the row's highs input %d, State %d; want the apply side's %d and %d", usage.RetainedInputPeakBytes,
			usage.RetainedStatePeakBytes, input+aheadBytes, heldBytes)
	}
}
