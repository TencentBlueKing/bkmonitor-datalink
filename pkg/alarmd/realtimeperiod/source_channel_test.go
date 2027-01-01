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
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// What these cases hold the period source to when a group's channel cannot be read (016 B17):
//
//	J1 every period is judged on what the query service holds of it, once, whatever kept the channel from being read;
//	J2 groups of one cluster do not all ask at once, and one that could not ask leaves its period to be asked again;
//	J3 an answer that holds fewer series than usual is judged on what it holds, and says nothing of the absence of the
//	   rest, for five periods of an outage at most;
//	J4 a channel that is healthy asks nothing.

// channelRig is a realtime group whose Plan 7 - cpu_usage, detecting no-data - its Slots freeze whole, with the realtime
// item the period is read from the query service by, so it is judged held or not. partitions is its topic as read now.
type channelRig struct {
	t         *testing.T
	source    *realtimeperiod.Source
	buckets   *realtimeperiod.PeriodBuckets
	reader    *vmReader
	progress  *topicProgress
	contracts map[execution.EvaluationTime]execution.FrozenExecutionContractRef
	plans     map[execution.EvaluationTime]access.FrozenPlan
	now       int64
	concluded []string
	refused   []string
}

func (r *channelRig) ResolveFrozenPlan(_ context.Context, contractRef execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	return r.plans[contractRef.Slot.EvaluationTime], nil
}

type anyPermits struct{ err error }

func (permits anyPermits) AcquireQueryPermit(_ context.Context, _ execution.SlotIdentity, _ execution.Operation, _ time.Time) (access.QueryPermit, error) {
	if permits.err != nil {
		return nil, permits.err
	}
	return anyPermit{}, nil
}

type anyPermit struct{}

func (anyPermit) RecoveryPermit() *execution.RecoveryPermit { return nil }

func (anyPermit) Release() {}

// newChannelRig is the rig of a group held when held says so, its reads answered by answer.
func newChannelRig(t *testing.T, held bool, answer func(int, int64) (realtimeperiod.VMRead, error),
	configure func(*realtimeperiod.SourceConfig)) *channelRig {
	t.Helper()
	r := &channelRig{t: t, reader: &vmReader{answer: answer}, contracts: map[execution.EvaluationTime]execution.FrozenExecutionContractRef{},
		plans: map[execution.EvaluationTime]access.FrozenPlan{}, progress: &topicProgress{known: true}}
	r.buckets = realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
	if held {
		r.hold()
	}
	evaluator, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		t.Fatal(err)
	}
	config := realtimeperiod.SourceConfig{Plans: r, Progress: r.progress, Channels: everEffective(), VMReader: r.reader,
		Permits: anyPermits{}, Detect: evaluator, Now: func() time.Time { return time.Unix(r.now, 0) },
		ObserveVMRead:  func(trigger, result string) { r.concluded = append(r.concluded, trigger+"/"+result) },
		ObserveRefused: func(_ execution.QueryGroupIdentity, detail string) { r.refused = append(r.refused, detail) }}
	if configure != nil {
		configure(&config)
	}
	if r.source, err = realtimeperiod.NewSource(r.buckets, config); err != nil {
		t.Fatal(err)
	}
	return r
}

// realtimeNoDataPlan is Plan 7 whole, as the worker's catalog compiles it: its realtime item, and no-data by host.
func realtimeNoDataPlan(t *testing.T) *strategy.CompiledPlan {
	t.Helper()
	return thresholdPlanReading(t, "7", &contract.NoDataConfigV1{Continuous: 1, Level: 2, AggDimension: []string{"host"}}, fatalAt, warningAt, 1,
		&contract.RealtimeItemV2{Item: itemOf(t, "7"), Metric: "cpu_usage"})
}

func (r *channelRig) hold() {
	r.t.Helper()
	held := heldPlan(r.t, "7", "cpu_usage")
	held.Compiled = realtimeNoDataPlan(r.t)
	revision, err := realtimeperiod.HeldRevision(held.Compiled)
	if err != nil {
		r.t.Fatal(err)
	}
	held.Revision = revision
	if err := r.buckets.Hold(group, []realtimeperiod.HeldPlan{held}, 1<<20, time.Time{}); err != nil {
		r.t.Fatal(err)
	}
}

// slot is the k-th period's Slot, its Plan frozen whole.
func (r *channelRig) slot(k int64) execution.FrozenExecutionContractRef {
	r.t.Helper()
	at := slotOf(k)
	if _, found := r.contracts[at]; !found {
		contractRef, frozen := realtimeSlotDetecting(r.t, at, map[string]bool{"7": true}, "7")
		frozen.DuePlans[0].CompiledPlan = realtimeNoDataPlan(r.t)
		digest, err := execution.DeriveDuePlanSetDigest(frozen.DuePlans, frozen.Requirements)
		if err != nil {
			r.t.Fatal(err)
		}
		contractRef.DuePlanSetDigest = digest
		r.contracts[at], r.plans[at] = contractRef, frozen
	}
	return r.contracts[at]
}

// periodRead is a period as its Slot read it: when, the hosts it judged and their values, and its query's completion.
type periodRead struct {
	at     int64
	values map[string]string
	query  execution.PhysicalQueryCompletion
	asked  []int64
}

