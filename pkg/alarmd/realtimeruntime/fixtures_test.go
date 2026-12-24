// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// base is a minute the fixture's Slots are evaluated around, in Unix seconds.
const base = 1_788_000_000

// item is a fixture strategy's realtime item: the metric its points carry, its condition groups and its monitoring
// target.
type item struct {
	strategyID string
	metric     string
	conditions [][]contract.RealtimeConditionV2
	scope      *contract.TargetScopeV2
}

// compiled is item's Plan as the strategy compiler compiles a realtime item's: one static threshold level at 50 on
// the record's value, a trigger of one in one, its realtime part frozen with it.
func compiled(t testing.TB, of item) *strategy.CompiledPlan {
	t.Helper()
	strategyRef := contract.StrategyRefV2{TenantID: "tenant", StrategyID: of.strategyID, Revision: "r1"}
	projection := contract.InputProjectionV2{
		ValueFields: []string{"value"}, DimensionFields: []string{"host"}, BusinessIdentityField: "bk_biz_id",
		MultiValueAlignment: "SINGLE_VALUE", DataUnit: "percent", MissingValuePolicy: contract.MissingValuePolicyRequired,
	}
	config, err := json.Marshal(map[string]any{
		"value_field": "value", "data_unit": "percent", "threshold_unit_prefix": "",
		"precision": map[string]any{"decimal_places": 6, "rounding": "HALF_EVEN"},
		"groups":    []map[string]any{{"conditions": []map[string]any{{"operator": "GTE", "threshold_decimal": "50"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	level := contract.LevelIRV2{
		Definition: contract.LevelDefinitionV2{LevelID: 1, Priority: 1}, Connector: contract.LevelConnectorAND,
		DetectPlan:  contract.DetectPlanV2{Algorithms: []contract.AlgorithmIRV2{{Type: strategy.DetectorKindThreshold, Version: 1, Config: config}}},
		TriggerPlan: contract.TypedPlanV1{Type: strategy.TriggerPlanTypeNOfM, Version: 1, Config: json.RawMessage(`{"window_size":1,"required_anomalies":1,"step_seconds":60}`)},
		RecoveryPlan: contract.TypedPlanV1{Type: strategy.RecoveryPlanTypeContinuousTriggerMiss, Version: 1,
			Config: json.RawMessage(`{"enabled":true,"consecutive_windows":1}`)},
	}
	id, err := strconv.ParseInt(of.strategyID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	plan := contract.EvaluationPlanV2{PlanID: of.strategyID, StrategyRef: strategyRef, InputProjection: projection,
		StrategyIR: contract.StrategyIRV2{
			Schema: contract.Schema{Name: contract.StrategyIRSchemaV2, Major: 2, Minor: 0}, RequiredFeatures: []string{},
			StrategyRef: strategyRef,
			ExecutionSemantics: contract.ExecutionSemanticsV2{EvaluationScope: contract.EvaluationScopeSeries, QueryWindow: 60,
				AggregationInterval: 60, EvaluationInterval: 60, LatenessTolerance: 120},
			InputProjection: projection, Levels: []contract.LevelIRV2{level},
		},
		TargetScope: of.scope,
		Realtime: &contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: id, ItemID: 1, QueryMD5: "q" + of.strategyID},
			Metric: of.metric, Conditions: of.conditions}}
	compiler, err := strategy.NewCompiler(strategy.NewDefaultAlgorithmCompilerRegistry(), strategy.Limits{
		MaxPlanBytes: 1 << 20, MaxLevelsPerPlan: 32, MaxAlgorithmsPerLevel: 32, MaxGroupsPerAlgorithm: 64,
		MaxConditionsPerAlgorithm: 256, MaxASTNodesPerLevel: 4096, MaxRequiredHistoryPoints: 4096,
		MaxTriggerWindowSize: 4096, MaxRecoveryConsecutiveWindows: 4096, MaxTriggerComputeCost: 1 << 20,
		MaxCompiledPlanBytes: 1 << 20, MaxCacheEntries: 128, MaxCacheBytes: 16 << 20,
		NegativeCacheTTL: time.Minute, BudgetRevision: "test-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := compiler.Compile(context.Background(), strategy.CompileRequest{
		Plan: plan,
		DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("1", 64), NormalizationDigest: strings.Repeat("2", 64),
			IdentityFields: []string{"host"}, SourceTimeField: "time", ReceivedTimeField: "received_time"},
		StateSemantics: strategy.StateSemantics{StateSchemaVersion: "state-v1", CodecSemanticsVersion: "codec-v1",
			IdentitySchemaDigest: strings.Repeat("3", 64), SourceTimeSemanticsVersion: "source-time-v1",
			HistoryCellSemanticsVersion: "history-cell-v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan2, ok := result.Plan()
	if !ok || result.PlanTerminal() != nil || len(result.LevelTerminals()) != 0 {
		t.Fatalf("fixture: item %s did not compile: %v %v", of.strategyID, result.PlanTerminal(), result.LevelTerminals())
	}
	return plan2
}

func planOf(strategyID string) execution.PlanIdentity {
	return execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: strategyID}
}

// input is a fixture group's realtime input: a custom report table's inner topic on its cluster.
func input(topic string) execution.RealtimeInputFacts {
	return inputOf(topic, contract.RealtimeSourceCustomReport)
}

// inputOf is input of the table whose rows the clean rules of kind wrote.
func inputOf(topic, kind string) execution.RealtimeInputFacts {
	return execution.RealtimeInputFacts{ResultTableID: "2_bkmonitor_time_series_1", Cluster: "inner", Topic: topic,
		SourceKind: kind, PeriodSeconds: execution.RealtimePeriodSeconds}
}

// inputOn is input of topic on cluster.
func inputOn(cluster, topic string) execution.RealtimeInputFacts {
	in := input(topic)
	in.Cluster = cluster
	return in
}

// facts are a group's realtime query facts reading in: its series identified by host, labels named by aliases.
func facts(t testing.TB, in execution.RealtimeInputFacts, aliases map[string]string) execution.QueryPlanFacts {
	t.Helper()
	built, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{Provider: execution.ProviderRealtime, TenantID: "tenant",
		BusinessID: "2", SpaceScope: "bkcc__2", StepMillis: 60_000, AlignmentMillis: 60_000, Timezone: "UTC", Realtime: &in,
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
	return built
}

// slot is a group's Slot evaluated at evaluation, its primary requirement read delay seconds behind - the period
// [evaluation-delay-60, evaluation-delay) - by facts, each item's Plan consuming it, frozen as the control plane
// freezes a realtime group's.
func slot(t testing.TB, group execution.QueryGroupIdentity, evaluation execution.EvaluationTime, delay int64,
	read execution.QueryPlanFacts, items ...item) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	return pieceSlot(t, group, evaluation, delay, read, execution.ShardRef{}, items...)
}

// pieceSlot is slot of a piece of a split group: each Plan frozen with shard.
func pieceSlot(t testing.TB, group execution.QueryGroupIdentity, evaluation execution.EvaluationTime, delay int64,
	read execution.QueryPlanFacts, shard execution.ShardRef, items ...item) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	t.Helper()
	ref := execution.LogicalQueryRef(read.QueryRevision)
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
		LogicalQueryRef: ref, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -60 - delay, EndOffsetSeconds: -delay, HalfOpen: true},
		StepMillis: 60_000, AlignmentMillis: 60_000, ResultWindowPolicy: execution.ResultWindowExactHalfOpen,
		ReadinessClass: execution.ReadinessEager, RequiredColumns: []string{"host", "value"}}
	var due []execution.DuePlan
	for _, of := range items {
		plan := compiled(t, of)
		key := plan.Realtime().Item
		due = append(due, execution.DuePlan{Identity: planOf(of.strategyID), CompiledPlan: plan,
			StateGeneration: "state-v1", StateApplyEpoch: 1, ScheduleSpec: schedule, ScheduleRevision: scheduleRevision,
			CompletionDeadlineUnixMilli: deadline, RealtimeItem: &key, Shard: shard})
		requirement.Consumers = append(requirement.Consumers, execution.DataRequirementConsumer{
			Consumer:                  execution.ConsumerRef{Plan: planOf(of.strategyID), LevelID: 1, HasLevel: true},
			ConsumerDeadlineUnixMilli: deadline, DownstreamExecutionReserveMilliSec: 5_000})
	}
	requirements := []execution.DataRequirement{requirement}
	digest, err := execution.DeriveDuePlanSetDigest(due, requirements)
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: group, EvaluationTime: evaluation},
		SnapshotRevision: "snapshot-v1", QueryRevision: read.QueryRevision, ScheduleRevision: "schedule-v1",
		ScheduleSegmentStart: evaluation - 60, DuePlanSetDigest: digest}
	return contractRef, access.FrozenPlan{DuePlans: due, Requirements: requirements,
		QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{ref: read}}
}

// row is a custom report row of metric at value, at the second at, of the series labels name.
func row(metric string, value float64, at int64, labels map[string]string) realtimeinput.Row {
	encoded, err := json.Marshal(labels)
	if err != nil {
		panic(err)
	}
	dimensions, ms := string(encoded), at*1000
	return realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &ms, Dimensions: &dimensions}
}

