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
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// What the reads a worker makes for B13 confirm of a table the stream and the aggregation link name differently (016
// B14 section 4): a structural mismatch where the aggregation link holds more, at once, on any read - a line as it is
// confirmed, again only if by other labels. Any other mismatch, and a structural one where the stream holds more, the
// spot check's evidence alone confirms: counted, never a line. A comparison not made changes nothing; one alike clears
// the table with a line. A table stays listed while a group of it this worker holds confirmed it.
func TestATableIsConfirmedOnlyByTheEvidenceItsReadsGive(t *testing.T) {
	var written []observability.Observation
	var counted []string
	identities := newRealtimeIdentities(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func(result string) { counted = append(counted, result) })
	check := func(group, table string, period int64, result, side string, names ...string) {
		identities.observeCheck(realtimeperiod.IdentityFacts{QueryGroup: execution.QueryGroupIdentity(group), TenantID: "tenant",
			ResultTableID: table, PeriodStart: period, Trigger: realtimeperiod.VMReadTriggerSeriesDrop,
			Check: realtimeperiod.IdentityCheck{Result: result, Direction: side, Names: names}})
	}
	stages := func() []observability.Stage {
		out := make([]observability.Stage, 0, len(written))
		for _, line := range written {
			out = append(out, line.Stage)
		}
		return out
	}
	const confirmedLine, clearedLine = observability.StageRealtimeIdentityMismatchConfirmed, observability.StageRealtimeIdentityMismatchCleared

	check("qg-1", "rt-a", 60, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityVMExtra, "zone")
	if len(written) != 1 || written[0].Stage != confirmedLine || written[0].ReasonCode != observability.ReasonRealtimeIdentityMismatch ||
		written[0].Result != observability.ResultDegraded || written[0].Realtime.ResultTableID != "rt-a" ||
		written[0].Realtime.Detail != realtimeperiod.IdentityVMExtra || !reflect.DeepEqual(written[0].Realtime.Names, []string{"zone"}) ||
		written[0].Realtime.PeriodStartUnixMilli != 60_000 {
		t.Fatalf("lines %+v, want rt-a confirmed at once", written)
	}
	check("qg-1", "rt-a", 120, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityVMExtra, "zone")
	// Evidence of the spot check alone, however often it comes.
	check("qg-2", "rt-b", 60, realtimeperiod.IdentityMismatch, realtimeperiod.IdentityVMExtra, "port")
	check("qg-2", "rt-b", 120, realtimeperiod.IdentityMismatch, realtimeperiod.IdentityVMExtra, "port")
	check("qg-3", "rt-c", 60, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityRealtimeExtra, "rack")
	check("qg-3", "rt-c", 120, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityRealtimeExtra, "rack")
	check("qg-1", "rt-a", 180, realtimeperiod.IdentityIncomparableLeftover, "")
	check("qg-1", "rt-a", 240, realtimeperiod.IdentityIncomparableNoRealtime, "")
	// A comparison not made is a line each, its table, period and what it came to, so that its count reads back.
	const incomparableLine = observability.StageRealtimeIdentityIncomparable
	if got := stages(); !slices.Equal(got, []observability.Stage{confirmedLine, incomparableLine, incomparableLine}) {
		t.Fatalf("lines %v, want rt-a confirmed once, a line for each comparison not made, nothing of the spot check's evidence", got)
	}
	for index, want := range []struct {
		period int64
		detail string
	}{{180, "series_drop/incomparable_leftover"}, {240, "series_drop/incomparable_no_realtime"}} {
		line := written[1+index]
		if line.Trace.QueryGroupKey != "qg-1" || line.Realtime.ResultTableID != "rt-a" || line.Realtime.PeriodStartUnixMilli != want.period*1000 ||
			line.Realtime.Detail != want.detail || line.Result != observability.ResultSuccess {
			t.Fatalf("incomparable line %+v %+v, want qg-1 rt-a %d %s", line, line.Realtime, want.period, want.detail)
		}
	}
	// Two pieces of one table.
	check("qg-4", "rt-d", 300, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityVMExtra, "port")
	check("qg-5", "rt-d", 300, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityVMExtra, "port")
	tables, count := identities.facts()
	want := []fleet.RealtimeIdentityMismatch{
		{TenantID: "tenant", ResultTableID: "rt-a", Side: realtimeperiod.IdentityVMExtra, Names: []string{"zone"}, SinceUnix: 60},
		{TenantID: "tenant", ResultTableID: "rt-d", Side: realtimeperiod.IdentityVMExtra, Names: []string{"port"}, SinceUnix: 300},
	}
	if count != 2 || !reflect.DeepEqual(tables, want) || len(written) != 4 {
		t.Fatalf("tables %+v (%d) after %d lines, want %+v after 4", tables, count, len(written), want)
	}
	check("qg-1", "rt-a", 360, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityVMExtra, "rack", "zone")
	if last := written[len(written)-1]; len(written) != 5 || last.Stage != confirmedLine ||
		!reflect.DeepEqual(last.Realtime.Names, []string{"rack", "zone"}) {
		t.Fatalf("lines %v, want rt-a confirmed again by its other labels", stages())
	}
	check("qg-1", "rt-a", 420, realtimeperiod.IdentityConsistent, "")
	if last := written[len(written)-1]; len(written) != 6 || last.Stage != clearedLine || last.Realtime.ResultTableID != "rt-a" ||
		last.Result != observability.ResultSuccess {
		t.Fatalf("lines %v, want rt-a cleared", stages())
	}
	check("qg-2", "rt-b", 420, realtimeperiod.IdentityConsistent, "")
	if len(written) != 6 {
		t.Fatalf("lines %v, want none for a table never confirmed compared alike", stages())
	}
	identities.forget("qg-4")
	if tables, count := identities.facts(); count != 1 || tables[0].ResultTableID != "rt-d" {
		t.Fatalf("tables %+v (%d), want rt-d while qg-5 holds it", tables, count)
	}
	identities.forget("qg-5")
	if tables, count := identities.facts(); count != 0 || len(written) != 6 {
		t.Fatalf("tables %+v (%d) and %d lines, want rt-d let go of with its last group, without a line", tables, count, len(written))
	}
	wantCounted := []string{realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityMismatchStructural,
		realtimeperiod.IdentityMismatch, realtimeperiod.IdentityMismatch, realtimeperiod.IdentityMismatchStructural,
		realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityIncomparableLeftover, realtimeperiod.IdentityIncomparableNoRealtime,
		realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityMismatchStructural, realtimeperiod.IdentityMismatchStructural,
		realtimeperiod.IdentityConsistent, realtimeperiod.IdentityConsistent}
	if !slices.Equal(counted, wantCounted) {
		t.Fatalf("counted %v, want every comparison by its result: %v", counted, wantCounted)
	}
}

