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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// strictTables is testdata/basereport/strict_fields.json: each host basic table's row fields as the ingestion writes
// them strictly, name and Avro type, unsalted.
func strictTables(t *testing.T) map[string][][2]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "basereport", "strict_fields.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Tables map[string][][2]string `json:"tables"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file.Tables
}

// hostBasicVMSeries is testdata/basereport/vm_labels.json: each table's series as VictoriaMetrics stored them, by the
// labels with a value.
func hostBasicVMSeries(t *testing.T) map[string][]map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "basereport", "vm_labels.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Series map[string][]map[string]string `json:"series"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file.Series
}

// A host basic row read by the table's strict schema, salted or not, comes to the point VictoriaMetrics stored for the
// field read (016 section 5.6): the field's value, at the row's dtEventTimeStamp, labelled with the row's dimensions
// that have a value, which are the series' labels less __name__. The row is built from the series: its dimensions the
// series' labels, every other dimension of the table empty, as a host whose value is empty writes it; the display
// times, the platform times and every other metric beside.
func TestAHostBasicRowOfEveryTableIsTheSeriesVictoriaMetricsStored(t *testing.T) {
	tables, stored := strictTables(t), hostBasicVMSeries(t)
	if len(tables) != 11 || len(stored) != len(tables) {
		t.Fatalf("%d tables with fields, %d with series, want the eleven", len(tables), len(stored))
	}
	const eventTimeMs = int64(1_700_000_040_000)
	for table, fields := range tables {
		dimensions := map[string]bool{}
		for _, field := range fields {
			if field[1] == "string" {
				dimensions[field[0]] = true
			}
		}
		for _, series := range stored[table] {
			metric := strings.TrimSuffix(series["__name__"], "_value")
			for name := range series {
				if name != "__name__" && !dimensions[name] {
					t.Fatalf("%s: label %s is no dimension of the table's rows", table, name)
				}
			}
			for _, salted := range []bool{false, true} {
				var schema []string
				row := map[string]any{}
				if salted {
					schema = append(schema, `{"name":"bk_salt","type":"int"}`)
					row["bk_salt"] = int32(17)
				}
				var value float64
				for i, field := range fields {
					schema = append(schema, `{"name":"`+field[0]+`","type":"`+field[1]+`"}`)
					switch {
					case field[1] == "long" && field[0] == "dtEventTimeStamp":
						row[field[0]] = eventTimeMs
					case field[1] == "long":
						row[field[0]] = eventTimeMs / 1000
					case field[1] == "double":
						row[field[0]] = float64(i) + 0.5
						if field[0] == metric {
							value = float64(i) + 0.5
						}
					case field[0] == "dtEventTime" || field[0] == "localTime":
						row[field[0]] = "2023-11-15 06:14:00"
					default:
						row[field[0]] = series[field[0]]
					}
				}
				message := writeHostBasic(t, strings.Join(schema, ","), []map[string]any{row}, "snappy")
				rows, err := realtimeinput.DecodeBasereport(message, func(field string) bool { return field == metric })
				if err != nil || len(rows) != 1 {
					t.Fatalf("%s (salted %t): %d rows, %v; want the one field read", table, salted, len(rows), err)
				}
				got := rows[0]
				if got.Metric == nil || *got.Metric != metric || got.Value == nil || *got.Value != value ||
					got.EventTimeMs == nil || *got.EventTimeMs != eventTimeMs {
					t.Fatalf("%s (salted %t): read %s, want %s = %v at %d", table, salted, rowsText(rows), metric, value, eventTimeMs)
				}
				want := make([]realtimeinput.Label, 0, len(series))
				for name, value := range series {
					if name != "__name__" {
						want = append(want, realtimeinput.Label{Name: name, Value: value})
					}
				}
				sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })
				if len(got.Labels) != len(want) {
					t.Fatalf("%s (salted %t): labels %v, want the series' %v", table, salted, got.Labels, want)
				}
				for i := range want {
					if got.Labels[i] != want[i] {
						t.Fatalf("%s (salted %t): labels %v, want the series' %v", table, salted, got.Labels, want)
					}
				}
			}
		}
	}
}
