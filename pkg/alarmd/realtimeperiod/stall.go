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
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// Why a period was read from the aggregate path (016 B13 section 4): its channel not healthy, as ChannelHealth says
// - its phase not Ok, or its topic silent; the stream carrying fewer series than the group's baseline; or the period
// being the first a worker closes after it took the group over, read to seed the baseline.
const (
	VMReadTriggerPhaseNotOK  = "phase_not_ok"
	VMReadTriggerTopicSilent = "topic_silent"
	VMReadTriggerSeriesDrop  = "series_drop"
	VMReadTriggerTakeOver    = "take_over"
)

// Why a period was read from the aggregate path for its channel not having been read at all, or not whole (016 B17):
// its watermark not come in the time a period waits for it; a stretch of the topic gone, or a message of it not
// decoded, within it; its group not held here, its reader not open; or the worker not configured with the group's
// cluster.
const (
	VMReadTriggerClosedByClock = "closed_by_clock"
	VMReadTriggerCoverageGap   = "coverage_gap"
	VMReadTriggerDecodeFailed  = "decode_failed"
	VMReadTriggerNotHeld       = "not_held"
	VMReadTriggerUnconfigured  = "unconfigured"
)

// VMReadTriggers is the closed set of why a period was read from the aggregate path.
func VMReadTriggers() []string {
	return []string{VMReadTriggerPhaseNotOK, VMReadTriggerTopicSilent, VMReadTriggerSeriesDrop, VMReadTriggerTakeOver,
		VMReadTriggerClosedByClock, VMReadTriggerCoverageGap, VMReadTriggerDecodeFailed, VMReadTriggerNotHeld, VMReadTriggerUnconfigured}
}

// channelUnread says trigger is the channel not read, or not whole: the period is judged on the aggregate path in the
// stream's place, where every other trigger judges it beside a stream that was read.
func channelUnread(trigger string) bool {
	switch trigger {
	case VMReadTriggerClosedByClock, VMReadTriggerCoverageGap, VMReadTriggerDecodeFailed, VMReadTriggerNotHeld, VMReadTriggerUnconfigured:
		return true
	}
	return false
}

// channelWide says trigger is of the group's channel rather than of the group: what every group of the topic, or of
// the cluster, is read for at once.
func channelWide(trigger string) bool {
	return channelUnread(trigger) || trigger == VMReadTriggerPhaseNotOK || trigger == VMReadTriggerTopicSilent
}

// triggerOfPartial is the trigger a period read PARTIAL for partial is read from the aggregate path by, "" for a reason
// that is not its channel's: a share the group's series went past is as full of the series read back.
func triggerOfPartial(partial string) string {
	switch partial {
	case PeriodPartialClosedByClock:
		return VMReadTriggerClosedByClock
	case PeriodPartialCoverageGap:
		return VMReadTriggerCoverageGap
	case PeriodPartialDecodeFailed:
		return VMReadTriggerDecodeFailed
	}
	return ""
}

// channelReadSpread is over how many seconds the groups of a channel ask the aggregate path, each at its own
// (ChannelReadStagger): a cluster cut off has every group on it to be read in the same second otherwise. With the read's
// own time it still ends by when the Slot's queries are due: start + 150, 14 s and 10 s are start + 174, and they are
// due 5 s, what the Slot takes after them, before the Slot is at start + 180
// (execution.RealtimeCompletionDeadlineOffsetSeconds).
const channelReadSpread = 15

// ChannelReadStagger is how many seconds after its turn queryGroup is read from the aggregate path for its channel's
// sake: always the same for a group, so its periods stay a period apart.
func ChannelReadStagger(queryGroup execution.QueryGroupIdentity) int64 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(queryGroup))
	return int64(hash.Sum32() % channelReadSpread)
}

// What a period read from the aggregate path was judged on (016 B13 section 8).
const (
	// VMReadJudged: the aggregate path held a series the stream did not carry, and the period was judged on the two
	// merged.
	VMReadJudged = "vm_judged"
	// VMReadRealtimeKept: it held some series, none the stream did not carry, and the period was judged on the stream's
	// own records.
	VMReadRealtimeKept = "realtime_kept"
	// VMReadAbsent: it held no series of the period, and the period was judged on the stream's own records - none, when
	// the stream carried none either, judged as no data.
	VMReadAbsent = "vm_absent"
	// VMReadShort: the period's channel was not read, or not whole, and the two together held fewer series than the
	// group had: judged on what they held, nothing said of the absence of the rest, and asked for again (016 B17).
	VMReadShort = "vm_short"
	// VMReadFailed: it did not answer whole - failed, timed out, or answered in part - and the period's Plans read it
	// PARTIAL (PeriodPartialVMReadFailed), judged on nothing; or, the read seeding the baseline after a take-over, the
	// period was judged on the stream's own records, as before the aggregate path was read at all.
	VMReadFailed = "failed"
	// VMReadSwitchoverSkipped: the period reaches into a salt switchover of its table, the aggregate path not read for
	// it, and its Plans read it PARTIAL (PeriodPartialSaltSwitchover), judged on nothing.
	VMReadSwitchoverSkipped = "switchover_skipped"
)

