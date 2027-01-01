// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimecrosscheck_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
	"unsafe"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// periodReads answers each read of a metric as the query client does: the series of series handed to the sink one at a
// time, then the answer answers says - refused, sink_refused, when the sink refuses one - and keeps the reads.
type periodReads struct {
	answers map[string]accessuq.PeriodAnswer
	series  map[string][]accessuq.PeriodSeries
	reads   []accessuq.PeriodRead
}

func (p *periodReads) ReadPeriod(ctx context.Context, read accessuq.PeriodRead,
	sink func(context.Context, accessuq.PeriodSeries) error) accessuq.PeriodAnswer {
	p.reads = append(p.reads, read)
	for _, series := range p.series[read.Metric] {
		if err := sink(ctx, series); err != nil {
			return accessuq.PeriodAnswer{Failure: accessuq.PeriodReadRefused, Err: err}
		}
	}
	return p.answers[read.Metric]
}

// reserver is a Slot's retained share as a reservation sees it: room bytes, refused past them, and what was reserved
// and given back.
type reserver struct {
	room     uint64
	held     uint64
	reserves []uint64
	released uint64
}

func (r *reserver) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if r.held+bytes > r.room {
		return errors.New("over the share")
	}
	r.held += bytes
	r.reserves = append(r.reserves, bytes)
	return nil
}

func (r *reserver) ReleaseRetainedBytes(bytes uint64) {
	r.held -= bytes
	r.released += bytes
}

func item(strategyID int64, metric string, conditions ...[]contract.RealtimeConditionV2) contract.RealtimeItemV2 {
	return contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: strategyID, ItemID: 1, QueryMD5: "q"},
		Metric: metric, Conditions: conditions}
}

func hostIs(values ...string) []contract.RealtimeConditionV2 {
	return []contract.RealtimeConditionV2{{Key: "host", Method: contract.RealtimeConditionEq, Values: values}}
}

// One read a metric, under the group's scope and table, asking every condition group of its items - a series any of
// them takes; an item of a metric with no condition reads every series of it.
func TestThePeriodIsReadOnceAMetricWithEveryItemsConditions(t *testing.T) {
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}, "idle": {Complete: true}}}
	reader := realtimecrosscheck.NewVMReader(reads, nil)
	items := []contract.RealtimeItemV2{item(7, "usage", hostIs("a")), item(8, "idle", hostIs("b")), item(9, "usage", hostIs("c")),
		item(10, "idle")}
	if _, err := reader.ReadPeriod(context.Background(), group, items, s, nil); err != nil {
		t.Fatal(err)
	}
	want := []accessuq.PeriodRead{
		{TenantID: "tenant-a", SpaceScope: "bkcc__2", Timezone: "Asia/Shanghai", TableID: "system.cpu", Metric: "usage",
			Conditions: [][]contract.RealtimeConditionV2{hostIs("a"), hostIs("c")}, Start: s},
		{TenantID: "tenant-a", SpaceScope: "bkcc__2", Timezone: "Asia/Shanghai", TableID: "system.cpu", Metric: "idle", Start: s},
	}
	if !reflect.DeepEqual(reads.reads, want) {
		t.Fatalf("reads\n got %+v\nwant %+v", reads.reads, want)
	}
}

// A piece of a group split by salt reads its own salts - the salts its index is of, modulo the count - and a piece of
// a group split by series hash, or a group not split, reads every salt.
func TestAPieceSplitBySaltReadsItsOwnSalts(t *testing.T) {
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}}}
	reader := realtimecrosscheck.NewVMReader(reads, nil)
	piece := group
	piece.Shard = execution.SaltShard(2, 3)
	if _, err := reader.ReadPeriod(context.Background(), piece, []contract.RealtimeItemV2{item(7, "usage")}, s, nil); err != nil {
		t.Fatal(err)
	}
	salts := reads.reads[0].Salts
	if len(salts) != 42 || salts[0] != 2 || salts[1] != 5 || salts[len(salts)-1] != 125 {
		t.Fatalf("salts of piece 2 of 3: %v", salts)
	}
	for _, other := range []execution.ShardRef{execution.SeriesHashShard(1, 2), {}} {
		piece.Shard = other
		reads.reads = nil
		if _, err := reader.ReadPeriod(context.Background(), piece, []contract.RealtimeItemV2{item(7, "usage")}, s, nil); err != nil {
			t.Fatal(err)
		}
		if reads.reads[0].Salts != nil {
			t.Fatalf("shard %+v read salts %v, want every salt", other, reads.reads[0].Salts)
		}
	}
}

