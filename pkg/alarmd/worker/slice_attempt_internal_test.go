// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A failed attempt's slice the provider timed out is said on its line cut to
// observability.TimedOutSliceMaxBytes, on a character's start, said cut and
// how long it was whole; one within them whole and not said cut. A Slot not
// read in slices says nothing.
func TestAFailedAttemptsTimedOutSliceIsCutToItsBoundAndSaidCut(t *testing.T) {
	tree, err := inputslice.NewCut([]string{"host"}, 2, inputslice.FixedCut("host"))
	if err != nil {
		t.Fatal(err)
	}
	// A prefix of characters two bytes each, past the bound by an odd byte.
	long := "^" + strings.Repeat("é", observability.TimedOutSliceMaxBytes/2) + "(?s:.*)$"
	for _, cell := range []struct {
		name    string
		pattern string
		cut     bool
	}{{"within", "^198\\.51\\.100\\.(?s:.*)$", false}, {"past", long, true}} {
		stream := &streamedExecution{slotStream: &slotStream{}}
		stream.slices = &sliceReading{tree: tree, timedOutSlice: execution.InputSlice{Conditions: []execution.InputSliceCondition{
			{Dimension: "cloud", Pattern: "^0(?s:.*)$"}, {Dimension: "host", Pattern: cell.pattern}}}}
		facts := stream.sliceAttemptFacts()
		whole := "cloud req ^0(?s:.*)$; host req " + cell.pattern
		if facts == nil || facts.TimedOutSliceBytes != len(whole) || facts.TimedOutSliceTruncated != cell.cut {
			t.Fatalf("%s: facts %+v, want %d bytes whole, cut %v", cell.name, facts, len(whole), cell.cut)
		}
		if len(facts.TimedOutSlice) > observability.TimedOutSliceMaxBytes || !strings.HasPrefix(whole, facts.TimedOutSlice) ||
			!utf8.ValidString(facts.TimedOutSlice) || !cell.cut && facts.TimedOutSlice != whole {
			t.Fatalf("%s: said %q (%d bytes), want the whole or its start within %d bytes on a character", cell.name,
				facts.TimedOutSlice, len(facts.TimedOutSlice), observability.TimedOutSliceMaxBytes)
		}
	}
	if facts := (&streamedExecution{slotStream: &slotStream{}}).sliceAttemptFacts(); facts != nil {
		t.Fatalf("a Slot not read in slices said %+v", facts)
	}
}
