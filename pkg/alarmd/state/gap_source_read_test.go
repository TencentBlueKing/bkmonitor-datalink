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

// A source's marker read for a piece that inherits its history is read and not renewed, while the piece's own marker,
// read in the same load, is renewed as ever: the source stopped writing at its cutover and its marker lives out the
// life its last write gave it, not as long as the piece reads it (016 B9 6.1). The mark is the item's, not the load's.
func TestASourcesMarkerReadForAPieceIsNotRenewedWhileItsOwnIs(t *testing.T) {
	backend := &casMemoryBackend{values: make(map[string][]byte), remaining: make(map[string]time.Duration)}
	store := generationStore(t, backend)
	own := gapLoadItem("generation", nil)
	own.Identity.Shard = execution.SeriesHashShard(1, 4)
	source := gapLoadItem("generation", nil)
	source.Identity.Shard = execution.SeriesHashShard(1, 2)
	source.WithoutRenewal = true
	ownKey, err := PlanGapKeyV2("alarmd", own.Identity)
	if err != nil {
		t.Fatal(err)
	}
	sourceKey, err := PlanGapKeyV2("alarmd", source.Identity)
	if err != nil {
		t.Fatal(err)
	}
	if ownKey == sourceKey {
		t.Fatal("fixture: the piece and its source share a key, so this proves nothing")
	}
	for _, key := range []string{ownKey, sourceKey} {
		backend.values[key] = []byte("{}")
		backend.remaining[key] = time.Minute
	}
	if _, err := store.LoadGaps(context.Background(), execution.GapLoadRequest{
		Contract: frozenRef(), Items: []execution.PlanGapLoadItem{own, source},
	}); err != nil {
		t.Fatal(err)
	}
	for _, call := range backend.renewals {
		if call.Key == sourceKey {
			t.Fatalf("the load renewed the source's marker (%+v), which would keep it alive as long as the piece reads it", call)
		}
	}
	if backend.remaining[sourceKey] != time.Minute {
		t.Fatalf("the source's remaining life moved to %s", backend.remaining[sourceKey])
	}
	if backend.remaining[ownKey] != GenerationScopedFloor {
		t.Fatalf("the piece's own remaining life = %s, want it renewed to %s", backend.remaining[ownKey], GenerationScopedFloor)
	}
}