// judge reads the k-th period from its earliest close on, again at each instant it is deferred to, and returns it as it
// was judged. asked is when each read of the query service for it was sent, after the period's start.
func (r *channelRig) judge(k int64) periodRead { return r.judgeFrom(k, startOf(k)+90) }

func (r *channelRig) judgeFrom(k, from int64) periodRead {
	r.t.Helper()
	r.now = from
	contractRef := r.slot(k)
	var asked []int64
	r.reader.during = func(context.Context) { asked = append(asked, r.now-startOf(k)) }
	for attempt := 0; attempt < 40; attempt++ {
		consumer := &recordingConsumer{}
		completion, err := r.source.Execute(context.Background(), normalRead(contractRef), consumer)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) {
			if next := deferred.ReadinessReadyAt().Unix(); next > r.now {
				r.now = next
				continue
			}
			r.t.Fatalf("period %d deferred to %d, not after %d", k, deferred.ReadinessReadyAt().Unix(), r.now)
		}
		if err != nil {
			r.t.Fatalf("period %d at %d: %v", k, r.now, err)
		}
		if err := completion.Validate(consumer.header, consumer.delivered(r.t)); err != nil {
			r.t.Fatalf("period %d: the completion is not one the worker takes: %v", k, err)
		}
		if len(completion.PhysicalQueries) != 1 {
			r.t.Fatalf("period %d: %d physical queries, want Plan 7's", k, len(completion.PhysicalQueries))
		}
		read := periodRead{at: r.now - startOf(k), values: map[string]string{}, query: completion.PhysicalQueries[0], asked: asked}
		for _, batch := range consumer.batches {
			for _, record := range batch.Dataset.Records() {
				read.values[string(record.Dimensions["host"])] = string(record.Values["value"])
			}
		}
		return read
	}
	r.t.Fatalf("period %d is still deferred at %d", k, r.now-startOf(k))
	return periodRead{}
}

// connected reads the topic caught up; behind, its partition read no further than latest; unread, not placed.
func (r *channelRig) connected() {
	r.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}
}

func (r *channelRig) behind(latest int64) {
	r.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(latest, 0))}
}

func (r *channelRig) unread() {
	r.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: {}}
}

var crossing = map[string]float64{"a": 95, "b": 40, "c": 40}

var crossingJudged = map[string]string{`"a"`: "95", `"b"`: "40", `"c"`: "40"}

// stagger is how long after its turn the fixture's group asks, the same for every period.
var stagger = realtimeperiod.ChannelReadStagger(group)

// J1, J4: a channel read whole asks nothing past the first period; then it falls behind for ten. The first period of
// the outage waits as long as a period may for its watermark and is read then; the ones after it are read as soon as
// the query service holds them, the group knowing by then that its reader is behind. Each is judged whole on what the
// query service holds, once, and the crossing among it is judged. The reader caught up, nothing is asked.
func TestAPeriodItsReaderIsBehindOnIsJudgedOnTheQueryService(t *testing.T) {
	r := newChannelRig(t, true, holding(crossing), nil)
	r.connected()
	for k := int64(0); k < 3; k++ {
		streamed(t, r.buckets, k, threeHosts, 10)
		r.judge(k)
	}
	if reads := r.reader.readsPastTheSeed(); reads != 0 {
		t.Fatalf("%d reads while the channel is whole, want none past the seed", reads)
	}
	for _, unread := range []bool{false, true} {
		first := int64(3)
		if unread {
			first = 14
		}
		for k := first; k < first+10; k++ {
			if r.behind(startOf(first) + 20); unread {
				r.unread()
			}
			read := r.judge(k)
			want := int64(100)
			if k == first {
				want = 150
			}
			if !reflect.DeepEqual(read.asked, []int64{want + stagger}) {
				t.Fatalf("period %d of the outage from %d (not placed: %t) asked at %v, want once at %d", k, first, unread, read.asked, want+stagger)
			}
			if !reflect.DeepEqual(read.values, crossingJudged) || read.query.Completeness != execution.CompletenessFull ||
				read.query.RouteFacts.AskAgain != "" || read.query.RouteFacts.NoDataWithheld != "" {
				t.Fatalf("period %d: %v %s %+v, want %v whole", k, read.values, read.query.Completeness, read.query.RouteFacts, crossingJudged)
			}
			// Asked again - its attempt retried - it is the period as it was judged, at once, and nothing is asked again.
			if again := r.judgeFrom(k, r.now); !reflect.DeepEqual(again.values, read.values) || len(again.asked) != 0 || again.at != read.at {
				t.Fatalf("period %d asked again at %d: %v at %d after reads at %v, want it as it was judged, without a wait", k, read.at,
					again.values, again.at, again.asked)
			}
		}
		r.connected()
		k := first + 10
		streamed(t, r.buckets, k, threeHosts, 10)
		if read := r.judge(k); len(read.asked) != 0 || len(read.values) != 3 {
			t.Fatalf("the reader caught up: asked at %v, %v, want the stream's own", read.asked, read.values)
		}
	}
}