// VMReadResults is the closed set of what a period read from the aggregate path was judged on.
func VMReadResults() []string {
	return []string{VMReadJudged, VMReadRealtimeKept, VMReadAbsent, VMReadShort, VMReadFailed, VMReadSwitchoverSkipped}
}

const (
	// stallBaselinePeriods is how many of a group's last periods judged its baseline is the most series of (016 B13
	// section 4).
	stallBaselinePeriods = 5
	// shortPeriodsMost is how many periods of one outage of a group's channel are read short before what the aggregate
	// path holds is taken for what there is, and absence judged on it: a polled group says the same absence from the same
	// answer (016 B17 section 5).
	shortPeriodsMost = 5
	// vmFirstReadAfter is when after its start a period is first read from the aggregate path: the aggregate path holds
	// a point 30-34 s after its event time (p99 34 s, 016 B10 4.3), so by start + 100 it holds the period's last point
	// with 6 s to spare.
	vmFirstReadAfter = 100 * time.Second
	// vmSecondReadAfter is when a period the aggregate path held fewer series of than the baseline is read again: a point
	// written up to 90 s late is held then.
	vmSecondReadAfter = 150 * time.Second
	// vmReadBudget is how long a read of the aggregate path has, its wait for a query permit included: the time from a
	// period's second read to the next period's first (start + 60 + 100 less start + 150), so a group whose every read
	// runs out its time is done reading a period before its next period's first read is due, and never falls behind
	// by its reads. Each read has its own; the Slot's context bounds it too.
	vmReadBudget = execution.RealtimePeriodSeconds*time.Second + vmFirstReadAfter - vmSecondReadAfter
)

// stallGroup is what the source keeps of a group to read its periods from the aggregate path by: the series counts its
// last periods were judged on, oldest first, and the period being read. None kept is a group this worker has not closed
// a period of since it took the group over.
type stallGroup struct {
	// previous is at most one adjacent short read. It shares the immutable
	// records already kept for retries and leaves with this holding.
	previous *stallPeriod
	judged   []int
	period   stallPeriod
	// behind says the last period concluded was read for its reader being behind or not open: the next one need not wait
	// for it as long (channelReadAt).
	behind bool
	// short is how many periods were read short since the channel was last read whole (shortPeriodsMost).
	short int
}

// stallPeriod is a period being read: why, how many of its reads are spent, and what it was judged on once concluded.
// Nothing read is kept between its reads: a read's points are held under the retained share of the Slot execution that
// read them, which ends as the period is deferred to its second read.
type stallPeriod struct {
	// A short read can be offered to the judge and still fail to commit.
	// Its frozen identity survives retries until that Slot commits.
	deferred  execution.FrozenExecutionContractRef
	offered   bool
	start     int64
	decided   bool
	trigger   string
	reads     int
	concluded bool
	input     PeriodInput
	outcome   stallOutcome
}

// stallOutcome is what a period concluded tells its delivery beside its records: short, that no absence is judged on
// them; askAgain, why the period is to be asked for again, "" for not; unread, that the aggregate path did not answer for it, so
// one whose channel was not read whole is still not; and failure, why it did not, "" where it was not asked.
type stallOutcome struct {
	short    bool
	askAgain execution.AskAgain
	unread   bool
	failure  string
}

// baseline is the most series the group's last periods were judged on, and whether there is one.
func (group *stallGroup) baseline() (int, bool) {
	if len(group.judged) == 0 {
		return 0, false
	}
	return slices.Max(group.judged), true
}

// judge keeps series as what the group's period was judged on.
func (group *stallGroup) judge(series int) {
	group.judged = append(group.judged, series)
	if len(group.judged) > stallBaselinePeriods {
		group.judged = group.judged[len(group.judged)-stallBaselinePeriods:]
	}
}

// stallPlan is one of a period's Plans as its points from the aggregate path are routed to it: its item, and the
// conditions the stream judges its points by.
type stallPlan struct {
	identity execution.PlanIdentity
	// facts is the Plan's query facts, what a point's series is named by as its record is delivered (seriesKey).
	facts      execution.QueryPlanFacts
	item       contract.RealtimeItemV2
	held       HeldPlan
	conditions *admission.RealtimeConditions
}

