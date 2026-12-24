// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The merge runs as it does on the fake on a real server: past its limit it drops by rank, seals the record
// readable, and leaves no ranked index; cleared, the record is gone (016 B9 6.1, item 3, point 14).
func TestAMergeRunsOnARealServer(t *testing.T) {
	server := startNoDataServer(t)
	store := mergeStore(t, server.backend)
	ctx := context.Background()
	low := mergeSource(t, store, mergeLow, 1_000, execution.NoDataGroupMemory{GroupKey: "present", LastSeen: 1_000},
		execution.NoDataGroupMemory{GroupKey: "absent", LastSeen: 600, FirstAbsent: 660})
	high := mergeSource(t, store, mergeHigh, 900, execution.NoDataGroupMemory{GroupKey: "older", LastSeen: 900})
	result, err := store.MergeNoDataSources(ctx, mergeRequest("one", 2, nil, low, high))
	if err != nil || result.Status != execution.NoDataMerged || result.Groups != 2 || result.Dropped != 1 {
		t.Fatalf("merge = %+v, %v; want two kept, one dropped", result, err)
	}
	_, groups := mergedGroups(t, store)
	if _, kept := groups["older"]; kept || len(groups) != 2 || groups["present"].LastSeen != 1_000 {
		t.Fatalf("merged groups %v; want present and absent, the older present dropped", groups)
	}
	key, err := PlanNoDataHashKeyV2("alarmd", mergeTarget())
	if err != nil {
		t.Fatal(err)
	}
	if server.client.Exists(ctx, key+noDataMergeRankSuffix).Val() != 0 {
		t.Fatal("the ranked index outlived the truncation")
	}
	if err := store.ClearNoDataMerge(ctx, mergeTarget()); err != nil || server.client.Exists(ctx, key).Val() != 0 {
		t.Fatalf("cleared (%v), the record still there: %d", err, server.client.Exists(ctx, key).Val())
	}
}