// Every series keeps the labels its storage holds it under - a label of no value left out, the rest sorted by name -
// and its salt kept apart. Which of them are of the series' identity is the group's dataset contract's to say, as it
// says it of the same series queried (016 B14 section 3.1): one list, so a series read here is the series the polled
// read names, a label the list does not name included. Each point of it a point of the item's metric at its time.
func TestTheAggregationLinksSeriesKeepTheLabelsItsStorageHolds(t *testing.T) {
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}},
		series: map[string][]accessuq.PeriodSeries{"usage": {{
			Labels: map[string]string{"__name__": "usage_value", "result_table_id": "system.cpu", "db": "system", "bk_salt": "17",
				"__bk_db__": "default", "__bk_tenant__": "t1", "zone": "z1", "host": "a", "rack": ""},
			Points: []accessuq.PeriodPoint{{TimeMs: (s + 30) * 1000, Value: 95}, {TimeMs: (s + 40) * 1000, Value: 40}}}}}}
	got, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	labels := []realtimeinput.Label{{Name: "__bk_db__", Value: "default"}, {Name: "__bk_tenant__", Value: "t1"},
		{Name: "__name__", Value: "usage_value"}, {Name: "db", Value: "system"}, {Name: "host", Value: "a"},
		{Name: "result_table_id", Value: "system.cpu"}, {Name: "zone", Value: "z1"}}
	want := realtimeperiod.VMRead{Complete: true, Points: []realtimeinput.Point{
		{Metric: "usage", Value: 95, EventTimeMs: (s + 30) * 1000, Labels: labels, Salt: 17, Salted: true},
		{Metric: "usage", Value: 40, EventTimeMs: (s + 40) * 1000, Labels: labels, Salt: 17, Salted: true}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read\n got %+v\nwant %+v", got, want)
	}
}

// A read not whole is the reader's error, its VMRead holding no points and naming why; no metric after it is read.
func TestAReadNotWholeIsTheErrorAndNamesWhy(t *testing.T) {
	failed := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Failure: accessuq.PeriodReadTimeout,
		Err: errors.New("deadline")}}}
	if got, err := realtimecrosscheck.NewVMReader(failed, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, nil); err == nil || got.Failure != realtimeperiod.VMReadFailureTimeout {
		t.Fatalf("a failed read: %+v err %v", got, err)
	}
	partial := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Failure: accessuq.PeriodReadPartial,
		Err: errors.New("partial")}, "idle": {Complete: true}},
		series: map[string][]accessuq.PeriodSeries{"usage": {{Labels: map[string]string{"host": "a"},
			Points: []accessuq.PeriodPoint{{TimeMs: (s + 30) * 1000, Value: 1}}}}}}
	got, err := realtimecrosscheck.NewVMReader(partial, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage"), item(8, "idle")}, s, nil)
	if err == nil || got.Complete || got.Failure != realtimeperiod.VMReadFailurePartial || len(got.Points) != 0 ||
		len(partial.reads) != 1 {
		t.Fatalf("read %+v err %v after %d reads, want partial, no points, after one", got, err, len(partial.reads))
	}
}

// threeSeries is the usage series of hosts a, b and c, two points each.
func threeSeries() []accessuq.PeriodSeries {
	var series []accessuq.PeriodSeries
	for _, host := range []string{"a", "b", "c"} {
		series = append(series, accessuq.PeriodSeries{Labels: map[string]string{"host": host, "zone": "z1"},
			Points: []accessuq.PeriodPoint{{TimeMs: (s + 30) * 1000, Value: 1}, {TimeMs: (s + 40) * 1000, Value: 2}}})
	}
	return series
}

// What a read keeps is reserved through the reserver it is given as it keeps it, a series at a time, as a Slot's
// series are; the read says how much, for whoever lets go of the points to give back.
func TestEachSeriesAReadKeepsIsReservedAsItIsKept(t *testing.T) {
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}},
		series: map[string][]accessuq.PeriodSeries{"usage": threeSeries()}}
	share := &reserver{room: 1 << 20}
	got, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, share)
	if err != nil || !got.Complete || len(got.Points) != 6 {
		t.Fatalf("read %+v err %v", got, err)
	}
	if len(share.reserves) != 3 || share.held != got.Reserved || got.Reserved == 0 || share.released != 0 {
		t.Fatalf("reserved %v (held %d, released %d), read says %d: want one reservation a series, held until let go",
			share.reserves, share.held, share.released, got.Reserved)
	}
}

// The points are reserved as they are held: the slice they are held in by its capacity, which grows ahead of its
// length, not by how many points are in it.
func TestThePointsAreReservedByWhatTheirSliceHolds(t *testing.T) {
	var unlabelled []accessuq.PeriodSeries
	for range 3 {
		unlabelled = append(unlabelled, accessuq.PeriodSeries{Labels: map[string]string{},
			Points: []accessuq.PeriodPoint{{TimeMs: (s + 30) * 1000, Value: 1}, {TimeMs: (s + 40) * 1000, Value: 2}}})
	}
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}},
		series: map[string][]accessuq.PeriodSeries{"usage": unlabelled}}
	share := &reserver{room: 1 << 20}
	got, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, share)
	if err != nil {
		t.Fatal(err)
	}
	held := uint64(cap(got.Points)) * uint64(unsafe.Sizeof(realtimeinput.Point{}))
	if cap(got.Points) <= len(got.Points) || got.Reserved < held || share.held != got.Reserved {
		t.Fatalf("%d points in a slice of %d reserved %d bytes (share holds %d), want at least the slice's %d",
			len(got.Points), cap(got.Points), got.Reserved, share.held, held)
	}
}

