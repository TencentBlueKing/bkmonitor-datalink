// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build !race

// This file is built without the race detector alone: the release gate, which tests with -race, does not run it; the
// fast-forward gate of the next branches, which tests without, does.

package realtimeinput_test

import (
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// A host basic message is read into one scratch, each wide row in turn (016 section 5.6): a wide row nothing is read
// of allocates nothing, so a message of a hundred hosts allocates what one of a single host does; a wide row a field
// is read of allocates its row's labels - the slice and each non-empty label's text, which outlive the message - its
// salt, which its rows share, and its point's value and time, no more. Run without the race detector, whose instrumentation allocates.
func TestAHostBasicWideRowAllocatesOnlyWhatItsRowsKeep(t *testing.T) {
	message := func(hosts int) []byte {
		rows := make([]map[string]any, 0, hosts)
		for host := 0; host < hosts; host++ {
			rows = append(rows, hostBasicRow(fmt.Sprint(host+10), "192.0.2.1", 90.0, 10.0, "host"))
		}
		return writeHostBasic(t, hostBasicFields(`"double"`, `"string"`), rows, "snappy")
	}
	one, hundred := message(1), message(100)
	allocs := func(value []byte, read func(string) bool) float64 {
		if _, err := realtimeinput.DecodeBasereport(value, read); err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(20, func() { _, _ = realtimeinput.DecodeBasereport(value, read) })
	}
	none := referencing()
	if single, many := allocs(one, none), allocs(hundred, none); many != single {
		t.Fatalf("read none: %v allocations a message of 1 host, %v of 100: want the same, a wide row read of nothing allocating none",
			single, many)
	}
	usage := referencing("usage")
	labels := float64(len(hostBasicLabels("10", true)))
	// A row's labels slice and texts, its salt, and its value and time; the rows' slice growing, amortised, besides.
	perRow := (allocs(hundred, usage) - allocs(one, usage)) / 99
	if want := labels + 4; perRow > want+0.5 {
		t.Fatalf("read usage: %.2f allocations a wide row, want no more than %v: its labels slice, %v label texts, salt, value and time",
			perRow, want, labels)
	}
}