// A reader steadily behind by less than a period may wait for its watermark is waited for, though a period before was
// read from the query service: the group goes back to its channel as soon as it can be read in time.
func TestAReaderLateButInTimeIsWaitedFor(t *testing.T) {
	r := newChannelRig(t, true, holding(crossing), nil)
	r.connected()
	streamed(t, r.buckets, 0, threeHosts, 10)
	r.judge(0)
	r.unread()
	if read := r.judge(1); len(read.asked) != 1 {
		t.Fatalf("fixture: the outage's period asked %v, want once", read.asked)
	}
	streamed(t, r.buckets, 2, threeHosts, 10)
	r.now = startOf(2) + 90
	contractRef := r.slot(2)
	for r.now < startOf(2)+150 {
		// Twenty seconds behind the clock, all along.
		r.behind(r.now - 20)
		consumer := &recordingConsumer{}
		_, err := r.source.Execute(context.Background(), normalRead(contractRef), consumer)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if errors.As(err, &deferred) {
			r.now = deferred.ReadinessReadyAt().Unix()
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		// Its watermark passes the period's end at 110, and it is asked every step.
		step := int64(realtimeperiod.DeferralStep / time.Second)
		if at, reads := r.now-startOf(2), r.reader.readsOf(startOf(2)); reads != 0 || at < 110 || at >= 110+step || len(consumer.batches) != 3 {
			t.Fatalf("judged at %d on %d series with %d reads, want within a step of 110 by its watermark, on the stream's three", at, len(consumer.batches), reads)
		}
		return
	}
	t.Fatal("not judged by the clock's limit")
}

// askedShort is why a period answered short is to be asked for again, and "" for one that was not.
func askedShort(short bool) execution.AskAgain {
	if short {
		return execution.AskAgainShort
	}
	return ""
}

// A reader that kept pace and then stands still, twenty seconds short of the period's end, is waited for until it could
// no longer be read by the clock's limit - which is the group's own: the groups of a topic that stands still do not all
// ask in the second the limit of a period is the same for.
func TestAReaderThatStandsStillIsNotWaitedForPastItsGroupsOwnLimit(t *testing.T) {
	if stagger == 0 {
		t.Fatal("fixture: the group asks at its turn, as every group would without a second of its own")
	}
	r := newChannelRig(t, true, holding(crossing), nil)
	r.connected()
	streamed(t, r.buckets, 0, threeHosts, 10)
	r.judge(0)
	r.unread()
	r.judge(1)
	// A period ends once all of it is thirty seconds past: read up to 70 it is twenty short.
	r.behind(startOf(2) + 70)
	read := r.judge(2)
	if first := 150 + stagger - 20; len(read.asked) != 1 || read.asked[0] <= first ||
		read.asked[0] > first+int64(realtimeperiod.DeferralStep/time.Second) {
		t.Fatalf("asked at %v, want once within a step past %d", read.asked, first)
	}
	if !reflect.DeepEqual(read.values, crossingJudged) {
		t.Fatalf("judged on %v, want %v", read.values, crossingJudged)
	}
}

// J1: what the stream carried before it broke is judged with what the query service holds, series by series: a series
// either alone holds, and one the stream carried whose crossing came after it broke.
func TestAPeriodCutShortIsJudgedOnBoth(t *testing.T) {
	for name, test := range map[string]struct{ stream, held map[string]float64 }{
		"a series only the stream carried":      {map[string]float64{"a": 95}, map[string]float64{"b": 40, "c": 40}},
		"a crossing after the stream broke off": {threeHosts, crossing},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChannelRig(t, true, holding(test.held), nil)
			r.connected()
			streamed(t, r.buckets, 0, threeHosts, 10)
			r.judge(0)
			streamed(t, r.buckets, 1, test.stream, 10)
			r.behind(startOf(1) + 20)
			if read := r.judge(1); !reflect.DeepEqual(read.values, crossingJudged) || read.query.Completeness != execution.CompletenessFull {
				t.Fatalf("%v %s, want %v whole", read.values, read.query.Completeness, crossingJudged)
			}
		})
	}
}

// J1: a stretch of the topic lost to retention, or a message of it that could not be decoded: its watermark passes, and
// the period it is within is read from the query service at start + 100.
func TestAPeriodPartOfWhichIsGoneIsJudgedOnTheQueryService(t *testing.T) {
	gapped := realtimeinput.CoverageGap{Partition: 0, From: time.Unix(startOf(1)+5, 0), To: time.Unix(startOf(1)+50, 0)}
	for trigger, progress := range map[string]realtimeinput.PartitionProgress{
		realtimeperiod.VMReadTriggerCoverageGap:  {MaxEventTimeMs: startOf(1) * 1000, CaughtUp: true, Ready: true, Gap: &gapped},
		realtimeperiod.VMReadTriggerDecodeFailed: {MaxEventTimeMs: startOf(1) * 1000, CaughtUp: true, Ready: true, DecodeGaps: []realtimeinput.CoverageGap{gapped}},
	} {
		t.Run(trigger, func(t *testing.T) {
			r := newChannelRig(t, true, holding(crossing), nil)
			r.connected()
			streamed(t, r.buckets, 0, threeHosts, 10)
			r.judge(0)
			r.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: progress}
			read := r.judge(1)
			if !reflect.DeepEqual(read.asked, []int64{100 + stagger}) || !reflect.DeepEqual(read.values, crossingJudged) ||
				read.query.Completeness != execution.CompletenessFull {
				t.Fatalf("asked at %v: %v %s, want once at %d and whole", read.asked, read.values, read.query.Completeness, 100+stagger)
			}
			if last := r.concluded[len(r.concluded)-1]; last != trigger+"/"+realtimeperiod.VMReadJudged {
				t.Fatalf("concluded %q, want by %s", last, trigger)
			}
		})
	}
}

