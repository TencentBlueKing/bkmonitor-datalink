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
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// What a REAL_TIME item is owed while its topic is not read (016 B17), on the production wiring:
//
//	O1 each period is judged, once, and each crossing alerts under one event id;
//	O2 what the topic still held of those periods, read once it is back, is judged by nobody again;
//	O3 a period read from the topic asks the query service nothing.

// vmReadsWhole is vmReads over every trigger but a take-over's seed read.
func (full *realtimeSwitchFull) vmReadsWhole() map[string]int {
	reads := map[string]int{}
	for _, trigger := range realtimeperiod.VMReadTriggers() {
		if count := full.vmReads(trigger); count > 0 && trigger != realtimeperiod.VMReadTriggerTakeOver {
			reads[trigger] = count
		}
	}
	return reads
}

// noted is the reasons the current publication notes the strategy for.
func (full *realtimeSwitchFull) noted() []string {
	full.t.Helper()
	repository, err := controlplane.NewRedisCatalogRepository(full.redis, productionPhaseTwoPrefix(full.cfg.Redis.StatePrefix, "catalog"), time.Hour)
	if err != nil {
		full.t.Fatal(err)
	}
	audit, err := repository.LoadLatestAudit(context.Background())
	if err != nil {
		full.t.Fatal(err)
	}
	var reasons []string
	for _, disposition := range audit.Dispositions {
		if disposition.SourceID == switchStrategy && disposition.Disposition == controlplane.DispositionConfigNoted {
			reasons = append(reasons, disposition.Reason)
		}
	}
	return reasons
}

// judgedOnce fails unless each Slot from first up to before until completed once, its period judged, and wrote one
// event id for host's crossing.
func (full *realtimeSwitchFull) judgedOnce(group execution.QueryGroupIdentity, first, until int64) {
	full.t.Helper()
	completed := map[int64]int{}
	full.linesMu.Lock()
	for _, line := range full.lines {
		if line.Stage == observability.StageSlotCompleted && line.Trace.QueryGroupKey == string(group) &&
			line.Result != observability.ResultRetrying {
			completed[line.Trace.EvaluationTime]++
		}
	}
	full.linesMu.Unlock()
	for slot := first; slot < until; slot += 60 {
		if ids := full.eventIDsAt(slot); completed[slot] != 1 || len(ids) != 1 {
			full.diagnose()
			full.t.Fatalf("the Slot at %d completed %d times and alerted under %v, want once and under one id", slot, completed[slot], ids)
		}
	}
	if unjudged := full.unjudged(group, first, until); len(unjudged) != 0 {
		full.diagnose()
		full.t.Fatalf("Slots %v left their periods unjudged, want none", unjudged)
	}
}

// eventsWritten is how many events were written for the Slots from first up to before until.
func (full *realtimeSwitchFull) eventsWritten(first, until int64) int {
	written := 0
	for slot := first; slot < until; slot += 60 {
		written += len(full.eventsAt(slot))
	}
	return written
}

// linesOf is the Worker's lines of a stage.
func (full *realtimeSwitchFull) linesOf(stage observability.Stage) []observability.Observation {
	full.linesMu.Lock()
	defer full.linesMu.Unlock()
	return slices.DeleteFunc(slices.Clone(full.lines), func(line observability.Observation) bool { return line.Stage != stage })
}

// pointsOf is how many points came in to each of outcomes.
func (full *realtimeSwitchFull) pointsOf(outcomes ...realtimeperiod.AddResult) int {
	total := 0
	for _, outcome := range outcomes {
		if !slices.Contains(realtimeruntime.PointOutcomes(), string(outcome)) {
			full.t.Fatalf("%q is no outcome of a point", outcome)
		}
		total += int(counterValue(full.t, full.metrics, "alarmd_realtime_points_total", map[string]string{"outcome": string(outcome)}))
	}
	return total
}

