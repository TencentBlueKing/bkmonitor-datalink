// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package realtimecrosscheck asks the aggregation link, when a realtime Query
// Group's channel is not healthy, whether its metrics have points, so that a
// broken channel is told from data that stopped (016 section 3.3).
package realtimecrosscheck

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// What made a channel not healthy, and what the aggregation link answered.
// Both sets are closed.
const (
	// TriggerPhaseNotOK: the table's channel record says a phase other than Ok.
	TriggerPhaseNotOK = "phase_not_ok"
	// TriggerTopicSilent: every partition of the topic, read up to date, has
	// had no point for longer than the clock's lag.
	TriggerTopicSilent = "topic_silent"

	// ResultVMPresent: the period's metrics have points in the aggregation
	// link; the channel is what failed.
	ResultVMPresent = "vm_present"
	// ResultVMAbsent: none, asked again or asked at the clock's limit; the
	// period is judged as usual, no data among it.
	ResultVMAbsent = "vm_absent"
	// ResultFailed: no answer.
	ResultFailed = "failed"
	// ResultDeferred: none on the first question, before the clock's limit:
	// asked again then, as the link may not have written the minute yet.
	ResultDeferred = "deferred"
	// ResultHealthy: asked again, the channel was healthy by then; judged as
	// usual, the link not asked. Only a second question has it.
	ResultHealthy = "healthy"
)

// How a channel's phase read went. The set is closed.
const (
	PhaseRead       = "read"
	PhaseAbsent     = "absent"
	PhaseReadFailed = "failed"
)

// Triggers, Results, ReaskResults and PhaseReads are the closed sets above
// (the PARTIAL reasons are the period source's, realtimeperiod.PeriodPartial*): every question's outcome, and the outcomes a question
// asked again can have - the link's answers, or the channel healthy again.
func Triggers() []string { return []string{TriggerPhaseNotOK, TriggerTopicSilent} }
func Results() []string {
	return []string{ResultVMPresent, ResultVMAbsent, ResultFailed, ResultDeferred}
}
func ReaskResults() []string {
	return []string{ResultVMPresent, ResultVMAbsent, ResultFailed, ResultHealthy}
}
func PhaseReads() []string { return []string{PhaseRead, PhaseAbsent, PhaseReadFailed} }

// ProbedMetricsMax is how many of a group's metrics the aggregation link is
// asked about: one table's metrics are one collection's report, so a few
// answer for all, and a table at its bound of a thousand fields (006 C2) is
// not a question of a thousand clauses.
const ProbedMetricsMax = 8

// deferredKept is how long a period asked again is remembered when its
// second question never comes - its group let go of - before it is dropped.
const deferredKept = 10 * time.Minute

// Phases reads whether a table's channel record says phase Ok
// (controlplane.RealtimeChannelStates.PhaseOK).
type Phases interface {
	PhaseOK(ctx context.Context, tenant, resultTableID string) (ok, known bool, err error)
}

// Presence asks the query service whether a table's metrics have points
// (accessuq.Client.ProbePresence).
type Presence interface {
	ProbePresence(ctx context.Context, probe accessuq.PresenceProbe) accessuq.PresenceAnswer
}

// Count is one cell of the questions asked: what made the channel not
// healthy, and what the aggregation link answered.
type Count struct {
	Trigger, Result string
}

// Counts are the questions asked, the questions asked again and the phase
// reads, by their cells, every cell present from the start.
type Counts struct {
	Crosschecks map[Count]uint64
	Reasks      map[string]uint64
	PhaseReads  map[string]uint64
}

type deferredPeriod struct {
	group       execution.QueryGroupIdentity
	periodStart int64
}

// Crosscheck decides, as a realtime Query Group's period is handed over,
// whether the channel reads its Plans' period PARTIAL.
type Crosscheck struct {
	phases   Phases
	presence Presence
	mu       sync.Mutex
	counts   Counts
	deferred map[deferredPeriod]struct{}
}

