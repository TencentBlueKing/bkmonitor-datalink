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
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/absentalerts"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/editclose"
)

type Component string

type Stage string

type Result string

type Operation string

type ReasonCode string

type CapacityBudget string

type SourceKind string

type QueryQueueKind string

type AlgorithmFamily string

type AlgorithmDetectorKind string

type AlgorithmEvaluationResult string

type AlgorithmInputName string

type AlgorithmDependencyPoint string

type AlgorithmInputResult string

type SourceRefreshStatus string

type ActivationFailureStage string

type ActivationFailureClass string

const (
	ComponentRuntime      = "runtime"
	ComponentControlPlane = "source"
	ComponentOwnership    = "router"
	ComponentScheduler    = "scheduler"
	ComponentAccess       = "access"
	ComponentEvaluation   = "evaluation"
	ComponentState        = "state"
	ComponentProgress     = "progress"
	ComponentOutput       = "output"
	ComponentResource     = "resource"
	ComponentOther        = "_other"

	StageConfigLoaded             = "config_loaded"
	StageEffectiveTimeMaintenance = "effective_time_maintenance"
	// StageAbsentStrategyClose is the control leader's difference between the
	// alert link's unrecovered alerts and the strategy snapshot, and the
	// closes it pushes for strategies that no longer exist.
	StageAbsentStrategyClose = "absent_strategy_close"
	// StageStrategyEditClose is the control leader's close of the alerts an
	// edit of their strategy orphaned (package editclose).
	StageStrategyEditClose = "strategy_edit_close"
	// StageStrategyScopeClose is the control leader's close of a strategy's
	// alerts outside its current target scope, on its start and on each
	// change of the scope.
	StageStrategyScopeClose   = "strategy_scope_close"
	StageLegacyPodCache       = "legacy_pod_cache"
	StageSnapshotRefreshed    = "snapshot_refreshed"
	StageSnapshotUnavailable  = "snapshot_unavailable"
	StageActivationFailed     = "activation_failed"
	StageActiveQGSet          = "active_qg_set"
	StageObjectCatalog        = "object_catalog"
	StageObjectRead           = "object_read"
	StageFrozenPlanGeneration = "frozen_plan_generation"
	StageActivationHold       = "activation_hold"
	// StageControlHandbackWatch names a fallback Leader's handback watch
	// starting over (control_handback_watch_resets_total): the round could
	// not read the candidates, or went too long without a reading.
	StageControlHandbackWatch = "control_handback_watch"
	// StageTraceExport names a batch of alarmd's own spans the collector
	// did not take (trace_spans_dropped_total{reason="export_failed"}).
	StageTraceExport = "trace_export"
	// StageStateCarryDecided is the Control Leader deciding what an
	// activation whose state generation moved may carry; StageStateCarried
	// is a Worker carrying it for each series. See StateCarryFacts.
	StageStateCarryDecided = "state_carry_decided"
	StageStateCarried      = "state_carried"
	// StageStateCacheDiverged is the first defect of the State
	// cache's compact form the process found: a compact member that parted
	// from the bytes it was taken in from (014 next9 1). Said once a
	// process; the count is state_cache_compact_declined_total
	// {reason="written_diverged"}. See StateCacheMismatchFacts.
	StageStateCacheDiverged = "state_cache_diverged"
	// StageStateCacheVerified is a Slot's sampled round finding values the
	// State cache held that the store did not (014 next7 3.6). See
	// StateCacheMismatchFacts.
	StageStateCacheVerified     = "state_cache_verified"
	StageScheduleCutover        = "schedule_cutover"
	StageDrainingQGReconciled   = "draining_query_groups"
	StageAssignmentAcquired     = "assignment_acquired"
	StageAssignmentLost         = "assignment_lost"
	StageRebalancePlanned       = "rebalance_planned"
	StageControlReadsSpent      = "control_reads_spent"
	StageAssignmentIndexWritten = "assignment_index_written"
	// StageAssignmentSwept names one sweep of the Assignment records by the
	// Control Leader: how many named retired Query Groups and how many of
	// those it reclaimed (AssignmentSweepFacts).
	StageAssignmentSwept = "assignment_swept"
	// StageAssignmentApplied names one assignment change a Worker applied:
	// how many Query Groups it lost, took over and failed to take over, with
	// the first few of each (AssignmentAppliedFacts). It is the line for a
	// handover; the per-Query Group successes are counted and not written.
	StageAssignmentApplied = "assignment_applied"
	// StageViewPublished names one publication of the Control Leader's
	// desired set over the view stream (decision-016): the term revision
	// it produced and how many Workers' views moved. StageViewSession names
	// one Worker's stream opening, being refused or closing, with why
	// (ViewStreamFacts).
	StageViewPublished = "view_published"
	StageViewSession   = "view_session"
	// StageViewInstalled names one install of a view by a Worker: the
	// version, how many entries it holds and how many of their objects the
	// Worker cannot read (ViewStreamFacts).
	StageViewInstalled          = "view_installed"
	StageAssignmentIndexRead    = "assignment_index_read"
	StageTakeoverStarted        = "takeover_started"
	StageTakeoverCompleted      = "takeover_completed"
	StageLeaseRenewed           = "lease_renewed"
	StageFenceChecked           = "fence_checked"
	StageScheduleDue            = "schedule_due"
	StageSlotStarted            = "slot_started"
	StageSlotCompleted          = "slot_completed"
	StageRunnerCompleted        = "runner_completed"
	StageSlotSourceCompleted    = "slot_source_completed"
	StageScheduleCursorAdvanced = "schedule_cursor_advanced"
	StageReplayExpired          = "replay_expired"
	StageReplayTakeover         = "replay_takeover"
	StageSlotDiverted           = "slot_diverted"
	StageRangeDistanceExpired   = "range_distance_expired"
	StageSlotSkipped            = "slot_skipped"
	StageRangeGateDecided       = "range_gate_decided"
	StageSlotWait               = "slot_wait"
	StageQueryAdmission         = "query_admission"
	StageFleetSnapshotPublish   = "fleet_snapshot_publish"
	// StageFleetControlFactsPublish is the control leader's write of its
	// control facts for the fleet view, beside each replica's snapshot.
	StageFleetControlFactsPublish = "fleet_control_facts_publish"
	StageObservationWindow        = "observation_window"
	StageQueryCompleted           = "query_completed"
	StageQueryBudgetResolved      = "query_budget_resolved"
	StageSlotReadinessArrival     = "slot_readiness_arrival"
	StageStatePreflight           = "state_preflight"
	StageGapLoaded                = "gap_loaded"
	StageNoDataDecided            = "no_data_decided"
	// StageNoDataEnd names what one Plan's no-data end index did this round,
	// one outcome a line (NoDataEndOutcomes), counted in Keys.
	StageNoDataEnd = "no_data_end"
	// StageSourceLiveness names one Plan's Levels whose no-data end is held
	// because their source could not be shown alive (sourceliveness), as
	// this process holds them: written while any is held, and once more
	// when none is, so the line that named them clears.
	StageSourceLiveness = "source_liveness"
	// StageNewOpens names one strategy's alerts this process opened in a
	// clock hour past the report floor (newopens.ReportFloor) and its
	// dimension with the most distinct values: written while one is past,
	// and once more when none is, so the fleet's sum for it clears.
	StageNewOpens = "new_opens"
	// StageTargetResolved names what one Plan's target plan resolved to in
	// one Slot: the state the admission filter and the absence judgement
	// both read, and each selector's answer by name (decision-017).
	StageTargetResolved = "target_resolved"
	StageSourceWithheld = "source_withheld"
	// StageNoDataSuspended names a strategy that is being evaluated and whose
	// absence detection is not. It is deliberately not source_withheld: that
	// stage means the strategy is not running, and a reader who has learned
	// to treat those lines as outages would read these the same way.
	StageNoDataSuspended = "no_data_suspended"
	// StageGapGuardProgress names one gap scope's standing at the moment a
	// round read it: how far its release condition has got, and why it is
	// held. Reported every round rather than on change, because the state it
	// exists to show is a count that is not moving.
	StageGapGuardProgress = "gap_guard_progress"
	// StageNoDataMemoryRefused names a Plan whose absence memory the store
	// would not take. The round itself was fine: it judged, it reported, its
	// threshold results were sent. What it could not do is write down what it
	// learned, so the next round reads a memory one round old and every round
	// after that does the same.
	//
	// Its own stage rather than an outcome of the no-data partition, because
	// the Plan already has an outcome -- it was evaluated -- and a second one
	// would make the partition stop adding up.
	StageNoDataMemoryRefused = "no_data_memory_refused"
	// StageNoDataMemoryWritten names what became of a Plan's absence-memory
	// write when the store did not refuse it deterministically. Together with
	// the refusals it is every mutation the store was asked for.
	//
	// It exists because "no refusals lately" is not an answer to "is this
	// Plan's memory being kept". A write that lost a race stores nothing just
	// as a refused one does, and a reader with only the refusal lines cannot
	// tell a Plan that recovered from one that started losing races instead.
	StageNoDataMemoryWritten = "no_data_memory_written"
	// StageNoDataMemoryRead names whether one Plan's memory was read from the
	// per-group record or from none.
	StageNoDataMemoryRead = "no_data_memory_read"
	// StageNoDataMemoryRenewed names one renewal of a Plan's absence-memory
	// key that actually reached the store.
	//
	// Under the per-group representation a Plan whose groups are steady writes
	// nothing, so renewal on the read is the only thing keeping its memory
	// alive. That makes a renewal that stopped working the failure this
	// representation can have that the old one could not, and it has no other
	// signal: not the write family, which is correctly silent for such a Plan,
	// and not the memory itself, which reads fine right up until it is gone.
	StageNoDataMemoryRenewed = "no_data_memory_renewed"
	// StageFrozenStateRenewed names the renewal of the Runtime State keys of
	// the series a Slot read and did not write.
	//
	// The same shape of failure as the no-data memory above, on the other kind
	// of key: a frozen series writes nothing, so nothing refreshes its life,
	// and its state is deleted while the Plan is still evaluating it every
	// minute. Its MISSING reading is the first signal that names that loss --
	// before it, the loss either took a Slot's whole round as a version
	// conflict or went entirely uncounted.
	StageFrozenStateRenewed  = "frozen_state_renewed"
	StageEvaluationCompleted = "evaluation_completed"
	StageSideEffectAdmission = "side_effect_admission"
	// StagePlanActivationChecked is a Plan's activation read on its own,
	// before the Progress commit: the commit's script runs the owner fence,
	// so no fence is read here, and the line is not relayed as fence_checked.
	StagePlanActivationChecked = "plan_activation_checked"
	StageStateAdmission        = "state_admission"
	StageGapGuardCommitted     = "gap_guard_committed"
	StageMutationCompared      = "mutation_compared"
	// StageWarmingPeak names a replica's hourly line on its state writes to
	// series still warming their history: the busiest minute and the groups
	// behind it (WarmingPeak).
	StageWarmingPeak = "state_warming_peak"
	StageEventACKed  = "event_acked"
	// StageNoDataManualCloseChecked names the output's manual-close check of
	// one Plan's batch, written only when it held an alert back or could not
	// read the closes (NoDataManualClose).
	StageNoDataManualCloseChecked = "no_data_manual_close_checked"
	StageStateApplied             = "state_applied"
	StageProgressCommitted        = "progress_committed"
	// StageExecutionEvidenceWritten names the mark an attempt leaves when it
	// wrote state and then could not write the Slot down. It is the only sign
	// that the mark-writing works at all: nothing downstream fails when it does
	// not, so without this a deployment where every such write fails looks
	// exactly like one where none was ever needed.
	StageExecutionEvidenceWritten = "execution_evidence_written"
	StageResourceHard             = "resource_hard"
	// StagePoolOverRelease names a release that would have taken one of the
	// process's reservation counts below zero (PoolOverReleaseFacts): the
	// count stops at zero, and the release is said, once a release.
	StagePoolOverRelease = "pool_over_release"
	StageOther           = "_other"

	ResultTerminal = "terminal"
	ResultRetrying = "retrying"
	ResultPaused   = "paused"
	ResultResumed  = "resumed"
	ResultDegraded = "degraded"
	ResultOther    = "_other"

	ActivationFailureStageActivationLoad  ActivationFailureStage = "activation_load"
	ActivationFailureStageCandidateLoad   ActivationFailureStage = "candidate_load"
	ActivationFailureStageCurrentRecovery ActivationFailureStage = "current_recovery"
	ActivationFailureStageReactivation    ActivationFailureStage = "reactivation"
	ActivationFailureStageCompile         ActivationFailureStage = "compile"
	ActivationFailureStageScheduleCutover ActivationFailureStage = "schedule_cutover"
	ActivationFailureStagePersist         ActivationFailureStage = "persist"

	ActivationFailureClassUnavailable        ActivationFailureClass = "unavailable"
	ActivationFailureClassCorrupt            ActivationFailureClass = "corrupt"
	ActivationFailureClassEpochCollision     ActivationFailureClass = "epoch_collision"
	ActivationFailureClassNotDrained         ActivationFailureClass = "not_drained"
	ActivationFailureClassProjectionConflict ActivationFailureClass = "projection_conflict"
	ActivationFailureClassScheduleConflict   ActivationFailureClass = "schedule_conflict"
	ActivationFailureClassCoverageConflict   ActivationFailureClass = "coverage_conflict"
	ActivationFailureClassCASConflict        ActivationFailureClass = "cas_conflict"
	ActivationFailureClassDependencyIO       ActivationFailureClass = "dependency_io"
	ActivationFailureClassOther              ActivationFailureClass = "other"

	OperationNone               = "none"
	OperationCompile            = "compile"
	OperationCacheHit           = "cache_hit"
	OperationCacheMiss          = "cache_miss"
	OperationCacheEvict         = "cache_evict"
	OperationRequirementCompile = "requirement_compile"
	OperationLoad               = "load"
	OperationDecode             = "decode"
	OperationEncode             = "encode"
	OperationWrite              = "write"
	OperationConsume            = "consume"
	OperationProduce            = "produce"
	OperationACK                = "ack"
	OperationCommit             = "commit"
	OperationOffsetRepair       = "offset_repair"
	OperationSample             = "sample"
	OperationTransition         = "transition"
	OperationNormal             = "normal"
	OperationRetry              = "retry"
	OperationReplay             = "replay"
	OperationProbe              = "probe"
	OperationSupplement         = "supplement"
	OperationOther              = "_other"

	CapacityBudgetSeries         CapacityBudget = "series"
	CapacityBudgetRetainedBytes  CapacityBudget = "retained_bytes"
	CapacityBudgetStateMutations CapacityBudget = "state_mutations"
	CapacityBudgetEvents         CapacityBudget = "events"
	CapacityBudgetGapMutations   CapacityBudget = "gap_mutations"
	CapacityBudgetOther          CapacityBudget = "other"

	SourceKindLegacyStrategy   SourceKind = "legacy_strategy"
	SourceKindCompiledSnapshot SourceKind = "compiled_snapshot"

	QueryQueueNormal   QueryQueueKind = "normal"
	QueryQueueRecovery QueryQueueKind = "recovery"

	AlgorithmFamilyThreshold          AlgorithmFamily = "threshold"
	AlgorithmFamilySimpleRingRatio    AlgorithmFamily = "simple_ring_ratio"
	AlgorithmFamilyOsRestart          AlgorithmFamily = "os_restart"
	AlgorithmFamilyProcPort           AlgorithmFamily = "proc_port"
	AlgorithmFamilyPingUnreachable    AlgorithmFamily = "ping_unreachable"
	AlgorithmFamilySimpleYearRound    AlgorithmFamily = "simple_year_round"
	AlgorithmFamilyAdvancedRingRatio  AlgorithmFamily = "advanced_ring_ratio"
	AlgorithmFamilyAdvancedYearRound  AlgorithmFamily = "advanced_year_round"
	AlgorithmFamilyRingRatioAmplitude AlgorithmFamily = "ring_ratio_amplitude"
	AlgorithmFamilyYearRoundAmplitude AlgorithmFamily = "year_round_amplitude"
	AlgorithmFamilyYearRoundRange     AlgorithmFamily = "year_round_range"

	AlgorithmDetectorKindThreshold          AlgorithmDetectorKind = "Threshold"
	AlgorithmDetectorKindSimpleRingRatio    AlgorithmDetectorKind = "SimpleRingRatio"
	AlgorithmDetectorKindOsRestart          AlgorithmDetectorKind = "OsRestart"
	AlgorithmDetectorKindProcPort           AlgorithmDetectorKind = "ProcPort"
	AlgorithmDetectorKindSimpleYearRound    AlgorithmDetectorKind = "SimpleYearRound"
	AlgorithmDetectorKindAdvancedRingRatio  AlgorithmDetectorKind = "AdvancedRingRatio"
	AlgorithmDetectorKindAdvancedYearRound  AlgorithmDetectorKind = "AdvancedYearRound"
	AlgorithmDetectorKindRingRatioAmplitude AlgorithmDetectorKind = "RingRatioAmplitude"
	AlgorithmDetectorKindYearRoundAmplitude AlgorithmDetectorKind = "YearRoundAmplitude"
	AlgorithmDetectorKindYearRoundRange     AlgorithmDetectorKind = "YearRoundRange"

	AlgorithmEvaluationResultNormal      AlgorithmEvaluationResult = "normal"
	AlgorithmEvaluationResultAbnormal    AlgorithmEvaluationResult = "abnormal"
	AlgorithmEvaluationResultRecovery    AlgorithmEvaluationResult = "recovery"
	AlgorithmEvaluationResultUnavailable AlgorithmEvaluationResult = "unavailable"
	AlgorithmEvaluationResultTerminal    AlgorithmEvaluationResult = "terminal"

	AlgorithmInputNamePrimary AlgorithmInputName = "primary"
	AlgorithmInputNameHistory AlgorithmInputName = "history"

	AlgorithmDependencyPointCurrent          AlgorithmDependencyPoint = "current"
	AlgorithmDependencyPointPrevious         AlgorithmDependencyPoint = "previous"
	AlgorithmDependencyPointTenMinute        AlgorithmDependencyPoint = "ten_minute"
	AlgorithmDependencyPointTwentyFiveMinute AlgorithmDependencyPoint = "twenty_five_minute"
	// Historical offsets stay in provenance; the metric label remains bounded.
	AlgorithmDependencyPointHistorical AlgorithmDependencyPoint = "historical"

	AlgorithmInputResultAvailable   AlgorithmInputResult = "available"
	AlgorithmInputResultMissing     AlgorithmInputResult = "missing"
	AlgorithmInputResultPartial     AlgorithmInputResult = "partial"
	AlgorithmInputResultUnavailable AlgorithmInputResult = "unavailable"

	SourceRefreshPublished SourceRefreshStatus = "PUBLISHED"
	SourceRefreshUnchanged SourceRefreshStatus = "UNCHANGED"
	SourceRefreshConflict  SourceRefreshStatus = "PUBLICATION_CONFLICT"

	ReasonNone                                ReasonCode = "none"
	ReasonStateAlreadyAppliedBeforeEvaluation ReasonCode = "state_already_applied_before_evaluation"
	// ReasonStateSupersededBeforeEvaluation is a series a Slot did not
	// evaluate because its State is a later Slot's: success, like the one
	// above, and the word that keeps it from reading as nothing happened.
	ReasonStateSupersededBeforeEvaluation ReasonCode = "state_superseded_before_evaluation"
	// ReasonInternalUnknown is chosen by a site that has looked at the failure
	// and has nothing finer to say about it.
	ReasonInternalUnknown ReasonCode = "internal_unknown"
	// ReasonHeldBySupplement and ReasonHeldByMaintenance are a round turned
	// away from its Query Group's flight while a supplement of a completed
	// Slot, or a maintenance write, held it: a yield by design, the round run
	// again the moment the hold ends.
	ReasonHeldBySupplement  ReasonCode = "held_by_supplement"
	ReasonHeldByMaintenance ReasonCode = "held_by_maintenance"
	// ReasonSlotCancelled is a Slot, or its query, stopped because the
	// context it ran under was cancelled from above: this process stopping,
	// or its Query Group leaving this Worker. Every rollout's outgoing
	// replicas meet it once per Slot in flight, by design.
	ReasonSlotCancelled ReasonCode = "SLOT_CANCELLED"
	// ReasonNotReported is not chosen by anyone: it is what a failing
	// observation gets when its emitting site reported no reason at all.
	//
	// The two used to be the same value, and they are opposite kinds of fact. A
	// site that says "unknown" has done its job; a site that says nothing is a
	// defect at that site, and the set of such sites is finite - which makes
	// this the value a gate can be written against. Filling in mappings one at
	// a time never ends; "nobody reported one" is a state that can reach zero
	// and be asserted to stay there.
	ReasonNotReported           ReasonCode = "reason_not_reported"
	ReasonCPU                   ReasonCode = "resource_cpu"
	ReasonRSS                   ReasonCode = "resource_rss"
	ReasonHeap                  ReasonCode = "resource_heap"
	ReasonGC                    ReasonCode = "resource_gc"
	ReasonWorkerQueue           ReasonCode = "resource_worker_queue"
	ReasonInflight              ReasonCode = "resource_inflight"
	ReasonConsumerLag           ReasonCode = "resource_consumer_lag"
	ReasonStateBytes            ReasonCode = "resource_state_bytes"
	ReasonContractDeterministic ReasonCode = "contract_deterministic"
	ReasonContractRetryable     ReasonCode = "contract_retryable"
	ReasonContractCoverage      ReasonCode = "contract_coverage"
	ReasonOther                 ReasonCode = "_other"
)

// DurationOnlyStages are the stages whose records carry a duration and nothing
// else. They are emitted by a timing wrapper that stamps every record success,
// deliberately: the failures on those paths report themselves on their own
// records, with their own reasons, so a duration record has no outcome to add.
//
// The list is here, beside the stage names, because two places have to agree
// with it and neither of them is where the records are produced. The object
// page renders a trace and was printing that success stamp as an outcome, so a
// round blocked inside the Slot source showed "fetched what to compute:
// success" directly above the record that said it was blocked -- a reader
// following the trace went one stage past the answer.
//
// The page held its own copy of this list, which is the arrangement that goes
// stale the first time a third timing call is added: the new stage would print
// as an outcome again, with nothing failing. Both sides are checked against
// this one instead.
var DurationOnlyStages = []string{
	StageSlotSourceCompleted,
	StageRunnerCompleted,
}

type ComponentStage struct {
	Component Component
	Stage     Stage
}

type Counts struct {
	Messages   int64
	Records    int64
	Plans      int64
	Levels     int64
	Events     int64
	Bytes      int64
	Keys       int64
	StateBytes int64
	// StateFetchMillis and StateDecodeMillis split a state preflight's time
	// into the store's reads and this process's decoding of what they
	// returned; see execution.PreflightTiming.
	StateFetchMillis  int64
	StateDecodeMillis int64
	// Evaluations is, on an evaluation_completed line, how many series
	// evaluations it stands for: routine ones of one Plan's batch are one
	// line (MergeRoutineEvaluation), and zero is one, a line of its own.
	Evaluations int64
}

// EvaluationsOf is how many series evaluations an evaluation_completed
// observation stands for.
func EvaluationsOf(observation Observation) int64 { return max(1, observation.Counts.Evaluations) }

// TargetResolutionFacts is one Plan's target plan resolved for one Slot:
// the composed state, the age of a snapshot served past a failed refresh,
// and every selector's answer by name. It is the one place the reader
// learns why a target plan's Plan admitted what it admitted and whether its
// absence was judged.
type TargetResolutionFacts struct {
	StrategyID string
	// TenantID and BusinessID are the Plan's, and IntervalSeconds its period:
	// how soon it is resolved again.
	TenantID        string
	BusinessID      string
	IntervalSeconds int64
	State           string
	// ScopeGroups says the selectors are the dynamic groups a target scope
	// names, read for the Slot, and not a target plan's: the groups are
	// counted with every selector, the resolution not with target plans'.
	ScopeGroups bool
	// StaleAgeSeconds is non-zero when a selector answered from a snapshot
	// kept past a failed refresh: resolved_from_stale_snapshot.
	StaleAgeSeconds int64
	Selectors       []TargetSelectorFacts
}

// TargetSelectorFacts is one selector's answer.
type TargetSelectorFacts struct {
	Kind, ID, State, Reason string
	Kept, Dropped           int
	// NodeMissing marks a topology reference to a node the topology cache
	// does not list; NodeForeign one whose node holds hosts under another
	// business only. Both are carried to the object row as they are.
	NodeMissing bool
	NodeForeign bool
	// FromHostIndex marks a selector whose reason is the host index's
	// judgement: stale is also a group's own word.
	FromHostIndex bool
	// DroppedMembers names the first dropped members as "<id>:<reason>"
	// (targetplan.MaxNamedDroppedMembers at most): which members to look at.
	DroppedMembers []string
}

// NoDataSlotFacts is what happened to one Plan's no-data detection in one Slot.
//
// Outcome is the whole point. A Plan that detects no-data lands on exactly one
// outcome every Slot, and the three that are not EVALUATED are different kinds
// of "did not judge" that look identical once the round is over: a query that
// did not cover the period, a Slot that could not carry the work, a memory this
// build cannot read. Folding them together loses the one that never resolves
// on its own.
type NoDataSlotFacts struct {
	Outcome string
	// Plans is how many Plans landed on that outcome, so one observation can
	// carry a whole Slot rather than one per Plan.
	Plans int
}

// GapProgressFacts is one gap scope's release condition as a round found it.
//
// The page's sentence is "releasing needs N consecutive complete rounds,
// currently k". Nothing emitted k or N: they lived only inside the persisted
// marker and inside a conflict error, so a strategy sitting at 0 of 5 for
// hours looked from outside exactly like one nobody had looked at. The
// numbers are what turn "this guard is holding" into "this guard has made no
// progress since it was raised".
//
// Reported on every round a marker is read, deliberately not only when it
// changes. A converging guard moves k every round and a stuck one does not,
// and the stuck one is what somebody is looking for -- a changed-only rule
// would say nothing about exactly the case this exists for.
// GapStatementFacts is one Plan's gap marker statements within one Slot, when
// there is more than one of them.
//
// The two lists are reported apart because they are two different defects: a
// statement in each is the accumulation across series batches assembling a
// shape no batch produced, and two in one list is one batch or one merge
// producing two statements for one key. The digests are what let two Slots'
// lines be compared, and the expected revisions are what say whether the
// second statement could ever have applied after the first.
// StoreCallFacts is the store call a failed Slot's error carries when that
// call failed because the store did not answer (redisfailure.CallError):
// which client and job made it, why it failed, how long it ran, and how much
// of its caller's deadline it had when it was issued. The two durations are
// what tell a store that hung from a call that was issued with almost no
// time left by the steps before it and was only the last thing to run out:
// a Waited close to a usual Left is the first, a Left far below the caller's
// usual budget the second.
type StoreCallFacts struct {
	Client string
	Caller string
	Reason string
	Waited time.Duration
	// Left is meaningful when LeftKnown: the caller's context had a deadline.
	Left      time.Duration
	LeftKnown bool
}

type GapStatementFacts struct {
	// Shape is "across_lists" or "within_one_list".
	Shape string
	// BeforeEvents and AfterState are each list's "digest@expected_revision",
	// in a stable order.
	BeforeEvents []string
	AfterState   []string
	// Statements is how many there were in total.
	Statements int
}

type GapProgressFacts struct {
	// Scope is "plan" or the level id, so the two kinds are not told apart by
	// a zero.
	Scope string
	// Status is GAPPED or WARMING. Only a warming scope is counting up, and a
	// reader shown k/N against a gapped one would read a stalled count where
	// there is no count.
	Status string
	Reason string
	// Required and Observed are N and k.
	Required uint32
	Observed uint32
	// Progress is where k stands against N as a bounded word, so a reader and
	// a metric label agree without either deriving it again.
	Progress string
}

// NoDataStallFacts names one Plan whose no-data detection has stopped rather
// than missed a round: it has skipped noDataPersistentSkipRounds Slots in a
// row, and this is the round it crossed. Reported once per stall, not once per
// round -- a count of rounds is what the outcome buckets already give.
type NoDataStallFacts struct {
	Outcome string
}

