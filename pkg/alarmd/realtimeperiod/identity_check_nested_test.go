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
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// A table whose real series nest - a host's series and its ports',
// a pod's and its containers' (VictoriaMetrics holds no empty label, so a pod-level series has no container) - under a
// label the storage adds to every series. Expected by the rule's intent: structural, the aggregation link holding
// exactly the storage label.
func TestNestedSeriesUnderAStorageLabelAreStructural(t *testing.T) {
	facts := perLabelSetFacts(t)
	for _, tc := range []struct {
		name       string
		stream, vm []realtimeinput.Point
	}{
		{name: "host and host:port", stream: many("host=a", "host=a,port=80"),
			vm: many("host=a,zone=z1", "host=a,port=80,zone=z1")},
		{name: "pod and its containers", stream: many("pod=p", "pod=p,container=c1", "pod=p,container=c2"),
			vm: many("pod=p,zone=z1", "pod=p,container=c1,zone=z1", "pod=p,container=c2,zone=z1")},
	} {
		want := realtimeperiod.IdentityCheck{Result: realtimeperiod.IdentityMismatchStructural,
			Direction: realtimeperiod.IdentityVMExtra, Names: []string{"zone"}}
		if got := realtimeperiod.CompareIdentities(facts, tc.stream, tc.vm); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, want)
		}
	}
}

// With a label the storage adds to every series, no read with series on both sides
// compares consistent, whatever series of the table either side holds - so "consistent clears" cannot clear a true
// table-wide confirmation.
func TestAStorageLabelOnEverySeriesNeverComparesConsistent(t *testing.T) {
	facts := perLabelSetFacts(t)
	universe := []string{"host=a", "host=a,port=80", "host=a,port=81", "host=b", "host=b,port=80", "pod=p",
		"pod=p,container=c1"}
	random := rand.New(rand.NewSource(17))
	results := map[string]int{}
	for i := 0; i < 20000; i++ {
		var stream, vm []string
		for _, one := range universe {
			if random.Intn(2) == 0 {
				stream = append(stream, one)
			}
			if random.Intn(2) == 0 {
				vm = append(vm, one+",zone=z1")
			}
		}
		got := realtimeperiod.CompareIdentities(facts, many(stream...), many(vm...))
		results[got.Result]++
		if got.Result == realtimeperiod.IdentityConsistent {
			t.Fatalf("stream %v vm %v compared consistent", stream, vm)
		}
	}
	t.Logf("results %v", results)
}

// On B13's reads, while the storage adds zone, every period is read - the ghost series the merge
// delivers keep the baseline above the stream - and every whole read compares structural; once it no longer does, the
// next period's read compares consistent, which is what clears the table.
func TestEveryPeriodIsComparedWhileTheLabelStaysAndConsistentOnceItGoes(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, stalledPlanReading(t, perLabelSetFacts(t)))
	reader := &vmReader{answer: func(_ int, start int64) (realtimeperiod.VMRead, error) {
		labels := []string{"host=a,zone=z1", "host=b,zone=z1"}
		if start >= startOf(2) {
			labels = []string{"host=a", "host=b"}
		}
		points := many(labels...)
		for index := range points {
			points[index].EventTimeMs = (start + 30) * 1000
		}
		return realtimeperiod.VMRead{Points: points, Complete: true}, nil
	}}
	var heard []realtimeperiod.IdentityFacts
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: reader,
		ObserveIdentity: func(facts realtimeperiod.IdentityFacts) { heard = append(heard, facts) }}, "7")
	facts := perLabelSetFacts(t)
	r.facts = &facts
	for k := int64(0); k < 4; k++ {
		streamed(t, buckets, k, map[string]float64{"a": 40, "b": 40}, 10)
		judged(t, r, k)
	}
	byPeriod := map[int64][]string{}
	for _, one := range heard {
		byPeriod[(one.PeriodStart-startOf(0))/60] = append(byPeriod[(one.PeriodStart-startOf(0))/60],
			one.Trigger+":"+one.Check.Result+":"+strings.Join(one.Check.Names, ","))
	}
	t.Logf("heard by period %v", byPeriod)
	for k := int64(0); k < 2; k++ {
		if len(byPeriod[k]) == 0 {
			t.Errorf("period %d not compared while the label stays", k)
		}
		for _, one := range byPeriod[k] {
			if !strings.Contains(one, realtimeperiod.IdentityMismatchStructural+":zone") {
				t.Errorf("period %d compared %s, want structural zone", k, one)
			}
		}
	}
	if len(byPeriod[2]) == 0 || !strings.Contains(byPeriod[2][0], realtimeperiod.IdentityConsistent) {
		t.Errorf("period 2 compared %v, want consistent once the label goes", byPeriod[2])
	}
}
