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
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// realtimeInput is the fixture group's input: one table's topic.
var realtimeInput = execution.RealtimeInputFacts{ResultTableID: "2_bkmonitor_time_series_1", Cluster: "inner", Topic: "realtime_2_1",
	SourceKind: contract.RealtimeSourceCustomReport, PeriodSeconds: execution.RealtimePeriodSeconds}

// realtimeFacts are the fixture group's facts as the control plane routes a
// REAL_TIME item: the polled normalization kept, its series identified by
// host, the topic read instead of a query.
func realtimeFacts(t *testing.T) execution.QueryPlanFacts {
	t.Helper()
	return realtimeFactsAliasing(t, nil)
}

// realtimeFactsAliasing is realtimeFacts, its labels named by aliases.
func realtimeFactsAliasing(t *testing.T, aliases map[string]string) execution.QueryPlanFacts {
	t.Helper()
	input := realtimeInput
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderRealtime, TenantID: "tenant",
		BusinessID: "2", SpaceScope: "bkcc__2", StepMillis: 60_000, AlignmentMillis: 60_000, Timezone: "UTC", Realtime: &input,
		Normalization: execution.DatasetNormalizationSpec{
			DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("a", 64), NormalizationDigest: strings.Repeat("b", 64),
				IdentityFields: []string{"host"}, SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
			SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
			SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
			ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value",
			ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: "uq-threshold-normalization-v1",
			DimensionAliases: aliases,
		}})
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

// itemOf is the realtime item the fixture Plan of strategyID judges.
func itemOf(t *testing.T, strategyID string) contract.RealtimeItemKey {
	t.Helper()
	id, err := strconv.ParseInt(strategyID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return contract.RealtimeItemKey{StrategyID: id, ItemID: 1, QueryMD5: "q" + strategyID}
}

// realtimeSlot is the fixture group's Slot evaluated at evaluation, reading
// the period [evaluation-60, evaluation), frozen as the control plane
// freezes a realtime group: each Plan with its item and the realtime
// schedule, one primary requirement of the window consumed by both Levels of
// every Plan (controlplane primaryRequirements).
func realtimeSlot(t *testing.T, evaluation execution.EvaluationTime, strategies ...string) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	return realtimeSlotDetecting(t, evaluation, nil, strategies...)
}

// realtimeSlotDetecting is realtimeSlot, the Plans of noData detecting
// no-data: absent for one period, at the warning level, by host.
func realtimeSlotDetecting(t *testing.T, evaluation execution.EvaluationTime, noData map[string]bool,
	strategies ...string) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	return realtimeSlotReading(t, evaluation, realtimeFacts(t), noData, strategies...)
}

// realtimeSlotReading is realtimeSlotDetecting, its group's input read by
// facts.
func realtimeSlotReading(t *testing.T, evaluation execution.EvaluationTime, facts execution.QueryPlanFacts, noData map[string]bool,
	strategies ...string) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	return realtimeSlotSignalled(t, evaluation, facts, noData, nil, strategies...)
}

// realtimeSlotSignalled is realtimeSlotReading, the Plans of signals of those signal types.
func realtimeSlotSignalled(t *testing.T, evaluation execution.EvaluationTime, facts execution.QueryPlanFacts, noData map[string]bool,
	signals map[string]string, strategies ...string) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	ref := execution.LogicalQueryRef(facts.QueryRevision)
	schedule := execution.DeriveScheduleSpec(execution.RealtimePeriodSeconds)
	schedule.CompletionDeadlineOffsetSeconds = execution.RealtimeCompletionDeadlineOffsetSeconds
	scheduleRevision, err := execution.DerivePlanScheduleRevision(schedule)
	if err != nil {
		t.Fatal(err)
	}
	deadline, ok := schedule.CompletionDeadlineUnixMilli(evaluation)
	if !ok {
		t.Fatal("fixture: no deadline")
	}
	requirement := execution.DataRequirement{RequirementID: "primary", DatasetName: "primary", Role: execution.InputRolePrimary,
		LogicalQueryRef: ref, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -60, EndOffsetSeconds: 0, HalfOpen: true},
		StepMillis: 60_000, AlignmentMillis: 60_000, ResultWindowPolicy: execution.ResultWindowExactHalfOpen,
		ReadinessClass: execution.ReadinessEager, RequiredColumns: []string{"host", "value"}}
	var due []execution.DuePlan
	for _, strategyID := range strategies {
		item := itemOf(t, strategyID)
		var detecting *contract.NoDataConfigV1
		if noData[strategyID] {
			detecting = &contract.NoDataConfigV1{Continuous: 1, Level: 2, AggDimension: []string{"host"}}
		}
		due = append(due, execution.DuePlan{Identity: planOf(strategyID), CompiledPlan: thresholdPlanSignalled(t, strategyID, detecting, fatalAt, warningAt, 1, nil, signals[strategyID]),
			StateGeneration: "state-v1", StateApplyEpoch: 1, ScheduleSpec: schedule, ScheduleRevision: scheduleRevision,
			CompletionDeadlineUnixMilli: deadline, RealtimeItem: &item})
		for _, level := range []uint32{1, 2} {
			requirement.Consumers = append(requirement.Consumers, execution.DataRequirementConsumer{
				Consumer:                  execution.ConsumerRef{Plan: planOf(strategyID), LevelID: level, HasLevel: true},
				ConsumerDeadlineUnixMilli: deadline, DownstreamExecutionReserveMilliSec: 5_000})
		}
	}
	requirements := []execution.DataRequirement{requirement}
	digest, err := execution.DeriveDuePlanSetDigest(due, requirements)
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: group, EvaluationTime: evaluation},
		SnapshotRevision: "snapshot-v1", QueryRevision: facts.QueryRevision, ScheduleRevision: "schedule-v1",
		ScheduleSegmentStart: evaluation - 60, DuePlanSetDigest: digest}
	return contractRef, access.FrozenPlan{DuePlans: due, Requirements: requirements,
		QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{ref: facts}}
}

// slotAt is the Slot that reads the fixture's first period.
const slotAt = execution.EvaluationTime(periodStart + 60)

type frozenPlans struct{ plan access.FrozenPlan }

func (frozen frozenPlans) ResolveFrozenPlan(context.Context, execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	return frozen.plan, nil
}

// topicProgress is the fixture topic's partitions as read: for a group of byGroup as it reads them, for any other as
// partitions are. It keeps the groups it was asked for.
type topicProgress struct {
	partitions map[int32]realtimeinput.PartitionProgress
	known      bool
	byGroup    map[execution.QueryGroupIdentity]map[int32]realtimeinput.PartitionProgress
	asked      []execution.QueryGroupIdentity
}

func (progress *topicProgress) Progress(queryGroup execution.QueryGroupIdentity, cluster, topic string) (
	map[int32]realtimeinput.PartitionProgress, bool) {
	progress.asked = append(progress.asked, queryGroup)
	if cluster != realtimeInput.Cluster || topic != realtimeInput.Topic {
		return nil, false
	}
	if partitions, own := progress.byGroup[queryGroup]; own {
		return partitions, progress.known
	}
	return progress.partitions, progress.known
}

// channelStates answers each table's ask with from, or err, and keeps the
// asks.
type channelStates struct {
	from map[contract.RealtimeItemKey]int64
	err  error
	asks [][]contract.RealtimeItemKey
}

func (states *channelStates) NoDataFrom(_ context.Context, tenant, resultTableID string,
	items []contract.RealtimeItemKey) (map[contract.RealtimeItemKey]int64, error) {
	if tenant != "tenant" || resultTableID != realtimeInput.ResultTableID {
		return nil, errors.New("fixture: another table")
	}
	states.asks = append(states.asks, append([]contract.RealtimeItemKey(nil), items...))
	return states.from, states.err
}

// everEffective is channels every item of which took effect long ago.
func everEffective() *channelStates { return &channelStates{from: allItems()} }

func allItems() map[contract.RealtimeItemKey]int64 {
	from := map[contract.RealtimeItemKey]int64{}
	for _, strategyID := range []string{"7", "8", "9"} {
		id, _ := strconv.ParseInt(strategyID, 10, 64)
		from[contract.RealtimeItemKey{StrategyID: id, ItemID: 1, QueryMD5: "q" + strategyID}] = 1
	}
	return from
}

// recordingConsumer keeps what an execution delivered, refusing a batch
// the header does not take.
type recordingConsumer struct {
	begin   int
	header  execution.InternalExecutionHeader
	batches []execution.SeriesExecutionBatch
}

func (consumer *recordingConsumer) Begin(_ context.Context, header execution.InternalExecutionHeader) error {
	consumer.begin++
	consumer.header = header
	return nil
}

func (consumer *recordingConsumer) ConsumeSeries(_ context.Context, batch execution.SeriesExecutionBatch) error {
	consumer.batches = append(consumer.batches, batch)
	return batch.Validate(consumer.header)
}

func (consumer *recordingConsumer) ResolvedTargets() execution.TargetMemberships { return nil }

