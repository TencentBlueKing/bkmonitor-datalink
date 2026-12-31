// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// The invariants these cases hold the period source to (016 B13 section 3):
//
//	I1 a period the aggregate path holds points of is judged on input no
//	   poorer than the aggregate path's, however long the stream stalls;
//	I2 a period neither holds a point of is judged as before, no data;
//	I3 a period is judged once;
//	I4 a series written early keeps the record it was written on;
//	I5 a group whose stream is whole reads nothing from the aggregate path,
//	   and one that falls short reads it at most twice a period.

// vmReader answers each read of a period as answer says, by the read's
// order, and keeps the reads: each with the deadline it was given, and
// during, when set, asked as it is read.
type vmReader struct {
	reads  []vmRead
	answer func(read int, periodStart int64) (realtimeperiod.VMRead, error)
	during func(ctx context.Context)
}

type vmRead struct {
	group       realtimeperiod.RealtimeGroupRef
	items       []contract.RealtimeItemV2
	periodStart int64
	now         int64
	// deadline is the read context's, and whether it had one.
	deadline    time.Time
	hasDeadline bool
}

func (reader *vmReader) ReadPeriod(ctx context.Context, group realtimeperiod.RealtimeGroupRef, items []contract.RealtimeItemV2,
	periodStart int64, _ execution.RetainedBytesReserver) (realtimeperiod.VMRead, error) {
	deadline, hasDeadline := ctx.Deadline()
	reader.reads = append(reader.reads, vmRead{group: group, items: append([]contract.RealtimeItemV2(nil), items...),
		periodStart: periodStart, deadline: deadline, hasDeadline: hasDeadline})
	if reader.during != nil {
		reader.during(ctx)
	}
	return reader.answer(len(reader.reads), periodStart)
}

// readsPastTheSeed is the reads of every period but the first the rig
// closes: that one is the first after the group was taken over, and is read
// to seed the baseline whatever the stream carried.
func (reader *vmReader) readsPastTheSeed() int {
	return len(reader.reads) - reader.readsOf(startOf(0))
}

// readsOf is the reads of the period starting at start.
func (reader *vmReader) readsOf(start int64) int {
	count := 0
	for _, read := range reader.reads {
		if read.periodStart == start {
			count++
		}
	}
	return count
}

// holding is the aggregate path holding, for every period, the points of
// hosts at the values given, each at offset 30.
func holding(values map[string]float64) func(int, int64) (realtimeperiod.VMRead, error) {
	return func(_ int, start int64) (realtimeperiod.VMRead, error) {
		return realtimeperiod.VMRead{Points: hostsAt(values, start, 30), Complete: true}, nil
	}
}

func hostsAt(values map[string]float64, start, offset int64) []realtimeinput.Point {
	hosts := make([]string, 0, len(values))
	for host := range values {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	points := make([]realtimeinput.Point, 0, len(hosts))
	for _, host := range hosts {
		points = append(points, at(host, values[host], start, offset))
	}
	return points
}

// health reads the channel unhealthy by trigger from the instant
// unhealthyFrom on, healthy before.
type health struct {
	trigger       string
	unhealthyFrom int64
}

func (channel health) Unhealthy(_ context.Context, _ realtimeperiod.RealtimeGroupRef, _ map[int32]realtimeinput.PartitionProgress,
	_ bool, now time.Time) string {
	if channel.trigger != "" && now.Unix() >= channel.unhealthyFrom {
		return channel.trigger
	}
	return ""
}

// stallRig is the period source of Plan 7 (cpu_usage: fatal at 90 and over,
// warning at 50 and over) over buckets, reading the aggregate path through
// reader, its channel's health as channel says, its topic idle.
func stallRig(t *testing.T, buckets *realtimeperiod.PeriodBuckets, reader *vmReader, channel realtimeperiod.ChannelHealth) *rig {
	t.Helper()
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	return newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader, Health: channel}, "7")
}

// stalledPlan is Plan 7 as a worker holds a realtime Plan: compiled with
// its realtime item, cpu_usage over every series, the item it is frozen
// with.
func stalledPlan(t *testing.T) realtimeperiod.HeldPlan {
	t.Helper()
	return stalledPlanReading(t, realtimeFacts(t))
}

// stalledPlanReading is stalledPlan held as a Slot reading facts freezes it: its facts the Slot's, as the worker holds
// a Plan (realtimeruntime heldPlans), so a Slot's read finds it held as it froze it. Its held revision is the one the
// rig's Slots freeze (heldPlan's); its compiled Plan, which judges a point early, carries the realtime item.
func stalledPlanReading(t *testing.T, facts execution.QueryPlanFacts) realtimeperiod.HeldPlan {
	t.Helper()
	held := heldPlan(t, "7", "cpu_usage")
	held.Compiled = realtimePlanOf(t, "7", "cpu_usage", nil)
	held.Facts = facts
	return held
}

// slotOf is the Slot that reads the k-th period from the fixture's first.
func slotOf(k int64) execution.EvaluationTime {
	return execution.EvaluationTime(periodStart + 60*(k+1))
}

func startOf(k int64) int64 { return periodStart + 60*k }