// A seed read after a take-over says nothing of the stream (016 B13 section 4): a comparison it could not make writes
// no line - the stream of a group just taken over may not have reached the period yet, and every take-over makes such a
// read, so its lines would neither point at a fault nor stay bounded by the reads made for the stream looking short.
// The comparison is still counted, and the same comparison of a read made for the stream looking short is a line.
func TestAComparisonASeedReadCouldNotMakeIsCountedAndNoLine(t *testing.T) {
	var written []observability.Observation
	var counted []string
	identities := newRealtimeIdentities(realtimeLines{workerID: "worker-1",
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			written = append(written, observation)
		})}, func(result string) { counted = append(counted, result) })
	check := func(period int64, trigger, result string) {
		identities.observeCheck(realtimeperiod.IdentityFacts{QueryGroup: "qg-1", TenantID: "tenant", ResultTableID: "rt-a",
			PeriodStart: period, Trigger: trigger, Check: realtimeperiod.IdentityCheck{Result: result}})
	}
	check(60, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.IdentityIncomparableNoRealtime)
	check(120, realtimeperiod.VMReadTriggerTakeOver, realtimeperiod.IdentityIncomparableLeftover)
	if len(written) != 0 {
		t.Fatalf("lines %+v of comparisons seed reads could not make, want none", written)
	}
	if !slices.Equal(counted, []string{realtimeperiod.IdentityIncomparableNoRealtime, realtimeperiod.IdentityIncomparableLeftover}) {
		t.Fatalf("counted %v, want both comparisons of the seed reads", counted)
	}
	check(180, realtimeperiod.VMReadTriggerTopicSilent, realtimeperiod.IdentityIncomparableNoRealtime)
	if len(written) != 1 || written[0].Stage != observability.StageRealtimeIdentityIncomparable ||
		written[0].Realtime.Detail != realtimeperiod.VMReadTriggerTopicSilent+"/"+realtimeperiod.IdentityIncomparableNoRealtime ||
		written[0].Realtime.PeriodStartUnixMilli != 180_000 {
		t.Fatalf("lines %+v, want one for the comparison of the read made for the topic silent", written)
	}
}