// NoDataAbsenceFacts is what one Plan's no-data round decided about its
// groups, on the round it decided: the counts the evaluation reports, and the
// horizon it decided them against.
//
// One line per Plan per Slot that judged, carrying the counts as the round
// counted them at the site of each decision. Nothing here is a difference
// between this round's memory and the last: a difference reads zero in the
// round that failed to load the memory, which is the round most worth
// reporting. Expired is the absences this round stopped tracking; Suppressed
// the groups it met already stopped -- the standing size of what the horizon
// is holding down, which is the number a deployment that switched the horizon
// on has no other way to see. Absent is the groups still tracked and reported
// absent this round. HorizonSeconds is the Plan's effective horizon as
// compilation froze it, zero for none: the same round key that recompiles a
// Plan when the platform's changes is what keeps this current.
type NoDataAbsenceFacts struct {
	Outcome        string
	HorizonSeconds int64
	// HorizonSource is where the horizon came from as compilation froze it
	// beside the number: PLATFORM or STRATEGY, empty for no horizon and for
	// a Plan compiled before the source was frozen.
	HorizonSource string
	RosterSource  string
	Expected      uint64
	Present       uint64
	Absent        uint64
	Unavailable   uint64
	Dropped       uint64
	Expired       uint64
	Suppressed    uint64
	// ManualClosed is the absences this round stopped because a user closed
	// their alert by hand (decision-024).
	ManualClosed uint64
	// AbsentAges is Absent by how long each absence has been open at this
	// round -- this round, under an hour, under a day, a day or more -- as
	// the evaluation filed them from the same start the horizon reads. They
	// sum to Absent. This is what says whether a horizon can reach anything:
	// thousands of absences all under an hour old are groups that report
	// every few rounds and reset their clock, which no horizon stops, and
	// the last bucket is what a one-day horizon would.
	AbsentAges NoDataAbsentAges
}

// NoDataAbsentAges is the age buckets of the absences one round reported.
type NoDataAbsentAges struct {
	ThisRound uint64
	UnderHour uint64
	UnderDay  uint64
	DayOrMore uint64
}

// NoDataAbsenceOutcomes is every count the absence line carries, in the order
// the metric creates them, so a label nothing ever wrote can be told from one
// that wrote zero.
var NoDataAbsenceOutcomes = []string{
	"expected", "present", "absent", "unavailable", "dropped", "expired", "suppressed", "manual_closed",
}

// NoDataMemoryRefusalFacts is one Plan's refused absence-memory write: why the
// store said no and, when the refusal was about size, the two numbers it
// compared.
//
// The numbers are the point. "This Plan's memory did not fit" is not something
// a reader can act on: a record a little over the bound and one many times it
// are different situations, and a bound that moved under an unchanged record
// is a third. With the measurement on the line, the same reader can see which
// one this is and whether it is getting worse.
// NoDataMemoryWriteFacts is what became of one Plan's absence-memory write.
//
// Outcome is the store's own word for it rather than a success flag, because
// the four that are not APPLIED are four different situations: the record was
// already this round's, a newer one won, another writer got there, or the
// store could not be reached. A page that only knew "stored / not stored"
// would send a reader looking in the same place for all of them.
type NoDataMemoryWriteFacts struct {
	Outcome string
	// Stored says whether the store now holds what this round wanted written.
	// It is carried rather than derived at each reader, so the one place that
	// decides which outcomes count is the one place anybody has to agree with.
	Stored bool
	// Conflict is the comparison that refused the write, and is set only on a
	// conflict.
	//
	// A refusal that names no values is not something anyone can act on. A
	// whole fleet's writes were refused for a day and the line said
	// reason_not_reported: the store knew which comparison failed and what the
	// two sides were, and none of it left the store. The reason code cannot
	// carry it either, because a conflict is not a rejection and has none.
	Conflict *NoDataMemoryConflictFacts
	// DerivedFrom is the record the refused statement was built from: none,
	// for a statement that replaces the whole record, or the per-group record
	// for a delta.
	DerivedFrom string
}

// NoDataMemoryConflictFacts is the comparison a refused memory write lost.
type NoDataMemoryConflictFacts struct {
	// Kind is the store-wide conflict vocabulary, so this line and the runtime
	// state's answer one query rather than two.
	Kind string
	// Persisted and Proposed are the two memory digests. Empty on a conflict
	// about which record exists rather than about what it says.
	Persisted string
	Proposed  string
	// ExpectedRevision is what the statement was derived against and
	// StoredRevision what the record holds. Both are always rendered, because
	// the pair is the comparison: either alone leaves a reader guessing which
	// way it went.
	ExpectedRevision uint64
	StoredRevision   uint64
}

// NoDataMemoryReadFacts says which stored shape one Plan's memory came from.
type NoDataMemoryReadFacts struct {
	// Representation is execution.NoDataRepresentation as text. NONE is a
	// value and not an omission: every load lands on exactly one of the three,
	// so the three add up to the Plans that were asked for, and a reader can
	// check that rather than assume it.
	Representation string
	// ManualClosesUnread is a memory that was read when its strategy's manual
	// closes could not be: the round ran without them.
	ManualClosesUnread bool
}

// NoDataMemoryRenewalFacts is what one renewal did.
//
// Renewed false is the ordinary case and not a failure: the key had enough life
// left, which is what the threshold is for. The failure is carried by the
// observation's result and reason, not by this flag, so a reader cannot mistake
// a skipped renewal for a broken one.
type NoDataMemoryRenewalFacts struct {
	Renewed    bool
	TTLSeconds int64
}

// PoolOverReleaseFacts is a release that would have taken one of the
// process's reservation counts below zero: the count's kind
// (PoolOverReleaseKinds), what the release gave back and what the count held
// then. The count stopped at zero.
type PoolOverReleaseFacts struct {
	Kind        string
	Asked, Held uint64
}

// The process's reservation counts a release can be past, closed.
const (
	PoolOverReleaseSeries        = "series"
	PoolOverReleaseRetainedBytes = "retained_bytes"
	PoolOverReleaseStates        = "states"
	PoolOverReleaseEvents        = "events"
	PoolOverReleaseGaps          = "gaps"
	PoolOverReleaseGapFacts      = "gap_facts"
)

// PoolOverReleaseKinds is every kind.
var PoolOverReleaseKinds = []string{PoolOverReleaseSeries, PoolOverReleaseRetainedBytes, PoolOverReleaseStates,
	PoolOverReleaseEvents, PoolOverReleaseGaps, PoolOverReleaseGapFacts}

// ExecutionEvidenceFacts is how far an earlier attempt at a Slot got.
//
// One typed fact rather than three loose fields, so a reader that has it has
// all of it: the kind without the counts cannot tell a fully executed Slot from
// a partly executed one, and the counts without the kind cannot tell zero
// applied from unreadable.
type ExecutionEvidenceFacts struct {
	Kind         string
	PlansApplied int
	PlansTotal   int
}

// OutputRejectionFacts is a refusal to write the round's events, as the sink
// states it: which of its refusals (a converter that could not build the
// message, a client that would not send it) and the sentence that decided
// it. The sentence is the sink's own and carries no identity; the identity
// is on the trace. It travels as facts because the words used to be read
// out of an error chain three wrappers deep, bounded from whichever end
// happened to keep them, and the two refusals were one code with a broker
// that did not answer.
type OutputRejectionFacts struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// FrozenStateRenewalFacts is what one Slot's renewal of frozen Runtime State
// keys found.
//
// Frozen is the population the four outcomes are counted out of, and it is
// here for the same reason StateWriteReuseFacts carries a total: every outcome
// reading zero is the expected healthy state for a Slot with nothing frozen,
// and it is also exactly what a renewal that never runs looks like. With the
// population beside them, all-zero outcomes and a non-zero Frozen is a real
// measurement, and all-zero outcomes with a zero Frozen while the deployment's
// state_load and state_apply rates differ says the candidate set is wrong.
type FrozenStateRenewalFacts struct {
	// Due, Read and Written are where this Slot's series went, counted at the
	// three places the decisions are made, over one population: the series
	// the Slot prepared, real and synthetic no-data alike. Due minus Read is
	// the series the Slot meant to evaluate and never read -- a PRIMARY input
	// that was incomplete skips the State preflight entirely, so those keys
	// age without anything touching them, and a renewal that hangs on the
	// read cannot reach them. Read minus Written is the population the
	// renewal does cover. A Plan folded out of the Slot before any series was
	// prepared is upstream of all three and counted by none.
	//
	// They are here because the first sizing of that population inferred it
	// from state_load minus state_apply, and that difference holds several
	// other things; the estimate came out two orders of magnitude high and the
	// mechanism shipped renewing almost nothing. These three are measured, not
	// inferred, and one of them cannot be derived from the other two.
	Due     int `json:"due"`
	Read    int `json:"read"`
	Written int `json:"written"`
	Frozen  int `json:"frozen"`
	Renewed int `json:"renewed"`
	Fresh   int `json:"fresh"`
	Missing int `json:"missing"`
	Failed  int `json:"failed"`
	// SeriesClasses is the mutations this attempt admitted for writing, by
	// what their series decided (StateSeriesClass), counted at the admission;
	// NotWritten is those of them the attempt did not write, by the exit it
	// left at. They are here, beside Written, so that one observation carries
	// all three and the Slot's reading holds by construction: the classes sum
	// to Written plus every NotWritten, on an attempt that completed and on
	// one that failed.
	SeriesClasses map[StateSeriesKind]map[StateSeriesClass]int64 `json:"series_classes,omitempty"`
	NotWritten    map[StateNotWrittenReason]int64                `json:"not_written,omitempty"`
	// MembersLeft is NotWritten[segment_member_skipped] by the family of the
	// Plan's series the members were left in, real or no_data (015 O1): what
	// the skip saved each family, summing to that reason's count.
	MembersLeft map[StateSeriesKind]int64 `json:"members_left,omitempty"`
	// WriteReuse is the same admitted mutations by how much of what each
	// write carries was already stored (state_write_reuse), counted at the
	// same admission and reported on the observation the classes are, as
	// its StateWriteReuse: the two sum alike on every observation. Reported
	// apart at the admission, the write reuse of a Slot still running when
	// its process stopped was counted and its classes never were, and the
	// process's last minute read more reuse than classes.
	WriteReuse StateWriteReuseFacts `json:"-"`
}

// RecordSeriesClass counts one admitted mutation under its series' class.
func (facts *FrozenStateRenewalFacts) RecordSeriesClass(class StateSeriesClass, series StateSeriesKind) {
	if facts.SeriesClasses == nil {
		facts.SeriesClasses = map[StateSeriesKind]map[StateSeriesClass]int64{}
	}
	if facts.SeriesClasses[series] == nil {
		facts.SeriesClasses[series] = map[StateSeriesClass]int64{}
	}
	facts.SeriesClasses[series][NormalizeStateSeriesClass(class)]++
}

// CloneSeriesWrites gives the facts maps of their own, for a report that
// must not move with the facts it was taken from.
func (facts *FrozenStateRenewalFacts) CloneSeriesWrites() {
	classes := make(map[StateSeriesKind]map[StateSeriesClass]int64, len(facts.SeriesClasses))
	for series, counts := range facts.SeriesClasses {
		classes[series] = maps.Clone(counts)
	}
	if facts.SeriesClasses == nil {
		classes = nil
	}
	facts.SeriesClasses, facts.NotWritten, facts.MembersLeft = classes, maps.Clone(facts.NotWritten), maps.Clone(facts.MembersLeft)
	facts.WriteReuse.Counts = maps.Clone(facts.WriteReuse.Counts)
}

// RecordNotWritten counts admitted mutations the attempt did not write.
func (facts *FrozenStateRenewalFacts) RecordNotWritten(reason StateNotWrittenReason, mutations int) {
	if mutations <= 0 {
		return
	}
	if facts.NotWritten == nil {
		facts.NotWritten = map[StateNotWrittenReason]int64{}
	}
	facts.NotWritten[NormalizeStateNotWrittenReason(reason)] += int64(mutations)
}

// RecordMembersLeft counts mutations the skip left unwritten in a Plan's
// segments of family series, beside RecordNotWritten's segment_member_skipped.
func (facts *FrozenStateRenewalFacts) RecordMembersLeft(series StateSeriesKind, mutations int) {
	if mutations <= 0 {
		return
	}
	if facts.MembersLeft == nil {
		facts.MembersLeft = map[StateSeriesKind]int64{}
	}
	facts.MembersLeft[series] += int64(mutations)
}

// Admitted is every mutation counted under a class; NotWrittenTotal every one
// counted as not written.
func (facts FrozenStateRenewalFacts) Admitted() int64 {
	total := int64(0)
	for _, counts := range facts.SeriesClasses {
		for _, count := range counts {
			total += count
		}
	}
	return total
}

func (facts FrozenStateRenewalFacts) NotWrittenTotal() int64 {
	total := int64(0)
	for _, count := range facts.NotWritten {
		total += count
	}
	return total
}

// Record adds one Plan's renewal outcomes to the Slot's.
func (facts *FrozenStateRenewalFacts) Record(renewed, fresh, missing, failed int) {
	facts.Frozen += renewed + fresh + missing + failed
	facts.Renewed += renewed
	facts.Fresh += fresh
	facts.Missing += missing
	facts.Failed += failed
}

// RecordCensus states where the Slot's series went.
func (facts *FrozenStateRenewalFacts) RecordCensus(due, read, written int) {
	facts.Due, facts.Read, facts.Written = due, read, written
}

// Empty is a Slot that neither meant to evaluate a series nor froze one.
//
// A Slot with series due reports even when nothing was frozen, which is the
// whole point of the census: an all-zero outcome family and no census at all
// read identically, and telling them apart took a deployment.
func (facts FrozenStateRenewalFacts) Empty() bool { return facts.Due == 0 && facts.Frozen == 0 }

type NoDataMemoryRefusalFacts struct {
	// Reason is the store's reason code, so a refusal about size and one about
	// a corrupt record are told apart before anyone reads the numbers.
	Reason string
	// Record, Groups and Limit are set only by a bound refusal. Record says
	// what was measured, and today the one bound left on a memory is how many
	// groups it holds: a memory held one field per group has no size a write
	// can exceed, so the byte measurement that used to be here is gone rather
	// than kept as a field nothing fills.
	Record string
	Groups int
	Limit  int
	// LimitSource is whose Limit is: platform (the deployment's), strategy
	// (the item's own max_groups), or share for a BYTES refusal, whose Limit
	// is the share in bytes and Bytes what the memory held.
	LimitSource string
	Bytes       uint64
}

// NoDataCensusFacts is how many Plans this Slot had that detect no-data, before
// anything was decided about them.
//
// It exists because every other no-data signal is conditional on a Plan getting
// far enough to land on an outcome, and the failure that has now hidden three
// times running is a Plan never getting there at all: nothing is judged, so
// nothing is counted, so every outcome reads as a computed zero and no line is
// written. This is counted in the same pass that produces the outcomes and is
// reported on every Slot including the ones with none, so the two can be read
// against each other -- they must agree, and a census above the outcomes is a
// Plan that was dropped between being seen and being judged.
type NoDataCensusFacts struct {
	// Hop is where along the way from the leader's Catalog to the worker's
	// Slot this count was taken. Every hop reports one, so the first one that
	// reads zero is where the Plans stop existing.
	//
	// Three releases were spent proving from the call graph that each hop
	// carries the section, and production read zero every time. A count per
	// hop replaces the argument with a number.
	Hop   string
	Plans int
}

// The hops a no-data Plan passes on its way from the leader's Catalog to being
// judged in a Slot. Each is counted where the Plans are in hand, and reported
// whether or not there are any.
const (
	// NoDataHopPublished is the count decoded back out of the bytes the leader
	// just wrote. It is taken from the payload rather than the struct it was
	// built from, because what a later process reads is the payload.
	NoDataHopPublished = "published"
	// NoDataHopAssembledBytes is how many times the Segment's stored object
	// names the no-data section, counted in the bytes before anything decodes
	// them. Beside NoDataHopAssembled it separates a decoding fault from a
	// Segment naming an object that never carried the section: the two produce
	// the same zero everywhere downstream.
	NoDataHopAssembledBytes = "assembled_bytes"
	// NoDataHopAssembled is what a worker got back from the object store for
	// the Segment it is executing, after decoding.
	NoDataHopAssembled = "assembled"
	// NoDataHopFrozen is what survived compilation into the Slot's due set.
	NoDataHopFrozen = "frozen"
	// NoDataHopDue is what the no-data round found when it walked that due set.
	NoDataHopDue = "due"
)

// NoDataHops is every hop, for a reader to bound the family by and for the
// metric to create each label at startup: a hop that reports nothing and a hop
// that reports zero are the whole difference this family exists to show.
var NoDataHops = []string{
	NoDataHopPublished, NoDataHopAssembledBytes, NoDataHopAssembled, NoDataHopFrozen, NoDataHopDue,
}

// SegmentContentFacts says whether the Segment a Slot executes names the object
// the latest publication names for its Query Group.
//
// A Segment carries the object digest it was cut with, and a publication that
// changes execution content writes new objects and leaves the old ones in
// place. A fleet whose Segments are not recut keeps executing the old content
// with every other signal healthy -- the objects load, the digests verify, the
// Plans compile, the Slots pass -- and the only symptom is that a change made
// in the source never takes effect.
type SegmentContentFacts struct {
	State string
}

// SourceWithheldFacts is what one withheld object has to say that nothing else
// already carries.
//
// It is three fields because the rest already have a home: the strategy, the
// business, the snapshot, the level and the scope are all TraceFields, and
// putting them here too would be the same fact in two places under two names.
// What is left is the pair that says what happened and why, plus how much of
// the round did not fit.
//
// Reason is here rather than in ReasonCode because a control-plane observation
// only keeps its reason string when it carries a source kind and the reason is
// one of the source classes; these are neither, so ReasonCode would fold every
// one of them to _other and the line would say a refusal happened without
// saying which.
type SourceWithheldFacts struct {
	Disposition string
	Reason      string
	// Field is where in the strategy document the refusal happened. The reason
	// alone names a class; a document has a few hundred keys, and which one it
	// was is the difference between a line an operator can act on and one they
	// have to reproduce offline. Empty when the refusal is not about a field.
	Field string
	// Detail is what the record said beyond its reason and field, bounded:
	// the compiler's words for a refusal, or for a strategy a departure mark
	// took out (DEPARTED_MARK) the mark's state, when it was written and the
	// change signal of the last listing the strategy left. Empty when none.
	Detail string
	// AbsentSince is when a strategy under or out of the removal grace was
	// first found absent from the strategy list, in Unix seconds; zero on
	// every other record and on a removal that served no grace.
	AbsentSince int64
	// Dropped is how many further objects the round could not fit into its
	// line budget, reported on the last line of the round. A report that was
	// cut without saying so reads as a complete one.
	Dropped int
}

type QueryPermitFacts struct {
	QueueKind        QueryQueueKind
	Admission        bool
	NormalWaiting    int
	RecoveryWaiting  int
	NormalInflight   int
	RetryInflight    int
	ReplayInflight   int
	ProbeInflight    int
	RecoveryInflight int
}

type ActiveQGSetFacts struct {
	Operation   string
	Result      string
	QueryGroups int
	ObjectBytes int
	// TimelinesAged and TimelinesFirst are the Schedule timelines a renewal
	// renewed: the ones this Control Leader term last renewed or wrote a
	// third of the catalog TTL ago or more, and the ones it had not.
	TimelinesAged  int
	TimelinesFirst int
	Duration       time.Duration
}

// ScheduleCutoverFacts describe one publication cutover as the Control
// Leader wrote it: how many Schedule timelines it rewrote, the bytes it sent
// in the one compare-and-set call, the largest single timeline among them,
// and what the pruning of dead Segments did. PrunesSkipped counts timelines
// that were left unpruned because their Progress could not be read, by
// reason; those timelines keep growing until a later cutover reads it.
type ScheduleCutoverFacts struct {
	Result string
	// Reason names why a failed cutover failed, from the control plane's
	// bounded list. Empty on success. Without it a cutover that has been
	// failing every round says only that it failed, which is what let one
	// fail about twice a minute for eleven hours while the fleet quietly
	// stopped picking up published changes.
	Reason string
	// QueryGroup is the one the cutover was working on when it stopped, so a
	// reader has somewhere to look rather than a whole population.
	QueryGroup       string
	Timelines        int
	PayloadBytes     int
	MaxTimelineBytes int
	TimelineBytes    []int
	SegmentsPruned   int
	PrunesSkipped    map[string]int
	Duration         time.Duration
	// QueryGroups counts what the cutover did with each Query Group, by
	// ScheduleCutoverDecisions; TimelinesRead is how many timelines it read
	// to decide, which is the population until a process has verified the
	// open Segments once and the changed set after; RevisionsFolded is how
	// many superseded output context revisions it folded away;
	// ContentSource names where the previous population came from.
	QueryGroups     map[string]int
	TimelinesRead   int
	RevisionsFolded int
	ContentSource   string
	// ReadHoldLinks counts the moved Plans' links to the groups they left,
	// by ScheduleCutoverReadHoldLinks.
	ReadHoldLinks map[string]int
	// Samples names, for each of ScheduleCutoverSampledDecisions the cutover
	// made, the first ScheduleCutoverSampleCap Query Groups it made it for,
	// and SamplesTruncated how many more it made it for and did not name.
	// Without them nothing said which Query Groups an edit reached, and a
	// reading of their Slots after the cutover had nothing to join on.
	Samples          map[string][]string
	SamplesTruncated map[string]int
}

// ScheduleCutoverDecisions is the closed vocabulary of what a publication
// cutover does with one Query Group.
var ScheduleCutoverDecisions = []string{"kept", "revised", "cut", "retired", "added", "blocked", "reopened", "retired_unwritten", "repaired"}

// ScheduleCutoverSampledDecisions are the decisions a cutover's line names
// Query Groups for: an edit that moved only output contexts, one that
// changed what runs, and a Query Group arriving or leaving.
var ScheduleCutoverSampledDecisions = []string{"revised", "cut", "added", "retired"}

// ScheduleCutoverSampleCap is how many Query Groups a cutover's line names
// for one decision. An edit reaches a handful: a live deployment's cutovers
// keep some 2,900 Query Groups an hour and revise about one, so 16 names
// every Query Group of an ordinary edit. A bulk change past it is named by
// its count, its first 16 and how many more, and the line stays bounded at
// four lists of 16 identities whatever the change.
const ScheduleCutoverSampleCap = 16

// ScheduleCutoverReadHoldLinks is the closed vocabulary of what a cutover
// does with a Plan's link to the Query Group it left: linked (the state
// generation is unchanged), linked_generation_unknown (a generation could
// not be read; linked to keep ordering), generation_changed (no state
// shared, no link), and the carried links it stops carrying because they
// name the group they are in or are past their lifetime.
var ScheduleCutoverReadHoldLinks = []string{"linked", "linked_generation_unknown", "generation_changed", "dropped_self", "dropped_expired"}

// ReplayExpiryFacts describe one Slot the scheduler gave up replaying.
//
// The reason is the point of them. A Slot too old for the replay window and a
// Slot whose own readiness rule holds it past that window look identical from
// outside -- both end as a skipped grid point with no failure anywhere -- and
// they need opposite responses: the first is a worker that fell behind, the
// second is two settings that disagree and will skip every Slot of that period
// for as long as they do.
//
// ReadyAtUnixMilli and DistanceBoundaryUnixMilli are the two instants the
// third reason compared, and are zero for the others.
// RangeGateOutcome values name what became of the catch-up path on a round
// that gave up on a Slot.
//
// Total by construction: the five refusals are the gate's own conditions in
// the order it writes them, the two post-build words are the only other ways
// the range is not used, and applied is the rest. A round that expires a Slot
// reports exactly one of them, so the share that never reaches the builder is
// readable against the share that does without remembering a previous round.
//
// unexplained means the gate and the description of it disagree. It should
// stay at zero; a reading above zero is a defect in one of the two, not a
// state of the Query Group, and is the reason the word exists rather than a
// silent fallthrough.
const (
	RangeGateApplied               = "applied"
	RangeGateProgressMissing       = "progress_missing"
	RangeGateNextSlotMoved         = "next_slot_moved"
	RangeGateUnfinishedSlotPresent = "unfinished_slot_present"
	RangeGateNoRangeFlight         = "no_range_flight"
	// The builder's own refusals. These six replaced one not_eligible bucket:
	// a round that reached the builder and came back empty used to be
	// indistinguishable from any other, and the six conditions behind it need
	// different answers -- a schedule whose Plans disagree is a control-plane
	// fact, a Slot whose deadline has not arrived is a round too early, and a
	// range of fewer than two Slots is a Query Group that is not actually
	// backlogged and has nothing to catch up.
	RangeGateRecoveryDisabled   = "recovery_disabled"
	RangeGatePlansMismatch      = "plans_mismatch"
	RangeGateDeadlineNotReached = "deadline_not_reached"
	RangeGateStepsBelowOne      = "steps_below_one"
	RangeGateFreezeFailed       = "freeze_failed"
	RangeGateProofTooLarge      = "proof_too_large"
	RangeGateUnexplained        = "unexplained"
)

// RangeGateOutcomes is every value the outcome takes, for the partition to
// pre-create and for a reader to bound the family by.
var RangeGateOutcomes = []string{
	RangeGateApplied, RangeGateProgressMissing, RangeGateNextSlotMoved,
	RangeGateUnfinishedSlotPresent, RangeGateNoRangeFlight,
	RangeGateRecoveryDisabled, RangeGatePlansMismatch, RangeGateDeadlineNotReached,
	RangeGateStepsBelowOne, RangeGateFreezeFailed, RangeGateProofTooLarge,
	RangeGateUnexplained,
}

// RangeGateFacts is one round that gave up on a Slot, and what the catch-up
// path did with it.
//
// The three values the gate compared travel beside the word, so a reader can
// check the word against them rather than trust it -- the same reason both
// candidate bounds travel on a distance expiry. They are locals of one
// comparison and are kept nowhere else.
type RangeGateFacts struct {
	Outcome string `json:"outcome"`
	// ProgressNextSlot and ExpectedNextSlot are the two the gate compares;
	// ProgressPresent distinguishes a Progress record that is absent from one
	// whose next Slot happens to be zero.
	ProgressPresent  bool  `json:"progress_present"`
	ProgressNextSlot int64 `json:"progress_next_slot"`
	ExpectedNextSlot int64 `json:"expected_next_slot"`
	// UnfinishedSlotPresent is the condition that would mean the Query Group
	// is still holding the Slot it began, and the evaluation time says which.
	UnfinishedSlotPresent        bool  `json:"unfinished_slot_present"`
	UnfinishedSlotEvaluationTime int64 `json:"unfinished_slot_evaluation_time"`
	// The two candidate bounds the builder's distance branch compared, when
	// the refusal came from a branch that had computed them. BoundsKnown says
	// so: the other refusals never compute these, and reporting zeroes for
	// them would put two numbers that do not exist beside a word, which is
	// what the reader would then divide the population by.
	BoundsKnown   bool  `json:"bounds_known"`
	DistanceBound int64 `json:"distance_bound"`
	DeadlineBound int64 `json:"deadline_bound"`
}

func normalizeRangeGateFacts(facts *RangeGateFacts) *RangeGateFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	known := false
	for _, outcome := range RangeGateOutcomes {
		if normalized.Outcome == outcome {
			known = true
			break
		}
	}
	if !known {
		normalized.Outcome = RangeGateUnexplained
	}
	return &normalized
}

// RangeBoundByDistance, RangeBoundByDeadline and RangeBoundByBoth name which
// of the two candidate bounds produced an expired range.
//
// A closed set of three, because a reader partitioning the skipped population
// by it needs every range to land in one of them, and because the two causes
// call for opposite responses: bound by distance is a Query Group far behind
// the head of its schedule, bound by deadline is one that is barely past its
// own query deadline and is being given up on anyway.
const (
	RangeBoundByDistance = "distance"
	RangeBoundByDeadline = "deadline"
	RangeBoundByBoth     = "both"
)

// RangeBoundByValues is every value the label takes, for the partition to
// pre-create and for a reader to bound the family by.
var RangeBoundByValues = []string{RangeBoundByDistance, RangeBoundByDeadline, RangeBoundByBoth}

// RangeDistanceFacts is one expired range given up on for distance, with the
// numbers that decided how wide it is.
//
// These are locals of the call that builds the range and exist nowhere else:
// the sealed proof carries the range that was produced, not the two candidate
// bounds that produced it. Without them a Query Group shedding Slots reports
// GAP_SKIPPED completions and nothing more, and every question about the
// shape of the shedding -- how far behind, which bound bit first, from which
// Slot -- can only be answered by arithmetic on completion counts. A cohort
// skipping forty percent of its Slots went a day without a mechanism for
// exactly that reason.
//
// Both bounds travel, not only the one that won, and BoundBy is derived from
// the same two numbers reported beside it so a reader can check the label
// rather than trust it.
type RangeDistanceFacts struct {
	// HeadSteps is how many intervals the clock is past the first unfinished
	// Slot; DeadlineSteps how many it is past that Slot's own query deadline.
	HeadSteps     int64 `json:"head_steps"`
	DeadlineSteps int64 `json:"deadline_steps"`
	// Steps is the width the range was actually built to, after the segment
	// boundary and the count width have clamped it, and SlotCount the Slots
	// it covers.
	Steps     int64  `json:"steps"`
	SlotCount uint32 `json:"slot_count"`
	// FirstEvaluationTime is the Slot the range starts at, so the skipping can
	// be followed Slot by Slot rather than only counted.
	FirstEvaluationTime int64  `json:"first_evaluation_time"`
	IntervalSeconds     int64  `json:"interval_seconds"`
	MaxReplaySlots      uint32 `json:"max_replay_slots"`
	BoundBy             string `json:"bound_by"`
}