// judgeStall is what the group's period, handed over whole, is judged on (016 B13): the stream's own records when its
// channel is healthy, a baseline is kept, and the stream carried no fewer series than it; otherwise the period read
// from the aggregate path at start + 100 - and once more at start + 150 while it held fewer series than the baseline,
// or when the first read found no query permit - and judged on the stream's records merged with its points when it
// held more series than the stream carried. A read that did not answer whole reads the period PARTIAL, by a reason
// named and counted. A period is concluded once: asked again - a Slot deferred, or retried - it is what it was
// concluded to. The Slot's own context ending ends the read without concluding the period, which is read again.
//
// channel is why the period's channel was not read whole, "" when it was (016 B17): the period is read from the
// aggregate path then whatever the stream carried, input being what it did - nothing, for a group not held here - and
// is judged whole on the two, or said to be short of the group's baseline and asked for again.
func (source *Source) judgeStall(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer,
	frozen access.FrozenPlan, period closingPeriod, input PeriodInput, channel string,
	partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (PeriodInput, stallOutcome, error) {
	queryGroup := request.Contract.Slot.QueryGroup
	source.mu.Lock()
	group := source.stalls[queryGroup]
	if group == nil {
		group = &stallGroup{}
		source.stalls[queryGroup] = group
	}
	if group.period.start != period.start {
		group.previous = nil
		if prior := group.period; prior.deferred.Slot.QueryGroup != "" && prior.start+execution.RealtimePeriodSeconds == period.start {
			group.previous = &prior
		}
		group.period = stallPeriod{start: period.start}
	} else {
		group.period.resumeShort(request.Contract)
	}
	current := group.period
	baseline, seeded := group.baseline()
	shortSpent := group.short >= shortPeriodsMost
	source.mu.Unlock()
	if current.concluded {
		return current.input, current.outcome, nil
	}
	plans := source.stallPlans(queryGroup, frozen, period, input)
	streamSeries := seriesOf(input, plans)
	switch {
	case current.reads > 0:
		// Being read: what it is read for stands.
	case channel != "":
		current.decided, current.trigger = true, channel
	case !current.decided, current.trigger == VMReadTriggerNotHeld, current.trigger == VMReadTriggerUnconfigured:
		// Not asked yet, or asked while the group was not held here and held since: its stream says. A period taken from
		// the buckets short of its watermark stays what it was taken as - what came after was not kept.
		current.decided, current.trigger = true, ""
		if source.config.Health != nil {
			current.trigger = source.config.Health.Unhealthy(ctx, period.group, partitions, known, now)
		}
		switch {
		case current.trigger != "":
		case !seeded:
			current.trigger = VMReadTriggerTakeOver
		case streamSeries < baseline:
			current.trigger = VMReadTriggerSeriesDrop
		default:
			// Healthy, and whole by its baseline: the stream's own, nothing read.
			source.observeConcluded(period, "", "", "")
			return source.concludeStall(queryGroup, current, input, stallOutcome{}, streamSeries, true)
		}
	}
	if len(plans) == 0 {
		// No Plan whose points it could be read for - every one read PARTIAL of its own, or held at another revision:
		// the stream's own, and no count the baseline could take, or a run of such periods would wear it down to
		// nothing.
		source.observeConcluded(period, "", "", "")
		return source.concludeStall(queryGroup, current, input, stallOutcome{unread: true}, 0, false)
	}
	turn := time.Unix(period.start, 0)
	if channelWide(current.trigger) {
		turn = turn.Add(time.Duration(ChannelReadStagger(queryGroup)) * time.Second)
	}
	readAt, secondAt := turn.Add(vmFirstReadAfter), turn.Add(vmSecondReadAfter)
	if current.reads > 0 {
		readAt = secondAt
	}
	if now.Before(readAt) {
		source.keepStall(queryGroup, current)
		return PeriodInput{}, stallOutcome{}, stallDeferred(period, readAt)
	}
	items := itemsOf(plans)
	reserver, _ := consumer.(execution.RetainedBytesReserver)
	read, err := source.readVM(ctx, request, reserver, period, items)
	release := func() {
		if reserver != nil && read.Reserved > 0 {
			reserver.ReleaseRetainedBytes(read.Reserved)
		}
	}
	if ctx.Err() != nil {
		// The Slot's own context ended - its deadline, or the worker letting go of it: not the aggregate path's to
		// answer for. The period is read again when its Slot is.
		release()
		source.keepStall(queryGroup, current)
		return PeriodInput{}, stallOutcome{}, fmt.Errorf("alarmd realtimeperiod: read the aggregate path: %w", ctx.Err())
	}
	current.reads++
	now = source.now()
	if err == nil && read.Switchover {
		source.observeConcluded(period, current.trigger, VMReadSwitchoverSkipped, "")
		partial := input
		partial.PlanPartial = source.withPlanPartial(period, input.PlanPartial, PeriodPartialSaltSwitchover)
		return source.concludeStall(queryGroup, current, partial, stallOutcome{unread: true}, 0, false)
	}
	if err != nil || !read.Complete {
		release()
		failure := vmReadFailureOf(read)
		if source.config.ObserveVMReadFailure != nil {
			source.config.ObserveVMReadFailure(failure)
		}
		if failure == VMReadFailurePermit && current.reads == 1 && now.Before(secondAt) {
			// No permit by the first read's deadline: the read waits for the second's turn rather than going past the
			// process's query budget.
			source.keepStall(queryGroup, current)
			return PeriodInput{}, stallOutcome{}, stallDeferred(period, secondAt)
		}
		source.observeConcluded(period, current.trigger, VMReadFailed, failure)
		if current.trigger == VMReadTriggerTakeOver {
			// The seed read says nothing of the stream: the period is judged on the stream's own records, as it was
			// before the aggregate path was read at all - a new reading failing never turns a period that was judged
			// into one that is not - and the next period is read to seed the baseline again.
			return source.concludeStall(queryGroup, current, input, stallOutcome{}, 0, false)
		}
		partial := input
		partial.PlanPartial = source.withPlanPartial(period, input.PlanPartial, PeriodPartialVMReadFailed)
		outcome := stallOutcome{unread: true, failure: failure}
		if vmReadMayAnswerLater(failure) {
			outcome.askAgain = execution.AskAgainUnanswered
			if channelUnread(current.trigger) {
				var withheld unsettledRecords
				partial, withheld = withoutUnsettled(partial, plans, nil)
				source.noteUnsettled(period, withheld)
			}
		}
		// Judged on nothing: no count the baseline could take.
		return source.concludeStall(queryGroup, current, partial, outcome, 0, false)
	}
	points := source.ownPoints(period, plans, read.Points)
	if !channelUnread(current.trigger) {
		source.observeIdentity(period, current.trigger, plans, input, points)
	}
	series := seriesOfPoints(plans, points)
	if current.reads == 1 && series < max(baseline, streamSeries) && now.Before(secondAt) {
		// The aggregate path a step behind: read again at start + 150, and judged on that read. This one's points are
		// let go of with the execution that holds them.
		release()
		source.keepStall(queryGroup, current)
		return PeriodInput{}, stallOutcome{}, stallDeferred(period, secondAt)
	}
	defer release()
	judged, result := input, VMReadRealtimeKept
	switch {
	case holdsMore(points, input, plans), channelUnread(current.trigger) && series > 0:
		// A stream cut short of a series' later points holds the series and not what it crossed by: the aggregate path's
		// points of it are judged too, whether or not it holds a series more.
		judged, result = mergeStall(input, plans, points), VMReadJudged
	case series == 0:
		result = VMReadAbsent
	}
	judgedSeries, outcome := seriesOf(judged, plans), stallOutcome{}
	if channelUnread(current.trigger) && !shortSpent {
		// Fewer than the group had, or nothing to tell by, with the stream not there to say it is so: the link that writes
		// the aggregate path may be as far behind as the channel is. A series there is only the stream's beginning of is
		// one the aggregate path is short of.
		if settled, withheld := withoutUnsettled(judged, plans, points); !seeded || seriesOf(settled, plans) < baseline {
			result, outcome = VMReadShort, stallOutcome{short: true, askAgain: execution.AskAgainShort}
			judged = settled
			source.noteUnsettled(period, withheld)
		}
	}
	source.observeConcluded(period, current.trigger, result, "")
	return source.concludeStall(queryGroup, current, judged, outcome, judgedSeries, true)
}

// itemsOf is the items of plans, in their order.
func itemsOf(plans []stallPlan) []contract.RealtimeItemV2 {
	items := make([]contract.RealtimeItemV2, 0, len(plans))
	for _, plan := range plans {
		items = append(items, plan.item)
	}
	return items
}

// vmReadFailureOf is why read did not answer whole, one the reader does not name as unavailable.
func vmReadFailureOf(read VMRead) string {
	if slices.Contains(VMReadFailures(), read.Failure) {
		return read.Failure
	}
	return VMReadFailureUnavailable
}

// vmReadMayAnswerLater says a read that failed for failure may be answered asked again later: no permit was free, it ran
// out of time, the query service did not answer whole, or there was no room to keep it - which other Slots took, it may
// be. An answer refused, or past a limit, is the same again.
func vmReadMayAnswerLater(failure string) bool {
	switch failure {
	case VMReadFailurePermit, VMReadFailureTimeout, VMReadFailureUnavailable, VMReadFailurePartial, VMReadFailureRetained:
		return true
	}
	return false
}

// readVM reads the period from the aggregate path under a deadline of its own (vmReadBudget) and one of the process's
// query permits, waited for no longer than the deadline: none by then, nothing is sent (VMReadFailurePermit). The
// permit is held across the read's queries, which run one after another.
func (source *Source) readVM(ctx context.Context, request execution.QueryExecutionRequest, reserver execution.RetainedBytesReserver,
	period closingPeriod, items []contract.RealtimeItemV2) (VMRead, error) {
	readCtx, cancel := context.WithTimeout(ctx, vmReadBudget)
	defer cancel()
	permit, err := source.config.Permits.AcquireQueryPermit(readCtx, request.Contract.Slot, request.Operation,
		source.now().Add(vmReadBudget))
	if err != nil {
		return VMRead{Failure: VMReadFailurePermit}, fmt.Errorf("alarmd realtimeperiod: query permit to read the aggregate path: %w", err)
	}
	defer permit.Release()
	return source.config.VMReader.ReadPeriod(readCtx, period.group, items, period.start, reserver)
}

// stallDeferred is the period deferred to at, when it is read from the aggregate path next.
func stallDeferred(period closingPeriod, at time.Time) error {
	return &notClosedError{readyAt: at, facts: observability.ReadinessDeferralFacts{
		Requirement: string(period.requirement), ReadyAtUnixMilli: at.UnixMilli(),
		Basis: observability.ReadinessBasisRealtimeVMRead, WaitingPartition: -1}}
}

// concludeStall keeps input as what the group's period was judged on, and outcome as what it tells beside, and series -
// when judged is true - as the series it was judged on, the baseline taking it. A period read PARTIAL is judged on
// nothing and leaves the baseline as it was, and so does one short of it: the series missing are the group's still.
func (source *Source) concludeStall(queryGroup execution.QueryGroupIdentity, current stallPeriod, input PeriodInput,
	outcome stallOutcome, series int, judged bool) (PeriodInput, stallOutcome, error) {
	current.concluded, current.input, current.outcome = true, input, outcome
	source.mu.Lock()
	defer source.mu.Unlock()
	group := source.stalls[queryGroup]
	if group == nil || group.period.start != current.start {
		// Let go of while it was read.
		return input, outcome, nil
	}
	group.period = current
	group.behind = current.trigger == VMReadTriggerClosedByClock || current.trigger == VMReadTriggerNotHeld
	baseline, seeded := group.baseline()
	switch {
	case !channelUnread(current.trigger):
		group.short = 0
	case outcome.short:
		group.short++
		judged = judged && !seeded
	case judged && series < baseline:
		// Read short for as long as that is given: what there is now is what the group has.
		group.judged = nil
	}
	if judged {
		group.judge(series)
	}
	return input, outcome, nil
}

// channelReadAt is when the period starting at start is judged on the aggregate path though its reader may still come:
// as the clock closes it, or - the period before having been judged so - as soon as the aggregate path holds it, for a
// reader that did not come in time for one period is not waited for as long the next. Each group at its own second
// (ChannelReadStagger). A period concluded has nothing left to wait for: its Slot is only written again.
func (source *Source) channelReadAt(queryGroup execution.QueryGroupIdentity, start int64) time.Time {
	source.mu.Lock()
	group := source.stalls[queryGroup]
	behind := group != nil && group.behind && group.period.start < start
	concluded := group != nil && group.period.start == start && group.period.concluded
	source.mu.Unlock()
	switch {
	case concluded:
		return time.Unix(start, 0)
	case behind:
		return time.Unix(start, 0).Add(vmFirstReadAfter + time.Duration(ChannelReadStagger(queryGroup))*time.Second)
	}
	return source.channelClosesAt(queryGroup, start)
}

// channelClosesAt is when the clock closes the period starting at start for a group whose reader did not come, at the
// group's own second.
func (source *Source) channelClosesAt(queryGroup execution.QueryGroupIdentity, start int64) time.Time {
	return time.Unix(start, 0).Add(vmSecondReadAfter + time.Duration(ChannelReadStagger(queryGroup))*time.Second)
}

// concluded says the group's period starting at start is concluded.
func (source *Source) concluded(queryGroup execution.QueryGroupIdentity, start int64) bool {
	source.mu.Lock()
	defer source.mu.Unlock()
	group := source.stalls[queryGroup]
	return group != nil && group.period.start == start && group.period.concluded
}

// closesByWatermark says the partitions, read on at the pace of the clock, pass end before by: a reader steadily behind
// by less than a period waits for is waited for.
func closesByWatermark(partitions map[int32]realtimeinput.PartitionProgress, known bool, end, by, now time.Time) bool {
	if !known || len(partitions) == 0 {
		return false
	}
	for _, partition := range partitions {
		if !partition.Ready || end.UnixMilli()-watermarkOf(partition, now) > by.Sub(now).Milliseconds() {
			return false
		}
	}
	return true
}

func (source *Source) keepStall(queryGroup execution.QueryGroupIdentity, current stallPeriod) {
	source.mu.Lock()
	defer source.mu.Unlock()
	if group := source.stalls[queryGroup]; group != nil && group.period.start == current.start {
		group.period = current
	}
}

// observeConcluded hears a period concluded: counted by why it was read and what it was judged on when it was read
// (ObserveVMRead), and as a period of its group's stall or not (ObserveStall) whether read or not; failure is why the
// read that concluded it did not answer whole, "" for one that did.
func (source *Source) observeConcluded(period closingPeriod, trigger, result, failure string) {
	if source.config.ObserveVMRead != nil && trigger != "" {
		source.config.ObserveVMRead(trigger, result)
	}
	if source.config.ObserveStall != nil {
		source.config.ObserveStall(StallFacts{QueryGroup: period.group.QueryGroup, Cluster: period.input.Cluster,
			Topic: period.group.Topic, PeriodStart: period.start, Trigger: trigger, Result: result, Failure: failure})
	}
}

// observeIdentity hears the period's series as the stream carried them for plans compared with the aggregation link's
// points they take (016 B14 section 4): a record named by the facts of its Plan, a point by those of the Plan that
// takes it, as the merge names them (pointKey). A Query Group's Plans share one normalization - it is of the group's
// identity - so either names a series as any of them would.
func (source *Source) observeIdentity(period closingPeriod, trigger string, plans []stallPlan, input PeriodInput,
	points []realtimeinput.Point) {
	if source.config.ObserveIdentity == nil || len(plans) == 0 {
		return
	}
	streamed, held := map[string]map[string]string{}, map[string]map[string]string{}
	for _, plan := range plans {
		for _, record := range input.Records[plan.identity] {
			addIdentitySeries(streamed, plan.facts, record.Point)
		}
	}
	for _, point := range points {
		addIdentitySeries(held, takerOf(plans, point).facts, point)
	}
	source.config.ObserveIdentity(IdentityFacts{QueryGroup: period.group.QueryGroup, TenantID: period.group.TenantID,
		ResultTableID: period.group.ResultTableID, Shard: period.group.Shard, PeriodStart: period.start, Trigger: trigger,
		Check: compareSeries(streamed, held)})
}

// StallFacts is a period of a realtime group as it was concluded (016 B13 section 8): its group, its topic, on which
// Kafka cluster, and its start, and - where it was read from the aggregate path - why (VMReadTriggers) and what it was judged on
// (VMReadResults); Trigger and Result are empty for a period not read. Failure is why the read did not answer whole
// (VMReadFailures), for a period concluded VMReadFailed.
type StallFacts struct {
	QueryGroup  execution.QueryGroupIdentity
	Cluster     string
	Topic       string
	PeriodStart int64
	Trigger     string
	Result      string
	Failure     string
}

// Stalled says the stream fell short of the period: its channel was not read whole; the aggregate path held a series it
// did not carry, and the period was judged on the two; or the period was read for the stream being short, or its channel
// not healthy, and the aggregate path did not answer for it - the period read PARTIAL. A seed read failing says nothing
// of the stream.
func (facts StallFacts) Stalled() bool {
	if channelUnread(facts.Trigger) {
		return true
	}
	switch facts.Result {
	case VMReadJudged:
		return true
	case VMReadFailed, VMReadSwitchoverSkipped:
		return facts.Trigger != VMReadTriggerTakeOver
	}
	return false
}

// ChannelUnread says the period was judged off its channel for the channel itself - not read whole, not healthy, or
// silent - rather than for some of its series missing from it: what every group of a topic, or of a Kafka cluster,
// meets at once.
func (facts StallFacts) ChannelUnread() bool { return channelWide(facts.Trigger) }

// withPlanPartial is the Plans' own reasons, and reason for every Plan of the period with none: the period's own map is
// left as it is.
func (source *Source) withPlanPartial(period closingPeriod, own map[execution.PlanIdentity]string,
	reason string) map[execution.PlanIdentity]string {
	merged := make(map[execution.PlanIdentity]string, len(period.plans))
	for plan, why := range own {
		merged[plan] = why
	}
	for _, plan := range period.plans {
		if merged[plan] == "" {
			merged[plan] = reason
		}
	}
	return merged
}

// stallPlans is the period's Plans whose points the aggregate path is read for, in item order: each Plan held at the
// item it is frozen with, reading the period whole of its own. A Plan held at another revision, or read PARTIAL of its
// own, is judged as the stream left it. A group not held here has every Plan of the Slot as it is frozen, as it would be
// held (frozenHeldPlan).
func (source *Source) stallPlans(queryGroup execution.QueryGroupIdentity, frozen access.FrozenPlan, period closingPeriod,
	input PeriodInput) []stallPlan {
	groupHeld := source.buckets.group(queryGroup) != nil
	return source.plansOf(period, func(identity execution.PlanIdentity) (HeldPlan, bool) {
		switch {
		case input.PlanPartial[identity] != "":
			return HeldPlan{}, false
		case !groupHeld:
			return source.frozenHeldPlan(frozen, period, identity)
		}
		return source.buckets.heldPlan(queryGroup, identity)
	})
}

// plansOf is the period's Plans in item order as held holds each, less those it does not hold at their item.
func (source *Source) plansOf(period closingPeriod, held func(execution.PlanIdentity) (HeldPlan, bool)) []stallPlan {
	keys := make([]contract.RealtimeItemKey, 0, len(period.plans))
	for key := range period.plans {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return lessItem(keys[i], keys[j]) })
	plans := make([]stallPlan, 0, len(keys))
	for _, key := range keys {
		identity := period.plans[key]
		plan, ok := held(identity)
		if !ok || plan.Compiled == nil {
			continue
		}
		item := plan.Compiled.Realtime()
		if item == nil || item.Item != key {
			continue
		}
		conditions, err := admission.NewRealtimeConditions(item.Conditions)
		if err != nil {
			continue
		}
		plans = append(plans, stallPlan{identity: identity, facts: period.facts[identity], item: *item, held: plan,
			conditions: conditions})
	}
	return plans
}