// J1: a group this worker does not hold - its reader not open, or its cluster not one it is configured with, or no
// realtime input at all - is judged on the query service, by its frozen Plan alone. One whose reader may still open is
// waited for as long as a period may, then no longer than the query service needs; one that never will is not waited
// for. The rounds a worker finds overdue as it takes the group over are read at once.
func TestAPeriodOfAGroupNotHeldIsJudgedOnTheQueryService(t *testing.T) {
	for name, test := range map[string]struct {
		holdings      realtimeperiod.Holdings
		trigger       string
		first, second int64
	}{
		"its reader not open":        {&holdings{}, realtimeperiod.VMReadTriggerNotHeld, 150, 100},
		"its cluster not configured": {&holdings{refusal: realtimeperiod.RealtimeClusterUnconfiguredDetail}, realtimeperiod.VMReadTriggerUnconfigured, 100, 100},
		"no realtime input":          {realtimeperiod.InputUnconfigured{}, realtimeperiod.VMReadTriggerUnconfigured, 100, 100},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChannelRig(t, false, holding(crossing), func(config *realtimeperiod.SourceConfig) { config.Holdings = test.holdings })
			for k, want := range []int64{test.first, test.second, test.second} {
				read := r.judge(int64(k))
				if !reflect.DeepEqual(read.asked, []int64{want + stagger}) {
					t.Fatalf("period %d asked at %v, want once at %d", k, read.asked, want+stagger)
				}
				if !reflect.DeepEqual(read.values, crossingJudged) || read.query.Completeness != execution.CompletenessFull {
					t.Fatalf("period %d: %v %s, want %v whole", k, read.values, read.query.Completeness, crossingJudged)
				}
				// The first has nothing to tell how many series there are by: what it holds is judged, absence is not.
				if short := k == 0; read.query.RouteFacts.AskAgain != askedShort(short) ||
					(read.query.RouteFacts.NoDataWithheld == execution.NoDataWithheldRealtimeReadShort) != short {
					t.Fatalf("period %d: %+v, want only the first said to be short", k, read.query.RouteFacts)
				}
				result := realtimeperiod.VMReadJudged
				if k == 0 {
					result = realtimeperiod.VMReadShort
				}
				if last := r.concluded[len(r.concluded)-1]; last != test.trigger+"/"+result {
					t.Fatalf("period %d concluded %q, want %s by %s", k, last, result, test.trigger)
				}
			}
			overdue := newChannelRig(t, false, holding(crossing), func(config *realtimeperiod.SourceConfig) { config.Holdings = test.holdings })
			if read := overdue.judgeFrom(0, startOf(0)+400); !reflect.DeepEqual(read.asked, []int64{400}) || len(read.values) != 3 {
				t.Fatalf("an overdue period asked at %v: %v, want at once", read.asked, read.values)
			}
		})
	}
}

// A group whose Plan cannot be held at all is no channel's failure, and is read unavailable by that as before.
func TestAGroupWhoseHoldingWasRefusedForItsPlanIsNotRead(t *testing.T) {
	r := newChannelRig(t, false, holding(crossing), func(config *realtimeperiod.SourceConfig) {
		config.Holdings = &holdings{refusal: realtimeperiod.RealtimeHoldRefusedDetail}
	})
	read := r.judge(0)
	if len(read.asked) != 0 || read.query.Completeness != execution.CompletenessUnavailable ||
		!reflect.DeepEqual(r.refused, []string{realtimeperiod.RealtimeHoldRefusedDetail}) {
		t.Fatalf("asked %v, %s, refused %v, want unavailable by the refusal", read.asked, read.query.Completeness, r.refused)
	}
}

