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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A slice holds of its input what its series not yet cut into a window
// hold: once cut, what they held is the window's to give back as it lands,
// and once landed, nothing. All the slice took as it was read is its size,
// not what it holds. A consumer's limit asked while it is between slices -
// the dispatch sizing a slice it reads ahead by it (startSliceReadAheads) -
// takes off what the consumer holds then: its others are what the Slot
// holds beside it, not clamped to nothing by a slice it has let go of (015
// C1, c1-k2-share: the slice_others_clamped probes).
func TestASliceHoldsOfItsInputWhatItsSeriesNotYetCutHold(t *testing.T) {
	fixture := newWindowedFixture(t)
	stream, coordinator := fixture.stream, fixture.stream.coordinator
	sliceBegun(stream)
	const series = 6
	const inputBytes, viewBytes, dependencyBytes = uint64(30_000), uint64(1_000), uint64(50_000)
	names := readSliceSeries(t, fixture, series, inputBytes)
	// A dependency series no PRIMARY input names, read with them.
	fixture.streamDependency(t, "dependency-only", dependencyBytes)
	stream.noteSliceInput(execution.SeriesExecutionBatch{Dataset: execution.NewDataset(nil),
		Delivery: execution.SeriesDelivery{Series: 1}}, dependencyBytes)
	read := uint64(series) * inputBytes
	if stream.slice.input != read+dependencyBytes {
		t.Fatalf("fixture: the slice took %d as it was read, want %d", stream.slice.input, read+dependencyBytes)
	}
	// As it is read, the slice holds all it took.
	if total, others := stream.boundTotal(), stream.sliceOthers(); others != total-min(total, read+dependencyBytes) ||
		stream.fill.clamped[1] {
		t.Fatalf("read, not cut: others %d of %d, clamped %v; want what the Slot holds beside the slice's %d", others, total,
			stream.fill.clamped[1], read+dependencyBytes)
	}
	// Its completion lets go of the dependency series no series of its Plan
	// reads: the slice holds the rest.
	stream.discardDependenciesWithoutPrimary()
	if total, others := stream.boundTotal(), stream.sliceOthers(); others != total-min(total, read) || stream.fill.clamped[1] {
		t.Fatalf("completed: others %d of %d, clamped %v; want what the Slot holds beside the slice's %d left", others, total,
			stream.fill.clamped[1], read)
	}
	for index, name := range names {
		fixture.mergeSeries(t, index, name, viewBytes)
	}
	if err := coordinator.applyWindow(context.Background(), stream, true); err != nil {
		t.Fatal(err)
	}
	if stream.slice.input != read+dependencyBytes || stream.retainedByPhase[retainPhaseInput] != 0 {
		t.Fatalf("fixture: the slice took %d and the input phase holds %d once landed; want %d taken and nothing held",
			stream.slice.input, stream.retainedByPhase[retainPhaseInput], read+dependencyBytes)
	}
	// Cut and landed: it took what it did, and holds none of it.
	total, inside := stream.boundTotal(), stream.applyHeld()
	for phase := range retainPhaseCount {
		inside += stream.inflightRelease(phase)
	}
	if others := stream.sliceOthers(); others != total-min(total, inside) || stream.fill.clamped[1] {
		t.Fatalf("landed: others %d of %d, clamped %v; want what the Slot holds beside a slice that holds nothing, %d", others, total,
			stream.fill.clamped[1], total-min(total, inside))
	}
}

// A slice let go as it is read - past its limit, for its children to read
// again (abandonSlice) - holds nothing of its input after: the next slice is
// read beside what the Slot holds, not beside the one let go of.
func TestASliceLetGoAsItIsReadHoldsNothingOfItsInput(t *testing.T) {
	fixture := newWindowedFixture(t)
	stream := fixture.stream
	sliceBegun(stream)
	readSliceSeries(t, fixture, 6, 30_000)
	stream.abandonSlice()
	if total, others := stream.boundTotal(), stream.sliceOthers(); others != total-min(total, stream.applyHeld()) || stream.fill.clamped[1] {
		t.Fatalf("let go: others %d of %d, clamped %v; want what the Slot holds, none of it the slice's", others, total,
			stream.fill.clamped[1])
	}
}

// readSliceSeries reads series series of the fixture's Plan into the slice
// being read, each its batch of inputBytes, as ConsumeSeries takes them.
func readSliceSeries(t *testing.T, fixture *windowedFixture, series int, inputBytes uint64) []string {
	t.Helper()
	names := make([]string, series)
	for index := range names {
		names[index] = fmt.Sprintf("series-%02d", index)
		fixture.streamInput(t, names[index], inputBytes)
		fixture.stream.noteSliceInput(execution.SeriesExecutionBatch{Dataset: execution.NewDataset(nil),
			Delivery: execution.SeriesDelivery{Series: 1}}, inputBytes)
	}
	return names
}

// streamDependency binds one series' dependency input as ConsumeSeries
// leaves it: reserved under the input phase, held by its series, in
// stream.streamed - a series no PRIMARY input of the Plan names.
func (fixture *windowedFixture) streamDependency(t *testing.T, series string, bytes uint64) {
	t.Helper()
	stream := fixture.stream
	level := fixture.due.CompiledPlan.Levels().At(0).Definition().LevelID
	consumer := execution.ConsumerRef{Plan: fixture.due.Identity, LevelID: level, HasLevel: true}
	digest := execution.SeriesIdentityDigest(series)
	binding := execution.NamedInputBinding{Consumer: consumer, RequirementID: "dependency", Role: execution.InputRoleAlgorithmDependency,
		Completeness: execution.CompletenessFull, DataState: execution.DataStateData, Disposition: execution.AccessAvailable,
		Dataset: execution.NewDataset(nil)}
	if err := stream.reserveRetainedInput(context.Background(), bytes); err != nil {
		t.Fatalf("reserve %s input: %v", series, err)
	}
	hold := stream.holdInput(digest, bytes)
	hold.bindings++
	shared, _ := stream.shared.share(binding)
	stream.streamed[streamedInputKey{consumer: consumer, series: digest, requirement: binding.RequirementID}] =
		streamedInput{shared: shared, dataset: binding.Dataset, view: binding.View}
}

// sliceBegun has stream read in slices, its first slice begun as the Slot
// begins each (beginSlice), its apply side the Slot's (the windows of a Slot
// read in slices are written through its pipeline).
func sliceBegun(stream *streamedExecution) {
	stream.slices = &sliceReading{}
	stream.beginSlice(inputslice.Leaf{}, false)
	stream.windows.started = true
	stream.windows.apply = &slotApply{coordinator: stream.coordinator, request: stream.request, header: stream.header,
		withheldNoData: make(map[execution.PlanIdentity]struct{}), attemptCensus: &attemptCensus{}}
}