// judged reads the k-th period as its Slot would, first as the watermark
// closes it (start + 91) and again at each instant the source defers it to,
// and returns what it was judged on: Plan 7's records by host, and its
// query's completeness.
func judged(t *testing.T, r *rig, k int64) (map[string]string, execution.Completeness) {
	t.Helper()
	now := startOf(k) + 91
	for attempt := 0; attempt < 4; attempt++ {
		completion, consumer, err := r.read(slotOf(k), now)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) {
			if next := deferred.ReadinessReadyAt().Unix(); next > now {
				now = next
				continue
			}
			t.Fatalf("period %d deferred to %d, not after %d", k, deferred.ReadinessReadyAt().Unix(), now)
		}
		if err != nil {
			t.Fatalf("period %d at %d: %v", k, now, err)
		}
		values := map[string]string{}
		for _, batch := range consumer.batches {
			for _, record := range batch.Dataset.Records() {
				values[string(record.Dimensions["host"])] = string(record.Values["value"])
			}
		}
		completeness := execution.Completeness("")
		for _, query := range completion.PhysicalQueries {
			completeness = query.Completeness
		}
		return values, completeness
	}
	t.Fatalf("period %d deferred more than three times", k)
	return nil, ""
}

// streamed files points into the k-th period's buckets for Plan 7.
func streamed(t *testing.T, buckets *realtimeperiod.PeriodBuckets, k int64, values map[string]float64, offset int64) {
	t.Helper()
	add(t, buckets, planOf("7"), hostsAt(values, startOf(k), offset)...)
}

var threeHosts = map[string]float64{"a": 40, "b": 40, "c": 40}

// I1, I3, I5: the stream stalls whole for ten periods while the aggregate
// path keeps every point. A group whose stream is whole reads nothing from
// it past the first period after the take-over, which seeds the baseline;
// through the stall each period is read from it once, at start + 100,
// and judged whole on its points - the fatal point of host a among them -
// not read PARTIAL; once the stream is back nothing is read again.
func TestAPeriodTheStreamStalledThroughIsJudgedOnTheAggregatePath(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(map[string]float64{"a": 95, "b": 40, "c": 40})}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		if values, completeness := judged(t, r, k); len(values) != 3 || completeness != execution.CompletenessFull {
			t.Fatalf("whole period %d: %v %s, want its three series whole", k, values, completeness)
		}
	}
	if reads := reader.readsPastTheSeed(); reads != 0 {
		t.Fatalf("reads while the stream is whole: %d past the seed, want none", reads)
	}
	for k := int64(5); k < 15; k++ {
		values, completeness := judged(t, r, k)
		want := map[string]string{`"a"`: "95", `"b"`: "40", `"c"`: "40"}
		if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull {
			t.Fatalf("stalled period %d: %v %s, want %v whole from the aggregate path", k, values, completeness, want)
		}
		if reads := reader.readsOf(startOf(k)); reads != 1 {
			t.Fatalf("stalled period %d read %d times, want once", k, reads)
		}
	}
	streamed(t, buckets, 15, threeHosts, 10)
	before := len(reader.reads)
	if values, _ := judged(t, r, 15); len(values) != 3 || len(reader.reads) != before {
		t.Fatalf("the stream back: %v, reads %d more, want its own three series and no read", values, len(reader.reads)-before)
	}
}

// I1: only some of the series stall, for longer than the five periods the
// baseline spans. The baseline is what each period was judged on, so it
// stays at three while the stream carries one, and every period of the
// stall is read and judged on the three.
func TestAPartialStallLongerThanTheBaselineIsReadEveryPeriod(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(threeHosts)}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	for k := int64(5); k < 13; k++ {
		streamed(t, buckets, k, map[string]float64{"a": 40}, 10)
		if values, completeness := judged(t, r, k); len(values) != 3 || completeness != execution.CompletenessFull {
			t.Fatalf("period %d with one series streamed: %v %s, want the three whole", k, values, completeness)
		}
		if reads := reader.readsOf(startOf(k)); reads != 1 {
			t.Fatalf("period %d read %d times, want once", k, reads)
		}
	}
}

// I4: the stream stalls mid-period. Host a crossed fatal at offset 10 and
// was written early; the aggregate path holds an earlier fatal point of it
// at offset 5 and the points of b and c the stream never carried. a keeps
// the record it was written early on; b and c are judged on the aggregate
// path's.
func TestASeriesWrittenEarlyKeepsItsRecordWhenThePeriodIsReadFromTheAggregatePath(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		points := append(hostsAt(map[string]float64{"a": 97}, start, 5), hostsAt(map[string]float64{"b": 60, "c": 40}, start, 30)...)
		return realtimeperiod.VMRead{Points: points, Complete: true}, nil
	}}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	streamed(t, buckets, 5, map[string]float64{"a": 95}, 10)
	identity := at("a", 95, startOf(5), 10).Identity()
	if !buckets.NoteEarly(group, planOf("7"), startOf(5), identity, realtimeperiod.EarlyEvent{EventID: "early-a",
		EventTimeMs: (startOf(5) + 10) * 1000}) {
		t.Fatal("fixture: a's crossing not noted early")
	}
	values, completeness := judged(t, r, 5)
	want := map[string]string{`"a"`: "95", `"b"`: "60", `"c"`: "40"}
	if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want %v: a as written early, b and c from the aggregate path", values, completeness, want)
	}
}