// J1: a series the stream carried only up to its cut, below its level, that the query service does not hold is not
// judged on half its period, nor counted as answered for: the period is short of it, is asked for again, and has the
// crossing that came after the cut. Once short answers are taken for what there is, it is judged on what there is.
func TestASeriesCutOffBelowItsLevelIsLeftForThePeriodAskedAgain(t *testing.T) {
	hosts := threeHosts
	var calls int
	r := newChannelRig(t, true, func(read int, start int64) (realtimeperiod.VMRead, error) { return holding(hosts)(read, start) }, func(config *realtimeperiod.SourceConfig) {
		config.ObserveUnsettled = func(group execution.QueryGroupIdentity, start int64, n int, samples []string) {
			calls++
			if group == "" || start != startOf(int64(calls)) || n != 1 || len(samples) != 1 || len(samples[0]) < 32 {
				t.Errorf("unexpected unsettled records %s %d %d %v", group, start, n, samples)
			}
			t.Logf("unsettled group=%s start=%d count=%d samples=%v", group, start, n, samples)
		}
	})
	r.connected()
	streamed(t, r.buckets, 0, threeHosts, 10)
	r.judge(0)
	hosts = map[string]float64{"b": 40, "c": 40}
	for k := int64(1); k <= 6; k++ {
		streamed(t, r.buckets, k, map[string]float64{"a": 40}, 10)
		r.behind(startOf(k) + 20)
		want, again := map[string]string{`"b"`: "40", `"c"`: "40"}, execution.AskAgainShort
		if k == 6 {
			want, again = map[string]string{`"a"`: "40", `"b"`: "40", `"c"`: "40"}, ""
		}
		if read := r.judge(k); !reflect.DeepEqual(read.values, want) || read.query.RouteFacts.AskAgain != again {
			t.Fatalf("period %d judged on %v, asked again %q; want %v and %q", k, read.values, read.query.RouteFacts.AskAgain, want, again)
		}
	}
	if calls != 5 {
		t.Fatalf("observed %d periods, want 5", calls)
	}
	hosts = crossing
	r.now, r.reader.during = startOf(3), nil
	missed := r.missedRead(&countingRoom{most: 1 << 20}, startOf(3)+60, 1)
	consumer := &recordingConsumer{}
	if _, err := r.source.Execute(execution.WithKeptRead(context.Background(), missed.Rounds[0].Read), execution.QueryExecutionRequest{
		Contract: r.slot(1), Operation: execution.OperationSupplement, AttemptNo: 1}, consumer); err != nil {
		t.Fatal(err)
	}
	if values := valuesOf(consumer); !reflect.DeepEqual(values, crossingJudged) {
		t.Fatalf("the first asked again is judged on %v, want %v", values, crossingJudged)
	}
	missed.Rounds[0].Release()
}

// J1: two Plans of one group, of two metrics of its table, their hosts the same: with the topic not read each is
// judged on all the query service holds of its metric, a host's point of one no repeat of its point of the other.
func TestAnOutageIsJudgedOnEveryMetricOfAGroup(t *testing.T) {
	group := newTwoMetrics(t)
	group.held = map[string]map[string]float64{"cpu_usage": {"a": 40, "b": 95}, "mem_usage": {"a": 91, "b": 41}}
	group.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: {}}
	for k := int64(0); k < 3; k++ {
		cpu, mem, _ := group.judge(k)
		if wantCPU, wantMem := (map[string]string{`"a"`: "40", `"b"`: "95"}), (map[string]string{`"a"`: "91", `"b"`: "41"}); !reflect.DeepEqual(cpu, wantCPU) || !reflect.DeepEqual(mem, wantMem) {
			t.Fatalf("period %d: cpu %v, mem %v, want %v and %v", k, cpu, mem, wantCPU, wantMem)
		}
	}
}

// J1: the stream cut off with half of a host's period read of both metrics, the query service holding one of them: the
// other is not whole for that, and is left for the period asked again.
func TestAMetricCutOffIsNotWholeByAnotherOfItsHost(t *testing.T) {
	group := newTwoMetrics(t)
	both := map[string]map[string]float64{"cpu_usage": {"a": 40}, "mem_usage": {"a": 41}}
	stream := func(k int64) {
		add(t, group.buckets, planOf("7"), valuesAt("cpu_usage", both["cpu_usage"], startOf(k), 10)...)
		add(t, group.buckets, planOf("8"), valuesAt("mem_usage", both["mem_usage"], startOf(k), 10)...)
	}
	group.held = both
	group.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart, 0))}
	stream(0)
	group.judge(0)
	group.held = map[string]map[string]float64{"cpu_usage": {"a": 40}}
	group.progress.partitions = map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(startOf(1)+20, 0))}
	stream(1)
	cpu, mem, query := group.judge(1)
	if want := (map[string]string{`"a"`: "40"}); !reflect.DeepEqual(cpu, want) || len(mem) != 0 || query.RouteFacts.AskAgain != execution.AskAgainShort {
		t.Fatalf("cpu %v, mem %v, asked again %q; want %v, mem left, and asked again for being short", cpu, mem, query.RouteFacts.AskAgain, want)
	}
}

// J3: a query service that holds one of the three series the group had. Its series are judged, and those missing are
// not said absent, the period to be asked again; that holds for five periods of the outage and no longer - from the
// sixth on its answer is taken for what there is, and absence is judged on it. The channel healthy again, the next
// outage has its five.
func TestAnAnswerHoldingFewerSeriesSaysNothingOfTheRestForFivePeriods(t *testing.T) {
	hosts := threeHosts
	r := newChannelRig(t, true, func(read int, start int64) (realtimeperiod.VMRead, error) { return holding(hosts)(read, start) }, nil)
	k := int64(0)
	for outage := 0; outage < 2; outage++ {
		hosts = threeHosts
		r.connected()
		for whole := 0; whole < 2; whole++ {
			streamed(t, r.buckets, k, threeHosts, 10)
			if read := r.judge(k); read.query.RouteFacts.NoDataWithheld != "" {
				t.Fatalf("outage %d: a whole period withholds %q", outage, read.query.RouteFacts.NoDataWithheld)
			}
			k++
		}
		hosts = map[string]float64{"a": 95}
		r.unread()
		for period := 1; period <= 8; period++ {
			// A query service that keeps losing series is no longer given: two at first, then one, and none.
			if period == 3 {
				hosts = map[string]float64{}
			}
			read := r.judge(k)
			short := period <= 5
			if len(read.values) != len(hosts) || read.query.Completeness != execution.CompletenessFull ||
				read.query.RouteFacts.AskAgain != askedShort(short) || (read.query.RouteFacts.NoDataWithheld == execution.NoDataWithheldRealtimeReadShort) != short {
				t.Fatalf("outage %d, period %d: %v %s %+v, want its series judged and short: %t", outage, period, read.values,
					read.query.Completeness, read.query.RouteFacts, short)
			}
			k++
		}
	}
}

