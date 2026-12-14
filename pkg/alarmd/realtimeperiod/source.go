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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// DeferralStep is how long a period past the earliest it may close by its
// watermark, and not closed, waits before it is asked again: a partition
// behind by more than L, common enough, holds it until it catches up or the
// clock closes it, at most Lmax / DeferralStep = 12 asks a period (016 B3).
const DeferralStep = 5 * time.Second

// minReadyDelay is the settling wait the period's delivery is configured
// with: none to speak of, the period source having judged its readiness by
// the watermark before it hands the period on.
const minReadyDelay = time.Millisecond

// The domains of a period's delivery proof and of its PARTIAL evidence.
const (
	periodDeliveryDomain = "alarmd-realtime-period-delivery-v1"
	periodEvidenceDomain = "alarmd-realtime-period-partial-v1"
)

// SourceConfig is what the period source reads beside its buckets.
type SourceConfig struct {
	// Plans resolves a Slot's frozen Plans.
	Plans access.FrozenPlanSource
	// Progress is how far the topics' readers have read their partitions.
	Progress TopicProgress
	// Access is what the period's delivery runs under, the polled source's
	// own: its admission, its superseded-identity sink and its observers.
	// Its readiness delay, lookback and live reserve are the period
	// source's: the least, none and none - readiness is the watermark's,
	// and the period is no query the lookback reads again.
	Access access.Config
	// Now defaults to time.Now.
	Now func() time.Time
	// ObserveNotHeld hears each Slot read at its period's clock close with
	// its Query Group's buckets still not held here, which it reads
	// unavailable (RealtimeNotHeldDetail). Optional.
	ObserveNotHeld func(execution.QueryGroupIdentity)
	// Holdings is the runtime holding the groups' buckets: shown each realtime Slot's frozen Plan, and asked why a group
	// not held was refused. Nil shows nothing and reads no group refused.
	Holdings Holdings
	// ObserveRefused hears each Slot read at once unavailable for its group's holding refused, by the refusal's detail.
	// Optional.
	ObserveRefused func(queryGroup execution.QueryGroupIdentity, detail string)
	// ObservePeriod hears each period as it is handed over, once a period:
	// a Slot read again does not hear it twice. It is the period's one line,
	// in place of one a Plan (016 B3). Optional.
	ObservePeriod func(PeriodFacts)
	// Channels is what the channel records say of the period's items: a
	// Plan detecting no-data whose item's channel has not taken effect, or
	// cannot be read, withholds its no-data this period
	// (execution.ProviderRouteFacts.NoDataWithheld).
	Channels ChannelStates
	// Crosscheck asks the aggregate path of a period read whole whether its
	// channel's silence is the data's (016 B4). Nil asks nothing.
	Crosscheck ChannelCrosscheck
}

// How a period closed (PeriodFacts.ClosedBy).
const (
	ClosedByWatermark = "watermark"
	ClosedByClock     = "clock"
)

// ClosedByValues is the closed set of how a period closes (PeriodFacts.ClosedBy).
func ClosedByValues() []string { return []string{ClosedByWatermark, ClosedByClock} }

// PeriodPartialReasons is the closed set of the reasons a period is read PARTIAL by (PeriodFacts.PartialPlans): its
// group's, the buckets' and the crosscheck's for every Plan of it, and a Plan's own.
func PeriodPartialReasons() []string {
	return []string{PeriodPartialOverQuota, PeriodPartialPlanChanged, PeriodPartialPlanAdded, PeriodPartialClosedByClock,
		PeriodPartialCoverageGap, PeriodPartialDecodeFailed, PeriodPartialPhaseNotOKVMPresent, PeriodPartialTopicSilentVMPresent,
		PeriodPartialCrosscheckFailed}
}

// PeriodFacts is a period as the period source handed it over: its group
// and start, how it closed, how many Plans read it and how many series they
// read in all, and how many of those Plans read it PARTIAL, by the first
// reason each does - the group's for every Plan when the group reads it
// PARTIAL, else each Plan's own.
type PeriodFacts struct {
	QueryGroup   execution.QueryGroupIdentity
	PeriodStart  int64
	ClosedBy     string
	Plans        int
	Series       int
	PartialPlans map[string]int
	// NoDataWithheld is how many Plans withhold their no-data this period,
	// by reason (execution.NoDataWithheldReasons).
	NoDataWithheld map[string]int
	// DimensionsConflict is how many of Series are of a point two of whose
	// labels are one dimension under its Plan's query (ErrDimensionsConflict):
	// no record says which series it is, and its Slot leaves it out.
	DimensionsConflict int
	// LatestCreateTimeMs is the latest Kafka timestamp of the period's points
	// (PeriodInput.LatestCreateTimeMs), HandedOverAt when the period was
	// handed over: the close path's latency is the one less the other.
	LatestCreateTimeMs int64
	HandedOverAt       time.Time
}

// The paths an input-to-event latency is counted on (016 B8 section 4): an
// early event as it is written, and a period as it is handed over to its
// Slot.
const (
	LatencyEarly = "early"
	LatencyClose = "close"
)

// LatencyPaths is the closed set of the paths a latency is counted on.
func LatencyPaths() []string { return []string{LatencyEarly, LatencyClose} }

// RealtimeNotHeldDetail is the route detail of a realtime Slot read with its
// group's buckets not held: no transport, status or response kind, so the
// worker files it under no backend failure and the query cooldown does not
// count it (016 B3).
const RealtimeNotHeldDetail = "realtime=not_held"