// pluginRow is a flat plugin row of metric at value, at the second at, its target naming entries hosts: one series a
// host as the row projects (realtimeinput.Project).
func pluginRow(metric string, value float64, at int64, entries int) realtimeinput.Row {
	targets := make([]map[string]string, 0, entries)
	for index := range entries {
		targets = append(targets, map[string]string{"bk_target_ip": fmt.Sprintf("10.%d", index)})
	}
	target, err := json.Marshal(targets)
	if err != nil {
		panic(err)
	}
	dimensions, text, ms := "{}", string(target), at*1000
	return realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &ms, Dimensions: &dimensions, Target: &text,
		Named: map[string]string{"ip": "h1", "bizid": "0", "cloudid": "0", "bk_agent_id": "a1", "bk_host_id": "1"}}
}

// malformedRow is a row of metric whose dimensions are not an object: one its projection refuses.
func malformedRow(metric string, at int64) realtimeinput.Row {
	value, dimensions, ms := 1.0, "{not an object", at*1000
	return realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &ms, Dimensions: &dimensions}
}

// point is row's point, as the topic's reader would hand it over.
func point(metric string, value float64, at int64, labels map[string]string) realtimeinput.Point {
	points, err := realtimeinput.Project(contract.RealtimeSourceCustomReport, row(metric, value, at, labels))
	if err != nil || len(points) != 1 {
		panic(fmt.Sprintf("fixture: row projects to %d points: %v", len(points), err))
	}
	return points[0]
}

