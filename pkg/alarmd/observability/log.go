// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	ComponentTrigger = "trigger"

	StageStartup      = "startup"
	StageDetect       = "detect"
	StageFatal        = "fatal"
	StageShutdown     = "shutdown"
	StageDecisionACK  = "go_decision_ack"
	StageCapacityDrop = "capacity_drop"
	StageOffsetReset  = "offset_reset"

	ResultStarted     = "started"
	ResultBrokerACK   = "broker_ack"
	ResultSuccess     = "success"
	ResultFailed      = "failed"
	ResultSkipped     = "skipped"
	ResultTimeout     = "timeout"
	ResultDropped     = "dropped"
	ResultReleased    = "released"
	ResultRecovered   = "recovered"
	ResultInvalidated = "invalidated"
)

// Logger emits the fixed event envelope used by alarmd. Metric labels remain
// bounded; diagnostic log attributes may include record coordinates and a
// sanitized error, but never payloads or credentials.
type Logger struct {
	component string
	next      *slog.Logger
	writer    *serializedLogWriter
}

// BoundedLogPolicy always records one-time lifecycle transitions. A routine
// stage's success, and a Control Leader round that changed nothing, is
// counted and not written: its facts are in the stage's metrics, and one
// line per Slot of every Query Group was nearly the whole log. Every other
// result goes through the scoped limiter, by reason, stage and Query Group,
// with suppressed counts on the next admitted line. The evaluation on which
// a Query Group's reason changed from its previous Slot is written whatever
// its result (reasonTransitions).
type BoundedLogPolicy struct {
	repeated    RepeatedLogLimiter
	transitions *reasonTransitions
}

// NewScopedBoundedLogPolicy builds the phase-two policy that limits repeated
// lines per (reason, Query Group) bucket and records merged counts.
func NewScopedBoundedLogPolicy(limiter *ScopedLogLimiter) (*BoundedLogPolicy, error) {
	if limiter == nil {
		return nil, errors.New("observability: bounded log policy requires a scoped limiter")
	}
	return &BoundedLogPolicy{repeated: limiter, transitions: newReasonTransitions(limiter.maxScopes)}, nil
}

func (p *BoundedLogPolicy) ShouldLog(observation Observation) bool {
	return p.Admit(observation).Allowed
}

// Admit decides whether the observation is logged, held back, or counted
// and not written, and how many earlier lines of the same bucket were merged
// into a logged one.
func (p *BoundedLogPolicy) Admit(observation Observation) LogAdmission {
	if p != nil && reasonTransitionCandidate(observation) {
		if changed, previous := p.transitions.observe(observation.Trace.QueryGroupKey, observation.Trace.EvaluationTime, observation.ReasonCode); changed {
			return LogAdmission{Allowed: true, Candidate: true, ReasonChanged: true, PreviousReasons: previous}
		}
	}
	if Routine(observation) {
		switch {
		case roundStages[observation.Stage] && roundChanged(observation), cutoverChanged(observation):
			return LogAdmission{Allowed: true, Candidate: true}
		case roundStages[observation.Stage], routineStages[observation.Stage]:
			return LogAdmission{Candidate: true, Unwritten: true}
		}
	}
	if mandatoryLogStage(observation.Stage) || writerPacedLogStage(observation.Stage) || writerPacedLine(observation) || takeoverHeld(observation) {
		return LogAdmission{Allowed: true, Candidate: true}
	}
	if !repeatedLogObservation(observation) || p == nil || p.repeated == nil {
		return LogAdmission{}
	}
	admission := p.repeated.Admit(observation)
	admission.Candidate = true
	return admission
}

// Routine is whether an observation's result is routine for the line: the
// line counts it without writing it (Admit), and an evaluation of one may be
// merged with the routine ones beside it (MergeRoutineEvaluation). One
// function for both, so the two cannot part.
func Routine(observation Observation) bool {
	return routineResult(observation.Result) && !evaluationHeldQuery(observation) && !readAtLimitRound(observation) &&
		!supersededRound(observation) && !slicedRound(observation) && !refusedBySkew(observation)
}

// refusedBySkew is the line of a Slot refused because its Plan's activation record names another state generation than
// the frozen Plan (StateGenerationSkewFacts, kind record): the one place the record can be found from, on a stage whose
// success is otherwise counted and not written. Under the hourly sample, as the Slot is refused again each round; the
// other kind, a formula's, refuses nothing and stays counted.
func refusedBySkew(observation Observation) bool {
	facts := observation.StateGenerationSkew
	return facts != nil && facts.Kind == "record"
}

type LoggingObserver struct {
	logger *Logger
	policy *BoundedLogPolicy
	// written, limited and unwritten count, by stage, the lines this
	// observer wrote, the ones its limiter held back and the routine ones it
	// counted without writing, at the place logStageIndex gives the stage.
	written   []atomic.Uint64
	limited   []atomic.Uint64
	unwritten []atomic.Uint64
}

func NewLoggingObserver(logger *Logger, policy *BoundedLogPolicy) *LoggingObserver {
	return &LoggingObserver{logger: logger, policy: policy, written: make([]atomic.Uint64, len(logStages)),
		limited: make([]atomic.Uint64, len(logStages)), unwritten: make([]atomic.Uint64, len(logStages))}
}

// logStages is every stage a line is counted under: the closed list, which
// holds StageOther for a stage outside it, and logStageIndex each one's
// place.
var logStages = func() []Stage {
	stages := AllStages()
	for _, stage := range stages {
		if stage == StageOther {
			return stages
		}
	}
	return append(stages, StageOther)
}()

var logStageIndex = func() map[Stage]int {
	index := make(map[Stage]int, len(logStages))
	for place, stage := range logStages {
		if _, seen := index[stage]; !seen {
			index[stage] = place
		}
	}
	return index
}()

// LogLineCounts is how many lines the observer wrote, how many its limiter
// held back and how many routine lines it counted without writing, by stage,
// every stage present: which stage fills the log is then a reading of this
// process and not a sample of the log, which on a busy Pod holds minutes. A
// stage outside the closed list counts under StageOther. Unwritten holds the
// routine and Control Leader round stages only, the ones whose success is
// counted and not written; no other stage has an unwritten line to count.
type LogLineCounts struct {
	Written   map[Stage]uint64
	Limited   map[Stage]uint64
	Unwritten map[Stage]uint64
}

// LineCounts reads the counts now.
func (l *LoggingObserver) LineCounts() LogLineCounts {
	counts := LogLineCounts{Written: make(map[Stage]uint64, len(logStageIndex)), Limited: make(map[Stage]uint64, len(logStageIndex)),
		Unwritten: make(map[Stage]uint64, len(routineStages)+len(roundStages))}
	// By the index, the one place countLine adds to for each stage.
	for stage, place := range logStageIndex {
		var written, limited, unwritten uint64
		if l != nil && place < len(l.written) {
			written, limited, unwritten = l.written[place].Load(), l.limited[place].Load(), l.unwritten[place].Load()
		}
		counts.Written[stage], counts.Limited[stage] = written, limited
		if unwrittenStage(stage) {
			counts.Unwritten[stage] = unwritten
		}
	}
	return counts
}

// countLine adds one line of the stage to the count the admission says: a
// routine line counted and not written, a line written, or one held back. An
// evaluation line merged from routine ones counts as the lines it stands
// for (EvaluationsOf), as each was counted before they were merged.
func (l *LoggingObserver) countLine(observation Observation, admission LogAdmission) {
	stage := observation.Stage
	lines := uint64(1)
	if stage == StageEvaluationCompleted {
		lines = uint64(EvaluationsOf(observation))
	}
	place, known := logStageIndex[stage]
	if !known {
		place = logStageIndex[StageOther]
	}
	counts := l.limited
	switch {
	case admission.Unwritten:
		counts = l.unwritten
	case admission.Allowed:
		counts = l.written
	}
	if place < len(counts) {
		counts[place].Add(lines)
	}
}

func New(component string, writer io.Writer) *Logger {
	if writer == nil {
		writer = io.Discard
	}
	locked := &serializedLogWriter{next: writer}
	return &Logger{
		writer:    locked,
		component: component,
		next: slog.New(slog.NewJSONHandler(locked, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})),
	}
}

func Discard(component string) *Logger {
	return New(component, io.Discard)
}

// Info, Warn and Error write a timed event: what the line is about took
// duration, which the line carries as duration_ms, a measured zero
// included. An event nothing timed is written with InfoEvent, WarnEvent or
// ErrorEvent instead.
func (l *Logger) Info(stage, result string, records int, duration time.Duration, attrs ...slog.Attr) {
	l.log(slog.LevelInfo, stage, result, records, duration, true, attrs...)
}

func (l *Logger) Warn(stage, result string, records int, duration time.Duration, attrs ...slog.Attr) {
	l.log(slog.LevelWarn, stage, result, records, duration, true, attrs...)
}

func (l *Logger) Error(stage, result string, records int, duration time.Duration, attrs ...slog.Attr) {
	l.log(slog.LevelError, stage, result, records, duration, true, attrs...)
}

// InfoEvent, WarnEvent and ErrorEvent write a point event, one nothing
// timed - a process starting, a request refused, a probe begun: its line
// carries no duration_ms, where a 0 would read as zero milliseconds.
func (l *Logger) InfoEvent(stage, result string, records int, attrs ...slog.Attr) {
	l.log(slog.LevelInfo, stage, result, records, 0, false, attrs...)
}

func (l *Logger) WarnEvent(stage, result string, records int, attrs ...slog.Attr) {
	l.log(slog.LevelWarn, stage, result, records, 0, false, attrs...)
}

func (l *Logger) ErrorEvent(stage, result string, records int, attrs ...slog.Attr) {
	l.log(slog.LevelError, stage, result, records, 0, false, attrs...)
}

func (l *LoggingObserver) Observe(ctx context.Context, observation Observation) {
	// These facts feed complete counters/gauges. TargetFlow already carries the
	// selected run's decision; do not spend ordinary log quota on every update.
	if observation.Component == ComponentScheduler {
		switch observation.Stage {
		case StageRunnerReturned, StageDispatcherSnapshot, StageQueryPermitWait, StageExpiredRangeReturned:
			return
		case StageSlotWait:
			// Every wait is measured; only a slow one is written down. The
			// ordinary case is thousands a second of a few milliseconds each,
			// answers no question anyone asks, and would push out the lines
			// that do.
			if observation.Duration < SlowSlotWait {
				return
			}
		}
	}
	// A catalog object read is the same kind of fact: one per read, hit
	// included, three hundred a second on a live replica, and complete in
	// object_read_total{kind,result}. It was never written before it had a
	// name -- an unlisted stage is not a workflow stage -- and getting its
	// name must not turn it into the largest line in the log.
	if observation.Component == ComponentControlPlane && observation.Stage == StageObjectRead {
		return
	}
	if l == nil || l.logger == nil || l.logger.next == nil || l.policy == nil {
		return
	}
	observation = NormalizeObservation(observation)
	// Merge the context coordinates before admission so a scoped limiter sees
	// the Query Group the Coordinator attached to ctx.
	observation.Trace = mergeTraceFields(observation.Trace, TraceFieldsFromContext(ctx))
	admission := l.policy.Admit(observation)
	// Counted only where the policy decides a line: written, held back, or
	// a routine stage's success counted and not written. A success outside
	// the workflow stages is not a line at all.
	if admission.Candidate {
		l.countLine(observation, admission)
	}
	if !admission.Allowed {
		return
	}
	l.logger.logObservation(ctx, observation, admission)
}