func (consumer *recordingConsumer) ResolvedScopeGroups() execution.ScopeGroupMemberships { return nil }

// delivered is what the consumer was handed, by physical query, as the
// worker folds it.
func (consumer *recordingConsumer) delivered(t *testing.T) []execution.SeriesDelivery {
	t.Helper()
	byQuery := map[execution.PhysicalQueryDigest]execution.SeriesDelivery{}
	var order []execution.PhysicalQueryDigest
	for _, batch := range consumer.batches {
		current, seen := byQuery[batch.PhysicalQuery]
		if !seen {
			order = append(order, batch.PhysicalQuery)
		}
		folded, err := execution.AccumulateSeriesDelivery(current, batch.Delivery)
		if err != nil {
			t.Fatal(err)
		}
		byQuery[batch.PhysicalQuery] = folded
	}
	delivered := make([]execution.SeriesDelivery, 0, len(order))
	for _, digest := range order {
		delivered = append(delivered, byQuery[digest])
	}
	return delivered
}

// periodSource is the fixture group's period source over buckets, its topic
// read as progress says, at the clock now gives.
func periodSource(t *testing.T, buckets *realtimeperiod.PeriodBuckets, frozen access.FrozenPlan, progress *topicProgress,
	now func() time.Time) *realtimeperiod.Source {
	t.Helper()
	source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress, Channels: everEffective(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func normalRead(contractRef execution.FrozenExecutionContractRef) execution.QueryExecutionRequest {
	return execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}
}

func clockAt(seconds int64) func() time.Time {
	return func() time.Time { return time.Unix(seconds, 0) }
}

// rig is the one period source a worker has over its buckets: its Slots'
// frozen Plans resolved by their evaluation time, its clock where the case
// puts it, so what the source remembers across a group's Slots - the
// period it heard, the crosscheck it asked - is remembered.
type rig struct {
	t          *testing.T
	source     *realtimeperiod.Source
	strategies []string
	plans      map[execution.EvaluationTime]access.FrozenPlan
	contracts  map[execution.EvaluationTime]execution.FrozenExecutionContractRef
	now        atomic.Int64 // read by the permits the source waits for, too
	// facts is what the group's input is read by, realtimeFacts when nil.
	facts *execution.QueryPlanFacts
}

func newRig(t *testing.T, buckets *realtimeperiod.PeriodBuckets, progress *topicProgress, config realtimeperiod.SourceConfig,
	strategies ...string) *rig {
	t.Helper()
	r := &rig{t: t, strategies: strategies, plans: map[execution.EvaluationTime]access.FrozenPlan{},
		contracts: map[execution.EvaluationTime]execution.FrozenExecutionContractRef{}}
	config.Plans, config.Progress, config.Now = r, progress, func() time.Time { return time.Unix(r.now.Load(), 0) }
	if config.Channels == nil {
		config.Channels = everEffective()
	}
	if config.VMReader != nil && config.Permits == nil {
		// The process's query permits as the worker has them, on the rig's clock, with room to spare.
		config.Permits = flightPermits{flights: newFlights(t, func() time.Time { return time.Unix(r.now.Load(), 0) }, 8)}
	}
	source, err := realtimeperiod.NewSource(buckets, config)
	if err != nil {
		t.Fatal(err)
	}
	r.source = source
	return r
}

func (r *rig) ResolveFrozenPlan(_ context.Context, contractRef execution.FrozenExecutionContractRef) (access.FrozenPlan, error) {
	frozen, found := r.plans[contractRef.Slot.EvaluationTime]
	if !found {
		return access.FrozenPlan{}, errors.New("fixture: a Slot the case did not read")
	}
	return frozen, nil
}

// read reads the Slot evaluated at evaluation, at now.
func (r *rig) read(evaluation execution.EvaluationTime, now int64) (execution.QueryExecutionCompletion, *recordingConsumer, error) {
	r.t.Helper()
	if _, found := r.contracts[evaluation]; !found {
		if r.facts != nil {
			r.contracts[evaluation], r.plans[evaluation] = realtimeSlotReading(r.t, evaluation, *r.facts, nil, r.strategies...)
		} else {
			r.contracts[evaluation], r.plans[evaluation] = realtimeSlot(r.t, evaluation, r.strategies...)
		}
	}
	r.now.Store(now)
	consumer := &recordingConsumer{}
	completion, err := r.source.Execute(context.Background(), normalRead(r.contracts[evaluation]), consumer)
	return completion, consumer, err
}

// A period that may not close yet is deferred, by the watermark, to when it
// may: before its end and L to that instant; past it, while a partition is
// behind, a step on, and no later than the clock closes it - never to an
// instant already past. The deferral names the partition it waits on and
// that partition's watermark, and nothing is handed over: a point of the
// period is still filed.
func TestAPeriodThatMayNotCloseYetIsDeferredByItsWatermark(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	behind := time.Unix(periodStart+80, 0)
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{
		0: idle(time.Unix(periodStart+200, 0)), 3: busy(behind)}}
	for _, tc := range []struct {
		now, readyAt int64
	}{
		{periodStart + 70, periodStart + 90},
		{periodStart + 100, periodStart + 105},
		{periodStart + 147, periodStart + 150},
	} {
		consumer := &recordingConsumer{}
		_, err := periodSource(t, buckets, frozen, progress, clockAt(tc.now)).Execute(context.Background(), normalRead(contractRef), consumer)
		var deferred interface{ ReadinessReadyAt() time.Time }
		if !errors.As(err, &deferred) || !deferred.ReadinessReadyAt().Equal(time.Unix(tc.readyAt, 0)) {
			t.Fatalf("at %d: %v, want deferred to %d", tc.now, err, tc.readyAt)
		}
		var described interface {
			ReadinessDeferral() *observability.ReadinessDeferralFacts
		}
		if !errors.As(err, &described) {
			t.Fatalf("at %d: the deferral says nothing of what it waits on", tc.now)
		}
		facts := described.ReadinessDeferral()
		if facts == nil || facts.Basis != observability.ReadinessBasisWatermark || facts.WaitingPartition != 3 ||
			facts.WatermarkUnixMilli != behind.Add(-realtimeperiod.Lateness).UnixMilli() || facts.ReadyAtUnixMilli != tc.readyAt*1000 {
			t.Fatalf("at %d: deferral %+v, want partition 3 waited on at its watermark", tc.now, facts)
		}
		if consumer.begin != 0 {
			t.Fatalf("at %d: a deferred period began delivery", tc.now)
		}
	}
	if got := buckets.Add(group, []execution.PlanIdentity{planOf("7")}, at("a", 1, periodStart, 59)); got != realtimeperiod.AddAccepted {
		t.Fatalf("a point of the deferred period: %q, want accepted", got)
	}
}

// The watermark a period closes by is its own group's: the partitions as the group reads them (016 B6). A group taken
// over while the topic's reader reads ahead of it is behind the others until its catch-up has read up to where it
// registered, and its period is not closed by their watermark: it would be handed over short.
func TestAPeriodClosesByItsOwnGroupsWatermark(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))},
		byGroup: map[execution.QueryGroupIdentity]map[int32]realtimeinput.PartitionProgress{group: {0: busy(time.Unix(periodStart+20, 0))}}}
	_, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), &recordingConsumer{})
	var deferred interface{ ReadinessReadyAt() time.Time }
	if !errors.As(err, &deferred) {
		t.Fatalf("Execute() = %v, want the period not closed: its own group's partitions have not passed its end", err)
	}
	if !reflect.DeepEqual(progress.asked, []execution.QueryGroupIdentity{group}) {
		t.Fatalf("progress asked for %v, want its own group's", progress.asked)
	}
}