// frozenHeldPlan is the Plan of identity as the Slot froze it, as much of a holding as judging its period's points
// takes: what they are named by, and the levels a point is judged against. False for a Plan with no realtime item, or
// whose detection cannot be prepared.
func (source *Source) frozenHeldPlan(frozen access.FrozenPlan, period closingPeriod, identity execution.PlanIdentity) (HeldPlan, bool) {
	for _, due := range frozen.DuePlans {
		if due.Identity != identity || due.CompiledPlan == nil || due.CompiledPlan.Realtime() == nil || source.config.Detect == nil {
			continue
		}
		prepared, err := source.config.Detect.PreparePlan(due.CompiledPlan)
		if err != nil {
			return HeldPlan{}, false
		}
		return HeldPlan{Identity: identity, Metric: due.CompiledPlan.Realtime().Metric, Levels: due.CompiledPlan.Levels().Len(),
			Judge: DetectJudge{Evaluator: source.config.Detect, Prepared: prepared}, Compiled: due.CompiledPlan, Facts: period.facts[identity]}, true
	}
	return HeldPlan{}, false
}

// takes says the stream would route point to the Plan: of its metric, its series passing its conditions.
func (plan stallPlan) takes(point realtimeinput.Point) bool {
	return point.Metric == plan.item.Metric && plan.conditions.Pass(func(key string) string { return labelOf(point, key) })
}