// I1: points merge by time, series by series. The stream carried a's fatal
// point at offset 50, not written early; the aggregate path, a step behind,
// holds a's earlier points, all below warning, and b and c. a is judged on
// its fatal point. And a series only the stream carried, d, the aggregate
// path not holding it yet, is kept.
func TestPointsMergeByTimeAndASeriesOnlyTheStreamCarriedIsKept(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		var points []realtimeinput.Point
		for offset := int64(0); offset <= 40; offset += 10 {
			points = append(points, at("a", 40, start, offset))
		}
		points = append(points, hostsAt(map[string]float64{"b": 40, "c": 40}, start, 30)...)
		return realtimeperiod.VMRead{Points: points, Complete: true}, nil
	}}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, map[string]float64{"a": 40, "b": 40, "c": 40, "d": 40}, 10)
		judged(t, r, k)
	}
	streamed(t, buckets, 5, map[string]float64{"a": 95}, 50)
	streamed(t, buckets, 5, map[string]float64{"d": 45}, 20)
	values, completeness := judged(t, r, 5)
	want := map[string]string{`"a"`: "95", `"b"`: "40", `"c"`: "40", `"d"`: "45"}
	if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want %v", values, completeness, want)
	}
}

// I2: a period neither the stream nor the aggregate path holds a point of,
// after a baseline of three. Read at start + 100 and, the aggregate path
// still short of the baseline, again at start + 150 - twice, no more - and
// judged on nothing, whole: no data is judged as before.
func TestAPeriodNeitherPathHoldsIsJudgedEmptyAfterTwoReads(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(int, int64) (realtimeperiod.VMRead, error) { return realtimeperiod.VMRead{Complete: true}, nil }}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	values, completeness := judged(t, r, 5)
	if len(values) != 0 || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want none, whole", values, completeness)
	}
	if reads := reader.readsOf(startOf(5)); reads != 2 {
		t.Fatalf("reads %d, want two: at start + 100 and start + 150", reads)
	}
	for _, read := range reader.reads {
		if read.periodStart == startOf(5) && read.group.QueryGroup != group {
			t.Fatalf("read of group %s, want %s", read.group.QueryGroup, group)
		}
	}
}

// I1: the aggregate path writes late. Read at start + 100 it holds one of
// the three series, so the period is read again at start + 150, where it
// holds all three, and judged on them.
func TestAPeriodTheAggregatePathHoldsInPartIsReadAgainAtTheClock(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{}
	r := stallRig(t, buckets, reader, nil)
	reader.answer = holding(threeHosts)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	reader.answer = func(read int, start int64) (realtimeperiod.VMRead, error) {
		if reader.readsOf(start) == 1 {
			return realtimeperiod.VMRead{Points: hostsAt(map[string]float64{"a": 40}, start, 30), Complete: true}, nil
		}
		return realtimeperiod.VMRead{Points: hostsAt(threeHosts, start, 30), Complete: true}, nil
	}
	values, completeness := judged(t, r, 5)
	if len(values) != 3 || completeness != execution.CompletenessFull || reader.readsOf(startOf(5)) != 2 {
		t.Fatalf("records %v %s after %d reads, want the three whole after two", values, completeness, reader.readsOf(startOf(5)))
	}
}

// A read of the aggregate path that fails, or answers in part, reads the
// period PARTIAL as vm_read_failed and judges nothing on it; such a period
// does not lower the baseline, so the next period, its stream whole, reads
// nothing.
func TestAPeriodTheAggregatePathDoesNotAnswerWholeIsReadPartial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(int, int64) (realtimeperiod.VMRead, error)
	}{
		{"failed", func(int, int64) (realtimeperiod.VMRead, error) { return realtimeperiod.VMRead{}, errors.New("timeout") }},
		{"in part", func(_ int, start int64) (realtimeperiod.VMRead, error) {
			return realtimeperiod.VMRead{Points: hostsAt(threeHosts, start, 30), Complete: false}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
			reader := &vmReader{answer: holding(threeHosts)}
			r := stallRig(t, buckets, reader, nil)
			for k := int64(0); k < 5; k++ {
				streamed(t, buckets, k, threeHosts, 10)
				judged(t, r, k)
			}
			reader.answer = tc.answer
			if _, completeness := judged(t, r, 5); completeness != execution.CompletenessPartial {
				t.Fatalf("completeness %s, want PARTIAL", completeness)
			}
			streamed(t, buckets, 6, threeHosts, 10)
			before := len(reader.reads)
			if values, completeness := judged(t, r, 6); len(values) != 3 || completeness != execution.CompletenessFull ||
				len(reader.reads) != before {
				t.Fatalf("the period after: %v %s, %d reads, want its stream whole and no read", values, completeness,
					len(reader.reads)-before)
			}
		})
	}
}