func (l *Logger) logObservation(ctx context.Context, observation Observation, admission LogAdmission) {
	// Terminal scheduler errors bypass the worker's internal observations.
	// Read typed evidence from the returned error before text is truncated.
	if observation.GapConflict == nil && observation.Err != nil {
		var conflict interface{ GapConflictEvidence() *GapExtensionFacts }
		if errors.As(observation.Err, &conflict) {
			observation.GapConflict = conflict.GapConflictEvidence()
		}
	}
	observation.Trace = mergeTraceFields(observation.Trace, TraceFieldsFromContext(ctx))
	attributes := []slog.Attr{
		slog.String("component", string(observation.Component)),
		slog.String("stage", string(observation.Stage)),
		slog.String("result", string(observation.Result)),
		slog.String("reason_code", string(observation.ReasonCode)),
		slog.String("operation", string(observation.Operation)),
	}
	// Only a measured duration (Timed): a point event's line has none.
	if observation.Timed() {
		attributes = append(attributes, slog.Int64("duration_ms", observation.Duration.Milliseconds()))
	}
	if f := observation.GapExtensions; len(f) > 0 {
		attributes = append(attributes, slog.Any("gap_extensions", f))
	}
	if f := observation.GapConflict; f != nil {
		attributes = append(attributes, slog.Any("gap_conflict", f))
	}
	if f := observation.QueryCooldown; f != nil {
		attributes = append(attributes, slog.Any("query_cooldown", f))
	}
	if f := observation.InputSliceLetGo; f != nil {
		attributes = append(attributes, slog.Any("input_slice_let_go", f))
	}
	// Which outcome, how old the Slot was and how long after the takeover:
	// a Slot given up on for its age is named by its Query Group and minute
	// only with these beside them.
	if f := observation.ReplayTakeover; f != nil {
		attributes = append(attributes, slog.Any("replay_takeover", f))
	}
	// How much time the read would have had and how much it takes: a Slot
	// sent to replay for its readiness is read from these beside its minute.
	if f := observation.SlotDiversion; f != nil {
		attributes = append(attributes, slog.Any("slot_diversion", f))
	}
	if f := observation.QueryTiming; f != nil {
		attributes = append(attributes, slog.Any("query_timing", f))
	}
	if f := observation.ShortPeriodCompletion; f != nil {
		attributes = append(attributes, slog.Any("short_period_completion", f))
	}
	if r := observation.OutputRejection; r != nil {
		attributes = append(attributes, slog.Any("output_rejection", r))
	}
	if kind := observation.OutputFailureKind; kind != "" {
		attributes = append(attributes, slog.String("output_failure_kind", kind), slog.Int64("events_not_written", observation.OutputUnwritten))
	}
	if w := observation.OutputWrite; w != nil {
		// Both numbers, zero included: a success that handed the broker
		// nothing is the case this exists to tell from a write.
		attributes = append(attributes, slog.Int64("messages_published", w.Published), slog.Int64("events_without_message", w.WithoutMessage))
		// The breakdown under its own keys, only the buckets that counted:
		// which protocol dropped which kind, readable from the line itself.
		for _, bucket := range w.WithoutMessageBy {
			if bucket.Events > 0 {
				attributes = append(attributes, slog.Int64("events_without_message_"+bucket.Format+"_"+strings.ToLower(bucket.EventKind), bucket.Events))
			}
		}
	}
	if observation.OutputWireFormat != "" {
		attributes = append(attributes, slog.String("wire_format", observation.OutputWireFormat))
	}
	if matched := observation.PlanSeriesMatched; matched != nil {
		// Zero rendered: a Plan bound to no series is the reading this key
		// exists for, and it is the line a search for the strategy finds.
		attributes = append(attributes, slog.Int("series_matched", *matched))
	}
	if c := observation.CrossPiece; c != nil {
		// What the Slot's pieces 0 read judging their splits; zero said, not dropped.
		attributes = append(attributes, slog.Int("cross_piece_candidates", c.Candidates), slog.Int("cross_piece_by_name", c.ByName))
	}
	if p := observation.PrimaryInput; p != nil {
		// What the query answered, on the completion line: the fact a hole on
		// a window is read against. EMPTY is rendered, not omitted -- it is
		// the reading that says every series was absent from this minute.
		attributes = append(attributes, slog.String("primary_completeness", p.Completeness))
		if p.DataState != "" {
			attributes = append(attributes, slog.String("primary_data_state", p.DataState))
		}
	}
	// How much of the object this round described, on the line, whenever it
	// described less than all of it. Gated on the two counts and not on the
	// named windows: the round these exist for is the one that summarised no
	// window at all -- every series resumed, or none of their State loadable
	// -- and the block below is gated on a named window, so that round is
	// silent there by construction. A count visible only when the thing whose
	// absence it explains is present explains nothing.
	//
	// Levels rides along so the identity a reader checks -- levels plus these
	// two against the series the Slot handled -- is on one line rather than a
	// join across three.
	if c := observation.HistoryCoverage; c != nil && (c.Resumed > 0 || c.Constrained > 0 || c.Superseded > 0) {
		attributes = append(attributes,
			slog.Uint64("history_levels", uint64(c.Levels)),
			slog.Uint64("history_resumed", uint64(c.Resumed)),
			slog.Uint64("history_constrained", uint64(c.Constrained)),
			slog.Uint64("history_superseded", uint64(c.Superseded)))
	}
	if c := observation.HistoryCoverage; c != nil && len(c.Windows) > 0 {
		// The worst named window, on the line: which series, and which minutes
		// it lacks. One window rather than all of them, because the line is
		// read by a person searching for one strategy and the rest are on the
		// row; the count says how many more were named.
		worst := c.Windows[0]
		attributes = append(attributes,
			slog.String("history_worst_series", worst.Series),
			slog.Int64("history_worst_end", worst.End),
			slog.Int("history_windows_named", len(c.Windows)))
		if len(worst.Missing) > 0 {
			attributes = append(attributes, slog.String("history_worst_missing", joinInt64(worst.Missing)))
		}
		if len(worst.Unusable) > 0 {
			attributes = append(attributes, slog.String("history_worst_unusable", joinInt64(worst.Unusable)))
		}
		if worst.GuardReason != "" {
			attributes = append(attributes, slog.String("history_worst_guard", worst.GuardReason))
		}
	}
	if rejected := observation.HistoryCoverageRejected; rejected != nil {
		// The reading the server declined, on the line where the reading
		// would have been: the rule, and the window's series when the rule
		// is about one. A grep for the rule finds every round it refused.
		attributes = append(attributes, slog.String("history_coverage_rejected", string(rejected.Rule)))
		if rejected.Series != "" {
			attributes = append(attributes, slog.String("history_coverage_rejected_series", rejected.Series))
		}
	}
	if counts := observation.OutputWireFormats; len(counts) > 0 {
		// One key per format the batch carried, under the format's own
		// name: a grep for standard_raw_event finds the batches that sent
		// one, and finds nothing only when none did.
		for _, format := range sortedWireFormats(counts) {
			attributes = append(attributes, slog.Int64("wire_format_events_"+format, counts[format]))
		}
	}
	if counts := observation.OutputEventKinds; len(counts) > 0 {
		// The same events once more by kind, under the format's and the
		// kind's own names, so a search for the recovery that should have
		// left on the standard line finds the batch it left in.
		keys := make([]OutputEventKindKey, 0, len(counts))
		for key := range counts {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].Format != keys[j].Format {
				return keys[i].Format < keys[j].Format
			}
			return keys[i].EventKind < keys[j].EventKind
		})
		for _, key := range keys {
			attributes = append(attributes, slog.Int64("wire_format_events_"+key.Format+"_"+strings.ToLower(key.EventKind), counts[key]))
		}
	}
	if f := observation.FrozenStateRenewal; f != nil {
		// The eight numbers on the line, not only on the metric: the line is
		// what a reader of one Slot has, and without them frozen_state_renewed
		// said a renewal happened and nothing about it.
		attributes = append(attributes, slog.Any("frozen_state_renewal", f))
	}
	if f := observation.DispatchTurnaway; f != nil {
		attributes = append(attributes, slog.Any("dispatch_turnaway", f))
	}
	if f := observation.ViewStream; f != nil {
		attributes = append(attributes, slog.Any("view_stream", f))
	}
	if f := observation.StateAlreadyApplied; f != nil && !f.Empty() {
		for key, count := range f.Counts {
			attributes = append(attributes, slog.Int64("state_already_applied_"+string(key.Site)+"_"+string(key.Kind), count))
		}
		if f.Skew != nil {
			attributes = append(attributes, slog.Any("state_revision_skew", f.Skew))
		}
	}
	// A skip of what a later Slot already wrote, on the skip's own line and
	// on the Slot's completion: which site, how many, and the sample whose
	// two versions say how far ahead the store was.
	if f := observation.StateSuperseded; f != nil && f.Count > 0 {
		attributes = append(attributes, slog.Int64("state_superseded_"+string(NormalizeStateSupersededSite(f.Site)), f.Count))
		if f.Sample != nil {
			attributes = append(attributes, slog.Any("state_superseded_sample", f.Sample))
		}
	}
	if f := observation.SlotSuperseded; f != nil && f.Series > 0 {
		attributes = append(attributes, slog.Uint64("superseded_series", uint64(f.Series)))
		if f.Sample != nil {
			attributes = append(attributes, slog.Any("superseded_sample", f.Sample))
		}
	}
	if f := observation.StateVersionConflict; f != nil && !f.Empty() {
		for key, count := range f.Counts {
			attributes = append(attributes, slog.Int64("state_version_conflict_"+string(key.Site)+"_"+string(key.Kind), count))
		}
		if len(f.Samples) > 0 {
			attributes = append(attributes, slog.Any("state_version_conflict_samples", f.Samples))
		}
	}
	if f := observation.StateApplyChunk; f != nil {
		attributes = append(attributes, slog.Int("chunk_index", f.Index), slog.Int("chunk_count", f.Count),
			slog.Int64("applied_keys", f.AppliedKeys), slog.Int64("applied_bytes", f.AppliedBytes), slog.Int64("elapsed_ms", f.ElapsedMillis))
		if len(f.RefusalRules) > 0 {
			attributes = append(attributes, slog.String("state_refusal_rules", strings.Join(f.RefusalRules, ",")))
		}
		if f.RefusalText != "" {
			attributes = append(attributes, slog.String("state_refusal_text", f.RefusalText))
		}
		if f.LegacyRecordIDs > 0 {
			attributes = append(attributes, slog.Int("state_legacy_record_ids", f.LegacyRecordIDs))
		}
	}
	if f := observation.CapacityRejection; f != nil {
		attributes = append(attributes, slog.String("capacity_phase", f.Phase), slog.Uint64("capacity_shared_used", f.SharedUsed), slog.Uint64("capacity_requested", f.Requested), slog.Uint64("capacity_limit", f.Limit))
		if f.OwnUsed != nil {
			attributes = append(attributes, slog.Uint64("capacity_own_used", *f.OwnUsed))
		}
		if f.OthersUsed != nil {
			attributes = append(attributes, slog.Uint64("capacity_others_used", *f.OthersUsed))
		}
		// Every budget's own usage, so the refusal can be read against the ones
		// that did not refuse. capacity_budget names which was reached; without
		// these the line cannot say whether the rest were anywhere near theirs.
		for _, usage := range f.Usage {
			attributes = append(attributes,
				slog.Uint64("capacity_own_"+string(usage.Budget), usage.OwnUsed),
				slog.Uint64("capacity_limit_"+string(usage.Budget), usage.Limit))
		}
	}
	if f := observation.SlotBudgetUsage; f != nil {
		attributes = append(attributes, slog.Any("slot_budget_usage", f))
	}
	// Flat, so a log query can group a Query Group's failed attempts by them.
	if f := observation.SliceAttempt; f != nil {
		attributes = append(attributes,
			slog.Uint64("input_slices", f.InputSlices),
			slog.Uint64("input_slice_timeouts", f.InputSliceTimeouts),
			slog.Uint64("input_slice_timeout_deepening", f.InputSliceTimeoutDeepening),
			slog.Uint64("shape_leaves", f.ShapeLeaves),
			slog.String("timed_out_slice", f.TimedOutSlice),
			slog.Bool("timed_out_slice_truncated", f.TimedOutSliceTruncated),
			slog.Int("timed_out_slice_bytes", f.TimedOutSliceBytes))
	}
	if f := observation.WarmingPeak; f != nil {
		attributes = append(attributes,
			slog.Time("warming_hour_start", f.HourStart),
			slog.Int64("warming_writes", f.Writes),
			slog.Int("warming_minutes", f.MinutesWithWrites),
			slog.Int64("warming_median_minute_writes", f.MedianMinuteWrites),
			slog.Time("warming_peak_minute", f.PeakMinute),
			slog.Int64("warming_peak_minute_writes", f.PeakMinuteWrites),
			slog.Any("warming_peak_groups", f.PeakGroups))
	}
	// Flat, so a log query can filter and group on them.
	if f := observation.InPlaceWait; f != nil {
		attributes = append(attributes,
			slog.Uint64("inplace_waits", uint64(f.Waits)),
			slog.Int64("inplace_wait_ms", f.TotalMillis),
			slog.Int64("inplace_longest_ms", f.LongestMillis),
			slog.Uint64("inplace_sent_before", uint64(f.SentBeforeFirstWait)),
			slog.Int64("inplace_wait_before_any_sent_ms", f.BeforeAnySentMillis),
			slog.Uint64("inplace_held_input_bytes", f.HeldInputBytes),
			slog.Uint64("inplace_held_prepared_bytes_estimate", f.HeldPreparedBytes))
	}
	// Flat keys rather than an object, under its own condition: the two
	// answer different questions and a row can carry either without the
	// other.
	//
	// Flat because this line has already paid for the other choice once. A
	// nested held_by shipped here and was invisible to anything filtering the
	// line, and the rows that most needed it carried no cause at all. This
	// field exists to be filtered on -- "which Slots spent their period
	// waiting for records" is the question -- so it is written the way the
	// rest of the line is. The neighbour above is the known exception: it
	// predates this and is nested, so its members are readable on a row and
	// not selectable by one.
	if f := observation.SlotTiming; f != nil {
		attributes = appendSlotTiming(attributes, f)
	}
	if f := observation.SlotExecuteSlow; f != nil {
		// Flat, as the phases are on slot_completed and under their names, so
		// a reader filters the slow ones the way it filters the rest.
		attributes = append(attributes,
			slog.Int64("period_seconds", f.PeriodSeconds),
			slog.Int64("threshold_ms", f.ThresholdMillis),
			slog.Float64("execution_slot_wait_ms", f.ExecutionSlotWaitMillis),
			slog.Int64("query_permit_wait_ms", f.QueryPermitWaitMillis),
			slog.Int64("query_permit_wait_ms_max", f.QueryPermitWaitMillisMax),
			slog.Uint64("query_wait_millis", f.QueryWaitMillis),
			slog.Uint64("query_body_millis", f.QueryBodyMillis),
			slog.Uint64("query_wait_millis_max", f.QueryWaitMillisMax),
			slog.Uint64("query_body_millis_max", f.QueryBodyMillisMax),
			slog.Uint64("query_body_micros", f.QueryBodyMicros),
			slog.Uint64("query_body_micros_max", f.QueryBodyMicrosMax),
			slog.Uint64("input_slices", f.InputSlices),
			slog.Uint64("input_slice_tail_millis", f.InputSliceTailMillis),
			slog.Uint64("input_slice_tail_millis_max", f.InputSliceTailMillisMax))
		attributes = appendSlotTiming(attributes, &f.Timing)
	}
	if observation.CapacityBudget != "" {
		attributes = append(attributes, slog.String("capacity_budget", string(observation.CapacityBudget)))
	}
	if observation.SourceKind != "" {
		attributes = append(attributes, slog.String("source_kind", string(observation.SourceKind)))
	}
	attributes = appendObservationCounts(attributes, observation.Counts)
	attributes = appendStatePreflightTiming(attributes, observation)
	attributes = appendTraceFields(attributes, observation.Trace)
	if len(observation.QueryCodec) > 0 {
		attributes = append(attributes, slog.Any("query_codecs", observation.QueryCodec))
	}
	if f := observation.QueryFailure; f != nil {
		attributes = append(attributes, slog.String("failure_stage", f.Stage), slog.String("failure_category", f.Category), slog.String("failure_code", f.Code))
		if f.Detail != "" {
			attributes = append(attributes, slog.String("failure_detail", f.Detail))
		}
		if f.HTTPStatus != 0 {
			attributes = append(attributes, slog.Int("failure_http_status", f.HTTPStatus))
		}
		if f.SliceTimeout != "" {
			attributes = append(attributes, slog.String("slice_timeout", f.SliceTimeout), slog.String("slice_timeout_cause", f.SliceTimeoutCause))
		}
		// The class and the provider's trace id only: the excerpt can echo the
		// request and stays with the Query Group's last failure.
		rejectionTrace := false
		if r := f.Rejection; r != nil {
			attributes = append(attributes, slog.String("failure_rejection_class", r.Class))
			if r.TraceID != "" {
				attributes = append(attributes, slog.String("failure_provider_trace_id", r.TraceID))
				rejectionTrace = true
			}
		}
		if f.Request != nil && f.Detail != "" {
			// The request's own failure: its transport or body detail beside
			// which deadline was on it.
			attributes = append(attributes, slog.String("transport_detail", f.Detail))
		}
		// The trace id the request was sent with, for a failure with no
		// rejection to name the provider's: a timeout, a cut connection, an
		// answer that broke.
		attributes = appendQueryRequestAttributes(attributes, f.Request, !rejectionTrace)
		attributes = appendQueryPlannedAttributes(attributes, f.Planned)
		if volume := f.Volume; volume != nil {
			attributes = append(attributes, slog.Uint64("failure_bytes_read", volume.BytesRead),
				slog.Uint64("failure_series_delivered", volume.SeriesDelivered))
		}
		if timing := f.Timing; timing != nil {
			attributes = append(attributes, slog.Int64("failure_settle_ms", timing.SettleMillis), slog.Int64("failure_start_late_ms", timing.StartLateMillis),
				slog.Int64("failure_budget_ms", timing.BudgetMillis), slog.Int64("failure_elapsed_ms", timing.ElapsedMillis),
				slog.Int64("failure_local_ms", timing.LocalMillis))
		}
	}
	// A degraded answer the provider gave without failing - partial, empty -
	// names the request it answered by the same keys.
	attributes = appendQueryRequestAttributes(attributes, observation.QueryRequest, true)
	// The answer the query service may have cut: the source and the
	// dimension whose level held its bucket cap, for each such query.
	for _, cut := range observation.QueryTruncation {
		attributes = append(attributes, slog.String("answer_truncation", "terms_cut_suspected"),
			slog.String("truncation_source", cut.Source), slog.String("truncation_dimension", cut.Dimension))
	}
	if parts := observation.QueryParts; len(parts) > 0 {
		attributes = append(attributes, slog.Any("query_parts", parts))
	}
	// The points the answers' normalization let go, by reason.
	if dropped := observation.QueryPointsDropped; dropped != nil {
		attributes = append(attributes, slog.Any("points_dropped", dropped))
	}
	if observation.RuntimeConfig != nil {
		attributes = append(attributes, slog.Any("runtime_config", observation.RuntimeConfig))
	}
	if facts := observation.SourceWithheld; facts != nil {
		attributes = append(attributes,
			slog.String("withheld_disposition", facts.Disposition),
			slog.String("withheld_reason", facts.Reason),
		)
		if facts.Field != "" {
			attributes = append(attributes, slog.String("withheld_field", facts.Field))
		}
		if facts.Detail != "" {
			attributes = append(attributes, slog.String("withheld_detail", facts.Detail))
		}
		if facts.AbsentSince > 0 {
			attributes = append(attributes, slog.Int64("withheld_absent_since", facts.AbsentSince))
		}
		if facts.Dropped > 0 {
			attributes = append(attributes, slog.Int("withheld_dropped", facts.Dropped))
		}
	}
	if facts := observation.NoDataCensus; facts != nil {
		// Written even when it is none, which is the whole reason it is here.
		// Somebody looking for why no-data detection reported nothing greps
		// this stage and finds no line at all, and no line means either "this
		// worker has no such Plan" or "it had them and none reached a
		// decision". The zero is the answer to that question.
		attributes = append(attributes, slog.Int("no_data_plans", facts.Plans))
	}
	if facts := observation.ScheduleCutover; facts != nil && facts.Result != "success" {
		// Both, and on every failure. A cutover that says only that it failed
		// leaves a reader with a whole population to search and no cause; these
		// two are the difference between that and one line to act on.
		attributes = append(attributes,
			slog.String("cutover_reason", facts.Reason),
			slog.String("cutover_query_group", facts.QueryGroup),
		)
	}
	if facts := observation.ScheduleCutover; facts != nil && facts.Result == "success" {
		// What the cutover did, and to which Query Groups: a reading of the
		// Slots an edit reached joins its Query Groups against these.
		for _, decision := range []string{"kept", "revised", "cut", "added", "retired", "blocked"} {
			attributes = append(attributes, slog.Int("cutover_"+decision, facts.QueryGroups[decision]))
		}
		for _, decision := range ScheduleCutoverSampledDecisions {
			if facts.QueryGroups[decision] > 0 {
				attributes = append(attributes, slog.Any("cutover_"+decision+"_sample", facts.Samples[decision]),
					slog.Int("cutover_"+decision+"_truncated", facts.SamplesTruncated[decision]))
			}
		}
	}
	if facts := observation.SlotWait; facts != nil {
		// Reached only for a wait past the threshold, which is the attempt
		// that has something to explain.
		attributes = append(attributes, slog.String("slot_wait", facts.Wait))
	}
	if facts := observation.SeriesNotEvaluated; facts != nil {
		attributes = append(attributes, slog.Any("series_not_evaluated_plans", facts.Plans))
		if facts.PlansTruncated > 0 {
			attributes = append(attributes, slog.Int("series_not_evaluated_plans_truncated", facts.PlansTruncated))
		}
		if facts.SuppressedSlots > 0 {
			attributes = append(attributes, slog.Uint64("series_not_evaluated_suppressed_slots", facts.SuppressedSlots),
				slog.Uint64("series_not_evaluated_suppressed_series", facts.SuppressedSeries))
		}
	}
	if facts := observation.ExecutionSlotWait; facts != nil && facts.Waited() {
		// Only a dispatch that waited: the line of a Slot that found a slot
		// free has nothing to say about it.
		attributes = append(attributes, slog.Float64("execution_slot_wait_ms", facts.WaitMillis),
			slog.String("execution_slot_wait_cohort", facts.Cohort))
	}
	if facts := observation.CrossPieceWatermark; facts != nil {
		attributes = append(attributes,
			slog.String("cross_piece_tenant_id", facts.TenantID), slog.String("cross_piece_business_id", facts.BusinessID),
			slog.String("cross_piece_strategy_id", facts.StrategyID), slog.String("cross_piece_generation", facts.Generation),
			slog.Int("cross_piece_pieces", facts.Pieces), slog.Int64("cross_piece_confirmed", facts.Confirmed))
		if facts.StuckReason != "" {
			attributes = append(attributes, slog.Int64("cross_piece_stuck_since", facts.StuckSince),
				slog.Int("cross_piece_stuck_piece", facts.StuckPiece), slog.String("cross_piece_stuck_reason", facts.StuckReason))
		}
	}
	if facts := observation.SegmentFallback; facts != nil {
		attributes = append(attributes,
			slog.String("segment_fallback_tenant_id", facts.TenantID), slog.String("segment_fallback_business_id", facts.BusinessID),
			slog.String("segment_fallback_strategy_id", facts.StrategyID), slog.String("segment_fallback_generation", facts.Generation),
			slog.Int("segment_fallback_page", facts.Page), slog.String("segment_fallback_result", facts.Result),
			slog.Int64("segment_fallback_since_renewal_ms", facts.SinceRenewalMillis),
			slog.Int64("segment_fallback_renewal_ttl_ms", facts.RenewalTTLMillis), slog.Int64("segment_fallback_ttl_now_ms", facts.TTLNowMillis),
			slog.Int64("segment_fallback_interval_s", facts.IntervalSeconds),
			slog.Int64("segment_fallback_last_mark_evaluation_time", facts.LastMarkEvaluationTime),
			slog.Uint64("segment_fallback_suppressed", facts.Suppressed))
		if facts.Shard != "" {
			attributes = append(attributes, slog.String("segment_fallback_shard", facts.Shard))
		}
	}
	if facts := observation.RangeGate; facts != nil {
		// The word plus the values it was derived from. Without the values the
		// word cannot be checked, and this word exists precisely because the
		// previous reading -- a GAP_SKIPPED completion -- could not be.
		attributes = append(attributes,
			slog.String("range_gate", facts.Outcome),
			slog.Int64("range_gate_progress_next_slot", facts.ProgressNextSlot),
			slog.Int64("range_gate_expected_next_slot", facts.ExpectedNextSlot),
			slog.Bool("range_gate_unfinished_slot", facts.UnfinishedSlotPresent),
		)
		if facts.UnfinishedSlotPresent {
			attributes = append(attributes,
				slog.Int64("range_gate_unfinished_evaluation_time", facts.UnfinishedSlotEvaluationTime))
		}
		// The two candidate bounds, on the refusals that computed them. They
		// were on the facts and on no line: the word steps_below_one says the
		// range would be shorter than two Slots and nothing about which of the
		// two bounds held it there, which is the difference between a Query
		// Group barely past its window and one whose deadline has only just
		// passed. Not emitted as zeroes when they were never computed, for the
		// same reason bounds_known exists at all.
		if facts.BoundsKnown {
			attributes = append(attributes,
				slog.Bool("range_gate_bounds_known", true),
				slog.Int64("range_gate_distance_bound", facts.DistanceBound),
				slog.Int64("range_gate_deadline_bound", facts.DeadlineBound),
			)
		}
	}
	if facts := observation.RangeDistance; facts != nil {
		// The numbers that sized a range given up on for distance: how far
		// behind the head and past its own deadline, which of the two bounds
		// held, how wide it was built and from which Slot. They were on the
		// facts and on no line, so the line said the range was skipped and
		// nothing a reader could check that by.
		attributes = append(attributes,
			slog.String("range_bound_by", facts.BoundBy),
			slog.Int64("range_head_steps", facts.HeadSteps),
			slog.Int64("range_deadline_steps", facts.DeadlineSteps),
			slog.Int64("range_steps", facts.Steps),
			slog.Uint64("range_slot_count", uint64(facts.SlotCount)),
			slog.Int64("range_first_evaluation_time", facts.FirstEvaluationTime),
			slog.Int64("range_interval_seconds", facts.IntervalSeconds),
			slog.Uint64("range_max_replay_slots", uint64(facts.MaxReplaySlots)),
		)
	}
	if facts := observation.ReplayExpiry; facts != nil {
		// The reason on every expiry, and the two compared instants on the one
		// that reports a defect. A Slot that says only that it was skipped
		// leaves the reader unable to tell a worker that fell behind from a
		// readiness rule that will skip every Slot of that period for ever.
		attributes = append(attributes,
			slog.String("replay_expiry_reason", facts.Reason),
			slog.Uint64("replay_distance", uint64(facts.Distance)),
		)
		if facts.DistanceBoundaryUnixMilli != 0 {
			attributes = append(attributes,
				slog.Int64("replay_ready_at", facts.ReadyAtUnixMilli),
				slog.Int64("replay_distance_boundary", facts.DistanceBoundaryUnixMilli),
			)
		}
		attributes = appendHeldByAttributes(attributes, facts.HeldBy)
	}
	attributes = appendSlotSkippedAttributes(attributes, observation.SlotSkipped)
	attributes = appendPlanScopeAttributes(attributes, observation.PlanScope)
	attributes = appendRequestTargetsAttributes(attributes, observation.RequestTargets)
	attributes = appendHeldByAttributes(attributes, observation.HeldBy)
	attributes = appendDivertDecisionAttributes(attributes, observation.DivertDecision)
	attributes = appendQueryBudgetAttributes(attributes, observation.QueryBudget)
	attributes = appendSlotCompletionKind(attributes, observation.SlotCompletionKind)
	attributes = appendCompletionCause(attributes, observation)
	attributes = appendEvaluationOutcome(attributes, observation)
	attributes = appendReadinessDeferral(attributes, observation.ReadinessDeferral)
	attributes = appendMissedRoundsRead(attributes, observation.MissedRoundsRead)
	if facts := observation.SegmentContent; facts != nil {
		attributes = append(attributes, slog.String("segment_content", facts.State))
	}
	if facts := observation.NoDataSlot; facts != nil {
		attributes = append(attributes,
			slog.String("no_data_outcome", facts.Outcome),
			slog.Int("no_data_outcome_plans", facts.Plans),
		)
	}
	if facts := observation.NoDataAbsence; facts != nil {
		// Every count, zeros included: the horizon a deployment has switched
		// on shows up here as expired and suppressed moving off zero, and a
		// line that omitted the zeros would leave "nothing expired" and "this
		// build does not report expiry" indistinguishable.
		attributes = append(attributes,
			slog.String("no_data_outcome", facts.Outcome),
			slog.Int64("no_data_horizon_seconds", facts.HorizonSeconds),
			slog.String("no_data_horizon_source", facts.HorizonSource),
			slog.String("no_data_roster_source", facts.RosterSource),
			slog.Uint64("no_data_expected", facts.Expected),
			slog.Uint64("no_data_present", facts.Present),
			slog.Uint64("no_data_absent", facts.Absent),
			slog.Uint64("no_data_unavailable", facts.Unavailable),
			slog.Uint64("no_data_dropped", facts.Dropped),
			slog.Uint64("no_data_expired", facts.Expired),
			slog.Uint64("no_data_suppressed", facts.Suppressed),
			slog.Uint64("no_data_manual_closed", facts.ManualClosed),
			// The ages beside the count, zeros included, for the same reason
			// as the counts: whether the horizon can reach anything is read
			// from the last bucket being zero or not.
			slog.Uint64("no_data_absent_this_round", facts.AbsentAges.ThisRound),
			slog.Uint64("no_data_absent_under_hour", facts.AbsentAges.UnderHour),
			slog.Uint64("no_data_absent_under_day", facts.AbsentAges.UnderDay),
			slog.Uint64("no_data_absent_day_or_more", facts.AbsentAges.DayOrMore),
		)
	}
	if facts := observation.TargetResolution; facts != nil {
		attributes = append(attributes,
			slog.String("strategy_id", facts.StrategyID),
			slog.String("target_resolution", facts.State),
			slog.Int("target_selectors", len(facts.Selectors)),
		)
		if facts.ScopeGroups {
			attributes = append(attributes, slog.Bool("target_scope_groups", true))
		}
		if facts.StaleAgeSeconds > 0 {
			attributes = append(attributes, slog.Int64("resolved_from_stale_snapshot_age_seconds", facts.StaleAgeSeconds))
		}
		for _, selector := range facts.Selectors {
			if selector.State == "OK" && !selector.NodeMissing && !selector.NodeForeign {
				continue
			}
			// Only the selectors with something to say are on the line: an
			// unavailable or incomplete one, an empty one, a dangling node.
			line := selector.Kind + " " + selector.ID + " " + selector.State + " " + selector.Reason +
				" kept=" + strconv.Itoa(selector.Kept) + " dropped=" + strconv.Itoa(selector.Dropped)
			if len(selector.DroppedMembers) > 0 {
				line += " dropped_members=" + strings.Join(selector.DroppedMembers, ",")
			}
			attributes = append(attributes, slog.String("target_selector", line))
		}
	}
	if observation.GapApplySite != "" {
		attributes = append(attributes, slog.String("gap_apply_site", observation.GapApplySite))
	}
	if call := observation.StoreCall; call != nil {
		attributes = append(attributes,
			slog.String("store_call_client", call.Client), slog.String("store_call_caller", call.Caller),
			slog.String("store_call_reason", call.Reason), slog.Int64("store_call_waited_ms", call.Waited.Milliseconds()))
		if call.LeftKnown {
			attributes = append(attributes, slog.Int64("store_call_left_ms", call.Left.Milliseconds()))
		}
	}
	if facts := observation.GapStatements; facts != nil {
		attributes = append(attributes,
			slog.String("gap_statements_shape", facts.Shape),
			slog.Int("gap_statements", facts.Statements),
			slog.String("gap_statements_before_events", strings.Join(facts.BeforeEvents, ",")),
			slog.String("gap_statements_after_state", strings.Join(facts.AfterState, ",")))
	}
	if facts := observation.GapProgress; facts != nil {
		// Both numbers, on every line. The question these answer is "how far
		// has this guard got", and k alone answers it only for a reader who
		// already knows N -- which varies by strategy, because it is the
		// largest history requirement across that strategy's Levels.
		attributes = append(attributes,
			slog.String("gap_scope", facts.Scope),
			slog.String("gap_scope_status", facts.Status),
			slog.String("gap_scope_reason", facts.Reason),
			slog.Uint64("gap_full_slots_required", uint64(facts.Required)),
			slog.Uint64("gap_full_slots_observed", uint64(facts.Observed)),
			slog.String("gap_progress", facts.Progress),
		)
	}
	if facts := observation.NoDataManualClose; facts != nil {
		attributes = append(attributes,
			slog.Uint64("no_data_manual_close_dropped", uint64(facts.Dropped)),
			slog.Bool("no_data_manual_close_check_failed", facts.CheckFailed),
		)
	}
	if facts := observation.NoDataMemoryRead; facts != nil && facts.ManualClosesUnread {
		attributes = append(attributes, slog.Bool("no_data_manual_closes_unread", true))
	}
	if facts := observation.NoDataMemoryWrite; facts != nil {
		// Both, always. The outcome alone makes a reader remember which of the
		// five mean the record was kept, and that is the question they came
		// with; stored alone loses which situation it was.
		attributes = append(attributes,
			slog.String("no_data_memory_outcome", facts.Outcome),
			slog.Bool("no_data_memory_stored", facts.Stored),
		)
		if facts.DerivedFrom != "" {
			attributes = append(attributes, slog.String("no_data_memory_derived_from", facts.DerivedFrom))
		}
		if conflict := facts.Conflict; conflict != nil {
			// Which comparison failed and both sides of it. A conflict carries
			// no reason code -- it is not a rejection -- so without these the
			// line says the write was refused and nothing about why, which is
			// what a fleet-wide refusal looked like for a day.
			attributes = append(attributes,
				slog.String("no_data_memory_conflict", conflict.Kind),
				slog.Uint64("no_data_memory_expected_revision", conflict.ExpectedRevision),
				slog.Uint64("no_data_memory_stored_revision", conflict.StoredRevision),
			)
			if conflict.Persisted != "" || conflict.Proposed != "" {
				attributes = append(attributes,
					slog.String("no_data_memory_persisted_digest", conflict.Persisted),
					slog.String("no_data_memory_proposed_digest", conflict.Proposed),
				)
			}
		}
	}
	if facts := observation.NoDataMemoryRefusal; facts != nil {
		attributes = append(attributes, slog.String("no_data_memory_refusal", facts.Reason))
		if facts.Record != "" {
			// Both numbers together or neither. A reader given the measurement
			// with no bound, or the bound with no measurement, cannot tell how
			// far over it is, which is the only question this line exists to
			// answer.
			attributes = append(attributes,
				slog.String("no_data_memory_record", facts.Record),
				slog.Int("no_data_memory_groups", facts.Groups),
				slog.Int("no_data_memory_limit", facts.Limit),
				slog.String("no_data_memory_limit_source", facts.LimitSource),
			)
			if facts.Bytes > 0 {
				attributes = append(attributes, slog.Uint64("no_data_memory_bytes", facts.Bytes))
			}
		}
	}
	if facts := observation.StateGenerationSkew; facts != nil {
		attributes = append(attributes,
			slog.String("state_generation_skew_kind", facts.Kind),
			slog.String("state_generation_skew_strategy_id", facts.StrategyID),
		)
	}
	if facts := observation.StateCarry; facts != nil {
		attributes = append(attributes,
			slog.String("state_carry_scope", facts.Scope),
			slog.String("state_carry_result", facts.Result),
			slog.Int("state_carry_count", facts.Count),
		)
	}
	if facts := observation.StateCacheMismatch; facts != nil {
		attributes = append(attributes,
			slog.Int("state_cache_mismatch_count", facts.Count),
			slog.String("state_cache_mismatch_strategy_id", facts.StrategyID),
			slog.String("state_cache_mismatch_kind", facts.Kind),
			slog.String("state_cache_mismatch_field", facts.Field),
		)
	}
	if facts := observation.ActivationHold; facts != nil {
		attributes = append(attributes,
			slog.Int("activation_reappeared", facts.Reappeared),
			slog.Int("activation_held", facts.Held),
			slog.Int64("activation_held_max_age_seconds", facts.MaxAgeSeconds),
			slog.Bool("activation_held_samples_truncated", facts.Truncated),
			slog.Any("activation_held_samples", facts.Samples),
		)
	}
	if facts := observation.DrainingQG; facts != nil {
		attributes = append(attributes,
			slog.Int("draining_total", facts.Total),
			slog.Int("draining_undrained", facts.Undrained),
			slog.Int("draining_isolated", facts.Isolated),
			slog.Int("draining_retired", facts.Retired),
			slog.Int("draining_cursor_pruned", facts.CursorPruned),
			slog.Bool("draining_samples_truncated", facts.Truncated),
			slog.Any("draining_samples", facts.Samples),
		)
	}
	if facts := observation.Rebalance; facts != nil {
		attributes = append(attributes,
			slog.Int("rebalance_ready_workers", facts.ReadyWorkers),
			slog.Int("rebalance_assigned", facts.Assigned),
			slog.Int("rebalance_target", facts.Target),
			slog.Int("rebalance_most_owned", facts.MostOwned),
			slog.Int("rebalance_least_owned", facts.LeastOwned),
			slog.Int("rebalance_batch", facts.Batch),
			slog.Int("rebalance_planned_moves", facts.PlannedMoves),
			slog.Int("rebalance_published_moves", facts.PublishedMoves),
			slog.Int("rebalance_conflicts", facts.Conflicts),
			slog.Int("rebalance_replaced", facts.Replaced),
			slog.Int("rebalance_replacements_deferred", facts.Deferred),
			slog.Int("rebalance_unplaceable", facts.Unplaceable),
			slog.Int("rebalance_declined_everywhere", facts.DeclinedEverywhere),
			slog.Int("rebalance_capability_held", facts.CapabilityHeld),
			slog.Int("rebalance_refused", refusedTotal(facts.Refused)),
			slog.Any("rebalance_refused_by", facts.Refused),
			slog.Bool("rebalance_paused", facts.Paused),
			slog.Float64("rebalance_paused_for_seconds", facts.PausedForSeconds),
			slog.Bool("rebalance_owned_truncated", facts.Truncated),
			slog.Any("rebalance_owned", facts.Owned),
			slog.Bool("rebalance_moves_truncated", facts.MovesTruncated),
			slog.Any("rebalance_moves", facts.Moves),
		)
		if bytes := facts.Bytes; bytes != nil {
			// The byte-constraint round's counts, zeros included, for the
			// same reason: judged and unread together say whether the round
			// could judge at all, and a round that moved nothing because it
			// judged nothing reads identically to one that found nothing to
			// move without them. The per-Worker lists stay on the page; the
			// overloaded one is here because it is the actionable half and
			// is bounded by the fleet.
			attributes = append(attributes,
				slog.Int("byte_constraint_judged", bytes.Judged),
				slog.Int("byte_constraint_unread", bytes.Unread),
				slog.Int("byte_constraint_pool_unknown", len(bytes.PoolUnknown)),
				slog.Int("byte_constraint_unsettled", len(bytes.Unsettled)),
				slog.Uint64("byte_constraint_unread_estimate_bytes", bytes.UnreadEstimate),
				slog.Any("byte_constraint_overloaded", bytes.Overloaded),
				slog.Int("byte_constraint_planned_moves", bytes.PlannedMoves),
				slog.Int("byte_constraint_published_moves", bytes.PublishedMoves),
				// How the round judged and why (014 C1 section 8): by
				// occupancy or the sum of peaks, the ready Workers whose
				// missing high-water made it the sum, every Worker over the
				// line, a new Leader's first hour, and the Query Groups past
				// every other share. Zeros included: false and none are the
				// readings a lost field would fake.
				slog.String("byte_constraint_judgement", bytes.Judgement),
				slog.Any("byte_constraint_not_reporting", bytes.NotReporting),
				slog.Bool("byte_constraint_all_over", bytes.AllOver),
				slog.Bool("byte_constraint_held", bytes.Held),
				slog.Int("byte_constraint_over_share", bytes.OverShare),
			)
		}
		if gate := facts.ShardAware; gate != nil {
			// All three whenever the gate ran, zeros included: a round that
			// admits a split and one from a build that has no gate read the
			// same otherwise, and "how many ready workers did it ask" is the
			// denominator of the other two. The list stays beside the count
			// because a rollout reader wants the replica, not the number.
			attributes = append(attributes,
				slog.Int("shard_aware_ready", gate.Ready),
				slog.Int("shard_unaware_replicas", len(gate.Unaware)),
				slog.Any("shard_unaware", gate.Unaware),
				slog.Int("shard_splits_held", gate.SplitsHeld),
			)
		}
		if skip := facts.SegmentSkip; skip != nil {
			// The segment skip word's gate whenever the round carries it,
			// zeros included, as the split's: asked, held and by which
			// replicas, and what the round restated. Without these a line
			// that names no hold proved nothing about the gate.
			attributes = append(attributes,
				slog.Bool("segment_skip_asked", skip.Asked),
				slog.Int("segment_skip_ready", skip.Ready),
				slog.String("segment_skip_held", skip.Held),
				slog.Int("segment_skip_unaware_replicas", len(skip.Unaware)),
				slog.Any("segment_skip_unaware", skip.Unaware),
				slog.Int("segment_skip_set", skip.Set),
				slog.Int("segment_skip_withdrawn", skip.Withdrawn),
				slog.Int("segment_skip_failed", skip.Failed),
				slog.Bool("segment_skip_changed", skip.Changed),
			)
		}
	}
	if observation.AwaitingView {
		attributes = append(attributes, slog.Bool("awaiting_view", true))
	}
	if observation.RetryingAfterFailure {
		attributes = append(attributes, slog.Bool("retrying_after_failure", true))
	}
	if observation.ReadAtLimit {
		attributes = append(attributes, slog.Bool("read_at_limit", true))
	}
	if facts := observation.ExecutionHung; facts != nil {
		attributes = append(attributes,
			slog.String("hung_outcome", facts.Outcome),
			slog.String("hung_stage", facts.Stage),
			slog.Int64("hung_deadline_ms", facts.DeadlineUnixMilli),
			slog.Int64("hung_past_deadline_ms", facts.PastDeadlineMS),
			slog.Int64("hung_ms", facts.HungMS),
		)
	}
	if facts := observation.LeaseHolder; facts != nil {
		if facts.Unknown != "" {
			attributes = append(attributes, slog.String("holder_unknown", facts.Unknown))
		} else {
			attributes = append(attributes, slog.String("holder_owner_id", facts.OwnerID),
				slog.Uint64("holder_owner_epoch", facts.OwnerEpoch), slog.Uint64("holder_session_epoch", facts.SessionEpoch),
				slog.Int64("holder_deadline_ms", facts.DeadlineUnixMilli))
		}
	}
	if facts := observation.SlotDrain; facts != nil {
		attributes = append(attributes, slog.String("drain_site", facts.Site), slog.Int("drain_waited", facts.Waited))
		// A drain that has only begun has no outcome yet, and nothing
		// cancelled or waited to say.
		if facts.Outcome != "" {
			attributes = append(attributes,
				slog.String("drain_outcome", facts.Outcome),
				slog.Int("drain_cancelled", facts.Cancelled),
				slog.Int64("drain_wait_ms", facts.WaitMS),
			)
		}
	}
	if facts := observation.Realtime; facts != nil {
		attributes = append(attributes, realtimeHoldingAttributes(observation.Stage, facts)...)
	}
	if facts := observation.RealtimeRoutes; facts != nil {
		attributes = append(attributes, slog.Int("realtime_items", facts.Realtime), slog.Int("polled_items", facts.Polled))
	}
	if facts := observation.RealtimePieceSplit; facts != nil {
		attributes = append(attributes, slog.String("split_query_group", facts.QueryGroup), slog.Int("pieces_from", facts.From),
			slog.Int("pieces_to", facts.To), slog.String("split_reason", facts.Reason))
	}
	if facts := observation.AssignmentApplied; facts != nil {
		attributes = append(attributes,
			slog.Int("assignment_lost", facts.Lost),
			slog.Int("assignment_acquired", facts.Acquired),
			slog.Int("assignment_failed", facts.Failed),
		)
		for _, list := range []struct {
			key    string
			sample []string
		}{{"assignment_lost_sample", facts.LostSample}, {"assignment_acquired_sample", facts.AcquiredSample}, {"assignment_failed_sample", facts.FailedSample}} {
			if len(list.sample) > 0 {
				attributes = append(attributes, slog.String(list.key, strings.Join(list.sample, ",")))
			}
		}
		if facts.Truncated {
			attributes = append(attributes, slog.Bool("assignment_samples_truncated", true))
		}
	}
	if facts := observation.AssignmentSweep; facts != nil {
		// The five numbers of a sweep, zeros included: the line existed for a
		// release with only its stage and result on it, and "swept" with
		// nothing beside it could not be told from "swept nothing".
		attributes = append(attributes,
			slog.Int("assignment_sweep_scanned", facts.Scanned),
			slog.Int("assignment_sweep_retired", facts.Retired),
			slog.Int("assignment_sweep_reclaimed", facts.Reclaimed),
			slog.Int("assignment_sweep_held_by_lease", facts.HeldByLease),
			slog.Int("assignment_sweep_changed", facts.Changed),
			slog.String("assignment_sweep_trigger", facts.Trigger),
			slog.Int("assignment_sweep_scan_pages", facts.ScanPages),
		)
	}
	if facts := observation.AssignmentIndex; facts != nil {
		attributes = append(attributes,
			slog.Uint64("assignment_index_round", facts.Round),
			slog.Uint64("assignment_index_control_epoch", facts.ControlEpoch),
			slog.Int("assignment_index_workers", facts.Workers),
			slog.Int("assignment_index_rewritten", facts.Rewritten),
			slog.Int("assignment_index_missing", facts.Missing),
			slog.String("assignment_index_result", facts.Result),
			slog.Int("assignment_index_stale_rounds", facts.StaleRounds),
			slog.Bool("assignment_index_set_read", facts.SetRead),
			slog.Int("assignment_index_candidates", facts.Candidates),
			slog.Int("assignment_index_assigned", facts.Assigned),
			slog.Int("assignment_index_opened", facts.Opened),
			slog.Int("assignment_index_rejected", facts.Rejected),
			slog.Int("assignment_index_released", facts.Released),
			slog.Int("assignment_index_retained", facts.Retained),
			slog.Int("assignment_index_reads", facts.Reads),
			slog.Bool("assignment_index_full_read", facts.FullRead),
		)
	}
	if facts := observation.CursorAdvance; facts != nil {
		attributes = append(attributes,
			slog.Int64("cursor_advance_from", facts.From),
			slog.Int64("cursor_advance_to", facts.To),
			slog.String("cursor_advance_status", facts.Status),
			slog.String("cursor_advance_refusal", facts.Refusal),
			slog.Int64("cursor_advance_in_flight_slot", facts.InFlightSlot),
			slog.String("cursor_advance_reason", facts.Reason),
		)
		if facts.RepairedAtUnixMilli > 0 {
			attributes = append(attributes, slog.Int64("cursor_advance_repaired_at_ms", facts.RepairedAtUnixMilli))
		}
		if facts.MissedRounds > 0 {
			attributes = append(attributes, slog.Uint64("cursor_advance_missed_rounds", facts.MissedRounds))
		}
	}
	if facts := observation.SourceRefresh; facts != nil {
		attributes = append(attributes,
			slog.String("source_refresh_status", string(facts.Status)),
			slog.Bool("source_refresh_counts_known", facts.CountsKnown),
		)
		if facts.ObservationID != "" {
			attributes = append(attributes, slog.String("source_observation_id", facts.ObservationID))
		}
		if facts.SnapshotRevision != "" {
			attributes = append(attributes, slog.String("snapshot_revision", facts.SnapshotRevision))
		}
		if facts.PublicationEpoch > 0 {
			attributes = append(attributes, slog.Uint64("publication_epoch", facts.PublicationEpoch))
		}
		attributes = append(attributes,
			slog.Int("source_compiled_strategies", facts.CompiledStrategies),
			slog.Int("source_reused_strategies", facts.ReusedStrategies),
		)
		if facts.RetainedStaleRevisions > 0 {
			attributes = append(attributes, slog.Int("source_retained_stale_revisions", facts.RetainedStaleRevisions))
		}
		if facts.LastGoodIdentityChanged > 0 {
			attributes = append(attributes, slog.Int("source_last_good_identity_changed", facts.LastGoodIdentityChanged))
		}
		if facts.ReadMode != "" {
			attributes = append(attributes,
				slog.String("source_read_mode", string(facts.ReadMode)),
				slog.String("source_read_reason", string(facts.ReadReason)),
				slog.Int("source_strategies_read", facts.StrategiesRead),
				slog.Bool("source_change_signal_present", facts.ChangeSignalPresent),
			)
			if facts.ChangeSignalPresent {
				attributes = append(attributes, slog.Int64("source_change_signal_age_seconds", facts.ChangeSignalAgeSeconds))
			}
		}
		if facts.ActivationRebuilt {
			attributes = append(attributes, slog.Bool("activation_rebuilt", true))
		}
		if facts.CountsKnown {
			attributes = append(attributes,
				slog.Int("old_query_groups", facts.OldQueryGroups),
				slog.Int("new_query_groups", facts.NewQueryGroups),
				slog.Int("added_query_groups", facts.AddedQueryGroups),
				slog.Int("retired_query_groups", facts.RetiredQueryGroups),
			)
		}
	}
	if facts := observation.ActivationFailure; facts != nil {
		attributes = append(attributes,
			slog.String("activation_failure_stage", string(facts.Stage)),
			slog.String("activation_failure_class", string(facts.Class)),
		)
		if facts.Stage == ActivationFailureStageReactivation {
			attributes = append(attributes,
				slog.Int("draining_query_groups", facts.DrainingQueryGroups),
				slog.Int("candidate_query_groups", facts.CandidateQueryGroups),
				slog.Int("reappeared_query_groups", facts.ReappearedQueryGroups),
			)
			if facts.Class == ActivationFailureClassNotDrained {
				attributes = append(attributes,
					slog.Bool("reappeared_query_group_samples_truncated", facts.ReappearedQueryGroupSamplesTruncated),
					slog.Any("reappeared_query_group_samples", facts.ReappearedQueryGroupSamples),
				)
			}
		}
	}
	if facts := observation.ControlSourceRound; facts != nil {
		attributes = append(attributes,
			slog.String("control_source_outcome", facts.Outcome),
			slog.String("control_source_exit", facts.Exit),
		)
	}
	if len(observation.AlgorithmEvaluations) > 0 {
		attributes = append(attributes, slog.Any("algorithm_evaluations", observation.AlgorithmEvaluations))
	}
	if len(observation.AlgorithmInputs) > 0 {
		attributes = append(attributes, slog.Any("algorithm_inputs", observation.AlgorithmInputs))
	}
	if len(observation.LevelOutcomes) > 0 {
		attributes = append(attributes, slog.Any("level_outcomes", observation.LevelOutcomes))
	}
	// Which strategy zeros hold open: the line carries its strategy, and
	// these are its Levels counted withheld this round, one fact a reason.
	if len(observation.RecoveryWithheld) > 0 {
		attributes = append(attributes, slog.Any("recovery_withheld", observation.RecoveryWithheld))
	}
	if facts := observation.InputSliceValues; facts != nil {
		attributes = append(attributes, slog.String("input_slice_values_outcome", facts.Outcome),
			slog.String("input_slice_values_cut", facts.Cut), slog.Float64("input_slice_values_seconds", facts.Seconds))
	}
	if facts := observation.PoolOverRelease; facts != nil {
		attributes = append(attributes, slog.String("pool_over_release_kind", facts.Kind),
			slog.Uint64("pool_over_release_asked", facts.Asked), slog.Uint64("pool_over_release_held", facts.Held))
	}
	if observation.NoDataEnd != "" {
		// Which outcome the line's count is of: without it a line of the stage says that something of a Plan's index
		// moved and not whether an alert was closed, held or lost.
		attributes = append(attributes, slog.String("no_data_end", observation.NoDataEnd))
	}
	// Which source holds a Plan's no-data ends open, since when, on what.
	if observation.SourceLivenessHeld != nil {
		attributes = append(attributes, slog.Any("source_liveness_held", *observation.SourceLivenessHeld))
	}
	if observation.NewOpens != nil {
		attributes = append(attributes, slog.Any("new_opens", *observation.NewOpens))
	}
	if observation.Err != nil {
		attributes = append(attributes,
			slog.String("error_type", fmt.Sprintf("%T", observation.Err)),
			slog.String("error", SanitizeErrorText(observation.Err.Error())),
		)
	}
	if admission.Sampled {
		// The one line a pacing bucket keeps per window says it is that line,
		// and carries the merged count even when it is zero: on this line a
		// missing count would read the same as "not counted", and the count is
		// what the line is kept for.
		attributes = append(attributes, slog.Bool("sampled", true), slog.Uint64("suppressed_logs", admission.Suppressed))
		// When the window this line opened began: the lines merged into
		// suppressed_logs are the bucket's since the window before it.
		if !admission.SampleWindowStart.IsZero() {
			attributes = append(attributes, slog.Int64("sampling_window_start_ms", admission.SampleWindowStart.UnixMilli()))
		}
	} else if admission.Suppressed > 0 {
		attributes = append(attributes, slog.Uint64("suppressed_logs", admission.Suppressed))
	}
	if admission.SuppressedEvicted > 0 {
		attributes = append(attributes, slog.Uint64("suppressed_logs_evicted", admission.SuppressedEvicted))
	}
	if admission.ReasonChanged {
		// The line its Query Group's reason changed on, and what the Slot
		// before it ended with: written outside the sample, so a reader of a
		// boundary finds the round it fell between.
		attributes = append(attributes, slog.Bool("reason_changed", true), slog.Any("previous_reasons", admission.PreviousReasons))
	}
	level := observationLevel(observation)
	if ctx == nil {
		ctx = context.Background()
	}
	l.next.LogAttrs(ctx, level, "alarmd event", attributes...)
}