// J2: a read that got no answer. With nothing of the stream the period is unavailable for a reason a later read may not
// meet; with some of it, that is judged as far as it goes and the period is asked for again. An answer that would be
// the same again is not asked for.
func TestAPeriodTheQueryServiceDidNotAnswerForIsAskedAgain(t *testing.T) {
	refused := errors.New("fixture: not answered")
	for failure, again := range map[string]bool{
		realtimeperiod.VMReadFailurePermit: true, realtimeperiod.VMReadFailureTimeout: true, realtimeperiod.VMReadFailureUnavailable: true,
		realtimeperiod.VMReadFailurePartial: true, realtimeperiod.VMReadFailureRejected: false, realtimeperiod.VMReadFailureStatus: false,
		realtimeperiod.VMReadFailureLimit: false, realtimeperiod.VMReadFailureRetained: true, realtimeperiod.VMReadFailureMalformed: false,
		realtimeperiod.VMReadFailureInvalid: false,
	} {
		t.Run(failure, func(t *testing.T) {
			answer := func(int, int64) (realtimeperiod.VMRead, error) {
				return realtimeperiod.VMRead{Failure: failure}, refused
			}
			configure := func(config *realtimeperiod.SourceConfig) {
				config.Holdings = &holdings{}
				if failure == realtimeperiod.VMReadFailurePermit {
					config.Permits = anyPermits{err: refused}
				}
			}
			unheld := newChannelRig(t, false, answer, configure).judge(0)
			attempts := unheld.query.RouteFacts.Attempts
			if unheld.query.Completeness != execution.CompletenessUnavailable || len(attempts) != 1 || execution.TransientAttempt(attempts[0]) != again {
				t.Fatalf("not held: %s %+v, want unavailable, a later read to answer: %t", unheld.query.Completeness, attempts, again)
			}
			if kind := execution.RouteDetailKind(attempts[0].Detail); kind != "" {
				t.Fatalf("detail %q is of the backend kind %q, want none: the polled queries' cooldown is not its to take", attempts[0].Detail, kind)
			}
			r := newChannelRig(t, true, answer, configure)
			streamed(t, r.buckets, 0, map[string]float64{"a": 95, "b": 40}, 10)
			r.behind(startOf(0) + 20)
			cut := r.judge(0)
			// What crossed before the cut is judged. What had not is judged with the rest of its period where that is asked
			// for again, and on what there is where it is not.
			want, values := execution.AskAgain(""), map[string]string{`"a"`: "95", `"b"`: "40"}
			if again {
				want, values = execution.AskAgainUnanswered, map[string]string{`"a"`: "95"}
			}
			if !reflect.DeepEqual(cut.values, values) || cut.query.Completeness != execution.CompletenessPartial || cut.query.RouteFacts.AskAgain != want {
				t.Fatalf("held: %v %s, asked again: %q, want the stream's %v PARTIAL, asked again: %q", cut.values, cut.query.Completeness,
					cut.query.RouteFacts.AskAgain, values, want)
			}
		})
	}
}

// J2: the groups of one cluster ask over fifteen seconds, each always at its own: the busiest second of two thousand
// takes no more than twice its share, and the last of them has a read's ten seconds before its Slot's queries are due -
// five before the Slot is, three minutes after its period began.
func TestTheGroupsOfAChannelDoNotAllAskAtOnce(t *testing.T) {
	const groups, seconds = 2000, 15
	busiest, last := map[int64]int{}, int64(0)
	for index := 0; index < groups; index++ {
		identity := execution.QueryGroupIdentity(fmt.Sprintf("query-group-%d", index))
		at := realtimeperiod.ChannelReadStagger(identity)
		if at < 0 || at >= seconds || at != realtimeperiod.ChannelReadStagger(identity) {
			t.Fatalf("%s asks %d s after its turn, want one second of the %d, always the same", identity, at, seconds)
		}
		last = max(last, at)
		if busiest[at]++; busiest[at] > 2*groups/seconds {
			t.Fatalf("second %d takes %d of %d groups, want at most %d", at, busiest[at], groups, 2*groups/seconds)
		}
	}
	if ends := 150 + last + 10; ends > 180-5 {
		t.Fatalf("the last group's read ends %d s after its period began, want by %d", ends, 180-5)
	}
}

// permitsAs is the worker's query permits as asked for by the group named.
type permitsAs struct {
	flightPermits
	group execution.QueryGroupIdentity
}

func (permits permitsAs) AcquireQueryPermit(ctx context.Context, slot execution.SlotIdentity, operation execution.Operation,
	deadline time.Time) (access.QueryPermit, error) {
	slot.QueryGroup = permits.group
	return permits.flightPermits.AcquireQueryPermit(ctx, slot, operation, deadline)
}