// reader is a topic's shared reader as the runtime opens it: handing a message over holds its dispatch shared, as each
// partition's handle does, and Register runs add holding it whole, between two messages.
type reader struct {
	cluster, topic string
	from           func() time.Time
	decode         realtimeinput.Decoder
	handle         func(realtimeinput.Message)
	dispatch       sync.RWMutex
	registers      atomic.Int32
	closed         atomic.Bool

	mu        sync.Mutex
	progress  map[int32]realtimeinput.PartitionProgress
	positions map[int32]realtimeinput.Position
	// registered runs as Register has added and before it returns, set before the group registering is held.
	registered func()
	// refreshes is how many times it was refreshed; refreshErr fails each refresh.
	refreshes  int
	refreshErr error
	// forgotten is each time its decode gaps were let go of before, in order.
	forgotten []time.Time
	// wanted is each set of partitions it was told to read (SetPartitions), in order; nil for every one.
	wanted []map[int32]bool
	// listed is the partitions the topic lists, as the case sets.
	listed int32
	// failing is how the topic has failed to decode, and whether past the bounds, as the case sets.
	failing     realtimeinput.DecodeFailing
	failingPast bool
}

func (r *reader) DecodeFailing(time.Time) (realtimeinput.DecodeFailing, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failing, r.failingPast
}

// fails sets how the topic has failed to decode, and whether past the bounds.
func (r *reader) fails(failing realtimeinput.DecodeFailing, past bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failing, r.failingPast = failing, past
}

func (r *reader) ForgetDecodeGaps(before time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forgotten = append(r.forgotten, before)
}

// forgot is each time the reader's decode gaps were let go of before.
func (r *reader) forgot() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.forgotten...)
}

func (r *reader) ListedPartitions() int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listed
}

func (r *reader) SetPartitions(want map[int32]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wanted = append(r.wanted, want)
}

// lastWanted is the partitions the reader was last told to read, and whether it was told at all.
func (r *reader) lastWanted() (map[int32]bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.wanted) == 0 {
		return nil, false
	}
	return r.wanted[len(r.wanted)-1], true
}

func (r *reader) RefreshPartitions() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshes++
	return r.refreshErr
}

// refreshed is how many times the reader was refreshed.
func (r *reader) refreshed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refreshes
}