func (l *Logger) log(
	level slog.Level,
	stage, result string,
	records int,
	duration time.Duration,
	timed bool,
	attrs ...slog.Attr,
) {
	if l == nil || l.next == nil {
		return
	}
	if duration < 0 {
		duration = 0
	}
	fixed := []slog.Attr{
		slog.String("component", l.component),
		slog.String("stage", stage),
		slog.String("result", result),
		slog.Int("records", records),
	}
	if timed {
		fixed = append(fixed, slog.Int64("duration_ms", duration.Milliseconds()))
	}
	l.next.LogAttrs(context.Background(), level, "alarmd event", append(fixed, attrs...)...)
}

// maxLoggedErrorBytes bounds the sanitized error text in one log line.
const maxLoggedErrorBytes = 512

// SanitizeErrorText prepares an error message for a structured log line.
// Internal alarmd errors are static strings or carry plan identities, which
// are acceptable log coordinates. Anything shaped like a URL is replaced with
// "<url>" so endpoints, credentials and query strings never reach the log, and
// the result is truncated to maxLoggedErrorBytes on a rune boundary.
func SanitizeErrorText(text string) string {
	text = redactURLs(text)
	if len(text) <= maxLoggedErrorBytes {
		return text
	}
	cut := maxLoggedErrorBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

func redactURLs(text string) string {
	const marker = "://"
	var builder strings.Builder
	rest := text
	for {
		index := strings.Index(rest, marker)
		if index < 0 {
			builder.WriteString(rest)
			return builder.String()
		}
		schemeStart := index
		for schemeStart > 0 && isURLSchemeByte(rest[schemeStart-1]) {
			schemeStart--
		}
		if schemeStart == index || !isASCIILetter(rest[schemeStart]) {
			// A bare "://" or a scheme that does not start with a letter is not
			// a URL; keep scanning after it.
			builder.WriteString(rest[:index+len(marker)])
			rest = rest[index+len(marker):]
			continue
		}
		end := index + len(marker)
		for end < len(rest) && !isURLTerminatorByte(rest[end]) {
			end++
		}
		// Sentence punctuation directly after a URL belongs to the message.
		for end > index+len(marker) && isURLTrailingPunctuation(rest[end-1]) {
			end--
		}
		builder.WriteString(rest[:schemeStart])
		builder.WriteString("<url>")
		rest = rest[end:]
	}
}

func isASCIILetter(char byte) bool {
	return char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}

func isURLSchemeByte(char byte) bool {
	return isASCIILetter(char) || char >= '0' && char <= '9' || char == '+' || char == '-' || char == '.'
}

func isURLTrailingPunctuation(char byte) bool {
	switch char {
	case ':', '.', ',', ';':
		return true
	default:
		return false
	}
}

func isURLTerminatorByte(char byte) bool {
	switch char {
	case ' ', '\t', '\n', '\r', '"', '\'', '<', '>', ')', ']', '}', ',', ';':
		return true
	default:
		return false
	}
}

// appendSlotTiming is a Slot's phases, flat under their names: on its
// slot_completed line and on its slot_execute_slow line alike.
func appendSlotTiming(attributes []slog.Attr, f *SlotTimingFacts) []slog.Attr {
	return append(attributes,
		slog.Uint64("slot_millis", f.Slot),
		slog.Uint64("input_millis", f.Input),
		slog.Uint64("preflight_millis", f.Preflight),
		slog.Uint64("evaluate_millis", f.Evaluate),
		slog.Uint64("apply_millis", f.Apply),
		slog.Uint64("apply_wait_millis", f.ApplyWait),
		slog.Uint64("land_millis", f.Land),
		slog.Uint64("apply_overlap_millis", f.ApplyOverlap),
		slog.Uint64("record_ids_millis", f.RecordIDs),
		slog.Uint64("cut_millis", f.Cut),
		slog.Uint64("merge_millis", f.Merge),
		slog.Uint64("series_millis", f.Series),
		slog.Uint64("no_data_read_millis", f.NoDataRead),
		slog.Uint64("no_data_write_millis", f.NoDataWrite),
		slog.Uint64("unattributed_millis", f.Unattributed))
}

func appendObservationCounts(attributes []slog.Attr, counts Counts) []slog.Attr {
	values := []struct {
		name  string
		value int64
	}{
		{"messages", counts.Messages}, {"records", counts.Records}, {"plans", counts.Plans},
		{"levels", counts.Levels}, {"events", counts.Events}, {"bytes", counts.Bytes},
		{"keys", counts.Keys}, {"state_bytes", counts.StateBytes},
	}
	for _, value := range values {
		if value.value > 0 {
			attributes = append(attributes, slog.Int64(value.name, value.value))
		}
	}
	return attributes
}

// appendStatePreflightTiming writes the state preflight's fetch and decode
// split, at every value including zero. Gated on the stage: only the preflight
// line produces them.
func appendStatePreflightTiming(attributes []slog.Attr, observation Observation) []slog.Attr {
	if observation.Stage != StageStatePreflight {
		return attributes
	}
	return append(attributes,
		slog.Int64("fetch_ms", observation.Counts.StateFetchMillis),
		slog.Int64("decode_ms", observation.Counts.StateDecodeMillis))
}

func appendTraceFields(attributes []slog.Attr, trace TraceFields) []slog.Attr {
	strings := []struct {
		name  string
		value string
	}{
		{"trace_id", trace.TraceID}, {"execution_id", trace.ExecutionID}, {"message_id", trace.MessageID},
		{"query_group_key", trace.QueryGroupKey}, {"strategy_id", trace.StrategyID}, {"business_id", trace.BusinessID},
		{"snapshot_revision", trace.SnapshotRevision}, {"query_revision", trace.QueryRevision},
		{"schedule_revision", trace.ScheduleRevision}, {"due_plan_set_digest", trace.DuePlanSetDigest},
		{"owner_id", trace.OwnerID},
		{"level_id", trace.LevelID}, {"terminal_scope", trace.TerminalScope},
		{"field_path", trace.TerminalFieldPath}, {"record_id", trace.RecordID},
		{"dimension_identity_digest", trace.DimensionIdentityDigest}, {"topic", trace.Topic},
		{"source_window", trace.SourceWindow},
	}
	for _, value := range strings {
		if value.value != "" {
			attributes = append(attributes, slog.String(value.name, value.value))
		}
	}
	if trace.PartitionKnown {
		attributes = append(attributes, slog.Int64("partition", int64(trace.Partition)))
	}
	if trace.OffsetKnown {
		attributes = append(attributes, slog.Int64("offset", trace.Offset))
	}
	if trace.OwnerEpoch > 0 {
		attributes = append(attributes, slog.Uint64("owner_epoch", trace.OwnerEpoch))
	}
	if trace.SessionEpoch > 0 {
		attributes = append(attributes, slog.Uint64("session_epoch", trace.SessionEpoch))
	}
	if trace.EvaluationTime > 0 {
		attributes = append(attributes, slog.Int64("evaluation_time", trace.EvaluationTime))
	}
	if trace.ScheduleSegmentStart > 0 {
		attributes = append(attributes, slog.Int64("schedule_segment_start", trace.ScheduleSegmentStart))
	}
	return attributes
}

// takeoverHeld is a takeover that took its lease. Each one is written, not
// sampled: its line is the one place the owner epoch, and the session epoch
// under a worker session, of the lease a Query Group is held under can be
// read, and a handover is told apart from the one before it by those epochs
// alone - one line kept per Query Group an hour would drop exactly the second
// of two handovers. The volume is the takeovers: one a Query Group a rollout,
// a few a moved Query Group otherwise. A refused takeover stays under the
// limiter's window, because it repeats every round while the lease is held.
func takeoverHeld(observation Observation) bool {
	return observation.Stage == StageTakeoverCompleted && observation.Result == ResultSuccess
}

func mandatoryLogStage(stage Stage) bool {
	switch stage {
	case StageStartup, StageConfigLoaded, StageShutdown, StageFatal:
		return true
	case StageShutdownDrainBegan:
		// Once a stop, before its wait for the Slots in flight: the one
		// account of what a stop killed during that wait was waiting for.
		return true
	case StageSnapshotRefreshed, StageSnapshotUnavailable:
		return true
	case StageAssignmentApplied:
		// One line per assignment change in place of one per Query Group
		// acquired, lost or taken over: about 2,100 a Pod at every start.
		return true
	case StageMissedRoundsRead:
		// Only for a round after ones that were not answered, one line a
		// slice: which rounds were judged late and which never is by it.
		return true
	case StageSeriesNotEvaluated:
		// One line per completed Slot that lost series, at most one per Slot
		// per Query Group: bounded by the Slot rate, and a sampled line would
		// name the first Query Group and Plan it met and none after.
		return true
	case StageSegmentRenewalFallback:
		// At most one line a Plan in a lifetime, the rest counted on it: a
		// sampled line would name the first Plan and none after, and the
		// counts it explains have no Plan.
		return true
	case StageSlotSkipped:
		// Every Slot finalised as skipped, one line each: the gap guard a
		// GAP_SKIPPED Level is held by goes back to exactly one of them, and
		// a sampled line leaves which Slot, which path and why unreadable.
		// The volume is the skips themselves.
		return true
	case StageWarmingPeak:
		// One line an hour per replica, and only for an hour that had a
		// warming write: the one account of whose burst it was.
		return true
	case StageAssignmentSwept, StageViewPublished, StageViewSession, StageViewInstalled:
		// Once per term, or once per Worker per connection: rare, and the
		// only account there is of what happened. Never budgeted away.
		return true
	case StageSourceWithheld:
		// Outside the repeated-line budget, and it has to be. That budget is
		// per (reason, query group), and a withheld source has no query group -
		// it never became a Plan - so every line of a round would share one
		// bucket and roughly half of a full compile would be merged into a
		// suppressed count. The half that vanished is the half someone is
		// looking for: these lines exist because a strategy that is not running
		// cannot be asked about any other way here.
		//
		// What keeps the volume bounded is upstream instead: after its first
		// round a process reports only the objects whose disposition changed,
		// so the steady state is no lines at all. The first round of each
		// process is one burst, measured at 1,249 lines on this deployment
		// and about 48 times that on the largest, once per leader election -
		// and that burst is itself capped, with what did not fit counted
		// rather than dropped in silence. See WithheldLineBudget.
		return true
	default:
		return false
	}
}

// writerPacedLogStage is a stage whose writer already decides how often a
// line is written and writes it so - once a period, once an event, the first
// of a minute, the first, second, fourth and eighth time and so on - so the
// policy writes every one it is handed. Left to the repeated-line budget, a
// result that is not a failure keeps the hourly sample (RoutineLogSample): the
// first line of each (stage, Query Group) an hour, and none of the rest, with
// the period, the trigger and the count each carries. Apart from
// mandatoryLogStage, whose lines are rare by nature: what bounds these is the
// writer's own rule, named on each case, and a stage joins this set only with
// one.
func writerPacedLogStage(stage Stage) bool {
	switch stage {
	case StageRealtimeVMReadConcluded, StageRealtimeIdentityIncomparable:
		// One line a period, at most one per period per Query Group.
		return true
	case StageRealtimeEarlyFailed:
		// The first of a (result, cause) in a minute, the rest of that minute
		// counted on the next line written for it (realtimeEarlyFailureLines).
		return true
	case StageLeaseShort:
		// The first of a (Query Group, cause) in a minute, the rest of that
		// minute counted and not written (leaseShortLines).
		return true
	case StageRealtimeHoldWaiting, StageRealtimePeriodClosed:
		// The first, second, fourth and eighth time in a row and so on: a
		// step's tries (realtimeruntime), a reason's periods
		// (realtimePeriodLines).
		return true
	case StageRealtimeHeld, StageRealtimeHoldRefused, StageRealtimeCoverageGap,
		StageRealtimeStallEntered, StageRealtimeStallLeft, StageRealtimeChannelUnread, StageRealtimeChannelReadAgain,
		StageRealtimeIdentityMismatchConfirmed, StageRealtimeIdentityMismatchCleared:
		// Once an event: a holding, a refusal, a gap carried in, a stall's
		// start and its end, a cluster's channels not read for long (hourly
		// while so, under no Query Group) and read again, a mismatch confirmed
		// and cleared.
		return true
	case StageRealtimePieceSplit:
		// One line a group a publication split: a split is not joined back.
		return true
	case StageRealtimeRouteBaseline:
		// One line a Control Leader term, its first publication: the REAL_TIME
		// items the term starts from, which its switches are counted against.
		// Under no Query Group, so the hourly sample kept one of the stage an
		// hour, and a second term within the hour had no baseline line.
		return true
	case StageRealtimePieceSourceUnsettled, StageRealtimePieceSourcesTruncated:
		// Once a piece's first Slot takes up a source past the wait, or a Plan
		// merges more sources than its bound keeps (016 B9 sections 4 and
		// 6b-2b: a line each).
		return true
	default:
		return false
	}
}

// writerPacedLine is writerPacedLogStage for a stage only some of whose lines are paced by their writer: the line of
// an event, told apart from the stage's others by its result or its facts. The others keep their budget - a line
// repeated every Slot or every round while a condition lasts the hourly sample, a failure the failures' - and no
// longer share it with the event's, which the first of them in the hour used to hold back: a renewal's recovery behind
// its own failure, a cooldown's end behind its start, the alerts ended behind a round whose source was not known. A
// failure is never one: what repeats while a dependency is down is bounded here, not by its writer.
//
// Not here, though each is a line an event: a replay taken over and a cutover that kept every Query Group (left to the
// sample on purpose: routineStages, cutoverChanged), a reservation released twice and an unfinished Slot's projection
// superseded (once an occurrence, with no bound on how often a fault repeats it), a Slot sent to replay for its lateness
// (once a Slot, and every Slot while the query stays slow: slot_diverting_query_groups counts the Query Groups that
// stay so), a state carry (it names no Plan: the counter says as much), and the closes of a strategy's alerts, each job
// of which writes a line of its own (newFilterCloseJobReporter).
func writerPacedLine(observation Observation) bool {
	if failedResult(observation.Result) {
		return false
	}
	switch observation.Stage {
	case StageHandoverDrained:
		// Once a planned handover of a Query Group.
		return true
	case StageInputSliceValuesListed:
		// Once a Query Group's cold start: the Slot after it asks nothing.
		return true
	case StageNoDataSuspended:
		// Once a strategy's change, under no Query Group; a process's first round names every one, within a
		// controlplane.WithheldLineBudget of its own, beside source_withheld's.
		return true
	case StageNoDataManualCloseChecked:
		// Once a manual close met: the series' State moves all the same, so the alert is not sent again.
		return true
	case StageLegacyPodCache:
		// The first fallback of a minute, whatever its cause (legacyoutput.DjangoPodResolver.fallback).
		return true
	case StageControlHandbackWatch:
		// Once a window a gap between readings started over; the candidates not read is a failure.
		return true
	case StageActiveQGSet:
		// Once the renewal starts to fail and once it answers again (observeCurrentObjectRenewal); a round's success is
		// counted before this is asked (roundStages).
		return observation.Result == ResultDegraded || observation.Result == Result(ResultRecovered)
	case StageLeaseRenewed, StageGapGuardCommitted:
		// Once the Worker's registration renews after it failed; once a gap marker's warmup starts over under a new
		// schedule revision, which the write stores.
		return observation.Result == ResultResumed
	case StageExecutionHung:
		return observation.ExecutionHung != nil && observation.ExecutionHung.Outcome == ExecutionHungReturned
	case StageNoDataDecided:
		// Once a stall, the round it becomes one (noDataSkipStreaks); every other line of the stage is a Slot's.
		return observation.NoDataStall != nil
	case StageNoDataEnd:
		// Once an alert ended, its entry gone from the index with it; every other outcome is said again each round
		// while it lasts.
		switch observation.NoDataEnd {
		case NoDataEndSent, NoDataEndLevelNotOpen, NoDataEndStaleClosed, NoDataEndClosedUnrecorded:
			return true
		}
		return false
	case StageQueryCooldown:
		// Once a Query Group's cooldown is entered, taken over or left; one extended is said again each probe that
		// fails, for as long as its backend is down.
		return observation.QueryCooldown != nil && observation.QueryCooldown.Event != "extended"
	case StageScheduleCursorAdvanced:
		// Once a prune or a rewrite the cursor was moved past; one not applied is tried again each round.
		return observation.CursorAdvance != nil && observation.CursorAdvance.Status == CursorAdvanceApplied
	default:
		return false
	}
}

// readAtLimitRound is the slot_completed line of a round read at its read
// hold limit (Observation.ReadAtLimit, set on no other line). Its result is
// success and it is not routine: the round was decided before its data was
// all there, and this line is what says so of the round itself. Written
// under the repeated-line limit of its Query Group, which merges the rounds
// it holds back into the next line it writes.
func readAtLimitRound(observation Observation) bool {
	return observation.ReadAtLimit
}

// supersededRound is the slot_completed line of an attempt that skipped
// series a later Slot had already written (Observation.SlotSuperseded). Its
// result is success and it is not routine: the store held writes from after
// the Slot, which is a rollback or a replay crossing a later write, and this
// line is the one that carries how many and a sample with both versions.
// Written under the repeated-line limit of its Query Group, as a round read
// at its limit is.
func supersededRound(observation Observation) bool {
	return observation.SlotSuperseded != nil && observation.SlotSuperseded.Series > 0
}

// slicedRound is the slot_completed line of a Slot that completed read in
// slices (its usage's input_slices above one). Its result is success and it
// is not routine (015 O1): a successful round wrote no line, so a Query
// Group read in slices had no reading of its slices' series, bytes, seams
// and reads ahead but on the rounds that failed. Written under the
// repeated-line limit of its Query Group, an hour's first and the rest
// merged into the next, as a round read at its limit is.
func slicedRound(observation Observation) bool {
	return observation.Stage == StageSlotCompleted && observation.SlotBudgetUsage != nil && observation.SlotBudgetUsage.InputSlices > 1
}

func repeatedLogObservation(observation Observation) bool {
	switch observation.Stage {
	case StageResourceHard:
		return true
	default:
		return isPhaseTwoWorkflowStage(observation.Stage) || observation.Result == ResultResumed || exceptionalLogResult(observation.Result)
	}
}

func isPhaseTwoWorkflowStage(stage Stage) bool {
	for _, pair := range phaseTwoComponentStages {
		if pair.Stage == stage {
			return true
		}
	}
	return false
}

func exceptionalLogResult(result Result) bool {
	switch result {
	case ResultTerminal, ResultRetrying, ResultPaused, Result(ResultTimeout), Result(ResultFailed):
		return true
	default:
		return false
	}
}

var _ Observer = (*LoggingObserver)(nil)

type serializedLogWriter struct {
	mu   sync.Mutex
	next io.Writer
}

func (w *serializedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.next.Write(p)
}

// appendHeldByAttributes writes what held the previous round as flat keys.
//
// Flat, like everything else on these lines: the renderer emits keys rather
// than objects, and a nested held_by is written but invisible to anything
// filtering the line. It first shipped nested inside one cohort's bundle and
// the lines that most needed it -- the sixty-second and slower Query Groups
// being skipped -- had no bundle and therefore no cause on them at all.
// appendSlotCompletionKind writes the completion the Slot reached, when it is
// a word this build publishes.
//
// Guarded rather than written through: the line carries a closed vocabulary
// everywhere else, and a value nobody can enumerate turns a filterable key
// into free text.
func appendSlotCompletionKind(attributes []slog.Attr, kind string) []slog.Attr {
	if !ValidProgressCompletionKind(kind) {
		return attributes
	}
	return append(attributes, slog.String("completion_kind", kind))
}

// appendQueryRequestAttributes writes which deadline governed a failed
// request and which had expired, as flat keys.
func appendQueryRequestAttributes(attributes []slog.Attr, request *QueryRequestFacts, withTrace bool) []slog.Attr {
	if request == nil {
		return attributes
	}
	attributes = append(attributes, slog.Int64("request_deadline_ms", request.DeadlineUnixMilli),
		slog.Int64("deadline_left_at_do_ms", request.DeadlineLeftAtDoMs),
		slog.String("deadline_source", request.DeadlineSource), slog.String("expired", request.Expired))
	if request.ErrorChain != "" {
		attributes = append(attributes, slog.String("error_chain", request.ErrorChain))
	}
	if len(request.ErrorTypes) > 0 {
		attributes = append(attributes, slog.String("error_types", strings.Join(request.ErrorTypes, " > ")))
	}
	if withTrace && validTraceID(request.TraceID) {
		attributes = append(attributes, slog.String("failure_provider_trace_id", request.TraceID))
	}
	// What the provider answered and when: the status (200 included, which
	// failure_http_status never names), when its headers came and when the
	// attempt ended. The excerpt is not written: it can echo the query.
	if request.AnswerStatus != 0 {
		attributes = append(attributes, slog.Int("provider_http_status", request.AnswerStatus))
	}
	if request.AnsweredUnixMilli > 0 {
		attributes = append(attributes, slog.Int64("answered_at_ms", request.AnsweredUnixMilli))
	}
	if request.CompletedUnixMilli > 0 {
		attributes = append(attributes, slog.Int64("completed_at_ms", request.CompletedUnixMilli))
	}
	if request.TimeoutSource != "" {
		attributes = append(attributes, slog.String("timeout_source", request.TimeoutSource))
	}
	return attributes
}

// validTraceID is a W3C trace id: 32 lower-case hex, not all zero.
func validTraceID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == "" && strings.Trim(id, "0") != ""
}