// The route details of a realtime Slot whose group's holding was refused, beside RealtimeNotHeldDetail: the worker is
// configured to read no realtime input, the cluster the group's channel names is not one it is configured with, or
// the group's frozen Plan cannot be held. Such a Slot is read at once, unavailable, rather than deferred until its
// period would close by the clock: nothing comes of the wait, and the Slot's line says why.
const (
	RealtimeInputUnconfiguredDetail   = "realtime=input_unconfigured"
	RealtimeClusterUnconfiguredDetail = "realtime=cluster_unconfigured"
	RealtimeHoldRefusedDetail         = "realtime=hold_refused"
)

// RefusalDetails is the closed set of the details a holding is refused by.
func RefusalDetails() []string {
	return []string{RealtimeInputUnconfiguredDetail, RealtimeClusterUnconfiguredDetail, RealtimeHoldRefusedDetail}
}

// Source is a realtime Query Group's query execution source (016 B3): it
// judges by the watermark whether the Slot's period may close, hands the
// period over from the buckets once, and delivers it through an access
// source of its own, each Plan's records through the physical query of
// that Plan, so admission, delivery proofs and completions are the polled
// path's code.
type Source struct {
	buckets *PeriodBuckets
	config  SourceConfig
	now     func() time.Time
	mu      sync.Mutex
	// heard is the latest period of each group ObservePeriod heard, and
	// checked the latest the crosscheck was asked of.
	heard   map[execution.QueryGroupIdentity]int64
	checked map[execution.QueryGroupIdentity]crosscheckEntry
}

// crosscheckEntry is what the crosscheck said of a group's period: whether
// it asked to be asked again, and its conclusion once it gave one.
type crosscheckEntry struct {
	start     int64
	deferred  bool
	concluded bool
	reasons   map[string]string
}

// NewSource is the period source of buckets.
func NewSource(buckets *PeriodBuckets, config SourceConfig) (*Source, error) {
	if buckets == nil || config.Plans == nil || config.Progress == nil || config.Channels == nil {
		return nil, errors.New("alarmd realtimeperiod: a period source needs its buckets, frozen Plans, topic progress and channels")
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &Source{buckets: buckets, config: config, now: now, heard: make(map[execution.QueryGroupIdentity]int64),
		checked: make(map[execution.QueryGroupIdentity]crosscheckEntry)}, nil
}

// Release forgets what the source remembers of a group its buckets let go
// of: the period it last heard and the crosscheck it last asked. B6 calls
// it where it releases the group's buckets.
func (source *Source) Release(queryGroup execution.QueryGroupIdentity) {
	source.mu.Lock()
	defer source.mu.Unlock()
	delete(source.heard, queryGroup)
	delete(source.checked, queryGroup)
}

// Execute reads the Slot's period: deferred while it may not close; once it
// may, handed over from the buckets - the periods before it let go of, their
// Slots done, as a Query Group's Slots run in turn - and delivered through
// an access source over it.
func (source *Source) Execute(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	if consumer == nil {
		return execution.QueryExecutionCompletion{}, errors.New("alarmd realtimeperiod: a consumer is required")
	}
	if err := request.Validate(); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if request.Operation == execution.OperationSupplement {
		return execution.QueryExecutionCompletion{}, errors.New("alarmd realtimeperiod: a realtime Query Group is read from its periods and never supplemented")
	}
	frozen, err := source.config.Plans.ResolveFrozenPlan(ctx, request.Contract)
	if err != nil {
		return execution.QueryExecutionCompletion{}, fmt.Errorf("alarmd realtimeperiod: resolve frozen plan: %w", err)
	}
	period, err := slotPeriod(request.Contract, frozen)
	if err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	now := source.now()
	queryGroup := request.Contract.Slot.QueryGroup
	// Shown as it is read, deferred or not: a group held for other Plans than these is held again for them, and the
	// Slot after reads its period by them.
	if source.config.Holdings != nil {
		source.config.Holdings.SlotFrozen(ctx, queryGroup, request.Contract, frozen)
	}
	// The group's own: one taken over is not caught up until its catch-up has read up to where it registered.
	partitions, known := source.config.Progress.Progress(queryGroup, period.input.Cluster, period.input.Topic)
	closing := PeriodClosing(partitions, known, period.start, now)
	if source.buckets.group(queryGroup) == nil {
		return source.notHeld(ctx, request, consumer, frozen, period, closing, now)
	}
	if !closing.Closed {
		return execution.QueryExecutionCompletion{}, notClosed(period, closing, partitions, known, now)
	}
	source.buckets.Commit(queryGroup, period.start-execution.RealtimePeriodSeconds)
	input, held := source.buckets.Take(queryGroup, period.start)
	if !held {
		// Let go of between the two reads.
		return source.notHeld(ctx, request, consumer, frozen, period, closing, now)
	}
	// The group's first reason, as each layer keeps: a share taken while the
	// period was open, then how it closed.
	partial := input.Partial
	if partial == "" {
		partial = closing.Partial
	}
	if partial == "" && source.config.Crosscheck != nil {
		reasons, err := source.crosscheck(ctx, queryGroup, period, partitions, known, now)
		if err != nil {
			return execution.QueryExecutionCompletion{}, err
		}
		input.PlanPartial = source.withCrosscheck(queryGroup, period, input.PlanPartial, reasons)
	}
	withheld := source.noDataWithheld(ctx, frozen, period, now)
	source.observePeriod(queryGroup, period, closing, input, partial, withheld, now)
	provider := &periodProvider{queryGroup: queryGroup, input: input, partial: partial, plans: period.plans, withheld: withheld,
		receivedAt: now.Unix()}
	return source.deliver(ctx, request, consumer, frozen, provider)
}

// DeliverEarly delivers to consumer point - the first of its series in its
// period to cross a Level of its Plan - as the period's Slot of contractRef,
// frozen, delivers its records: through access, by the period's own
// provider, the point's record alone in its Plan's physical query and every
// query whole. The early judgement of the point reads it as the Slot reads
// the period as it closes - its record, bindings and host overlay (016 B5
// 4b; section 6, cell 10).
func (source *Source) DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan,
	point EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	period, err := slotPeriod(contractRef, frozen)
	if err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	if period.start != point.PeriodStart || contractRef.Slot.QueryGroup != point.QueryGroup {
		return execution.QueryExecutionCompletion{}, fmt.Errorf("alarmd realtimeperiod: the Slot of %s at %d reads another period than the point's, %d",
			contractRef.Slot.QueryGroup, contractRef.Slot.EvaluationTime, point.PeriodStart)
	}
	input := PeriodInput{Start: period.start,
		Records: map[execution.PlanIdentity][]PeriodRecord{point.Plan: {{Point: point.Point, Crossed: point.Crossed}}}}
	provider := &periodProvider{queryGroup: point.QueryGroup, input: input, plans: period.plans, receivedAt: source.now().Unix()}
	request := execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}
	return source.deliver(ctx, request, consumer, frozen, provider)
}