func normalizeRangeDistanceFacts(facts *RangeDistanceFacts) *RangeDistanceFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	switch normalized.BoundBy {
	case RangeBoundByDistance, RangeBoundByDeadline, RangeBoundByBoth:
	default:
		// An unnamed bound is a producer this build does not know about, not
		// a reason to drop the rest of the numbers.
		normalized.BoundBy = RangeBoundByBoth
	}
	return &normalized
}

// InputSliceValuesFacts is one listing of a Query Group's dimension values
// asked at its cold start (015 C2 section 4.9, (d)): how it came out
// (InputSliceValuesOutcomes), what it cut the starting slices by
// (InputSliceValuesCuts), and how long it took.
type InputSliceValuesFacts struct {
	Outcome string
	Cut     string
	Seconds float64
}

type ReplayExpiryFacts struct {
	Reason                    string
	Distance                  uint32
	AgeSeconds                float64
	ReadyAtUnixMilli          int64
	DistanceBoundaryUnixMilli int64
	// HeldBy is what the round before this one did with the Query Group, when
	// that round did not run its Slot.
	HeldBy *HeldByFacts `json:"held_by,omitempty"`
}

// HeldByNothing is the word for a Slot that no previous round held: either the
// round before it executed, or there was no round before it.
//
// It is a word rather than an absent field so the family is total. "Which
// Slots were held, and by what" is a distribution, and a distribution whose
// commonest case is a missing key cannot be read as one.
const HeldByNothing = "none"

// HeldByReadinessDeferred is the round that entered Execute and was handed
// back by access with an instant to wait for. It is not one of the run
// outcomes -- that reading folds it into execute_returned, because the round
// did return from Execute -- but from the next Slot's point of view it is a
// holder like any other, and the commonest one worth telling apart: "the data
// was not ready yet" and "the query backend refuses this strategy" are
// different problems with different owners.
const HeldByReadinessDeferred = "query_readiness_deferred"

// HeldByFacts is why the round before this one left the Slot unrun.
//
// Four Query Groups shed a Slot every round for hours and the completion line
// said GAP_SKIPPED, which names the outcome and not one thing about the cause.
// The cause was already recorded -- the Runner names its own decision on every
// round -- but in a different line, of a different stage, at a different
// timestamp, so reading it meant joining three tables by Query Group and
// second. Carrying the previous round's word on the line that reports the
// consequence is what makes the consequence answerable on its own.
//
// Decision takes the values run_one_return_total{outcome} takes, plus
// HeldByNothing, deliberately: the two are then the same vocabulary and a
// reader can go straight from "these Slots were skipped, held by X" to the
// fleet-wide rate of X without translating between two word lists.
type HeldByFacts struct {
	Decision string `json:"decision"`
	// AtUnixMilli is when that round reached its decision, so the gap between
	// it and this Slot's own deadline is readable rather than assumed.
	AtUnixMilli int64 `json:"at_ms"`
	// The cooldown's own two numbers, present only when Decision names the
	// cooldown. A cooldown that has failed sixteen times and one that has
	// failed once are the same word and different situations, and the instant
	// it runs to says whether this Slot ever had a chance.
	QueryCooldownFailures   uint32 `json:"query_cooldown_failures,omitempty"`
	QueryCooldownUntilMilli int64  `json:"query_cooldown_until_ms,omitempty"`
	// ReadyAtUnixMilli is the instant access told the previous round to wait
	// for, present only when Decision is the readiness deferral. The word
	// alone says the data was not ready; this says until when, which is the
	// difference between a Slot that missed its chance by a moment and one
	// whose readiness lands past its own deadline every time.
	ReadyAtUnixMilli int64 `json:"ready_at_ms,omitempty"`
}

// HeldByDecisions is every value Decision takes, for the partition to
// pre-create and for a reader to bound the family by.
var HeldByDecisions = append([]string{HeldByNothing, HeldByReadinessDeferred}, RunOutcomes...)

func normalizeHeldByFacts(facts *HeldByFacts) *HeldByFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if !ValidHeldByDecision(normalized.Decision) {
		normalized.Decision = HeldByNothing
	}
	if normalized.Decision != "query_cooldown" {
		normalized.QueryCooldownFailures, normalized.QueryCooldownUntilMilli = 0, 0
	}
	if normalized.Decision != HeldByReadinessDeferred {
		normalized.ReadyAtUnixMilli = 0
	}
	return &normalized
}

func ValidHeldByDecision(value string) bool {
	return value == HeldByNothing || value == HeldByReadinessDeferred || ValidRunOutcome(value)
}

// SlotWaitFacts is one blocking wait inside a Slot attempt, named and timed.
//
// A Slot attempt that is stuck is the one state the whole pipeline cannot
// describe. Every failure reports itself; waiting reports nothing, so an
// attempt that sat for twenty-two seconds between beginning and issuing its
// query left no line at all -- not an error, not a slow duration, nothing. The
// only readable fact was the silence between two timestamps, and silence
// cannot say which of the several things it could have been waiting on it was.
//
// One fact per wait, always measured and always counted; only the slow ones
// spend log quota, because a three-millisecond wait answers no question and
// there are thousands of them a second.
type SlotWaitFacts struct {
	// Wait is one of SlotWaits.
	Wait string
}

// SlotWaits is the closed vocabulary of the blocking waits inside one Slot
// attempt, in the order an attempt meets them.
const (
	// SlotWaitProgressBegin is the fenced Progress write that opens the Slot.
	SlotWaitProgressBegin = "progress_begin"
	// SlotWaitFinalization is deciding whether this Slot needs a query at all,
	// which reads the frozen Plan and so the Segment's content objects.
	SlotWaitFinalization = "finalization"
	// SlotWaitObjectShare is waiting on another goroutine's in-flight read of
	// the same catalog object. This one has no timeout of its own and no error
	// when it is slow: the joiner waits for whatever the leader is doing.
	SlotWaitObjectShare = "object_share"
)

var SlotWaits = []string{SlotWaitProgressBegin, SlotWaitFinalization, SlotWaitObjectShare}

// SlowSlotWait is the threshold above which a wait is worth a log line. It is
// one settling wait: a wait that outlasts the time the product allows for data
// to land is long enough to be the answer to "why did this Slot take so long".
const SlowSlotWait = 10 * time.Second

// ReasonSlotWaitSlow is a slot_wait line's reason: one wait inside a Slot
// attempt that took SlowSlotWait or longer.
const ReasonSlotWaitSlow ReasonCode = "SLOT_WAIT_SLOW"

// ReplayExpiryReasons is the closed vocabulary of why a replay expired. The
// scheduler's typed constants are held to this list by a test rather than by
// hand, so a new reason cannot arrive without a series to count it.
var ReplayExpiryReasons = []string{
	"REPLAY_AGE_EXCEEDED", "REPLAY_DISTANCE_EXCEEDED", "REPLAY_WAIT_EXCEEDS_DISTANCE", "REPLAY_RANGE_EXPIRED",
	"QUERY_COOLDOWN_GAP",
}

// ReplayTakeoverFacts is one Slot evaluated before this process took its
// Query Group over from another owner (scheduler.TakeoverClock): replayed,
// because nobody here could have run it and it is within the replay age, or
// past the replay age and given up on like any Slot that old. The distance
// rule does not apply to it. TakeoverOffsetSeconds is how long after the
// takeover the Slot was first classified. One is reported per Slot and
// outcome, however many times the Slot is classified: a Slot retried after a
// failed replay is not reported again, and one replayed and later given up
// on for its age is reported under each. A Query Group the degraded pool
// holds reports none: its Slots are given up on for distance as before.
//
// A diverted Slot is one not yet at its query deadline but with less budget
// left than its query takes (RemainingSeconds below FloorSeconds), sent to
// replay before it starts; FloorSource says whether the floor was the
// group's own reading, the previous owner's as the group's read-hold record
// keeps it, or the configured fallback.
type ReplayTakeoverFacts struct {
	Outcome               string  `json:"outcome"`
	AgeSeconds            float64 `json:"age_seconds"`
	TakeoverOffsetSeconds float64 `json:"takeover_offset_seconds"`
	RemainingSeconds      float64 `json:"remaining_seconds,omitempty"`
	FloorSeconds          float64 `json:"floor_seconds,omitempty"`
	FloorSource           string  `json:"floor_source,omitempty"`
}

// The outcomes of a Slot due before a takeover, closed.
const (
	ReplayTakeoverReplayed    = "replayed"
	ReplayTakeoverAgeExceeded = "age_exceeded"
	ReplayTakeoverDiverted    = "diverted"
)

// Where a diverted Slot's floor came from: the group's own reading here, the
// previous owner's reading its read-hold record keeps, or the fallback.
const (
	TakeoverFloorObserved  = "observed"
	TakeoverFloorInherited = "inherited"
	TakeoverFloorFallback  = "fallback"
)

// ReplayTakeoverOutcomes is every outcome, for the metric to pre-create.
var ReplayTakeoverOutcomes = []string{ReplayTakeoverReplayed, ReplayTakeoverAgeExceeded, ReplayTakeoverDiverted}

// SlotDiversionFacts is one live Slot of a Query Group this process holds
// that was sent to replay before its normal read started, because the read
// would have started with less time before its query deadline than the
// group's query takes: RemainingSeconds below BoundSeconds, the bound the
// group's own reading, the previous owner's its read-hold record keeps, or
// the configured fallback (BoundSource, one of the TakeoverFloor words).
// Reported once per Slot. A Slot due before a takeover is reported under
// ReplayTakeoverFacts instead, as diverted there.
// DivertDecisionFacts is what the scheduler judged when it let a Slot run as
// a normal round rather than send it to replay: when it judged, the frozen
// query deadline and the one the read is cut at under the measured
// post-query tail, the time a read was taken to need and where that came
// from, and what was left by the deadline it judged against. A round that
// then times out carries them on its completion line, so the line says
// whether the round should have been sent away and on what reading.
type DivertDecisionFacts struct {
	ClassifiedAtUnixMilli   int64  `json:"classified_at_ms"`
	FrozenDeadlineUnixMilli int64  `json:"frozen_deadline_ms"`
	LiveDeadlineUnixMilli   int64  `json:"live_deadline_ms"`
	BoundMillis             int64  `json:"bound_ms"`
	BoundSource             string `json:"bound_source"`
	RemainingMillis         int64  `json:"remaining_ms"`
}

// QueryBudgetFacts is the query budget of a round's binding consumer - the
// one whose deadline its read is cut at - as access resolved it: the
// consumer deadline, the frozen downstream reserve and the measured one in
// force (zero when none is published or it fell back), when the consumer's
// data is due, and the query deadlines under each reserve. The window a read
// has is from ReadyAt to LiveQueryDeadline.
type QueryBudgetFacts struct {
	ConsumerDeadlineUnixMilli    int64 `json:"consumer_deadline_ms"`
	FrozenReserveMillis          int64 `json:"frozen_reserve_ms"`
	LiveReserveMillis            int64 `json:"live_reserve_ms"`
	ReadyAtUnixMilli             int64 `json:"ready_at_ms"`
	FrozenQueryDeadlineUnixMilli int64 `json:"frozen_query_deadline_ms"`
	LiveQueryDeadlineUnixMilli   int64 `json:"live_query_deadline_ms"`
	// QueryDeadlineUnixMilli is the deadline the read actually ran under: the
	// live one for a normal round, the recovery deadline access derived for
	// a replay, retry or probe, whose budget is RecoveryBudgetMillis.
	QueryDeadlineUnixMilli int64 `json:"query_deadline_ms"`
	RecoveryBudgetMillis   int64 `json:"recovery_budget_ms,omitempty"`
	// QueryStartedAtUnixMilli is when the round's last query was sent: the
	// gap from its classification to here is time it spent before reading.
	QueryStartedAtUnixMilli int64 `json:"query_started_at_ms,omitempty"`
	// FailedRequest and FailedPlanned are the round's first failed physical
	// query's request deadline facts and own plan, so the round's line says
	// which query was cut and under which deadline; nil when none failed.
	FailedRequest *QueryRequestFacts `json:"-"`
	FailedPlanned *QueryPlannedFacts `json:"-"`
}

// Where a divert decision's bound came from: the Query Group's own measured
// query duration, the previous owner's its read-hold record keeps, the
// configured fallback, or none (no bound applied).
const (
	DivertBoundQueryDuration = "query_duration"
	DivertBoundInherited     = "inherited"
	DivertBoundFallback      = "fallback"
	DivertBoundNone          = "none"
)

type SlotDiversionFacts struct {
	Reason           string  `json:"reason"`
	RemainingSeconds float64 `json:"remaining_seconds"`
	BoundSeconds     float64 `json:"bound_seconds"`
	BoundSource      string  `json:"bound_source"`
}

// SlotDiversionReadinessLate is a Slot whose readiness - its settling wait
// and read hold - landed so near its query deadline that the read could not
// finish before it.
const SlotDiversionReadinessLate = "readiness_late"

// SlotDiversionReasons is every reason, for the metric to pre-create.
var SlotDiversionReasons = []string{SlotDiversionReadinessLate}

// ObjectCatalogFacts describe one write or renewal of the content-addressed
// Query Group objects, output contexts and the manifest that names them for
// one publication. Written counts objects the operation created, Present
// counts objects it found already stored under their digest and left alone,
// Missing counts referenced objects a renewal could not find.
type ObjectCatalogFacts struct {
	Operation     string
	Result        string
	QueryGroups   int
	Written       int
	Present       int
	Missing       int
	ManifestBytes int
	ObjectBytes   int
	// RenewedObjects and RenewedContexts are the keys a renewal renewed:
	// the Query Group objects with the manifest, and the output contexts.
	RenewedObjects  int
	RenewedContexts int
	Duration        time.Duration
}

// ObjectReadFacts describe one read of a catalog object by a Worker: the
// kind of object and how the read went, or, for a Segment, whether the
// Query Group was read by content and if not, why.
type ObjectReadFacts struct {
	Kind   string
	Result string
}

// ObjectReadKinds and ObjectReadResults are the closed vocabularies of
// ObjectReadFacts; a value outside them is reported as "other".
var (
	ObjectReadKinds   = []string{"query_group", "output_context", "segment", "manifest"}
	ObjectReadResults = []string{"hit", "miss", "share", "missing", "invalid", "newer", "object", "legacy_segment", "segment_without_ref", "object_missing", "object_invalid", "object_newer", "object_mismatch"}
)

// StateGenerationSkewFacts report a due Plan whose state generation, as the
// activation record names it, disagrees with a generation derived elsewhere:
// "formula" when this process compiles the same Plan to another generation
// than the Control Leader that published it (tolerated: the record's
// generation governs the Slot), "record" when the record names a generation
// the Query Group object published with it does not carry (refused).
type StateGenerationSkewFacts struct {
	Kind string
	// StrategyID names the Plan the skew was found on; the Slot and Segment
	// travel in the observation's trace fields.
	StrategyID string
}

// StateCarryFacts count history carried across a moved state generation.
// Scope is "plan" for the Control Leader's decision per activation and
// "series" for a Worker's per series; "no_data_plan" is the Control Leader's
// decision about the Plan's no-data state and "no_data_load" what a Worker
// found when it read that state from the generation it moved from. Count is
// how many met Result.
type StateCarryFacts struct {
	Scope  string
	Result string
	Count  int
}

// StateCacheMismatchFacts is a preflight's values the State cache held that
// the store did not, found by its Plan's sampled round: how many, and of the
// first, its strategy, the kind the cache held it as (written, readback,
// compact) and the first field of its view the two differ in ("absent" for a
// key gone, "bytes" for bytes that differ in no field). No value of either
// is carried. On StageStateCacheDiverged it is the first defect of the
// cache's compact form instead: Count 1, Kind compact, and where the member
// parted from its bytes - a view field, "bytes", the reason the check
// declined it, "witness" or "member".
type StateCacheMismatchFacts struct {
	Count      int
	StrategyID string
	Kind       string
	Field      string
}

// StateCarryScopes and StateCarryResults are the closed vocabularies of
// StateCarryFacts; a value outside them is reported as "other".
var (
	StateCarryScopes  = []string{"plan", "series", "no_data_plan", "no_data_load"}
	StateCarryResults = map[string][]string{
		"plan": {"carried", "carried_detect_changed", "none_group_changed", "none_no_common_level", "none_previous_unreadable", "none_discontinuous"},
		"series": {"carried", "carried_across_detect", "nothing_kept", "skipped_guard_warming", "skipped_guard_gapped",
			"old_missing"},
		"no_data_plan": {"carried", "carried_ends_only", "not_carried_semantics_changed",
			"not_carried_previous_unreadable"},
		"no_data_load": {"memory_carried", "memory_previous_empty", "memory_previous_unreadable",
			"ends_carried", "ends_previous_empty", "ends_previous_unreadable", "ends_previous_not_cleared"},
	}
)

func normalizeStateCarryFacts(facts *StateCarryFacts) *StateCarryFacts {
	if facts == nil {
		return nil
	}
	normalized := StateCarryFacts{Scope: "other", Result: "other", Count: facts.Count}
	for _, scope := range StateCarryScopes {
		if facts.Scope != scope {
			continue
		}
		normalized.Scope = scope
		for _, result := range StateCarryResults[scope] {
			if facts.Result == result {
				normalized.Result = result
			}
		}
	}
	return &normalized
}

// StateGenerationSkewKinds is the closed vocabulary of
// StateGenerationSkewFacts; a value outside it is reported as "other".
var StateGenerationSkewKinds = []string{"formula", "record"}

// ActivationHoldFacts report, for one activation attempt, the Query Groups
// the publication brings back from an earlier retirement. Reappeared counts
// all of them; Held counts the ones that have not drained their retired
// Slots yet and were therefore held out of the activation, which went ahead
// for everyone else. A held Query Group is reported again on every reconcile
// until it drains and is brought back, so the count follows it down to zero.
// MaxAgeSeconds is how long the oldest held retirement has waited.
type ActivationHoldFacts struct {
	Reappeared    int
	Held          int
	MaxAgeSeconds int64
	Samples       []string
	Truncated     bool
}

// MaxActivationHoldSamples bounds the Query Group identities an activation
// hold observation carries.
const MaxActivationHoldSamples = 12

const (
	MaxDrainingQGLogSamples          = 12
	MaxActivationFailureQGLogSamples = 8
)

// MaxRebalanceOwnedSamples bounds the per-worker owned counts one rebalance
// planning log line carries; a fleet larger than this still reports its
// counts and marks the list truncated.
const MaxRebalanceOwnedSamples = 64

// RebalanceOwnedSample is the desired-owner count of one ready worker at
// planning time, zero included.
type RebalanceOwnedSample struct {
	WorkerID string `json:"worker_id"`
	Owned    int    `json:"owned"`
}

// MaxRebalanceMoveSamples bounds the moves one rebalance round names. A
// round moves at most one hundredth of the population, nine on the
// reference deployment, so the bound is reached only on a very large
// fleet, and the truncation is then made visible.
const MaxRebalanceMoveSamples = 32

// RebalanceMoveSample is one Assignment the plan would move: the Query
// Group and the workers it would leave and join. Moves are listed so that
// a plan can be checked one Query Group at a time against the Assignments
// and the ready set, which the counts alone cannot support; the shadow
// still publishes nothing.
type RebalanceMoveSample struct {
	QueryGroup string `json:"query_group"`
	From       string `json:"from"`
	To         string `json:"to"`
}

// RebalanceFacts describes one rebalance planning round on the Control
// Leader. It is a shadow measurement: PlannedMoves says how many
// Assignments the round would move from the most to the least loaded ready
// worker, and nothing publishes those moves. Owned lists every ready
// worker, sorted by identity, so the distribution the plan reacted to can
// be read beside the count, and Moves names each Assignment the plan would
// move, in the planner's order, so the plan can be checked one Query Group
// at a time.
type RebalanceFacts struct {
	ReadyWorkers int                    `json:"ready_workers"`
	Assigned     int                    `json:"assigned"`
	Target       int                    `json:"target"`
	MostOwned    int                    `json:"most_owned"`
	LeastOwned   int                    `json:"least_owned"`
	Batch        int                    `json:"batch"`
	PlannedMoves int                    `json:"planned_moves"`
	Owned        []RebalanceOwnedSample `json:"owned,omitempty"`
	Truncated    bool                   `json:"truncated"`
	Moves        []RebalanceMoveSample  `json:"moves,omitempty"`
	// MovesTruncated says the moves were cut at MaxRebalanceMoveSamples;
	// PlannedMoves still counts them all.
	MovesTruncated bool `json:"moves_truncated"`
	// PublishedMoves is how many of the planned moves the round wrote as
	// Assignments, Conflicts how many the store refused because the record
	// had moved under the round. Paused says the round wrote none because
	// the ready set changed within the stabilisation window, PausedForSeconds
	// how much of the window was left.
	PublishedMoves int `json:"published_moves"`
	// PublishedFromSessionHolders is how many of those took a Query Group
	// from a holder holding it under a worker session (A2).
	PublishedFromSessionHolders int     `json:"published_from_session_holders"`
	Conflicts                   int     `json:"conflicts"`
	Paused                      bool    `json:"paused"`
	PausedForSeconds            float64 `json:"paused_for_seconds"`
	// Replaced is how many Query Groups the round moved off holders that are
	// alive and READY but no longer eligible (a rollout that changed the
	// capability digest), Deferred how many more it left where they were for
	// a later round because the round's handover batch was spent, and
	// Unplaceable how many no ready worker could take this round, each kept
	// as it was. The batch is shared: the count correction above plans within
	// what Replaced left of Batch.
	Replaced    int `json:"replaced"`
	Deferred    int `json:"replacements_deferred"`
	Unplaceable int `json:"unplaceable"`
	// Placed is how many Query Groups the round took off a holder not in its
	// ready set and placed elsewhere (a first placement is not one).
	// PlacedFromSessionHolders and ReplacedFromSessionHolders are the parts of
	// Placed and Replaced taken from a holder under a worker session.
	Placed                     int `json:"placed"`
	PlacedFromSessionHolders   int `json:"placed_from_session_holders"`
	ReplacedFromSessionHolders int `json:"replaced_from_session_holders"`
	// Unfit is how many placements fit no worker under the byte constraint's
	// projection and went to the rendezvous choice regardless.
	Unfit int `json:"placement_unfit"`
	// DeclinedEverywhere is the part of Unplaceable whose every eligible
	// worker declines it - an execution of it hung on each in turn, the
	// Query Group's own bug (design 02 section 6.5) - and the first few by
	// name, with how many workers declined each and the stage each hung in.
	DeclinedEverywhere       int                        `json:"declined_everywhere"`
	DeclinedEverywhereSample []DeclinedEverywhereSample `json:"declined_everywhere_sample,omitempty"`
	// CapabilityHeld is how many Query Groups no ready worker took because
	// each lacks a capability they need, apart from Unplaceable: a roll on
	// its way, not a Query Group nothing can run (016 B9 section 11, 3e);
	// the first few with the capabilities they wait for.
	CapabilityHeld       int                    `json:"capability_held"`
	CapabilityHeldSample []CapabilityHeldSample `json:"capability_held_sample,omitempty"`
	// Refused is the candidates the count correction looked at and did not
	// move, by reason (scheduler.RebalanceRefusedReasons): a round that
	// plans no move while the gap is past the stop spread says why here.
	// RefusedChanged says the reasons are not the ones the previous round
	// this process planned refused for - a refusal starting, ending or
	// changing its reason - and the round's line is written for it, so an
	// hour of refusals is two lines, not one a round and not none. A process
	// that leads again after losing the term compares with its last round
	// of the earlier term: the same reasons there write no line.
	Refused        map[string]int `json:"refused,omitempty"`
	RefusedChanged bool           `json:"refused_changed,omitempty"`
	// Bytes is the same round's byte-constraint planning (decision-020
	// section 5.7), which runs before the count correction above.
	Bytes *ByteConstraintFacts `json:"bytes,omitempty"`
	// ShardAware is the same round's split gate (decision-020 section
	// 4.7.7): how many ready workers, and which of them do not declare the
	// split contract. A split is published only while Unaware is empty.
	ShardAware *ShardAwareFacts `json:"shard_aware,omitempty"`
	// SegmentSkip is the same round's segment skip word (014 B3 stage 3).
	SegmentSkip *SegmentSkipFacts `json:"segment_skip,omitempty"`
}

// SegmentSkipFacts is one round's segment skip word: whether the values
// asked for it; the gate on the ready set, as the split's, said only when
// asked; Held, the word SEGMENT_SKIP_HELD when asked for and not set because
// a ready worker does not declare the contract; and the records the round
// restated: Set to this Leader's epoch, Withdrawn, and Failed - a conflict
// with another write or an error, restated by the next round. Changed says
// the gate is news - a word written or not, or the ask, the hold or the
// replicas not declaring the contract other than this Leader's previous
// round found them, a new Leader's first round always - and the round's line
// is written for it as for a move.
type SegmentSkipFacts struct {
	Asked     bool     `json:"asked"`
	Ready     int      `json:"ready,omitempty"`
	Unaware   []string `json:"unaware,omitempty"`
	Held      string   `json:"held,omitempty"`
	Set       int      `json:"set"`
	Withdrawn int      `json:"withdrawn"`
	Failed    int      `json:"failed"`
	Changed   bool     `json:"changed"`
}

// ShardAwareFacts is one round's split-contract census over the ready set.
// Unaware is a list rather than a count because the replica is what a
// rollout reader looks for, and 0 -> n -> 0 across a roll is the reading.
type ShardAwareFacts struct {
	Ready   int      `json:"ready"`
	Unaware []string `json:"unaware,omitempty"`
	// SplitsHeld is how many splits the round was asked for and did not
	// publish because Unaware is not empty; zero on a fleet asked for none.
	SplitsHeld int `json:"splits_held"`
}

// ByteConstraintFacts is one round's byte-constraint planning: retained
// bytes are a capacity constraint on placement, and a Worker whose Query
// Groups' per-Slot peaks sum past SharePercent of its pool gives its
// largest one to the Worker with the most headroom. What was not judged is
// said as such - PoolUnknown Workers registered no pool, Unread Query
// Groups have no reported peak - so a round that moved nothing can be told
// from a round that could judge nothing.
type ByteConstraintFacts struct {
	SharePercent   int              `json:"share_percent"`
	Judged         int              `json:"judged"`
	PoolUnknown    []string         `json:"pool_unknown,omitempty"`
	Unread         int              `json:"unread"`
	Unsettled      []string         `json:"unsettled,omitempty"`
	UnreadEstimate uint64           `json:"unread_estimate_bytes"`
	Overloaded     []string         `json:"overloaded,omitempty"`
	Unplaceable    []string         `json:"unplaceable,omitempty"`
	PlannedMoves   int              `json:"planned_moves"`
	PublishedMoves int              `json:"published_moves"`
	Conflicts      int              `json:"conflicts"`
	Paused         bool             `json:"paused"`
	Moves          []ByteMoveSample `json:"moves,omitempty"`
	// PublishedFromSessionHolders is the part of PublishedMoves taken from a
	// holder under a worker session; MostLoadedShare the largest judged
	// Worker's sum of peaks over its limit, above one overloaded.
	PublishedFromSessionHolders int     `json:"published_from_session_holders"`
	MostLoadedShare             float64 `json:"most_loaded_share"`
	// Judgement is what the round judged by: occupancy, each Worker's
	// concurrent occupancy, or peak_sum, the sum of its peaks - then
	// NotReporting names the ready Workers whose missing high-water made it
	// so. AllOver is every judged Worker over the line, moves made only where
	// they relieve; Held a new Leader's first hour, no byte move made.
	// OverShare is how many Query Groups no other Worker's share would hold.
	Judgement    string   `json:"judgement"`
	NotReporting []string `json:"not_reporting,omitempty"`
	AllOver      bool     `json:"all_over,omitempty"`
	Held         bool     `json:"held,omitempty"`
	OverShare    int      `json:"over_share,omitempty"`
	// CutUnread is how many pieces of a re-split were counted at the
	// estimate for want of their sources' readings, CutUnreadSample up to
	// five of them: a source that left the roster before a round named its
	// pieces.
	CutUnread       int      `json:"cut_unread,omitempty"`
	CutUnreadSample []string `json:"cut_unread_sample,omitempty"`
}