// I5: a channel not healthy has its period read however many series the
// stream carried; when the aggregate path holds no more, the stream's own
// records are judged. A healthy channel with the baseline met reads
// nothing past the seed.
func TestAnUnhealthyChannelReadsThePeriodAndKeepsTheStreamWhenItIsWhole(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(map[string]float64{"a": 40, "b": 40, "c": 40})}
	// Not healthy from the instant period 5 closes: period 4 closes past period 5's start.
	channel := health{trigger: "topic_silent", unhealthyFrom: startOf(5) + 91}
	r := stallRig(t, buckets, reader, channel)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	if reads := reader.readsPastTheSeed(); reads != 0 {
		t.Fatalf("reads while healthy: %d past the seed, want none", reads)
	}
	streamed(t, buckets, 5, map[string]float64{"a": 70, "b": 70, "c": 70}, 10)
	values, completeness := judged(t, r, 5)
	want := map[string]string{`"a"`: "70", `"b"`: "70", `"c"`: "70"}
	if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull || reader.readsOf(startOf(5)) != 1 {
		t.Fatalf("records %v %s after %d reads, want the stream's own %v whole after one read", values, completeness,
			reader.readsOf(startOf(5)), want)
	}
}

// After a worker takes the group over it holds no baseline: the first period
// it closes is read from the aggregate path all the same, so a partial stall
// under way when the group moved is judged on the aggregate path's points,
// and the baseline is three from then on.
func TestTheFirstPeriodAfterATakeOverIsReadToSeedTheBaseline(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(threeHosts)}
	r := stallRig(t, buckets, reader, nil)
	streamed(t, buckets, 0, map[string]float64{"a": 40}, 10)
	if values, completeness := judged(t, r, 0); len(values) != 3 || completeness != execution.CompletenessFull ||
		reader.readsOf(startOf(0)) != 1 {
		t.Fatalf("first period: %v %s after %d reads, want the three whole after one", values, completeness, reader.readsOf(startOf(0)))
	}
	streamed(t, buckets, 1, map[string]float64{"a": 40}, 10)
	if values, _ := judged(t, r, 1); len(values) != 3 || reader.readsOf(startOf(1)) != 1 {
		t.Fatalf("second period: %v after %d reads, want the three after one (baseline three)", values, reader.readsOf(startOf(1)))
	}
}

// The read names the group as its facts have it and asks for the period's
// Plans' own items.
func TestTheAggregatePathIsAskedForTheGroupsItems(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(threeHosts)}
	r := stallRig(t, buckets, reader, nil)
	judged(t, r, 0)
	if len(reader.reads) == 0 {
		t.Fatal("no read of the first period")
	}
	read := reader.reads[0]
	want := realtimeperiod.RealtimeGroupRef{QueryGroup: group, TenantID: "tenant", BusinessID: "2", ResultTableID: realtimeInput.ResultTableID,
		Cluster: realtimeInput.Cluster, Topic: realtimeInput.Topic, SpaceScope: "bkcc__2", Timezone: "UTC"}
	if read.group != want || read.periodStart != startOf(0) || len(read.items) != 1 || read.items[0].Item != itemOf(t, "7") {
		t.Fatalf("read %+v, want the group %+v over Plan 7's item for %d", read, want, startOf(0))
	}
}

// A point of the aggregate path goes to a Plan as the stream would route it:
// of its metric, its series passing its conditions. Plan 7 takes hosts a and
// b; the aggregate path holds c too, and of another metric. Through a stall
// the period is judged on a and b alone, and the aggregate path's series
// are counted over them: the stream back whole with a and b, nothing is
// read.
func TestTheAggregatePathsPointsGoToAPlanByItsMetricAndConditions(t *testing.T) {
	held := heldPlan(t, "7", "cpu_usage")
	held.Compiled = realtimePlanOf(t, "7", "cpu_usage",
		[][]contract.RealtimeConditionV2{{{Key: "host", Method: contract.RealtimeConditionEq, Values: []string{"a", "b"}}}})
	buckets := heldBuckets(t, 0, 1<<20, held)
	vm := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		points := hostsAt(map[string]float64{"a": 95, "b": 40, "c": 95}, start, 30)
		other := at("a", 99, start, 20)
		other.Metric = "mem_usage"
		return realtimeperiod.VMRead{Points: append(points, other), Complete: true}, nil
	}}
	r := stallRig(t, buckets, vm, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, map[string]float64{"a": 40, "b": 40}, 10)
		// The stream whole by what Plan 7 takes: judged on its own, c not
		// counted against it.
		if values, _ := judged(t, r, k); values[`"a"`] != "40" {
			t.Fatalf("whole period %d: %v, want the stream's own", k, values)
		}
	}
	values, completeness := judged(t, r, 5)
	want := map[string]string{`"a"`: "95", `"b"`: "40"}
	if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want %v: c and the other metric are not Plan 7's", values, completeness, want)
	}
	streamed(t, buckets, 6, map[string]float64{"a": 40, "b": 40}, 10)
	before := len(vm.reads)
	if values, _ := judged(t, r, 6); len(values) != 2 || len(vm.reads) != before {
		t.Fatalf("the stream back with a and b: %v, %d reads, want its own two and no read", values, len(vm.reads)-before)
	}
}