// crosscheck is what the crosscheck says of a period the group reads whole,
// by metric, asked once a period: a conclusion is kept, and a retry asked is
// honoured once - the period deferred to it - while a second one, or one not
// after now, reads every metric PeriodPartialCrosscheckFailed.
func (source *Source) crosscheck(ctx context.Context, queryGroup execution.QueryGroupIdentity, period closingPeriod,
	partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (map[string]string, error) {
	source.mu.Lock()
	entry := source.checked[queryGroup]
	if entry.start != period.start {
		entry = crosscheckEntry{start: period.start}
	}
	source.mu.Unlock()
	if entry.concluded {
		return entry.reasons, nil
	}
	metrics := source.metricsOf(queryGroup, period)
	reasons, retryAt := source.config.Crosscheck.PeriodPartial(ctx, period.group, metrics, period.start, partitions, known, now)
	if !retryAt.IsZero() {
		if !entry.deferred && retryAt.After(now) {
			entry.deferred = true
			source.keepCrosscheck(queryGroup, entry)
			return nil, &notClosedError{readyAt: retryAt, facts: observability.ReadinessDeferralFacts{Requirement: string(period.requirement),
				ReadyAtUnixMilli: retryAt.UnixMilli(), Basis: observability.ReadinessBasisRealtimeCrosscheck, WaitingPartition: -1}}
		}
		reasons = make(map[string]string, len(metrics))
		for _, metric := range metrics {
			reasons[metric] = PeriodPartialCrosscheckFailed
		}
	}
	entry.concluded, entry.reasons = true, reasons
	source.keepCrosscheck(queryGroup, entry)
	return reasons, nil
}

func (source *Source) keepCrosscheck(queryGroup execution.QueryGroupIdentity, entry crosscheckEntry) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.checked[queryGroup] = entry
}

// metricsOf is the metrics the period's Plans read, as the buckets hold
// them, in name order, each once.
func (source *Source) metricsOf(queryGroup execution.QueryGroupIdentity, period closingPeriod) []string {
	seen := make(map[string]bool, len(period.plans))
	metrics := make([]string, 0, len(period.plans))
	for _, plan := range period.plans {
		if metric := source.buckets.metricOf(queryGroup, plan); metric != "" && !seen[metric] {
			seen[metric] = true
			metrics = append(metrics, metric)
		}
	}
	sort.Strings(metrics)
	return metrics
}

// withCrosscheck is the Plans' own reasons with the crosscheck's: a Plan
// with none takes its metric's, a Plan with one keeps it. The period's own
// map is left as it is: what the buckets keep, their callers do not change.
func (source *Source) withCrosscheck(queryGroup execution.QueryGroupIdentity, period closingPeriod, own map[execution.PlanIdentity]string,
	reasons map[string]string) map[execution.PlanIdentity]string {
	merged := make(map[execution.PlanIdentity]string, len(own))
	for plan, reason := range own {
		merged[plan] = reason
	}
	for _, plan := range period.plans {
		if merged[plan] != "" {
			continue
		}
		if reason := reasons[source.buckets.metricOf(queryGroup, plan)]; reason != "" {
			merged[plan] = reason
		}
	}
	return merged
}

