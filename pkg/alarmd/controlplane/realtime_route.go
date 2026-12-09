// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// Why a REAL_TIME item is polled rather than read from its table's topic in
// process (016 section 5.4). An item is read in process only when its table
// has a channel record, the realtime input is admitted, the record has
// applied the item, and the item is one the realtime path reads; otherwise it
// is compiled as it was before the realtime path - polled, unaggregated - and
// its Plan carries one of these, the first that holds in this order, as a
// note. The set is closed.
const (
	// ReasonRealtimeChannelAbsent: the item's table has no channel record (a
	// deployment whose strategy publisher writes none), or its record's phase
	// is Detaching: the table is being taken off the realtime path.
	ReasonRealtimeChannelAbsent = "REALTIME_CHANNEL_ABSENT"
	// ReasonRealtimeConditionUnsupported: a condition's method is not one of
	// the six the strategy page offers (contract.RealtimeConditionMethods).
	ReasonRealtimeConditionUnsupported = "REALTIME_CONDITION_UNSUPPORTED"
	// ReasonRealtimeConditionInvalid: a regular-expression condition whose
	// values do not compile as the whole-string match it is judged by.
	ReasonRealtimeConditionInvalid = "REALTIME_CONDITION_INVALID"
	// ReasonRealtimeShapeUnsupported: functions, an expression over the query,
	// more than one query config, or aggregation dimensions.
	ReasonRealtimeShapeUnsupported = "REALTIME_SHAPE_UNSUPPORTED"
	// ReasonRealtimeIntervalUnsupported: a period other than
	// execution.RealtimePeriodSeconds.
	ReasonRealtimeIntervalUnsupported = "REALTIME_INTERVAL_UNSUPPORTED"
	// ReasonRealtimeAlgorithmUnsupported: an algorithm other than a static
	// threshold.
	ReasonRealtimeAlgorithmUnsupported = "REALTIME_ALGORITHM_UNSUPPORTED"
	// ReasonRealtimeInputHeld: not every ready worker reads the realtime
	// input (RealtimeInputAdmission), named in the note's detail.
	ReasonRealtimeInputHeld = "REALTIME_INPUT_HELD"
	// ReasonRealtimeRuleRefused: the channel's rules left the item out, for
	// the writer's reason (its refused items).
	ReasonRealtimeRuleRefused = "REALTIME_RULE_REFUSED"
	// ReasonRealtimeChannelPending: the channel has not applied the item yet,
	// RealtimeChannelMissingAfter not yet past its strategy's update
	// (realtimeUpdatedAt).
	ReasonRealtimeChannelPending = "REALTIME_CHANNEL_PENDING"
	// ReasonRealtimeChannelMissing: the channel has still not applied the
	// item RealtimeChannelMissingAfter past its strategy's update
	// (realtimeUpdatedAt).
	ReasonRealtimeChannelMissing = "REALTIME_CHANNEL_MISSING"
)

// RealtimePolledReasons is the closed set of why a REAL_TIME item is polled,
// in the order the first that holds is taken.
func RealtimePolledReasons() []string {
	return []string{ReasonRealtimeChannelAbsent, ReasonRealtimeConditionUnsupported, ReasonRealtimeConditionInvalid,
		ReasonRealtimeShapeUnsupported, ReasonRealtimeIntervalUnsupported, ReasonRealtimeAlgorithmUnsupported,
		ReasonRealtimeInputHeld, ReasonRealtimeRuleRefused, ReasonRealtimeChannelPending, ReasonRealtimeChannelMissing}
}

// RealtimeChannelMissingAfter is how long after its strategy's update an item
// the channel has not applied stops being pending and is missing: three times
// the longest the channel was seen to take, with a reconciliation round
// besides (016 section 5.4).
const RealtimeChannelMissingAfter = 10 * time.Minute

// realtimeStaticThreshold is the one algorithm the realtime path judges by:
// a point against its thresholds.
const realtimeStaticThreshold = "Threshold"

// RealtimeInputAdmission is whether a round's realtime items may be read in
// process: every ready worker declares the realtime input (016 section 7).
// The zero value admits none.
type RealtimeInputAdmission struct {
	// Admitted is RealtimeInputAdmitted: the capability gate open.
	Admitted bool
	// Known is whether the workers were read; Unaware are the ready workers
	// that do not declare the input, named on the held note.
	Known   bool
	Unaware []string
}

