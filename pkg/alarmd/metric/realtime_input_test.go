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
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// The realtime input readers' counts are read at scrape time, every word of every closed set a series: messages by
// decoder and result - decode_failed the sum of the decoder's decode failures - and decode failures by decoder and
// reason (016 section 5.6), bad points, seeks and partitions closed by their reasons, as the readers count them. A
// worker reading no realtime input says nothing of them.
func TestTheRealtimeInputReadersCountsAreReadByName(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	if got := gatherFamily(t, r, "alarmd_realtime_messages_total"); len(got) != 0 {
		t.Fatalf("%d message series with no source, want none", len(got))
	}
	inner, basereport := realtimeinput.DecoderInner, realtimeinput.DecoderBasereport
	snapshot := realtimeinput.NewCounts().Snapshot()
	snapshot.Decoded[inner], snapshot.Decoded[basereport] = 7, 1
	failures := realtimeinput.DecodeFailureReasons()
	snapshot.Failed[inner][failures[0]], snapshot.Failed[inner][failures[1]] = 2, 3
	snapshot.Failed[basereport][failures[1]] = 8
	snapshot.BadPoints[realtimeinput.BadPointReasons()[0]] = 4
	snapshot.Seeks[realtimeinput.SeekResults()[1]] = 5
	snapshot.Closed[realtimeinput.PartitionClosedReasons()[0]] = 6
	r.SetRealtimeInputSource(func() realtimeinput.CountsSnapshot { return snapshot })
	for _, family := range []struct {
		name   string
		labels []string
		words  [][]string
		want   map[string]float64
	}{
		{"alarmd_realtime_messages_total", []string{"decoder", "result"},
			[][]string{realtimeinput.DecoderNames(), {"decoded", "decode_failed"}},
			map[string]float64{inner + "/decoded": 7, inner + "/decode_failed": 5, basereport + "/decoded": 1, basereport + "/decode_failed": 8}},
		{"alarmd_realtime_decode_failures_total", []string{"decoder", "reason"}, [][]string{realtimeinput.DecoderNames(), failures},
			map[string]float64{inner + "/" + failures[0]: 2, inner + "/" + failures[1]: 3, basereport + "/" + failures[1]: 8}},
		{"alarmd_realtime_bad_points_total", []string{"reason"}, [][]string{realtimeinput.BadPointReasons()},
			map[string]float64{realtimeinput.BadPointReasons()[0]: 4}},
		{"alarmd_realtime_seeks_total", []string{"result"}, [][]string{realtimeinput.SeekResults()},
			map[string]float64{realtimeinput.SeekResults()[1]: 5}},
		{"alarmd_realtime_partitions_closed_total", []string{"reason"}, [][]string{realtimeinput.PartitionClosedReasons()},
			map[string]float64{realtimeinput.PartitionClosedReasons()[0]: 6}},
	} {
		cells := 1
		for _, words := range family.words {
			cells *= len(words)
		}
		series := gatherFamily(t, r, family.name)
		if len(series) != cells {
			t.Fatalf("%s has %d series, want one a cell of its %d", family.name, len(series), cells)
		}
		for _, m := range series {
			if len(m.Label) != len(family.labels) {
				t.Fatalf("%s has labels %v, want %v", family.name, m.Label, family.labels)
			}
			cell := make([]string, 0, len(m.Label))
			for i, label := range m.Label {
				if label.GetName() != family.labels[i] {
					t.Fatalf("%s has labels %v, want %v", family.name, m.Label, family.labels)
				}
				cell = append(cell, label.GetValue())
			}
			word := strings.Join(cell, "/")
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