// J1, J2: two hundred groups of a cluster that is down come to ask in one second, of a worker with eight query permits,
// two queries waiting for one and the query service not answering yet. No more than the eight are sent at once. The
// ones there was room for are judged on their answer; each of the others says its period is to be asked again, and is
// given all of it then: none is left out.
func TestAClusterDownForEveryGroupAtOnceLosesNoneOfThem(t *testing.T) {
	const groups, permits, waiting = 200, 8, 2
	flights := newFlights(t, func() time.Time { return time.Unix(startOf(0)+150+stagger, 0) }, permits)
	answering := make(chan struct{})
	var sent, most, decided atomic.Int64
	rigs, reads := make([]*channelRig, groups), make([]periodRead, groups)
	for index := range rigs {
		r := newChannelRig(t, true, holding(crossing), func(config *realtimeperiod.SourceConfig) {
			config.Permits = permitsAs{flightPermits{flights}, execution.QueryGroupIdentity(fmt.Sprintf("query-group-%d", index))}
		})
		r.reader.during = func(context.Context) {
			now := sent.Add(1)
			defer sent.Add(-1)
			for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
			}
			<-answering
		}
		streamed(t, r.buckets, 0, map[string]float64{"b": 40}, 10)
		r.behind(startOf(0) + 20)
		r.slot(0)
		r.now, rigs[index] = startOf(0)+150+stagger, r
	}
	failed := make([]error, groups)
	var asking sync.WaitGroup
	for index, r := range rigs {
		asking.Add(1)
		go func() {
			defer asking.Done()
			defer decided.Add(1)
			consumer := &recordingConsumer{}
			completion, err := r.source.Execute(context.Background(), normalRead(r.contracts[slotOf(0)]), consumer)
			if failed[index] = err; err == nil && len(completion.PhysicalQueries) == 1 {
				reads[index] = periodRead{values: valuesOf(consumer), query: completion.PhysicalQueries[0]}
			}
		}()
	}
	testwait.Until(t, "every group there is no room for is judged", func() bool { return decided.Load() == groups-permits-waiting })
	close(answering)
	asking.Wait()
	if most.Load() != permits {
		t.Fatalf("%d queries sent at once, want the %d permits", most.Load(), permits)
	}
	whole := 0
	for index, r := range rigs {
		read := reads[index]
		if failed[index] != nil {
			t.Fatalf("group %d: %v", index, failed[index])
		}
		if reflect.DeepEqual(read.values, crossingJudged) && read.query.Completeness == execution.CompletenessFull {
			whole++
			continue
		}
		if len(read.values) != 0 || read.query.Completeness != execution.CompletenessPartial ||
			read.query.RouteFacts.AskAgain != execution.AskAgainUnanswered {
			t.Fatalf("group %d: %v %s %+v, want its stream's b, cut off below its level, left for the period asked again", index, read.values,
				read.query.Completeness, read.query.RouteFacts)
		}
		r.now, r.reader.during = startOf(2), nil
		missed := r.missedRead(&countingRoom{most: 1 << 20}, startOf(2)+60, 0)
		if len(missed.Rounds) != 1 || missed.Rounds[0].Read == nil {
			t.Fatalf("group %d asked again: %+v, want its period read", index, missed)
		}
		consumer := &recordingConsumer{}
		if _, err := r.source.Execute(execution.WithKeptRead(context.Background(), missed.Rounds[0].Read), execution.QueryExecutionRequest{
			Contract: r.slot(0), Operation: execution.OperationSupplement, AttemptNo: 1}, consumer); err != nil {
			t.Fatal(err)
		}
		if values := valuesOf(consumer); !reflect.DeepEqual(values, crossingJudged) {
			t.Fatalf("group %d made up: %v, want %v", index, values, crossingJudged)
		}
		missed.Rounds[0].Release()
	}
	if whole != permits+waiting {
		t.Fatalf("%d groups judged on the query service's answer, want the %d there was room for", whole, permits+waiting)
	}
}

// missedRead is a round's ask for its missed ones, the k-th periods given, with the time and room to read them all.
func (r *channelRig) missedRead(room execution.MissedReadRoom, until int64, periods ...int64) execution.MissedRead {
	r.t.Helper()
	request := execution.MissedReadRequest{Contract: r.slot(periods[len(periods)-1] + 1), AttemptNo: 1, Until: time.Unix(until, 0),
		RoundTime: time.Second, Room: room}
	for _, k := range periods {
		request.Rounds = append(request.Rounds, r.slot(k))
	}
	return r.source.ReadMissedRounds(context.Background(), request)
}

// countingRoom is the room of missed reads: how much of it is held, and how much there is.
type countingRoom struct{ held, most uint64 }

func (room *countingRoom) Take(bytes uint64) bool {
	if room.held+bytes > room.most {
		return false
	}
	room.held += bytes
	return true
}

func (room *countingRoom) Give(bytes uint64) { room.held -= bytes }

