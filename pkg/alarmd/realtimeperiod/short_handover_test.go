// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

func TestShortHandoverIsBoundedAndScoped(t *testing.T) {
	ref := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "piece", EvaluationTime: 180},
		SnapshotRevision: "snapshot", QueryRevision: "query", ScheduleRevision: "schedule", ScheduleSegmentStart: 60, DuePlanSetDigest: "digest"}
	id := execution.PlanIdentity{TenantID: "tenant", BusinessID: "biz", StrategyID: "strategy"}
	group := &stallGroup{period: stallPeriod{start: 120, concluded: true}}
	source := &Source{stalls: map[execution.QueryGroupIdentity]*stallGroup{"piece": group}}
	high := PeriodRecord{Point: realtimeinput.Point{Metric: "load", EventTimeMs: 121000, Value: 99}, Crossed: []bool{true, false}}
	low := PeriodRecord{Point: realtimeinput.Point{Metric: "load", EventTimeMs: 122000, Value: 1}, Crossed: []bool{false, false}}
	sent := high
	sent.Early = &EarlyEvent{EventID: "sent"}
	group.period.input = PeriodInput{Start: 120, Records: map[execution.PlanIdentity][]PeriodRecord{id: {high, low, sent}}}
	if raw, _, why := source.ExportShort("piece"); raw != nil || why != "" {
		t.Fatal("ordinary period exported")
	}
	group.period.deferred = ref
	raw, at, why := source.ExportShort("piece")
	if why != "" || len(raw) == 0 || at != 180 {
		t.Fatalf("export: %s %d", why, at)
	}
	next := &Source{stalls: map[execution.QueryGroupIdentity]*stallGroup{}}
	if next.ImportShort("other", raw) || next.ImportShort("piece", raw[:len(raw)-1]) || next.ImportShort("piece", make([]byte, shortBytes+1)) {
		t.Fatal("accepted a different or unreadable period")
	}
	if !next.ImportShort("piece", raw) || next.ImportShort("piece", raw) {
		t.Fatal("lost the read or replaced current state")
	}
	got := next.stalls["piece"].period
	if got.deferred != ref || !reflect.DeepEqual(got.input.Records[id], []PeriodRecord{high, low}) {
		t.Fatalf("restored: %+v", got)
	}
	// Settled the preceding supplement, then handed off before this Slot
	// could be judged. It must keep both records and withhold absence.
	restored := &next.stalls["piece"].period
	restored.resumeShort(ref)
	if !restored.concluded || !restored.outcome.short || restored.outcome.askAgain != execution.AskAgainShort || !reflect.DeepEqual(restored.input.Records[id], []PeriodRecord{high, low}) {
		t.Fatal("lost the pending Slot or treated it as a complete answer")
	}
	next.CommitShort("piece", 120)
	if restored.deferred != ref {
		t.Fatal("a Slot that withheld its rows lost the supplement")
	}
	restored.offered = true
	next.CommitShort("piece", 60)
	next.CommitShort("other", 120)
	if b, _, _ := next.ExportShort("piece"); len(b) == 0 {
		t.Fatal("lost an offered answer before its Slot committed")
	}
	replacement := *restored
	next.CommitShort("piece", 120)
	if b, _, _ := next.ExportShort("piece"); b != nil {
		t.Fatal("exported an answer already committed")
	}
	changed := ref
	changed.ScheduleSegmentStart++
	replacement.resumeShort(changed)
	if replacement.concluded || replacement.input.Records != nil || replacement.start != 120 {
		t.Fatal("a replacement Segment inherited the old answer")
	}
	next.Release("piece")
	var saved shortRead
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	saved.Start += 60
	bad, _ := json.Marshal(saved)
	if next.ImportShort("piece", bad) {
		t.Fatal("accepted another period")
	}
	group.period.input.Records[id] = make([]PeriodRecord, shortRows+1)
	if raw, _, why = source.ExportShort("piece"); raw != nil || why != "row_limit" {
		t.Fatal("truncated rows")
	}
	high.Point.Metric = strings.Repeat("x", shortDecodedBytes)
	group.period.input.Records[id] = []PeriodRecord{low, high}
	if raw, _, why = source.ExportShort("piece"); raw != nil || why != "byte_limit" {
		t.Fatal("truncated bytes")
	}
	high.Point.Metric = strings.Repeat("<", shortDecodedBytes/2)
	group.period.input.Records[id] = []PeriodRecord{high}
	if raw, _, why = source.ExportShort("piece"); raw != nil || why != "encode_limit" {
		t.Fatal("uncapped escaped JSON")
	}
}