// Merged by time, a point of the aggregate path at the time of the stream's
// record is the stream's: the stream carried a at 40 at offset 30, the
// aggregate path holds a at 95 at that offset - a point written again, or
// rounded - and b and c. a is judged on the stream's point.
func TestAtTheStreamsOwnTimeTheStreamsPointIsKept(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		return realtimeperiod.VMRead{Points: hostsAt(map[string]float64{"a": 95, "b": 40, "c": 40}, start, 30), Complete: true}, nil
	}}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 30)
		judged(t, r, k)
	}
	streamed(t, buckets, 5, map[string]float64{"a": 40}, 30)
	values, completeness := judged(t, r, 5)
	want := map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40"}
	if !reflect.DeepEqual(values, want) || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want %v: a on the stream's point", values, completeness, want)
	}
}

// Two Plans of one group, one taking hosts a and b, the other c: through a
// stall each is judged on the aggregate path's points it takes, and no
// other - three records, not six.
func TestEachPlanOfAGroupTakesItsOwnPointsFromTheAggregatePath(t *testing.T) {
	plan := func(strategyID string, hosts ...string) realtimeperiod.HeldPlan {
		held := heldPlan(t, strategyID, "cpu_usage")
		held.Compiled = realtimePlanOf(t, strategyID, "cpu_usage",
			[][]contract.RealtimeConditionV2{{{Key: "host", Method: contract.RealtimeConditionEq, Values: hosts}}})
		return held
	}
	buckets := heldBuckets(t, 0, 1<<20, plan("7", "a", "b"), plan("8", "c"))
	reader := &vmReader{answer: holding(threeHosts)}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader}, "7", "8")
	records := func(k int64) int {
		t.Helper()
		now := startOf(k) + 91
		for attempt := 0; attempt < 4; attempt++ {
			_, consumer, err := r.read(slotOf(k), now)
			var deferred interface{ ReadinessReadyAt() time.Time }
			if errors.As(err, &deferred) && deferred.ReadinessReadyAt().Unix() > now {
				now = deferred.ReadinessReadyAt().Unix()
				continue
			}
			if err != nil {
				t.Fatalf("period %d at %d: %v", k, now, err)
			}
			count := 0
			for _, batch := range consumer.batches {
				count += len(batch.Dataset.Records())
			}
			return count
		}
		t.Fatalf("period %d deferred more than three times", k)
		return 0
	}
	for k := int64(0); k < 5; k++ {
		add(t, buckets, planOf("7"), hostsAt(map[string]float64{"a": 40, "b": 40}, startOf(k), 10)...)
		add(t, buckets, planOf("8"), hostsAt(map[string]float64{"c": 40}, startOf(k), 10)...)
		records(k)
	}
	if got := records(5); got != 3 {
		t.Fatalf("records %d through the stall, want three: a and b of Plan 7, c of Plan 8", got)
	}
}

// twoMetrics is a group of two Plans, 7 of cpu_usage and 8 of mem_usage of the same table, its topic read as progress
// says and the query service holding held of each period: a host's points of the two are of one second, as one row
// writes them. judge reads the k-th period and returns each metric's records by host - Plan 8's values are the odd ones -
// and its first query's completion.
type twoMetrics struct {
	t        *testing.T
	r        *rig
	buckets  *realtimeperiod.PeriodBuckets
	progress *topicProgress
	held     map[string]map[string]float64
}

func newTwoMetrics(t *testing.T) *twoMetrics {
	t.Helper()
	group := &twoMetrics{t: t, progress: &topicProgress{known: true}}
	plan := func(strategyID, metric string) realtimeperiod.HeldPlan {
		held := heldPlan(t, strategyID, metric)
		held.Compiled = realtimePlanOf(t, strategyID, metric, nil)
		return held
	}
	group.buckets = heldBuckets(t, 0, 1<<20, plan("7", "cpu_usage"), plan("8", "mem_usage"))
	group.r = newRig(t, group.buckets, group.progress, realtimeperiod.SourceConfig{VMReader: &vmReader{
		answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
			return realtimeperiod.VMRead{Points: append(valuesAt("cpu_usage", group.held["cpu_usage"], start, 30),
				valuesAt("mem_usage", group.held["mem_usage"], start, 30)...), Complete: true}, nil
		}}}, "7", "8")
	return group
}

func valuesAt(metric string, values map[string]float64, start, offset int64) []realtimeinput.Point {
	points := hostsAt(values, start, offset)
	for index := range points {
		points[index].Metric = metric
	}
	return points
}

func (group *twoMetrics) judge(k int64) (cpu, mem map[string]string, query execution.PhysicalQueryCompletion) {
	group.t.Helper()
	now := startOf(k) + 91
	for attempt := 0; attempt < 40; attempt++ {
		completion, consumer, err := group.r.read(slotOf(k), now)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) && deferred.ReadinessReadyAt().Unix() > now {
			now = deferred.ReadinessReadyAt().Unix()
			continue
		}
		if err != nil {
			group.t.Fatalf("period %d at %d: %v", k, now, err)
		}
		cpu, mem = map[string]string{}, map[string]string{}
		for _, batch := range consumer.batches {
			for _, record := range batch.Dataset.Records() {
				value, into := string(record.Values["value"]), cpu
				if strings.HasSuffix(value, "1") {
					into = mem
				}
				into[string(record.Dimensions["host"])] = value
			}
		}
		return cpu, mem, completion.PhysicalQueries[0]
	}
	group.t.Fatalf("period %d is still deferred", k)
	return nil, nil, execution.PhysicalQueryCompletion{}
}