// A period closed by its watermark is delivered through a physical query of
// each Plan: each Plan's records alone, one a series - its first crossing,
// else its last point - at the period's start, under the series' identity
// as its queried form would have it; each query complete, and the whole a
// completion the worker takes.
func TestAClosedPeriodIsDeliveredThroughAPhysicalQueryOfEachPlan(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("a", 40, periodStart, 20), at("b", 30, periodStart, 5),
		at("b", 45, periodStart, 40))
	add(t, buckets, planOf("8"), at("a", 60, periodStart, 30))
	contractRef, frozen := realtimeSlot(t, slotAt, "7", "8")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	consumer := &recordingConsumer{}
	completion, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), consumer)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
		t.Fatalf("the completion is not one the worker takes: %v", err)
	}
	if len(completion.PhysicalQueries) != 2 {
		t.Fatalf("physical queries %+v, want one for each Plan", completion.PhysicalQueries)
	}
	for _, query := range completion.PhysicalQueries {
		if query.Completeness != execution.CompletenessFull || query.DataState != execution.DataStateData || query.PartialEvidence != nil {
			t.Fatalf("query %s: %s %s %+v, want complete with data", query.PhysicalQuery, query.Completeness, query.DataState, query.PartialEvidence)
		}
	}
	values := map[string]string{}
	for _, batch := range consumer.batches {
		plans := map[execution.PlanIdentity]bool{}
		for _, input := range batch.Inputs {
			plans[input.Consumer.Plan] = true
		}
		records := batch.Dataset.Records()
		if len(plans) != 1 || len(records) != 1 {
			t.Fatalf("batch %+v feeds %v with %d records, want one Plan, one record", batch.Delivery, plans, len(records))
		}
		record := records[0]
		var plan execution.PlanIdentity
		for plan = range plans {
		}
		host := string(record.Dimensions["host"])
		identity, err := contract.DeriveDimensionIdentityDigestV2("tenant", "2", []contract.DimensionFieldV2{{Name: "host", Value: json.RawMessage(host)}})
		if err != nil || record.DimensionIdentity.Digest != identity || record.SourceTime != periodStart {
			t.Fatalf("record %+v, want host's queried identity %s at %d (%v)", record, identity, periodStart, err)
		}
		values[plan.StrategyID+"/"+host] = string(record.Values["value"])
	}
	want := map[string]string{`7/"a"`: "95", `7/"b"`: "45", `8/"a"`: "60"}
	if len(values) != len(want) {
		t.Fatalf("records %v, want %v", values, want)
	}
	for key, value := range want {
		if values[key] != value {
			t.Fatalf("records %v, want %v", values, want)
		}
	}
}

// A period closed by the clock is read PARTIAL by every Plan of the group,
// with the evidence the realtime threshold proof is checked against: its
// kind and version, the same for each Plan's query of the one period.
func TestAPeriodClosedByTheClockIsReadPartialWithTheRealtimeEvidence(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	contractRef, frozen := realtimeSlot(t, slotAt, "7", "8")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(periodStart+40, 0))}}
	consumer := &recordingConsumer{}
	completion, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+150)).Execute(context.Background(),
		normalRead(contractRef), consumer)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
		t.Fatalf("the completion is not one the worker takes: %v", err)
	}
	proof := execution.RealtimePointThresholdProof()
	digests := map[string]bool{}
	for _, query := range completion.PhysicalQueries {
		evidence := query.PartialEvidence
		if query.Completeness != execution.CompletenessPartial || evidence.Validate() != nil || evidence.Kind != proof.EvidenceKind ||
			evidence.Version != proof.EvidenceVersion {
			t.Fatalf("query %s: %s %+v, want PARTIAL with the realtime evidence", query.PhysicalQuery, query.Completeness, evidence)
		}
		digests[evidence.EvidenceDigest] = true
	}
	if len(completion.PhysicalQueries) != 2 || len(digests) != 1 {
		t.Fatalf("queries %d, evidence digests %v, want two queries of one period's evidence", len(completion.PhysicalQueries), digests)
	}
}

// A Plan added to the group after its period began reads that period
// PARTIAL of its own, the Plan held from before reading it whole.
func TestAPlanReadingAPeriodPartialOfItsOwnIsPartialAlone(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	add(t, buckets, planOf("8"), at("a", 95, periodStart, 10))
	contractRef, frozen := realtimeSlot(t, slotAt, "7", "8")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	consumer := &recordingConsumer{}
	completion, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), consumer)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	byPlan := map[string]execution.Completeness{}
	for _, batch := range consumer.batches {
		for _, query := range completion.PhysicalQueries {
			if query.PhysicalQuery == batch.PhysicalQuery {
				byPlan[batch.Inputs[0].Consumer.Plan.StrategyID] = query.Completeness
			}
		}
	}
	if byPlan["7"] != execution.CompletenessFull || byPlan["8"] != execution.CompletenessPartial {
		t.Fatalf("completeness by Plan %v, want 7 whole and 8 PARTIAL", byPlan)
	}
}

// A Slot read again - its attempt failed - reads the same period; the next
// Slot of the group, read in turn, lets the one before it go.
func TestASlotReadAgainReadsTheSamePeriodAndTheNextLetsItGo(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("a", 20, periodStart+60, 10))
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+200, 0))}}
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	var digests []string
	for attempt := uint32(1); attempt <= 2; attempt++ {
		consumer := &recordingConsumer{}
		request := normalRead(contractRef)
		request.AttemptNo = attempt
		if _, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(), request, consumer); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if len(consumer.batches) != 1 {
			t.Fatalf("attempt %d delivered %d series, want the period's one", attempt, len(consumer.batches))
		}
		digests = append(digests, consumer.batches[0].Delivery.Digest)
	}
	if digests[0] != digests[1] {
		t.Fatalf("the Slot read again delivered %s, then %s", digests[0], digests[1])
	}
	next, nextFrozen := realtimeSlot(t, slotAt+60, "7")
	if _, err := periodSource(t, buckets, nextFrozen, progress, clockAt(periodStart+151)).Execute(context.Background(), normalRead(next),
		&recordingConsumer{}); err != nil {
		t.Fatalf("the next Slot: %v", err)
	}
	if _, kept := buckets.Take(group, periodStart); kept {
		t.Fatal("the period before the next Slot's is still kept")
	}
}

// A realtime Slot is read of one whole period on the minute and is never
// supplemented: a window off the minute, or a supplement, is refused before
// anything is delivered - and before the period is taken or the one before
// it let go: a point of the period is still filed after.
func TestAPeriodOffTheMinuteAndASupplementAreRefused(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+200, 0))}}
	contractRef, frozen := realtimeSlot(t, slotAt+30, "7")
	consumer := &recordingConsumer{}
	if _, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+200)).Execute(context.Background(), normalRead(contractRef),
		consumer); err == nil || consumer.begin != 0 {
		t.Fatalf("a period off the minute: %v, began %d, want refused", err, consumer.begin)
	}
	contractRef, frozen = realtimeSlot(t, slotAt, "7")
	request := normalRead(contractRef)
	request.Operation = execution.OperationSupplement
	if _, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+200)).Execute(context.Background(), request,
		consumer); err == nil || consumer.begin != 0 {
		t.Fatalf("a supplement: %v, began %d, want refused", err, consumer.begin)
	}
	if got := buckets.Add(group, []execution.PlanIdentity{planOf("7")}, at("a", 1, periodStart, 30)); got != realtimeperiod.AddAccepted {
		t.Fatalf("a point of the period after the supplement was refused: %q, want accepted - the period was taken", got)
	}
}

// The period a realtime Slot reads begins its query delay and a period
// before its evaluation time: the Slot at T of a Plan with a delay of 120 s
// reads [T - 180, T - 120), one with none [T - 60, T). A window that is not
// one whole period on the minute is refused by name. The period source reads
// a Slot's period by it, and a takeover holds a group's buckets from the
// one its next Slot reads (016 B6).
func TestTheSlotsPeriodBeginsItsDelayAndAPeriodBeforeItsEvaluationTime(t *testing.T) {
	window := func(start, end int64) execution.DataRequirement {
		return execution.DataRequirement{RequirementID: "primary", Role: execution.InputRolePrimary,
			RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: start, EndOffsetSeconds: end, HalfOpen: true}}
	}
	for name, cell := range map[string]struct {
		requirement execution.DataRequirement
		want        int64
	}{
		"no delay":           {window(-60, 0), periodStart},
		"a delay of 120 s":   {window(-180, -120), periodStart - 120},
		"two periods":        {window(-120, 0), 0},
		"off the minute":     {window(-90, -30), 0},
		"less than a period": {window(-30, 0), 0},
	} {
		start, err := realtimeperiod.PeriodStart(cell.requirement, slotAt)
		if cell.want == 0 {
			if err == nil {
				t.Errorf("%s: period %d, want refused", name, start)
			}
			continue
		}
		if err != nil || start != cell.want {
			t.Errorf("%s: period %d err %v, want %d", name, start, err, cell.want)
		}
	}
}

// The Slot that reads a period is the one PeriodStart says reads it: a delay and a period after the period's start, so
// the Slot of the period at s is s + 60 with no delay and s + 180 with a delay of 120 s, and the period it reads is s
// again. A period off the minute, or a requirement not reading one whole period, has no Slot (016 B5, B6).
func TestTheSlotOfAPeriodIsTheOneThatReadsIt(t *testing.T) {
	window := func(start, end int64) execution.DataRequirement {
		return execution.DataRequirement{RequirementID: "primary", Role: execution.InputRolePrimary,
			RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: start, EndOffsetSeconds: end, HalfOpen: true}}
	}
	for name, cell := range map[string]struct {
		requirement execution.DataRequirement
		want        execution.EvaluationTime
	}{
		"no delay":         {window(-60, 0), periodStart + 60},
		"a delay of 120 s": {window(-180, -120), periodStart + 180},
	} {
		slot, err := realtimeperiod.SlotOfPeriod(cell.requirement, periodStart)
		if err != nil || slot != cell.want {
			t.Errorf("%s: Slot %d err %v, want %d", name, slot, err, cell.want)
			continue
		}
		if start, err := realtimeperiod.PeriodStart(cell.requirement, slot); err != nil || start != periodStart {
			t.Errorf("%s: the Slot at %d reads the period at %d err %v, want %d", name, slot, start, err, periodStart)
		}
	}
	for name, cell := range map[string]struct {
		requirement execution.DataRequirement
		start       int64
	}{
		"a period off the minute": {window(-60, 0), periodStart + 30},
		"two periods":             {window(-120, 0), periodStart},
	} {
		if slot, err := realtimeperiod.SlotOfPeriod(cell.requirement, cell.start); err == nil {
			t.Errorf("%s: Slot %d, want refused", name, slot)
		}
	}
}