func lessItem(left, right contract.RealtimeItemKey) bool {
	if left.StrategyID != right.StrategyID {
		return left.StrategyID < right.StrategyID
	}
	if left.ItemID != right.ItemID {
		return left.ItemID < right.ItemID
	}
	return left.QueryMD5 < right.QueryMD5
}

// ownPoints is the points of the read in [start, start + 60) the group's piece holds and one of plans takes, each once
// by metric, series and event time: a group split by series hash holds the series whose digest falls in its piece, one
// split by salt the points salted into its piece; a Plan takes a point of its metric whose series passes its
// conditions, as the stream routes it. The series the aggregate path holds are counted over these, as the stream's are
// over what it routed.
func (source *Source) ownPoints(period closingPeriod, plans []stallPlan, points []realtimeinput.Point) []realtimeinput.Point {
	var shard execution.ShardRef
	var facts execution.QueryPlanFacts
	for _, plan := range plans {
		facts = period.facts[plan.identity]
		shard = execution.ShardOf(facts.Shard)
		break
	}
	start, end := period.start*1000, (period.start+int64(execution.RealtimePeriodSeconds))*1000
	type seen struct {
		identity string
		eventMs  int64
	}
	kept := make(map[seen]bool, len(points))
	own := make([]realtimeinput.Point, 0, len(points))
	for _, point := range points {
		if point.EventTimeMs < start || point.EventTimeMs >= end {
			continue
		}
		if !inPiece(facts, shard, point) {
			continue
		}
		if !slices.ContainsFunc(plans, func(plan stallPlan) bool { return plan.takes(point) }) {
			continue
		}
		key := seen{identity: pointKey(plans, point), eventMs: point.EventTimeMs}
		if kept[key] {
			continue
		}
		kept[key] = true
		own = append(own, point)
	}
	return own
}