func TestShortHandoverCarriesTheWholeReadBeforeAnyWrite(t *testing.T) {
	ref := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: "piece", EvaluationTime: 180},
		SnapshotRevision: "snapshot", QueryRevision: "query", ScheduleRevision: "schedule", ScheduleSegmentStart: 60, DuePlanSetDigest: "digest"}
	id := execution.PlanIdentity{TenantID: "tenant", BusinessID: "biz", StrategyID: "strategy"}
	changed := id
	changed.StrategyID = "changed"
	points := make([]PeriodRecord, 513)
	for i := range points {
		points[i] = PeriodRecord{Point: realtimeinput.Point{Metric: "load", EventTimeMs: 121000, Value: float64(i % 100),
			Labels: []realtimeinput.Label{{Name: "host", Value: strconv.Itoa(i)}}}, Crossed: []bool{i%100 > 90}}
	}
	input := PeriodInput{Start: 120, Records: map[execution.PlanIdentity][]PeriodRecord{id: points},
		PlanPartial: map[execution.PlanIdentity]string{changed: PeriodPartialPlanChanged}}
	source := &Source{stalls: map[execution.QueryGroupIdentity]*stallGroup{"piece": {period: stallPeriod{start: 120, deferred: ref, input: input}}}}
	raw, at, why := source.ExportShort("piece")
	var packed packedShort
	if why != "" || at != 180 || len(raw) > shortBytes || json.Unmarshal(raw, &packed) != nil || len(packed.Zlib) == 0 {
		t.Fatalf("export: %d %d %s", at, len(raw), why)
	}
	t.Logf("rows=%d wire=%d", len(points), len(raw))
	next := &Source{stalls: map[execution.QueryGroupIdentity]*stallGroup{}}
	wrap := func(block []byte) []byte {
		b, err := json.Marshal(packedShort{Zlib: block})
		if err != nil || len(b) > shortBytes {
			t.Fatal("bad fixture")
		}
		return b
	}
	compress := func(b []byte) []byte {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, bad := range [][]byte{wrap(compress(make([]byte, shortDecodedBytes+1))), wrap(packed.Zlib[:len(packed.Zlib)-1]), wrap(compress(raw)), wrap(append(packed.Zlib, 0))} {
		if next.ImportShort("piece", bad) {
			t.Fatal("accepted oversized, corrupt or nested data")
		}
	}
	if next.ImportShort("other", raw) || !next.ImportShort("piece", raw) {
		t.Fatal("failed to scope handover")
	}
	got := next.stalls["piece"].period
	if got.deferred != ref || !reflect.DeepEqual(input, got.input) {
		t.Fatal("lost rows or promoted a partial Plan")
	}
	// Incompressible input must not result in a truncated handover.
	rng := rand.New(rand.NewSource(1))
	for i := range points {
		value := make([]byte, 96)
		for j := range value {
			value[j] = 'a' + byte(rng.Intn(26))
		}
		points[i].Point.Labels[0].Value = string(value)
	}
	if raw, at, why = source.ExportShort("piece"); raw != nil || at != 180 || why != "encode_limit" {
		t.Fatalf("oversized: %d %d %s", at, len(raw), why)
	}
}