// A topic not read for less than a minute is waited for and nothing is asked of the query service; not read for ten
// minutes, each of its periods is judged on the query service, and the ten minutes of messages read once it is back
// alert nobody again; read again from where its messages were gone, the period the gap is in is judged on the query
// service and the next is not.
func TestAnOutageOfARealtimeTopicIsJudgedThrough(t *testing.T) {
	for name, outage := range map[string]struct {
		periods int64
		expired bool
	}{"less than a minute": {}, "ten minutes": {periods: 10}, "until its messages were gone": {periods: 3, expired: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			full := openRealtimeSwitchFull(t, false)
			full.warmPolled(full.onlyGroup())
			full.polled.Store(float64(90))
			group, boundary := full.toRealtime()
			full.realtimeSlot(group, boundary, 90)
			full.realtimeSlot(group, boundary+60, 90)
			reader := full.reader.Load()
			reader.fallBehind()
			first := boundary + 120
			next := first
			for ; next < first+60*outage.periods; next += 60 {
				latest := int64(unreadNext)
				if next == first {
					latest = unreadPeriod
				}
				full.runUnread(group, next, latest)
			}
			if reads := full.vmReadsWhole(); outage.periods > 0 && reads[realtimeperiod.VMReadTriggerClosedByClock] != int(outage.periods) || len(reads) > 1 {
				full.diagnose()
				t.Fatalf("the query service was read for %v, want each of the %d periods once, closed by the clock", reads, outage.periods)
			}
			full.judgedOnce(group, boundary+60, next)
			written := full.eventsWritten(boundary, next)
			want := map[string]int{}
			if outage.periods > 0 {
				want[realtimeperiod.VMReadTriggerClosedByClock] = int(outage.periods)
			}
			if outage.expired {
				// Placed again past what the topic no longer holds, up to within the period under way.
				reader.point(90, (next-10)*1000)
				reader.catchUp(&realtimeinput.CoverageGap{Partition: 0, From: time.Unix(first-90, 0), To: time.Unix(next-15, 0)})
				full.runUnread(group, next, unreadPeriod)
				want[realtimeperiod.VMReadTriggerCoverageGap] = 1
				next += 60
			} else {
				skipped := full.pointsOf(realtimeperiod.AddLateAfterClose, realtimeperiod.AddReplaySkipped)
				for slot := first; slot < next; slot += 60 {
					reader.point(90, (slot-30)*1000)
				}
				if got := full.pointsOf(realtimeperiod.AddLateAfterClose, realtimeperiod.AddReplaySkipped) - skipped; got != int(outage.periods) {
					t.Fatalf("%d of the %d points read late came in to a period judged already, want each", got, outage.periods)
				}
				if outage.periods == 0 {
					// The Slot is begun and waits before the topic is read again.
					full.clock.Store(next + 45)
					full.slot()
					if full.completed(group, next) {
						t.Fatalf("the Slot at %d completed 45 s past its period with the topic not read, want it waiting", next)
					}
				}
				reader.catchUp(nil)
			}
			full.realtimeSlot(group, next, 90)
			full.realtimeSlot(group, next+60, 90)
			full.judgedOnce(group, boundary+60, next+120)
			if again := full.eventsWritten(boundary, first+60*outage.periods); again != written {
				t.Fatalf("%d events of the periods judged before the topic was read again, %d after, want none more", written, again)
			}
			if reads := full.vmReadsWhole(); !maps.Equal(reads, want) {
				full.diagnose()
				t.Fatalf("the query service was read for %v, want %v", reads, want)
			}
			unread, again := full.linesOf(observability.StageRealtimeChannelUnread), full.linesOf(observability.StageRealtimeChannelReadAgain)
			if long := outage.periods == 10; long && (len(unread) != 1 || len(again) != 1 || unread[0].Realtime == nil ||
				unread[0].Realtime.Cluster != switchCluster) || !long && len(unread)+len(again) != 0 {
				t.Fatalf("the cluster's lines %+v, %+v, want one of each naming it past ten minutes alone", unread, again)
			}
		})
	}
}