// key is the admission as the round key carries it.
func (admission RealtimeInputAdmission) key() string {
	unaware := append([]string(nil), admission.Unaware...)
	sort.Strings(unaware)
	return fmt.Sprintf("realtime:%t:%t:%s", admission.Admitted, admission.Known, strings.Join(unaware, ","))
}

// RealtimeInput is what a round is told of the realtime input: the admission,
// and the channel records read with the strategies, by table.
type RealtimeInput struct {
	Admission RealtimeInputAdmission
	Channels  map[RealtimeChannelKey]RealtimeChannel
	// SeriesPlans are the realtime Query Groups' readings as each one's
	// current owner reported them, by the identity the group has now - a
	// piece's its own; a group with none is not in it (016 B9 section 11,
	// 3b). The round splits the groups of the last publication by them
	// (piecesOf), and its key carries the pieces it decided, not the
	// readings, which move every period.
	SeriesPlans map[execution.QueryGroupIdentity]SeriesPlanReading
	// Pieces is whether a group may be split into more pieces this round.
	Pieces PieceSplitAdmission

	// pieces is the round's decision, made before its key (decided).
	pieces realtimePieces
}

// readsInProcess is whether the input may read an item in process at all:
// admitted, with a channel record. Otherwise every item is polled, and no
// group is split.
func (input RealtimeInput) readsInProcess() bool {
	return input.Admission.Admitted && len(input.Channels) > 0
}

// decided is the input with the pieces the round splits the groups of
// lastGood, the last publication, into: what its key carries, and what
// BuildCatalog decides again from the same publication.
func (input RealtimeInput) decided(lastGood *PublishedSnapshot) (RealtimeInput, error) {
	pieces, err := input.piecesOf(lastGood)
	if err != nil {
		return RealtimeInput{}, err
	}
	input.pieces = pieces
	return input, nil
}

// realtimeCandidate is what a REAL_TIME item's document compiles to beside
// its polled Plan: its table, its key, when its channel is waited for from
// (realtimeUpdatedAt),
// and either the Plan that reads it in process or why the document is one
// the realtime path does not read. All of it is the document's alone, so it
// is cached with the candidate; which one a round takes is the round's.
type realtimeCandidate struct {
	resultTable string
	key         contract.RealtimeItemKey
	updatedAt   time.Time
	plan        FrozenPlan
	reason      string
	detail      string
}

// realtimeUpdateTime is the strategy document's update_time, in seconds, as
// the Catalog reads it (legacyStrategy.UpdateTime): any JSON number.
type realtimeUpdateTime struct {
	UpdateTime json.Number `json:"update_time"`
}

// realtimeUpdatedAt is when a REAL_TIME item's channel is waited for from:
// its strategy's update_time, or compiledAt - the round this process first
// compiled the document in - for a strategy that names none or names zero.
func realtimeUpdatedAt(document json.RawMessage, compiledAt time.Time) (time.Time, error) {
	var updated realtimeUpdateTime
	if err := json.Unmarshal(document, &updated); err != nil {
		return time.Time{}, err
	}
	if updated.UpdateTime == "" {
		return compiledAt, nil
	}
	seconds, err := updated.UpdateTime.Float64()
	if err != nil {
		return time.Time{}, err
	}
	if seconds <= 0 {
		return compiledAt, nil
	}
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(math.Round(fraction*1e9))).UTC(), nil
}

