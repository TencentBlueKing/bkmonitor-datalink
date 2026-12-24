// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
)

// The Slot digests the State cache's compact tables hold are served as the
// cache reports them, one gauge with no label: a table keeping digests no
// member names is read off it, growing with the process's age.
func TestTheStateCacheServesTheSlotDigestsItsCompactTablesHold(t *testing.T) {
	recorder := NewRecorder(BuildInfo{Version: "1.0.9999", Commit: "0123456789abcdef", SchemaVersion: "v3"})
	recorder.SetStateCacheSource(func() state.StateCacheStats {
		return state.StateCacheStats{CompactSlotDigests: 37, Entries: map[string]int64{state.StateCacheEntryCompact: 500}}
	})
	samples := redisSamples(t, recorder, "alarmd_state_cache_compact_slot_digests", nil)
	if len(samples) != 1 || len(samples[0].GetLabel()) != 0 || samples[0].GetGauge().GetValue() != 37 {
		t.Fatalf("alarmd_state_cache_compact_slot_digests = %v, want one gauge of 37", samples)
	}
}