// A topic whose reader does not open has each period of its item judged on the query service, and in process once it
// does.
func TestARealtimeItemWhoseReaderDoesNotOpenIsJudgedThrough(t *testing.T) {
	down := &atomic.Bool{}
	down.Store(true)
	full := openRealtimeSwitchFullOver(t, false, switchStrategyDocument(t), realtimeSwitchSeries{hosts: []string{switchHost},
		external: func(external *phaseTwoProductionExternalDependencies) {
			open := external.OpenRealtimeReader
			external.OpenRealtimeReader = func(cluster, topic string, now func() time.Time, decode realtimeinput.Decoder,
				handle func(realtimeinput.Message)) (realtimeruntime.TopicReader, error) {
				if down.Load() {
					return nil, errors.New("the brokers do not answer")
				}
				return open(cluster, topic, now, decode, handle)
			}
		}})
	full.warmPolled(full.onlyGroup())
	full.polled.Store(float64(90))
	group, boundary := full.toRealtime()
	next := boundary
	for ; next < boundary+240; next += 60 {
		latest := int64(unreadNext)
		if next == boundary {
			latest = unreadPeriod
		}
		full.runUnread(group, next, latest)
	}
	full.judgedOnce(group, boundary+60, next)
	// The group is held, its reader waited for: its periods close by the clock.
	if reads := full.vmReadsWhole(); !maps.Equal(reads, map[string]int{realtimeperiod.VMReadTriggerClosedByClock: 4}) {
		full.diagnose()
		t.Fatalf("the query service was read for %v, want each of the 4 periods once for its closing by the clock", reads)
	}
	down.Store(false)
	full.await("the reader opens", func() bool { full.slot(); return full.reader.Load() != nil })
	// The period it opened within may have begun before it was read from.
	full.runUnread(group, next, unreadPeriod)
	full.realtimeSlot(group, next+60, 90)
	read := full.vmReadsWhole()
	full.realtimeSlot(group, next+120, 90)
	full.judgedOnce(group, boundary+60, next+180)
	if reads := full.vmReadsWhole(); !maps.Equal(reads, read) {
		t.Fatalf("the query service was read for %v once the topic was, want no more than %v", reads, read)
	}
}