func (r *reader) Register(add func()) map[int32]realtimeinput.Position {
	r.registers.Add(1)
	r.dispatch.Lock()
	defer r.dispatch.Unlock()
	add()
	r.mu.Lock()
	hook := r.registered
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.positions == nil {
		return map[int32]realtimeinput.Position{0: {Next: 1}}
	}
	positions := make(map[int32]realtimeinput.Position, len(r.positions))
	for partition, position := range r.positions {
		positions[partition] = position
	}
	return positions
}

func (r *reader) Progress(time.Time, time.Duration) map[int32]realtimeinput.PartitionProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	progress := make(map[int32]realtimeinput.PartitionProgress, len(r.progress))
	for partition, read := range r.progress {
		progress[partition] = read
	}
	return progress
}

// reads sets how far the reader has read each partition, and where each stands for a group registering next.
func (r *reader) reads(progress map[int32]realtimeinput.PartitionProgress, positions map[int32]realtimeinput.Position) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.progress, r.positions = progress, positions
}

// catchUpReader is a group's catch-up as the runtime opens it: how far it has read and how it finished each partition
// are the case's to set, and it is done when the case finishes it.
type catchUpReader struct {
	cluster, topic string
	from           time.Time
	stops          map[int32]realtimeinput.Position
	decode         realtimeinput.Decoder
	handle         func(realtimeinput.Message)
	closed         atomic.Bool
	done           chan struct{}
	finished       sync.Once

	mu       sync.Mutex
	progress map[int32]realtimeinput.PartitionProgress
	results  map[int32]realtimeinput.CatchUpResult
}

func (c *catchUpReader) Progress(time.Time, time.Duration) map[int32]realtimeinput.PartitionProgress {
	c.mu.Lock()
	defer c.mu.Unlock()
	progress := make(map[int32]realtimeinput.PartitionProgress, len(c.progress))
	for partition, read := range c.progress {
		progress[partition] = read
	}
	return progress
}

func (c *catchUpReader) Done() <-chan struct{} { return c.done }

func (c *catchUpReader) CatchUp() map[int32]realtimeinput.CatchUpResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	results := make(map[int32]realtimeinput.CatchUpResult, len(c.results))
	for partition, result := range c.results {
		results[partition] = result
	}
	return results
}

func (c *catchUpReader) Close() error {
	c.closed.Store(true)
	return nil
}

// reads sets how far the catch-up has read each partition.
func (c *catchUpReader) reads(progress map[int32]realtimeinput.PartitionProgress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.progress = progress
}

// finish has the catch-up done, each partition as results says.
func (c *catchUpReader) finish(results map[int32]realtimeinput.CatchUpResult) {
	c.mu.Lock()
	c.results = results
	c.mu.Unlock()
	c.finished.Do(func() { close(c.done) })
}

// deliver hands rows over as one message the catch-up read.
func (c *catchUpReader) deliver(rows ...realtimeinput.Row) {
	c.handle(realtimeinput.Message{Partition: 0, Rows: rows})
}

func (r *reader) Close() error {
	r.closed.Store(true)
	return nil
}

// deliver hands rows over as one message of partition 0.
func (r *reader) deliver(rows ...realtimeinput.Row) {
	r.dispatch.RLock()
	defer r.dispatch.RUnlock()
	r.handle(realtimeinput.Message{Partition: 0, Rows: rows})
}

// deliverCreated hands rows over as one message of partition 0 written to Kafka at created.
func (r *reader) deliverCreated(created time.Time, rows ...realtimeinput.Row) {
	r.dispatch.RLock()
	defer r.dispatch.RUnlock()
	r.handle(realtimeinput.Message{Partition: 0, CreateTime: created, Rows: rows})
}

// host is a host as the CMDB cache holds it: its state, monitoring disabled or not.
type host struct{ state string }

// cmdb is the CMDB cache as a fuller fills a series naming its host by host id: the host resolved when the cache
// holds it, unresolved when it does not. Its prime holds until its context is done when blocked.
type cmdb struct {
	mu      sync.Mutex
	hosts   map[string]host
	blocked bool
	// primes is how many primes began.
	primes atomic.Int32
}

func (c *cmdb) Name() string { return "fixture_cmdb" }

func (c *cmdb) Fill(dimensions map[string]json.RawMessage, facts *admission.Facts) {
	var id string
	if json.Unmarshal(dimensions["host"], &id) != nil || id == "" {
		return
	}
	facts.HostNaming = admission.HostNaming{NamedID: true, Usable: true, IDKey: id}
	c.mu.Lock()
	defer c.mu.Unlock()
	if known, found := c.hosts[id]; found {
		facts.HostResolved, facts.HostState = true, known.state
	}
}