// compileRealtimeCandidate is the realtime candidate of item, nil when the
// item is not a REAL_TIME one. polled is the item's Plan as polled;
// compiledAt the round compiling the document.
func compileRealtimeCandidate(source SourceStrategy, item legacyItem, polled FrozenPlan, compiledAt time.Time) (*realtimeCandidate, error) {
	configs := make([]legacyQueryConfig, 0, len(item.QueryConfigs))
	realtime := false
	for _, raw := range item.QueryConfigs {
		config, err := decodeLegacyQueryConfig(raw)
		if err != nil {
			return nil, nil
		}
		configs = append(configs, config)
		realtime = realtime || config.AggMethod == "REAL_TIME"
	}
	if !realtime {
		return nil, nil
	}
	strategyID, err := strconv.ParseInt(source.SourceID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("alarmd controlplane: realtime item of strategy %q: %w", source.SourceID, err)
	}
	updatedAt, err := realtimeUpdatedAt(source.Document, compiledAt)
	if err != nil {
		return nil, fmt.Errorf("alarmd controlplane: update_time of strategy %q: %w", source.SourceID, err)
	}
	candidate := &realtimeCandidate{resultTable: configs[0].ResultTableID, updatedAt: updatedAt,
		key: contract.RealtimeItemKey{StrategyID: strategyID, ItemID: item.ID, QueryMD5: item.QueryMD5}}
	conditions, reason, detail := realtimeConditions(configs[0].AggConditions)
	if reason == "" {
		reason, detail = realtimeShapeRefusal(item, configs)
	}
	if reason != "" {
		candidate.reason, candidate.detail = reason, detail
		return candidate, nil
	}
	part := contract.RealtimeItemV2{Item: candidate.key, Metric: configs[0].MetricField, Conditions: conditions}
	if err := part.Validate(); err != nil {
		candidate.reason, candidate.detail = ReasonRealtimeConditionInvalid, dispositionDetail(err.Error())
		return candidate, nil
	}
	plan := polled
	plan.Plan.Realtime = &part
	revision, err := contract.DeriveCanonicalDigestV2("alarmd-plan-semantics-v1", plan.Plan)
	if err != nil {
		return nil, err
	}
	plan.PlanRevision = revision
	// Due two of its periods after its evaluation time, past the latest its
	// period closes by the clock (execution.RealtimeCompletionDeadlineOffsetSeconds);
	// the polled Plan's schedule is left as it was.
	plan.ScheduleSpec.CompletionDeadlineOffsetSeconds = execution.RealtimeCompletionDeadlineOffsetSeconds
	if plan.ScheduleRevision, err = execution.DerivePlanScheduleRevision(plan.ScheduleSpec); err != nil {
		return nil, err
	}
	candidate.plan = plan
	return candidate, nil
}

// realtimeConditions are an item's agg_condition as the realtime path judges
// them, grouped as the polled query groups them (compileConditions): a
// condition with no value dropped with its connector, a group opened on "or"
// and only on it. The polled compile has already refused what it refuses (an
// "or" left in front of nothing); what remains is refused here only for what
// the realtime path cannot judge.
func realtimeConditions(source []legacyCondition) ([][]contract.RealtimeConditionV2, string, string) {
	var groups [][]contract.RealtimeConditionV2
	for index, condition := range source {
		values, err := pythonStringValues(condition.Value)
		if err != nil || len(values) == 0 {
			continue
		}
		if !slices.Contains(contract.RealtimeConditionMethods(), condition.Method) {
			return nil, ReasonRealtimeConditionUnsupported, fmt.Sprintf("condition %d's method %q", index, condition.Method)
		}
		judged := contract.RealtimeConditionV2{Key: condition.Key, Method: condition.Method, Values: values}
		if _, err := judged.Pattern(); err != nil {
			return nil, ReasonRealtimeConditionInvalid, dispositionDetail(err.Error())
		}
		if len(groups) == 0 || condition.Connector == "or" {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], judged)
	}
	return groups, "", ""
}

