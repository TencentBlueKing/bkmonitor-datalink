// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeinput_test

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// storedFile is testdata/inner/custom_report_odd.json: what VictoriaMetrics held of a custom report whose names, values and
// times are as odd as a user may write them, and the messages of the same report BKBase's Databus wrote for this reader
// (custom_report_odd-N.bin), both recorded of one run of BKBase itself on a custom report's default rule. ClockMs is the clock
// it wrote VictoriaMetrics by: it leaves out what is over seven days before it or a day past it. A series' labels are
// less the db and result_table_id VictoriaMetrics' writing adds, its metric less the _value.
type storedFile struct {
	Note     string   `json:"note"`
	ClockMs  int64    `json:"clock_ms"`
	Messages []string `json:"messages"`
	Points   []struct {
		Metric string            `json:"metric"`
		Labels map[string]string `json:"labels"`
		AtMs   int64             `json:"at_ms"`
		Value  float64           `json:"value"`
	} `json:"points"`
}

// A custom report is read as the points VictoriaMetrics holds of it, whatever its reporter wrote: a dimension of a name
// VictoriaMetrics is not given left out, the others as they are, a line break within a value an underscore, and a time in
// seconds at its moment. The points read that it does not hold are those of metric names it
// is not given, which no strategy can name, and those out of the days it keeps.
func TestAnOddCustomReportReadsAsThePointsVictoriaMetricsHolds(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "inner", "custom_report_odd.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored storedFile
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	type key struct {
		metric, labels string
		atMs           int64
	}
	want := map[key]float64{}
	for _, point := range stored.Points {
		want[key{point.Metric, labelSetText(point.Labels), point.AtMs}] = point.Value
	}
	clock := time.UnixMilli(stored.ClockMs)
	oldest, newest := clock.AddDate(0, 0, -7).UnixMilli(), clock.AddDate(0, 0, 1).UnixMilli()
	read, unnamed, outside := map[key]bool{}, map[string]bool{}, map[string]bool{}
	for _, name := range stored.Messages {
		rows, err := realtimeinput.DecodeInner(readMessage(t, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, row := range rows {
			points, err := realtimeinput.Project(realtimeinput.SourceCustomReport, row)
			if err != nil || len(points) != 1 {
				t.Fatalf("%s %s: %d points, %v", name, *row.Metric, len(points), err)
			}
			labels := map[string]string{}
			for _, label := range points[0].Labels {
				// No series is told by these two, a reporter's own included (the contract's excluded dimensions).
				if label.Name != "db" && label.Name != "result_table_id" {
					labels[label.Name] = label.Value
				}
			}
			at := key{points[0].Metric, labelSetText(labels), points[0].EventTimeMs}
			value, held := want[at]
			switch {
			case held && math.Abs(value-points[0].Value) <= 1e-11*math.Abs(value):
				read[at] = true
			case held && at.metric == "twice":
				// Two values of one series at one time: VictoriaMetrics keeps either.
			case at.atMs < oldest || at.atMs > newest:
				outside[at.metric] = true
			default:
				unnamed[at.metric] = true
			}
		}
	}
	for at := range want {
		if !read[at] {
			t.Errorf("VictoriaMetrics holds %s%s at %d, not read", at.metric, at.labels, at.atMs)
		}
	}
	if got, want := keys(unnamed), []string{"9lead", "app-errors", "app.req.cost", "with space", "命中率"}; !slices.Equal(got, want) {
		t.Errorf("read beside what VictoriaMetrics holds: %q, want those of names it is not given alone, %q", got, want)
	}
	if got, want := keys(outside), []string{"unit_last", "unit_ms_low", "unit_s_top"}; !slices.Equal(got, want) {
		t.Errorf("read of times out of the days VictoriaMetrics keeps: %q, want %q", got, want)
	}
}

// A row whose time is zero or less yields no point, by name: Databus writes VictoriaMetrics none of it.
func TestARowOfNoTimeOrLessYieldsNoPoint(t *testing.T) {
	for _, at := range []int64{0, -1, -1_586_649_670, -1_586_649_670_377, math.MinInt64} {
		rows, err := realtimeinput.DecodeInner(writeContainer(t, `{"name":"metric","type":"string"},{"name":"value","type":"double"},`+
			`{"name":"dimensions","type":"string"},{"name":"dtEventTimeStamp","type":"long"}`,
			[]map[string]any{{"metric": "up", "value": 1.0, "dimensions": `{"host":"h1"}`, "dtEventTimeStamp": at}}))
		if err != nil || len(rows) != 1 {
			t.Fatalf("time %d: %d rows, %v", at, len(rows), err)
		}
		points, err := realtimeinput.Project(realtimeinput.SourceCustomReport, rows[0])
		var bad *realtimeinput.BadPoint
		if !errors.As(err, &bad) || bad.Reason != realtimeinput.BadPointTimeMissing {
			t.Errorf("time %d: %+v, %v, want no point, %s", at, points, err, realtimeinput.BadPointTimeMissing)
		}
	}
}

// A label's value reads as long as VictoriaMetrics is given it: 512 bytes and no more, a character the cut would go
// through left out whole, a line break an underscore before it is cut. A custom report's own clean takes no value
// longer; a K8s metric's label may be.
func TestALabelReadsAsMuchOfItsValueAsVictoriaMetricsIsGiven(t *testing.T) {
	a := func(n int) string { return strings.Repeat("a", n) }
	for _, c := range []struct{ value, want string }{
		{a(511), a(511)},
		{a(512), a(512)},
		{a(513), a(512)},
		{a(5000), a(512)},
		{strings.Repeat("命", 171), strings.Repeat("命", 170)},
		{a(509) + "命中", a(509) + "命"},
		{a(510) + "命中", a(510)},
		{a(511) + "\U0001F600", a(511)},
		{a(511) + "\nb", a(511) + "_"},
	} {
		dimensions, err := json.Marshal(map[string]string{"path": c.value})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := realtimeinput.DecodeInner(writeContainer(t, `{"name":"metric","type":"string"},{"name":"value","type":"double"},`+
			`{"name":"dimensions","type":"string"},{"name":"dtEventTimeStamp","type":"long"}`,
			[]map[string]any{{"metric": "up", "value": 1.0, "dimensions": string(dimensions), "dtEventTimeStamp": int64(1_586_649_670_377)}}))
		if err != nil || len(rows) != 1 {
			t.Fatalf("%d rows, %v", len(rows), err)
		}
		points, err := realtimeinput.Project(realtimeinput.SourceK8s, rows[0])
		if err != nil || len(points) != 1 || len(points[0].Labels) != 1 {
			t.Fatalf("a value of %d bytes: %+v, %v", len(c.value), points, err)
		}
		if got := points[0].Labels[0].Value; got != c.want {
			t.Errorf("a value of %d bytes read as %d, %q at its end, want %d, %q", len(c.value), len(got), got[max(len(got)-6, 0):], len(c.want), c.want[len(c.want)-6:])
		}
	}
}