// The Slot a period is read by, and the Plans it will be frozen with, are told by the frozen Plan's own requirement:
// asked at the Slot a period without delay is read by, and again at the Slot the requirement names when that is
// another. A delay that moved between the two asks, a frozen Plan with no realtime requirement and an ask that fails
// are errors (016 B5).
func TestTheFrozenPlanOfAPeriodIsTheOneItsRequirementNames(t *testing.T) {
	facts := realtimeFacts(t)
	ref := execution.LogicalQueryRef(facts.QueryRevision)
	frozenWith := func(delay int64) access.FrozenPlan {
		return access.FrozenPlan{Requirements: []execution.DataRequirement{{RequirementID: "primary", Role: execution.InputRolePrimary,
			LogicalQueryRef: ref, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -delay - 60, EndOffsetSeconds: -delay,
				HalfOpen: true}}}, QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{ref: facts}}
	}
	// delays answers, at each Slot asked, the frozen Plan with that Slot's delay, the last for any other.
	ask := func(delays map[execution.EvaluationTime]int64, last int64) (realtimeperiod.FrozenPlanAt, *[]execution.EvaluationTime) {
		var asked []execution.EvaluationTime
		return func(_ context.Context, at execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
			asked = append(asked, at)
			delay, named := delays[at]
			if !named {
				delay = last
			}
			return execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: group, EvaluationTime: at}}, frozenWith(delay), nil
		}, &asked
	}
	for name, cell := range map[string]struct {
		delays    map[execution.EvaluationTime]int64
		last      int64
		wantSlot  execution.EvaluationTime
		wantAsked []execution.EvaluationTime
	}{
		"no delay":         {nil, 0, periodStart + 60, []execution.EvaluationTime{periodStart + 60}},
		"a delay of 120 s": {nil, 120, periodStart + 180, []execution.EvaluationTime{periodStart + 60, periodStart + 180}},
	} {
		frozenPlanAt, asked := ask(cell.delays, cell.last)
		slot, contract, frozen, err := realtimeperiod.FrozenPlanOfPeriod(context.Background(), frozenPlanAt, periodStart)
		if err != nil || slot != cell.wantSlot || contract.Slot.EvaluationTime != cell.wantSlot || len(frozen.Requirements) != 1 {
			t.Errorf("%s: Slot %d, contract at %d, err %v; want the Slot at %d and its frozen Plan", name, slot,
				contract.Slot.EvaluationTime, err, cell.wantSlot)
		}
		if !slices.Equal(*asked, cell.wantAsked) {
			t.Errorf("%s: asked at %v, want %v", name, *asked, cell.wantAsked)
		}
	}
	moved, _ := ask(map[execution.EvaluationTime]int64{periodStart + 60: 120, periodStart + 180: 60}, 0)
	if slot, _, _, err := realtimeperiod.FrozenPlanOfPeriod(context.Background(), moved, periodStart); !errors.Is(err, realtimeperiod.ErrPeriodSlotMoved) {
		t.Errorf("a delay moved between the asks: Slot %d err %v, want refused as moved", slot, err)
	}
	none := func(_ context.Context, at execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, nil
	}
	if slot, _, _, err := realtimeperiod.FrozenPlanOfPeriod(context.Background(), none, periodStart); err == nil || errors.Is(err, realtimeperiod.ErrPeriodSlotMoved) {
		t.Errorf("a frozen Plan with no realtime requirement: Slot %d err %v, want refused, not as moved", slot, err)
	}
	// A frozen Plan read from a query provider alone has no realtime requirement to name a Slot by.
	polledFacts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderUQ, ProviderRouteRef: "route",
		TenantID: "tenant", BusinessID: "2", SpaceScope: "bkcc__2", QueryList: []execution.QueryClause{{DataSource: "bkmonitor",
			TableID: "system.cpu", FieldName: "usage", ReferenceName: "a", Driver: "influxdb", TimeField: "time",
			Dimensions:      []string{"host"},
			TimeAggregation: execution.QueryFunction{Method: "avg", Position: 0, Window: "60s"}}},
		MetricMerge: "a", StepMillis: 60_000, AlignmentMillis: 60_000, Timezone: "UTC", Normalization: facts.Normalization})
	if err != nil {
		t.Fatal(err)
	}
	polledRef := execution.LogicalQueryRef(polledFacts.QueryRevision)
	polled := func(_ context.Context, at execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{Requirements: []execution.DataRequirement{{RequirementID: "primary",
			Role: execution.InputRolePrimary, LogicalQueryRef: polledRef, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -60,
				HalfOpen: true}}}, QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{polledRef: polledFacts}}, nil
	}
	if slot, _, _, err := realtimeperiod.FrozenPlanOfPeriod(context.Background(), polled, periodStart); err == nil || errors.Is(err, realtimeperiod.ErrPeriodSlotMoved) {
		t.Errorf("a frozen Plan read from a query provider alone: Slot %d err %v, want refused, not as moved", slot, err)
	}
	failing := func(context.Context, execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
		return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errors.New("redis: connection refused")
	}
	if _, _, _, err := realtimeperiod.FrozenPlanOfPeriod(context.Background(), failing, periodStart); err == nil || errors.Is(err, realtimeperiod.ErrPeriodSlotMoved) {
		t.Errorf("an ask that failed: err %v, want its error, not as moved", err)
	}
}

// A Slot of a group whose buckets are not held here yet - taken over, its
// reader not placed - is asked again a step on, by its own basis, until its
// period would close by the clock; read then, still not held, it reads its
// period unavailable under a detail of no backend failure, heard once a
// period. Held from the next period on, that period is read as any.
func TestASlotOfAGroupNotHeldYetIsDeferredThenReadUnavailable(t *testing.T) {
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+500, 0))}}
	var heard int
	source := func(contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan, now int64) *realtimeperiod.Source {
		source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress, Channels: everEffective(),
			Now: clockAt(now), ObserveNotHeld: func(queryGroup execution.QueryGroupIdentity) {
				if queryGroup == group {
					heard++
				}
			}})
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	for k := int64(0); k < 2; k++ {
		start := periodStart + 60*k
		contractRef, frozen := realtimeSlot(t, execution.EvaluationTime(start+60), "7")
		for _, tc := range []struct{ now, readyAt int64 }{{start + 91, start + 96}, {start + 147, start + 150}} {
			_, err := source(contractRef, frozen, tc.now).Execute(context.Background(), normalRead(contractRef), &recordingConsumer{})
			var deferred interface{ ReadinessReadyAt() time.Time }
			var described interface {
				ReadinessDeferral() *observability.ReadinessDeferralFacts
			}
			if !errors.As(err, &deferred) || !deferred.ReadinessReadyAt().Equal(time.Unix(tc.readyAt, 0)) || !errors.As(err, &described) ||
				described.ReadinessDeferral().Basis != observability.ReadinessBasisRealtimeNotHeld {
				t.Fatalf("period %d at %d: %v, want deferred to %d as not held", start, tc.now, err, tc.readyAt)
			}
		}
		consumer := &recordingConsumer{}
		completion, err := source(contractRef, frozen, start+150).Execute(context.Background(), normalRead(contractRef), consumer)
		if err != nil {
			t.Fatalf("period %d at its clock close: %v", start, err)
		}
		if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
			t.Fatalf("period %d: the completion is not one the worker takes: %v", start, err)
		}
		for _, query := range completion.PhysicalQueries {
			attempts := query.RouteFacts.Attempts
			if query.Completeness != execution.CompletenessUnavailable || len(attempts) == 0 ||
				attempts[len(attempts)-1].Detail != realtimeperiod.RealtimeNotHeldDetail ||
				execution.RouteDetailKind(attempts[len(attempts)-1].Detail) != "" {
				t.Fatalf("period %d: %s %+v, want unavailable as not held, of no backend's kind", start, query.Completeness, attempts)
			}
		}
		if heard != int(k)+1 {
			t.Fatalf("period %d: heard %d periods not held, want %d", start, heard, k+1)
		}
	}
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 95, periodStart+120, 10))
	contractRef, frozen := realtimeSlot(t, execution.EvaluationTime(periodStart+180), "7")
	consumer := &recordingConsumer{}
	completion, err := source(contractRef, frozen, periodStart+211).Execute(context.Background(), normalRead(contractRef), consumer)
	if err != nil || len(completion.PhysicalQueries) != 1 || completion.PhysicalQueries[0].Completeness != execution.CompletenessFull ||
		len(consumer.batches) != 1 || heard != 2 {
		t.Fatalf("the first period held: %+v (%v), %d series, heard %d", completion.PhysicalQueries, err, len(consumer.batches), heard)
	}
}

