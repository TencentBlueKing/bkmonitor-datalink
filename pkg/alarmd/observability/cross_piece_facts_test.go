// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// A progress line that carries what its pieces 0 read judging their splits says both counts, zero said, not dropped;
// a line without them says neither (016 B9 section 6.2, item 8).
func TestAProgressLineSaysWhatItsPiecesZeroRead(t *testing.T) {
	for _, test := range []struct {
		facts *CrossPieceFacts
		want  map[string]any
	}{
		{&CrossPieceFacts{Candidates: 7}, map[string]any{"cross_piece_candidates": float64(7), "cross_piece_by_name": float64(0)}},
		{nil, map[string]any{}},
	} {
		var output bytes.Buffer
		rendererObserver{output: &output}.Observe(context.Background(), Observation{Component: ComponentProgress,
			Stage: StageProgressCommitted, Result: ResultSuccess, CrossPiece: test.facts})
		var event map[string]any
		if err := json.Unmarshal(output.Bytes(), &event); err != nil {
			t.Fatalf("decode: %v; log=%s", err, output.String())
		}
		got := map[string]any{}
		for _, key := range []string{"cross_piece_candidates", "cross_piece_by_name"} {
			if value, present := event[key]; present {
				got[key] = value
			}
		}
		if len(got) != len(test.want) {
			t.Fatalf("said %v, want %v", got, test.want)
		}
		for key, value := range test.want {
			if got[key] != value {
				t.Fatalf("said %v, want %v", got, test.want)
			}
		}
	}
}