// realtimeShapeRefusal is why item is a shape, a period or an algorithm the
// realtime path does not read, "" when it reads it.
func realtimeShapeRefusal(item legacyItem, configs []legacyQueryConfig) (string, string) {
	config := configs[0]
	alias := config.Alias
	if alias == "" {
		alias = "a"
	}
	expression := strings.TrimSpace(item.Expression)
	switch {
	case len(configs) != 1:
		return ReasonRealtimeShapeUnsupported, fmt.Sprintf("%d query configs", len(configs))
	case len(item.Functions) != 0 || len(config.Functions) != 0:
		return ReasonRealtimeShapeUnsupported, "functions"
	case expression != "" && !strings.EqualFold(expression, alias):
		return ReasonRealtimeShapeUnsupported, "expression " + strconv.Quote(expression)
	case len(config.AggDimensions) != 0:
		return ReasonRealtimeShapeUnsupported, "agg_dimension " + strings.Join(config.AggDimensions, ",")
	}
	if interval, _, err := itemInterval(item); err != nil || interval != execution.RealtimePeriodSeconds {
		return ReasonRealtimeIntervalUnsupported, fmt.Sprintf("agg_interval %d", interval)
	}
	// The step it is evaluated on, as the polled compile runs it: a shorter
	// one moves the evaluation, and its query delay, off the minute the
	// period is cut on.
	if step, err := itemDetectStep(item, execution.RealtimePeriodSeconds); err != nil || step.Seconds != execution.RealtimePeriodSeconds {
		return ReasonRealtimeIntervalUnsupported, fmt.Sprintf("detect_interval %d", step.Seconds)
	}
	// Thresholds only, and that is what levelPartialCapabilities registers
	// every level of a realtime Plan as proving a point abnormal from a
	// partial period on: widen this and that registration has to tell levels
	// apart.
	for _, algorithm := range item.Algorithms {
		if algorithm.Type != realtimeStaticThreshold {
			return ReasonRealtimeAlgorithmUnsupported, "algorithm " + algorithm.Type
		}
	}
	return "", ""
}

// realtimeRoute is what a round makes of a REAL_TIME item: read in process,
// with the Plan and the facts its Query Group is formed by, or polled for a
// reason. missingAt is when a pending item turns missing, zero otherwise.
type realtimeRoute struct {
	realtime  bool
	plan      FrozenPlan
	facts     execution.QueryPlanFacts
	reason    string
	detail    string
	missingAt time.Time
}

// route decides candidate's item for this round. polledFacts are its polled
// query's facts; identity its strategy's.
func (input RealtimeInput) route(identity SourceIdentity, candidate *realtimeCandidate,
	polledFacts execution.QueryPlanFacts, now time.Time) (realtimeRoute, error) {
	channel, recorded := input.Channels[RealtimeChannelKey{Tenant: identity.TenantID, ResultTable: candidate.resultTable}]
	switch {
	case !recorded:
		return realtimeRoute{reason: ReasonRealtimeChannelAbsent, detail: candidate.resultTable}, nil
	case channel.Phase == RealtimeChannelPhaseDetaching:
		return realtimeRoute{reason: ReasonRealtimeChannelAbsent, detail: candidate.resultTable + " detaching"}, nil
	case candidate.reason != "":
		return realtimeRoute{reason: candidate.reason, detail: candidate.detail}, nil
	case !input.Admission.Admitted:
		return realtimeRoute{reason: ReasonRealtimeInputHeld, detail: realtimeHeldDetail(input.Admission)}, nil
	}
	covered := RealtimeItemRef{StrategyID: candidate.key.StrategyID, ItemID: candidate.key.ItemID, QueryMD5: candidate.key.QueryMD5}
	for _, refused := range channel.RefusedItems {
		if refused.RealtimeItemRef == covered {
			return realtimeRoute{reason: ReasonRealtimeRuleRefused, detail: dispositionDetail(refused.Reason)}, nil
		}
	}
	built := channel.Topic != "" && channel.KafkaCluster != "" && channel.SourceKind != contract.RealtimeSourceUnresolved
	if !built || !slices.Contains(channel.AppliedItems, covered) {
		missingAt := candidate.updatedAt.Add(RealtimeChannelMissingAfter)
		if now.Before(missingAt) {
			return realtimeRoute{reason: ReasonRealtimeChannelPending, missingAt: missingAt}, nil
		}
		return realtimeRoute{reason: ReasonRealtimeChannelMissing}, nil
	}
	facts, err := realtimeFacts(polledFacts, channel, candidate.resultTable)
	if err != nil {
		return realtimeRoute{}, err
	}
	// The Plan carries no query facts of its own: a threshold compiles no
	// data requirement, so its Query Group's facts are the only input it has.
	return realtimeRoute{realtime: true, plan: candidate.plan, facts: facts}, nil
}