// ByteMoveSample is one byte-constraint move with the peak it was judged by.
type ByteMoveSample struct {
	QueryGroup string `json:"query_group"`
	From       string `json:"from"`
	To         string `json:"to"`
	Bytes      uint64 `json:"bytes"`
}

// ControlReadFacts is what one control round spent reading the records it
// places Query Groups from.
//
// Round trips are counted where the calls are issued, not inferred from a
// Redis client's own counters. A client-side total cannot say which round
// trips belonged to which round, nor separate the assignment reads from every
// other thing the same client does; and the number this is here to answer --
// "did the round stop spending one round trip per Query Group" -- is exactly
// a per-round, per-purpose number.
//
// Keys beside RoundTrips is what makes the reading falsifiable: keys rising
// while round trips stay flat is the batch working, and both rising together
// is a batch that is not batching. Either can be read off one sample, with no
// memory of a previous round.
type ControlReadFacts struct {
	// QueryGroups is the round's population, the number the assignment read
	// would have cost a round trip each before.
	QueryGroups int `json:"query_groups"`
	// AssignmentKeys and AssignmentRoundTrips are the records read to decide
	// placement; RegistryKeys and RegistryRoundTrips the worker
	// registrations behind the ready set.
	AssignmentKeys         int     `json:"assignment_keys"`
	AssignmentRoundTrips   int     `json:"assignment_round_trips"`
	AssignmentMilliseconds float64 `json:"assignment_milliseconds"`
	RegistryKeys           int     `json:"registry_keys"`
	RegistryRoundTrips     int     `json:"registry_round_trips"`
	RegistryMilliseconds   float64 `json:"registry_milliseconds"`
	// RecordReads is the Assignment records the Leader read since its last
	// round line, by why (RecordReadReasons): it keeps a copy of them for its
	// term and reads one only when the copy cannot be trusted to say.
	RecordReads map[string]int `json:"record_reads,omitempty"`
	// RecordMismatches is the fields a backstop read found its copy wrong
	// on (RecordFields), counted once a record each field; RecordMismatchSample
	// the first few of them outside the three a Worker writes, each a write
	// the copy missed.
	RecordMismatches     map[string]int   `json:"record_mismatches,omitempty"`
	RecordMismatchSample []RecordMismatch `json:"record_mismatch_sample,omitempty"`
	// RecordConflicts is the round's records whose publication was refused
	// because they had changed since read; each was read again and settled
	// once more. RecordConflictsAgain is the part refused again, left for the
	// next round.
	RecordConflicts      int `json:"record_conflicts,omitempty"`
	RecordConflictsAgain int `json:"record_conflicts_again,omitempty"`
}

// RecordMismatch is one field of one record a backstop read found the
// Leader's copy wrong on, with both values.
type RecordMismatch struct {
	QueryGroup string `json:"query_group"`
	Field      string `json:"field"`
	Cached     string `json:"cached"`
	Stored     string `json:"stored"`
}

// MaxRecordMismatchSamples bounds the mismatches a round line names.
const MaxRecordMismatchSamples = 8

// RecordReadReasons are why the Control Leader read an Assignment record:
// the term began, the Query Group entered the population, the record is the
// round's share of the backstop, a publication over it was refused as
// changed or its outcome is not known, or another process's activation
// rewrote its timeline revision - or a delta that could not say which it
// rewrote had every record the copy holds read again.
var RecordReadReasons = []string{"term_start", "entered", "backstop", "conflict", "unknown_outcome", "foreign_cutover"}

// RecordFields are the fields of an Assignment record the Leader's copy is
// compared on, and presence: whether there is a record at all. content_scope,
// pending_content_scope and effective_at_ms are the ones a Worker writes
// (promoting its pending content), and the copy is expected to fall behind
// on them until a backstop read; any other is a write the copy missed.
var RecordFields = []string{"presence", "record_revision", "desired_worker_id", "placement_reason", "timeline_record_revision",
	"content_scope", "pending_content_scope", "effective_at_ms"}

// RecordFieldWorkerWritten says a Worker writes the field.
func RecordFieldWorkerWritten(field string) bool {
	return field == "content_scope" || field == "pending_content_scope" || field == "effective_at_ms"
}

// closedCounts is counts keeping only the positive ones of a name in names,
// nil when none is left.
func closedCounts(counts map[string]int, names []string) map[string]int {
	var kept map[string]int
	for name, count := range counts {
		if count <= 0 || !slices.Contains(names, name) {
			continue
		}
		if kept == nil {
			kept = make(map[string]int, len(counts))
		}
		kept[name] = count
	}
	return kept
}

func normalizeControlReadFacts(facts *ControlReadFacts) *ControlReadFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	normalized.RecordReads = closedCounts(facts.RecordReads, RecordReadReasons)
	normalized.RecordMismatches = closedCounts(facts.RecordMismatches, RecordFields)
	if len(normalized.RecordMismatchSample) > MaxRecordMismatchSamples {
		normalized.RecordMismatchSample = normalized.RecordMismatchSample[:MaxRecordMismatchSamples]
	}
	for _, count := range []*int{
		&normalized.QueryGroups, &normalized.AssignmentKeys, &normalized.AssignmentRoundTrips,
		&normalized.RegistryKeys, &normalized.RegistryRoundTrips, &normalized.RecordConflicts, &normalized.RecordConflictsAgain,
	} {
		if *count < 0 {
			*count = 0
		}
	}
	// The ones refused again are a part of the ones refused.
	normalized.RecordConflictsAgain = min(normalized.RecordConflictsAgain, normalized.RecordConflicts)
	for _, elapsed := range []*float64{&normalized.AssignmentMilliseconds, &normalized.RegistryMilliseconds} {
		if *elapsed < 0 || math.IsNaN(*elapsed) || math.IsInf(*elapsed, 0) {
			*elapsed = 0
		}
	}
	return &normalized
}

func normalizeRebalanceFacts(facts *RebalanceFacts) *RebalanceFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	for _, count := range []*int{
		&normalized.ReadyWorkers, &normalized.Assigned, &normalized.Target, &normalized.MostOwned,
		&normalized.LeastOwned, &normalized.Batch, &normalized.PlannedMoves, &normalized.PublishedMoves,
		&normalized.PublishedFromSessionHolders, &normalized.Conflicts,
	} {
		if *count < 0 {
			*count = 0
		}
	}
	normalized.Owned = append([]RebalanceOwnedSample(nil), facts.Owned...)
	if len(normalized.Owned) > MaxRebalanceOwnedSamples {
		normalized.Owned = normalized.Owned[:MaxRebalanceOwnedSamples]
		normalized.Truncated = true
	}
	for index := range normalized.Owned {
		if normalized.Owned[index].Owned < 0 {
			normalized.Owned[index].Owned = 0
		}
	}
	normalized.Moves = append([]RebalanceMoveSample(nil), facts.Moves...)
	if len(normalized.Moves) > MaxRebalanceMoveSamples {
		normalized.Moves = normalized.Moves[:MaxRebalanceMoveSamples]
		normalized.MovesTruncated = true
	}
	if gate := facts.ShardAware; gate != nil {
		// Copied rather than shared: the round keeps its own list and the
		// observation is read after the round moves on. Bounded by the ready
		// set, which is the fleet, and truncated at the same sample bound the
		// owned counts use so one enormous fleet cannot make one enormous
		// line.
		bounded := *gate
		bounded.Unaware = append([]string(nil), gate.Unaware...)
		if len(bounded.Unaware) > MaxRebalanceOwnedSamples {
			bounded.Unaware = bounded.Unaware[:MaxRebalanceOwnedSamples]
		}
		if bounded.Ready < 0 {
			bounded.Ready = 0
		}
		if bounded.SplitsHeld < 0 {
			bounded.SplitsHeld = 0
		}
		normalized.ShardAware = &bounded
	}
	if skip := facts.SegmentSkip; skip != nil {
		// The same copy and bound as the split gate's.
		bounded := *skip
		bounded.Unaware = append([]string(nil), skip.Unaware...)
		if len(bounded.Unaware) > MaxRebalanceOwnedSamples {
			bounded.Unaware = bounded.Unaware[:MaxRebalanceOwnedSamples]
		}
		bounded.Ready, bounded.Set, bounded.Withdrawn, bounded.Failed = max(bounded.Ready, 0), max(bounded.Set, 0),
			max(bounded.Withdrawn, 0), max(bounded.Failed, 0)
		normalized.SegmentSkip = &bounded
	}
	return &normalized
}

// AssignmentIndexFacts describes one Assignment index round: written by
// the Control Leader (Round, ControlEpoch, Workers, Rewritten, Missing) or
// read by a worker (Round, Result, StaleRounds, SetRead, Candidates,
// Assigned and the confirmation counts). The index only names candidates,
// so the read side also reports what the records said about every change
// it took from the index: Opened, a candidate the record confirmed;
// Rejected, a candidate the record refused; Released, a held Query Group
// the record confirmed gone; Retained, a held Query Group the index dropped
// but the record still assigns here. Reads is the number of records read
// to decide, the count the index exists to shrink; FullRead marks a round
// that read every record because no usable index was there.
// AssignmentSweepFacts is what one Assignment sweep found and did: records
// scanned, those naming Query Groups the leader no longer runs, and of those
// the ones reclaimed, the ones left because a lease on them is still live,
// and the ones left because they moved under the sweep.
type AssignmentSweepFacts struct {
	Scanned     int `json:"scanned"`
	Retired     int `json:"retired"`
	Reclaimed   int `json:"reclaimed"`
	HeldByLease int `json:"held_by_lease"`
	Changed     int `json:"changed"`
	// Trigger is why the round swept (AssignmentSweepTriggers); ScanPages
	// the SCAN calls it made, none for a recheck of held records by name.
	Trigger   string `json:"trigger,omitempty"`
	ScanPages int    `json:"scan_pages"`
}

// The reasons a control leader's round sweeps the Assignment records, as
// alarmd_ownership_assignment_sweeps_total labels them: term, the first
// round of its term (a full sweep); retired, a Query Group of the last
// round's set gone from this one (a full sweep); owed, a sweep the last one
// left owed - a full sweep after a failed one, a recheck by name of the
// records a live lease held.
const (
	AssignmentSweepTriggerTerm    = "term"
	AssignmentSweepTriggerRetired = "retired"
	AssignmentSweepTriggerOwed    = "owed"
)

// AssignmentSweepTriggers is every trigger, each a label at startup.
var AssignmentSweepTriggers = []string{AssignmentSweepTriggerTerm, AssignmentSweepTriggerRetired, AssignmentSweepTriggerOwed}

// MaxAssignmentAppliedSamples bounds the Query Groups an assignment_applied
// line names in each list; the counts carry the rest.
const MaxAssignmentAppliedSamples = 8

