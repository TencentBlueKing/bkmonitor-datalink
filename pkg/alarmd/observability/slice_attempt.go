// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// SliceAttemptFacts is what a failed attempt of a Slot read in slices read,
// on its slot_completed line, flat: a failed attempt carries no usage (a row
// of zeros beside a failure reads as a Slot that read nothing), and without
// these a Query Group failing every Slot the same way - the same shape, the
// same slice out of time, no level deeper - could not be told from one cut
// deeper each time (015 C2 section 4.9). A completed Slot's are in its usage.
type SliceAttemptFacts struct {
	// InputSlices is the slices the attempt read, as a completed Slot's
	// usage counts them (SlotBudgetUsageFacts.InputSlices): one query for
	// each, the same key on both lines.
	InputSlices uint64
	// InputSliceTimeouts is the slices the provider timed out that the
	// attempt split, one at most an attempt as a completed Slot counts them;
	// InputSliceTimeoutDeepening the Slots in a row, this one included, that
	// cut its tree by prefix deeper for a timeout.
	InputSliceTimeouts, InputSliceTimeoutDeepening uint64
	// ShapeLeaves is the slices the attempt started in.
	ShapeLeaves uint64
	// TimedOutSlice is the last slice the provider timed out in the attempt,
	// its conditions as text, at most TimedOutSliceMaxBytes of them:
	// TimedOutSliceTruncated says it was cut, and TimedOutSliceBytes how long
	// it was whole. Empty for none.
	TimedOutSlice          string
	TimedOutSliceTruncated bool
	TimedOutSliceBytes     int
}

// TimedOutSliceMaxBytes is the most of a timed-out slice's conditions a line
// carries: a cut by prefix on a long shared prefix is a few hundred bytes.
const TimedOutSliceMaxBytes = 512
