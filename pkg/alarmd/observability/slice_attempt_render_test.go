// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import "testing"

// A failed attempt read in slices carries what it read on its slot_completed
// line, flat - a log query groups a Query Group's failed attempts by them -
// the timed-out slice's cut said beside it (SliceAttemptFacts). A line
// without them, a completed Slot's, carries none of the keys.
func TestAFailedSlicedAttemptsLineCarriesWhatItReadFlat(t *testing.T) {
	event := renderObservation(t, Observation{Component: ComponentScheduler, Stage: StageSlotCompleted, Result: ResultRetrying,
		ReasonCode: "QUERY_TIMEOUT", SliceAttempt: &SliceAttemptFacts{InputSlices: 7, InputSliceTimeouts: 1,
			InputSliceTimeoutDeepening: 3, ShapeLeaves: 85, TimedOutSlice: "host req ^19(?s:.*)$", TimedOutSliceTruncated: true,
			TimedOutSliceBytes: 900}})
	for key, want := range map[string]any{"input_slices": float64(7), "input_slice_timeouts": float64(1),
		"input_slice_timeout_deepening": float64(3), "shape_leaves": float64(85), "timed_out_slice": "host req ^19(?s:.*)$",
		"timed_out_slice_truncated": true, "timed_out_slice_bytes": float64(900)} {
		if event[key] != want {
			t.Fatalf("%s = %v, want %v on the line: %v", key, event[key], want, event)
		}
	}
	completed := renderObservation(t, Observation{Component: ComponentScheduler, Stage: StageSlotCompleted, Result: ResultRetrying,
		ReasonCode: "QUERY_TIMEOUT"})
	for _, key := range []string{"input_slices", "shape_leaves", "timed_out_slice", "timed_out_slice_truncated"} {
		if _, carried := completed[key]; carried {
			t.Fatalf("a line with no attempt's facts carries %s", key)
		}
	}
}
