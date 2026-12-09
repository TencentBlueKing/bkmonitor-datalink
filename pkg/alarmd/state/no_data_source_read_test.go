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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A source's no-data memory read for a piece that inherits from it is read and not renewed, while the piece's own,
// read in the same request, is renewed as ever (016 B9 6.1, item 3): the mark is the item's, not the request's.
func TestASourcesNoDataMemoryReadForAPieceIsNotRenewedWhileItsOwnIs(t *testing.T) {
	backend := &casMemoryBackend{values: make(map[string][]byte), remaining: make(map[string]time.Duration)}
	store := generationStore(t, backend)
	ctx := context.Background()
	own, source := noDataLoadItemV2(), noDataLoadItemV2()
	own.Identity.Shard, source.Identity.Shard = execution.SeriesHashShard(1, 4), execution.SeriesHashShard(1, 2)
	own.Retention, source.Retention = retentionEvery(5, time.Minute), retentionEvery(5, time.Minute)
	source.WithoutRenewal = true
	var keys []string
	for _, item := range []execution.PlanNoDataLoadItem{own, source} {
		update := execution.PlanNoDataMemoryUpdate{DerivedFrom: execution.NoDataRepresentationNone, Identity: item.Identity,
			ApplyVersion: applyVersion(), ScheduleRevision: "plan-r1", RosterVersion: "TARGET_STATIC/1", PresentAsOf: noDataPresentAsOf,
			Memory: []execution.NoDataGroupMemory{{GroupKey: "group-a", LastSeen: 700, FirstAbsent: 940}}}
		applied, err := store.ApplyNoData(ctx, execution.NoDataApplyRequest{Retention: planRetention(retentionEvery(5, time.Minute)),
			Contract: frozenRef(), Items: []execution.PlanNoDataMutation{noDataMutationFrom(t, update)}})
		if err != nil || applied.Items[0].Status != execution.NoDataApplied {
			t.Fatalf("write %+v = %+v, %v", item.Identity.Shard, applied, err)
		}
		key, err := PlanNoDataHashKeyV2("alarmd", item.Identity)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
		backend.remaining[key] = time.Minute
	}
	if keys[0] == keys[1] {
		t.Fatal("fixture: the piece and its source share a key, so this proves nothing")
	}
	backend.renewals = nil
	headers, err := store.ReadNoDataHeaders(ctx, execution.NoDataLoadRequest{Contract: frozenRef(),
		Items: []execution.PlanNoDataLoadItem{own, source}})
	if err != nil || len(headers.Items) != 2 || headers.Items[1].Status != execution.NoDataMemoryFound {
		t.Fatalf("headers = %+v, %v; want both read, the source's found", headers, err)
	}
	ownRenewed := false
	for _, call := range backend.renewals {
		if call.Key == keys[1] {
			t.Fatalf("the read renewed the source's memory (%+v), which would keep it alive as long as the piece reads it", call)
		}
		ownRenewed = ownRenewed || call.Key == keys[0]
	}
	if !ownRenewed || backend.remaining[keys[1]] != time.Minute {
		t.Fatalf("own renewed %t, the source's remaining life %s; want the piece's renewed and the source's left at a minute",
			ownRenewed, backend.remaining[keys[1]])
	}
}