// realtimeFacts are a REAL_TIME item's polled facts as its table's topic is
// read instead: everything that says what the data is kept as it was polled,
// so the item's state is the same whichever way it is read, and what only a
// query provider is asked cleared.
func realtimeFacts(polled execution.QueryPlanFacts, channel RealtimeChannel, resultTable string) (execution.QueryPlanFacts, error) {
	facts := polled
	facts.QueryRevision = ""
	facts.Provider = execution.ProviderRealtime
	facts.ProviderRouteRef, facts.QueryList, facts.PromQL, facts.TSDBMap = "", nil, nil, nil
	facts.MetricMerge, facts.NamedOutputs, facts.QueryStepMillis = "", nil, 0
	facts.Realtime = &execution.RealtimeInputFacts{ResultTableID: resultTable, Cluster: channel.KafkaCluster, Topic: channel.Topic,
		SourceKind: channel.SourceKind, PeriodSeconds: execution.RealtimePeriodSeconds}
	return execution.BuildQueryPlanFacts(facts)
}

func realtimeHeldDetail(admission RealtimeInputAdmission) string {
	if !admission.Known {
		return "the workers' capabilities are not known"
	}
	unaware := append([]string(nil), admission.Unaware...)
	sort.Strings(unaware)
	return dispositionDetail("workers not declaring the realtime input: " + strings.Join(unaware, ","))
}

// realtimePolledNote is the note a polled REAL_TIME item's Plan carries.
func realtimePolledNote(sourceID string, route realtimeRoute) ObjectDisposition {
	return ObjectDisposition{SourceID: sourceID, Scope: "PLAN", Disposition: DispositionConfigNoted, Reason: route.reason,
		FieldPath: "items[0].query_configs[*].agg_method", Detail: route.detail}
}

// realtimeItemOf is the realtime item a due Plan is frozen with
// (execution.DuePlan.RealtimeItem): a realtime Plan's own, nil for every
// other, so each Plan of a realtime Query Group reads its input through a
// physical query of its own (016 B3).
func realtimeItemOf(plan FrozenPlan) *contract.RealtimeItemKey {
	if plan.Plan.Realtime == nil {
		return nil
	}
	item := plan.Plan.Realtime.Item
	return &item
}

// levelPartialCapabilities are what each of a Plan's levels may conclude from
// a period read PARTIAL: nothing (REQUIRES_FULL), for every level but a
// realtime Plan's. Those judge each point against thresholds alone - the
// realtime path reads no other algorithm (realtimeShapeRefusal), and a level
// compiles only with one - so they prove a point abnormal from the points
// that arrived (PROVABLE_ABNORMAL_ONLY, with the realtime proof; 016 section
// 11). A trigger counting abnormal points over a window does not change that:
// from a partial period the count is a lower bound, so a level it opens is
// still proven. The no-data level is not among the Plan's levels, and is not
// registered.
func levelPartialCapabilities(plan FrozenPlan, compiled *strategy.CompiledPlan) []execution.LevelPartialCapability {
	capabilities := make([]execution.LevelPartialCapability, 0, compiled.Levels().Len())
	for _, level := range compiled.Levels().All() {
		capability := execution.LevelPartialCapability{LevelID: level.Definition().LevelID, Policy: execution.PartialRequiresFull}
		if plan.Plan.Realtime != nil {
			proof := execution.RealtimePointThresholdProof()
			capability.Policy, capability.Proof = execution.PartialProvableAbnormalOnly, &proof
		}
		capabilities = append(capabilities, capability)
	}
	return capabilities
}

// key is the input as the round key carries it: the admission, the channel
// records as read, by table, digested so the key stays short however many
// items the records list, and the pieces decided.
func (input RealtimeInput) key() string {
	keys := make([]RealtimeChannelKey, 0, len(input.Channels))
	for key := range input.Channels {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(left, right int) bool {
		if keys[left].Tenant != keys[right].Tenant {
			return keys[left].Tenant < keys[right].Tenant
		}
		return keys[left].ResultTable < keys[right].ResultTable
	})
	channels := make([]RealtimeChannel, 0, len(keys))
	for _, key := range keys {
		channels = append(channels, input.Channels[key])
	}
	digest, err := contract.DeriveCanonicalDigestV2("alarmd-realtime-input-round-v1", channels)
	if err != nil {
		digest = "undigestable:" + err.Error()
	}
	return input.Admission.key() + ":" + digest + ":" + input.pieces.key()
}

// earliestOf is the earlier of two moments, a zero one standing for none.
func earliestOf(first, second time.Time) time.Time {
	switch {
	case first.IsZero():
		return second
	case second.IsZero() || first.Before(second):
		return first
	}
	return second
}