// AssignmentAppliedFacts is one assignment change a Worker applied: the
// Query Groups it released, the ones it took over and the ones it could not,
// each counted, and the first MaxAssignmentAppliedSamples of each by name.
// Truncated says some list was longer than its sample.
type AssignmentAppliedFacts struct {
	Lost           int      `json:"lost"`
	Acquired       int      `json:"acquired"`
	Failed         int      `json:"failed"`
	LostSample     []string `json:"lost_sample,omitempty"`
	AcquiredSample []string `json:"acquired_sample,omitempty"`
	FailedSample   []string `json:"failed_sample,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
}

// Note adds one Query Group to the list its outcome names.
func (facts *AssignmentAppliedFacts) Note(queryGroup string, lost, failed bool) {
	count, sample := &facts.Acquired, &facts.AcquiredSample
	switch {
	case failed:
		count, sample = &facts.Failed, &facts.FailedSample
	case lost:
		count, sample = &facts.Lost, &facts.LostSample
	}
	*count++
	if len(*sample) < MaxAssignmentAppliedSamples {
		*sample = append(*sample, queryGroup)
	} else {
		facts.Truncated = true
	}
}

// Changed says the change moved anything at all.
func (facts AssignmentAppliedFacts) Changed() bool {
	return facts.Lost+facts.Acquired+facts.Failed > 0
}

// ViewStreamFacts describe one event of the view stream: a publication
// (Event "published": Revision, Affected, and the four numbers of the
// version it closed when Closed is set), or a session event (Event
// "opened", "refused", "closed": WorkerID, Incarnation, Reason).
type ViewStreamFacts struct {
	Event        string `json:"event"`
	WorkerID     string `json:"worker_id,omitempty"`
	Incarnation  string `json:"incarnation,omitempty"`
	ControlEpoch uint64 `json:"control_epoch"`
	Revision     uint64 `json:"revision,omitempty"`
	Reason       string `json:"reason,omitempty"`
	// Endpoint is the Leader address a Worker dialled, on the events about
	// reaching it; never in Reason, which is a word.
	Endpoint string `json:"endpoint,omitempty"`
	Affected int    `json:"affected,omitempty"`
	// Closed is the revision whose ledger this publication closed, with
	// its four numbers as they stood; zero when none was closed.
	Closed    uint64 `json:"closed,omitempty"`
	Expected  int    `json:"expected,omitempty"`
	Sent      int    `json:"sent,omitempty"`
	Acked     int    `json:"acked,omitempty"`
	Installed int    `json:"installed,omitempty"`
	Switched  int    `json:"switched,omitempty"`
	// ObjectsMissing is, on a Worker's install, how many objects of the
	// installed view its catalog could not serve.
	ObjectsMissing int `json:"objects_missing,omitempty"`
}

type AssignmentIndexFacts struct {
	Round        uint64 `json:"round"`
	ControlEpoch uint64 `json:"control_epoch,omitempty"`
	Workers      int    `json:"workers,omitempty"`
	Rewritten    int    `json:"rewritten,omitempty"`
	Missing      int    `json:"missing,omitempty"`
	Result       string `json:"result,omitempty"`
	StaleRounds  int    `json:"stale_rounds"`
	SetRead      bool   `json:"set_read,omitempty"`
	Candidates   int    `json:"candidates"`
	Assigned     int    `json:"assigned"`
	Opened       int    `json:"opened"`
	Rejected     int    `json:"rejected"`
	Released     int    `json:"released"`
	Retained     int    `json:"retained"`
	Reads        int    `json:"reads"`
	FullRead     bool   `json:"full_read,omitempty"`
}

// Closed vocabulary of the index read result; anything else normalizes to
// the value that says "do not trust this read".
const (
	AssignmentIndexFresh   = "fresh"
	AssignmentIndexStale   = "stale"
	AssignmentIndexMissing = "missing"
	AssignmentIndexInvalid = "invalid"
)

// Confirmation outcomes of the index read side, the labels of
// assignment_index_confirm_total.
const (
	AssignmentIndexOpened   = "opened"
	AssignmentIndexRejected = "rejected"
	AssignmentIndexReleased = "released"
	AssignmentIndexRetained = "retained"
)

func normalizeAssignmentIndexFacts(facts *AssignmentIndexFacts) *AssignmentIndexFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	for _, count := range []*int{
		&normalized.Workers, &normalized.Rewritten, &normalized.Missing, &normalized.StaleRounds,
		&normalized.Candidates, &normalized.Assigned, &normalized.Opened, &normalized.Rejected,
		&normalized.Released, &normalized.Retained, &normalized.Reads,
	} {
		if *count < 0 {
			*count = 0
		}
	}
	switch normalized.Result {
	case "", AssignmentIndexFresh, AssignmentIndexStale, AssignmentIndexMissing, AssignmentIndexInvalid:
	default:
		normalized.Result = AssignmentIndexInvalid
	}
	return &normalized
}

// CursorAdvanceFacts describes one attempt to move a Progress cursor that
// points into a pruned part of the timeline to the earliest retained Slot:
// where it stood, where it was moved to, and what the store said.
type CursorAdvanceFacts struct {
	From   int64  `json:"from"`
	To     int64  `json:"to"`
	Status string `json:"status"`
	// Refusal names the fact the store checked and found against a skip it
	// reports as a conflict, so a conflict that keeps happening says which
	// of its premises fails instead of that one of them does. Empty for
	// every other status.
	Refusal string `json:"refusal,omitempty"`
	// InFlightSlot is the evaluation time of the Slot the store found in
	// flight and an applied skip discarded with the pruned span; a conflict
	// from the compare-and-set names it too. Zero when there was none.
	InFlightSlot int64 `json:"in_flight_slot,omitempty"`
	// Reason is the word the skip is recorded under in the Progress: why the
	// Slots between From and To went unevaluated (SCHEDULE_PRUNED,
	// PLAN_NOT_ACTIVE, SCHEDULE_REPAIRED, SCHEDULE_REOPENED). Every skip used to be read as a
	// pruned one, so a span lost to a timeline that would not decode was
	// filed under retention, and one where the Plan was simply not active
	// was filed as a loss at all.
	Reason string `json:"reason,omitempty"`
	// RepairedAtUnixMilli is when the Control Leader rewrote the timeline
	// the skip lands in, for a SCHEDULE_REPAIRED or SCHEDULE_REOPENED skip;
	// zero otherwise.
	RepairedAtUnixMilli int64 `json:"repaired_at_unix_ms,omitempty"`
	// MissedRounds is how many missed rounds an applied skip took with the
	// span: none of them is asked for again.
	MissedRounds uint64 `json:"missed_rounds,omitempty"`
}

// Closed vocabulary of cursor advance outcomes.
const (
	CursorAdvanceApplied    = "applied"
	CursorAdvanceConflict   = "conflict"
	CursorAdvanceStaleOwner = "stale_owner"
	CursorAdvanceRetryable  = "retryable"
	CursorAdvanceFailed     = "failed"
)

// Closed vocabulary of the fact that refused a cursor advance, carried only
// by a conflict. A value outside it is reported as OTHER rather than
// dropped, so a refusal the store learns to name later is still counted.
const (
	CursorRefusalProgressMissing = "PROGRESS_MISSING"
	CursorRefusalRangeInFlight   = "RANGE_IN_FLIGHT"
	CursorRefusalCursorMoved     = "CURSOR_MOVED"
	CursorRefusalCASConflict     = "CAS_CONFLICT"
	CursorRefusalOther           = "OTHER"
)

// CursorRefusals lists the refusals a conflict can carry, OTHER included.
var CursorRefusals = []string{CursorRefusalProgressMissing, CursorRefusalRangeInFlight, CursorRefusalCursorMoved,
	CursorRefusalCASConflict, CursorRefusalOther}

// CursorAdvanceStatuses lists the outcomes a cursor advance reports.
var CursorAdvanceStatuses = []string{CursorAdvanceApplied, CursorAdvanceConflict, CursorAdvanceStaleOwner, CursorAdvanceRetryable, CursorAdvanceFailed}

// In-flight markers of a draining sample: what the Progress record carries
// besides its cursor, because a skip refuses to move a cursor past it.
const (
	DrainingInFlightSlot  = "slot"
	DrainingInFlightRange = "range"
)

func normalizeCursorAdvanceFacts(facts *CursorAdvanceFacts) *CursorAdvanceFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if normalized.From < 0 {
		normalized.From = 0
	}
	if normalized.To < 0 {
		normalized.To = 0
	}
	switch normalized.Status {
	case CursorAdvanceApplied, CursorAdvanceConflict, CursorAdvanceStaleOwner, CursorAdvanceRetryable, CursorAdvanceFailed:
	default:
		normalized.Status = CursorAdvanceFailed
	}
	if normalized.InFlightSlot < 0 {
		normalized.InFlightSlot = 0
	}
	if normalized.Status != CursorAdvanceConflict {
		normalized.Refusal = ""
		return &normalized
	}
	switch normalized.Refusal {
	case CursorRefusalProgressMissing, CursorRefusalRangeInFlight, CursorRefusalCursorMoved, CursorRefusalCASConflict:
	default:
		normalized.Refusal = CursorRefusalOther
	}
	return &normalized
}

// DrainingQGSampleRetired marks a sample whose Query Group left the active set
// because it is past the draining termination window without draining.
// Undrained samples carry no marker so their log shape is unchanged.
const DrainingQGSampleRetired = "RETIRED"

type DrainingQGSample struct {
	QueryGroupKey   string `json:"query_group_key"`
	RetiredBoundary int64  `json:"retired_boundary"`
	NextSlot        int64  `json:"next_slot"`
	ProgressStatus  string `json:"progress_status"`
	Disposition     string `json:"disposition,omitempty"`
	// EarliestRetainedSlot is the first Slot the Query Group's timeline still
	// holds, read from the timeline itself; CursorPruned says the Progress
	// cursor (NextSlot) lies before it, so no read can ever find the Slot the
	// cursor asks for and the Query Group cannot drain on its own. Both are
	// reported only when the timeline was read; a timeline that could not be
	// read makes no claim either way.
	EarliestRetainedSlot int64 `json:"earliest_retained_slot,omitempty"`
	CursorPruned         bool  `json:"cursor_pruned,omitempty"`
	// InFlight says whether the Progress record carries a Slot or a range
	// that was begun and not finished, which a pruned skip refuses to move
	// past when it lies in the retained span. Empty when it carries none.
	InFlight string `json:"in_flight,omitempty"`
}

// DrainingQGFacts carries bounded counts of one draining reconciliation.
// Retired counts undrained Query Groups past the termination window; they are
// no longer active and are not counted as Undrained.
type DrainingQGFacts struct {
	Total     int `json:"total"`
	Undrained int `json:"undrained"`
	Isolated  int `json:"isolated"`
	Retired   int `json:"retired"`
	// CursorPruned counts the draining Query Groups whose Progress cursor lies
	// before the earliest Slot their timeline still holds; see
	// DrainingQGSample.CursorPruned. Reported before anything acts on it.
	CursorPruned int                `json:"cursor_pruned"`
	Samples      []DrainingQGSample `json:"samples,omitempty"`
	Truncated    bool               `json:"truncated"`
}

// SourceRefreshFacts carries what one refresh round settled. Snapshot
// identity is diagnostic log context only; Prometheus consumes Status alone.
// Every round that returns names the publication it produced or found
// already published, and the fleet is brought to it by the same round.
type SourceRefreshFacts struct {
	Status           SourceRefreshStatus
	ObservationID    string
	SnapshotRevision string
	PublicationEpoch uint64
	// ActivationRebuilt marks a round that found no activation record at all
	// beside a publication that was already latest when the round began, and
	// established one from it, as a first activation does. That is what a
	// store that came back without its keys leaves behind, and it must not
	// read like the first activation of a fresh deployment, which finds no
	// record either and has no publication before it.
	ActivationRebuilt  bool
	CountsKnown        bool
	OldQueryGroups     int
	NewQueryGroups     int
	AddedQueryGroups   int
	RetiredQueryGroups int
	// CompiledStrategies and ReusedStrategies say how the round's Catalog was
	// built: how many strategies went through the compiler and how many were
	// taken from an earlier round's compilation of the same document. Their
	// sum is the strategies the round asked the compiler about; a round whose
	// source did not change reports all of them as reused.
	CompiledStrategies int
	ReusedStrategies   int
	// ReadMode and ReadReason say whether the round read the strategy
	// documents from the source or reused an earlier round's observation, and
	// why; StrategiesRead is how many documents it asked the source for. Only
	// the pairs in AllSourceReadOutcomes occur; both are empty for a producer
	// that does not report how it read.
	ReadMode       SourceReadMode
	ReadReason     SourceReadReason
	StrategiesRead int
	// Build says whether the round built its Catalog or reused the previous
	// round's (SourceRefreshBuilds); empty for a producer that does not say.
	Build SourceRefreshBuild
	// ChangeSignalPresent says the source offered a change signal this round;
	// ChangeSignalAgeSeconds is how long ago its publisher moved it, by the
	// reporting process's clock, and means nothing when not present.
	ChangeSignalPresent    bool
	ChangeSignalAgeSeconds int64
	// RetainedStaleRevisions is how many last-good Plans the round's Catalog
	// refused to retain because their persisted revision no longer derives
	// from their facts; non-zero only across a change of the revision
	// formula, when it is the whole population of retained Plans.
	RetainedStaleRevisions int
	// LastGoodIdentityChanged is how many last-good Plans the round's Catalog
	// refused to retain because the source now states another tenant,
	// business, space or global switch for the strategy; non-zero when a
	// writer's numbering started over and a number names another strategy.
	LastGoodIdentityChanged int
}

// SourceReadMode and SourceReadReason mirror the control plane's vocabulary
// for how a refresh round read its source. They are closed: the metric is
// labelled by them.
type (
	SourceReadMode   string
	SourceReadReason string
)

const (
	SourceReadFull    SourceReadMode = "full"
	SourceReadSkipped SourceReadMode = "skipped"

	SourceReadChanged   SourceReadReason = "changed"
	SourceReadPending   SourceReadReason = "pending"
	SourceReadPeriodic  SourceReadReason = "periodic"
	SourceReadMissing   SourceReadReason = "missing"
	SourceReadElected   SourceReadReason = "elected"
	SourceReadUnchanged SourceReadReason = "unchanged"
)

// SourceReadOutcome is one (mode, reason) pair a refresh round can report.
type SourceReadOutcome struct {
	Mode   SourceReadMode
	Reason SourceReadReason
}

// AllSourceReadOutcomes lists every pair a round can report: a full read has
// one of five reasons, a skipped round exactly one.
func AllSourceReadOutcomes() []SourceReadOutcome {
	return []SourceReadOutcome{
		{SourceReadFull, SourceReadChanged}, {SourceReadFull, SourceReadPending}, {SourceReadFull, SourceReadPeriodic},
		{SourceReadFull, SourceReadMissing}, {SourceReadFull, SourceReadElected},
		{SourceReadSkipped, SourceReadUnchanged},
	}
}

// ValidSourceReadOutcome reports whether the pair is one a round can report.
func ValidSourceReadOutcome(mode SourceReadMode, reason SourceReadReason) bool {
	for _, outcome := range AllSourceReadOutcomes() {
		if outcome.Mode == mode && outcome.Reason == reason {
			return true
		}
	}
	return false
}

// SourceRefreshBuild mirrors the control plane's word for whether a refresh
// round built its Catalog or stood on the previous round's. Closed: the
// metric is labelled by it.
type SourceRefreshBuild string

const (
	SourceRefreshRebuilt SourceRefreshBuild = "rebuilt"
	SourceRefreshReused  SourceRefreshBuild = "reused"
)

// SourceRefreshBuilds is every build word, one pre-created series each.
var SourceRefreshBuilds = []SourceRefreshBuild{SourceRefreshRebuilt, SourceRefreshReused}

// ControlSourceRole is what this process is to the control plane's source
// refresh. Only the leader refreshes; a follower reads what the leader
// published; unacquired means the process could not find out either way --
// the acquisition failed or has not happened. follower and unacquired are
// opposite situations for whoever is looking ("someone else is doing it"
// and "nobody may be doing it"), and they were one boolean until a
// deployment sat for hours with no way to tell which it was in.
type ControlSourceRole string

const (
	ControlSourceRoleLeader     ControlSourceRole = "leader"
	ControlSourceRoleFollower   ControlSourceRole = "follower"
	ControlSourceRoleUnacquired ControlSourceRole = "unacquired"
)

// ControlSourceRoles is the closed set, for a reader that pre-creates a
// series per role.
var ControlSourceRoles = []ControlSourceRole{ControlSourceRoleLeader, ControlSourceRoleFollower, ControlSourceRoleUnacquired}

// ControlSourceMode is the state of this process's control refresh right
// now, as opposed to a transition into it. healthy: the last round
// succeeded. degraded_last_good: the last round failed and the process runs
// on the last good catalog, of which there is one somewhere -- this process
// or one before it under the same store succeeded once. never_succeeded: the
// last round failed and no round is known to have ever succeeded under this
// store, which is the state a deployment is in from its first minute when
// the source is broken from the first minute, and the one a transition
// counter cannot show at all.
type ControlSourceMode string

const (
	ControlSourceModeHealthy          ControlSourceMode = "healthy"
	ControlSourceModeDegradedLastGood ControlSourceMode = "degraded_last_good"
	ControlSourceModeNeverSucceeded   ControlSourceMode = "never_succeeded"
)

// ControlSourceModes is the closed set.
var ControlSourceModes = []ControlSourceMode{
	ControlSourceModeHealthy, ControlSourceModeDegradedLastGood, ControlSourceModeNeverSucceeded,
}

// ControlSourceRoundFacts is one refresh round of the control plane's
// source, reported on every round whether it succeeded or failed. A failed
// round names its exit, which the metric counts under a closed set; the
// cause travels in the observation's Err. The transition observation that
// already exists reports the first failure of an episode and nothing after,
// so an episode that never ends is one increment and one line: this fact is
// what makes the rounds after it count.
type ControlSourceRoundFacts struct {
	// Outcome is succeeded or failed.
	Outcome string
	// Exit is none for a succeeded round and where the round stopped for a
	// failed one; a failed round with no exit reads as other.
	Exit string
}

const (
	ControlSourceRoundSucceeded = "succeeded"
	ControlSourceRoundFailed    = "failed"
	// ControlSourceExitNone and ControlSourceExitOther are the two exits this
	// package has to know: the one a succeeded round carries, and the one a
	// failed round that named none is given.
	ControlSourceExitNone  = "none"
	ControlSourceExitOther = "other"
)

// ActivationFailureFacts carries fixed classification, bounded counts and a
// bounded diagnostic sample. Query Group identity is logged only for
// reactivation/not_drained and never becomes a metric label.
type ActivationFailureFacts struct {
	Stage                                ActivationFailureStage
	Class                                ActivationFailureClass
	DrainingQueryGroups                  int
	CandidateQueryGroups                 int
	ReappearedQueryGroups                int
	ReappearedQueryGroupSamples          []string
	ReappearedQueryGroupSamplesTruncated bool
}

// AlgorithmProvenance carries bounded diagnostic coordinates for one
// evaluation or named input. It intentionally contains no series identity,
// dimensions or payload; those remain in the request and are never logged.
type AlgorithmProvenance struct {
	LevelID       uint32 `json:"level_id,omitempty"`
	RequirementID string `json:"requirement_id,omitempty"`
	QueryRef      string `json:"query_ref,omitempty"`
	QueryRevision string `json:"query_revision,omitempty"`
	SourceTime    int64  `json:"source_time,omitempty"`
	QueryStart    int64  `json:"query_start,omitempty"`
	QueryEnd      int64  `json:"query_end,omitempty"`
}

type AlgorithmEvaluationFact struct {
	SourceAlgorithmFamily AlgorithmFamily           `json:"source_algorithm_family"`
	DetectorKind          AlgorithmDetectorKind     `json:"detector_kind"`
	Result                AlgorithmEvaluationResult `json:"result"`
	ReasonCode            ReasonCode                `json:"reason_code"`
	// ReasonCarried says the unavailable result's reason is the Level's
	// stored guard's, copied from its UNKNOWN outcome, and not anything the
	// algorithm met this round: an algorithm that detected nothing because a
	// guard held its Level reads "unavailable QUERY_TIMEOUT" over a query
	// that answered whole.
	ReasonCarried bool                `json:"reason_carried,omitempty"`
	Provenance    AlgorithmProvenance `json:"provenance,omitempty"`
	// Count is how many evaluations the fact stands for, on a line merged
	// from routine ones (MergeRoutineEvaluation); zero is one.
	Count uint64 `json:"count,omitempty"`
}

// RecoveryGateCause is the state of the first other Level a RECOVERY record
// was decided beside. None of them holds the envelope: a RECOVERY speaks for
// its own Level only (trigger recoveryGateV2). The set is closed: it is a
// metric label.
type RecoveryGateCause string

const (
	// RecoveryGateLevelUnavailable: another Level's state could not be
	// established this round.
	RecoveryGateLevelUnavailable RecoveryGateCause = "level_unavailable"
	// RecoveryGateLevelRecovering: another Level read NORMAL with recovery
	// enabled, so a window inside its recovery span still triggers.
	RecoveryGateLevelRecovering RecoveryGateCause = "level_recovering"
	// RecoveryGateLevelWithoutRecovery: another Level read NORMAL with its
	// recovery disabled.
	RecoveryGateLevelWithoutRecovery RecoveryGateCause = "level_without_recovery"
)

// RecoveryGateFact counts, for one evaluation, the records the gate decided
// under one cause.
type RecoveryGateFact struct {
	Cause   RecoveryGateCause `json:"cause"`
	Records uint64            `json:"records"`
}

// RecoveryWithheldReason is why a Level outcome that met its recovery
// windows was not recovered. The set is closed, the contract's
// (contract.RecoveryWithheldReasons): it is a metric label.
type RecoveryWithheldReason string

// RecoveryWithheldZeroCount: the round's own value was a count of zero from
// a source whose zero is no observation.
const RecoveryWithheldZeroCount RecoveryWithheldReason = contract.RecoveryWithheldZeroCount

// RecoveryWithheldReasons lists every reason, for the metric that
// pre-creates them all.
var RecoveryWithheldReasons = []RecoveryWithheldReason{RecoveryWithheldZeroCount, RecoveryWithheldNoDataLastPointUnknown,
	RecoveryWithheldSourceUnknown}

// RecoveryWithheldNoDataLastPointUnknown: as zero_count, on a Level written to
// end on no data whose last real point is not known, so no data ends nothing.
const RecoveryWithheldNoDataLastPointUnknown RecoveryWithheldReason = contract.RecoveryWithheldNoDataLastPointUnknown

// RecoveryWithheldSourceUnknown: a Level written to end on no data was due to
// end and its source could not be shown alive, so it stays open.
const RecoveryWithheldSourceUnknown RecoveryWithheldReason = contract.RecoveryWithheldSourceUnknown

// The outcomes of the no-data end index (worker), closed: a metric label.
const (
	// NoDataEndSent counts series whose end went out: absent through the
	// recovery span on complete rounds, alert still open.
	NoDataEndSent = "sent"
	// NoDataEndNotOpen counts entries removed because the consumer's set no
	// longer holds their alert - closed by hand, by effective time, by the
	// absent or superseded-identity close - so nothing is sent for them.
	NoDataEndNotOpen = "not_open"
	// NoDataEndOverflow counts open alerts not indexed because the Plan's
	// index was full (MaxNoDataEndEntriesPerPlan): such an alert is not
	// ended on no data while its group is absent, and stays open.
	NoDataEndOverflow = "overflow"
	// NoDataEndUnavailable counts Plans whose index could not be read or
	// written this round: nothing is decided on it.
	NoDataEndUnavailable = "unavailable"
	// NoDataEndSendFailed counts series whose end the sink did not take; the
	// entry stays and the next complete round sends again.
	NoDataEndSendFailed = "send_failed"
	// NoDataEndUndecodable counts entries this build could not read; they
	// are left to the alert's own end.
	NoDataEndUndecodable = "undecodable"
	// NoDataEndUnjudged counts absent entries a complete round could not
	// decide on because the consumer's set could not be judged - not read yet
	// after a handover, or no Console to read it from; nothing is sent or
	// removed, and the next round with a judged set decides.
	NoDataEndUnjudged = "unjudged"
	// NoDataEndSourceUnknown counts absent entries whose end was due and was
	// held because the source could not be shown alive (sourceliveness): the
	// entry stays, nothing is sent, and the next round asks again.
	NoDataEndSourceUnknown = "source_unknown"
	// NoDataEndLevelNotOpen counts absent series whose due Levels are none of
	// them the Level the alert is at (contract.OpenLevelSet): the consumer
	// ends an alert only on its own Level, as Python does, so nothing is
	// sent and the entries are removed, as a sent end's are.
	NoDataEndLevelNotOpen = "level_not_open"
	// NoDataEndStaleClosed counts alerts their series' absence closed at
	// every level (016 B16): gone through the platform's tolerance on
	// complete rounds, the alert still open.
	NoDataEndStaleClosed = "stale_closed"
	// NoDataEndSourceFallback counts absent entries whose stale close went
	// ahead with their source still not shown alive, a day past their last
	// real point (strategy.AbsenceSourceFallback).
	NoDataEndSourceFallback = "source_fallback"
	// NoDataEndSeeded counts open episodes whose absent entries a round
	// seeded (016 B16 section 7): an alert open before the index kept it,
	// no series of it reporting, timed from the round that saw it so.
	NoDataEndSeeded = "seeded"
	// NoDataEndSeenSince counts due entries whose series' own State says it
	// reported since the entry's last point: the index had missed it, a
	// missed round judged late found it, or another piece read it. The entry
	// is set right, nothing ended.
	NoDataEndSeenSince = "seen_since"
	// NoDataEndStateUnread counts due entries held because their series'
	// State could not be read to ask.
	NoDataEndStateUnread = "state_unread"
	// NoDataEndAcrossPieces counts due stale entries a piece of a split
	// strategy holds because another piece may be reading a series of their
	// alert.
	NoDataEndAcrossPieces = "across_pieces"
	// NoDataEndRecordMissing counts absent entries of alerts judged open
	// that alarmd's record of its open episodes lacks: the record is short,
	// and the entries' rounds are tracked all the same.
	NoDataEndRecordMissing = "record_missing"
	// NoDataEndClosedUnrecorded counts, of the alerts absence closed, those
	// alarmd's record of its open episodes did not hold as they were closed:
	// it lacked them, or could not be read or was not whole. They were closed
	// on what was seen of their series, as every other.
	NoDataEndClosedUnrecorded = "closed_unrecorded"
	// NoDataEndRetimed counts stale entries timed anew after a round whose
	// word of their alert is missing: a seeded one, or one whose alert may be
	// of several series, for which no series' State answers.
	NoDataEndRetimed = "retimed"
)

// SourceLivenessHeldFact is one Plan's Levels whose no-data end is held
// because their source could not be shown alive, as one process holds them:
// how many, how many longer than their bound (sourceliveness.HeldBound), and
// the oldest one's source kind, table, first held time (Unix seconds), last
// verdict and bound. Levels zero says none is held any more.
type SourceLivenessHeldFact struct {
	Levels        int    `json:"levels"`
	PastBound     int    `json:"past_bound"`
	SourceKind    string `json:"source_kind,omitempty"`
	TableID       string `json:"table_id,omitempty"`
	FirstHeldUnix int64  `json:"first_held,omitempty"`
	LastResult    string `json:"last_result,omitempty"`
	LastReason    string `json:"last_reason,omitempty"`
	BoundSeconds  int64  `json:"bound_seconds,omitempty"`
}

// NewOpensFact is one strategy's clock hours past the report floor, as
// this process counted them; none says no hour is any more.
type NewOpensFact struct {
	Hours []NewOpensHourFact `json:"hours,omitempty"`
}

// NewOpensHourFact is one clock hour (Unix seconds of its start): the
// alerts opened in it here and the dimension with the most distinct values
// among them.
type NewOpensHourFact struct {
	StartUnix         int64  `json:"start"`
	Opened            int    `json:"opened"`
	Dimension         string `json:"dimension,omitempty"`
	Distinct          int    `json:"distinct,omitempty"`
	DistinctCapped    bool   `json:"distinct_capped,omitempty"`
	DimensionsDropped int    `json:"dimensions_dropped,omitempty"`
}

// NoDataEndOutcomes is the closed list.
var NoDataEndOutcomes = []string{NoDataEndSent, NoDataEndNotOpen, NoDataEndOverflow, NoDataEndUnavailable,
	NoDataEndSendFailed, NoDataEndUndecodable, NoDataEndUnjudged, NoDataEndSourceUnknown, NoDataEndLevelNotOpen,
	NoDataEndStaleClosed, NoDataEndSourceFallback, NoDataEndSeeded, NoDataEndSeenSince, NoDataEndStateUnread,
	NoDataEndAcrossPieces, NoDataEndRecordMissing, NoDataEndClosedUnrecorded, NoDataEndRetimed}

// RecoveryWithheldFact counts, for one evaluation, the Level outcomes whose
// recovery was withheld for one reason.
type RecoveryWithheldFact struct {
	Reason RecoveryWithheldReason `json:"reason"`
	Levels uint64                 `json:"levels"`
}

// MultiDetectHeldPosition is where the undecided round stood in a window it
// held: at its end (the window stepped over) or within it (the window counted
// as possibly anomalous).
type MultiDetectHeldPosition string

const (
	MultiDetectHeldWindowEnd    MultiDetectHeldPosition = "window_end"
	MultiDetectHeldWindowInside MultiDetectHeldPosition = "window_inside"
)

// MultiDetectHeldPositions is the closed list.
var MultiDetectHeldPositions = []MultiDetectHeldPosition{MultiDetectHeldWindowEnd, MultiDetectHeldWindowInside}

// MultiDetectUndecidedReason is why a round of an item detected over several
// inputs could not be decided (alarmd_multi_detect_undecided_total).
type MultiDetectUndecidedReason string

const (
	// MultiDetectUndecidedInputMissing: every input was read whole, and one
	// holds nothing of the series at the round.
	MultiDetectUndecidedInputMissing MultiDetectUndecidedReason = "input_missing"
	// MultiDetectUndecidedInputError: an input was not read - timed out,
	// unavailable, refused.
	MultiDetectUndecidedInputError MultiDetectUndecidedReason = "input_error"
	// MultiDetectUndecidedInputPartial: an input came back PARTIAL.
	MultiDetectUndecidedInputPartial MultiDetectUndecidedReason = "input_partial"
	// MultiDetectUndecidedInputStale and MultiDetectUndecidedKeyAmbiguous are
	// kept for inputs of different periods and for inputs whose series a key
	// does not name alone; neither occurs yet - every input reads at one
	// period, by exactly the common dimensions.
	MultiDetectUndecidedInputStale   MultiDetectUndecidedReason = "input_stale"
	MultiDetectUndecidedKeyAmbiguous MultiDetectUndecidedReason = "key_ambiguous"
)

// MultiDetectUndecidedReasons is the closed list.
var MultiDetectUndecidedReasons = []MultiDetectUndecidedReason{MultiDetectUndecidedInputMissing, MultiDetectUndecidedInputError,
	MultiDetectUndecidedInputPartial, MultiDetectUndecidedInputStale, MultiDetectUndecidedKeyAmbiguous}

// LevelOutcomeFact is one cell of an evaluation's Level outcomes: the
// outcome kind, the reason for an UNKNOWN or TERMINAL one, the reason a
// NORMAL one met its recovery windows and was held NORMAL
// (RecoveryWithheldReasons; empty for every other business outcome), and
// how many Level outcomes fell in it. LevelOutcomeKinds is the closed list of kinds; the reason is bounded
// by the observation reason catalog, and one outside it is reported as
// other so the cell count stays bounded.
type LevelOutcomeFact struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// Carried says the reason is a stored guard's, repeated on this round,
	// not anything this round's inputs said (execution.LevelOutcome's
	// ReasonCarried). Only an UNKNOWN outcome's reason can be.
	Carried bool   `json:"carried,omitempty"`
	Count   uint64 `json:"count"`
	// OmittedRecoveries is, of a RECOVERY cell's count, how many its record's
	// envelope left out because the alert is at another Level
	// (execution.LevelOutcome.EventOmitted): the Level recovered in the state
	// and its message did not go. Zero on every other outcome; at most Count.
	OmittedRecoveries uint64 `json:"omitted_recoveries,omitempty"`
}

// LevelOutcomeKinds is every Level outcome kind, in the execution's words.
var LevelOutcomeKinds = []string{"NORMAL", "ABNORMAL", "RECOVERY", "UNKNOWN", "TERMINAL"}

// LevelOutcomeReasonOther is the reason label for an UNKNOWN or TERMINAL
// outcome whose reason is not a coverage reason.
const LevelOutcomeReasonOther = "other"

// LevelOutcomeReasons is every reason an UNKNOWN or TERMINAL Level outcome
// is counted under by name: the coverage class of the observation catalog -
// the effective time, a warming or gapped window, a gap guard, a query that
// answered partially or not at all - and other for every reason outside it.
// The coverage class is the family a Level that was not judged carries; a
// deterministic or retryable reason on a TERMINAL outcome is a defect with
// its own line and is counted as other here rather than leaking every
// exact code into a label. The metric pre-creates the two outcomes over
// this list, which bounds it.
func LevelOutcomeReasons() []string {
	reasons := make([]string, 0, 1)
	for _, definition := range contract.ReasonCatalogV2() {
		if definition.Class == contract.ReasonClassCoverage && definition.Domains.Has(contract.ReasonDomainObservation) {
			reasons = append(reasons, definition.Code)
		}
	}
	sort.Strings(reasons)
	return append(reasons, LevelOutcomeReasonOther)
}

// LevelOutcomeReasonLabel is the metric label for a Level outcome's reason:
// the reason itself when it is a coverage reason, other otherwise. The log
// line keeps the exact reason; only the metric is bounded this way.
func LevelOutcomeReasonLabel(reason string) string {
	for _, known := range LevelOutcomeReasons() {
		if known == reason {
			return reason
		}
	}
	return LevelOutcomeReasonOther
}

// levelOutcomeWithheldReason says whether reason is one a NORMAL outcome
// carries: why its recovery was withheld.
func levelOutcomeWithheldReason(reason string) bool {
	for _, known := range RecoveryWithheldReasons {
		if string(known) == reason {
			return true
		}
	}
	return false
}

// LevelOutcomeLabels is a fact's reason and origin labels on
// level_outcome_total. UNKNOWN and TERMINAL carry their reason folded to
// the coverage list (LevelOutcomeReasonLabel), with the reason's origin. A
// NORMAL whose recovery was withheld carries the withheld reason, derived:
// the zero it was held on is alarmd's reading of the strategy's source
// (a count of zero is no observation), not something the round met. Every
// other business outcome carries none, physical.
func LevelOutcomeLabels(fact LevelOutcomeFact) (reason, origin string) {
	switch {
	case fact.Outcome == "UNKNOWN" || fact.Outcome == "TERMINAL":
		reason = LevelOutcomeReasonLabel(fact.Reason)
		return reason, ReasonOriginOf(ReasonCode(reason), fact.Outcome == "UNKNOWN" && fact.Carried)
	case fact.Outcome == "NORMAL" && levelOutcomeWithheldReason(fact.Reason):
		return fact.Reason, ReasonOriginDerived
	}
	return "", ReasonOriginPhysical
}

func normalizeLevelOutcomeFacts(observation Observation) []LevelOutcomeFact {
	if observation.Component != ComponentEvaluation || observation.Stage != StageEvaluationCompleted {
		return nil
	}
	facts := make([]LevelOutcomeFact, 0, len(observation.LevelOutcomes))
	for _, fact := range observation.LevelOutcomes {
		if fact.Count == 0 {
			continue
		}
		known := false
		for _, kind := range LevelOutcomeKinds {
			known = known || kind == fact.Outcome
		}
		if !known {
			continue
		}
		switch {
		case fact.Outcome == "UNKNOWN" || fact.Outcome == "TERMINAL":
			if fact.Reason == "" {
				fact.Reason = LevelOutcomeReasonOther
			}
		case fact.Outcome == "NORMAL" && levelOutcomeWithheldReason(fact.Reason):
		default:
			fact.Reason = ""
		}
		if fact.Outcome != "UNKNOWN" {
			fact.Carried = false
		}
		if fact.Outcome != "RECOVERY" {
			fact.OmittedRecoveries = 0
		}
		fact.OmittedRecoveries = min(fact.OmittedRecoveries, fact.Count)
		facts = append(facts, fact)
	}
	if len(facts) == 0 {
		return nil
	}
	return facts
}

// OpenAlertGateOutcome is what the recovery gate, the consumer's open alert
// set, did with a RECOVERY record. The set is closed: it is a metric label.
// Every RECOVERY record is counted here; a RecoveryGateCause describes the
// record beside it and may count the same record.
type OpenAlertGateOutcome string

const (
	// OpenAlertGatePassed: the consumer holds an open alert; the envelope went.
	OpenAlertGatePassed OpenAlertGateOutcome = "passed"
	// OpenAlertGatePassedOneTimeClose: the one close of a group the target
	// dropped, let through without the consumer's copy vouching for it; an
	// orphan at the consumer where it holds no such alert.
	OpenAlertGatePassedOneTimeClose OpenAlertGateOutcome = "passed_one_time_close"
	// OpenAlertGateHeldNoOpenAlert: the consumer holds no alert on the series;
	// nothing to resolve, no envelope.
	OpenAlertGateHeldNoOpenAlert OpenAlertGateOutcome = "held_no_open_alert"
	// OpenAlertGateHeldFingerprintUnknown: the series identity the consumer
	// keys alerts by could not be built; held and named rather than read as
	// absent.
	OpenAlertGateHeldFingerprintUnknown OpenAlertGateOutcome = "held_fingerprint_unknown"
	// OpenAlertGateHeldLevelNotOpen: every Level the record recovers is one
	// the series' open alert does not have open; an orphan at the consumer,
	// held.
	OpenAlertGateHeldLevelNotOpen OpenAlertGateOutcome = "held_level_not_open"
	// OpenAlertGateNotConfigured: the evaluation ran without a set; the
	// envelope went as before the gate existed. On a production worker this
	// counting is the wiring having come apart.
	OpenAlertGateNotConfigured OpenAlertGateOutcome = "not_configured"
	// OpenAlertGateProtocolNotGated: the Plan does not publish the alert
	// consumer's protocol; the set was not asked.
	OpenAlertGateProtocolNotGated OpenAlertGateOutcome = "protocol_not_gated"
)

// OpenAlertGateOutcomes lists every outcome, for the metric that pre-creates
// them all.
var OpenAlertGateOutcomes = []OpenAlertGateOutcome{
	OpenAlertGatePassed, OpenAlertGatePassedOneTimeClose, OpenAlertGateHeldNoOpenAlert, OpenAlertGateHeldFingerprintUnknown,
	OpenAlertGateNotConfigured, OpenAlertGateProtocolNotGated, OpenAlertGateHeldLevelNotOpen,
}

// OpenAlertGateFact counts, for one evaluation, the records the open alert
// gate decided under one outcome.
type OpenAlertGateFact struct {
	Outcome OpenAlertGateOutcome `json:"outcome"`
	Records uint64               `json:"records"`
}

type AlgorithmInputFact struct {
	SourceAlgorithmFamily AlgorithmFamily          `json:"source_algorithm_family"`
	DetectorKind          AlgorithmDetectorKind    `json:"detector_kind"`
	InputName             AlgorithmInputName       `json:"input_name"`
	DependencyPoint       AlgorithmDependencyPoint `json:"dependency_point"`
	Result                AlgorithmInputResult     `json:"result"`
	ReasonCode            ReasonCode               `json:"reason_code"`
	Provenance            AlgorithmProvenance      `json:"provenance,omitempty"`
	// Count is how many inputs the fact stands for, as on
	// AlgorithmEvaluationFact; zero is one.
	Count uint64 `json:"count,omitempty"`
}

type TraceFields struct {
	TraceID                 string
	ExecutionID             string
	MessageID               string
	QueryGroupKey           string
	SnapshotRevision        string
	QueryRevision           string
	ScheduleRevision        string
	ScheduleSegmentStart    int64
	DuePlanSetDigest        string
	OwnerID                 string
	OwnerEpoch              uint64
	SessionEpoch            uint64
	EvaluationTime          int64
	StrategyID              string
	BusinessID              string
	LevelID                 string
	TerminalScope           string
	TerminalFieldPath       string
	RecordID                string
	DimensionIdentityDigest string
	Topic                   string
	Partition               int32
	PartitionKnown          bool
	Offset                  int64
	OffsetKnown             bool
	SourceWindow            string
}

type Observation struct {
	// GapStatements, when set, says one Plan carried more than one gap marker
	// statement in a single Slot. A reading rather than a refusal: the Slot
	// went on, and this is what says the shape happened.
	// GapApplySite is which of the Slot's two gap applies refused, empty when
	// none did. Its own field rather than only inside the error text: which
	// write refused is what separates this Slot's other call from a writer in
	// another process, and that cannot be grouped or counted out of a sentence.
	GapApplySite string
	// StoreCall is the store call that did not answer, on a Slot's completion
	// line whose error carries one; nil otherwise.
	StoreCall     *StoreCallFacts
	GapStatements *GapStatementFacts
	GapExtensions []*GapExtensionFacts
	GapConflict   *GapExtensionFacts
	QueryCooldown *QueryCooldownFacts
	// OutputRejection is the sink's own account of refusing to write the
	// round's events -- the reason word and the converter's or client's
	// sentence, apart from the error chain that wraps them -- on a failed
	// event_acked observation. Nil when the write failed for any other
	// reason, or did not fail.
	OutputRejection *OutputRejectionFacts
	// OutputFailureKind is which kind of failure a failed event_acked
	// observation's write was, as the sink's error says by its type (one of
	// OutputFailureKinds; OutputFailureKindOf). Empty when the write did
	// not fail.
	OutputFailureKind string
	// OutputUnwritten is how many of a failed event_acked batch's events did
	// not go out: the ones the protocol has a message for, less those the
	// broker acknowledged. An event with no message went nowhere either way.
	OutputUnwritten int64
	// OutputSeriesHashPiece identifies writes eligible for local output handoff.
	OutputSeriesHashPiece bool
	// OutputWrite is the sink's own count of the batch on an event_acked
	// observation: messages handed to the client and events the protocol
	// had no message for. Nil when the sink did not count -- and left
	// absent rather than read as zero, because a success with zero messages
	// is a real state this field exists to name.
	OutputWrite *OutputWriteFacts
	// OutputWireFormat is the wire format the Plan's events are published
	// as, on the evaluation line of the Plan that decided them (empty when
	// the line is not a Plan's); OutputWireFormats how many events of an
	// event_acked batch went out as each.
	OutputWireFormat  string
	OutputWireFormats OutputWireFormatCounts
	// OutputEventKinds is OutputWireFormats split by event kind, on the same
	// event_acked observation.
	OutputEventKinds OutputEventKindCounts
	// NoDataEmission is what the write did with the no-data events in it, on
	// the write's own observation; nil when it carried none.
	NoDataEmission *NoDataEmissionFacts
	// NoDataManualClose is the output's manual-close check of a batch, on its
	// own observation.
	NoDataManualClose *NoDataManualCloseFacts
	// PlanSeriesMatched is how many PRIMARY series this Slot's query bound to
	// the Plan an evaluation line is about, on every evaluation line of that
	// Plan and on the completion-only line of a Plan bound to none. A Plan
	// bound to no series evaluates nothing, writes no state and advances no
	// guard: a gap guard on such a Plan sits at 0 of N for as long as the
	// Plan has no input, and read without this number that is a guard
	// warming. Nil when the line is not a Plan's.
	PlanSeriesMatched *int
	RunOutcome        string
	Attempted         bool
	ExecuteOutcome    string
	// SlotStep is, on the slot_completed line of an attempt that returned an
	// error, the step of Execute it failed in, as slot_not_committed_total
	// names it (query_failed, complete_failed, apply_failed, output_failed,
	// progress_commit_failed, query_free_failed); ProgressRefusal, for a
	// Progress commit the store did not apply, the fact that refused it
	// (CURSOR_MOVED, ...) or its status. The fleet reads where the row is
	// stuck by them when no code says.
	SlotStep               string
	ProgressRefusal        string
	ProgressCompletionKind string
	// ProgressCompletionCause says which of the several conditions that all
	// complete a Slot as UNAVAILABLE actually happened. The kind alone cannot
	// tell "the data has not landed yet", which clears itself, from "a Plan
	// could not be decided", which does not.
	ProgressCompletionCause string
	// ProgressCompletionReason is the reason belonging to that cause, one level
	// further down. LEVEL_OUTCOME_UNKNOWN is required by contract to carry a
	// reason of either the coverage class or the retryable class, and those need
	// opposite responses: coverage means the data does not reach this window,
	// retryable means it clears on its own. Without this the two are one
	// population -- on a running deployment, 61 of 62 objects sharing a label
	// that could not say whose problem they were.
	ProgressCompletionReason string
	// ProgressCompletionScope is where that cause was found: the Plan, and the
	// Level or the physical query. Nil when the completion carried no cause.
	ProgressCompletionScope *CompletionScopeFacts
	// EvaluationResult and EvaluationReason are the round's evaluation
	// outcome on the query_completed line, beside the physical query's own
	// Result and ReasonCode (evaluation_outcome.go). Empty elsewhere.
	EvaluationResult Result
	EvaluationReason ReasonCode
	// CarriedReason says the line's evaluation reason - EvaluationReason on
	// query_completed, ReasonCode on evaluation_completed - or its completion
	// reason - on slot_completed and progress_committed - is a stored guard's
	// rather than anything the round's inputs said, and where that guard
	// came from. Nil when it is not carried.
	CarriedReason *CarriedReasonFacts
	// SlotCompletionCause and SlotCompletionReason are the completion's
	// cause and its reason on the slot_completed line: the attribution the
	// Progress commit reported as ProgressCompletionCause and
	// ProgressCompletionReason. Separate fields so nothing that reads the
	// progress line's cause counts a Slot twice.
	SlotCompletionCause  string
	SlotCompletionReason string
	// ReadinessDeferral is what a Slot turned away as not ready waits for, on
	// its QUERY_NOT_READY query_completed and slot_completed lines.
	ReadinessDeferral *ReadinessDeferralFacts
	// MissedRoundsRead is what a round asked for of its missed rounds, on
	// StageMissedRoundsRead lines.
	MissedRoundsRead *MissedRoundsReadFacts
	// HistoryCoverage says how far short of the required window the series in
	// this run actually were. HISTORY_WARMING alone cannot tell a series two
	// rounds into its life, which converges by itself, from a series whose
	// lifetime is shorter than the window, which is short on every round for
	// ever and by design will never produce a recovery. Both report the same
	// reason on every round, so without the counts the two are one population.
	HistoryCoverage *HistoryCoverageFacts
	// HistoryCoverageRejected is set, and HistoryCoverage nil, when the
	// coverage facts this observation carried did not pass normalize: the
	// rule they broke and, for a rule about one window, its series. A
	// refused reading leaves this in its place rather than nothing, so the
	// row and the log say the server declined the reading instead of
	// looking like a run with every window complete.
	HistoryCoverageRejected *CoverageRejection
	// PrimaryInput is what the Slot's PRIMARY query answered with, on the
	// completion line: whether it answered whole, and whether it carried any
	// records. It is the fact that says whose a hole is. A series missing
	// from a round whose query answered whole and carried records was not in
	// the result -- the data's; one missing from a round whose query did not
	// answer was never asked for -- this side's. Nil when the completion
	// carried no primary fact (a Slot skipped without a query).
	PrimaryInput *PrimaryInputFacts
	// CrossPiece is, on a Slot's progress line, what its pieces 0 of split no-data Plans read judging their splits:
	// the groups listed absent somewhere and those read by name in every piece's memory (016 B9 section 6.2, item 8).
	CrossPiece        *CrossPieceFacts
	Dispatcher        *DispatcherFacts
	DispatchTurnaway  *DispatchTurnawayFacts
	PermitWait        *PermitWaitFacts
	ExpiredRange      *ExpiredRangeFacts
	Component         Component
	Stage             Stage
	Result            Result
	Operation         Operation
	ReasonCode        ReasonCode
	Duration          time.Duration
	Counts            Counts
	Trace             TraceFields
	Err               error
	CapacityBudget    CapacityBudget
	CapacityRejection *CapacityRejectionFacts
	SlotBudgetUsage   *SlotBudgetUsageFacts
	// SliceAttempt is a failed attempt's slices, flat on its line
	// (SliceAttemptFacts).
	SliceAttempt *SliceAttemptFacts
	SlotTiming   *SlotTimingFacts
	// FollowingSlot is the evaluation time of the Slot after this one, on a
	// slot_completed line whose execution carried it; zero otherwise. With
	// the trace's EvaluationTime it is the Query Group's own period.
	FollowingSlot int64
	// InPlaceWait is the Slot's in-place readiness wait, on its
	// slot_completed line; nil when it did not wait.
	InPlaceWait         *InPlaceWaitFacts
	SourceKind          SourceKind
	QueryPermit         *QueryPermitFacts
	NoDataSlot          *NoDataSlotFacts
	TargetResolution    *TargetResolutionFacts
	NoDataStall         *NoDataStallFacts
	NoDataAbsence       *NoDataAbsenceFacts
	GapProgress         *GapProgressFacts
	NoDataMemoryRefusal *NoDataMemoryRefusalFacts
	NoDataMemoryWrite   *NoDataMemoryWriteFacts
	NoDataMemoryRead    *NoDataMemoryReadFacts
	NoDataMemoryRenewal *NoDataMemoryRenewalFacts
	ExecutionEvidence   *ExecutionEvidenceFacts
	PoolOverRelease     *PoolOverReleaseFacts
	FrozenStateRenewal  *FrozenStateRenewalFacts
	SourceWithheld      *SourceWithheldFacts
	NoDataCensus        *NoDataCensusFacts
	SegmentContent      *SegmentContentFacts
	RuntimeConfig       *RuntimeConfigFacts
	QueryFailure        *QueryFailureFacts
	// QueryRequest is the request a degraded or failed query_completed
	// line's answer came from, for a line whose failure facts name none: a
	// partial or empty answer, which the provider gave without failing. It
	// is log-only and renders the same keys a failure's request does.
	QueryRequest *QueryRequestFacts
	QueryStatus  []QueryStatusFacts
	QueryCodec   []QueryCodecFacts
	// QueryTruncation is every physical query of the completion whose
	// answer may have been cut by the query service's terms cap.
	QueryTruncation []QueryTruncationFacts
	// QueryParts is every physical query of the completion read in parts.
	QueryParts []QueryPartsFacts
	// QueryRanges is every primary physical query of the completion with the
	// range it asked and accepts.
	QueryRanges []QueryRangeFacts
	// QueryPointsDropped is the points the completion's answers'
	// normalization let go, by reason; nil when none.
	QueryPointsDropped    *PointDrops
	QueryUnavailable      []QueryUnavailableFacts
	QueryTiming           *QueryTimingFacts
	SlotReadiness         *SlotReadinessFacts
	ShortPeriodCompletion *ShortPeriodCompletionFacts
	StateApplyChunk       *StateApplyChunkFacts
	StateWriteReuse       *StateWriteReuseFacts
	// SegmentShadow is a Slot's shadow of its Plans' stable segments.
	SegmentShadow *SegmentShadowFacts
	// WarmingPeak is the hour a state_warming_peak line reports.
	WarmingPeak          *WarmingPeakFacts
	StateAlreadyApplied  *StateAlreadyAppliedFacts
	StateVersionConflict *StateVersionConflictFacts
	ActiveQGSet          *ActiveQGSetFacts
	ScheduleCutover      *ScheduleCutoverFacts
	ReplayExpiry         *ReplayExpiryFacts
	// InputSliceValues is a listing of a Query Group's dimension values its
	// cold start asked the provider for.
	InputSliceValues *InputSliceValuesFacts
	ReplayTakeover   *ReplayTakeoverFacts
	SlotDiversion    *SlotDiversionFacts
	// StateSuperseded is what one skip site left unwritten because a later
	// Slot had written it, and is counted; SlotSuperseded is the attempt's
	// series total on its completion line, and is not.
	StateSuperseded *StateSupersededFacts
	SlotSuperseded  *SlotSupersededFacts
	// HeldBy is what the round before this one did with the Query Group. It
	// sits on the Observation rather than inside one cohort's fact bundle:
	// it first shipped inside ShortPeriodCompletionFacts, and every Query
	// Group on a sixty-second or longer period -- which is most of the ones
	// whose Slots are being skipped -- has no such bundle, so their
	// completion lines carried no cause at all.
	HeldBy *HeldByFacts
	// DivertDecision is the decision that let a timed-out round run as a
	// normal one; set only on such a round's completion.
	DivertDecision *DivertDecisionFacts
	// QueryBudget is the binding consumer's query budget, set only on the
	// completion of a round that ended degraded.
	QueryBudget *QueryBudgetFacts
	// SlotCompletionKind is the completion the Slot reached, beside the reason
	// the line reports.
	//
	// Separate fields, not required to agree, and they disagree in the case
	// this line is hardest to read: a Slot whose Level outcomes are UNKNOWN
	// completes COMPLETED_WITH_UNAVAILABLE and copies GAP_SKIPPED up from the
	// Level. On the reason alone that is the same line as a Slot given up on
	// before it ran, and the two want opposite investigations. Its own field
	// rather than ProgressCompletionKind, which target flow reads to fill
	// Completion on a line that already emits its own.
	SlotCompletionKind string
	RangeDistance      *RangeDistanceFacts
	// SlotSkipped is one Slot, or range, finalised as skipped.
	SlotSkipped *SlotSkippedFacts
	// PlanScope is whose the Slot is, on its slot_completed and
	// slot_skipped lines.
	PlanScope *PlanScopeFacts
	// RequestTargets is what a query that came back unavailable had asked
	// for, on its query_completed and slot_completed lines.
	RequestTargets     *RequestTargetsFacts
	RangeGate          *RangeGateFacts
	SlotWait           *SlotWaitFacts
	SeriesNotEvaluated *SeriesNotEvaluatedFacts
	// SlotExecuteSlow is where a slow Slot attempt's time went
	// (StageSlotExecuteSlow).
	SlotExecuteSlow *SlotExecuteSlowFacts
	// InputSliceLetGo is what a slice let go past its limit held, and what
	// the limit counted beside it (StageInputSliceLetGo).
	InputSliceLetGo *InputSliceLetGoFacts
	// ExecutionSlotWait is what a Slot's dispatch waited for an execution
	// slot (StageSlotStarted); nil for a Slot started without a dispatch.
	ExecutionSlotWait *ExecutionSlotWaitFacts
	// SegmentFallback is one Plan's fallback page (StageSegmentRenewalFallback).
	SegmentFallback *SegmentFallbackFacts
	// CrossPieceWatermark is one split's watermark as its piece 0 wrote it (StageRealtimeCrossPieceWatermark).
	CrossPieceWatermark *CrossPieceWatermarkFacts
	ObjectCatalog       *ObjectCatalogFacts
	ObjectRead          *ObjectReadFacts
	StateGenerationSkew *StateGenerationSkewFacts
	StateCarry          *StateCarryFacts
	StateCacheMismatch  *StateCacheMismatchFacts
	ActivationHold      *ActivationHoldFacts
	DrainingQG          *DrainingQGFacts
	Rebalance           *RebalanceFacts
	ControlReads        *ControlReadFacts
	AssignmentIndex     *AssignmentIndexFacts
	AssignmentSweep     *AssignmentSweepFacts
	AssignmentApplied   *AssignmentAppliedFacts
	// SlotDrain is one wait for in-flight Slots: a handover's, on
	// handover_drained, or a stop's, on the shutdown line.
	SlotDrain *SlotDrainFacts
	// Realtime is a realtime input holding's line (realtime_hold_waiting,
	// realtime_held, realtime_hold_refused, realtime_coverage_gap).
	Realtime *RealtimeHoldingFacts
	// RealtimeRoutes is a realtime_route_baseline line's publication (RealtimeRouteFacts).
	RealtimeRoutes *RealtimeRouteFacts
	// RealtimePieceSplit is a realtime_piece_split line's split (RealtimePieceSplitFacts).
	RealtimePieceSplit *RealtimePieceSplitFacts
	// LeaseHolder is the lease a refused takeover ran into, or why it is not
	// known, on the takeover_completed line that failed.
	LeaseHolder *LeaseHolderFacts
	// ExecutionHung is one execution past its deadline and grace declined,
	// or returning, on execution_hung.
	ExecutionHung *ExecutionHungFacts
	// AwaitingView says a round the executable view refused was refused only
	// because the view has not carried its Query Group yet while the Worker
	// already holds its lease: the record arrives by renewal and the view by
	// delta, at every Worker's start and on every move. A Query Group that
	// stays there is counted on the gate's not_in_view gauge.
	AwaitingView bool
	// RetryingAfterFailure says a Slot's attempt failed and its Runner backs
	// off and retries it: the line is retrying, with the failure's reason and
	// error, at WARN, not the Slot's end at ERROR.
	RetryingAfterFailure bool
	// ReadAtLimit says a Slot's round was read at its Query Group's read hold
	// limit while the group's data was measured landing past it: the round
	// was decided before all of its data was there, and nothing holds it
	// longer. Set only on slot_completed, and a successful line that carries
	// it is written, not counted as routine (readAtLimitRound).
	ReadAtLimit          bool
	ViewStream           *ViewStreamFacts
	CursorAdvance        *CursorAdvanceFacts
	SourceRefresh        *SourceRefreshFacts
	ActivationFailure    *ActivationFailureFacts
	AlgorithmEvaluations []AlgorithmEvaluationFact
	AlgorithmInputs      []AlgorithmInputFact
	RecoveryGates        []RecoveryGateFact
	RecoveryWithheld     []RecoveryWithheldFact
	// NoDataEnd is the outcome of a no_data_end line (NoDataEndOutcomes).
	NoDataEnd string `json:"no_data_end,omitempty"`
	// SourceLivenessHeld is a source_liveness line's held Levels.
	SourceLivenessHeld *SourceLivenessHeldFact `json:"source_liveness_held,omitempty"`
	// NewOpens is a new_opens line's count.
	NewOpens       *NewOpensFact `json:"new_opens,omitempty"`
	OpenAlertGates []OpenAlertGateFact
	// LevelOutcomes is what the evaluation concluded per Level outcome and
	// reason, on an evaluation_completed line: how many Level outcomes were
	// NORMAL, ABNORMAL, RECOVERY, and for UNKNOWN and TERMINAL by which
	// reason. The line's own reason is the Plan's fold - one word for the
	// worst Level - so a Level suppressed by its effective time or held by a
	// warming window had no name on the line unless it was that word.
	LevelOutcomes      []LevelOutcomeFact
	ControlSourceRound *ControlSourceRoundFacts
	normalized         bool
	stageReasonBucket  bool

	// DurationKnown distinguishes a measured zero from an absent timer. Older
	// producers with a positive Duration are also understood as measured.
	DurationKnown          bool
	EvaluationOwner        CostPlanIdentity
	EvaluationRecordsKnown bool
}

// Timed reports whether the observation carries a measured Duration: its
// producer set DurationKnown (a measured zero included), or, as
// DurationKnown's comment allows for older producers, its Duration is
// positive. One that is neither is a point event - a lease renewed, a view
// published, a no-data judgement - which took no time anyone measured, and
// its log line carries no duration_ms rather than a 0 that reads as zero
// milliseconds.
func (observation Observation) Timed() bool {
	return observation.DurationKnown || observation.Duration > 0
}

type Observer interface {
	Observe(context.Context, Observation)
}

type ObserverFunc func(context.Context, Observation)

func (f ObserverFunc) Observe(ctx context.Context, observation Observation) {
	if f != nil {
		f(ctx, observation)
	}
}

type NopObserver struct{}

func (NopObserver) Observe(context.Context, Observation) {}

type multiObserver []Observer

func Multi(observers ...Observer) Observer {
	result := make(multiObserver, 0, len(observers))
	for _, observer := range observers {
		if observer != nil {
			result = append(result, observer)
		}
	}
	if len(result) == 0 {
		return NopObserver{}
	}
	return result
}

// Observe gives every observer the observation on its own: a panic in one
// is counted under its name (observer_panic.go) and the rest still receive
// it.
func (m multiObserver) Observe(ctx context.Context, observation Observation) {
	observation = NormalizeObservation(observation)
	for _, observer := range m {
		name, target := ObserverUnnamed, observer
		if named, ok := observer.(namedObserver); ok {
			name, target = named.name, named.observer
		}
		observeIsolated(ctx, name, target, &observation)
	}
}

func NormalizeObservation(observation Observation) Observation {
	if observation.normalized {
		return observation
	}
	rawReason := observation.ReasonCode
	observation.Component, observation.Stage = NormalizeComponentStage(observation.Component, observation.Stage)
	observation.Result = NormalizeResult(observation.Result)
	observation.stageReasonBucket = rawReason == "" ||
		(rawReason == ReasonNone && !resultAllowsNone(observation.Result))
	observation.Operation = NormalizeOperation(observation.Operation)
	observation.SourceKind = NormalizeSourceKind(observation.SourceKind)
	if observation.Component == ComponentControlPlane && observation.SourceKind != "" && isSourceReasonClass(observation.ReasonCode) {
		observation.ReasonCode = rawReason
	} else {
		observation.ReasonCode = NormalizeReason(observation.ReasonCode, observation.Result)
	}
	observation.CapacityBudget = NormalizeCapacityBudget(observation.CapacityBudget)
	observation.CapacityRejection = normalizeCapacityRejection(observation)
	observation.QueryCooldown = normalizeQueryCooldownFacts(observation.QueryCooldown)
	observation.HistoryCoverage, observation.HistoryCoverageRejected = normalizeHistoryCoverageFacts(observation.HistoryCoverage)
	observation.PrimaryInput = normalizePrimaryInputFacts(observation.PrimaryInput)
	observation.QueryPermit = normalizeQueryPermitFacts(observation.QueryPermit)
	observation.NoDataSlot = normalizeNoDataSlotFacts(observation.NoDataSlot)
	observation.NoDataAbsence = normalizeNoDataAbsenceFacts(observation.NoDataAbsence)
	observation.SourceWithheld = normalizeSourceWithheldFacts(observation.SourceWithheld)
	observation.NoDataCensus = normalizeNoDataCensusFacts(observation.NoDataCensus)
	observation.SegmentContent = normalizeSegmentContentFacts(observation.SegmentContent)
	observation.QueryTiming = normalizeTimingFacts(observation)
	observation.ShortPeriodCompletion = normalizeShortPeriodCompletion(observation)
	observation.StateApplyChunk = normalizeStateApplyChunk(observation)
	observation.QueryFailure = normalizeQueryFailure(observation.Component, observation.Stage, observation.QueryFailure)
	observation = normalizeEvaluationOutcome(observation)
	observation.ReadinessDeferral = normalizeReadinessDeferral(observation)
	observation.MissedRoundsRead = normalizeMissedRoundsRead(observation)
	if observation.Component != ComponentAccess || observation.Stage != StageQueryCompleted ||
		(observation.QueryFailure != nil && observation.QueryFailure.Request != nil) {
		observation.QueryRequest = nil
	}
	observation.QueryRequest = normalizeQueryRequest(observation.QueryRequest)
	observation.QueryStatus = normalizeQueryStatus(observation.Component, observation.Stage, observation.QueryStatus)
	observation.QueryCodec = normalizeQueryCodec(observation.Component, observation.Stage, observation.QueryCodec)
	observation.QueryTruncation = normalizeQueryTruncation(observation.QueryTruncation)
	observation.QueryUnavailable = normalizeQueryUnavailable(observation.Component, observation.Stage, observation.QueryUnavailable)
	observation.SlotReadiness = normalizeSlotReadiness(observation.SlotReadiness)
	if observation.RuntimeConfig != nil {
		if observation.Component != ComponentRuntime || observation.Stage != StageConfigLoaded {
			observation.RuntimeConfig = nil
		} else {
			facts := *observation.RuntimeConfig
			observation.RuntimeConfig = &facts
		}
	}
	observation.ActiveQGSet = normalizeActiveQGSetFacts(observation.ActiveQGSet)
	observation.ScheduleCutover = normalizeScheduleCutoverFacts(observation.ScheduleCutover)
	observation.ObjectCatalog = normalizeObjectCatalogFacts(observation.ObjectCatalog)
	observation.ObjectRead = normalizeObjectReadFacts(observation.ObjectRead)
	observation.StateGenerationSkew = normalizeStateGenerationSkewFacts(observation.StateGenerationSkew)
	observation.StateCarry = normalizeStateCarryFacts(observation.StateCarry)
	observation.ActivationHold = normalizeActivationHoldFacts(observation.ActivationHold)
	observation.DrainingQG = normalizeDrainingQGFacts(observation.DrainingQG)
	observation.Rebalance = normalizeRebalanceFacts(observation.Rebalance)
	observation.ControlReads = normalizeControlReadFacts(observation.ControlReads)
	observation.RangeDistance = normalizeRangeDistanceFacts(observation.RangeDistance)
	observation.SlotSkipped = normalizeSlotSkippedFacts(observation.SlotSkipped)
	observation.PlanScope = normalizePlanScope(observation.PlanScope)
	observation.RequestTargets = normalizeRequestTargets(observation.RequestTargets)
	observation.RangeGate = normalizeRangeGateFacts(observation.RangeGate)
	observation.HeldBy = normalizeHeldByFacts(observation.HeldBy)
	if observation.ReplayExpiry != nil {
		normalizedExpiry := *observation.ReplayExpiry
		normalizedExpiry.HeldBy = normalizeHeldByFacts(normalizedExpiry.HeldBy)
		observation.ReplayExpiry = &normalizedExpiry
	}
	observation.AssignmentIndex = normalizeAssignmentIndexFacts(observation.AssignmentIndex)
	observation.CursorAdvance = normalizeCursorAdvanceFacts(observation.CursorAdvance)
	observation.SourceRefresh = normalizeSourceRefreshFacts(observation.Component, observation.Stage, observation.SourceRefresh)
	observation.ActivationFailure = normalizeActivationFailureFacts(
		observation.Component, observation.Stage, observation.ActivationFailure,
	)
	observation.AlgorithmEvaluations, observation.AlgorithmInputs = normalizeAlgorithmFacts(observation)
	observation.RecoveryGates = normalizeRecoveryGateFacts(observation)
	observation.RecoveryWithheld = normalizeRecoveryWithheldFacts(observation)
	if observation.Stage != StageNoDataEnd || !slices.Contains(NoDataEndOutcomes, observation.NoDataEnd) {
		observation.NoDataEnd = ""
	}
	if observation.Stage != StageSourceLiveness {
		observation.SourceLivenessHeld = nil
	}
	if observation.Stage != StageNewOpens {
		observation.NewOpens = nil
	}
	observation.LevelOutcomes = normalizeLevelOutcomeFacts(observation)
	observation.OpenAlertGates = normalizeOpenAlertGateFacts(observation)
	observation.ControlSourceRound = normalizeControlSourceRoundFacts(observation)
	observation.Counts = normalizeCounts(observation.Counts)
	observation.normalized = true
	return observation
}

func normalizeActivationFailureFacts(
	component Component,
	stage Stage,
	facts *ActivationFailureFacts,
) *ActivationFailureFacts {
	if facts == nil || component != ComponentControlPlane || stage != StageActivationFailed ||
		!validActivationFailureStage(facts.Stage) || !validActivationFailureClass(facts.Class) {
		return nil
	}
	normalized := *facts
	if normalized.Stage != ActivationFailureStageReactivation ||
		normalized.DrainingQueryGroups < 0 || normalized.CandidateQueryGroups < 0 ||
		normalized.ReappearedQueryGroups < 0 {
		normalized.DrainingQueryGroups = 0
		normalized.CandidateQueryGroups = 0
		normalized.ReappearedQueryGroups = 0
		normalized.ReappearedQueryGroupSamples = nil
		normalized.ReappearedQueryGroupSamplesTruncated = false
		return &normalized
	}
	if normalized.Class != ActivationFailureClassNotDrained {
		normalized.ReappearedQueryGroupSamples = nil
		normalized.ReappearedQueryGroupSamplesTruncated = false
		return &normalized
	}
	normalized.ReappearedQueryGroupSamples = append([]string(nil), facts.ReappearedQueryGroupSamples...)
	limit := normalized.ReappearedQueryGroups
	if limit > MaxActivationFailureQGLogSamples {
		limit = MaxActivationFailureQGLogSamples
	}
	if len(normalized.ReappearedQueryGroupSamples) > limit {
		normalized.ReappearedQueryGroupSamples = normalized.ReappearedQueryGroupSamples[:limit]
		normalized.ReappearedQueryGroupSamplesTruncated = true
	}
	return &normalized
}

var allActivationFailureStages = []ActivationFailureStage{
	ActivationFailureStageActivationLoad, ActivationFailureStageCandidateLoad,
	ActivationFailureStageCurrentRecovery, ActivationFailureStageReactivation,
	ActivationFailureStageCompile, ActivationFailureStageScheduleCutover,
	ActivationFailureStagePersist,
}

var allActivationFailureClasses = []ActivationFailureClass{
	ActivationFailureClassUnavailable, ActivationFailureClassCorrupt,
	ActivationFailureClassEpochCollision, ActivationFailureClassNotDrained,
	ActivationFailureClassProjectionConflict, ActivationFailureClassScheduleConflict,
	ActivationFailureClassCoverageConflict, ActivationFailureClassCASConflict,
	ActivationFailureClassDependencyIO, ActivationFailureClassOther,
}

func validActivationFailureStage(stage ActivationFailureStage) bool {
	return slices.Contains(allActivationFailureStages, stage)
}

func validActivationFailureClass(class ActivationFailureClass) bool {
	return slices.Contains(allActivationFailureClasses, class)
}

func AllActivationFailureStages() []ActivationFailureStage {
	return append([]ActivationFailureStage(nil), allActivationFailureStages...)
}

func AllActivationFailureClasses() []ActivationFailureClass {
	return append([]ActivationFailureClass(nil), allActivationFailureClasses...)
}

// ActivationFailureReason is the reason code an activation failure is
// reported under: stage/class, one word from two closed lists. It is the
// same word the fleet page groups CUTOVER_FAILING on, so the log line and
// the first screen name a failure identically.
//
// The activation_failed line used to carry contract_retryable here, which
// the normaliser folds to _other; the classification the line already had
// in its own fields was not on the field people grep. A running deployment
// logged two such lines a minute for half a day, each saying reason_code
// _other beside activation_failure_class schedule_conflict.
func ActivationFailureReason(stage ActivationFailureStage, class ActivationFailureClass) ReasonCode {
	return ReasonCode(string(stage) + "/" + string(class))
}

// activationFailureReasons is the closed product of the two lists, so the
// normaliser can keep every one verbatim and fold anything else.
var activationFailureReasons = func() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(allActivationFailureStages)*len(allActivationFailureClasses))
	for _, stage := range allActivationFailureStages {
		for _, class := range allActivationFailureClasses {
			reasons = append(reasons, ActivationFailureReason(stage, class))
		}
	}
	return reasons
}()

func normalizeSourceRefreshFacts(component Component, stage Stage, facts *SourceRefreshFacts) *SourceRefreshFacts {
	if facts == nil || component != ComponentControlPlane || stage != StageSnapshotRefreshed ||
		!validSourceRefreshStatus(facts.Status) {
		return nil
	}
	normalized := *facts
	if (normalized.SnapshotRevision == "") != (normalized.PublicationEpoch == 0) {
		normalized.SnapshotRevision = ""
		normalized.PublicationEpoch = 0
	}
	if !normalized.CountsKnown || normalized.OldQueryGroups < 0 || normalized.NewQueryGroups < 0 ||
		normalized.AddedQueryGroups < 0 || normalized.RetiredQueryGroups < 0 ||
		normalized.OldQueryGroups+normalized.AddedQueryGroups !=
			normalized.NewQueryGroups+normalized.RetiredQueryGroups {
		normalized.CountsKnown = false
		normalized.OldQueryGroups = 0
		normalized.NewQueryGroups = 0
		normalized.AddedQueryGroups = 0
		normalized.RetiredQueryGroups = 0
	}
	if (normalized.ReadMode != "" || normalized.ReadReason != "") &&
		!ValidSourceReadOutcome(normalized.ReadMode, normalized.ReadReason) {
		normalized.ReadMode = ""
		normalized.ReadReason = ""
	}
	if normalized.StrategiesRead < 0 {
		normalized.StrategiesRead = 0
	}
	if !normalized.ChangeSignalPresent {
		normalized.ChangeSignalAgeSeconds = 0
	}
	return &normalized
}

func validSourceRefreshStatus(status SourceRefreshStatus) bool {
	switch status {
	case SourceRefreshPublished, SourceRefreshUnchanged, SourceRefreshConflict:
		return true
	default:
		return false
	}
}

func AllSourceRefreshStatuses() []SourceRefreshStatus {
	return []SourceRefreshStatus{
		SourceRefreshPublished, SourceRefreshUnchanged, SourceRefreshConflict,
	}
}

// normalizeRecoveryGateFacts keeps the gate facts of a completed evaluation
// whose cause is in the closed set and that count something. The set is
// produced by this process, so a cause outside it is a defect, and it is
// dropped the way an unknown algorithm result is.
func normalizeRecoveryGateFacts(observation Observation) []RecoveryGateFact {
	if observation.Component != ComponentEvaluation || observation.Stage != StageEvaluationCompleted {
		return nil
	}
	facts := make([]RecoveryGateFact, 0, len(observation.RecoveryGates))
	for _, fact := range observation.RecoveryGates {
		if fact.Records == 0 {
			continue
		}
		switch fact.Cause {
		case RecoveryGateLevelUnavailable, RecoveryGateLevelRecovering, RecoveryGateLevelWithoutRecovery:
			facts = append(facts, fact)
		}
	}
	if len(facts) == 0 {
		return nil
	}
	return facts
}

// normalizeRecoveryWithheldFacts is normalizeRecoveryGateFacts for withheld
// recoveries: same stage, the contract's closed set, zero counts dropped.
func normalizeRecoveryWithheldFacts(observation Observation) []RecoveryWithheldFact {
	if observation.Component != ComponentEvaluation || observation.Stage != StageEvaluationCompleted {
		return nil
	}
	facts := make([]RecoveryWithheldFact, 0, len(observation.RecoveryWithheld))
	for _, fact := range observation.RecoveryWithheld {
		if fact.Levels > 0 && slices.Contains(RecoveryWithheldReasons, fact.Reason) {
			facts = append(facts, fact)
		}
	}
	if len(facts) == 0 {
		return nil
	}
	return facts
}

// normalizeControlSourceRoundFacts keeps a round fact only where a round is
// reported, and makes the exit agree with the outcome: a succeeded round has
// none, a failed round has what it named or other.
func normalizeControlSourceRoundFacts(observation Observation) *ControlSourceRoundFacts {
	facts := observation.ControlSourceRound
	if facts == nil || observation.Component != ComponentControlPlane || observation.Stage != StageSnapshotRefreshed {
		return nil
	}
	normalized := *facts
	switch normalized.Outcome {
	case ControlSourceRoundSucceeded:
		normalized.Exit = ControlSourceExitNone
	case ControlSourceRoundFailed:
		if normalized.Exit == "" || normalized.Exit == ControlSourceExitNone {
			normalized.Exit = ControlSourceExitOther
		}
	default:
		return nil
	}
	return &normalized
}

// normalizeOpenAlertGateFacts is normalizeRecoveryGateFacts for the second
// gate: same stage, same closed set, same treatment of a value outside it.
func normalizeOpenAlertGateFacts(observation Observation) []OpenAlertGateFact {
	if observation.Component != ComponentEvaluation || observation.Stage != StageEvaluationCompleted {
		return nil
	}
	facts := make([]OpenAlertGateFact, 0, len(observation.OpenAlertGates))
	for _, fact := range observation.OpenAlertGates {
		if fact.Records == 0 {
			continue
		}
		switch fact.Outcome {
		case OpenAlertGatePassed, OpenAlertGatePassedOneTimeClose, OpenAlertGateHeldNoOpenAlert, OpenAlertGateHeldFingerprintUnknown,
			OpenAlertGateNotConfigured, OpenAlertGateProtocolNotGated, OpenAlertGateHeldLevelNotOpen:
			facts = append(facts, fact)
		}
	}
	if len(facts) == 0 {
		return nil
	}
	return facts
}

func normalizeAlgorithmFacts(observation Observation) ([]AlgorithmEvaluationFact, []AlgorithmInputFact) {
	if observation.Component != ComponentEvaluation || observation.Stage != StageEvaluationCompleted {
		return nil, nil
	}
	evaluations := make([]AlgorithmEvaluationFact, 0, len(observation.AlgorithmEvaluations))
	for _, fact := range observation.AlgorithmEvaluations {
		if !validAlgorithmFamilyDetector(fact.SourceAlgorithmFamily, fact.DetectorKind) ||
			!validAlgorithmEvaluationResult(fact.Result) {
			continue
		}
		fact.ReasonCode = NormalizeReason(fact.ReasonCode, algorithmEvaluationObservationResult(fact.Result))
		evaluations = append(evaluations, fact)
	}
	inputs := make([]AlgorithmInputFact, 0, len(observation.AlgorithmInputs))
	for _, fact := range observation.AlgorithmInputs {
		if !validAlgorithmFamilyDetector(fact.SourceAlgorithmFamily, fact.DetectorKind) ||
			!validAlgorithmInputName(fact.InputName) || !validAlgorithmDependencyPoint(fact.DependencyPoint) ||
			!validAlgorithmInputResult(fact.Result) {
			continue
		}
		fact.ReasonCode = NormalizeReason(fact.ReasonCode, algorithmInputObservationResult(fact.Result))
		inputs = append(inputs, fact)
	}
	return evaluations, inputs
}

func validAlgorithmFamilyDetector(family AlgorithmFamily, detector AlgorithmDetectorKind) bool {
	switch family {
	case AlgorithmFamilyThreshold, AlgorithmFamilyPingUnreachable:
		return detector == AlgorithmDetectorKindThreshold
	case AlgorithmFamilySimpleRingRatio:
		return detector == AlgorithmDetectorKindSimpleRingRatio
	case AlgorithmFamilyOsRestart:
		return detector == AlgorithmDetectorKindOsRestart
	case AlgorithmFamilyProcPort:
		return detector == AlgorithmDetectorKindProcPort
	case AlgorithmFamilySimpleYearRound:
		return detector == AlgorithmDetectorKindSimpleYearRound
	case AlgorithmFamilyAdvancedRingRatio:
		return detector == AlgorithmDetectorKindAdvancedRingRatio
	case AlgorithmFamilyAdvancedYearRound:
		return detector == AlgorithmDetectorKindAdvancedYearRound
	case AlgorithmFamilyRingRatioAmplitude:
		return detector == AlgorithmDetectorKindRingRatioAmplitude
	case AlgorithmFamilyYearRoundAmplitude:
		return detector == AlgorithmDetectorKindYearRoundAmplitude
	case AlgorithmFamilyYearRoundRange:
		return detector == AlgorithmDetectorKindYearRoundRange
	default:
		return false
	}
}

func validAlgorithmEvaluationResult(result AlgorithmEvaluationResult) bool {
	switch result {
	case AlgorithmEvaluationResultNormal, AlgorithmEvaluationResultAbnormal, AlgorithmEvaluationResultRecovery,
		AlgorithmEvaluationResultUnavailable, AlgorithmEvaluationResultTerminal:
		return true
	default:
		return false
	}
}

func validAlgorithmInputName(name AlgorithmInputName) bool {
	return name == AlgorithmInputNamePrimary || name == AlgorithmInputNameHistory
}

func validAlgorithmDependencyPoint(point AlgorithmDependencyPoint) bool {
	switch point {
	case AlgorithmDependencyPointCurrent, AlgorithmDependencyPointPrevious,
		AlgorithmDependencyPointTenMinute, AlgorithmDependencyPointTwentyFiveMinute, AlgorithmDependencyPointHistorical:
		return true
	default:
		return false
	}
}

func validAlgorithmInputResult(result AlgorithmInputResult) bool {
	switch result {
	case AlgorithmInputResultAvailable, AlgorithmInputResultMissing,
		AlgorithmInputResultPartial, AlgorithmInputResultUnavailable:
		return true
	default:
		return false
	}
}

func algorithmEvaluationObservationResult(result AlgorithmEvaluationResult) Result {
	if result == AlgorithmEvaluationResultUnavailable || result == AlgorithmEvaluationResultTerminal {
		return ResultDegraded
	}
	return ResultSuccess
}

func algorithmInputObservationResult(result AlgorithmInputResult) Result {
	if result == AlgorithmInputResultPartial || result == AlgorithmInputResultUnavailable {
		return ResultDegraded
	}
	return ResultSuccess
}

func normalizeDrainingQGFacts(facts *DrainingQGFacts) *DrainingQGFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	for _, count := range []*int{&normalized.Total, &normalized.Undrained, &normalized.Isolated, &normalized.Retired} {
		if *count < 0 {
			*count = 0
		}
	}
	normalized.Samples = append([]DrainingQGSample(nil), facts.Samples...)
	if len(normalized.Samples) > MaxDrainingQGLogSamples {
		normalized.Samples = normalized.Samples[:MaxDrainingQGLogSamples]
		normalized.Truncated = true
	}
	for index := range normalized.Samples {
		sample := &normalized.Samples[index]
		if sample.RetiredBoundary < 0 {
			sample.RetiredBoundary = 0
		}
		if sample.NextSlot < 0 {
			sample.NextSlot = 0
		}
		if sample.ProgressStatus != "FOUND" && sample.ProgressStatus != "MISSING" {
			sample.ProgressStatus = "UNKNOWN"
		}
		if sample.Disposition != DrainingQGSampleRetired {
			sample.Disposition = ""
		}
		if sample.InFlight != DrainingInFlightSlot && sample.InFlight != DrainingInFlightRange {
			sample.InFlight = ""
		}
	}
	return &normalized
}

// SchedulePruneSkipReasons is the closed vocabulary of ScheduleCutoverFacts.PrunesSkipped.
var SchedulePruneSkipReasons = []string{"progress_unavailable", "progress_missing"}

func normalizeScheduleCutoverFacts(facts *ScheduleCutoverFacts) *ScheduleCutoverFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if normalized.Result != "success" && normalized.Result != "failure" {
		normalized.Result = "failure"
	}
	for _, count := range []*int{&normalized.Timelines, &normalized.PayloadBytes, &normalized.MaxTimelineBytes, &normalized.SegmentsPruned} {
		if *count < 0 {
			*count = 0
		}
	}
	sizes := make([]int, 0, len(normalized.TimelineBytes))
	for _, size := range normalized.TimelineBytes {
		if size >= 0 {
			sizes = append(sizes, size)
		}
	}
	normalized.TimelineBytes = sizes
	skipped := make(map[string]int, len(SchedulePruneSkipReasons))
	for _, reason := range SchedulePruneSkipReasons {
		if count := normalized.PrunesSkipped[reason]; count > 0 {
			skipped[reason] = count
		}
	}
	normalized.PrunesSkipped = skipped
	if normalized.Duration < 0 {
		normalized.Duration = 0
	}
	samples, truncated := map[string][]string{}, map[string]int{}
	for _, decision := range ScheduleCutoverSampledDecisions {
		named := normalized.Samples[decision]
		more := max(normalized.SamplesTruncated[decision], 0)
		if len(named) > ScheduleCutoverSampleCap {
			more += len(named) - ScheduleCutoverSampleCap
			named = named[:ScheduleCutoverSampleCap]
		}
		if len(named) > 0 {
			samples[decision] = append([]string(nil), named...)
		}
		if more > 0 {
			truncated[decision] = more
		}
	}
	normalized.Samples, normalized.SamplesTruncated = samples, truncated
	return &normalized
}

func normalizeObjectReadFacts(facts *ObjectReadFacts) *ObjectReadFacts {
	if facts == nil {
		return nil
	}
	normalized := ObjectReadFacts{Kind: "other", Result: "other"}
	for _, kind := range ObjectReadKinds {
		if facts.Kind == kind {
			normalized.Kind = kind
		}
	}
	for _, result := range ObjectReadResults {
		if facts.Result == result {
			normalized.Result = result
		}
	}
	return &normalized
}

func normalizeActivationHoldFacts(facts *ActivationHoldFacts) *ActivationHoldFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if normalized.Reappeared < 0 {
		normalized.Reappeared = 0
	}
	if normalized.Held < 0 {
		normalized.Held = 0
	}
	if normalized.Held > normalized.Reappeared {
		normalized.Reappeared = normalized.Held
	}
	if normalized.MaxAgeSeconds < 0 {
		normalized.MaxAgeSeconds = 0
	}
	if len(normalized.Samples) > MaxActivationHoldSamples {
		normalized.Samples = append([]string(nil), normalized.Samples[:MaxActivationHoldSamples]...)
		normalized.Truncated = true
	}
	return &normalized
}

func normalizeStateGenerationSkewFacts(facts *StateGenerationSkewFacts) *StateGenerationSkewFacts {
	if facts == nil {
		return nil
	}
	normalized := StateGenerationSkewFacts{Kind: "other", StrategyID: facts.StrategyID}
	for _, kind := range StateGenerationSkewKinds {
		if facts.Kind == kind {
			normalized.Kind = kind
		}
	}
	return &normalized
}

func normalizeObjectCatalogFacts(facts *ObjectCatalogFacts) *ObjectCatalogFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	switch normalized.Operation {
	case "write", "renew":
	default:
		normalized.Operation = ""
	}
	if normalized.Result != "success" && normalized.Result != "failure" {
		normalized.Result = "failure"
	}
	for _, count := range []*int{&normalized.QueryGroups, &normalized.Written, &normalized.Present, &normalized.Missing, &normalized.ManifestBytes, &normalized.ObjectBytes,
		&normalized.RenewedObjects, &normalized.RenewedContexts} {
		if *count < 0 {
			*count = 0
		}
	}
	if normalized.Duration < 0 {
		normalized.Duration = 0
	}
	return &normalized
}

func normalizeActiveQGSetFacts(facts *ActiveQGSetFacts) *ActiveQGSetFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	switch normalized.Operation {
	case "encode", "read", "write", "renew":
	default:
		normalized.Operation = ""
	}
	if normalized.Result != "success" && normalized.Result != "failure" {
		normalized.Result = "failure"
	}
	if normalized.QueryGroups < 0 {
		normalized.QueryGroups = 0
	}
	for _, count := range []*int{&normalized.ObjectBytes, &normalized.TimelinesAged, &normalized.TimelinesFirst} {
		if *count < 0 {
			*count = 0
		}
	}
	if normalized.Duration < 0 {
		normalized.Duration = 0
	}
	return &normalized
}

// normalizeSourceWithheldFacts drops a record that does not say what happened.
// A reason with no disposition is half a sentence, and the half it is missing
// is the one that says whether the object is running.
func normalizeSourceWithheldFacts(facts *SourceWithheldFacts) *SourceWithheldFacts {
	if facts == nil || facts.Disposition == "" {
		return nil
	}
	normalized := *facts
	if normalized.Dropped < 0 {
		normalized.Dropped = 0
	}
	return &normalized
}

// normalizeSegmentContentFacts drops facts that name no state. A state this
// build does not know is kept rather than blanked: the label is bounded by the
// list the control plane publishes, and a state added at its site and not in
// that list must show as a new label rather than join another one.
func normalizeSegmentContentFacts(facts *SegmentContentFacts) *SegmentContentFacts {
	if facts == nil || facts.State == "" {
		return nil
	}
	normalized := *facts
	return &normalized
}

// normalizeNoDataCensusFacts clamps a negative count. A census of none is kept:
// zero Plans that detect no-data is the reading this exists to make visible,
// and dropping it would make the Slot that has none look like the Slot that
// never counted.
func normalizeNoDataCensusFacts(facts *NoDataCensusFacts) *NoDataCensusFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if normalized.Plans < 0 {
		normalized.Plans = 0
	}
	// A hop this build does not name is kept rather than blanked, the same way
	// an unknown outcome is: the label is bounded by the list above, and a hop
	// added at its site and not in the list must show as a new label rather
	// than silently join another one.
	return &normalized
}

// normalizeNoDataSlotFacts drops facts that name no outcome and clamps a
// negative count. An outcome this build does not know is kept rather than
// blanked: the label is bounded by the list the evaluation publishes, and a
// name that got here without being on it is worth seeing.
func normalizeNoDataSlotFacts(facts *NoDataSlotFacts) *NoDataSlotFacts {
	if facts == nil || facts.Outcome == "" {
		return nil
	}
	normalized := *facts
	if normalized.Plans < 0 {
		normalized.Plans = 0
	}
	return &normalized
}

// normalizeNoDataAbsenceFacts drops facts that name no outcome and clamps a
// negative horizon to none. The counts are unsigned and are kept as counted:
// an outcome this build does not know is kept for the same reason the Slot
// facts keep one.
func normalizeNoDataAbsenceFacts(facts *NoDataAbsenceFacts) *NoDataAbsenceFacts {
	if facts == nil || facts.Outcome == "" {
		return nil
	}
	normalized := *facts
	if normalized.HorizonSeconds < 0 {
		normalized.HorizonSeconds = 0
	}
	return &normalized
}

func normalizeQueryPermitFacts(facts *QueryPermitFacts) *QueryPermitFacts {
	if facts == nil {
		return nil
	}
	normalized := *facts
	if normalized.QueueKind != QueryQueueNormal && normalized.QueueKind != QueryQueueRecovery {
		normalized.QueueKind = ""
	}
	values := []*int{
		&normalized.NormalWaiting, &normalized.RecoveryWaiting, &normalized.NormalInflight,
		&normalized.RetryInflight, &normalized.ReplayInflight, &normalized.ProbeInflight,
		&normalized.RecoveryInflight,
	}
	for _, value := range values {
		if *value < 0 {
			*value = 0
		}
	}
	return &normalized
}

func isSourceReasonClass(reason ReasonCode) bool {
	switch reason {
	case ReasonNone, ReasonInternalUnknown, ReasonContractDeterministic,
		ReasonContractRetryable, ReasonContractCoverage, ReasonOther:
		return true
	default:
		return false
	}
}

func NormalizeSourceKind(sourceKind SourceKind) SourceKind {
	switch sourceKind {
	case SourceKindLegacyStrategy, SourceKindCompiledSnapshot:
		return sourceKind
	default:
		return ""
	}
}

func AllSourceKinds() []SourceKind {
	return []SourceKind{SourceKindLegacyStrategy, SourceKindCompiledSnapshot}
}

// CapacityBudgets are the budgets a rejection can be labelled with, and so the
// budgets whose ceilings have to be published: a rejection counted under a
// budget whose ceiling nobody reports cannot be read against anything.
//
// This is the one list. The label value, the ceiling the metric publishes and
// the ceiling the page publishes were each written out by hand in a different
// package, joined only by three string literals agreeing -- the same shape as a
// cohort set declared three times, where one member can go missing from all
// three at once and nothing notices. CapacityBudgetOther is excluded: it is
// where an unrecognised budget lands, not a budget with a ceiling of its own.
func CapacityBudgets() []CapacityBudget {
	return []CapacityBudget{
		CapacityBudgetSeries, CapacityBudgetRetainedBytes, CapacityBudgetStateMutations,
		CapacityBudgetEvents, CapacityBudgetGapMutations,
	}
}

func NormalizeCapacityBudget(budget CapacityBudget) CapacityBudget {
	switch budget {
	case "":
		return ""
	case CapacityBudgetSeries, CapacityBudgetRetainedBytes, CapacityBudgetStateMutations,
		CapacityBudgetEvents, CapacityBudgetGapMutations:
		return budget
	default:
		return CapacityBudgetOther
	}
}

func NormalizeComponentStage(component Component, stage Stage) (Component, Stage) {
	if _, ok := componentStageSet[ComponentStage{Component: component, Stage: stage}]; ok {
		return component, stage
	}
	return ComponentOther, StageOther
}

func NormalizeResult(result Result) Result {
	if _, ok := resultSet[result]; ok {
		return result
	}
	return ResultOther
}

func NormalizeOperation(operation Operation) Operation {
	if operation == "" {
		return OperationNone
	}
	if _, ok := operationSet[operation]; ok {
		return operation
	}
	return OperationOther
}

// NormalizeReason accepts only M0's Observation-domain catalog and M8's fixed
// resource/lifecycle catalog. Unknown values collapse to ReasonOther.
func NormalizeReason(reason ReasonCode, result Result) ReasonCode {
	if reason == "" || reason == ReasonNone {
		if resultAllowsNone(result) {
			return ReasonNone
		}
		return ReasonNotReported
	}
	// One catalogue for what a reason may be and for what the log limiter
	// keeps a bucket for: a word normalized here but missing there was
	// refused by the limiter and its lines never written.
	if _, ok := logReasonSet[reason]; ok {
		return reason
	}
	return ReasonOther
}

func resultAllowsNone(result Result) bool {
	return result == ResultStarted || result == ResultSuccess || result == ResultResumed
}

// NormalizeMetricReason keeps M8 reasons exact and maps M0's fixed Observation
// catalog to its three contract classes. Exact M0 codes remain available in
// structured logs without expanding Prometheus label cardinality.
func NormalizeMetricReason(component Component, reason ReasonCode, result Result) ReasonCode {
	reason = NormalizeReason(reason, result)
	if _, ok := commonReasonSet[reason]; ok {
		return reason
	}
	if metricReason, ok := contractObservationMetricReasonByCode[string(reason)]; ok {
		return metricReason
	}
	// A query refused on one of alarmd's own contracts fails the same way on
	// the same answer: exact on the line, deterministic on the metric.
	if _, ok := queryContractReasonSet[reason]; ok {
		return ReasonContractDeterministic
	}
	if component == ComponentResource {
		if _, ok := resourceReasonSet[reason]; ok {
			return reason
		}
	}
	return ReasonOther
}

func AllComponentStages() []ComponentStage {
	return append([]ComponentStage(nil), allComponentStages...)
}

// AllMetricComponentStages returns only the phase-one generic metric catalog.
// Phase-two workflow stages remain available to structured observers, but 07
// requires dedicated bounded metrics instead of a generic stage cross product.
func AllMetricComponentStages() []ComponentStage {
	return append([]ComponentStage(nil), metricComponentStages...)
}

func IsGenericMetricComponentStage(component Component, stage Stage) bool {
	_, ok := metricComponentStageSet[ComponentStage{Component: component, Stage: stage}]
	return ok
}

func AllStages() []Stage {
	stages := make([]Stage, 0, len(allComponentStages))
	for _, pair := range allComponentStages {
		stages = append(stages, pair.Stage)
	}
	return stages
}

func AllResults() []Result {
	return append([]Result(nil), allResults...)
}

func AllReasons(component Component) []ReasonCode {
	if component == ComponentResource {
		return append([]ReasonCode(nil), allResourceReasons...)
	}
	return append([]ReasonCode(nil), allCommonReasons...)
}

func AllMetricReasons() []ReasonCode {
	return append([]ReasonCode(nil), allResourceReasons...)
}

func AllLogReasons() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(contractObservationReasons)+len(allLogReasons))
	reasons = append(reasons, contractObservationReasons...)
	reasons = append(reasons, allLogReasons...)
	return reasons
}

func AllMetricOperations() []Operation {
	return append([]Operation(nil), metricOperations...)
}

func NormalizeMetricOperation(operation Operation) Operation {
	if operation == "" {
		return OperationNone
	}
	if _, ok := metricOperationSet[operation]; ok {
		return operation
	}
	return OperationOther
}

func normalizeCounts(counts Counts) Counts {
	values := []*int64{
		&counts.Messages, &counts.Records, &counts.Plans, &counts.Levels,
		&counts.Events, &counts.Bytes, &counts.Keys, &counts.StateBytes,
	}
	for _, value := range values {
		if *value < 0 {
			*value = 0
		}
	}
	return counts
}

var metricComponentStages = []ComponentStage{
	{ComponentRuntime, StageStartup}, {ComponentRuntime, StageConfigLoaded},
	{ComponentRuntime, StageEffectiveTimeMaintenance},
	{ComponentRuntime, StageShutdown}, {ComponentRuntime, StageFatal},
	// Registered on the generic catalog rather than the phase-two one because
	// this has to be answerable from metrics alone: when the snapshot channel
	// itself is broken, the aggregated view can only report that a replica is
	// missing, never why, and the log channel needs collection configured per
	// environment before it can answer anything.
	{ComponentRuntime, StageFleetSnapshotPublish},
	// Same reason: an operator who opened a window and sees no output needs to
	// learn from metrics whether it was applied, and log collection is
	// configured per environment while metrics are always there.
	{ComponentRuntime, StageObservationWindow},
	// A Worker refusing work for capacity: the one resource stage still
	// emitted.
	{ComponentResource, StageResourceHard},
	{ComponentOther, StageOther},
}

var phaseTwoComponentStages = []ComponentStage{
	{ComponentRuntime, StageLegacyPodCache},
	// The absent-strategy difference reports through its own metric family,
	// which has a cell per outcome and per denominator. Registered here
	// rather than on the generic catalog so that it does not also buy a
	// slice of the duration histogram's cross product, which would be
	// ninety more series for a loop that runs twelve times an hour on one
	// replica and is fully answered by its own family.
	{ComponentControlPlane, StageAbsentStrategyClose},
	// The edit close, for the same reason: its own family
	// (strategy_edit_close_total) has a cell per outcome.
	{ComponentControlPlane, StageStrategyEditClose},
	// The strategy scope close, for the same reason: strategy_scope_close_total.
	{ComponentControlPlane, StageStrategyScopeClose},
	{ComponentControlPlane, StageSnapshotRefreshed}, {ComponentControlPlane, StageSnapshotUnavailable},
	{ComponentControlPlane, StageActivationFailed},
	// A failed write of the leader's control facts. It was written as
	// fleet/control_facts, words no catalogue names, and read _other/_other;
	// its own family (fleet_control_facts_writes_total) counts every write.
	{ComponentRuntime, StageFleetControlFactsPublish},
	// The catalog's three stages were emitted from the day the catalog
	// existed and listed nowhere, so NormalizeComponentStage folded every one
	// of them to (_other, _other) and the generic counter admitted them as
	// such: object_read fires once per catalog object read, hit included, and
	// on a live replica that was 300 lines a second into the one cell of
	// observation_total that exists to say "an emitter nobody classified is
	// running" -- with 822,000 in it, a real unclassified emitter would not
	// have moved the needle. Listed here they keep their names and stay out
	// of the generic family, as every other phase-two stage does; their own
	// families (object_read_total, object_catalog_objects_total,
	// schedule_cutover_total) were counting them all along.
	{ComponentControlPlane, StageObjectCatalog}, {ComponentControlPlane, StageObjectRead},
	{ComponentControlPlane, StageScheduleCutover},
	{ComponentControlPlane, StageActiveQGSet},
	{ComponentControlPlane, StageDrainingQGReconciled},
	{ComponentControlPlane, StageFrozenPlanGeneration}, {ComponentControlPlane, StageActivationHold},
	{ComponentControlPlane, StageStateCarryDecided}, {ComponentState, StageStateCarried}, {ComponentState, StageStateCacheVerified},
	{ComponentState, StageStateCacheDiverged},
	{ComponentOwnership, StageAssignmentAcquired}, {ComponentOwnership, StageAssignmentLost},
	{ComponentOwnership, StageRebalancePlanned},
	{ComponentOwnership, StageControlReadsSpent},
	// The Leader's read of which Query Groups are realtime, for their placement (016 B7).
	{ComponentOwnership, StageRealtimePlacementRead},
	// A Control Leader term's first publication of REAL_TIME items, its switches' baseline (016 B7).
	{ComponentControlPlane, StageRealtimeRouteBaseline},
	// A Control Leader's publication that split a realtime Query Group into more pieces (016 B9).
	{ComponentControlPlane, StageRealtimePieceSplit},
	{ComponentOwnership, StageAssignmentIndexWritten}, {ComponentOwnership, StageAssignmentIndexRead},
	{ComponentOwnership, StageAssignmentSwept}, {ComponentOwnership, StageAssignmentApplied},
	{ComponentOwnership, StageHandoverDrained}, {ComponentOwnership, StageLeaseShort}, {ComponentRuntime, StageShutdownDrainBegan},
	{ComponentOwnership, StageViewPublished}, {ComponentOwnership, StageViewSession}, {ComponentOwnership, StageViewInstalled},
	{ComponentOwnership, StageTakeoverStarted}, {ComponentOwnership, StageTakeoverCompleted},
	{ComponentOwnership, StageLeaseRenewed}, {ComponentOwnership, StageFenceChecked},
	{ComponentScheduler, StageScheduleDue}, {ComponentScheduler, StageSlotStarted},
	{ComponentScheduler, StageSlotCompleted}, {ComponentScheduler, StageQueryAdmission},
	{ComponentRuntime, StageAuthStore},
	{ComponentScheduler, StageQueryCooldown}, {ComponentScheduler, StageRunnerReturned}, {ComponentScheduler, StageDispatcherSnapshot}, {ComponentScheduler, StageQueryPermitWait},
	{ComponentScheduler, StageExpiredRangeReturned},
	{ComponentScheduler, StageDispatchTurnaway}, {ComponentScheduler, StageExecutionHung},
	{ComponentScheduler, StageRunnerCompleted}, {ComponentScheduler, StageSlotSourceCompleted},
	{ComponentScheduler, StageScheduleCursorAdvanced}, {ComponentScheduler, StageReplayExpired},
	{ComponentScheduler, StageReplayTakeover},
	{ComponentScheduler, StageSlotDiverted},
	{ComponentScheduler, StageRangeDistanceExpired},
	{ComponentScheduler, StageSlotSkipped},
	{ComponentScheduler, StageRangeGateDecided},
	{ComponentScheduler, StageSlotWait}, {ComponentScheduler, StageSlotExecuteSlow},
	{ComponentScheduler, StageSeriesNotEvaluated},
	{ComponentAccess, StageMissedRoundsRead},
	{ComponentState, StageSegmentRenewalFallback},
	// A split's watermark as its piece 0 wrote it (016 B9 section 6.2, item 4).
	{ComponentState, StageRealtimeCrossPieceWatermark},
	{ComponentAccess, StageQueryCompleted},
	{ComponentAccess, StageInputSliceLetGo},
	// A cold start's listing of dimension values: its own families
	// (worker_input_slice_values_total, worker_input_slice_values_seconds).
	{ComponentAccess, StageInputSliceValuesListed},
	{ComponentAccess, StageQueryBudgetResolved},
	{ComponentAccess, StageSlotReadinessArrival},
	{ComponentEvaluation, StageEvaluationCompleted},
	{ComponentState, StageStatePreflight}, {ComponentState, StageGapLoaded},
	{ComponentState, StageGapGuardProgress},
	{ComponentEvaluation, StageNoDataDecided},
	{ComponentState, StageNoDataEnd},
	{ComponentState, StageSourceLiveness},
	{ComponentOutput, StageNewOpens},
	{ComponentAccess, StageTargetResolved},
	{ComponentProgress, StageExecutionEvidenceWritten},
	// A release past zero of the process's reservations, stopped there: its
	// own bounded metric (worker_pool_over_releases_total), no generic cell.
	{ComponentResource, StagePoolOverRelease},
	{ComponentState, StageNoDataMemoryRead},
	{ComponentState, StageNoDataMemoryRenewed},
	{ComponentState, StageFrozenStateRenewed},
	{ComponentState, StageNoDataMemoryRefused},
	{ComponentState, StageNoDataMemoryWritten},
	{ComponentControlPlane, StageSourceWithheld},
	{ComponentControlPlane, StageNoDataSuspended},
	{ComponentControlPlane, StageControlHandbackWatch},
	{ComponentRuntime, StageTraceExport},
	{ComponentState, StageSideEffectAdmission}, {ComponentState, StagePlanActivationChecked}, {ComponentState, StageGapGuardCommitted},
	{ComponentState, StageMutationCompared}, {ComponentState, StageStateAdmission}, {ComponentState, StageWarmingPeak},
	{ComponentState, StageStateApplied}, {ComponentState, StageOutputUnapplied},
	{ComponentOutput, StageEventACKed}, {ComponentOutput, StageNoDataManualCloseChecked},
	{ComponentProgress, StageProgressCommitted},
	// A Worker's realtime input holdings, each a line beside its count (016 B6 section 2).
	{ComponentAccess, StageRealtimeHoldWaiting}, {ComponentAccess, StageRealtimeHeld},
	{ComponentAccess, StageRealtimeHoldRefused}, {ComponentAccess, StageRealtimeCoverageGap},
	{ComponentAccess, StageRealtimePeriodClosed},
	// An early point's judgement or write failed, by cause (016 B5 section 9.5).
	{ComponentAccess, StageRealtimeEarlyFailed},
	// A group's stream fell short of its periods, and whole again (016 B13 section 8).
	{ComponentAccess, StageRealtimeStallEntered}, {ComponentAccess, StageRealtimeStallLeft},
	// A Kafka cluster's channels not read for long, and read again (016 B17 section 6).
	{ComponentAccess, StageRealtimeChannelUnread}, {ComponentAccess, StageRealtimeChannelReadAgain},
	// A table whose series the stream and the aggregation link name differently, confirmed and cleared (016 B14).
	{ComponentAccess, StageRealtimeIdentityMismatchConfirmed}, {ComponentAccess, StageRealtimeIdentityMismatchCleared},
	// A period read from the aggregation link that was not judged on it, and one the two sides could not be compared
	// on: each a line, so that its count reads back to its group and period (016 B13, B14).
	{ComponentAccess, StageRealtimeVMReadConcluded}, {ComponentAccess, StageRealtimeIdentityIncomparable},
	// A piece's sources taken up unsettled, past their deadline (016 B9 6.1).
	{ComponentState, StageRealtimePieceSourceUnsettled},
	// A piece's merge of several sources truncated past its Plan's bound (016 B9 6.1).
	{ComponentState, StageRealtimePieceSourcesTruncated},
}

var allComponentStages = append(
	append([]ComponentStage(nil), metricComponentStages...),
	phaseTwoComponentStages...,
)

// allResults is every result an observation may carry. skipped is a Slot or
// a supplement that ran nothing by name (held for a supplement or for
// maintenance, a kept read that does not hold the query); recovered is the
// control plane's end of a degraded episode. Both were written and folded to
// _other on every line and cell until listed here.
var allResults = []Result{
	Result(ResultStarted), Result(ResultSuccess), ResultTerminal, ResultRetrying, ResultPaused,
	ResultResumed, ResultDegraded, Result(ResultTimeout), Result(ResultFailed),
	Result(ResultSkipped), Result(ResultRecovered), ResultOther,
}

var metricOperations = []Operation{
	OperationNone, OperationCompile, OperationCacheHit, OperationCacheMiss, OperationCacheEvict,
	OperationRequirementCompile, OperationLoad, OperationDecode, OperationEncode, OperationWrite,
	OperationConsume, OperationProduce, OperationACK, OperationCommit, OperationOffsetRepair,
	OperationSample, OperationTransition, OperationOther,
}

var phaseTwoOperations = []Operation{OperationNormal, OperationRetry, OperationReplay, OperationProbe, OperationSupplement}

var allOperations = append(append([]Operation(nil), metricOperations...), phaseTwoOperations...)

// unclassifiedReasons are the reasons that carry no classification of their
// own: the absence of one, a site that says it does not know, and a site that
// did not say. They are listed once and shared, so adding one cannot silently
// change what counts as a resource reason.
var unclassifiedReasons = []ReasonCode{ReasonNone, ReasonInternalUnknown, ReasonNotReported}

// ReasonTraceExportFailed is the trace_export line's reason: a batch of
// alarmd's own spans the collector did not take, the error beside it.
const ReasonTraceExportFailed ReasonCode = "trace_export_failed"

// The effective-time maintenance's outcomes: the closed list of what one
// maintenance step does to a Query Group, an alert or a close batch. They
// are the reason of its log line and the outcome label of
// effective_close_total, which pre-creates every cell; before the counter
// existed the whole close chain normalized to reason_code=other on the
// metrics side and had no cell of its own.
const (
	// EffectiveCloseDone counts inactive closes the link's filter ran: one
	// per Plan and version, done or carried on by the next step
	// (filterclose job_done, job_incomplete). The alerts are counted by the
	// filter close's own items (linkd filter close metric).
	EffectiveCloseDone ReasonCode = "close_done"
	// EffectiveCloseNothingMatched is an inactive close whose dry run
	// matched no active alert of the Plan's version.
	EffectiveCloseNothingMatched ReasonCode = "close_nothing_matched"
	// EffectiveCloseNotSettled is an inactive close the link did not settle
	// this step - busy, failed, refused, past its expectation - tried again
	// by the next step; the filter close's metric names which.
	EffectiveCloseNotSettled ReasonCode = "close_not_settled"
	// EffectiveCloseUnsupported is filtered close unsupported: the link
	// answered 501, 404 or 405, and nothing closes the Plan's alerts.
	EffectiveCloseUnsupported ReasonCode = "filter_close_unsupported"
	// EffectiveCloseUnrouted is an inactive Plan on a deployment that names
	// no link control plane: nothing closes its alerts.
	EffectiveCloseUnrouted ReasonCode = "close_unrouted"
	// EffectiveClosePrecheckFailed is the owner and content check before a
	// send refusing: the fence, the content scope or the timeline moved.
	EffectiveClosePrecheckFailed ReasonCode = "close_precheck_failed"
	// EffectiveCloseMaintenanceBusy is a close that could not take the Query
	// Group's flight because a Slot was executing. Once is nothing; on every
	// tick it is a Query Group whose close never happens, which used to be
	// the same silence as a Query Group with nothing to close.
	EffectiveCloseMaintenanceBusy ReasonCode = "maintenance_busy"
	// EffectiveClosePlanUncompilable counts activated Plans the maintenance
	// read could not compile and so cannot judge.
	EffectiveClosePlanUncompilable ReasonCode = "maintenance_plan_uncompilable"
	EffectiveCloseIdentityInvalid  ReasonCode = "close_identity_invalid"
	// EffectiveCloseEffectiveTimeUnknown is a Plan whose effective time could
	// not be resolved at all.
	EffectiveCloseEffectiveTimeUnknown ReasonCode = "effective_time_unknown"
	EffectiveCloseLegacyUnavailable    ReasonCode = "legacy_effective_time_unavailable"
	// EffectiveCloseUnavailable is the Query Group's Plans not readable, or
	// its owner not accepting.
	EffectiveCloseUnavailable       ReasonCode = "unavailable"
	EffectiveCloseUnsupportedRunner ReasonCode = "unsupported_runner"
	// EffectiveCloseViewNotExecutable is a Query Group whose Plans the loop
	// could not read because the executable view does not allow it yet:
	// the view not installed, or the lease behind it. A rollout's shape -
	// every owned Query Group, once or twice, in the seconds after a
	// replica starts - and not a store failure, which is what "unavailable"
	// read as when the two were one word.
	EffectiveCloseViewNotExecutable ReasonCode = "view_not_executable"
	// EffectiveCloseGroupRetiring is a Query Group whose Plans the loop
	// could not read because it is leaving the catalog: its timeline retired
	// - the publication dropped it, or its lease moved away
	// (controlplane.ErrQueryGroupRetiring). Read once per lease, not every
	// second: the same read answers the same way until the lease moves.
	// Before it these were "unavailable", every second for about a minute,
	// and could not be told from a store that did not answer.
	EffectiveCloseGroupRetiring ReasonCode = "group_retiring"
	// EffectiveCloseCalendarDeletionUnsettled is a close held back for a
	// Plan that reads a calendar deleted before the deletion settled: the
	// calendar has not read deleted in every snapshot that names it for
	// long enough, or every calendar this replica's Plans name read deleted
	// at once, recently - the writer's calendar source gone, not a
	// deletion. One per Plan with alerts to close, per step.
	EffectiveCloseCalendarDeletionUnsettled ReasonCode = "calendar_deletion_unsettled"
	// EffectiveCloseBoundaryActive is a Plan the recheck just before a send
	// found active again: inactive at the step's first look, active by the
	// time its batch was ready. The batch is not sent, and the step goes on
	// to the Query Group's next Plan.
	EffectiveCloseBoundaryActive ReasonCode = "close_boundary_active"
	// EffectiveCloseBoundaryNear is an inactive close not started: the Plan
	// may be active again in less than one request's budget, so no request
	// to the link could start before then. The next step past the boundary
	// rechecks first. Apart from the filter close's round_spent, which is a
	// close that started and ran out of its own time.
	EffectiveCloseBoundaryNear ReasonCode = "close_boundary_near"
	// EffectiveCloseStepSpent is a maintenance step whose inactive closes
	// used their shared time down to less than one request's budget: the
	// closes after it are not started in this step, and the next step goes
	// on. Once a step.
	EffectiveCloseStepSpent ReasonCode = "close_step_spent"
)

// EffectiveCloseOutcomes is every outcome, for the metric to pre-create each
// cell and for a reader to bound the family by.
var EffectiveCloseOutcomes = []ReasonCode{
	EffectiveCloseDone, EffectiveCloseNothingMatched, EffectiveCloseNotSettled, EffectiveCloseUnsupported, EffectiveCloseUnrouted,
	EffectiveClosePrecheckFailed, EffectiveCloseMaintenanceBusy, EffectiveClosePlanUncompilable, EffectiveCloseIdentityInvalid,
	EffectiveCloseEffectiveTimeUnknown, EffectiveCloseLegacyUnavailable, EffectiveCloseUnavailable, EffectiveCloseUnsupportedRunner,
	EffectiveCloseViewNotExecutable, EffectiveCloseCalendarDeletionUnsettled, EffectiveCloseBoundaryActive,
	EffectiveCloseGroupRetiring, EffectiveCloseBoundaryNear, EffectiveCloseStepSpent,
}

// Maintenance details are bounded log reasons, not new metric label dimensions.
var effectiveMaintenanceReasons = EffectiveCloseOutcomes

// AbsentCloseReasons is the absent-strategy difference's vocabulary as
// observability reason codes. The words are the difference's own - one
// vocabulary, declared where the decision is made - so that a log line, the
// metric cell and the code branch cannot drift into three spellings.
var AbsentCloseReasons = absentCloseReasons()

func absentCloseReasons() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(absentalerts.Outcomes)+len(absentalerts.Refusals))
	for _, outcome := range absentalerts.Outcomes {
		reasons = append(reasons, ReasonCode(outcome))
	}
	for _, refusal := range absentalerts.Refusals {
		if refusal == absentalerts.RefusalNone {
			continue
		}
		reasons = append(reasons, ReasonCode(refusal))
	}
	return reasons
}

// EditCloseReasons is the edit close's vocabulary as observability reason
// codes, declared where the decision is made (editclose.Outcomes).
var EditCloseReasons = editCloseReasons()

func editCloseReasons() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(editclose.Outcomes))
	for _, outcome := range editclose.Outcomes {
		reasons = append(reasons, ReasonCode(outcome))
	}
	return reasons
}

// StrategyScopeCloseReasons are the words the control leader's strategy
// scope close writes its lines with (StageStrategyScopeClose).
var StrategyScopeCloseReasons = []ReasonCode{"snapshot_unavailable", "link_unavailable", "publication_unavailable",
	"member_unreadable", "scope_empty", "target_list_too_large", "close_run", "send_failed"}

var contractClassReasons = []ReasonCode{
	ReasonContractDeterministic, ReasonContractRetryable, ReasonContractCoverage,
}

var resourceOnlyReasons = []ReasonCode{
	ReasonCPU, ReasonRSS, ReasonHeap, ReasonGC,
	ReasonWorkerQueue, ReasonInflight, ReasonConsumerLag, ReasonStateBytes,
}

func joinReasons(groups ...[]ReasonCode) []ReasonCode {
	joined := []ReasonCode(nil)
	for _, group := range groups {
		joined = append(joined, group...)
	}
	return joined
}

// ViewStreamReasons is the closed list of words a view_session line may carry
// as its reason: why a Worker found no Leader, why a stream ended, why an
// install was refused, why the Leader refused a Hello. They are the view
// stream's own constants, repeated here because this package is the
// vocabulary's owner and cannot import the stream; a test on the stream side
// holds its constants to this list. Before this the line's reason_code read
// reason_not_reported on every discovery miss and the one word that said
// what happened -- NO_LEADER -- was two levels down in the facts, where a
// count by reason cannot reach it.
var ViewStreamReasons = []ReasonCode{
	// Discovery and the stream's end, on the Worker. The three ways a Leader
	// is not found are three words -- no lease, a lease whose holder has no
	// registration, a registration that advertises no endpoint -- because on
	// a live deployment they shared one, and the one word sent the reader to
	// the lease when the endpoint was what was missing.
	"NO_LEADER", "LEADER_UNREGISTERED", "LEADER_NO_ENDPOINT", "DISCOVERY_FAILED", "LEADER_SILENT", "STREAM_CLOSED", "RECV_FAILED",
	// The Leader's send to a Worker failing: the session's end on the
	// Leader's side, as RECV_FAILED is on the Worker's.
	"SEND_FAILED",
	// The Worker's Hello not sent to the Leader it reached: a failure to
	// join, not a session's end.
	"HELLO_SEND_FAILED",
	// A Worker that found its Leader and could not reach it: the address
	// refused or unreachable (LEADER_UNAVAILABLE), the client not built for
	// it (DIAL_FAILED), or the stream not opened for another cause
	// (CONNECT_FAILED). The address itself is the line's endpoint.
	"LEADER_UNAVAILABLE", "DIAL_FAILED", "CONNECT_FAILED",
	// A process that cannot advertise an endpoint of its own, said once at
	// startup rather than by every other Worker every discovery.
	"LISTENER_UNPARSABLE", "NO_ROUTE",
	// An install the Worker refused.
	"DELTA_BASE_MISMATCH", "DELTA_DIGEST_MISMATCH", "SNAPSHOT_INVALID", "SNAPSHOT_INCOMPLETE", "VIEW_FOR_ANOTHER_WORKER",
	"OBJECTS_NOT_PROBED",
	// A snapshot asked for because the Leader stayed ahead of the installed
	// version past a heartbeat interval: a delta sent that never arrived.
	"HEARTBEAT_VERSION_AHEAD",
	// A Hello the Leader refused, or why it closed the stream.
	"NOT_LEADER", "UNKNOWN_WORKER", "BAD_TOKEN", "PROTOCOL_VERSION", "REGISTRY_UNAVAILABLE", "HELLO_EXPECTED",
	"REPLACED_BY_NEW_STREAM", "IDLE", "SHUTDOWN",
}

// ViewStreamReasonCode is the reason as the line's reason_code: the word when
// it is one of ViewStreamReasons, empty otherwise. The stream's emitters put
// an endpoint or a free-text detail in the same slot on other events, and
// those stay in the facts, where they are not a bounded code.
func ViewStreamReasonCode(reason string) ReasonCode {
	if _, ok := viewStreamReasonSet[ReasonCode(reason)]; ok {
		return ReasonCode(reason)
	}
	return ""
}

// SchedulerDecisionReasons is the closed list of words the scheduler's own
// decisions carry as their reason_code: why a round gave up on a Slot at the
// range gate (RangeGateOutcomes) and why a replay expired
// (ReplayExpiryReasons). Both words already travelled on their lines, in the
// facts (range_gate, replay_expiry_reason), with the reason field left empty
// -- which a degraded result normalizes to reason_not_reported, the word for
// a site that failed to report, on lines whose site had reported one level
// down, where a count by reason cannot reach it. The lists are the same ones
// the metric partitions pre-create, so a word here is a word a series counts.
var SchedulerDecisionReasons = func() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(RangeGateOutcomes)+len(ReplayExpiryReasons))
	for _, outcome := range RangeGateOutcomes {
		reasons = append(reasons, ReasonCode(outcome))
	}
	for _, reason := range ReplayExpiryReasons {
		reasons = append(reasons, ReasonCode(reason))
	}
	return reasons
}()

// SlotPathReasons are the words the Slot path's own lines name as their
// reason that no other list holds: a Runner round's outcome on its
// runner_returned line (RunOutcomes), which said terminal with no reason,
// and the refusal a store found against skipping a pruned cursor
// (CursorRefusals), which said retrying with none; and a slow wait inside a
// Slot attempt, which said degraded with none; and an execution declined as
// hung, which said failed with none; a completed Slot that bound series it
// never took up; a Plan's page that went half its lifetime unrenewed; and a
// Slot attempt whose execution ran past half its period.
var SlotPathReasons = func() []ReasonCode {
	reasons := make([]ReasonCode, 0, len(RunOutcomes)+len(CursorRefusals)+5)
	reasons = append(reasons, ReasonSlotWaitSlow, ReasonExecutionHung, ReasonSeriesNotEvaluated,
		ReasonSegmentRenewalFallback, ReasonSlotExecuteSlow)
	for _, outcome := range RunOutcomes {
		reasons = append(reasons, ReasonCode(outcome))
	}
	for _, refusal := range CursorRefusals {
		if refusal != CursorRefusalOther {
			reasons = append(reasons, ReasonCode(refusal))
		}
	}
	return reasons
}()

var slotPathReasonSet = makeReasonSet(SlotPathReasons)

var allCommonReasons = joinReasons(unclassifiedReasons, contractClassReasons, []ReasonCode{ReasonOther, ReasonStateAlreadyAppliedBeforeEvaluation, ReasonStateSupersededBeforeEvaluation})

var allResourceReasons = joinReasons(
	unclassifiedReasons, resourceOnlyReasons, contractClassReasons, []ReasonCode{ReasonOther, ReasonStateAlreadyAppliedBeforeEvaluation, ReasonStateSupersededBeforeEvaluation})

// allLogReasons is every reason NormalizeReason can return: the limiter keeps
// a bucket for each, and refuses a reason it has none for, so a catalogue
// NormalizeReason accepts and this list leaves out has its lines dropped.
var allLogReasons = joinReasons(unclassifiedReasons, []ReasonCode{ReasonTraceExportFailed}, resourceOnlyReasons, activationFailureReasons, ViewStreamReasons, SchedulerDecisionReasons, SlotPathReasons, effectiveMaintenanceReasons, AbsentCloseReasons, EditCloseReasons, StrategyScopeCloseReasons, CompletionAttributionReasons, AdmissionFailureReasons, QueryContractReasons, NoDataStallReasons, RealtimeHoldingReasons, RealtimePlacementReasons, CrossPieceReasons, contractClassReasons, []ReasonCode{ReasonHeldBySupplement, ReasonHeldByMaintenance, ReasonSlotCancelled, ReasonMissedRoundsGivenUp, ReasonMissedRoundsHeld}, []ReasonCode{ReasonOther, ReasonStateAlreadyAppliedBeforeEvaluation, ReasonStateSupersededBeforeEvaluation})

var componentStageSet = makeComponentStageSet(allComponentStages)

var metricComponentStageSet = makeComponentStageSet(metricComponentStages)

var resultSet = makeResultSet(allResults)

var operationSet = makeOperationSet(allOperations)

var metricOperationSet = makeOperationSet(metricOperations)

var logReasonSet = makeReasonSet(AllLogReasons())

var commonReasonSet = makeReasonSet(joinReasons(unclassifiedReasons, []ReasonCode{ReasonStateAlreadyAppliedBeforeEvaluation, ReasonStateSupersededBeforeEvaluation}))

var resourceReasonSet = makeReasonSet(resourceOnlyReasons)

var activationFailureReasonSet = makeReasonSet(activationFailureReasons)

var viewStreamReasonSet = makeReasonSet(ViewStreamReasons)

var schedulerDecisionReasonSet = makeReasonSet(SchedulerDecisionReasons)

var effectiveMaintenanceReasonSet = makeReasonSet(effectiveMaintenanceReasons)

var absentCloseReasonSet = makeReasonSet(AbsentCloseReasons)

var editCloseReasonSet = makeReasonSet(EditCloseReasons)

var strategyScopeCloseReasonSet = makeReasonSet(StrategyScopeCloseReasons)

var contractObservationReasons, contractObservationReasonSet, contractObservationMetricReasonByCode = loadContractObservationReasons()

func makeComponentStageSet(values []ComponentStage) map[ComponentStage]struct{} {
	result := make(map[ComponentStage]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

func makeResultSet(values []Result) map[Result]struct{} {
	result := make(map[Result]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

func makeOperationSet(values []Operation) map[Operation]struct{} {
	result := make(map[Operation]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

func makeReasonSet(values []ReasonCode) map[ReasonCode]struct{} {
	result := make(map[ReasonCode]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

func loadContractObservationReasons() ([]ReasonCode, map[string]struct{}, map[string]ReasonCode) {
	catalog := contract.ReasonCatalogV2()
	reasons := make([]ReasonCode, 0, len(catalog))
	known := make(map[string]struct{}, len(catalog))
	metricReasons := make(map[string]ReasonCode, len(catalog))
	for _, definition := range catalog {
		if !definition.Domains.Has(contract.ReasonDomainObservation) {
			continue
		}
		reasons = append(reasons, ReasonCode(definition.Code))
		known[definition.Code] = struct{}{}
		switch definition.Class {
		case contract.ReasonClassDeterministic:
			metricReasons[definition.Code] = ReasonContractDeterministic
		case contract.ReasonClassRetryable:
			metricReasons[definition.Code] = ReasonContractRetryable
		case contract.ReasonClassCoverage:
			metricReasons[definition.Code] = ReasonContractCoverage
		}
	}
	return reasons, known, metricReasons
}

func normalizeReasons(reasons []ReasonCode) []ReasonCode {
	if len(reasons) == 0 {
		return nil
	}
	normalized := make([]ReasonCode, 0, len(reasons))
	for _, reason := range reasons {
		if reason == ReasonNone {
			normalized = append(normalized, ReasonNone)
			continue
		}
		normalized = append(normalized, NormalizeReason(reason, ResultDegraded))
	}
	return sortedUniqueReasons(normalized)
}

func sortedUniqueReasons(reasons []ReasonCode) []ReasonCode {
	seen := make(map[ReasonCode]struct{}, len(reasons))
	for _, reason := range reasons {
		seen[reason] = struct{}{}
	}
	result := make([]ReasonCode, 0, len(seen))
	for reason := range seen {
		result = append(result, reason)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	if len(result) > 8 {
		result = result[:8]
	}
	return result
}

// ObserveSlotWait reports one blocking wait inside a Slot attempt. The wait
// name must be one of SlotWaits.
//
// It exists as a function rather than as a line at each site because the three
// waits are only useful read together: the question a reader arrives with is
// "which of them was this attempt in", and an answer that exists for one of
// them and not the others cannot be given.
// The operation is the attempt's own, so a wait reads like every other line of
// that attempt; a shared read that belongs to no single attempt passes none.
func ObserveSlotWait(
	ctx context.Context,
	observer Observer,
	wait string,
	operation Operation,
	started time.Time,
	now func() time.Time,
) {
	if observer == nil || started.IsZero() {
		return
	}
	if now == nil {
		now = time.Now
	}
	elapsed := now().Sub(started)
	if elapsed < 0 {
		return
	}
	result, reason := Result(ResultSuccess), ReasonNone
	if elapsed >= SlowSlotWait {
		// Not a failure -- nothing went wrong and nothing will report one.
		// Degraded is what a Slot attempt that spent this long waiting is,
		// and it is what keeps the line out of the success population; its
		// reason says that, and not that the site failed to report one.
		result, reason = Result(ResultDegraded), ReasonSlotWaitSlow
	}
	// Observability is a fail-open side channel, as at every other boundary.
	defer func() { _ = recover() }()
	observer.Observe(ctx, Observation{
		Component: ComponentScheduler, Stage: StageSlotWait, Result: result, ReasonCode: reason, Operation: operation,
		Duration: elapsed, DurationKnown: true, SlotWait: &SlotWaitFacts{Wait: wait},
	})
}

// MergeRoutineEvaluation folds next, a routine evaluation_completed
// observation of the Plan into's is of, into into: the evaluations, records
// and time summed, the algorithm and Level facts summed by everything but
// their counts (decision-020 0.6.x throughput design 3.4-3). Every count a
// reader takes from the lines is the same over the merged line as over the
// lines it was merged from. The trace is the Plan's, no series': the merged
// line is no one series' evaluation.
func MergeRoutineEvaluation(into *Observation, next Observation) {
	if into.Counts.Evaluations == 0 {
		*into = next
		into.Counts.Evaluations = 1
		into.Trace.DimensionIdentityDigest = ""
		into.AlgorithmEvaluations = mergeAlgorithmEvaluations(nil, next.AlgorithmEvaluations)
		into.AlgorithmInputs = mergeAlgorithmInputs(nil, next.AlgorithmInputs)
		into.LevelOutcomes = mergeLevelOutcomes(nil, next.LevelOutcomes)
		return
	}
	// Lines of known and of unknown time are not merged with each other
	// (the worker merges only timed ones): the time of a merged line is
	// known or not as each of its lines' was.
	into.Counts.Evaluations += EvaluationsOf(next)
	into.Counts.Records += next.Counts.Records
	into.Duration += next.Duration
	into.DurationKnown = into.DurationKnown && next.DurationKnown
	into.EvaluationRecordsKnown = into.EvaluationRecordsKnown && next.EvaluationRecordsKnown
	into.AlgorithmEvaluations = mergeAlgorithmEvaluations(into.AlgorithmEvaluations, next.AlgorithmEvaluations)
	into.AlgorithmInputs = mergeAlgorithmInputs(into.AlgorithmInputs, next.AlgorithmInputs)
	into.LevelOutcomes = mergeLevelOutcomes(into.LevelOutcomes, next.LevelOutcomes)
}

func mergeAlgorithmEvaluations(into, next []AlgorithmEvaluationFact) []AlgorithmEvaluationFact {
	for _, fact := range next {
		count := max(1, fact.Count)
		merged := false
		for index := range into {
			held := into[index]
			held.Count = fact.Count
			if held == fact {
				into[index].Count = max(1, into[index].Count) + count
				merged = true
				break
			}
		}
		if !merged {
			fact.Count = count
			into = append(into, fact)
		}
	}
	return into
}

func mergeAlgorithmInputs(into, next []AlgorithmInputFact) []AlgorithmInputFact {
	for _, fact := range next {
		count := max(1, fact.Count)
		merged := false
		for index := range into {
			held := into[index]
			held.Count = fact.Count
			if held == fact {
				into[index].Count = max(1, into[index].Count) + count
				merged = true
				break
			}
		}
		if !merged {
			fact.Count = count
			into = append(into, fact)
		}
	}
	return into
}

func mergeLevelOutcomes(into, next []LevelOutcomeFact) []LevelOutcomeFact {
	for _, fact := range next {
		merged := false
		for index := range into {
			held := into[index]
			held.Count, held.OmittedRecoveries = fact.Count, fact.OmittedRecoveries
			if held == fact {
				into[index].Count += fact.Count
				into[index].OmittedRecoveries += fact.OmittedRecoveries
				merged = true
				break
			}
		}
		if !merged {
			into = append(into, fact)
		}
	}
	return into
}

// CrossPieceFacts is what a Slot's pieces 0 read judging their splits' groups spanning pieces.
type CrossPieceFacts struct {
	Candidates int
	ByName     int
}