// appendQueryPlannedAttributes writes a failed physical query's own plan as
// flat keys.
func appendQueryPlannedAttributes(attributes []slog.Attr, planned *QueryPlannedFacts) []slog.Attr {
	if planned == nil {
		return attributes
	}
	return append(attributes, slog.String("query_role", planned.Role), slog.String("query_dataset", planned.Dataset),
		slog.Int64("planned_deadline_ms", planned.DeadlineUnixMilli), slog.Int64("frozen_planned_deadline_ms", planned.FrozenDeadlineUnixMilli),
		slog.Int64("completion_deadline_ms", planned.CompletionDeadlineUnixMilli), slog.Bool("fell_back", planned.FellBack))
}

// appendQueryBudgetAttributes writes a degraded round's binding query budget
// as flat keys.
func appendQueryBudgetAttributes(attributes []slog.Attr, budget *QueryBudgetFacts) []slog.Attr {
	if budget == nil {
		return attributes
	}
	attributes = append(attributes,
		slog.Int64("budget_consumer_deadline_ms", budget.ConsumerDeadlineUnixMilli),
		slog.Int64("budget_frozen_reserve_ms", budget.FrozenReserveMillis),
		slog.Int64("budget_live_reserve_ms", budget.LiveReserveMillis),
		slog.Int64("budget_ready_at_ms", budget.ReadyAtUnixMilli),
		slog.Int64("budget_frozen_query_deadline_ms", budget.FrozenQueryDeadlineUnixMilli),
		slog.Int64("budget_live_query_deadline_ms", budget.LiveQueryDeadlineUnixMilli),
		slog.Int64("budget_query_deadline_ms", budget.QueryDeadlineUnixMilli),
		slog.Int64("budget_recovery_budget_ms", budget.RecoveryBudgetMillis),
		slog.Int64("budget_query_started_at_ms", budget.QueryStartedAtUnixMilli),
	)
	attributes = appendQueryRequestAttributes(attributes, budget.FailedRequest, true)
	return appendQueryPlannedAttributes(attributes, budget.FailedPlanned)
}