// Each period is heard once as it is handed over: how it closed, how many
// Plans read it, the series they read, and how many read it PARTIAL by
// reason - a Plan's own, or the group's for every Plan. A Slot read again
// is not heard again.
func TestEachPeriodIsHeardOnceWithItsPlansAndPartialReadings(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	if err := buckets.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 10, periodStart, 10))
	add(t, buckets, planOf("8"), at("a", 95, periodStart, 10))
	var heard []realtimeperiod.PeriodFacts
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) }}, "7", "8")
	read := func(evaluation execution.EvaluationTime, now int64) {
		t.Helper()
		if _, _, err := r.read(evaluation, now); err != nil {
			t.Fatalf("Slot %d: %v", evaluation, err)
		}
	}
	read(slotAt, periodStart+91)
	read(slotAt, periodStart+95)
	progress.partitions = map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(periodStart+50, 0))}
	read(slotAt+60, periodStart+210)
	if len(heard) != 2 {
		t.Fatalf("heard %+v, want each of the two periods once", heard)
	}
	first, second := heard[0], heard[1]
	if first.QueryGroup != group || first.PeriodStart != periodStart || first.ClosedBy != realtimeperiod.ClosedByWatermark ||
		first.Plans != 2 || first.Series != 3 || len(first.PartialPlans) != 1 || first.PartialPlans[realtimeperiod.PeriodPartialPlanAdded] != 1 {
		t.Fatalf("the first period %+v, want two Plans, three series, one read PARTIAL as added", first)
	}
	if second.PeriodStart != periodStart+60 || second.ClosedBy != realtimeperiod.ClosedByClock || second.Plans != 2 || second.Series != 0 ||
		len(second.PartialPlans) != 1 || second.PartialPlans[realtimeperiod.PeriodPartialClosedByClock] != 2 {
		t.Fatalf("the second period %+v, want both Plans reading it PARTIAL as closed by the clock", second)
	}
}

// A period handed over says the latest Kafka timestamp of its points and
// when it was handed over, the close path's latency (016 B8 section 4): of
// three points written at 10 s, 70 s and 40 s into it, the one at 70 s,
// whichever came last; a period none of whose points' timestamps is known
// says none.
func TestAPeriodHandedOverSaysTheLatestTimestampOfItsPoints(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	for index, created := range []int64{10, 70, 40} {
		point := at(string(rune('a'+index)), 10, periodStart, 10)
		point.CreateTimeMs = (periodStart + created) * 1000
		add(t, buckets, planOf("7"), point)
	}
	add(t, buckets, planOf("7"), at("a", 10, periodStart+60, 10))
	var heard []realtimeperiod.PeriodFacts
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+150, 0))}}
	r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) }}, "7")
	for _, read := range []struct {
		evaluation execution.EvaluationTime
		now        int64
	}{{slotAt, periodStart + 95}, {slotAt + 60, periodStart + 155}} {
		if _, _, err := r.read(read.evaluation, read.now); err != nil {
			t.Fatalf("Slot %d: %v", read.evaluation, err)
		}
	}
	if len(heard) != 2 {
		t.Fatalf("heard %+v, want the two periods", heard)
	}
	if heard[0].LatestCreateTimeMs != (periodStart+70)*1000 || !heard[0].HandedOverAt.Equal(time.Unix(periodStart+95, 0)) {
		t.Fatalf("the first period says %d, handed over at %v; want its points' latest timestamp, 70 s into it, and the read's clock",
			heard[0].LatestCreateTimeMs, heard[0].HandedOverAt)
	}
	if heard[1].LatestCreateTimeMs != 0 {
		t.Fatalf("the second period says %d, want none: its point's timestamp is not known", heard[1].LatestCreateTimeMs)
	}
}

// A retry or a replay of a realtime Slot read past its deadline still
// delivers its period: its budget is counted from its own arrival
// (access deriveRecoveryQueryDeadline), and its permits wait for no
// recovery channel, so it never closes as out of budget with the records in
// memory.
func TestARecoveryOfARealtimeSlotPastItsDeadlineStillDeliversItsPeriod(t *testing.T) {
	for _, operation := range []execution.Operation{execution.OperationRetry, execution.OperationReplay} {
		buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
		add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
		contractRef, frozen := realtimeSlot(t, slotAt, "7")
		progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
		pastDeadline := int64(slotAt) + execution.RealtimeCompletionDeadlineOffsetSeconds + 30
		request := normalRead(contractRef)
		request.Operation, request.AttemptNo = operation, 2
		consumer := &recordingConsumer{}
		completion, err := periodSource(t, buckets, frozen, progress, clockAt(pastDeadline)).Execute(context.Background(), request, consumer)
		if err != nil {
			t.Fatalf("%s past the deadline: %v", operation, err)
		}
		if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
			t.Fatalf("%s: the completion is not one the worker takes: %v", operation, err)
		}
		if len(completion.PhysicalQueries) != 1 || completion.PhysicalQueries[0].Completeness != execution.CompletenessFull ||
			completion.PhysicalQueries[0].DataState != execution.DataStateData || len(consumer.batches) != 1 {
			t.Fatalf("%s past the deadline: %+v with %d series, want the period's series delivered", operation,
				completion.PhysicalQueries, len(consumer.batches))
		}
	}
}

// crosscheck answers each ask of a period as answer says, by the ask's
// order, and keeps the asks.
type crosscheck struct {
	asks   []crosscheckAsk
	answer func(ask int) (map[string]string, time.Time)
}

type crosscheckAsk struct {
	group       realtimeperiod.RealtimeGroupRef
	metrics     []string
	periodStart int64
	known       bool
	partitions  int
	now         time.Time
}

func (check *crosscheck) PeriodPartial(_ context.Context, group realtimeperiod.RealtimeGroupRef, metrics []string, periodStart int64,
	partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (map[string]string, time.Time) {
	check.asks = append(check.asks, crosscheckAsk{group: group, metrics: append([]string(nil), metrics...), periodStart: periodStart,
		known: known, partitions: len(partitions), now: now})
	return check.answer(len(check.asks))
}

// memAt is a point of host's mem_usage series.
func memAt(host string, value float64, start, offset int64) realtimeinput.Point {
	point := at(host, value, start, offset)
	point.Metric = "mem_usage"
	return point
}

// crosscheckRig is the period source of buckets of Plans 7 (cpu_usage) and
// 8 (mem_usage), its crosscheck check.
func crosscheckRig(t *testing.T, buckets *realtimeperiod.PeriodBuckets, check *crosscheck, progress *topicProgress) *rig {
	t.Helper()
	return newRig(t, buckets, progress, realtimeperiod.SourceConfig{Crosscheck: check}, "7", "8")
}

func crosscheckBuckets(t *testing.T) *realtimeperiod.PeriodBuckets {
	t.Helper()
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "mem_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	add(t, buckets, planOf("8"), memAt("a", 95, periodStart, 10))
	return buckets
}

// completenessByPlan is each Plan's query's completeness, by strategy.
func completenessByPlan(completion execution.QueryExecutionCompletion, consumer *recordingConsumer) map[string]execution.Completeness {
	byPlan := map[string]execution.Completeness{}
	for _, batch := range consumer.batches {
		for _, query := range completion.PhysicalQueries {
			if query.PhysicalQuery == batch.PhysicalQuery {
				byPlan[batch.Inputs[0].Consumer.Plan.StrategyID] = query.Completeness
			}
		}
	}
	return byPlan
}

// A period the group reads whole is asked of the crosscheck once, with the
// group as its facts have it, the metrics of its Plans in name order and the
// partitions it closed by; a Plan whose metric the crosscheck gives a
// reason reads the period PARTIAL, with the realtime evidence, and the Plan
// of another metric reads it whole. Read again, the Slot asks nothing more.
func TestAPlanOfAMetricTheCrosscheckGivesAReasonReadsThePeriodPartial(t *testing.T) {
	buckets := crosscheckBuckets(t)
	check := &crosscheck{answer: func(int) (map[string]string, time.Time) {
		return map[string]string{"cpu_usage": realtimeperiod.PeriodPartialPhaseNotOKVMPresent, "mem_usage": ""}, time.Time{}
	}}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	r := crosscheckRig(t, buckets, check, progress)
	completion, consumer, err := r.read(slotAt, periodStart+91)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
		t.Fatalf("the completion is not one the worker takes: %v", err)
	}
	if got := completenessByPlan(completion, consumer); got["7"] != execution.CompletenessPartial || got["8"] != execution.CompletenessFull {
		t.Fatalf("completeness by Plan %v, want 7 PARTIAL by its metric and 8 whole", got)
	}
	for _, query := range completion.PhysicalQueries {
		if query.Completeness == execution.CompletenessPartial && query.PartialEvidence.Validate() != nil {
			t.Fatalf("a PARTIAL by the crosscheck carries %+v, want the realtime evidence", query.PartialEvidence)
		}
	}
	want := realtimeperiod.RealtimeGroupRef{QueryGroup: group, TenantID: "tenant", BusinessID: "2", ResultTableID: realtimeInput.ResultTableID,
		Cluster: realtimeInput.Cluster, Topic: realtimeInput.Topic, SpaceScope: "bkcc__2", Timezone: "UTC"}
	if len(check.asks) != 1 || check.asks[0].group != want || strings.Join(check.asks[0].metrics, ",") != "cpu_usage,mem_usage" ||
		check.asks[0].periodStart != periodStart || !check.asks[0].known || check.asks[0].partitions != 1 {
		t.Fatalf("asks %+v, want one of the group %+v over both metrics", check.asks, want)
	}
	if _, _, err := r.read(slotAt, periodStart+95); err != nil || len(check.asks) != 1 {
		t.Fatalf("read again: %v, asks %d, want no second ask", err, len(check.asks))
	}
}

