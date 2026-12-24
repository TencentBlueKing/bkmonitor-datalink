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
	"time"
)

// A realtime Query Group split into more pieces is a line of its own, named, with the group, the pieces it had and
// has, and why (016 B9 section 11, 3c).
func TestARealtimePieceSplitIsALineWithTheGroupThePiecesAndWhy(t *testing.T) {
	if component, stage := NormalizeComponentStage(ComponentControlPlane, StageRealtimePieceSplit); component != ComponentControlPlane ||
		stage != StageRealtimePieceSplit {
		t.Fatalf("normalized to (%s, %s), want its own name", component, stage)
	}
	var output bytes.Buffer
	now := time.Unix(1_000, 0)
	limiter, err := newScopedLogLimiter(ScopedLogLimiterConfig{Window: time.Minute, MaxEvents: 600, MaxScopes: 16}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		t.Fatal(err)
	}
	NewLoggingObserver(New("alarmd", &output), policy).Observe(context.Background(), Observation{
		Component: ComponentControlPlane, Stage: StageRealtimePieceSplit, Result: ResultSuccess, Operation: OperationTransition,
		RealtimePieceSplit: &RealtimePieceSplitFacts{QueryGroup: "qg-a", From: 4, To: 8, Reason: "n_max_zero"}})
	lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
	if len(lines) != 1 || len(lines[0]) == 0 {
		t.Fatalf("lines = %q, want one", output.String())
	}
	var line map[string]any
	if err := json.Unmarshal(lines[0], &line); err != nil {
		t.Fatal(err)
	}
	if line["split_query_group"] != "qg-a" || line["pieces_from"] != 4.0 || line["pieces_to"] != 8.0 || line["split_reason"] != "n_max_zero" {
		t.Fatalf("the split line %s, want qg-a from 4 to 8 for n_max_zero", lines[0])
	}
}