// holdsMore says the aggregate path's points hold a series the stream's records of plans do not: the stream fell short
// of it, whatever the counts.
func holdsMore(points []realtimeinput.Point, input PeriodInput, plans []stallPlan) bool {
	if len(plans) == 0 {
		return false
	}
	streamed := make(map[string]bool)
	for _, plan := range plans {
		for _, record := range input.Records[plan.identity] {
			streamed[seriesKey(plan.facts, record.Point)] = true
		}
	}
	for _, point := range points {
		if !streamed[pointKey(plans, point)] {
			return true
		}
	}
	return false
}

// pointKey is the series a point of the aggregate path is of, named by the facts of the first of plans that takes it
// (seriesKey), else the first's.
func pointKey(plans []stallPlan, point realtimeinput.Point) string {
	return seriesKey(takerOf(plans, point).facts, point)
}

// takerOf is the first of plans that takes point, or the first of them where none does.
func takerOf(plans []stallPlan, point realtimeinput.Point) stallPlan {
	for _, plan := range plans {
		if plan.takes(point) {
			return plan
		}
	}
	return plans[0]
}

// seriesKey is the series point is of as its record is delivered: its metric, and the digest its group's facts derive
// from its identity fields (PointSeriesDigest), so a series the aggregate path stores under labels the stream's point
// does not carry is the stream's series. The digest names no metric: a group's Plans read several of one table, and a
// host's points of two of them, written in one row, are of one second. A point whose labels name one dimension twice,
// which is never delivered, is named by every label.
func seriesKey(facts execution.QueryPlanFacts, point realtimeinput.Point) string {
	if digest, err := PointSeriesDigest(facts, point); err == nil {
		return point.Metric + "\x00" + digest
	}
	return point.Identity()
}