// Two Plans of one group, of two metrics of its table, their hosts the same: through a stall each is judged on all the
// aggregate path holds of its metric - a host's point of one is no repeat of its point of the other, of the same second
// though they are.
func TestEachMetricOfAGroupIsJudgedOnTheAggregatePath(t *testing.T) {
	group := newTwoMetrics(t)
	group.held = map[string]map[string]float64{"cpu_usage": {"a": 40, "b": 95}, "mem_usage": {"a": 91, "b": 41}}
	group.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}
	for k := int64(0); k < 6; k++ {
		if k < 5 {
			add(t, group.buckets, planOf("7"), valuesAt("cpu_usage", group.held["cpu_usage"], startOf(k), 10)...)
			add(t, group.buckets, planOf("8"), valuesAt("mem_usage", group.held["mem_usage"], startOf(k), 10)...)
		}
		cpu, mem, _ := group.judge(k)
		if wantCPU, wantMem := (map[string]string{`"a"`: "40", `"b"`: "95"}), (map[string]string{`"a"`: "91", `"b"`: "41"}); !reflect.DeepEqual(cpu, wantCPU) || !reflect.DeepEqual(mem, wantMem) {
			t.Fatalf("period %d: cpu %v, mem %v, want %v and %v", k, cpu, mem, wantCPU, wantMem)
		}
	}
}

// The aggregate path's points count in the period [start, start + 60) they
// fall in: e at its start is the period's, d at start + 60 the next one's.
func TestAnAggregatePointCountsInThePeriodItFallsIn(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		points := append(hostsAt(threeHosts, start, 30), at("e", 40, start, 0), at("d", 40, start, 60))
		return realtimeperiod.VMRead{Points: points, Complete: true}, nil
	}}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, map[string]float64{"a": 40, "b": 40, "c": 40, "e": 40}, 10)
		judged(t, r, k)
	}
	values, _ := judged(t, r, 5)
	want := map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40", `"e"`: "40"}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("records %v, want %v: d is the next period's", values, want)
	}
}

// The aggregate path times a point at the end of the second it fell in: the
// stream's point of a at offset 30.5 is the aggregate path's at offset 31,
// read again, and the stream's is kept.
func TestTheAggregatePathsPointOfTheStreamsSecondIsTheStreamsPoint(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		return realtimeperiod.VMRead{Points: hostsAt(map[string]float64{"a": 95, "b": 40, "c": 40}, start, 31), Complete: true}, nil
	}}
	r := stallRig(t, buckets, reader, nil)
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	point := at("a", 40, startOf(5), 30)
	point.EventTimeMs += 500
	add(t, buckets, planOf("7"), point)
	values, _ := judged(t, r, 5)
	if want := map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40"}; !reflect.DeepEqual(values, want) {
		t.Fatalf("records %v, want %v: a on the stream's point", values, want)
	}
}

// A period the stream fell short of within a salt switchover of its table is
// read PARTIAL salt_switchover, judged on nothing, the baseline left as it
// was: the next period, its stream whole, reads nothing. Each read is heard
// as it is concluded, by why and what it came to.
func TestAPeriodWithinASaltSwitchoverIsReadPartialBySwitchover(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(threeHosts)}
	var reasons []map[string]int
	var heard []string
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) { reasons = append(reasons, facts.PartialPlans) },
		ObserveVMRead: func(trigger, result string) { heard = append(heard, trigger+"/"+result) }}, "7")
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	reader.answer = func(int, int64) (realtimeperiod.VMRead, error) { return realtimeperiod.VMRead{Switchover: true}, nil }
	if _, completeness := judged(t, r, 5); completeness != execution.CompletenessPartial {
		t.Fatalf("completeness %s, want PARTIAL", completeness)
	}
	if last := reasons[len(reasons)-1]; last[realtimeperiod.PeriodPartialSaltSwitchover] != 1 {
		t.Fatalf("reasons %v, want salt_switchover", last)
	}
	want := []string{"take_over/realtime_kept", "series_drop/switchover_skipped"}
	if !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %v, want %v", heard, want)
	}
	streamed(t, buckets, 6, threeHosts, 10)
	before := len(reader.reads)
	if _, completeness := judged(t, r, 6); completeness != execution.CompletenessFull || len(reader.reads) != before {
		t.Fatalf("the period after: %s, %d reads, want whole and no read", completeness, len(reader.reads)-before)
	}
}

// A group read by a data label over two tables: the aggregate path holds each
// series once a table, three points of it each, and projected to the
// stream's identity - its table left out - the two are one series. Counted
// by series, not by point, they do not outnumber the stream's three, and the
// period is the stream's.
func TestTheSameSeriesOfTwoTablesIsOneSeries(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		var points []realtimeinput.Point
		for table := 0; table < 2; table++ {
			for _, offset := range []int64{10, 30, 50} {
				points = append(points, hostsAt(threeHosts, start, offset)...)
			}
		}
		return realtimeperiod.VMRead{Points: points, Complete: true}, nil
	}}
	var heard []string
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObserveVMRead: func(trigger, result string) { heard = append(heard, trigger+"/"+result) }}, "7")
	streamed(t, buckets, 0, map[string]float64{"a": 70, "b": 70, "c": 70}, 10)
	values, _ := judged(t, r, 0)
	if want := map[string]string{`"a"`: "70", `"b"`: "70", `"c"`: "70"}; !reflect.DeepEqual(values, want) ||
		!reflect.DeepEqual(heard, []string{"take_over/realtime_kept"}) {
		t.Fatalf("records %v heard %v, want the stream's own %v, realtime kept", values, heard, want)
	}
}

