// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

func realtimeMixedLevels(document map[string]any) {
	item := document["items"].([]any)[0].(map[string]any)
	algorithm := item["algorithms"].([]any)[0].(map[string]any)
	detect := document["detects"].([]any)[0].(map[string]any)
	var algorithms, detects []any
	for i, threshold := range []int{90, 80} {
		a, d := maps.Clone(algorithm), maps.Clone(detect)
		a["level"], d["level"] = i+1, i+1
		a["config"] = []any{[]any{map[string]any{"method": "gte", "threshold": threshold}}}
		algorithms, detects = append(algorithms, a), append(detects, d)
	}
	item["algorithms"], document["detects"] = algorithms, detects
}

// A lower crossing arrives one second before the boundary, after the
// next period's higher crossing. It can recover the higher Level in the
// same envelope even with no open alert in the copy.
func TestRealtimeEarlyLateMixedRecovery(t *testing.T) {
	var document map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	triggering(1, 1)(document)
	realtimeMixedLevels(document)
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	f := openRealtimeSwitchFullOver(t, false, raw, realtimeSwitchSeries{hosts: []string{realtimeHostB},
		configure: func(full *realtimeSwitchFull, cfg *config.Config) { startRestartLink(t, full.redis).configure(cfg) }})
	f.warmPolled(f.onlyGroup())
	group, first := f.toRealtime()
	f.hold(first)
	f.realtimeSlot(group, first, 10)
	f.readOpenAlerts()
	// Establish the same negative evidence that suffices on a single
	// Level. Here an earlier late point can still recover another Level.
	for _, end := range []int64{first + 60, first + 120, first + 180} {
		f.closeOut(end)
		f.runRealtime(group, end)
	}
	f.readOpenAlerts()
	f.readOpenAlerts()
	first += 180
	reading := scriptReading{t: t, recorder: f.metrics}
	f.clock.Store(first + 60)
	f.reader.Load().point(95, (first+60)*1000)
	f.await("higher crossing judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 1 })
	f.clock.Store(first + 61)
	f.reader.Load().point(85, (first+59)*1000)
	f.await("late lower crossing judged", func() bool { return reading.counter("alarmd_realtime_early_points_total", nil) >= 2 })
	for _, end := range []int64{first + 60, first + 120} {
		f.closeOut(end)
		f.runRealtime(group, end)
	}
	seen := map[string]bool{}
	var order []int64
	mixed := false
	for _, event := range f.sink.snapshot() {
		if event.RecordRef.SourceTime < first || seen[event.EventID] {
			continue
		}
		seen[event.EventID] = true
		order = append(order, event.RecordRef.SourceTime-first)
		if event.RecordRef.SourceTime == first && event.EventKind == contract.TriggerEventAbnormal {
			var highRecovered, lowTriggered bool
			for _, level := range event.LevelResults {
				highRecovered = highRecovered || level.LevelID == 1 && level.Result == contract.LevelResultRecovery
				lowTriggered = lowTriggered || level.LevelID == 2 && level.Result == contract.LevelResultAbnormal
			}
			mixed = highRecovered && lowTriggered
		}
	}
	if !mixed || !slices.Equal(order, []int64{0, 60}) {
		t.Fatalf("mixed recovery = %t, first deliveries = %v, want the mixed event then the higher crossing", mixed, order)
	}
}