func (c *cmdb) PrimeFor(ctx context.Context, _ string) {
	c.primes.Add(1)
	c.mu.Lock()
	blocked := c.blocked
	c.mu.Unlock()
	if blocked {
		<-ctx.Done()
	}
}

func (c *cmdb) learn(id string, known host) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hosts[id] = known
}

// chain is the worker's admission chain over the fixture cache: monitoring target, then host status, a host whose
// state is "disabled" turned away. It keeps the Plan contexts it was asked to admit by.
type chain struct {
	*admission.Chain
	mu       sync.Mutex
	contexts map[string]admission.PlanContext
}

func (c *chain) Admit(plan admission.PlanContext, facts *admission.Facts) (bool, string, string) {
	c.mu.Lock()
	c.contexts[plan.StrategyID] = plan
	c.mu.Unlock()
	return c.Chain.Admit(plan, facts)
}

func (c *chain) context(strategyID string) (admission.PlanContext, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	plan, found := c.contexts[strategyID]
	return plan, found
}

type periods struct {
	mu       sync.Mutex
	released []execution.QueryGroupIdentity
}

func (p *periods) Release(queryGroup execution.QueryGroupIdentity) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.released = append(p.released, queryGroup)
}

// rig is a runtime over fixture groups: each group's Progress and the Slot it would freeze set by the case, the
// readers it opens, and everything it observes.
type rig struct {
	t       testing.TB
	buckets *realtimeperiod.PeriodBuckets
	// counts is the readers' counts, the runtime's rows that project to no point beside.
	counts  *realtimeinput.Counts
	periods *periods
	cmdb    *cmdb
	chain   *chain
	runtime *realtimeruntime.Runtime

	mu sync.Mutex
	// next is each group's Progress' next Slot; unread is how many reads of it fail first.
	next   map[execution.QueryGroupIdentity]execution.EvaluationTime
	unread map[execution.QueryGroupIdentity]int
	// frozen is each group's Slot at an evaluation; unfrozen is how many reads of it fail first.
	frozen   map[execution.QueryGroupIdentity]func(execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan)
	unfrozen map[execution.QueryGroupIdentity]int
	// gates holds a group's frozen Plan read until the case closes its gate; reading says the read began.
	gates   map[execution.QueryGroupIdentity]chan struct{}
	reading map[execution.QueryGroupIdentity]bool
	// waitBlocked holds a retry until its holding is let go of.
	waitBlocked bool
	// quiet keeps no point outcome: a benchmark hands over more than a case reads.
	quiet bool
	// unconfigured is the clusters the worker is not configured with.
	unconfigured map[string]bool
	// frozenReads is how many times each group's frozen Plan was read.
	frozenReads map[execution.QueryGroupIdentity]int
	// later is how far the fixture's clock has been moved on.
	later     time.Duration
	refreshes []string
	// widened is each salt widening window counted, by why.
	widened  []string
	attempts []int
	readers  []*reader
	catchUps []*catchUpReader
	// catchUpErr fails the opening of every catch-up.
	catchUpErr error
	caught     []string
	gaps       []realtimeruntime.CoverageGapLine
	holds      []string
	points     []string
	waiting    []realtimeruntime.Waiting
	held       []realtimeruntime.HeldLine
	refused    []realtimeruntime.Refused
}

// now is the fixture's clock.
var now = time.Unix(base+3600, 0)