// seriesOf is how many series the period's records hold for plans, each once.
func seriesOf(input PeriodInput, plans []stallPlan) int {
	series := make(map[string]bool)
	for _, plan := range plans {
		for _, record := range input.Records[plan.identity] {
			series[seriesKey(plan.facts, record.Point)] = true
		}
	}
	return len(series)
}

// seriesOfPoints is how many series points are of, each once.
func seriesOfPoints(plans []stallPlan, points []realtimeinput.Point) int {
	if len(plans) == 0 {
		return 0
	}
	series := make(map[string]bool)
	for _, point := range points {
		series[pointKey(plans, point)] = true
	}
	return len(series)
}

// mergeStall is input with each of plans' records merged with the aggregate path's points of it (016 B13 section 5),
// series by series: a record written early is kept as it is; any other is the first point to cross a level of the
// stream's record and the aggregate path's points of its series by event time - the stream's on a tie - or the last of
// them when none does; a series only the aggregate path holds is judged on its points, one only the stream carried on
// its record. A point goes to a Plan whose metric it is of and whose conditions its series passes, as the stream routes
// it. The period's own maps are left as they are.
func mergeStall(input PeriodInput, plans []stallPlan, points []realtimeinput.Point) PeriodInput {
	merged := input
	merged.Records = make(map[execution.PlanIdentity][]PeriodRecord, len(input.Records))
	for plan, records := range input.Records {
		merged.Records[plan] = records
	}
	for _, plan := range plans {
		bySeries := make(map[string][]realtimeinput.Point)
		for _, point := range points {
			if !plan.takes(point) {
				continue
			}
			identity := seriesKey(plan.facts, point)
			bySeries[identity] = append(bySeries[identity], point)
		}
		records := make(map[string]PeriodRecord, len(input.Records[plan.identity])+len(bySeries))
		for _, record := range input.Records[plan.identity] {
			records[seriesKey(plan.facts, record.Point)] = record
		}
		for identity, own := range bySeries {
			record, streamed := records[identity]
			if streamed && record.Early != nil {
				continue
			}
			records[identity] = recordOf(plan.held, record, streamed, own)
		}
		identities := make([]string, 0, len(records))
		for identity := range records {
			identities = append(identities, identity)
		}
		sort.Strings(identities)
		list := make([]PeriodRecord, 0, len(identities))
		for _, identity := range identities {
			list = append(list, records[identity])
		}
		merged.Records[plan.identity] = list
	}
	return merged
}

