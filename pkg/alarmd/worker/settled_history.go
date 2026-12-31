// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"

// settledPoolSpareDivisor keeps that part of the retained pool from settled
// histories: a Slot is judged without one, and never without its own reads.
const settledPoolSpareDivisor = 4

var (
	_ execution.SettledSeriesConsumer = (*streamedExecution)(nil)
	_ execution.SettledSeriesConsumer = (*sliceReadAhead)(nil)
)

// SettledBytes is what ConsumeSeries charges batch at most: a series the Slot
// holds already takes no bookkeeping, and what a query's bindings share is
// charged with the first of its series.
func (stream *streamedExecution) SettledBytes(batch execution.SeriesExecutionBatch) uint64 {
	bytes := streamedRetainedSize(batch) + seriesBookkeepingBytes
	if stream.settledQuery != batch.PhysicalQuery {
		stream.settledQuery = batch.PhysicalQuery
		for index := range batch.Inputs {
			bytes += sharedBindingHeldBytes(&batch.Inputs[index])
		}
	}
	return bytes
}

// TakeSettled holds bytes for a settled history where the Slot is judged as
// surely as without it: within the half of its share its input and windows
// are kept to (sliceLimit), the limit of the slice it reads, past which the
// slice would be let go for it, and all but a quarter of the pool. Nothing is
// refused, and nothing learned: what is held counts to the Slot's peaks as it
// is consumed, for a history held in part and let go says nothing of what a
// series needs, and a group whose bound took it for that would have series
// turned away for a history it does without.
func (stream *streamedExecution) TakeSettled(bytes uint64) bool {
	coordinator := stream.coordinator
	if share := coordinator.qgShareBytes(); share > 0 && stream.retainedTotal()+bytes > share/2 {
		return false
	}
	// What is held already stands among the slice's others, which halves it
	// there: counted once, as the slice's own.
	if stream.slicing() && !stream.slices.unsliceable && stream.slice.input+stream.settledHeld/2+bytes > stream.sliceLimit() {
		return false
	}
	if !coordinator.takeSettled(stream, bytes) {
		return false
	}
	stream.settledHeld += bytes
	return true
}

func (coordinator *SlotExecutionCoordinator) takeSettled(stream *streamedExecution, bytes uint64) bool {
	coordinator.reservations.mu.Lock()
	defer coordinator.reservations.mu.Unlock()
	budget := coordinator.budget.MaxRetainedBytes
	if coordinator.reservations.retainedBytes+bytes > budget-budget/settledPoolSpareDivisor || !coordinator.fitsLocked(bytes) {
		return false
	}
	coordinator.reservations.retainedBytes += bytes
	coordinator.noteRetainedHighLocked()
	stream.chargeRetained(retainPhaseInput, bytes)
	return true
}

// GiveSettled gives back bytes TakeSettled holds, no more than are left.
func (stream *streamedExecution) GiveSettled(bytes uint64) {
	bytes = stream.useSettled(bytes)
	if stream.settledHeld == 0 {
		stream.settledQuery = ""
	}
	stream.unretainInput(bytes)
}

// useSettled takes up to bytes from what is held, charged already.
func (stream *streamedExecution) useSettled(bytes uint64) uint64 {
	bytes = min(bytes, stream.settledHeld)
	stream.settledHeld -= bytes
	return bytes
}

// SettledBytes, TakeSettled and GiveSettled: a slice's history is answered by
// no store (historystore.PointSliced).
func (*sliceReadAhead) SettledBytes(execution.SeriesExecutionBatch) uint64 { return 0 }

func (*sliceReadAhead) TakeSettled(uint64) bool { return false }

func (*sliceReadAhead) GiveSettled(uint64) {}