// pieceFacts is the fixture group's facts as a piece of a split group: piece
// index of count by shard's dimension.
func pieceFacts(t *testing.T, shard execution.ShardRef) execution.QueryPlanFacts {
	t.Helper()
	facts := realtimeFacts(t)
	facts.QueryRevision, facts.Shard = "", &shard
	if shard.Dimension == execution.SaltDimension {
		input := *facts.Realtime
		input.Partitions = 2
		facts.Realtime = &input
	}
	built, err := execution.BuildQueryPlanFacts(facts)
	if err != nil {
		t.Fatal(err)
	}
	return built
}

// A piece of a group split by salt asks the aggregate path for its own salts,
// and what comes back is that piece's: the query service drops bk_salt from a
// series whose query only filters by it, so the points carry no
// salt. Through a stall the piece is judged on them.
func TestAPieceSplitBySaltIsJudgedOnWhatItsSaltsRead(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlanReading(t, pieceFacts(t, execution.SaltShard(1, 2))))
	reader := &vmReader{answer: holding(threeHosts)}
	r := stallRig(t, buckets, reader, nil)
	facts := pieceFacts(t, execution.SaltShard(1, 2))
	r.facts = &facts
	for k := int64(0); k < 5; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		judged(t, r, k)
	}
	values, completeness := judged(t, r, 5)
	if len(values) != 3 || completeness != execution.CompletenessFull {
		t.Fatalf("the stalled period of the salt piece: %v %s, want the three the aggregate path read for it", values, completeness)
	}
	if read := reader.reads[len(reader.reads)-1]; read.group.Shard != execution.SaltShard(1, 2) {
		t.Fatalf("read for %+v, want the piece's shard", read.group.Shard)
	}
}

// A piece of a group split by series hash cannot ask for its own series: the
// aggregate path answers every series of the group, and the piece takes the
// ones whose digest falls in it, as the stream routes them.
func TestAPieceSplitBySeriesHashTakesItsOwnSeriesFromTheAggregatePath(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlanReading(t, pieceFacts(t, execution.SeriesHashShard(1, 2))))
	hosts := map[string]float64{"a": 40, "b": 40, "c": 40, "d": 40, "e": 40, "f": 40}
	reader := &vmReader{answer: holding(hosts)}
	r := stallRig(t, buckets, reader, nil)
	shard := execution.SeriesHashShard(1, 2)
	facts := pieceFacts(t, shard)
	r.facts = &facts
	own := map[string]string{}
	for _, point := range hostsAt(hosts, startOf(0), 30) {
		digest, err := realtimeperiod.PointSeriesDigest(facts, point)
		if err != nil {
			t.Fatal(err)
		}
		if execution.SeriesHashPiece(digest, 2) == 1 {
			own[`"`+point.Labels[0].Value+`"`] = "40"
		}
	}
	if len(own) == 0 || len(own) == len(hosts) {
		t.Fatalf("fixture: piece 1 of 2 holds %d of the %d hosts, want some and not all", len(own), len(hosts))
	}
	values, completeness := judged(t, r, 0)
	if !reflect.DeepEqual(values, own) || completeness != execution.CompletenessFull {
		t.Fatalf("records %v %s, want the piece's own %v", values, completeness, own)
	}
}

// The read that seeds the baseline after a take-over says nothing of the
// stream: it failing, the period is judged on the stream's own records as it
// was before the aggregate path was read at all - a new reading failing never
// turns a period that was judged into one that is not - and the next period
// is read to seed the baseline again.
func TestASeedReadThatFailsLeavesThePeriodToTheStream(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: func(int, int64) (realtimeperiod.VMRead, error) { return realtimeperiod.VMRead{}, errors.New("timeout") }}
	var heard []string
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObserveVMRead: func(trigger, result string) { heard = append(heard, trigger+"/"+result) }}, "7")
	for k := int64(0); k < 2; k++ {
		streamed(t, buckets, k, threeHosts, 10)
		values, completeness := judged(t, r, k)
		if len(values) != 3 || completeness != execution.CompletenessFull || reader.readsOf(startOf(k)) != 1 {
			t.Fatalf("period %d: %v %s after %d reads, want the stream's own three whole after one seed read", k, values,
				completeness, reader.readsOf(startOf(k)))
		}
	}
	if want := []string{"take_over/failed", "take_over/failed"}; !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %v, want %v", heard, want)
	}
}