// observePeriod hears the period handed over, the first time it is: how it
// closed, its Plans, their series and their PARTIAL readings.
func (source *Source) observePeriod(queryGroup execution.QueryGroupIdentity, period closingPeriod, closing Closing, input PeriodInput,
	partial string, withheld map[execution.PlanIdentity]string, now time.Time) {
	if source.config.ObservePeriod == nil {
		return
	}
	source.mu.Lock()
	latest, heard := source.heard[queryGroup]
	if heard && period.start <= latest {
		source.mu.Unlock()
		return
	}
	source.heard[queryGroup] = period.start
	source.mu.Unlock()
	facts := PeriodFacts{QueryGroup: queryGroup, PeriodStart: period.start, ClosedBy: ClosedByWatermark, Plans: len(period.plans),
		LatestCreateTimeMs: input.LatestCreateTimeMs, HandedOverAt: now}
	if closing.Partial == PeriodPartialClosedByClock {
		facts.ClosedBy = ClosedByClock
	}
	for _, plan := range period.plans {
		facts.Series += len(input.Records[plan])
		// By the dimensions the Plan's query names - the ones its records
		// are delivered with - so the points counted are the ones left out.
		for _, record := range input.Records[plan] {
			if _, err := PointDimensions(period.facts[plan], record.Point); errors.Is(err, ErrDimensionsConflict) {
				facts.DimensionsConflict++
			}
		}
		reason := partial
		if reason == "" {
			reason = input.PlanPartial[plan]
		}
		if reason != "" {
			if facts.PartialPlans == nil {
				facts.PartialPlans = make(map[string]int)
			}
			facts.PartialPlans[reason]++
		}
	}
	for _, reason := range withheld {
		if facts.NoDataWithheld == nil {
			facts.NoDataWithheld = make(map[string]int)
		}
		facts.NoDataWithheld[reason]++
	}
	source.config.ObservePeriod(facts)
}

// noDataWithheld is, by Plan, why each of the period's Plans that detect
// no-data withholds it this period: its item's channel not in effect -
// not applied, or applied less than the grace ago - or its table's record
// not read. The table's items are asked together, once.
func (source *Source) noDataWithheld(ctx context.Context, frozen access.FrozenPlan, period closingPeriod,
	now time.Time) map[execution.PlanIdentity]string {
	var items []contract.RealtimeItemKey
	detecting := make(map[contract.RealtimeItemKey]execution.PlanIdentity)
	for _, due := range frozen.DuePlans {
		if due.CompiledPlan.NoData() == nil || due.RealtimeItem == nil {
			continue
		}
		items = append(items, *due.RealtimeItem)
		detecting[*due.RealtimeItem] = due.Identity
	}
	if len(items) == 0 {
		return nil
	}
	from, err := source.config.Channels.NoDataFrom(ctx, period.group.TenantID, period.group.ResultTableID, items)
	withheld := make(map[execution.PlanIdentity]string, len(items))
	for item, plan := range detecting {
		switch at, effective := from[item]; {
		case err != nil:
			withheld[plan] = execution.NoDataWithheldRealtimeChannelUnread
		case !effective || at > now.UnixMilli():
			withheld[plan] = execution.NoDataWithheldRealtimeChannelPending
		}
	}
	return withheld
}

// deliver runs the Slot's read through an access source of its own over
// provider.
func (source *Source) deliver(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer,
	frozen access.FrozenPlan, provider execution.QueryProvider) (execution.QueryExecutionCompletion, error) {
	config := source.config.Access
	config.MinReadyDelay, config.Lookback, config.LiveReserve, config.Now = minReadyDelay, nil, nil, source.now
	// A realtime Slot reads its period's points, not VM: no salt switchover biases them.
	config.PlanSkips = nil
	// The watermark said the period may be read: no settling wait, nor a
	// read hold the group took from the polled group it took its Plans from.
	config.ReadinessJudged = true
	delivery, err := access.NewSource(frozenPlan{plan: frozen}, provider, unlimitedPermits{}, config)
	if err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	return delivery.Execute(ctx, request, consumer)
}

// notHeld reads a Slot whose group's buckets are not held here: a Slot of a
// group taken over or restarted arrives before its reader does, so it is
// asked again a step on until its period would close by the clock; read
// then, its period is unavailable (RealtimeNotHeldDetail), heard. A Slot of a
// group whose holding was refused is read at once, unavailable by the
// refusal's detail.
func (source *Source) notHeld(ctx context.Context, request execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer,
	frozen access.FrozenPlan, period closingPeriod, closing Closing, now time.Time) (execution.QueryExecutionCompletion, error) {
	// A group whose holding was refused is read at once by why: no wait holds it.
	if source.config.Holdings != nil {
		if detail, refused := source.config.Holdings.Refusal(request.Contract.Slot.QueryGroup); refused {
			if source.config.ObserveRefused != nil {
				source.config.ObserveRefused(request.Contract.Slot.QueryGroup, detail)
			}
			return source.deliver(ctx, request, consumer, frozen, unheldProvider{detail: detail})
		}
	}
	if now.Before(closing.ByClock) {
		readyAt := now.Add(DeferralStep)
		if closing.ByClock.Before(readyAt) {
			readyAt = closing.ByClock
		}
		return execution.QueryExecutionCompletion{}, &notClosedError{readyAt: readyAt, facts: observability.ReadinessDeferralFacts{
			Requirement: string(period.requirement), ReadyAtUnixMilli: readyAt.UnixMilli(), Basis: observability.ReadinessBasisRealtimeNotHeld,
			WaitingPartition: -1}}
	}
	if source.config.ObserveNotHeld != nil {
		source.config.ObserveNotHeld(request.Contract.Slot.QueryGroup)
	}
	return source.deliver(ctx, request, consumer, frozen, unheldProvider{detail: RealtimeNotHeldDetail})
}

// unheldProvider answers every physical query of a period whose group's
// buckets are not held: unavailable, under detail - RealtimeNotHeldDetail,
// or why its holding was refused.
type unheldProvider struct{ detail string }