// J2: the periods a round missed are read again, each by its own round's Plans, and a supplement of the round delivers
// what they hold as the round's own read would have - the crossing among it. What was read is held in the room its
// round has, and given back with it.
func TestAMissedPeriodIsReadAgainAndDelivered(t *testing.T) {
	r := newChannelRig(t, false, holding(crossing), nil)
	r.now = startOf(6)
	room := &countingRoom{most: 1 << 20}
	r.reader.during = nil
	missed := r.missedRead(room, startOf(6)+60, 1, 2, 3)
	if missed.Queries != 3 || missed.Failure != "" || len(missed.Rounds) != 3 {
		t.Fatalf("%+v, want one query a period", missed)
	}
	for index, k := range []int64{1, 2, 3} {
		round := missed.Rounds[index]
		if round.Read == nil || round.Outcome != "" || r.reader.readsOf(startOf(k)) != 1 {
			t.Fatalf("period %d: %+v read %d times, want read once", k, round, r.reader.readsOf(startOf(k)))
		}
		consumer := &recordingConsumer{}
		request := execution.QueryExecutionRequest{Contract: r.slot(k), Operation: execution.OperationSupplement, AttemptNo: 1}
		completion, err := r.source.Execute(execution.WithKeptRead(context.Background(), round.Read), request, consumer)
		if err != nil {
			t.Fatalf("supplement of period %d: %v", k, err)
		}
		values := map[string]string{}
		for _, batch := range consumer.batches {
			for _, record := range batch.Dataset.Records() {
				if record.SourceTime != startOf(k) {
					t.Fatalf("a record of period %d is at %d, want the period's start", k, record.SourceTime-startOf(k))
				}
				values[string(record.Dimensions["host"])] = string(record.Values["value"])
			}
		}
		if !reflect.DeepEqual(values, crossingJudged) || len(completion.PhysicalQueries) != 1 ||
			completion.PhysicalQueries[0].Completeness != execution.CompletenessFull {
			t.Fatalf("supplement of period %d: %v %+v, want %v whole", k, values, completion.PhysicalQueries, crossingJudged)
		}
		round.Release()
	}
	if room.held != 0 {
		t.Fatalf("%d bytes of the room still held", room.held)
	}
	// Without a kept read there is nothing to judge a supplement on.
	if _, err := r.source.Execute(context.Background(), execution.QueryExecutionRequest{Contract: r.slot(1),
		Operation: execution.OperationSupplement, AttemptNo: 1}, &recordingConsumer{}); err == nil {
		t.Fatal("a supplement without its read was judged")
	}
}

// J2: a missed period that cannot be read again is given up by name, the oldest first where it is the time that ends,
// and holds nothing of the room.
func TestAMissedPeriodThatCannotBeReadIsGivenUpByName(t *testing.T) {
	outcomes := func(missed execution.MissedRead) []execution.ReaskOutcome {
		var got []execution.ReaskOutcome
		for _, round := range missed.Rounds {
			if (round.Read == nil) == (round.Outcome == "") {
				t.Fatalf("%+v, want either a read or why there is none", round)
			}
			if err := round.Outcome.Validate(); round.Outcome != "" && err != nil {
				t.Fatal(err)
			}
			got = append(got, round.Outcome)
		}
		return got
	}
	refused := errors.New("fixture: not answered")
	for name, test := range map[string]struct {
		answer    func(int, int64) (realtimeperiod.VMRead, error)
		configure func(*realtimeperiod.SourceConfig)
		room      uint64
		until     int64
		want      []execution.ReaskOutcome
	}{
		"not answered": {func(int, int64) (realtimeperiod.VMRead, error) {
			return realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailureTimeout}, refused
		}, nil, 1 << 20, 60, []execution.ReaskOutcome{execution.ReaskAskFailed, execution.ReaskAskFailed}},
		"answered in part": {func(int, int64) (realtimeperiod.VMRead, error) {
			return realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailurePartial}, refused
		}, nil, 1 << 20, 60, []execution.ReaskOutcome{execution.ReaskPartial, execution.ReaskPartial}},
		"no room": {func(int, int64) (realtimeperiod.VMRead, error) {
			return realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailureRetained}, refused
		}, nil, 1 << 20, 60, []execution.ReaskOutcome{execution.ReaskNoRoom, execution.ReaskNoRoom}},
		"a salt switchover": {func(int, int64) (realtimeperiod.VMRead, error) { return realtimeperiod.VMRead{Switchover: true}, nil },
			nil, 1 << 20, 60, []execution.ReaskOutcome{execution.ReaskSaltSwitchover, execution.ReaskSaltSwitchover}},
		"no permit": {holding(crossing), func(config *realtimeperiod.SourceConfig) {
			config.Access.MissedReadPermit = func(context.Context, time.Time) (func(), error) { return nil, refused }
		}, 1 << 20, 60, []execution.ReaskOutcome{execution.ReaskBusy, execution.ReaskBusy}},
		// Two seconds and a half: one round's judging, and the second a read is to come back in.
		"time for one": {holding(crossing), nil, 1 << 20, 3, []execution.ReaskOutcome{execution.ReaskNoTime, ""}},
		"no time":      {holding(crossing), nil, 1 << 20, 2, []execution.ReaskOutcome{execution.ReaskNoTime, execution.ReaskNoTime}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newChannelRig(t, false, test.answer, test.configure)
			r.now = startOf(6)
			room := &countingRoom{most: test.room}
			if got := outcomes(r.missedRead(room, startOf(6)+test.until, 1, 2)); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("outcomes %q, want %q", got, test.want)
			}
			if test.want[1] != "" && room.held != 0 {
				t.Fatalf("%d bytes of the room held for rounds given up", room.held)
			}
		})
	}
}