// A period the group already reads PARTIAL - closed by the clock - is not
// asked of the crosscheck.
func TestAPeriodTheGroupReadsPartialIsNotCrosschecked(t *testing.T) {
	buckets := crosscheckBuckets(t)
	check := &crosscheck{answer: func(int) (map[string]string, time.Time) { return nil, time.Time{} }}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(periodStart+40, 0))}}
	if _, _, err := crosscheckRig(t, buckets, check, progress).read(slotAt, periodStart+150); err != nil || len(check.asks) != 0 {
		t.Fatalf("closed by the clock: %v, asks %d, want none", err, len(check.asks))
	}
}

// A crosscheck asking to be asked again defers the period to its retry,
// delivering nothing, by the crosscheck basis; asked then, its conclusion
// is read. Asking again a second time reads every Plan PARTIAL as the
// crosscheck failed. A Plan reading the period PARTIAL of its own keeps
// its own reason.
func TestACrosscheckDeferringIsHonouredOnceAPeriod(t *testing.T) {
	retryAt := time.Unix(periodStart+150, 0)
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	concluding := &crosscheck{answer: func(ask int) (map[string]string, time.Time) {
		if ask == 1 {
			return nil, retryAt
		}
		return map[string]string{"cpu_usage": realtimeperiod.PeriodPartialTopicSilentVMPresent}, time.Time{}
	}}
	buckets := crosscheckBuckets(t)
	concludingRig := crosscheckRig(t, buckets, concluding, progress)
	_, consumer, err := concludingRig.read(slotAt, periodStart+91)
	var deferred interface{ ReadinessReadyAt() time.Time }
	var described interface {
		ReadinessDeferral() *observability.ReadinessDeferralFacts
	}
	if !errors.As(err, &deferred) || !deferred.ReadinessReadyAt().Equal(retryAt) || !errors.As(err, &described) ||
		described.ReadinessDeferral().Basis != observability.ReadinessBasisRealtimeCrosscheck || consumer.begin != 0 {
		t.Fatalf("a deferring crosscheck: %v, began %d, want deferred to its retry", err, consumer.begin)
	}
	completion, consumer, err := concludingRig.read(slotAt, periodStart+150)
	if err != nil {
		t.Fatalf("asked again: %v", err)
	}
	if got := completenessByPlan(completion, consumer); got["7"] != execution.CompletenessPartial || got["8"] != execution.CompletenessFull ||
		len(concluding.asks) != 2 {
		t.Fatalf("concluded: %v after %d asks, want 7 PARTIAL and 8 whole after two", got, len(concluding.asks))
	}
	// It asks again each time, a little after the moment it is asked:
	// honoured once, its second ask - still in the future - reads failed.
	failing := &crosscheck{}
	failing.answer = func(int) (map[string]string, time.Time) {
		return nil, failing.asks[len(failing.asks)-1].now.Add(10 * time.Second)
	}
	buckets = crosscheckBuckets(t)
	failingRig := crosscheckRig(t, buckets, failing, progress)
	if _, _, err := failingRig.read(slotAt, periodStart+91); !errors.As(err, &deferred) {
		t.Fatalf("the first deferral: %v", err)
	}
	completion, consumer, err = failingRig.read(slotAt, periodStart+150)
	if err != nil {
		t.Fatalf("deferring again: %v", err)
	}
	if got := completenessByPlan(completion, consumer); got["7"] != execution.CompletenessPartial || got["8"] != execution.CompletenessPartial {
		t.Fatalf("deferring twice: %v, want every Plan PARTIAL as failed", got)
	}
	own := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	if err := own.Hold(group, []realtimeperiod.HeldPlan{heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "mem_usage")}, 1<<20, time.Time{}); err != nil {
		t.Fatal(err)
	}
	add(t, own, planOf("8"), memAt("a", 95, periodStart, 10))
	var heard []realtimeperiod.PeriodFacts
	contractRef, frozen := realtimeSlot(t, slotAt, "7", "8")
	source, err := realtimeperiod.NewSource(own, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress, Channels: everEffective(),
		Now: clockAt(periodStart + 91), ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) },
		Crosscheck: &crosscheck{answer: func(int) (map[string]string, time.Time) {
			return map[string]string{"mem_usage": realtimeperiod.PeriodPartialCrosscheckFailed}, time.Time{}
		}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Execute(context.Background(), normalRead(contractRef), &recordingConsumer{}); err != nil {
		t.Fatal(err)
	}
	if len(heard) != 1 || heard[0].PartialPlans[realtimeperiod.PeriodPartialPlanAdded] != 1 ||
		heard[0].PartialPlans[realtimeperiod.PeriodPartialCrosscheckFailed] != 0 {
		t.Fatalf("heard %+v, want the added Plan keeping its own reason", heard)
	}
}

// heldSlot is realtimeSlot frozen with a read hold, its Plans due that much
// later as the control plane freezes them (HeldCompletionDeadlineUnixMilli).
func heldSlot(t *testing.T, evaluation execution.EvaluationTime, holdMillis int64,
	strategies ...string) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	contractRef, frozen := realtimeSlot(t, evaluation, strategies...)
	deadline, ok := frozen.DuePlans[0].ScheduleSpec.HeldCompletionDeadlineUnixMilli(evaluation, holdMillis)
	if !ok {
		t.Fatal("fixture: no held deadline")
	}
	for index := range frozen.DuePlans {
		frozen.DuePlans[index].CompletionDeadlineUnixMilli = deadline
	}
	for index := range frozen.Requirements {
		for consumer := range frozen.Requirements[index].Consumers {
			frozen.Requirements[index].Consumers[consumer].ConsumerDeadlineUnixMilli = deadline
		}
	}
	digest, err := execution.DeriveDuePlanSetDigest(frozen.DuePlans, frozen.Requirements)
	if err != nil {
		t.Fatal(err)
	}
	contractRef.DuePlanSetDigest, contractRef.ReadHoldMillis = digest, holdMillis
	return contractRef, frozen
}

// A realtime Slot frozen with a read hold - one its group took from the
// polled group it took its Plans from - is read as its period closes by the
// watermark, not deferred again by the hold: the hold is about data still
// arriving at a queried backend, and the period source judged the period
// whole.
func TestARealtimeSlotWithAReadHoldIsReadAsItsPeriodCloses(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	contractRef, frozen := heldSlot(t, slotAt, 300_000, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	consumer := &recordingConsumer{}
	completion, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), consumer)
	if err != nil {
		t.Fatalf("a closed period of a Slot held five minutes: %v, want read now", err)
	}
	if len(completion.PhysicalQueries) != 1 || completion.PhysicalQueries[0].Completeness != execution.CompletenessFull ||
		len(consumer.batches) != 1 {
		t.Fatalf("%+v with %d series, want the period's series delivered whole", completion.PhysicalQueries, len(consumer.batches))
	}
	if completion.InPlaceWait != nil {
		t.Fatalf("the read waited in place for its hold: %+v", completion.InPlaceWait)
	}
}

// The read of a realtime Slot judged ready by its watermark runs under the
// deadlines its contract gives it, its read hold included: the
// worker judges the execution by them as for any other Slot. Its query
// deadline is the held completion deadline less its consumers' downstream
// reserve, both frozen in the Slot's plan.
func TestARealtimeSlotWithAReadHoldRunsUnderItsHeldDeadlines(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10))
	_, unheld := realtimeSlot(t, slotAt, "7")
	contractRef, frozen := heldSlot(t, slotAt, 300_000, "7")
	completionDeadline := frozen.DuePlans[0].CompletionDeadlineUnixMilli
	if completionDeadline != unheld.DuePlans[0].CompletionDeadlineUnixMilli+300_000 {
		t.Fatalf("fixture: held deadline %d, unheld %d", completionDeadline, unheld.DuePlans[0].CompletionDeadlineUnixMilli)
	}
	queryDeadline := int64(0)
	for _, requirement := range frozen.Requirements {
		for _, consumer := range requirement.Consumers {
			if deadline := consumer.ConsumerDeadlineUnixMilli - consumer.DownstreamExecutionReserveMilliSec; queryDeadline == 0 || deadline < queryDeadline {
				queryDeadline = deadline
			}
		}
	}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	marker := &execution.StageMarker{}
	marker.Begin("query")
	if _, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(
		execution.WithStageMarker(context.Background(), marker), normalRead(contractRef), &recordingConsumer{}); err != nil {
		t.Fatal(err)
	}
	if got := marker.CompletionDeadline().UnixMilli(); got != completionDeadline {
		t.Fatalf("the execution is due at %d, want its held completion deadline %d", got, completionDeadline)
	}
	if got := marker.Deadline().UnixMilli(); got != queryDeadline {
		t.Fatalf("the query ran under %d, want the held deadline less the reserve, %d", got, queryDeadline)
	}
}