func newRig(t testing.TB, primeTimeout time.Duration, options ...func(*realtimeruntime.Config)) *rig {
	t.Helper()
	r := &rig{t: t, buckets: realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{Now: func() time.Time { return now }}),
		periods: &periods{}, cmdb: &cmdb{hosts: map[string]host{}}, counts: realtimeinput.NewCounts(),
		next: map[execution.QueryGroupIdentity]execution.EvaluationTime{}, unread: map[execution.QueryGroupIdentity]int{},
		frozen:   map[execution.QueryGroupIdentity]func(execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan){},
		unfrozen: map[execution.QueryGroupIdentity]int{}, gates: map[execution.QueryGroupIdentity]chan struct{}{},
		reading: map[execution.QueryGroupIdentity]bool{}, unconfigured: map[string]bool{},
		frozenReads: map[execution.QueryGroupIdentity]int{}}
	r.chain = &chain{Chain: admission.NewChain([]admission.Fuller{r.cmdb},
		[]admission.Filter{admission.TargetScopeFilter{}, admission.NewHostStatusFilter([]string{"disabled"})}),
		contexts: map[string]admission.PlanContext{}}
	evaluator, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		t.Fatal(err)
	}
	config := realtimeruntime.Config{
		Buckets: r.buckets, Periods: r.periods, Detect: evaluator, Admission: r.chain, PrimeTimeout: primeTimeout, Counts: r.counts,
		Share: func(execution.QueryGroupIdentity) uint64 { return 1 << 20 },
		NextSlot: func(_ context.Context, group execution.QueryGroupIdentity) (execution.EvaluationTime, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.unread[group] > 0 {
				r.unread[group]--
				return 0, errors.New("fixture: Progress unread")
			}
			next, found := r.next[group]
			if !found {
				return 0, errors.New("fixture: a group the case did not set")
			}
			return next, nil
		},
		FrozenPlanAt: func(ctx context.Context, group execution.QueryGroupIdentity, evaluation execution.EvaluationTime) (
			execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
			r.mu.Lock()
			gate := r.gates[group]
			r.reading[group] = true
			r.frozenReads[group]++
			r.mu.Unlock()
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, ctx.Err()
				}
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.unfrozen[group] > 0 {
				r.unfrozen[group]--
				return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errors.New("fixture: Plans unread")
			}
			at, found := r.frozen[group]
			if !found {
				return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errors.New("fixture: a group the case did not set")
			}
			contractRef, frozen := at(evaluation)
			return contractRef, frozen, nil
		},
		OpenReader: func(cluster, topic string, from func() time.Time, decode realtimeinput.Decoder,
			handle func(realtimeinput.Message)) (realtimeruntime.TopicReader, error) {
			opened := &reader{cluster: cluster, topic: topic, from: from, decode: decode, handle: handle}
			r.mu.Lock()
			defer r.mu.Unlock()
			r.readers = append(r.readers, opened)
			return opened, nil
		},
		OpenCatchUp: func(cluster, topic string, from time.Time, stops map[int32]realtimeinput.Position, decode realtimeinput.Decoder,
			handle func(realtimeinput.Message)) (realtimeruntime.CatchUpReader, error) {
			opened := &catchUpReader{cluster: cluster, topic: topic, from: from, stops: stops, decode: decode, handle: handle,
				done: make(chan struct{})}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.catchUpErr != nil {
				return nil, r.catchUpErr
			}
			r.catchUps = append(r.catchUps, opened)
			return opened, nil
		},
		ObserveCatchUp: func(result string) { r.record(&r.caught, result) },
		ObserveGap:     func(line realtimeruntime.CoverageGapLine) { r.mu.Lock(); r.gaps = append(r.gaps, line); r.mu.Unlock() },
		Wait: func(ctx context.Context, attempt int) error {
			// As backoff does: a holding let go of stops waiting at once.
			if err := ctx.Err(); err != nil {
				return err
			}
			r.mu.Lock()
			r.attempts = append(r.attempts, attempt)
			blocked := r.waitBlocked
			r.mu.Unlock()
			if blocked {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
		ObserveHold: func(result string) { r.record(&r.holds, result) },
		ObservePoint: func(outcome string) {
			if !r.quiet {
				r.record(&r.points, outcome)
			}
		},
		ObserveWaiting:   func(line realtimeruntime.Waiting) { r.mu.Lock(); r.waiting = append(r.waiting, line); r.mu.Unlock() },
		ObserveHeld:      func(line realtimeruntime.HeldLine) { r.mu.Lock(); r.held = append(r.held, line); r.mu.Unlock() },
		ObserveRefused:   func(line realtimeruntime.Refused) { r.mu.Lock(); r.refused = append(r.refused, line); r.mu.Unlock() },
		ObserveRefresh:   func(result string) { r.record(&r.refreshes, result) },
		ObserveSaltWiden: func(reason string) { r.record(&r.widened, reason) },
		Clusters: func(cluster string) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return !r.unconfigured[cluster]
		},
		Now: r.now,
	}
	for _, option := range options {
		option(&config)
	}
	r.runtime, err = realtimeruntime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.runtime.Close(); err != nil {
			t.Errorf("Close() = %v", err)
		}
	})
	return r
}

