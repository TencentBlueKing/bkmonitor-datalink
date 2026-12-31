// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// series is a point of the fixture's metric under labels written k=v,k=v.
func series(labels string) realtimeinput.Point {
	point := realtimeinput.Point{Metric: "cpu_usage", Value: 1}
	for _, pair := range strings.Split(labels, ",") {
		name, value, _ := strings.Cut(pair, "=")
		point.Labels = append(point.Labels, realtimeinput.Label{Name: name, Value: value})
	}
	sort.Slice(point.Labels, func(i, j int) bool { return point.Labels[i].Name < point.Labels[j].Name })
	return point
}

func many(labels ...string) []realtimeinput.Point {
	out := make([]realtimeinput.Point, 0, len(labels))
	for _, one := range labels {
		out = append(out, series(one))
	}
	return out
}

// Series by series, named by the identity the group's facts derive (016 B14 section 4), a series per label set:
// the labels its dataset contract leaves out are of no identity. Every case worked from the rule, not from the code.
func TestARealtimeGroupsSeriesAreComparedSeriesBySeries(t *testing.T) {
	facts := perLabelSetFacts(t)
	for _, tc := range []struct {
		name       string
		stream, vm []realtimeinput.Point
		want       realtimeperiod.IdentityCheck
	}{
		{name: "the same series", stream: many("host=a", "host=b"), vm: many("host=a", "host=b"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityConsistent}},
		{name: "the labels the contract leaves out are of no identity", stream: many("host=a"),
			vm:   many("host=a,__name__=cpu_usage_value,result_table_id=t,__bk_db__=default,bk_supplier_id=0"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityConsistent}},
		{name: "the stream short of a series, not of labels", stream: many("host=a"), vm: many("host=a", "host=b", "host=c"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityConsistent}},
		// {host=a} and {host=a,port=80} both real: the first is taken out as the same series, and the second has no
		// series left to pair with.
		{name: "two real series, one holding the other's labels", stream: many("host=a"), vm: many("host=a", "host=a,port=80"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityConsistent}},
		{name: "the aggregation link holds every series under one more label", stream: many("host=a", "host=b"),
			vm: many("host=a,zone=z1", "host=b,zone=z1"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"zone"}}},
		{name: "the stream carries every series under one more label", stream: many("host=a,rack=r1", "host=b,rack=r2"),
			vm: many("host=a", "host=b"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural, Direction: realtimeperiod.IdentityRealtimeExtra,
				Names: []string{"rack"}}},
		// One series alike: not the structural shape, a mismatch all the same.
		{name: "one pair differs, another series alike", stream: many("host=a", "host=b"), vm: many("host=a,port=80", "host=b"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatch, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"port"}}},
		// Not every series of the aggregation link carries the label: not structural.
		{name: "the label on some series of the side with more", stream: many("host=a", "host=b"),
			vm: many("host=a,port=80", "host=c"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatch, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"port"}}},
		// {host=a,port=80,zone=z1} holds {host=a}'s labels and {host=a,port=80}'s: it pairs with the one holding the
		// most of them, and every pair differs by zone alone.
		{name: "a series of the aggregation link pairs with the one holding the most of its labels",
			stream: many("host=a", "host=a,port=80"), vm: many("host=a,zone=z1", "host=a,port=80,zone=z1"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"zone"}}},
		{name: "a series of the stream pairs with the one holding the most of its labels",
			stream: many("host=a,rack=r1", "host=a,port=80,rack=r1"), vm: many("host=a", "host=a,port=80"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural, Direction: realtimeperiod.IdentityRealtimeExtra,
				Names: []string{"rack"}}},
		// {host=a,port=80,rack=r1} holds {host=a,port=80}'s labels and {host=a,rack=r1}'s, as many of each: it pairs
		// with both, and the pairs differ by different labels - no structural mismatch made of a guess between them.
		{name: "a series holding as many labels of two pairs with both",
			stream: many("host=a,port=80", "host=a,rack=r1"), vm: many("host=a,port=80,rack=r1"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatch, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"port", "rack"}}},
		{name: "pairs differing by other labels", stream: many("host=a", "host=b"), vm: many("host=a,zone=z1", "host=b,port=80"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatch, Direction: realtimeperiod.IdentityVMExtra,
				Names: []string{"port", "zone"}}},
		{name: "pairs both ways", stream: many("host=a", "host=b,rack=r1"), vm: many("host=a,zone=z1", "host=b"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatch, Names: []string{"rack", "zone"}}},
		// A value written another way pairs with nothing: left over, not a mismatch.
		{name: "a value written another way", stream: many("host=a,disk=0"), vm: many("host=a,disk=0.0"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityIncomparableLeftover}},
		{name: "no series streamed", stream: nil, vm: many("host=a"),
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityIncomparableNoRealtime}},
		{name: "none held by the aggregation link", stream: many("host=a"), vm: nil,
			want: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityIncomparableNoVM}},
	} {
		if got := realtimeperiod.CompareIdentities(facts, tc.stream, tc.vm); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// The series left over of a side in more label-name sets than a comparison pairs by are not compared
// (IdentityLabelSetsBound): a comparison is linear in the series. At the bound they are.
func TestSeriesInMoreLabelSetsThanTheBoundAreNotCompared(t *testing.T) {
	shaped := func(sets int) []realtimeinput.Point {
		out := make([]realtimeinput.Point, 0, sets)
		for index := range sets {
			out = append(out, series(fmt.Sprintf("host=a,l%02d=x", index)))
		}
		return out
	}
	facts := perLabelSetFacts(t)
	at := realtimeperiod.CompareIdentities(facts, shaped(realtimeperiod.IdentityLabelSetsBound), many("host=a,l00=x,zone=z1"))
	if at.Result != realtimeperiod.IdentityMismatchStructural || at.Direction != realtimeperiod.IdentityVMExtra ||
		!reflect.DeepEqual(at.Names, []string{"zone"}) {
		t.Fatalf("at the bound: %+v, want the aggregation link holding zone", at)
	}
	past := realtimeperiod.CompareIdentities(facts, shaped(realtimeperiod.IdentityLabelSetsBound+1), many("host=a,l00=x,zone=z1"))
	if past.Result != realtimeperiod.IdentityIncomparableLabelSets {
		t.Fatalf("past the bound: %+v, want incomparable by its label sets", past)
	}
	past = realtimeperiod.CompareIdentities(facts, many("host=b"), shaped(realtimeperiod.IdentityLabelSetsBound+1))
	if past.Result != realtimeperiod.IdentityIncomparableLabelSets {
		t.Fatalf("the aggregation link's past the bound: %+v, want incomparable by its label sets", past)
	}
}

// A group identified by fixed identity fields names a series by those alone: labels beyond them are of no identity,
// either side's, and never a mismatch.
func TestAGroupOfFixedIdentityFieldsComparesThoseAlone(t *testing.T) {
	got := realtimeperiod.CompareIdentities(realtimeFacts(t), many("host=a"), many("host=a,zone=z1"))
	if got.Result != realtimeperiod.IdentityConsistent {
		t.Fatalf("%+v, want consistent", got)
	}
}

// Every read of the aggregation link that answers whole compares the period's series as the stream carried them with
// the ones it read (016 B14 section 4, N+7: the reads B13 makes, the seed after a take-over and a read of a stream
// fallen short), and is heard with the group, its table and piece: the stream's records of the Plans read for, against
// the aggregation link's points they take. A read that does not answer whole compares nothing.
func TestEveryWholeReadOfTheAggregationLinkComparesTheGroupsSeries(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlanReading(t, perLabelSetFacts(t)))
	answers := []realtimeperiod.VMRead{
		{Points: []realtimeinput.Point{series("host=a,zone=z1"), series("host=b,zone=z1")}, Complete: true},
		{Complete: false},
	}
	reader := &vmReader{answer: func(read int, start int64) (realtimeperiod.VMRead, error) {
		answer := answers[min(read-1, len(answers)-1)]
		for index := range answer.Points {
			answer.Points[index].EventTimeMs = (start + 30) * 1000
		}
		return answer, nil
	}}
	var heard []realtimeperiod.IdentityFacts
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObserveIdentity: func(facts realtimeperiod.IdentityFacts) { heard = append(heard, facts) }}, "7")
	facts := perLabelSetFacts(t)
	r.facts = &facts
	streamed(t, buckets, 0, map[string]float64{"a": 40, "b": 40}, 10)
	judged(t, r, 0)
	want := []realtimeperiod.IdentityFacts{{QueryGroup: group, TenantID: "tenant", ResultTableID: realtimeInput.ResultTableID,
		PeriodStart: startOf(0), Trigger: realtimeperiod.VMReadTriggerTakeOver,
		Check: realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural, Direction: realtimeperiod.IdentityVMExtra,
			Names: []string{"zone"}}}}
	if !reflect.DeepEqual(heard, want) {
		t.Fatalf("heard %+v, want %+v", heard, want)
	}
	streamed(t, buckets, 1, map[string]float64{"a": 40}, 10)
	judged(t, r, 1)
	if len(heard) != 1 {
		t.Fatalf("heard %+v after a read not answered whole, want nothing more", heard[1:])
	}
}