// withheldByPlan is each Plan's query's withheld no-data reason, by strategy.
func withheldByPlan(completion execution.QueryExecutionCompletion, consumer *recordingConsumer) map[string]string {
	byPlan := map[string]string{}
	for _, query := range completion.PhysicalQueries {
		for _, binding := range completion.CompletionBindings {
			if binding.Provenance.PhysicalQuery == query.PhysicalQuery {
				byPlan[binding.Consumer.Plan.StrategyID] = query.RouteFacts.NoDataWithheld
			}
		}
	}
	return byPlan
}

// The Plans of a period that detect no-data are asked of their table's
// channel once: a Plan whose item took effect - applied, and past its grace
// - judges its no-data, one applied within the grace or not applied
// withholds it as pending, and every one withholds it as unread when the
// record cannot be read; a Plan detecting no no-data is neither asked of
// nor withheld. The period is heard with its withheld Plans by reason.
func TestAPlanWhoseChannelHasNotTakenEffectWithholdsItsNoData(t *testing.T) {
	now := int64(periodStart + 91)
	for name, tc := range map[string]struct {
		from map[contract.RealtimeItemKey]int64
		err  error
		want map[string]string
	}{
		"in effect, within the grace, not applied": {
			from: map[contract.RealtimeItemKey]int64{itemOf(t, "7"): now*1000 - 1, itemOf(t, "8"): now*1000 + 1},
			want: map[string]string{"7": "", "8": execution.NoDataWithheldRealtimeChannelPending,
				"9": execution.NoDataWithheldRealtimeChannelPending, "10": ""},
		},
		"not read": {
			err: errors.New("record not read"),
			want: map[string]string{"7": execution.NoDataWithheldRealtimeChannelUnread, "8": execution.NoDataWithheldRealtimeChannelUnread,
				"9": execution.NoDataWithheldRealtimeChannelUnread, "10": ""},
		},
	} {
		buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"),
			heldPlan(t, "9", "cpu_usage"), heldPlan(t, "10", "cpu_usage"))
		for _, strategyID := range []string{"7", "8", "9", "10"} {
			add(t, buckets, planOf(strategyID), at("a", 95, periodStart, 10))
		}
		contractRef, frozen := realtimeSlotDetecting(t, slotAt, map[string]bool{"7": true, "8": true, "9": true}, "7", "8", "9", "10")
		channels := &channelStates{from: tc.from, err: tc.err}
		var heard []realtimeperiod.PeriodFacts
		progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
		source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress,
			Channels: channels, Now: clockAt(now), ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) }})
		if err != nil {
			t.Fatal(err)
		}
		consumer := &recordingConsumer{}
		completion, err := source.Execute(context.Background(), normalRead(contractRef), consumer)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := completion.Validate(consumer.header, consumer.delivered(t)); err != nil {
			t.Fatalf("%s: the completion is not one the worker takes: %v", name, err)
		}
		got := withheldByPlan(completion, consumer)
		for strategyID, reason := range tc.want {
			if got[strategyID] != reason {
				t.Fatalf("%s: withheld by Plan %v, want %v", name, got, tc.want)
			}
		}
		if len(channels.asks) != 1 || len(channels.asks[0]) != 3 {
			t.Fatalf("%s: asks %v, want the three detecting Plans' items asked once", name, channels.asks)
		}
		counted := map[string]int{}
		for _, reason := range tc.want {
			if reason != "" {
				counted[reason]++
			}
		}
		if len(heard) != 1 || len(heard[0].NoDataWithheld) != len(counted) {
			t.Fatalf("%s: heard %+v, want withheld %v", name, heard, counted)
		}
		for reason, plans := range counted {
			if heard[0].NoDataWithheld[reason] != plans {
				t.Fatalf("%s: heard withheld %v, want %v", name, heard[0].NoDataWithheld, counted)
			}
		}
	}
}

// The events written early for a period's records go with each Plan's query
// of it, by the record id it delivers: whether the record's point is the
// one each was judged on with them, none for a Plan none was written for
// (016 B5 section 3).
func TestAPeriodHandsTheEventsWrittenEarlyOverWithEachPlansQuery(t *testing.T) {
	buckets := heldBuckets(t, 8, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"), heldPlan(t, "9", "cpu_usage"))
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), at("b", 30, periodStart, 5))
	add(t, buckets, planOf("8"), at("a", 95, periodStart, 30))
	add(t, buckets, planOf("9"), at("a", 30, periodStart, 30))
	early := map[execution.PlanIdentity]realtimeperiod.EarlyPoint{}
	for len(early) < 2 {
		point := <-buckets.Early()
		early[point.Plan] = point
	}
	// Plan 8's is noted at another event time than its record's point.
	noted := map[execution.PlanIdentity]realtimeperiod.EarlyEvent{
		planOf("7"): {EventID: "early-7", EventTimeMs: early[planOf("7")].Point.EventTimeMs},
		planOf("8"): {EventID: "early-8", EventTimeMs: early[planOf("8")].Point.EventTimeMs + 1},
	}
	for plan, event := range noted {
		if !buckets.NoteEarly(group, plan, periodStart, early[plan].Point.Identity(), event) {
			t.Fatalf("fixture: %s's early event not noted", plan.StrategyID)
		}
	}
	contractRef, frozen := realtimeSlot(t, slotAt, "7", "8", "9")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	consumer := &recordingConsumer{}
	completion, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), consumer)
	if err != nil {
		t.Fatal(err)
	}
	// The record id each Plan's query delivered for host a.
	planOfQuery, recordOfA := map[execution.PhysicalQueryDigest]execution.PlanIdentity{}, map[execution.PlanIdentity]string{}
	for _, batch := range consumer.batches {
		for _, input := range batch.Inputs {
			planOfQuery[batch.PhysicalQuery] = input.Consumer.Plan
			for _, record := range batch.Dataset.Records() {
				if string(record.Dimensions["host"]) == `"a"` {
					recordOfA[input.Consumer.Plan] = record.RecordID
				}
			}
		}
	}
	want := map[execution.PlanIdentity]map[string]execution.EarlyEventFact{
		planOf("7"): {recordOfA[planOf("7")]: {EventID: "early-7", SamePoint: true}},
		planOf("8"): {recordOfA[planOf("8")]: {EventID: "early-8", SamePoint: false}},
		planOf("9"): nil,
	}
	if len(completion.PhysicalQueries) != 3 {
		t.Fatalf("physical queries %+v, want one for each Plan", completion.PhysicalQueries)
	}
	for _, query := range completion.PhysicalQueries {
		plan := planOfQuery[query.PhysicalQuery]
		if got := query.RouteFacts.EarlyEvents; !reflect.DeepEqual(got, want[plan]) {
			t.Errorf("Plan %s's query hands over early events %+v, want %+v", plan.StrategyID, got, want[plan])
		}
	}
}

// A point's dimensions are its labels as the facts' normalization names
// them, the ones its record carries as the period closes; two labels naming
// one dimension are a conflict said by name (ErrDimensionsConflict), told
// from any other failure.
func TestAPointsDimensionsAreThoseItsRecordCarries(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	point := at("a", 95, periodStart, 10)
	point.Labels = append(point.Labels, realtimeinput.Label{Name: "region", Value: "east"})
	add(t, buckets, planOf("7"), point)
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	consumer := &recordingConsumer{}
	if _, err := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91)).Execute(context.Background(),
		normalRead(contractRef), consumer); err != nil {
		t.Fatal(err)
	}
	if len(consumer.batches) != 1 || len(consumer.batches[0].Dataset.Records()) != 1 {
		t.Fatalf("fixture: %d batches", len(consumer.batches))
	}
	facts := realtimeFacts(t)
	dimensions, err := realtimeperiod.PointDimensions(facts, point)
	if err != nil {
		t.Fatal(err)
	}
	if carried := consumer.batches[0].Dataset.Records()[0].Dimensions; !reflect.DeepEqual(dimensions, carried) || len(dimensions) != 1 {
		t.Fatalf("dimensions %v, the record carries %v: want the identity field's alone, the same", dimensions, carried)
	}
	aliased := facts
	aliased.Normalization.DimensionAliases = map[string]string{"ip": "host"}
	conflicting := point
	conflicting.Labels = append(slices.Clone(point.Labels), realtimeinput.Label{Name: "ip", Value: "198.51.100.7"})
	if _, err := realtimeperiod.PointDimensions(aliased, conflicting); !errors.Is(err, realtimeperiod.ErrDimensionsConflict) {
		t.Fatalf("two labels of one dimension: %v, want ErrDimensionsConflict", err)
	}
}

