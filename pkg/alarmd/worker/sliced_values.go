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
	"errors"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

const (
	// inputSliceValuesLimit is how many values of each dimension a cold
	// start's listing asks for, L (015 C2 section 4.9, (d)): the provider's
	// own limit, which it lowers anything larger asked to without a word, so
	// that a list past L-2 - the provider's answers come L or L-1 long when
	// cut short - is one cut short, and a count is all that tells it.
	inputSliceValuesLimit = 10_000
	// inputSliceValuesBudget is how long a listing may take: the cold start
	// waits for it before its first read. Past it the Query Group is cut by
	// the fixed alphabet as before; how long listings take is read off
	// worker_input_slice_values_seconds, and a longer budget waits on that.
	inputSliceValuesBudget = 2 * time.Second
)

// listedCut is the Cut a Query Group at its cold start - its read whole the
// provider timed out, no value of it ever delivered, its first dimension cut
// by the fixed alphabet otherwise - starts in from the values its
// dimensions hold as its provider lists them (015 C2 section 4.9, (d)):
// past a dimension of one value, at the common prefix of the first that
// tells values apart (inputslice.ValuesCut). Asked within
// inputSliceValuesBudget, and said (StageInputSliceValuesListed), once a
// cold start: the Slot after it is cut on the root its tree was split by
// (root_split), whatever the listing came to, and asks nothing. Each
// dimension is judged on its own, the provider cutting each list short at its
// limit on its own: listed within the limit less two it is whole, past it cut
// short, its values unknown; a dimension listed empty beside one that is not
// is one no series holds a value of, as one of one value. A listing of
// dimensions whole or cut short cuts as inputslice.ValuesCut says - past the
// dimensions of one value, the first whole at its values' common prefix or
// the first cut short at its root; one empty, failed or out of time is no
// answer, and false. The values are a
// shape only: whatever they leave out is in the split's rest, and the slices
// read whole are what proves the read complete. A cut at a dimension listed
// whole comes with its values, for the slices under it to be sized by
// (listedValues, 015 C2 section 4.10); one cut short at its root, with none.
func (coordinator *SlotExecutionCoordinator) listedCut(ctx context.Context, request execution.SlotExecutionRequest, dimensions []string) (inputslice.Cut, []string, bool) {
	lister, ok := coordinator.ports.Query.(execution.DimensionValuesSource)
	if !ok {
		return inputslice.Cut{}, nil, false
	}
	started := time.Now()
	values, err := lister.DimensionValues(ctx, execution.QueryExecutionRequest{Contract: request.Contract,
		Operation: request.Operation, AttemptNo: request.AttemptNo}, dimensions, inputSliceValuesLimit, inputSliceValuesBudget)
	took := time.Since(started)
	outcome, whole, cutShort := listingOutcome(values, err)
	var (
		cut    inputslice.Cut
		listed []string
	)
	cutBy := observability.InputSliceValuesCutFixed
	if outcome == observability.InputSliceValuesComplete || outcome == observability.InputSliceValuesTruncated {
		if values, ok := inputslice.ValuesCut(dimensions, whole, cutShort); ok {
			cut, cutBy = values, observability.InputSliceValuesCutListed
			if !cutShort[values.Dimension] {
				listed = whole[values.Dimension]
			}
		}
	}
	coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentAccess, Stage: observability.StageInputSliceValuesListed,
		Result: observability.ResultSuccess, Operation: observability.Operation(request.Operation),
		ReasonCode:       observability.ReasonNone,
		InputSliceValues: &observability.InputSliceValuesFacts{Outcome: outcome, Cut: cutBy, Seconds: took.Seconds()},
	})
	return cut, listed, !cut.IsZero()
}

// listingOutcome is how a listing came out (observability.InputSliceValuesOutcomes),
// and its dimensions listed whole and cut short: its budget passing first,
// timeout - the source bounds it on its queries' clock; another error, failed; no dimension listed a value, empty; one
// listed past the limit less two, truncated, that dimension cut short and the
// others whole; complete otherwise.
func listingOutcome(values map[string][]string, err error) (string, map[string][]string, map[string]bool) {
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		return observability.InputSliceValuesTimeout, nil, nil
	case err != nil:
		return observability.InputSliceValuesFailed, nil, nil
	}
	whole, cutShort := make(map[string][]string, len(values)), map[string]bool{}
	listed := false
	for dimension, held := range values {
		listed = listed || len(held) > 0
		if len(held) > inputSliceValuesLimit-2 {
			cutShort[dimension] = true
			continue
		}
		whole[dimension] = held
	}
	switch {
	case !listed:
		return observability.InputSliceValuesEmpty, nil, nil
	case len(cutShort) > 0:
		return observability.InputSliceValuesTruncated, whole, cutShort
	}
	return observability.InputSliceValuesComplete, whole, cutShort
}