// appendDivertDecisionAttributes writes the decision that let a timed-out
// round run as a normal one, as flat keys.
func appendDivertDecisionAttributes(attributes []slog.Attr, decision *DivertDecisionFacts) []slog.Attr {
	if decision == nil {
		return attributes
	}
	return append(attributes,
		slog.Int64("divert_classified_at_ms", decision.ClassifiedAtUnixMilli),
		slog.Int64("divert_frozen_deadline_ms", decision.FrozenDeadlineUnixMilli),
		slog.Int64("divert_live_deadline_ms", decision.LiveDeadlineUnixMilli),
		slog.Int64("divert_bound_ms", decision.BoundMillis),
		slog.String("divert_bound_source", decision.BoundSource),
		slog.Int64("divert_remaining_ms", decision.RemainingMillis),
	)
}

func appendHeldByAttributes(attributes []slog.Attr, held *HeldByFacts) []slog.Attr {
	if held == nil {
		return attributes
	}
	attributes = append(attributes,
		slog.String("held_by", held.Decision),
		slog.Int64("held_by_at", held.AtUnixMilli),
	)
	switch held.Decision {
	case "query_cooldown":
		attributes = append(attributes,
			slog.Uint64("held_by_cooldown_failures", uint64(held.QueryCooldownFailures)),
			slog.Int64("held_by_cooldown_until", held.QueryCooldownUntilMilli),
		)
	case HeldByReadinessDeferred:
		attributes = append(attributes, slog.Int64("held_by_ready_at", held.ReadyAtUnixMilli))
	}
	return attributes
}