func (provider unheldProvider) Execute(_ context.Context, attempt execution.QueryAttempt, _ execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	return execution.ProviderCompletion{
		Ref:           execution.ProviderResultRef(string(attempt.Spec.Digest) + ":" + strconv.FormatUint(uint64(attempt.AttemptNo), 10)),
		PhysicalQuery: attempt.Spec.Digest, Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown,
		RouteFacts: execution.ProviderRouteFacts{Attempts: []execution.RouteAttemptFact{{AttemptNo: attempt.AttemptNo,
			Result: execution.RouteAttemptFailed, ReasonCode: execution.ReasonCode(contract.ReasonQueryUnavailable),
			Detail: provider.detail}}},
	}, nil
}

// closingPeriod is the period a realtime Slot reads: its start, the
// requirement it is read for, the input it is of, and the Plan each item
// it is read for is.
type closingPeriod struct {
	start       int64
	requirement execution.RequirementID
	input       execution.RealtimeInputFacts
	plans       map[contract.RealtimeItemKey]execution.PlanIdentity
	// facts is each due Plan's query facts, as its physical query reads the
	// period by them (access requirementUnits): what its records'
	// dimensions are named by.
	facts map[execution.PlanIdentity]execution.QueryPlanFacts
	// group is the group as the crosscheck asks of it.
	group RealtimeGroupRef
}

// PeriodStart is the start, in Unix seconds, of the period a realtime Slot
// at evaluation reads by requirement: its window, which begins its query
// delay and a period before the evaluation time, one whole period on the
// minute. A group's uncommittedFrom (PeriodBuckets.Hold) is the PeriodStart
// of its Progress' next Slot: the evaluation time itself is a period and
// the delay later, and the period it reads would replay as skipped.
func PeriodStart(requirement execution.DataRequirement, evaluation execution.EvaluationTime) (int64, error) {
	window := requirement.AbsoluteWindow(evaluation)
	if window.End-window.Start != execution.RealtimePeriodSeconds || window.Start%execution.RealtimePeriodSeconds != 0 {
		return 0, fmt.Errorf("alarmd realtimeperiod: requirement %s reads [%d, %d), not one period on the minute",
			requirement.RequirementID, window.Start, window.End)
	}
	return window.Start, nil
}

// SlotOfPeriod is the evaluation time of the realtime Slot that reads, by requirement, the period starting at
// periodStart in Unix seconds: PeriodStart's inverse, the Slot a point of that period is judged early with and whose
// frozen Plan it is judged by (016 B5, B6). A period not on the minute, or a requirement that does not read one whole
// period, is refused as PeriodStart refuses it.
func SlotOfPeriod(requirement execution.DataRequirement, periodStart int64) (execution.EvaluationTime, error) {
	evaluation := execution.EvaluationTime(periodStart - requirement.RelativeWindow.StartOffsetSeconds)
	// The window PeriodStart reads at evaluation begins at periodStart by construction; what it checks is that it is one
	// whole period on the minute.
	if _, err := PeriodStart(requirement, evaluation); err != nil {
		return 0, err
	}
	return evaluation, nil
}

// ErrPeriodSlotMoved is FrozenPlanOfPeriod finding the Slot its period is read by move between its two asks: the
// delay of the frozen Plan changed in between, and the point's Plan with it.
var ErrPeriodSlotMoved = errors.New("alarmd realtimeperiod: the Slot a period is read by moved between two asks")

// FrozenPlanAt is the Plans a Query Group's Slot at an evaluation time will be frozen with, asked ahead of it
// (the worker bundle's FrozenPlanAt, bound to one Query Group).
type FrozenPlanAt func(context.Context, execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error)