// listedValues is a cold start's listing of the dimension its starting
// slices are cut on by the values its provider listed (015 C2 section 4.10):
// the values, the most bytes a value of it took in a slice read so far
// (bytesPerValue, zero before the first lands), and the slices split for what
// they were to hold before they were read (presplit). It is this Slot's only:
// the slices it splits are kept in its shape, the values are not.
type listedValues struct {
	dimension     string
	values        []string
	bytesPerValue uint64
	presplit      uint64
}

// listedStartingSlices is N0, how many slices a cold start cut by its listed
// values starts in for each slice read at once (015 C2 section 4.10): the
// first w slices are read with no value's bytes known, each holding at most
// 1/(listedStartingSlices*w) of the values.
const listedStartingSlices = 4

// refineListed splits the starting slices of a cold start cut by its listed
// values until each holds at most ⌈V/(N0·w)⌉ of them - V the values, w the
// slices read at once - or the tree has no room left for one more split for
// its time beside them (015 C2 section 4.10). The first slices read are read
// blind, no value's bytes known yet: holding few values each, a value
// carrying the same series as another, none is let go for its size.
func (reading *sliceReading) refineListed(width int) {
	listed := reading.listed
	if listed == nil || len(listed.values) == 0 || reading.tree == nil {
		return
	}
	most := (len(listed.values) + listedStartingSlices*max(width, 1) - 1) / (listedStartingSlices * max(width, 1))
	room := inputslice.MaxLeaves - 3 - (inputslice.PrefixSplitChildren - 1)
	queue := reading.tree.Pending()
	for len(queue) > 0 {
		leaf := queue[0]
		queue = queue[1:]
		if len(reading.tree.ValuesIn(leaf.ID, listed.dimension, listed.values)) <= most ||
			reading.tree.Leaves()+inputslice.PrefixSplitChildren-1 > room {
			continue
		}
		children, err := reading.tree.SplitByValues(leaf.ID, listed.dimension, listed.values)
		if err != nil {
			continue
		}
		queue = append(queue, children...)
	}
}

// noteListedRead keeps what a value took in slice, landed, of a cold start
// cut by its listed values: its bytes over the listed values it holds, the
// most of any slice read so far (015 C2 section 4.10). Its bytes are what it
// held of the input phase, as its limit judges it (sliceLimit).
func (reading *sliceReading) noteListedRead(slice *sliceRead, leaf inputslice.Leaf) {
	listed := reading.listed
	if listed == nil || slice.input == 0 {
		return
	}
	reading.treeMu.Lock()
	held := len(reading.tree.ValuesIn(leaf.ID, listed.dimension, listed.values))
	reading.treeMu.Unlock()
	if held > 0 {
		listed.bytesPerValue = max(listed.bytesPerValue, slice.input/uint64(held))
	}
}

// presplitListed splits, before it is read, each of the next n slices
// pending this stream is about to hand out or read ahead - busy says which
// are out already, passed over - that its listed values would take past half its limit
// (sliceLimit, the one it is read under, k's) as the slices read so far say a
// value takes (015 C2 section 4.10): by the values it holds, room made as for
// a split for its size. A slice whose split there is no room for is read as
// it is, let go and split as any slice past its limit is.
func (stream *streamedExecution) presplitListed(n int, busy func(inputslice.Leaf) bool) {
	reading := stream.slices
	if reading == nil || reading.listed == nil || reading.listed.bytesPerValue == 0 {
		return
	}
	limit := stream.sliceLimit()
	if limit == ^uint64(0) {
		return
	}
	listed := reading.listed
	for range inputslice.MaxLeaves {
		split, judged := false, 0
		for _, leaf := range reading.pending() {
			if judged == n {
				break
			}
			if busy != nil && busy(leaf) || leaf.ID == stream.slice.leaf.ID {
				continue
			}
			judged++
			reading.treeMu.Lock()
			held := reading.tree.ValuesIn(leaf.ID, listed.dimension, listed.values)
			over := len(held) > 1 && uint64(len(held))*listed.bytesPerValue > limit/2
			var err error
			if over {
				if _, err = reading.tree.SplitByValues(leaf.ID, listed.dimension, listed.values); err != nil && reading.makeRoom(err) {
					_, err = reading.tree.SplitByValues(leaf.ID, listed.dimension, listed.values)
				}
			}
			reading.treeMu.Unlock()
			if over && err == nil {
				listed.presplit++
				split = true
				break
			}
		}
		if !split {
			return
		}
	}
}