// A series the share has no room for ends the read: retained_refused, as a polled series refused is, and everything
// the read reserved is given back.
func TestASeriesTheShareRefusesEndsTheReadAndGivesBackWhatItReserved(t *testing.T) {
	reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}},
		series: map[string][]accessuq.PeriodSeries{"usage": threeSeries()}}
	probe := &reserver{room: 1 << 20}
	if _, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, probe); err != nil {
		t.Fatal(err)
	}
	share := &reserver{room: probe.reserves[0] + probe.reserves[1] - 1}
	got, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
		[]contract.RealtimeItemV2{item(7, "usage")}, s, share)
	if err == nil || got.Complete || got.Failure != realtimeperiod.VMReadFailureRetained || len(got.Points) != 0 || got.Reserved != 0 {
		t.Fatalf("read %+v err %v, want retained_refused holding nothing", got, err)
	}
	if share.held != 0 || share.released != share.reserves[0] || len(share.reserves) != 1 {
		t.Fatalf("held %d after reserving %v and giving back %d, want all given back", share.held, share.reserves, share.released)
	}
}

// Every reason the query client names a read not whole by is one the period source counts, under the same name but the
// sink's refusal - this reader's sink refuses only for the retained bytes - which is retained_refused.
func TestEveryReasonAReadIsNotWholeIsOneThePeriodSourceCounts(t *testing.T) {
	for _, failure := range append(accessuq.PeriodReadFailures(), "") {
		reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Failure: failure, Err: errors.New(failure)}}}
		got, err := realtimecrosscheck.NewVMReader(reads, nil).ReadPeriod(context.Background(), group,
			[]contract.RealtimeItemV2{item(7, "usage")}, s, nil)
		want := failure
		switch failure {
		case accessuq.PeriodReadRefused:
			want = realtimeperiod.VMReadFailureRetained
		case "":
			want = realtimeperiod.VMReadFailureUnavailable
		}
		if err == nil || got.Failure != want || !slices.Contains(realtimeperiod.VMReadFailures(), got.Failure) {
			t.Fatalf("%q: %+v err %v, want %q", failure, got, err, want)
		}
	}
}

// The channel's health as a period closes, without asking the aggregation link: phase not Ok first, else the topic
// silent, else healthy.
func TestTheChannelsHealthIsItsPhaseThenItsTopic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phases realtimecrosscheck.Phases
		topic  map[int32]realtimeinput.PartitionProgress
		want   string
	}{
		{"phase not ok", notOK, topic(closing, time.Second), realtimeperiod.VMReadTriggerPhaseNotOK},
		{"phase not ok and silent", notOK, silentAt(closing), realtimeperiod.VMReadTriggerPhaseNotOK},
		{"silent", ok, silentAt(closing), realtimeperiod.VMReadTriggerTopicSilent},
		{"healthy", ok, topic(closing, time.Second), ""},
		{"phase unread, flowing", phases{err: errors.New("redis")}, topic(closing, time.Second), ""},
	} {
		crosscheck := realtimecrosscheck.New(tc.phases, &vm{clock: &closing})
		if got := crosscheck.Unhealthy(context.Background(), group, tc.topic, true, closing); got != tc.want {
			t.Fatalf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// windows is the switchovers held, as the strategy cache's hash read last had them.
type windows map[string][]saltswitch.Window

func (held windows) Windows(context.Context) map[string][]saltswitch.Window { return held }

// A period whose read reaches into a salt switchover of the group's table - its grid reads (start - 1, start + 59] - is
// not read: the aggregation link holds a series under its old labels and its new at once (016 section 5.7). A
// switchover of another table, or one over before the read reaches, is none of its.
func TestAPeriodWithinASaltSwitchoverIsNotRead(t *testing.T) {
	table := group.TenantID + "|" + group.ResultTableID
	for _, tc := range []struct {
		name    string
		held    windows
		skipped bool
	}{
		{"still switching", windows{table: {{Kind: saltswitch.KindEnable, From: s + 30}}}, true},
		{"over in the second before the period", windows{table: {{Kind: saltswitch.KindDisable, From: s - 300, To: s - 1}}}, true},
		{"over before the read reaches", windows{table: {{Kind: saltswitch.KindDisable, From: s - 300, To: s - 2}}}, false},
		{"from the period's last second", windows{table: {{Kind: saltswitch.KindRekey, From: s + 59}}}, true},
		{"from after it", windows{table: {{Kind: saltswitch.KindRekey, From: s + 60}}}, false},
		{"another table's", windows{group.TenantID + "|other.table": {{Kind: saltswitch.KindEnable, From: s}}}, false},
	} {
		reads := &periodReads{answers: map[string]accessuq.PeriodAnswer{"usage": {Complete: true}}}
		got, err := realtimecrosscheck.NewVMReader(reads, tc.held).ReadPeriod(context.Background(), group,
			[]contract.RealtimeItemV2{item(7, "usage")}, s, nil)
		if err != nil || got.Switchover != tc.skipped || (len(reads.reads) == 0) != tc.skipped {
			t.Fatalf("%s: %+v err %v after %d reads, want skipped %v", tc.name, got, err, len(reads.reads), tc.skipped)
		}
	}
}
