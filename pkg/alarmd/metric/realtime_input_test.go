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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// The realtime input readers' counts are read at scrape time, every word of every closed set a series: messages by
// result - decode_failed the sum of the decode failures - and decode failures, bad points, seeks and partitions closed
// by their reasons, as the readers count them. A worker reading no realtime input says nothing of them.
func TestTheRealtimeInputReadersCountsAreReadByName(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	if got := gatherFamily(t, r, "alarmd_realtime_messages_total"); len(got) != 0 {
		t.Fatalf("%d message series with no source, want none", len(got))
	}
	snapshot := realtimeinput.NewCounts().Snapshot()
	snapshot.Decoded = 7
	failures := realtimeinput.DecodeFailureReasons()
	snapshot.Failed[failures[0]], snapshot.Failed[failures[1]] = 2, 3
	snapshot.BadPoints[realtimeinput.BadPointReasons()[0]] = 4
	snapshot.Seeks[realtimeinput.SeekResults()[1]] = 5
	snapshot.Closed[realtimeinput.PartitionClosedReasons()[0]] = 6
	r.SetRealtimeInputSource(func() realtimeinput.CountsSnapshot { return snapshot })
	for _, family := range []struct {
		name  string
		words []string
		want  map[string]float64
	}{
		{"alarmd_realtime_messages_total", []string{"decoded", "decode_failed"}, map[string]float64{"decoded": 7, "decode_failed": 5}},
		{"alarmd_realtime_decode_failures_total", failures, map[string]float64{failures[0]: 2, failures[1]: 3}},
		{"alarmd_realtime_bad_points_total", realtimeinput.BadPointReasons(), map[string]float64{realtimeinput.BadPointReasons()[0]: 4}},
		{"alarmd_realtime_seeks_total", realtimeinput.SeekResults(), map[string]float64{realtimeinput.SeekResults()[1]: 5}},
		{"alarmd_realtime_partitions_closed_total", realtimeinput.PartitionClosedReasons(),
			map[string]float64{realtimeinput.PartitionClosedReasons()[0]: 6}},
	} {
		series := gatherFamily(t, r, family.name)
		if len(series) != len(family.words) {
			t.Fatalf("%s has %d series, want one a word of its %d", family.name, len(series), len(family.words))
		}
		for _, m := range series {
			word := m.Label[0].GetValue()
			if got := m.GetCounter().GetValue(); got != family.want[word] {
				t.Fatalf("%s{%s} = %v, want %v", family.name, word, got, family.want[word])
			}
		}
	}
}

// The readers' lag is read at scrape time as two gauges of one series each (016 B8 section 3): the most messages and
// the most seconds any partition is behind, as the snapshot says. A worker reading no realtime input says neither.
func TestTheRealtimeInputReadersLagIsReadAsTwoGauges(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	if got := gatherFamily(t, r, "alarmd_realtime_consumer_lag_seconds"); len(got) != 0 {
		t.Fatalf("%d lag series with no source, want none", len(got))
	}
	snapshot := realtimeinput.NewCounts().Snapshot()
	snapshot.LagMessages, snapshot.LagSeconds = 5, 40.5
	r.SetRealtimeInputSource(func() realtimeinput.CountsSnapshot { return snapshot })
	for name, want := range map[string]float64{"alarmd_realtime_consumer_lag_messages": 5, "alarmd_realtime_consumer_lag_seconds": 40.5} {
		series := gatherFamily(t, r, name)
		if len(series) != 1 || series[0].GetGauge().GetValue() != want {
			t.Fatalf("%s = %v, want one series of %v", name, series, want)
		}
	}
}