type unsettledRecords struct {
	count   int
	samples []string
}

func (source *Source) noteUnsettled(period closingPeriod, records unsettledRecords) {
	if records.count > 0 && source.config.ObserveUnsettled != nil {
		source.config.ObserveUnsettled(period.group.QueryGroup, period.start, records.count, records.samples)
	}
}

// withoutUnsettled is input, its stream cut off within the period, without the records of plans' series the stream alone
// carried that crossed no level: the points after the cut may, and a series judged at a round is judged at it once. The
// period is asked for again, and they are judged then, whole. A series that crossed is judged now, and one the
// aggregate path's points hold is as whole as it is.
func withoutUnsettled(input PeriodInput, plans []stallPlan, points []realtimeinput.Point) (PeriodInput, unsettledRecords) {
	var withheld unsettledRecords
	settled := input
	settled.Records = make(map[execution.PlanIdentity][]PeriodRecord, len(input.Records))
	for plan, records := range input.Records {
		settled.Records[plan] = records
	}
	read := make(map[string]bool, len(points))
	for _, point := range points {
		read[pointKey(plans, point)] = true
	}
	for _, plan := range plans {
		var kept []PeriodRecord
		for _, record := range input.Records[plan.identity] {
			if record.Early != nil || slices.Contains(record.Crossed, true) || read[seriesKey(plan.facts, record.Point)] {
				kept = append(kept, record)
				continue
			}
			withheld.count++
			if len(withheld.samples) < 4 {
				if digest, err := PointSeriesDigest(plan.facts, record.Point); err == nil {
					withheld.samples = append(withheld.samples, fmt.Sprintf("%s/%s/%s/%s", plan.identity.TenantID, plan.identity.BusinessID, plan.identity.StrategyID, digest))
				}
			}
		}
		settled.Records[plan.identity] = kept
	}
	return settled, withheld
}

// recordOf is a series' record of the period over the stream's record, when it carried one, and the aggregate path's
// points of it: ordered by event time, the stream's first on a tie; the first to cross a level of held, else the last.
// The aggregate path's point of the second the stream's point fell in is the stream's point read again - a point of
// the aggregate path is timed at the end of its second, t for (t - 1 s, t] - and is dropped.
func recordOf(held HeldPlan, streamedRecord PeriodRecord, streamed bool, points []realtimeinput.Point) PeriodRecord {
	type candidate struct {
		point   realtimeinput.Point
		crossed []bool
		stream  bool
	}
	candidates := make([]candidate, 0, len(points)+1)
	if streamed {
		candidates = append(candidates, candidate{point: streamedRecord.Point, crossed: streamedRecord.Crossed, stream: true})
	}
	for _, point := range points {
		if streamed && point.EventTimeMs-1000 < streamedRecord.Point.EventTimeMs && streamedRecord.Point.EventTimeMs <= point.EventTimeMs {
			continue
		}
		candidates = append(candidates, candidate{point: point})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].point.EventTimeMs != candidates[j].point.EventTimeMs {
			return candidates[i].point.EventTimeMs < candidates[j].point.EventTimeMs
		}
		return candidates[i].stream && !candidates[j].stream
	})
	for index := range candidates {
		if candidates[index].stream {
			continue
		}
		crossed, err := held.Judge.Crossed(context.Background(), candidates[index].point.Value)
		if err != nil || len(crossed) != held.Levels {
			crossed = make([]bool, held.Levels)
		}
		candidates[index].crossed = crossed
	}
	chosen := candidates[len(candidates)-1]
	for _, candidate := range candidates {
		if slices.Contains(candidate.crossed, true) {
			chosen = candidate
			break
		}
	}
	point := chosen.point
	point.Labels = slices.Clone(point.Labels)
	return PeriodRecord{Point: point, Crossed: slices.Clone(chosen.crossed)}
}

// labelOf is the value of point's label key, empty for a label it does not have, as the stream reads it.
func labelOf(point realtimeinput.Point, key string) string {
	for _, label := range point.Labels {
		if label.Name == key {
			return label.Value
		}
	}
	return ""
}

// KeepsSeries lets a VM read discard a different piece's series before
// charging its labels and samples to the shared missed-read allowance.
func (group RealtimeGroupRef) KeepsSeries(point realtimeinput.Point) bool {
	return group.seriesFacts == nil || inPiece(*group.seriesFacts, execution.ShardOf(group.seriesFacts.Shard), point)
}

func inPiece(facts execution.QueryPlanFacts, shard execution.ShardRef, point realtimeinput.Point) bool {
	// A salt query already asks only for its salts. The query service
	// may drop bk_salt when it only filters by it.
	if shard.Dimension == "" || shard.Dimension == execution.SaltDimension {
		return true
	}
	digest, err := PointSeriesDigest(facts, point)
	return err == nil && execution.SeriesHashPiece(digest, shard.Count) == shard.Index
}