// Under dynamic dimensions a point's dimensions are all its labels but those
// the facts' contract excludes, as a queried series' are: the same series
// read either way is identified by the same labels.
func TestADynamicPointsDimensionsLeaveOutTheLabelsTheContractExcludes(t *testing.T) {
	facts := realtimeFacts(t)
	facts.Normalization.DatasetContract.IdentityFields = []string{}
	facts.Normalization.DatasetContract.DynamicDimensions = true
	facts.Normalization.DatasetContract.DynamicDimensionsExclude = []string{"bk_supplier_id"}
	point := at("a", 95, periodStart, 10)
	point.Labels = append(point.Labels, realtimeinput.Label{Name: "bk_supplier_id", Value: "0"},
		realtimeinput.Label{Name: "region", Value: "east"})
	dimensions, err := realtimeperiod.PointDimensions(facts, point)
	if err != nil {
		t.Fatal(err)
	}
	if _, excluded := dimensions["bk_supplier_id"]; excluded || dimensions["region"] == nil || len(dimensions) != len(point.Labels)-1 {
		t.Fatalf("dimensions %v of labels %v, want every label but bk_supplier_id", dimensions, point.Labels)
	}
}

// A point two of whose labels are one dimension under its Plan's query has
// no record that says which series it is. The Slot does not fail on it -
// read again it would read the same point, to its expiry - but leaves it
// out and delivers the others; the period's line counts it, once, however
// often the Slot is read (016 B5 section 4).
func TestAPointWhoseLabelsAreOneDimensionIsLeftOutOfItsPeriodAndCountedOnce(t *testing.T) {
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"))
	conflicting := at("b", 95, periodStart, 10)
	conflicting.Labels = append(conflicting.Labels, realtimeinput.Label{Name: "ip", Value: "198.51.100.7"})
	add(t, buckets, planOf("7"), at("a", 95, periodStart, 10), conflicting)
	contractRef, frozen := realtimeSlotReading(t, slotAt, realtimeFactsAliasing(t, map[string]string{"ip": "host"}), nil, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	var heard []realtimeperiod.PeriodFacts
	source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress,
		Channels: everEffective(), Now: clockAt(periodStart + 91),
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) { heard = append(heard, facts) }})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := uint32(1); attempt <= 2; attempt++ {
		consumer := &recordingConsumer{}
		read := normalRead(contractRef)
		read.AttemptNo = attempt
		if _, err := source.Execute(context.Background(), read, consumer); err != nil {
			t.Fatalf("attempt %d: %v, want the period delivered without the point", attempt, err)
		}
		if len(consumer.batches) != 1 || string(consumer.batches[0].Dataset.Records()[0].Dimensions["host"]) != `"a"` {
			t.Fatalf("attempt %d delivered %d series, want the one of a", attempt, len(consumer.batches))
		}
	}
	if len(heard) != 1 || heard[0].DimensionsConflict != 1 || heard[0].Series != 2 {
		t.Fatalf("heard %+v, want the period once, its two series, one of them a conflict", heard)
	}
}

// A point an event is judged early for is delivered as its period's Slot
// delivers its records - through access, by the period's own provider - so
// the header, the record, its bindings and its host overlay are the
// Slot's: the early event and the closing one are of one record and one
// series' dimensions (016 B5 4b; section 6, cell 10).
func TestAnEarlyPointIsDeliveredAsItsPeriodsSlotDeliversIt(t *testing.T) {
	buckets := heldBuckets(t, 4, 1<<20, heldPlan(t, "7", "cpu_usage"))
	point := at("a", 95, periodStart, 10)
	point.Labels = append(point.Labels, realtimeinput.Label{Name: "region", Value: "east"})
	add(t, buckets, planOf("7"), point)
	early := <-buckets.Early()
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	source := periodSource(t, buckets, frozen, progress, clockAt(periodStart+91))
	earlyRead := &recordingConsumer{}
	completion, err := source.DeliverEarly(context.Background(), contractRef, frozen, early, earlyRead)
	if err != nil {
		t.Fatalf("delivered early: %v", err)
	}
	for _, query := range completion.PhysicalQueries {
		if query.Completeness != execution.CompletenessFull {
			t.Fatalf("query %s delivered %s early, want every query whole", query.PhysicalQuery, query.Completeness)
		}
	}
	closingRead := &recordingConsumer{}
	if _, err := source.Execute(context.Background(), normalRead(contractRef), closingRead); err != nil {
		t.Fatal(err)
	}
	if len(earlyRead.batches) != 1 || len(closingRead.batches) != 1 {
		t.Fatalf("%d batches early, %d as the period closes: want the point's one", len(earlyRead.batches), len(closingRead.batches))
	}
	if !reflect.DeepEqual(earlyRead.header, closingRead.header) {
		t.Fatalf("early header %+v, closing %+v: want the Slot's", earlyRead.header, closingRead.header)
	}
	earlyBatch, closingBatch := earlyRead.batches[0], closingRead.batches[0]
	earlyRecord, closingRecord := earlyBatch.Dataset.Records()[0], closingBatch.Dataset.Records()[0]
	// Received when it is read, early or as the period closes.
	earlyRecord.ReceivedTime = closingRecord.ReceivedTime
	if !reflect.DeepEqual(earlyRecord, closingRecord) || !reflect.DeepEqual(earlyBatch.HostOverlays, closingBatch.HostOverlays) {
		t.Fatalf("early record %+v and overlays %v, closing %+v and %v: want one", earlyRecord, earlyBatch.HostOverlays,
			closingRecord, closingBatch.HostOverlays)
	}
	if len(earlyBatch.Inputs) == 0 || len(earlyBatch.Inputs) != len(closingBatch.Inputs) {
		t.Fatalf("%d bindings early, %d closing", len(earlyBatch.Inputs), len(closingBatch.Inputs))
	}
	for index := range earlyBatch.Inputs {
		earlyBinding, closingBinding := earlyBatch.Inputs[index], closingBatch.Inputs[index]
		earlyBinding.Dataset, earlyBinding.View, closingBinding.Dataset, closingBinding.View = nil, nil, nil, nil
		if !reflect.DeepEqual(earlyBinding, closingBinding) {
			t.Fatalf("binding %d early %+v, closing %+v: want one", index, earlyBinding, closingBinding)
		}
	}
}

// A Plan whose alerts its series' absence closes (016 B16 section 8) judges absence as one detecting no-data does:
// its item's channel not in effect, the period withholds it, so the channel's first periods - no point of it arrived
// yet - are not read as every series gone. Asked of the channel with the detecting Plans; a Plan absence ends nothing
// of - an event Plan, one with no signal type - is neither asked of nor withheld.
func TestAPlanWhoseAbsenceClosesItsAlertsIsWithheldWhileItsChannelIsPending(t *testing.T) {
	now := int64(periodStart + 91)
	buckets := heldBuckets(t, 0, 1<<20, heldPlan(t, "7", "cpu_usage"), heldPlan(t, "8", "cpu_usage"),
		heldPlan(t, "9", "cpu_usage"), heldPlan(t, "10", "cpu_usage"))
	for _, strategyID := range []string{"7", "8", "9", "10"} {
		add(t, buckets, planOf(strategyID), at("a", 95, periodStart, 10))
	}
	contractRef, frozen := realtimeSlotSignalled(t, slotAt, realtimeFacts(t), map[string]bool{"7": true},
		map[string]string{"8": contract.SignalTypeMetric, "10": contract.SignalTypeEvent}, "7", "8", "9", "10")
	channels := &channelStates{from: map[contract.RealtimeItemKey]int64{}}
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+50, 0))}}
	source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress,
		Channels: channels, Now: clockAt(now)})
	if err != nil {
		t.Fatal(err)
	}
	consumer := &recordingConsumer{}
	completion, err := source.Execute(context.Background(), normalRead(contractRef), consumer)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"7": execution.NoDataWithheldRealtimeChannelPending, "8": execution.NoDataWithheldRealtimeChannelPending,
		"9": "", "10": ""}
	if got := withheldByPlan(completion, consumer); len(got) != len(want) || got["7"] != want["7"] || got["8"] != want["8"] ||
		got["9"] != want["9"] || got["10"] != want["10"] {
		t.Fatalf("withheld by Plan %v, want %v", got, want)
	}
	if len(channels.asks) != 1 || len(channels.asks[0]) != 2 {
		t.Fatalf("asks %v, want 7's and 8's items asked once", channels.asks)
	}
}