// New is a crosscheck over the channel records' phases and the query service.
var _ realtimeperiod.ChannelCrosscheck = (*Crosscheck)(nil)

func New(phases Phases, presence Presence) *Crosscheck {
	counts := Counts{Crosschecks: make(map[Count]uint64, len(Triggers())*len(Results())),
		Reasks: make(map[string]uint64, len(ReaskResults())), PhaseReads: make(map[string]uint64, len(PhaseReads()))}
	for _, trigger := range Triggers() {
		for _, result := range Results() {
			counts.Crosschecks[Count{Trigger: trigger, Result: result}] = 0
		}
	}
	for _, result := range ReaskResults() {
		counts.Reasks[result] = 0
	}
	for _, read := range PhaseReads() {
		counts.PhaseReads[read] = 0
	}
	return &Crosscheck{phases: phases, presence: presence, counts: counts, deferred: map[deferredPeriod]struct{}{}}
}

// PeriodPartial is each metric's PARTIAL reason for the period starting at
// periodStart, in Unix seconds, of group, read at now against the topic's
// partitions as the period source read them (known false while Kafka's
// metadata has not been read); a metric with no reason is judged as usual.
// retryAt, when it is not zero, is when to ask again instead: later than now
// and not later than the period's closing by the clock. A period is asked
// again once at most - its second question always answers. ctx is the
// closing period's deadline.
func (crosscheck *Crosscheck) PeriodPartial(ctx context.Context, group realtimeperiod.RealtimeGroupRef, metrics []string, periodStart int64,
	partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (map[string]string, time.Time) {
	again := crosscheck.takeDeferred(deferredPeriod{group: group.QueryGroup, periodStart: periodStart}, now)
	phaseNotOK := crosscheck.phaseNotOK(ctx, group)
	silent := topicSilent(partitions, known, now)
	if !phaseNotOK && !silent {
		if again {
			// Healthy by the second question: judged as usual, and counted
			// among the second questions, so every period deferred is found
			// among them.
			crosscheck.count(func(counts *Counts) { counts.Reasks[ResultHealthy]++ })
		}
		return nil, time.Time{}
	}
	trigger, present := TriggerTopicSilent, realtimeperiod.PeriodPartialTopicSilentVMPresent
	if phaseNotOK {
		trigger, present = TriggerPhaseNotOK, realtimeperiod.PeriodPartialPhaseNotOKVMPresent
	}
	// The period's own minute: points there that the channel did not bring
	// are the channel's failure; none there is the period's data stopping,
	// judged as usual (016 section 3.3).
	answer := crosscheck.presence.ProbePresence(ctx, accessuq.PresenceProbe{TenantID: group.TenantID, SpaceScope: group.SpaceScope,
		GlobalBusiness: group.GlobalBusiness, Timezone: group.Timezone, TableID: group.ResultTableID,
		Metrics: probedMetrics(metrics), Start: periodStart, End: periodStart + execution.RealtimePeriodSeconds})
	result, reason := ResultVMAbsent, ""
	switch {
	case answer.Err != nil:
		result, reason = ResultFailed, realtimeperiod.PeriodPartialCrosscheckFailed
	case answer.Present:
		result, reason = ResultVMPresent, present
	}
	byClock := time.Unix(periodStart+execution.RealtimePeriodSeconds, 0).Add(realtimeperiod.Lateness + realtimeperiod.ClockLag)
	if result == ResultVMAbsent && !again && now.Before(byClock) {
		// The link may not have written the minute yet: asked again at the
		// clock's limit, the latest the period may close.
		crosscheck.mu.Lock()
		crosscheck.deferred[deferredPeriod{group: group.QueryGroup, periodStart: periodStart}] = struct{}{}
		crosscheck.counts.Crosschecks[Count{Trigger: trigger, Result: ResultDeferred}]++
		crosscheck.mu.Unlock()
		return nil, byClock
	}
	crosscheck.count(func(counts *Counts) {
		counts.Crosschecks[Count{Trigger: trigger, Result: result}]++
		if again {
			counts.Reasks[result]++
		}
	})
	if reason == "" {
		return nil, time.Time{}
	}
	// One table's metrics are one collection's report: they have points, or
	// stop, together, so every metric takes the group's answer.
	reasons := make(map[string]string, len(metrics))
	for _, metric := range metrics {
		reasons[metric] = reason
	}
	return reasons, time.Time{}
}

// probedMetrics are the metrics the aggregation link is asked about: the
// first ProbedMetricsMax of them by name, each once.
func probedMetrics(metrics []string) []string {
	probed := append([]string(nil), metrics...)
	sort.Strings(probed)
	probed = slices.Compact(probed)
	if len(probed) > ProbedMetricsMax {
		probed = probed[:ProbedMetricsMax]
	}
	return probed
}

// takeDeferred is whether period was asked again, forgetting it if so, and
// drops the periods asked again whose second question did not come.
func (crosscheck *Crosscheck) takeDeferred(period deferredPeriod, now time.Time) bool {
	crosscheck.mu.Lock()
	defer crosscheck.mu.Unlock()
	_, again := crosscheck.deferred[period]
	delete(crosscheck.deferred, period)
	stale := now.Add(-deferredKept).Unix()
	for kept := range crosscheck.deferred {
		if kept.periodStart < stale {
			delete(crosscheck.deferred, kept)
		}
	}
	return again
}

// phaseNotOK is whether the group's table's channel record says a phase
// other than Ok. A record that could not be read, or no record, is not one:
// the channel is then judged by its topic alone.
func (crosscheck *Crosscheck) phaseNotOK(ctx context.Context, group realtimeperiod.RealtimeGroupRef) bool {
	if crosscheck.phases == nil {
		return false
	}
	ok, known, err := crosscheck.phases.PhaseOK(ctx, group.TenantID, group.ResultTableID)
	read := PhaseRead
	switch {
	case err != nil:
		read = PhaseReadFailed
	case !known:
		read = PhaseAbsent
	}
	crosscheck.count(func(counts *Counts) { counts.PhaseReads[read]++ })
	return read == PhaseRead && !ok
}

// topicSilent is whether every partition of the topic, as Kafka's metadata
// lists them, is placed, read up to date and has had no point for longer
// than the clock's lag. A partition behind is reading, not quiet: the period
// source closes such a period by the clock.
func topicSilent(partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) bool {
	if !known || len(partitions) == 0 {
		return false
	}
	quietBefore := now.Add(-realtimeperiod.ClockLag).UnixMilli()
	for _, partition := range partitions {
		if !partition.Ready || !partition.CaughtUp || partition.MaxEventTimeMs >= quietBefore {
			return false
		}
	}
	return true
}

func (crosscheck *Crosscheck) count(add func(*Counts)) {
	crosscheck.mu.Lock()
	add(&crosscheck.counts)
	crosscheck.mu.Unlock()
}

// Counts is a copy of the counts.
func (crosscheck *Crosscheck) Counts() Counts {
	crosscheck.mu.Lock()
	defer crosscheck.mu.Unlock()
	out := Counts{Crosschecks: make(map[Count]uint64, len(crosscheck.counts.Crosschecks)),
		Reasks: make(map[string]uint64, len(crosscheck.counts.Reasks)), PhaseReads: make(map[string]uint64, len(crosscheck.counts.PhaseReads))}
	for cell, count := range crosscheck.counts.Crosschecks {
		out.Crosschecks[cell] = count
	}
	for result, count := range crosscheck.counts.Reasks {
		out.Reasks[result] = count
	}
	for read, count := range crosscheck.counts.PhaseReads {
		out.PhaseReads[read] = count
	}
	return out
}