// now is the fixture's clock as the case has moved it on.
func (r *rig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Add(r.later)
}

// advance moves the fixture's clock on by by.
func (r *rig) advance(by time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.later += by
}

// reads is how many times group's frozen Plan was read.
func (r *rig) reads(group execution.QueryGroupIdentity) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frozenReads[group]
}

// slotOf is group's Slot at its Progress' next Slot, frozen as the case set it: what a Slot of it reading its period
// shows the runtime.
func (r *rig) slotOf(group execution.QueryGroupIdentity) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
	r.mu.Lock()
	at, evaluation := r.frozen[group], r.next[group]
	r.mu.Unlock()
	return at(evaluation)
}

func (r *rig) record(into *[]string, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*into = append(*into, value)
}

// set has group's Progress stand at next, and its Slot at any evaluation frozen as slot freezes it.
func (r *rig) set(group execution.QueryGroupIdentity, next execution.EvaluationTime, delay int64, read execution.QueryPlanFacts,
	items ...item) {
	r.t.Helper()
	r.setPiece(group, next, delay, read, execution.ShardRef{}, items...)
}

// setPiece is set for a piece of a split group, each Plan frozen with shard.
func (r *rig) setPiece(group execution.QueryGroupIdentity, next execution.EvaluationTime, delay int64, read execution.QueryPlanFacts,
	shard execution.ShardRef, items ...item) {
	r.t.Helper()
	plans := map[execution.EvaluationTime]struct {
		contractRef execution.FrozenExecutionContractRef
		frozen      access.FrozenPlan
	}{}
	contractRef, frozen := pieceSlot(r.t, group, next, delay, read, shard, items...)
	plans[next] = struct {
		contractRef execution.FrozenExecutionContractRef
		frozen      access.FrozenPlan
	}{contractRef, frozen}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next[group] = next
	r.frozen[group] = func(evaluation execution.EvaluationTime) (execution.FrozenExecutionContractRef, access.FrozenPlan) {
		at, found := plans[evaluation]
		if !found {
			r.t.Errorf("fixture: group %s frozen at %d, not at its next Slot", group, evaluation)
		}
		return at.contractRef, at.frozen
	}
}

// badPoints is how many rows the runtime projected to no point.
func (r *rig) badPoints() uint64 {
	var n uint64
	for _, count := range r.counts.Snapshot().BadPoints {
		n += count
	}
	return n
}

// count is how many times value was recorded in what.
func (r *rig) count(what *[]string, value string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, recorded := range *what {
		if recorded == value {
			n++
		}
	}
	return n
}

func (r *rig) snapshot(what *[]string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), *what...)
}

// heldOnce waits for group's holding to come to held.
func (r *rig) heldOnce(group execution.QueryGroupIdentity) realtimeruntime.HeldLine {
	r.t.Helper()
	var line realtimeruntime.HeldLine
	testwait.Until(r.t, "group "+string(group)+" held", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, held := range r.held {
			if held.QueryGroup == group {
				line = held
				return true
			}
		}
		return false
	})
	return line
}

// readerOf is the reader last opened for topic, nil when none was.
func (r *rig) readerOf(topic string) *reader {
	r.mu.Lock()
	defer r.mu.Unlock()
	var last *reader
	for _, opened := range r.readers {
		if opened.topic == topic {
			last = opened
		}
	}
	return last
}

// deliver hands rows over as one message on topic's reader, failing the case when none was opened for it.
func (r *rig) deliver(topic string, rows ...realtimeinput.Row) {
	r.t.Helper()
	read := r.readerOf(topic)
	if read == nil {
		r.t.Fatalf("no reader opened for topic %s", topic)
	}
	read.deliver(rows...)
}

// mustReader is the reader last opened for topic, failing the case when none was.
func (r *rig) mustReader(topic string) *reader {
	r.t.Helper()
	read := r.readerOf(topic)
	if read == nil {
		r.t.Fatalf("no reader opened for topic %s", topic)
	}
	return read
}

// catchUpsOf is the catch-ups opened for topic, in the order they were.
func (r *rig) catchUpsOf(topic string) []*catchUpReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	var opened []*catchUpReader
	for _, caught := range r.catchUps {
		if caught.topic == topic {
			opened = append(opened, caught)
		}
	}
	return opened
}

// opened is how many readers were opened for topic.
func (r *rig) opened(topic string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, opened := range r.readers {
		if opened.topic == topic {
			n++
		}
	}
	return n
}