// A Worker started again without the item's Kafka cluster in its configuration judges the periods it has the item for
// on the query service, and goes on so while the Leader's rounds pass: the Leader leaves the item as it is. Configured
// with it again, it reads the topic.
func TestARealtimeItemOnAClusterItsWorkerLostIsJudgedThrough(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	full.warmPolled(full.onlyGroup())
	full.polled.Store(float64(90))
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	id, clusters := full.worker.dependencies.Config.PhaseTwo.Worker.ID, full.cfg.PhaseTwo.RealtimeInput.Clusters
	startAgainWith := func(has, lacks string) {
		full.kill()
		full.lapseIdentity(ownership.WorkerSessionIdentity(id), "session")
		clusters[has] = clusters[lacks]
		delete(clusters, lacks)
		full.openWorker(id)
		full.await("the Worker takes its Query Group back", func() bool {
			full.lapse(group)
			if err := full.worker.refreshAndReconcile(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			full.worker.mu.RLock()
			defer full.worker.mu.RUnlock()
			return full.worker.runners[group] != nil
		})
	}
	startAgainWith("kafka-other", switchCluster)
	full.runUnread(group, boundary+60, unreadPeriod)
	full.runUnread(group, boundary+120, unreadNext)
	full.judgedOnce(group, boundary+60, boundary+180)
	if reads := full.vmReadsWhole(); !maps.Equal(reads, map[string]int{realtimeperiod.VMReadTriggerUnconfigured: 2}) {
		full.diagnose()
		t.Fatalf("the query service was read for %v, want each of the 2 periods for a cluster not configured", reads)
	}
	for range 3 {
		full.rounds()
	}
	if noted := full.noted(); len(noted) != 0 || full.onlyGroup() != group {
		full.diagnose()
		t.Fatalf("the Leader noted the item %v on Query Group %s, want it left as it was on %s", noted, full.onlyGroup(), group)
	}
	full.runUnread(group, boundary+180, unreadNext)
	startAgainWith(switchCluster, "kafka-other")
	// The period it opened its reader within may have begun before it was read from.
	full.runUnread(group, boundary+240, unreadPeriod)
	full.realtimeSlot(group, boundary+300, 90)
	read := full.vmReadsWhole()
	full.realtimeSlot(group, boundary+360, 90)
	full.judgedOnce(group, boundary+60, boundary+420)
	if reads := full.vmReadsWhole(); !maps.Equal(reads, read) {
		t.Fatalf("the query service was read for %v once the cluster was configured again, want no more than %v", reads, read)
	}
}

// Periods on end the query service did not answer for - the topic and it away together - are each made up in the first
// it answers for, their crossings alerting then, once. While it does not answer, no more than the period's own read is
// sent for it: none of the periods missed before is asked for in vain, and given up.
func TestThePeriodsOfAnOutageTheQueryServiceDidNotAnswerForAreMadeUp(t *testing.T) {
	const missedPeriods = 3
	full := openRealtimeSwitchFull(t, false)
	full.warmPolled(full.onlyGroup())
	full.polled.Store(float64(90))
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	full.realtimeSlot(group, boundary+60, 90)
	full.reader.Load().fallBehind()
	missed := boundary + 120
	answered := missed + 60*missedPeriods
	full.failing.Store(true)
	for slot, latest := missed, int64(unreadPeriod); slot < answered; slot, latest = slot+60, unreadNext {
		full.runUnread(group, slot, latest)
		if ids := full.eventIDsAt(slot); len(ids) != 0 {
			t.Fatalf("the Slot at %d alerted under %v with nothing read for it, want none", slot, ids)
		}
	}
	full.failing.Store(false)
	full.runUnread(group, answered, unreadNext)
	for slot := missed; slot <= answered; slot += 60 {
		if ids := full.eventIDsAt(slot); len(ids) != 1 {
			full.diagnose()
			t.Fatalf("the Slot at %d alerted under %v, want one id", slot, ids)
		}
	}
	for _, outcome := range execution.ReaskOutcomes {
		want := 0.0
		if outcome == execution.ReaskReasked {
			want = missedPeriods
		}
		if got := counterValue(t, full.metrics, "alarmd_missed_rounds_total", map[string]string{"outcome": string(outcome)}); got != want {
			full.diagnose()
			t.Fatalf("%v periods %s, want %v: each asked for again once, as the query service answers", got, outcome, want)
		}
	}
}

// With the topic not read and the query service answering for one of two hosts, the other is said neither to be gone
// nor to have recovered, and alerts for the period once it is answered for.
func TestAHostTheQueryServiceIsLateWithInAnOutageIsNotTakenForGone(t *testing.T) {
	var document map[string]any
	if err := json.Unmarshal(switchStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	document["items"].([]any)[0].(map[string]any)["no_data_config"] = map[string]any{"is_enabled": true, "continuous": 1, "level": 2,
		"agg_dimension": []any{"host"}}
	detecting, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	hosts := []string{realtimeHostA, realtimeHostB}
	full := openRealtimeSwitchFullOver(t, false, detecting, realtimeSwitchSeries{hosts: hosts})
	full.warmPolled(full.onlyGroup())
	full.polled.Store(float64(90))
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 90)
	full.realtimeSlot(group, boundary+60, 90)
	full.alertsPerHost(boundary+60, hosts)
	full.reader.Load().fallBehind()
	short := boundary + 120
	full.reportOnly(realtimeHostA)
	full.runUnread(group, short, unreadPeriod)
	full.alertsPerHost(short, []string{realtimeHostA})
	full.reportOnly(hosts...)
	full.runUnread(group, short+60, unreadNext)
	full.await("the host answered for late alerts for the period", func() bool { full.slot(); return len(full.eventIDsAt(short)) == 2 })
	full.alertsPerHost(short, hosts)
	full.alertsPerHost(short+60, hosts)
	full.sink.mu.Lock()
	defer full.sink.mu.Unlock()
	for _, event := range full.sink.events {
		if event.EvaluationTime >= boundary && (event.EventKind != contract.TriggerEventAbnormal || len(event.RecordRef.Dimensions) != 1) {
			t.Fatalf("an event %s at %d of %v, want the two hosts' crossings alone", event.EventKind, event.EvaluationTime, event.RecordRef.Dimensions)
		}
	}
}

// Two items of one table, of two metrics, the second detecting no-data, their host alerting under both: with the topic
// not read each goes on alerting, once a period, for the query service answers for both. Neither is said to have no
// data, and neither alert is ended - a host's point of one metric is no repeat of its point of the other. Each is
// judged on its own metric's value, 90 of the first and 91 of the second.
func TestAnOutageIsJudgedThroughForEachMetricOfATable(t *testing.T) {
	const second = "102"
	var document map[string]any
	if err := json.Unmarshal(realtimeSharedStrategy(t, 102), &document); err != nil {
		t.Fatal(err)
	}
	item := document["items"].([]any)[0].(map[string]any)
	item["query_configs"].([]any)[0].(map[string]any)["metric_field"] = switchSecondMetric
	item["no_data_config"] = map[string]any{"is_enabled": true, "continuous": 1, "level": 1, "agg_dimension": []any{"host"}}
	detecting, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	full := openRealtimeSwitchFullOver(t, true, realtimeSharedStrategy(t, 101), realtimeSwitchSeries{hosts: []string{switchHost},
		metrics: []string{"usage", switchSecondMetric}, configure: func(full *realtimeSwitchFull, _ *config.Config) {
			if err := full.redis.Set(context.Background(), "alarm-config.strategy_"+second, detecting, 0).Err(); err != nil {
				t.Fatal(err)
			}
			publishStrategyIDs(t, context.Background(), full.redis, []int64{101, 102})
			full.channelOf(stayingItem+","+leavingItem, 1700000000)
		}})
	full.polled.Store(float64(90))
	group, slot := full.readInProcess()
	// alertsOf is the ids of the alerts of each strategy for the Slot at at, on the value it has of values; anything else
	// written for it fails.
	alertsOf := func(at int64, values map[string]string) map[string]map[string]bool {
		full.sink.mu.Lock()
		defer full.sink.mu.Unlock()
		alerts := map[string]map[string]bool{}
		for _, event := range full.sink.events {
			if event.EvaluationTime != at {
				continue
			}
			strategy := event.PlanRef.StrategyID
			if event.EventKind != contract.TriggerEventAbnormal || len(event.RecordRef.Dimensions) != 1 {
				t.Errorf("strategy %s wrote %s of %v for the Slot at %d, want its host's crossing alone", strategy, event.EventKind,
					event.RecordRef.Dimensions, at)
			}
			if value := string(event.Observed.Values["value"]); value != values[strategy] {
				t.Errorf("strategy %s alerted on %q for the Slot at %d, want %q", strategy, value, at, values[strategy])
			}
			if alerts[strategy] == nil {
				alerts[strategy] = map[string]bool{}
			}
			alerts[strategy][event.EventID] = true
		}
		return alerts
	}
	for alerting := false; !alerting; slot += 60 {
		if slot > full.clock.Load()+600 {
			full.diagnose()
			t.Fatal("the two items did not warm up in ten Slots")
		}
		full.realtimeSlot(group, slot, 90)
		alerts := alertsOf(slot, map[string]string{switchStrategy: "90", second: "90"})
		alerting = len(alerts[switchStrategy]) == 1 && len(alerts[second]) == 1
	}
	full.reader.Load().fallBehind()
	for period := range int64(3) {
		at, latest := slot+60*period, int64(unreadNext)
		if period == 0 {
			latest = unreadPeriod
		}
		full.runUnread(group, at, latest)
		if alerts := alertsOf(at, map[string]string{switchStrategy: "90", second: "91"}); len(alerts[switchStrategy]) != 1 || len(alerts[second]) != 1 {
			full.diagnose()
			t.Fatalf("the unread Slot at %d alerted %v, want one alert of each strategy", at, alerts)
		}
	}
}
