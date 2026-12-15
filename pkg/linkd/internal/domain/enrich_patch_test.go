// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package domain

import (
	"encoding/json"
	"testing"
)

func TestEnrichPatchIsolationAndProtectedFields(t *testing.T) {
	input := map[string]any{"labels": map[string]any{"strategy_id": 351}, "extra_data": map[string]any{"items": []any{map[string]any{"name": "old"}}}}
	first, err := NewEnrichPatch("$.labels.strategy_id", 9001)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewEnrichPatch("$.extra_data.items[0].name", "new")
	if err != nil {
		t.Fatal(err)
	}
	out, err := ApplyEnrichPatches(input, []EnrichPatch{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if out["labels"].(map[string]any)["strategy_id"] != json.Number("9001") || input["labels"].(map[string]any)["strategy_id"] != 351 {
		t.Fatal("mutated source or lost patch")
	}
	for _, path := range []string{"$", "$.labels", "$.bk_tenant_id", "$.enrich.x", "$.dimensions.x", "$.labels[*]", "$.extra_data.items[-1]"} {
		if _, err := NewEnrichPatch(path, "x"); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
	bad, _ := NewEnrichPatch("$.extra_data.items[3]", "x")
	if _, err := ApplyEnrichPatches(input, []EnrichPatch{first, bad}); err == nil {
		t.Fatal("accepted missing array index")
	}
	if input["labels"].(map[string]any)["strategy_id"] != 351 {
		t.Fatal("partial commit")
	}
}

func TestApplyEnrichPatchesPreservesJSONAndRejectsInvalidValues(t *testing.T) {
	input := map[string]any{"extra_data": map[string]any{}}
	patch := EnrichPatch{Op: "set", Path: "$.extra_data.n", Value: json.RawMessage("9007199254740993")}
	out, err := ApplyEnrichPatches(input, []EnrichPatch{patch, {Op: "set", Path: "$.extra_data.empty", Value: json.RawMessage("null")}})
	if err != nil {
		t.Fatal(err)
	}
	fields := out["extra_data"].(map[string]any)
	if value, ok := fields["empty"]; !ok || value != nil || fields["n"] != json.Number("9007199254740993") {
		t.Fatalf("changed JSON semantics: %v", fields)
	}
	for _, bad := range []EnrichPatch{
		{Op: "set", Path: "$.extra_data.x", Value: json.RawMessage("1 2")},
		{Op: "set", Path: "$.labels.x", Value: json.RawMessage("[]")},
		{Op: "set", Path: "$.title", Value: json.RawMessage("false")},
		{Op: "set", Path: "$.event_id", Value: json.RawMessage(`"new"`)},
		{Op: "set", Path: "$.extra_data[*]", Value: json.RawMessage("null")},
		{Op: "delete", Path: "$.extra_data.n", Value: json.RawMessage("1")},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("validated invalid patch to %s", bad.Path)
		}
		if _, err := ApplyEnrichPatches(input, []EnrichPatch{patch, bad}); err == nil || len(input["extra_data"].(map[string]any)) != 0 {
			t.Fatalf("invalid or partial write to %s", bad.Path)
		}
	}
}