// The aggregate path holding a series the stream did not carry is a stream
// short of it, whatever the counts: the stream carried a and b, the aggregate
// path holds a and c - two each - and the period is judged on a, b and c.
func TestASeriesOnlyTheAggregatePathHoldsIsJudgedWhateverTheCounts(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(map[string]float64{"a": 40, "c": 40})}
	r := stallRig(t, buckets, reader, nil)
	streamed(t, buckets, 0, map[string]float64{"a": 40, "b": 40}, 10)
	values, _ := judged(t, r, 0)
	if want := map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40"}; !reflect.DeepEqual(values, want) {
		t.Fatalf("records %v, want %v", values, want)
	}
}

// Every period concluded is heard as a period of its group's stall or not,
// read from the aggregate path or not, with its group, topic and start: what
// a stall's lines and its topic on the fleet are made of.
func TestEveryPeriodConcludedIsHeardWithItsTopic(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlan(t))
	reader := &vmReader{answer: holding(threeHosts)}
	var heard []realtimeperiod.StallFacts
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObserveStall: func(facts realtimeperiod.StallFacts) { heard = append(heard, facts) }}, "7")
	for k := int64(0); k < 3; k++ {
		if k < 2 {
			streamed(t, buckets, k, threeHosts, 10)
		}
		judged(t, r, k)
	}
	want := []realtimeperiod.StallFacts{
		{QueryGroup: group, Cluster: realtimeInput.Cluster, Topic: realtimeInput.Topic, PeriodStart: startOf(0), Trigger: "take_over", Result: "realtime_kept"},
		{QueryGroup: group, Cluster: realtimeInput.Cluster, Topic: realtimeInput.Topic, PeriodStart: startOf(1)},
		{QueryGroup: group, Cluster: realtimeInput.Cluster, Topic: realtimeInput.Topic, PeriodStart: startOf(2), Trigger: "series_drop", Result: "vm_judged"},
	}
	if !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %+v, want %+v", heard, want)
	}
	if heard[0].Stalled() || heard[1].Stalled() || !heard[2].Stalled() {
		t.Fatal("stalled: want the period judged on the aggregate path alone")
	}
}

// recordsOf is how many records the k-th period was delivered with, read as judged reads it.
func recordsOf(t *testing.T, r *rig, k int64) int {
	t.Helper()
	now := startOf(k) + 91
	for attempt := 0; attempt < 4; attempt++ {
		_, consumer, err := r.read(slotOf(k), now)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) && deferred.ReadinessReadyAt().Unix() > now {
			now = deferred.ReadinessReadyAt().Unix()
			continue
		}
		if err != nil {
			t.Fatalf("period %d at %d: %v", k, now, err)
		}
		count := 0
		for _, batch := range consumer.batches {
			count += len(batch.Dataset.Records())
		}
		return count
	}
	t.Fatalf("period %d deferred more than three times", k)
	return 0
}

// perLabelSetFacts is the fixture group's facts as the control plane compiles a REAL_TIME item of no agg_dimension
// (controlplane buildLegacyUQNormalization, perLabelSet): a series per label set, every label a dimension but those the
// platform's realtime access leaves out.
func perLabelSetFacts(t *testing.T) execution.QueryPlanFacts {
	t.Helper()
	facts := realtimeFacts(t)
	facts.QueryRevision = ""
	facts.Normalization.DatasetContract.IdentityFields = []string{}
	facts.Normalization.DatasetContract.DynamicDimensions = true
	facts.Normalization.DatasetContract.DynamicDimensionsExclude = []string{"__bk_db__", "__name__", "bk_cmdb_level", "bk_supplier_id", "db", "result_table_id"}
	built, err := execution.BuildQueryPlanFacts(facts)
	if err != nil {
		t.Fatal(err)
	}
	return built
}

// The aggregate path stores a series under labels the stream's point does not
// carry, and a series is the one its record is delivered as: a label the
// realtime access leaves out of a series - its supplier, here - names no other
// series, so host a the stream carried and the aggregate path's host a are one
// record, not delivered twice, which the Slot refuses as a duplicate named
// input every attempt until its clock gives up on it. A label the realtime
// access keeps names another series all the same: the aggregate path's host a
// in another zone is a series of its own, beside the stream's.
func TestASeriesTheAggregatePathStoresUnderMoreLabelsIsTheStreamsSeries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label realtimeinput.Label
		want  int
	}{
		{name: "a label the realtime access leaves out", label: realtimeinput.Label{Name: "bk_supplier_id", Value: "0"}, want: 3},
		{name: "a label it keeps", label: realtimeinput.Label{Name: "zone", Value: "z1"}, want: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buckets := heldBuckets(t, 0, 1<<20, stalledPlanReading(t, perLabelSetFacts(t)))
			reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
				points := hostsAt(map[string]float64{"a": 40, "b": 40, "c": 40}, start, 30)
				for index := range points {
					points[index].Labels = append(points[index].Labels, tc.label)
					sort.Slice(points[index].Labels, func(i, j int) bool { return points[index].Labels[i].Name < points[index].Labels[j].Name })
				}
				return realtimeperiod.VMRead{Points: points, Complete: true}, nil
			}}
			r := stallRig(t, buckets, reader, nil)
			facts := perLabelSetFacts(t)
			r.facts = &facts
			streamed(t, buckets, 0, map[string]float64{"a": 40}, 10)
			if got := recordsOf(t, r, 0); got != tc.want {
				t.Fatalf("records %d, want %d", got, tc.want)
			}
		})
	}
}