// sortedWireFormats is the batch's formats in one order, so two lines with
// the same counts read the same.
func sortedWireFormats(counts OutputWireFormatCounts) []string {
	formats := make([]string, 0, len(counts))
	for format := range counts {
		formats = append(formats, format)
	}
	sort.Strings(formats)
	return formats
}

// joinInt64 renders source times as one comma-separated value, so the
// minutes a window lacks are one key a search for the strategy finds rather
// than sixteen numbered ones.
func joinInt64(values []int64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatInt(value, 10)
	}
	return strings.Join(parts, ",")
}

// realtimeHoldingAttributes are a realtime holding line's facts, those of its stage.
func realtimeHoldingAttributes(stage Stage, facts *RealtimeHoldingFacts) []slog.Attr {
	switch stage {
	case StageRealtimeHoldWaiting:
		return []slog.Attr{slog.String("realtime_step", facts.Step), slog.Int("realtime_attempts", facts.Attempts),
			slog.Int64("realtime_since_ms", facts.SinceUnixMilli)}
	case StageRealtimeHeld:
		return []slog.Attr{slog.String("realtime_cluster", facts.Cluster), slog.String("realtime_topic", facts.Topic),
			slog.Int("realtime_plans", facts.Plans), slog.Int64("realtime_uncommitted_from_ms", facts.UncommittedFromUnixMilli),
			slog.Int64("realtime_register_wait_ms", facts.RegisterWaitMS)}
	case StageRealtimeHoldRefused:
		return []slog.Attr{slog.String("realtime_detail", facts.Detail)}
	case StageRealtimeCoverageGap:
		return []slog.Attr{slog.Int("realtime_partition", int(facts.Partition)),
			slog.Int64("realtime_gap_from_ms", facts.GapFromUnixMilli), slog.Int64("realtime_gap_to_ms", facts.GapToUnixMilli)}
	case StageRealtimePeriodClosed:
		return []slog.Attr{slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli),
			slog.String("realtime_closed_by", facts.ClosedBy), slog.Int("realtime_series", facts.Series),
			slog.Any("realtime_partial_plans", facts.PartialPlans), slog.Any("realtime_no_data_withheld", facts.NoDataWithheld),
			slog.Int("realtime_repeats", facts.Repeats)}
	case StageRealtimeEarlyFailed:
		return []slog.Attr{slog.String("realtime_early_cause", facts.Detail), slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli),
			slog.Int("realtime_repeats", facts.Repeats)}
	case StageRealtimeStallEntered, StageRealtimeVMReadConcluded:
		return []slog.Attr{slog.String("realtime_topic", facts.Topic), slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli),
			slog.String("realtime_vm_read", facts.Detail)}
	case StageRealtimeIdentityIncomparable:
		return []slog.Attr{slog.String("realtime_result_table_id", facts.ResultTableID), slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli),
			slog.String("realtime_identity_check", facts.Detail)}
	case StageRealtimeIdentityMismatchConfirmed, StageRealtimeIdentityMismatchCleared:
		return []slog.Attr{slog.String("realtime_result_table_id", facts.ResultTableID), slog.String("realtime_identity_side", facts.Detail),
			slog.Any("realtime_identity_names", facts.Names), slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli)}
	case StageRealtimeStallLeft:
		return []slog.Attr{slog.String("realtime_topic", facts.Topic), slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli),
			slog.Int64("realtime_since_ms", facts.SinceUnixMilli), slog.Int("realtime_judged_on_vm", facts.JudgedOnVM),
			slog.Int("realtime_unjudged", facts.Unjudged)}
	case StageRealtimeChannelUnread, StageRealtimeChannelReadAgain:
		return []slog.Attr{slog.String("realtime_cluster", facts.Cluster), slog.Any("realtime_channel_unread_reasons", facts.Reasons),
			slog.Int("realtime_groups", facts.Groups), slog.Int64("realtime_since_ms", facts.SinceUnixMilli),
			slog.Int64("realtime_period_start_ms", facts.PeriodStartUnixMilli), slog.Int("realtime_judged_on_vm", facts.JudgedOnVM),
			slog.Int("realtime_unjudged", facts.Unjudged)}
	case StageRealtimePieceSourceUnsettled:
		return []slog.Attr{slog.String("realtime_source_query_group", facts.SourceQueryGroup),
			slog.Int64("realtime_source_next_slot", facts.SourceNextSlot), slog.Int64("realtime_boundary", facts.Boundary)}
	case StageRealtimePieceSourcesTruncated:
		return []slog.Attr{slog.Int("realtime_merged_kept", facts.MergedKept), slog.Int("realtime_merged_dropped", facts.MergedDropped)}
	}
	return nil
}

// refusedTotal is the candidates a rebalance round refused, all reasons.
func refusedTotal(refused map[string]int) int {
	total := 0
	for _, count := range refused {
		total += count
	}
	return total
}