// FrozenPlanOfPeriod is the Slot that reads the period starting at periodStart and the Plans it will be frozen with,
// for a point of the period judged ahead of it (016 B5): the Slot is told by the frozen Plan's own requirement
// (SlotOfPeriod), and the requirement by the frozen Plan, so it is asked first at the Slot a period without delay is
// read by, and again at the Slot its requirement names when that is another. The two disagreeing - the delay moved
// between them - is ErrPeriodSlotMoved; a frozen Plan with no realtime requirement is another error.
func FrozenPlanOfPeriod(ctx context.Context, frozenPlanAt FrozenPlanAt, periodStart int64) (execution.EvaluationTime,
	execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
	guess := execution.EvaluationTime(periodStart + execution.RealtimePeriodSeconds)
	contract, frozen, err := frozenPlanAt(ctx, guess)
	if err != nil {
		return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	slot, err := slotOfFrozenPeriod(frozen, periodStart)
	if err != nil {
		return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	if slot == guess {
		return guess, contract, frozen, nil
	}
	if contract, frozen, err = frozenPlanAt(ctx, slot); err != nil {
		return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	again, err := slotOfFrozenPeriod(frozen, periodStart)
	if err != nil {
		return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, err
	}
	if again != slot {
		return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, fmt.Errorf("%w: read at %d, then at %d", ErrPeriodSlotMoved, slot, again)
	}
	return slot, contract, frozen, nil
}

// slotOfFrozenPeriod is the Slot the period starting at periodStart is read by, as frozen's realtime requirement - its
// PRIMARY requirement read from a realtime input - names it.
func slotOfFrozenPeriod(frozen access.FrozenPlan, periodStart int64) (execution.EvaluationTime, error) {
	for _, requirement := range frozen.Requirements {
		if facts, found := frozen.QueryFacts[requirement.LogicalQueryRef]; found && requirement.Role == execution.InputRolePrimary &&
			facts.Provider == execution.ProviderRealtime {
			return SlotOfPeriod(requirement, periodStart)
		}
	}
	return 0, errors.New("alarmd realtimeperiod: the frozen Plan reads no realtime input")
}

// slotPeriod is the period the frozen Slot reads: one whole period on the
// minute (the buckets cut periods there), of one realtime input, its
// requirements all PRIMARY - a realtime Plan reads its period alone - and
// every due Plan frozen with its item. Anything else is refused by name
// rather than read as an empty period.
func slotPeriod(contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) (closingPeriod, error) {
	if len(frozen.Requirements) == 0 {
		return closingPeriod{}, errors.New("alarmd realtimeperiod: a realtime Slot is frozen with no requirement")
	}
	period := closingPeriod{plans: make(map[contract.RealtimeItemKey]execution.PlanIdentity, len(frozen.DuePlans)),
		facts: make(map[execution.PlanIdentity]execution.QueryPlanFacts, len(frozen.DuePlans))}
	for index, requirement := range frozen.Requirements {
		facts, found := frozen.QueryFacts[requirement.LogicalQueryRef]
		switch {
		case !found || facts.Provider != execution.ProviderRealtime || facts.Realtime == nil:
			return closingPeriod{}, fmt.Errorf("alarmd realtimeperiod: requirement %s is not read from a realtime input", requirement.RequirementID)
		case requirement.Role != execution.InputRolePrimary:
			return closingPeriod{}, fmt.Errorf("alarmd realtimeperiod: requirement %s is %s, and a realtime Plan reads its period alone",
				requirement.RequirementID, requirement.Role)
		}
		start, err := PeriodStart(requirement, contractRef.Slot.EvaluationTime)
		if err != nil {
			return closingPeriod{}, err
		}
		if index > 0 && (start != period.start || *facts.Realtime != period.input) {
			return closingPeriod{}, errors.New("alarmd realtimeperiod: the requirements of a realtime Slot read one period of one input")
		}
		period.start, period.requirement, period.input = start, requirement.RequirementID, *facts.Realtime
		for _, consumer := range requirement.Consumers {
			period.facts[consumer.Consumer.Plan] = facts
		}
		period.group = RealtimeGroupRef{QueryGroup: contractRef.Slot.QueryGroup, TenantID: facts.TenantID, BusinessID: facts.BusinessID,
			ResultTableID: facts.Realtime.ResultTableID, Cluster: facts.Realtime.Cluster, Topic: facts.Realtime.Topic,
			SpaceScope: facts.SpaceScope, GlobalBusiness: facts.GlobalBusiness, Timezone: facts.Timezone}
	}
	for _, due := range frozen.DuePlans {
		if due.RealtimeItem == nil {
			return closingPeriod{}, fmt.Errorf("alarmd realtimeperiod: realtime Plan %+v is frozen without its item", due.Identity)
		}
		period.plans[*due.RealtimeItem] = due.Identity
	}
	return period, nil
}

// notClosedError is a Slot whose period may not close yet, deferred by its
// watermark (observability.ReadinessBasisWatermark).
type notClosedError struct {
	readyAt time.Time
	facts   observability.ReadinessDeferralFacts
}

func (err *notClosedError) Error() string { return "alarmd realtimeperiod: the period has not closed" }

// ReadinessReadyAt is when the period is asked again.
func (err *notClosedError) ReadinessReadyAt() time.Time { return err.readyAt }

// ReadinessDeferral is what the period waits on.
func (err *notClosedError) ReadinessDeferral() *observability.ReadinessDeferralFacts {
	facts := err.facts
	return &facts
}

// notClosed defers a period that may not close: before the earliest it may
// by its watermark, to that instant; past it, a partition behind, a step on
// and no later than the clock closes it. Either is after now - a period not
// closed is before its clock close - so the scheduler holds the Slot rather
// than reading the deferral as a failure.
func notClosed(period closingPeriod, closing Closing, partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) error {
	readyAt := closing.NotBefore
	if !now.Before(readyAt) {
		readyAt = now.Add(DeferralStep)
		if closing.ByClock.Before(readyAt) {
			readyAt = closing.ByClock
		}
	}
	partition, watermark := waitedOn(partitions, known, now)
	return &notClosedError{readyAt: readyAt, facts: observability.ReadinessDeferralFacts{Requirement: string(period.requirement),
		ReadyAtUnixMilli: readyAt.UnixMilli(), Basis: observability.ReadinessBasisWatermark, WaitingPartition: partition,
		WatermarkUnixMilli: watermark}}
}

// periodProvider is the provider of one handed-over period: each physical
// query, one Plan's, is answered with that Plan's records.
type periodProvider struct {
	queryGroup execution.QueryGroupIdentity
	input      PeriodInput
	// partial is why the group reads the period PARTIAL, empty when it does
	// not.
	partial string
	plans   map[contract.RealtimeItemKey]execution.PlanIdentity
	// withheld is why a Plan withholds its no-data this period, by Plan.
	withheld   map[execution.PlanIdentity]string
	receivedAt int64
}

// Execute answers the Plan's physical query: a series for each of its
// records, in series order, and a completion complete unless the group or
// the Plan reads the period PARTIAL - then PARTIAL, with the realtime
// evidence.
func (provider *periodProvider) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	spec := attempt.Spec
	if spec.RealtimeItem == nil {
		return execution.ProviderCompletion{}, errors.New("alarmd realtimeperiod: a period's physical query names its item")
	}
	plan, found := provider.plans[*spec.RealtimeItem]
	if !found {
		return execution.ProviderCompletion{}, fmt.Errorf("alarmd realtimeperiod: item %+v is no due Plan's", *spec.RealtimeItem)
	}
	ref := execution.ProviderResultRef(string(spec.Digest) + ":" + strconv.FormatUint(uint64(attempt.AttemptNo), 10))
	records := provider.input.Records[plan]
	order := make([]int, len(records))
	identities := make([]string, len(records))
	for index := range records {
		order[index], identities[index] = index, records[index].Point.Identity()
	}
	// In series order, so a Slot read again delivers the same proof.
	sort.Slice(order, func(left, right int) bool { return identities[order[left]] < identities[order[right]] })
	var delivered execution.SeriesDelivery
	// The events written early for the records delivered, by the record id
	// delivered (016 B5 section 3).
	var early map[string]execution.EarlyEventFact
	for _, index := range order {
		batch, ok, err := periodSeries(spec, ref, provider.input.Start, provider.receivedAt, records[index].Point)
		if errors.Is(err, ErrDimensionsConflict) {
			// No record says which series it is. Left out, not failed on: read
			// again the Slot reads the same point. The period's line counted
			// it (observePeriod).
			continue
		}
		if err != nil {
			return execution.ProviderCompletion{}, err
		}
		if !ok {
			continue
		}
		if noted := records[index].Early; noted != nil {
			if early == nil {
				early = make(map[string]execution.EarlyEventFact)
			}
			early[batch.Dataset.Records()[0].RecordID] = execution.EarlyEventFact{EventID: noted.EventID,
				SamePoint: noted.EventTimeMs == records[index].Point.EventTimeMs}
		}
		if err := sink.ConsumeProviderSeries(ctx, batch); err != nil {
			return execution.ProviderCompletion{}, err
		}
		if delivered, err = execution.AccumulateSeriesDelivery(delivered, batch.Delivery); err != nil {
			return execution.ProviderCompletion{}, err
		}
	}
	completion := execution.ProviderCompletion{Ref: ref, PhysicalQuery: spec.Digest, Completeness: execution.CompletenessFull,
		DataState: execution.DataStateEmpty, Delivery: delivered,
		RouteFacts: execution.ProviderRouteFacts{NoDataWithheld: provider.withheld[plan], EarlyEvents: early}}
	if delivered.Series > 0 {
		completion.DataState = execution.DataStateData
	}
	reason := provider.partial
	if reason == "" {
		reason = provider.input.PlanPartial[plan]
	}
	if reason != "" {
		evidence, err := periodEvidence(provider.queryGroup, provider.input.Start, reason)
		if err != nil {
			return execution.ProviderCompletion{}, err
		}
		completion.Completeness, completion.PartialEvidence = execution.CompletenessPartial, evidence
	}
	return completion, nil
}

// ErrDimensionsConflict is two labels of a point naming one dimension under
// a query's normalization: no record of it can say which is the series'.
var ErrDimensionsConflict = errors.New("alarmd realtimeperiod: two labels of a point are one dimension")

// PointDimensions is a point's dimensions as facts' normalization names
// them: its labels under their dimension aliases, the identity fields alone
// unless its dimensions are dynamic and then all but those the contract
// excludes and the salt label (execution.SaltLabel), each value JSON-encoded -
// the
// dimensions its record carries as its period closes, and as an event is
// written early for it. Two labels naming one dimension is
// ErrDimensionsConflict.
func PointDimensions(facts execution.QueryPlanFacts, point realtimeinput.Point) (map[string]json.RawMessage, error) {
	normalization := facts.Normalization
	identityFields := make(map[string]bool, len(normalization.DatasetContract.IdentityFields))
	for _, name := range normalization.DatasetContract.IdentityFields {
		identityFields[name] = true
	}
	excluded := make(map[string]bool, len(normalization.DatasetContract.DynamicDimensionsExclude))
	for _, name := range normalization.DatasetContract.DynamicDimensionsExclude {
		excluded[name] = true
	}
	excluded[execution.SaltLabel] = true
	dimensions := make(map[string]json.RawMessage, len(point.Labels))
	for _, label := range point.Labels {
		name := label.Name
		if alias, ok := normalization.DimensionAliases[name]; ok {
			name = alias
		}
		if normalization.DatasetContract.DynamicDimensions && excluded[name] ||
			!normalization.DatasetContract.DynamicDimensions && !identityFields[name] {
			continue
		}
		if _, exists := dimensions[name]; exists {
			return nil, fmt.Errorf("%w: %s", ErrDimensionsConflict, name)
		}
		encoded, err := json.Marshal(label.Value)
		if err != nil {
			return nil, err
		}
		dimensions[name] = encoded
	}
	return dimensions, nil
}

// periodRecord is a point's record for the period starting at start, as
// the period's Slot reads it and an event written early judges it: one
// record at the period's start, its value under facts' value field, its
// dimensions PointDimensions', its identity and record id derived as a
// queried series' are (execution.DeriveSeriesIdentity), with the identity
// it was derived by. false for a value JSON has no number for: nothing
// judges it.
func periodRecord(facts execution.QueryPlanFacts, start, receivedAt int64, point realtimeinput.Point) (contract.CanonicalRecordV2,
	execution.SeriesIdentity, bool, error) {
	value := strconv.FormatFloat(point.Value, 'g', -1, 64)
	if !json.Valid([]byte(value)) {
		return contract.CanonicalRecordV2{}, execution.SeriesIdentity{}, false, nil
	}
	dimensions, err := PointDimensions(facts, point)
	if err != nil {
		return contract.CanonicalRecordV2{}, execution.SeriesIdentity{}, false, err
	}
	identity, err := execution.DeriveSeriesIdentity(facts, dimensions)
	if err != nil {
		return contract.CanonicalRecordV2{}, execution.SeriesIdentity{}, false, err
	}
	deriver, err := contract.NewRecordIDDeriverV2(identity.Encoding.Digest)
	if err != nil {
		return contract.CanonicalRecordV2{}, execution.SeriesIdentity{}, false, err
	}
	recordID, err := deriver.Derive(start)
	if err != nil {
		return contract.CanonicalRecordV2{}, execution.SeriesIdentity{}, false, err
	}
	return contract.CanonicalRecordV2{RecordID: recordID, SourceTime: start, BusinessID: facts.BusinessID,
		DimensionIdentity: contract.DimensionIdentityV2{Fields: identity.Fields, Digest: identity.Encoding.Digest},
		Values:            map[string]json.RawMessage{facts.Normalization.CanonicalValueField: json.RawMessage(value)},
		Dimensions:        dimensions, ReceivedTime: receivedAt}, identity, true, nil
}

// PointSeriesDigest is the digest of point's series as its group's facts derive it - the series identity digest its
// record carries, and its State key (016 B9 section 4).
func PointSeriesDigest(facts execution.QueryPlanFacts, point realtimeinput.Point) (string, error) {
	dimensions, err := PointDimensions(facts, point)
	if err != nil {
		return "", err
	}
	identity, err := execution.DeriveSeriesIdentity(facts, dimensions)
	if err != nil {
		return "", err
	}
	return identity.Encoding.Digest, nil
}

// periodSeries is a record's series as its physical query delivers it:
// periodRecord's record, so the series is the one its queried form would
// be. false for a value JSON has no number for: nothing judges it.
func periodSeries(spec execution.PhysicalQuerySpec, ref execution.ProviderResultRef, start, receivedAt int64,
	point realtimeinput.Point) (execution.ProviderSeriesBatch, bool, error) {
	record, identity, ok, err := periodRecord(spec.PlanFacts, start, receivedAt, point)
	if err != nil || !ok {
		return execution.ProviderSeriesBatch{}, ok, err
	}
	records := []contract.CanonicalRecordV2{record}
	digest, err := contract.DeriveSeriesRecordsDigestV2(periodDeliveryDomain, records, identity.Encoding)
	if err != nil {
		return execution.ProviderSeriesBatch{}, false, err
	}
	return execution.ProviderSeriesBatch{PhysicalQuery: spec.Digest, CompletionRef: ref, Dataset: execution.NewDatasetOfDerivedRecordIDs(records),
		Delivery: execution.SeriesDelivery{PhysicalQuery: spec.Digest, QueryRevision: spec.PlanFacts.QueryRevision, Series: 1, Records: 1,
			Digest: digest}}, true, nil
}

// periodEvidence is the PARTIAL evidence of a group's period read PARTIAL
// for reason: the kind and version the realtime threshold proof is checked
// against (execution.RealtimePointThresholdProof) - only points that did
// not arrive are missing, and the records that did will not change - over
// the group, the period and the reason.
func periodEvidence(queryGroup execution.QueryGroupIdentity, start int64, reason string) (*execution.PartialEvidence, error) {
	digest, err := contract.DeriveCanonicalDigestV2(periodEvidenceDomain, struct {
		QueryGroup  string `json:"query_group"`
		PeriodStart int64  `json:"period_start"`
		Reason      string `json:"reason"`
	}{string(queryGroup), start, reason})
	if err != nil {
		return nil, err
	}
	return &execution.PartialEvidence{Kind: execution.PartialEvidenceOmissionStable, Version: execution.RealtimePartialEvidenceVersion,
		EvidenceDigest: digest, OmissionOnly: true, ReturnedRecordsStable: true}, nil
}

// frozenPlan is the Slot's frozen Plans as the period source resolved them,
// for its delivery to read again.
type frozenPlan struct{ plan access.FrozenPlan }

func (frozen frozenPlan) ResolveFrozenPlan(context.Context, execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	return frozen.plan, nil
}

// unlimitedPermits are the permits of a period's delivery: a period is read
// from memory, and its queries take no query service's permit nor wait for
// a recovery channel. A retry, replay or probe is given the recovery permit
// its attempt is checked for, live until its deadline.
type unlimitedPermits struct{}

func (unlimitedPermits) AcquireQueryPermit(_ context.Context, slot execution.SlotIdentity, operation execution.Operation,
	deadline time.Time) (access.QueryPermit, error) {
	return periodPermit{slot: slot, operation: operation, deadline: deadline}, nil
}

func (unlimitedPermits) AcquireRecoveryChannels(context.Context, execution.SlotIdentity, execution.Operation, time.Time, int,
	func()) (access.RecoveryChannels, error) {
	return unlimitedPermits{}, nil
}

func (unlimitedPermits) Release() {}

type periodPermit struct {
	slot      execution.SlotIdentity
	operation execution.Operation
	deadline  time.Time
}

func (permit periodPermit) RecoveryPermit() *execution.RecoveryPermit {
	if permit.operation == execution.OperationNormal {
		return nil
	}
	return &execution.RecoveryPermit{PermitID: "realtime-period", Slot: permit.slot, Operation: permit.operation,
		ExpiresAtUnixMilli: permit.deadline.UnixMilli()}
}

func (periodPermit) Release() {}
