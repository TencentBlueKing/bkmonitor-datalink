// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package metric

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
)

type phaseTwoMetrics struct {
	workflow                       workflowMetrics
	shortPeriod                    shortPeriodMetrics
	queryStatus                    queryStatusMetrics
	flow                           flowMetrics
	queryCodec                     queryCodecMetrics
	queryTruncation                queryTruncationMetrics
	queryUnavailable               queryUnavailableMetrics
	queryCooldown                  *prometheus.CounterVec
	slotReadiness                  slotReadinessMetrics
	slotWait                       *prometheus.HistogramVec
	slotTiming                     *prometheus.HistogramVec
	work                           *prometheus.CounterVec
	busy                           *prometheus.CounterVec
	lastProgress                   *prometheus.GaugeVec
	capacity                       *prometheus.CounterVec
	stateWriteReuse                *prometheus.CounterVec
	segmentShadow                  segmentShadowMetrics
	stateSeriesClass               *prometheus.CounterVec
	stateSeriesNotWritten          *prometheus.CounterVec
	stateSegmentMembersLeft        *prometheus.CounterVec
	stateAlreadyApplied            *prometheus.CounterVec
	stateVersionConflict           *prometheus.CounterVec
	stateSuperseded                *prometheus.CounterVec
	ownershipRefusals              *prometheus.CounterVec
	sourceObservations             *prometheus.CounterVec
	sourceRefreshes                *prometheus.CounterVec
	sourceCompiles                 *prometheus.CounterVec
	sourceReads                    *prometheus.CounterVec
	sourceRefreshBuilds            *prometheus.CounterVec
	sourceStrategiesRead           prometheus.Counter
	sourceChangeSignalAge          prometheus.Gauge
	activationFailures             *prometheus.CounterVec
	ownedQueryGroups               *prometheus.GaugeVec
	ownershipTransitions           *prometheus.CounterVec
	leaseRenewals                  *prometheus.CounterVec
	queryAdmission                 *prometheus.CounterVec
	queryDownstreamDistress        *prometheus.CounterVec
	noDataSlotPlans                *prometheus.CounterVec
	noDataAbsences                 *prometheus.CounterVec
	noDataManualCloseDropped       prometheus.Counter
	noDataManualCloseReadFailures  *prometheus.CounterVec
	targetPlanResolutions          *prometheus.CounterVec
	targetSelectorResolutions      *prometheus.CounterVec
	targetExcludedAbsentMembers    prometheus.Counter
	noDataStalls                   *prometheus.CounterVec
	noDataMemoryRefusals           *prometheus.CounterVec
	noDataMemoryWrites             *prometheus.CounterVec
	gapGuardScopeRounds            *prometheus.CounterVec
	noDataPlansSeen                prometheus.Counter
	noDataPlansByHop               *prometheus.CounterVec
	noDataMemoryReads              *prometheus.CounterVec
	noDataMemoryRenewals           *prometheus.CounterVec
	queryFreeCompletions           *prometheus.CounterVec
	executionEvidenceWrites        *prometheus.CounterVec
	poolOverReleases               *prometheus.CounterVec
	outputEventsByWireFormat       *prometheus.CounterVec
	outputEventsWithoutMessage     *prometheus.CounterVec
	outputEventsByKind             *prometheus.CounterVec
	outputEventsRejected           *prometheus.CounterVec
	outputRejectedStrategyOverflow prometheus.Counter
	outputRejectedStrategies       *boundedLabels
	frozenStateRenewals            *prometheus.CounterVec
	frozenStateCensus              *prometheus.CounterVec
	inputSeriesDiscarded           *prometheus.CounterVec
	segmentContent                 *prometheus.CounterVec
	inPlaceWaits                   *prometheus.CounterVec
	inPlaceHeldInputBytes          prometheus.Histogram
	sourceWithheldLines            *prometheus.CounterVec
	activeQGSetCount               prometheus.Gauge
	activeQGSetBytes               prometheus.Gauge
	activeQGSetRedis               *prometheus.HistogramVec
	scheduleCutoverPayload         prometheus.Gauge
	scheduleCutoverTimelineMax     prometheus.Gauge
	scheduleTimelineBytes          prometheus.Histogram
	scheduleSegmentsPruned         prometheus.Counter
	retainedShareApproaching       prometheus.Counter
	inputSlices                    *prometheus.CounterVec
	slicedSlots                    prometheus.Counter
	slotApplyWaitSeconds           prometheus.Counter
	slotLandSeconds                prometheus.Counter
	slotApplyOverlapSeconds        prometheus.Counter
	firstSeenCandidates            *prometheus.CounterVec
	sliceReadAhead                 *prometheus.CounterVec
	seriesNotEvaluated             *prometheus.CounterVec
	sliceReadAheadYields           *prometheus.CounterVec
	windowZeroBoundCuts            *prometheus.CounterVec
	windowAccountingClamped        *prometheus.CounterVec
	sliceReadAheadWaits            *prometheus.CounterVec
	sliceReadAheadWaitSeconds      prometheus.Counter
	sliceReadsInFlight             prometheus.Histogram
	sliceReadAheadWaitingSeconds   prometheus.Counter
	inputSliceTimeouts             *prometheus.CounterVec
	inputSliceTimeoutDeepening     prometheus.Histogram
	inputSliceConsumers            *prometheus.CounterVec
	inputSliceValues               *prometheus.CounterVec
	inputSliceValuesSeconds        prometheus.Histogram
	inputSliceShapes               *prometheus.CounterVec
	noDataStagesAhead              *prometheus.CounterVec
	noDataGroupsStagedAhead        prometheus.Counter
	noDataStageAheadDiffers        *prometheus.CounterVec
	schedulePruneSkipped           *prometheus.CounterVec
	scheduleCutoverDuration        *prometheus.HistogramVec
	scheduleCutovers               *prometheus.CounterVec
	replayExpiries                 *prometheus.CounterVec
	replayTakeovers                *prometheus.CounterVec
	slotDiversions                 *prometheus.CounterVec
	rangeGateDecisions             *prometheus.CounterVec
	statePreflights                *prometheus.CounterVec
	stateAdmissions                *prometheus.CounterVec
	scheduleCutoverQueryGroups     *prometheus.CounterVec
	scheduleCutoverReadHoldLinks   *prometheus.CounterVec
	fleetOverdueEpisodes           *prometheus.CounterVec
	fleetRestoreUnread             *prometheus.CounterVec
	scheduleCutoverTimelinesRead   prometheus.Gauge
	// The last successful cutover's exact duration, set with its payload and
	// timelines read so the three describe one cutover; the first
	// successful cutover of this process, which reads every timeline, kept
	// apart and never overwritten; every successful cutover's payload as a
	// distribution. See observeScheduleCutover.
	scheduleCutoverFirstDuration  prometheus.Gauge
	scheduleCutoverFirstTimelines prometheus.Gauge
	// scheduleCutoverFirstSeen is a pointer: the metrics are passed by value,
	// and a flag copied with them would never stay set.
	scheduleCutoverFirstSeen        *atomic.Bool
	queryFailures                   *prometheus.CounterVec
	objectCatalogObjects            *prometheus.CounterVec
	catalogRenewals                 *prometheus.CounterVec
	objectCatalogRedis              *prometheus.HistogramVec
	objectCatalogManifestBytes      prometheus.Gauge
	objectCatalogWrittenBytes       *prometheus.CounterVec
	objectReads                     *prometheus.CounterVec
	stateGenerationSkew             *prometheus.CounterVec
	stateCarry                      *prometheus.CounterVec
	undrainedDrainingQueryGroups    *loadedGauge
	drainingCursorPrunedQueryGroups *loadedGauge
	rebalancePlannedMoves           *loadedGauge
	shardUnawareReadyReplicas       *loadedGauge
	segmentSkipAsked                *loadedGauge
	segmentSkipHeld                 *loadedGauge
	segmentSkipUnawareReplicas      *loadedGauge
	rebalanceGap                    *loadedGauge
	assignmentMoves                 *prometheus.CounterVec
	byteOverloadedWorkers           *loadedGauge
	byteMostLoadedShare             *loadedGauge
	byteUnreadGroups                *loadedGauge
	placementUnfit                  prometheus.Counter
	rebalancePaused                 *prometheus.CounterVec
	controlReadRoundTrips           *prometheus.CounterVec
	controlReadKeys                 *prometheus.CounterVec
	controlRecordReads              *prometheus.CounterVec
	controlRecordMismatches         *prometheus.CounterVec
	controlRecordConflicts          *prometheus.CounterVec
	controlReadDuration             *prometheus.HistogramVec
	assignmentIndexStaleRounds      *loadedGauge
	assignmentIndexWrites           *prometheus.CounterVec
	assignmentSweeps                *prometheus.CounterVec
	assignmentSweepScanPages        prometheus.Counter
	assignmentIndexReads            *prometheus.CounterVec
	assignmentIndexConfirm          *prometheus.CounterVec
	assignmentRecordReads           *prometheus.CounterVec
	scheduleCursorAdvances          *prometheus.CounterVec
	activationHeldQueryGroups       *loadedGauge
	activationHeldAgeSecondsMax     *loadedGauge
	algorithmEvaluations            *prometheus.CounterVec
	recoveryBeside                  *prometheus.CounterVec
	recoveryWithheld                *prometheus.CounterVec
	multiDetectRecoveryHeld         *prometheus.CounterVec
	realtimePartialUnavailable      prometheus.Counter
	realtimeEarlyMismatches         *prometheus.CounterVec
	realtimeEarlyCompared           *prometheus.CounterVec
	realtimeEarlyPoints             *prometheus.CounterVec
	realtimeEarlyBatches            prometheus.Counter
	realtimeEarlyFailures           *prometheus.CounterVec
	realtimeHolds                   *prometheus.CounterVec
	realtimePeriodCloses            *prometheus.CounterVec
	realtimeChannelReads            *prometheus.CounterVec
	realtimeEarlySlotReads          *prometheus.CounterVec
	realtimeLatency                 *prometheus.HistogramVec
	realtimeLatencyClockSkews       *prometheus.CounterVec
	realtimePartialPeriods          *prometheus.CounterVec
	realtimePoints                  *prometheus.CounterVec
	realtimeCatchUps                *prometheus.CounterVec
	realtimeCoverageGaps            prometheus.Counter
	realtimeRefreshes               *prometheus.CounterVec
	realtimeSaltWidened             *prometheus.CounterVec
	realtimeDecodeFallbacks         *prometheus.CounterVec
	realtimeDecodeFailingTopics     prometheus.Gauge
	realtimeSlotsRefused            *prometheus.CounterVec
	realtimeVMReads                 *prometheus.CounterVec
	realtimeVMReadFailures          *prometheus.CounterVec
	realtimeIdentityChecks          *prometheus.CounterVec
	realtimeRouteSwitches           *prometheus.CounterVec
	realtimePieceSplits             *prometheus.CounterVec
	realtimeSaltGroups              prometheus.Gauge
	realtimeSaltHeld                *prometheus.GaugeVec
	realtimeSaltEntered             prometheus.Counter
	realtimeSaltLeft                *prometheus.CounterVec
	realtimeSaltAcksWrites          *prometheus.CounterVec
	realtimeMetricFieldsOmitted     *prometheus.CounterVec
	realtimeSeriesPlanReads         *prometheus.CounterVec
	realtimePieceInherited          *prometheus.CounterVec
	realtimePieceNoDataCross        *prometheus.CounterVec
	realtimePieceCrossBehind        prometheus.Counter
	saltSwitchoverReads             *prometheus.CounterVec
	saltSwitchoverRounds            *prometheus.CounterVec
	sourceStrategiesRemoved         *prometheus.CounterVec
	sourceDepartedMarkLookups       *prometheus.CounterVec
	realtimePieceCrossConfirmations *prometheus.CounterVec
	realtimePieceConsumedReads      *prometheus.CounterVec
	multiDetectUndecided            *prometheus.CounterVec
	noDataEnd                       *prometheus.CounterVec
	levelAbnormal                   *prometheus.CounterVec
	historyCoverageRejected         *prometheus.CounterVec
	historyCoverageUnsummarised     *prometheus.CounterVec
	levelOutcomes                   *prometheus.CounterVec
	openAlertGate                   *prometheus.CounterVec
	activeCopy                      *activeCopyCollector
	realtimeCrosscheck              *realtimeCrosscheckCollector
	realtimeInput                   *realtimeInputCollector
	fleetTracker                    *fleetTrackerCollector
	effectiveTimeRefresh            *effectiveTimeRefreshCollector
	activationRebuild               *activationRebuildCollector
	timelineRepair                  *timelineRepairCollector
	activationSkippedTimelines      *activationSkippedTimelinesCollector
	timelineUnreadableReports       prometheus.Counter
	activationHeader                *activationHeaderCollector
	activationBlocked               *activationBlockedCollector
	liveReserve                     *liveReserveCollector
	slotDiverting                   *slotDivertingCollector
	outputUnwritten                 *outputUnwrittenCollector
	roundMemory                     *roundMemoryCollector
	stateSeriesHeld                 *stateSeriesHeldCollector
	targetGroup                     *targetGroupCollector
	cmdbTenants                     *cmdbTenantCollector
	historyStore                    *historyStoreCollector
	effectiveClose                  *effectiveCloseCollector
	logLines                        *logLinesCollector
	observerPanics                  *observerPanicsCollector
	absentClose                     *absentCloseCollector
	editClose                       *editCloseCollector
	noDataCloseAPI                  *outcomeCounterCollector
	linkdFilterClose                *outcomeCounterCollector
	openEpisodeRecord               *outcomeCounterCollector
	openEpisodeGate                 *outcomeCounterCollector
	newOpens                        *outcomeCounterCollector
	frontRefused                    *outcomeCounterCollector
	processMemory                   *processMemoryCollector
	strategyScopeClose              *outcomeCounterCollector
	targetScopeClose                *targetScopeCloseCollector
	controlSourceRounds             *prometheus.CounterVec
	apmCarried                      *prometheus.CounterVec
	apmCarriedBytes                 *prometheus.HistogramVec
	sourceLivenessChecks            *prometheus.CounterVec
	sourceLivenessSeconds           *prometheus.HistogramVec
	sourceLivenessDeferred          prometheus.Counter
	sourceLivenessEvicted           prometheus.Counter
	sourceLivenessHeldEvicted       prometheus.Counter
	strategiesReturnedAfterRemoval  prometheus.Counter
	queryCooldownSaves              *prometheus.CounterVec
	controlFactsWrites              *prometheus.CounterVec
	planCarriesReads                *prometheus.CounterVec
	planSegmentsReads               *prometheus.CounterVec
	linkdFilterCloseRequests        *prometheus.HistogramVec
	queryCooldownLoads              *prometheus.CounterVec
	eventBusinessAttribution        *prometheus.CounterVec
	detectionSnapshots              *prometheus.CounterVec
	detectionSnapshotStates         *prometheus.CounterVec
	diagnosticRedisFailures         *prometheus.CounterVec
	diagnosticRedisDialRetries      *prometheus.CounterVec
	leaderForward                   *prometheus.HistogramVec
	controlSourceRetainedStale      prometheus.Counter
	controlSourceLastGoodIdentity   prometheus.Counter
	controlSource                   *controlSourceCollector
	leaderRound                     *leaderRoundCollector
	lookback                        *lookbackCollector
	platformSettings                *platformSettingsCollector
	redisCalls                      redisCallMetrics
	redisHealth                     *redisClientHealthBook
	redisFailureListeners           *redisFailureListeners
	controlCache                    *controlCacheCollector
	dispatchRotation                *dispatchRotationCollector
	localView                       *localViewCollector
	viewStream                      *viewStreamCollector
	viewClient                      *viewClientCollector
	legacyPodCache                  *prometheus.CounterVec
	redisPool                       *redisPoolCollector
	renewalGate                     *renewalGateCollector
	stateCache                      *stateCacheCollector
	stateWitness                    *stateWitnessCollector
	stateRedisReads                 *stateRedisReadsCollector
	canonicalEncoding               *canonicalEncodingCollector
	datasetRecordIDs                *datasetRecordIDCollector
	algorithmInputs                 *prometheus.CounterVec
	seriesAdmission                 *prometheus.CounterVec
	cmdbAddressDiffers              *prometheus.CounterVec
	cmdbPlacedByHostID              *prometheus.CounterVec
	cmdbIndexHosts                  prometheus.Gauge
	cmdbIndexServiceInstances       prometheus.Gauge
	cmdbIndexBusinessMappings       *prometheus.GaugeVec
	cmdbIndexRecordsRefused         *prometheus.GaugeVec
	fleetSnapshotBytes              prometheus.Gauge
	fleetViewSnapshotLoads          prometheus.Counter
	fleetViewSnapshotBytes          prometheus.Counter
	fleetSummaryBytes               prometheus.Gauge
	fleetViewSummaryLoads           prometheus.Counter
	fleetViewSummaryBytes           prometheus.Counter
	fleetViewOwnedLoads             prometheus.Counter
	fleetViewOwnedBytes             prometheus.Counter
	retainedPeakCensusGroups        prometheus.Gauge
	retainedPeakCensusOverflow      prometheus.Gauge
	hostDisableMonitorStates        prometheus.Gauge
	unmappedSeverity                *prometheus.CounterVec
	cmdbIndexAge                    *prometheus.GaugeVec
	cmdbIndexPublish                *prometheus.GaugeVec
	cmdbIndexDegraded               *prometheus.GaugeVec
	cmdbIndexReads                  *prometheus.CounterVec
	cmdbIndexReadReasons            *prometheus.CounterVec
	dueIndex                        dueIndexMetrics
	handover                        handoverMetrics
	slotProgress                    slotProgressMetrics
	missedRounds                    missedRoundsMetrics
	sreActions                      *sreActionMetrics
	cliAuth                         *cliAuthMetrics
	controlFacts                    controlFactsMetrics
	traceExport                     traceExportMetrics
	startupDependencyWaits          *prometheus.CounterVec
	liveness                        *livenessCollector
	// catalogComposition reports what the Catalog the leader last built is
	// made of; see catalog_composition.go.
	catalogComposition *catalogCompositionCollector
}

var activeQGSetDurationBuckets = []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 30}

// scheduleCutoverDurationBuckets are the Active Set buckets with 10 and 20
// seconds between 5 and 30: a leader's first cutover reads every timeline
// and lands there, and "under 30 seconds" could not tell a change of it.
var scheduleCutoverDurationBuckets = []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 20, 30}

// leaderForwardBuckets resolve the forward's own bounds: two seconds for a
// strategy's standing, two and a half for a diagnosis page.
var leaderForwardBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 2.5, 5}

// LeaderForwardRoutes and LeaderForwardResults are the closed label values
// of leader_forward_duration_seconds; anything else is recorded as the
// route or result "other" would be, which is not at all.
var (
	LeaderForwardRoutes  = []string{"strategy", "diagnosis", "directory", "absent"}
	LeaderForwardResults = []string{"answered", "timeout", "refused", "error", "no_leader", "canceled", "self"}
)

// controlReadDurationBuckets spans a single pipelined batch on a healthy
// link through a reconcile round that is in trouble. The lower buckets are
// where a batched read belongs; the upper ones exist so a round that went
// back to waiting per Query Group is visible as a shape rather than as one
// saturated top bucket.
var controlReadDurationBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// ControlReadKinds is every value the control-read label takes.
//
// Published so the series budget is derived from the same list the families
// are pre-created from. A bound written out by hand beside a list is a second
// derivation of one fact, and the two drift the first time a third read is
// added: the budget test keeps passing against the number somebody typed.
var ControlReadKinds = []string{"assignment", "registry"}

// Timeline sizes from one Segment (about a kilobyte) up past the sizes that
// made a publication cutover exceed the Redis write timeout.
var scheduleTimelineBytesBuckets = []float64{1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216}

// inPlaceHeldInputBytesBuckets reach the retained-bytes budget's default (256
// MiB): one Slot holding near that much while it waits is the case to see.
var inPlaceHeldInputBytesBuckets = []float64{1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864, 268435456}

var phaseTwoBusyStages = []string{"query", "evaluation", "event", "state", "progress", "other"}

var phaseTwoWorkKinds = []string{
	"physical_query", "record", "plan_record", "level_result", "slot",
	"event_ack", "state_load", "state_apply", "progress_commit",
}

var phaseTwoProgressKinds = []string{
	"query_completed", "evaluation_completed", "event_acked", "state_applied", "progress_committed",
}

// phaseTwoBudgets is derived from the one list rather than repeating it. A
// budget added there but not here would be a rejection label the metric refuses
// to publish, which reads as "that budget never rejected anything".
var phaseTwoBudgets = func() []string {
	budgets := observability.CapacityBudgets()
	names := make([]string, 0, len(budgets)+1)
	for _, budget := range budgets {
		names = append(names, string(budget))
	}
	return append(names, string(observability.CapacityBudgetOther))
}()

// phaseTwoCapacityResults is the closed vocabulary of capacity_transition_total:
// admitted is a Slot that completed holding the budget, rejected a refusal.
var phaseTwoCapacityResults = []string{"admitted", "rejected"}

var phaseTwoSourceResults = []string{"degraded", "recovered"}

// sourceCompileResults is the closed vocabulary of how a refresh round
// obtained each strategy's compilation.
var sourceCompileResults = []string{"compiled", "reused"}

var phaseTwoReadyQueueKinds = []string{"normal", "recovery"}

var phaseTwoQueryInflightKinds = []string{"normal", "retry", "replay", "probe"}

// QueryPermitKindLookback is the lookback's column in the permit readings:
// the one name the source that fills it and the collector that publishes it
// both use, so the two cannot spell it differently.
const QueryPermitKindLookback = "lookback"

// QueryPermitKindMissed is the same of the reads of missed rounds, and their
// queue's in the waiting reading.
const QueryPermitKindMissed = "missed"

// phaseTwoQueryPermitKinds are the holders of a query permit: every operation,
// and the lookback and the reads of missed rounds, which borrow permits from
// the same pool without being an operation or passing admission. The permit
// readings carry them so the pool's occupancy adds up and a reader can tell
// how much of it re-reads take.
var phaseTwoQueryPermitKinds = append(append([]string(nil), phaseTwoQueryInflightKinds...), QueryPermitKindLookback, QueryPermitKindMissed)

var phaseTwoQueryAdmissionResults = []observability.Result{
	observability.ResultStarted,
	observability.ResultSuccess,
	observability.ResultFailed,
	observability.ResultPaused,
	observability.ResultTimeout,
}

var phaseTwoOwnershipTransitions = []observability.Stage{
	observability.StageAssignmentAcquired,
	observability.StageAssignmentLost,
	observability.StageTakeoverStarted,
	observability.StageTakeoverCompleted,
	observability.StageFenceChecked,
}

func newPhaseTwoMetrics() phaseTwoMetrics {
	metrics := phaseTwoMetrics{
		work: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_work_total",
			Help: "Bounded phase-two worker business work by stable work kind.",
		}, []string{"work_kind"}),
		busy: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_busy_seconds_total",
			Help: "Phase-two worker busy time by coarse workflow stage.",
		}, []string{"stage"}),
		lastProgress: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Subsystem: metricSubsystem, Name: "last_progress_timestamp_seconds",
			Help: "Unix timestamp of the latest successful phase-two completion boundary.",
		}, []string{"kind"}),
		capacity: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "capacity_transition_total",
			Help: "Capacity outcomes by budget, counted process-wide. rejected is one refusal - the pool, the " +
				"share or a per-Slot cap - as its resource line reports it, whatever Slot it refused. admitted is " +
				"one Slot that completed holding something of the budget: a Slot is counted once per budget it " +
				"reserved, at its completion, so rejected over admitted plus rejected is the share of Slots " +
				"refused at that budget. What the pool holds now is capacity_reserved; which Slot held what is " +
				"the slot_budget_usage of its slot_completed line.",
		}, []string{"budget", "result"}),
		stateSeriesClass: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_series_class_total",
			Help: "Runtime State mutations classified for writing, by what their series decided this round, " +
				"one per mutation per attempt, counted before the round's stable segments leave any out and " +
				"before admission, where state_write_reuse_total counts them, so the two " +
				"families sum alike. Both are reported at the attempt's census, so an attempt whose census was " +
				"never reported - a Slot still running when its process stopped - is in neither. " +
				"Each Level is classed from its own result and windows, never from the " +
				"Level metadata the stored record keeps: transition decided ABNORMAL; a RECOVERY is classed as a " +
				"NORMAL is, since the recovery walk decides one on every quiet series and the round that ends an " +
				"alert is not told apart from the rounds after it. counting_recovery decided NORMAL while its " +
				"recovery walk stopped on a window that still meets the trigger, or withheld a due recovery with " +
				"anomalies still read, so its alert is open by its own windows; counting_trigger holds an anomaly " +
				"in a position its trigger window or recovery walk read and no window meeting the trigger; " +
				"gapped and warming decided nothing on an incomplete history; other decided nothing for any other " +
				"reason, outside its effective time or on an unavailable fact; stable_normal holds no anomaly in " +
				"any position it read, the line a series whose window need not be written is drawn by. A series " +
				"takes the highest of its Levels, in the order transition, counting_recovery, " +
				"counting_trigger, gapped, warming, other, stable_normal, and of its records when one Slot " +
				"read several, so it is stable_normal only when every Level of every record is. series=no_data " +
				"is a synthetic no-data series, classed by its no-data Level alone. Per attempt the family sums " +
				"to worker_frozen_state_census_total{stage=written} plus state_series_not_written_total, all " +
				"three reported in one observation, an attempt that failed included: a minute's three " +
				"increments reconcile exactly.",
		}, []string{"class", "series"}),
		stateSegmentMembersLeft: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_segment_members_left_total",
			Help: "Runtime State mutations the segment skip left unwritten - open members of their Plan's stable segments, " +
				"steady, normal and quiet on the grid - by the family of the Plan's series they were left in: real, its " +
				"real series; no_data, the synthetic series of its no-data view in segments of their own. The two sum to " +
				"state_series_not_written_total{reason=\"segment_member_skipped\"}, counted on the same observation. " +
				"A family's skip share is members_left{family} over state_series_class_total{series=family}: what the " +
				"skip saved that family's writes. Both cells exist from the start.",
		}, []string{"family"}),
		stateSeriesNotWritten: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_series_not_written_total",
			Help: "Runtime State mutations classified for writing (state_series_class_total) that their attempt " +
				"did not write, by why: the exit they left at, or the skip. output_withheld is a Plan whose output did not start " +
				"or did not land - a lease too short for a batch, a refusal decided in this process, an " +
				"acknowledgement unknown - so none of its State was written; output_partial is a series whose " +
				"events the sink would not represent; state_admission_rejected is a mutation the State " +
				"admission refused by name; state_apply_failed is a write the store failed or refused; " +
				"segment_member_skipped is not an exit but the skip (014 B3 stage 3): an open member of its Plan's " +
				"stable segments, steady, normal and quiet on the grid, its State left as it was and read through " +
				"the segment - on by default, held while a ready worker does not declare it, stopped by the " +
				"Control's phase_two.control.segment_skip: false. A member left is left before admission: not " +
				"encoded, not reserved, not written; its new record meets admission in the round that writes it " +
				"again, at the latest its Plan's next sampled round, a day at most, when every member is written; " +
				"slot_failed is the rest the attempt admitted when it ended with an error by any other exit, " +
				"its own Plan's or a later one's; unaccounted stays zero, each non-zero attempt saying so on a " +
				"line with reason internal_unknown: admitted mutations no named exit counted on an attempt that " +
				"completed, after which the classes sum to written plus this family again, or more counted than " +
				"admitted, by the difference, when they cannot - the census itself counted wrong. Otherwise the " +
				"classes sum to written plus this family, per attempt.",
		}, []string{"reason"}),
		segmentShadow: newSegmentShadowMetrics(),
		stateWriteReuse: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_write_reuse_total",
			Help: "Runtime State mutations classified for writing, by how much of what the write carries was " +
				"already stored, reported with state_series_class_total at the attempt's census. Nothing is skipped: this measures what a skip could save before the write " +
				"path changes. identical is the whole blob reproduced; decision_stable is a series that " +
				"decided stable_normal this round (state_series_class_total) with its Level state and series " +
				"guard unchanged but for the processed event time, which advances every round: the upper " +
				"bound of what a path leaving steady series unwritten could skip, judged by the decision, and " +
				"always a subset of stable_normal - what such a path does about the processed event time it " +
				"no longer writes is that path's to settle. Before this read the decision it compared the " +
				"processed event time too and never held, so every earlier reading of it is zero for that " +
				"reason. changed is everything else that was compared; unobserved is a key with nothing stored yet, kept " +
				"apart so a starting worker's warm-up does not depress the others. Read the classes " +
				"separately: identical and decision_stable are what two different changes could save and do " +
				"not add up. Their sum is the population classified for writing, so every class zero with a zero sum " +
				"means the classifier never ran rather than that nothing was reusable. stored says what was " +
				"held when the comparison was made, because a series that keeps recovering and one that " +
				"never leaves history warming are both steady and both pay a write every round, but reach " +
				"it through different branches; averaged together the rate describes neither. The population is " +
				"State mutations classified for writing, one per mutation per round, and not Redis commands: " +
				"a storage-layer retry reissues a command without a new admission, and a request with " +
				"repeated keys leaves the pipeline for the sequential path. So a saving estimated by " +
				"multiplying a rate from here by a Redis command total mixes two populations. The " +
				"conversion is not assumed to be one: it is this family's sum over a window against the " +
				"pipelined evalsha count over the same window, and it has to be measured before it is used.",
		}, []string{"class", "stored"}),
		stateAlreadyApplied: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_already_applied_total",
			Help: "Runtime State mutations found already on disk, by where that was decided and how. " +
				"site: preflight is the view the Slot loaded before evaluating, apply is the bytes the CAS " +
				"met when it tried to write. kind: stable is the ordinary retry that read the stored " +
				"revision and found its own statement there; revision_skew is the same statement -- same " +
				"ApplyVersion, same digest -- found at a revision the mutation did not expect, which is a " +
				"write that landed while its reply was lost or was sent twice, and which used to be " +
				"classified STATE_VERSION_CONFLICT and send the Slot into a retry that could not succeed. " +
				"revision_skew is the only reading that says whether such re-sends happen in production: " +
				"non-zero and aligned with conflict bursts confirms the mechanism, a steady zero says " +
				"something else writes the key. Every pair is published at zero so absent and zero read " +
				"apart. Population is mutations, not Redis commands.",
		}, []string{"site", "kind"}),
		stateVersionConflict: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_version_conflict_total",
			Help: "Runtime State mutations refused STATE_VERSION_CONFLICT, by where that was decided and which " +
				"comparison refused them. site: preflight is the view the Slot loaded before evaluating, apply " +
				"is the bytes the write met. kind: missing is a key the mutation expected at a revision and did " +
				"not find, which is what a TTL that ran out between the Slot's read and its write leaves -- the " +
				"retry then reads missing, expects nothing and succeeds, so this kind rising alone is the key's " +
				"lifetime against the Slot's duration and not a competing writer; revision_moved is a key another " +
				"write advanced after the read; revision_reset is a key found below the revision expected, gone " +
				"and written fresh since the read; same_version_other_statement is the expected revision holding " +
				"this window's ApplyVersion with a different digest, two evaluations of one window that " +
				"disagree; version_incomparable is a view that reached the comparison without an ordering; " +
				"other is a store that refused without saying which. The status alone reads the same for all of " +
				"them and each points at a different fix. Every pair is published at zero so absent and zero " +
				"read apart. Population is mutations, not Redis commands.",
		}, []string{"site", "kind"}),
		stateSuperseded: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "state_superseded_total",
			Help: "What a Slot did not write because a later Slot had already written it, by site and the Slot's " +
				"operation. site: state is a series whose Runtime State is a later Slot's -- it compared " +
				"PERSISTED_NEWER and its evaluation time is after this Slot's -- so it was not evaluated, sent " +
				"nothing and wrote nothing, and the rest of the Slot went on; gap is a Plan gap marker a later " +
				"Slot wrote, left as it was. These used to be refused as STATE_STALE_VERSION or " +
				"GAP_APPLY_STALE_VERSION and retried until the replay expired. Non-zero says the store went " +
				"back behind Progress -- a Redis failover that lost a Slot's tail while the next Slot ran on " +
				"what was left -- or a replay crossed a later write: read operation=normal against the time of " +
				"a failover. A newer state apply epoch at a time not after the Slot's is not counted here; it " +
				"is still refused. Every pair is published at zero.",
		}, []string{"site", "operation"}),
		sourceObservations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "source_observation_total",
			Help: "Phase-two source health episode transitions by bounded source, result and reason class.",
		}, []string{"source_kind", "result", "reason_class"}),
		sourceRefreshes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "source_refresh_total",
			Help: "Phase-two source refresh outcomes by fixed status.",
		}, []string{"status"}),
		sourceReads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "source_read_total",
			Help: "Source refresh rounds by whether they read the strategy documents (full) or reused the previous " +
				"round's observation (skipped), and why: the change signal or active set moved (changed), the previous " +
				"round did not end unchanged (pending), the periodic bound on unsignalled changes passed (periodic), " +
				"the source offered no change signal (missing), or the process remembered no earlier read (elected).",
		}, []string{"mode", "reason"}),
		sourceRefreshBuilds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "source_refresh_build_total",
			Help: "Source refresh rounds by whether they built their Catalog (rebuilt) or published the previous " +
				"round's again because nothing it was built from had moved (reused): a skipped read, the same round " +
				"key, no absence grace ending, and the activation still at that Catalog. On a steady leader almost every " +
				"round is reused; the periodic full read always rebuilds.",
		}, []string{"build"}),
		sourceCompiles: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "source_compile_total",
			Help: "Strategies a source refresh round asked the compiler about, by whether they were compiled " +
				"or taken from an earlier round's compilation of the same document; the two add up to the " +
				"strategies of the round, and a round whose source did not change is all reused.",
		}, []string{"result"}),
		activationFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "activation_failure_total",
			Help: "Control activation failures by fixed stage and class.",
		}, []string{"activation_failure_stage", "activation_failure_class"}),
		ownedQueryGroups: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Subsystem: metricSubsystem, Name: "worker_owned_query_groups",
			Help: "Query groups currently owned by this complete worker role.",
		}, []string{"worker_role"}),
		ownershipTransitions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "ownership_transition_total",
			Help: "Ownership lifecycle transitions by bounded transition, result and reason class.",
		}, []string{"transition", "result", "reason_class"}),
		leaseRenewals: newLeaseRenewals(),
		ownershipRefusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "ownership_refusals_total",
			Help: "Refusals the ownership store answered, by which of its four words and where it was met. " +
				"refusal: OWNERSHIP_STALE_FENCE (the fence's epoch, token or deadline no longer match the lease), " +
				"OWNERSHIP_NOT_DESIRED (the assignment names another worker), OWNERSHIP_LEASE_BUSY (another " +
				"owner holds the lease), CONTENT_SCOPE_MOVED (the content scope a write was fenced against has " +
				"moved while the lease is live; at renewal, the lease ran out at a content switch because the " +
				"holder was still on the old content when the change fell due). site: admission is the " +
				"side-effect admission check before a Slot's writes, state_apply the fenced State write itself, " +
				"lease the worker's acquire, release and takeover, renewal the renewal of a Query Group's or the " +
				"control leader's lease, control the control " +
				"leader's assignment writes. Every pair is created at startup, so a zero is never happened and " +
				"not an absent series. A content change reads as follows: a holder already on the new content " +
				"when the change falls due keeps its lease across it and nothing here moves; one still on the " +
				"old content reads renewal CONTENT_SCOPE_MOVED once as its lease runs out at the switch, and " +
				"takes the Query Group again on the new content at the next reconcile; a write still fenced " +
				"against the old scope after the switch reads state_apply CONTENT_SCOPE_MOVED. Counted once per " +
				"observation, not per key: a fenced batch refused as a whole is one.",
		}, []string{"site", "refusal"}),
		targetPlanResolutions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "target_plan_resolution_total",
			Help: "Target plans resolved, once per Plan per Slot, by the composed state the admission filter and " +
				"the absence judgement both read: Complete is every selector answered and every member validated; " +
				"Incomplete is every selector answered with members dropped in validation, so the records of the kept " +
				"members are admitted and absence is not judged; Unavailable is at least one selector that could not " +
				"be resolved, so the other selectors' members are admitted and absence is not judged. A rising " +
				"Unavailable with a steady Complete is one Plan's selector, not the caches.",
		}, []string{"state"}),
		targetSelectorResolutions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "target_selector_resolutions_total",
			Help: "Selectors of target plans resolved, once per selector per Plan per Slot, by kind, state and the " +
				"closed reason: key_missing, json_invalid, " +
				"structure_invalid, model_mismatch, read_failed, stale, index_unavailable, node_missing, " +
				"node_in_other_business, members_dropped, source_unwired, model_representation_unresolved, " +
				"tenant_mismatch, address_unresolved, address_ambiguous, index_incomplete, excluded_absent. OKEmpty " +
				"with node_missing is a topology reference to a node the topology cache does not list; OKEmpty with " +
				"node_in_other_business is one whose node is listed but hosts machines under another business only; " +
				"static Unavailable with model_representation_unresolved is a model_inst_id plan whose members the " +
				"host cache knows no host for - a non-host model without a model_match, or a host cache without the " +
				"canonical identity on its records. A group whose writer states member_list [] is OKEmpty. The last three are ip_cloud plans: " +
				"tenant_mismatch is a referenced group of another tenant, address_unresolved a selector none of " +
				"whose hosts has an address inside the plan's tenant yet, address_ambiguous members left out " +
				"because another host of the tenant shares their address (on an exclude, OK: the shared address is " +
				"excluded, and with it every host at it). An unavailable exclusion blocks the whole " +
				"target; excluded_absent is a normal no-op from a complete host snapshot.",
		}, []string{"kind", "state", "reason"}),
		targetExcludedAbsentMembers: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "target_excluded_absent_members_total",
			Help: "Excluded members absent from a complete current host snapshot, counted per member per Plan per Slot. " +
				"These exclusions are normal no-ops and do not make the target unavailable.",
		}),
		noDataSlotPlans: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_no_data_slot_plans_total",
			Help: "Plans that detect no-data, counted once per Slot by what happened to that detection. " +
				"The outcomes partition: every such Plan lands on exactly one every Slot, so their sum is " +
				"the no-data Plans this worker evaluated. EVALUATED is the only one that judged absence; " +
				"SKIPPED_QUERY_NOT_FULL, SKIPPED_ANSWER_TRUNCATED and SKIPPED_REALTIME_READ_SHORT still judge the groups that arrived " +
				"present, and judge no group absent. " +
				"The others are different kinds of not judging and must be read apart, because once " +
				"the round is over they look identical. Among them: SKIPPED_QUERY_NOT_FULL is a query that did not " +
				"cover the period and resolves itself next round; SKIPPED_MEMORY_UNREADABLE is a record " +
				"written by a newer build, which lasts as long as a rollback does; " +
				"SKIPPED_SLOT_BUDGET is the Slot being unable to carry the work, which does not resolve " +
				"on its own - a history roster only grows, so a Plan that did not fit this round does " +
				"not fit the next one either, and a steady zero on it is the expected reading; and " +
				"SKIPPED_ANSWER_TRUNCATED is an answer the query service may have cut at its group cap " +
				"(uq_answer_truncated_total), which lasts as long as the strategy's groups stay at the cap; and " +
				"SKIPPED_REALTIME_CHANNEL_PENDING is a Plan read from a realtime input whose channel has not taken effect " +
				"for its item, or whose channel record could not be read: its points are judged, nothing of its no-data " +
				"is - no group judged absent or present, its memory left as it was - and it lasts from an item's switch " +
				"to the realtime path until its channel's applied_at and 90 s, which a filter_rules change moves on. " +
				"SKIPPED_REALTIME_READ_SHORT is a Plan whose realtime channel could not be read, its period read from the query " +
				"service short of the series the group has: at most five periods of an outage, the period asked for again after. " +
				"SKIPPED_PIECE_UNSUPPORTED is a piece of a split strategy on a worker that does not judge absence across a split strategy's pieces: its points are judged, nothing of its no-data is, and since the Leader places such a piece only on a worker that does, a non-zero is one placed here all the same - by an older Leader, or in the round before the placement moves a piece whose strategy turned no-data on. " +
				"Any non-zero on SKIPPED_SLOT_BUDGET or SKIPPED_ANSWER_TRUNCATED is worth acting on; " +
				"SKIPPED_REALTIME_CHANNEL_PENDING past a few minutes is a channel that is not applying. " +
				"Every outcome's label is created at startup so a zero can " +
				"be told from a label nothing ever wrote. " +
				"Read the fleet's sum over every outcome over a minute against the leader's " +
				"sum(catalog_no_data_plans) times the Slots in that minute: they are the same Plans " +
				"counted at the two ends of the publication, so the two should agree. Every outcome at zero " +
				"while the leader reports Plans is what a Plan losing its no-data section between the " +
				"leader and the worker looks like, and it looks like nothing else: the Plans still " +
				"execute, nothing fails, and every label here reads as a computed zero.",
		}, []string{"outcome"}),
		noDataManualCloseDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_no_data_manual_close_dropped_total",
			Help: "No-data alerts the output check held back because a user closed their absence while the round " +
				"that produced them ran (decision-024). One per alert not sent; the round after applies the close " +
				"to the memory and counts it as worker_no_data_absences_total{outcome=\"manual_closed\"}.",
		}),
		noDataManualCloseReadFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_no_data_manual_close_read_failures_total",
			Help: "Reads of a strategy's manual closes (decision-024) that failed, by where. memory_load is a " +
				"Plan's no-data memory read whose closes could not be: the round ran on its memory without them. " +
				"output_check is a batch sent unchecked. Both fail open - an alert nobody closed is never held " +
				"back over a failed read - and a close missed by one is applied by the next round that reads it. " +
				"Both labels are created at startup.",
		}, []string{"site"}),
		noDataAbsences: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_no_data_absences_total",
			Help: "Groups of the Plans that detect no-data, summed over every Slot that judged them, by what " +
				"the round counted each group as. expected is the roster's size and present what arrived; " +
				"absent is the groups tracked and reported absent this round; unavailable the groups a round " +
				"that did not see the whole period could not judge; dropped the series whose dimensions did " +
				"not match the item. expired is the absences the tracking horizon stopped this round and " +
				"suppressed the groups the round met already stopped -- the standing size of what the horizon " +
				"holds down and of what manual closes hold down. manual_closed is the absences a round stopped " +
				"because a user closed their alert by hand (decision-024); each is in suppressed from the next " +
				"round on unless its history roster forgot it. Read expired and suppressed against each other: " +
				"expired moving is the horizon acting, " +
				"suppressed is what it has acted on and is still holding; a deployment that switched the " +
				"horizon on and reads zero on both has a horizon nothing reached. Both are counted where each " +
				"group is decided, never by differencing one round's memory against the last, so the round " +
				"that failed to load its memory does not read as a quiet one. Every label is created at " +
				"startup so a zero can be told from a label nothing ever wrote. Read absent + expired + " +
				"suppressed against the fleet page's per-object line, which carries the same counts per " +
				"Plan for the round it last decided.",
		}, []string{"outcome"}),
		noDataPlansSeen: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_no_data_plans_seen_total",
			Help: "Plans that detect no-data, counted once per Slot where this worker finds them, before " +
				"anything is decided about them. " +
				"Read it against sum(worker_no_data_slot_plans_total): the two are produced by one pass " +
				"over one list and must agree, so a census above the outcomes is a Plan dropped between " +
				"being found and being judged. " +
				"It exists because every outcome is conditional on a Plan reaching a decision, and the " +
				"failure that hid three releases running is a Plan never reaching one -- nothing judged, " +
				"nothing counted, four computed zeros and no log line. This is the number that separates " +
				"'this worker has no such Plan' from 'it has them and judged none'. Read it against the " +
				"leader's sum(catalog_no_data_plans) times the Slots in the window: the leader says how " +
				"many exist, this says how many arrived.",
		}),
		noDataPlansByHop: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "no_data_plans_by_hop_total",
			Help: "Plans that detect no-data, counted at each hop between the leader's Catalog and the " +
				"Slot that judges them, so the hop where they stop existing is a number rather than an " +
				"argument. published is what decodes back out of the bytes the leader wrote; assembled " +
				"is what a worker got back from the object store for its Segment; frozen is what " +
				"survived compilation into the due set; due is what the no-data round found there. " +
				"Read them in that order against the leader's sum(catalog_no_data_plans): the first hop " +
				"that reads zero while the one before it does not is where the section is being lost. " +
				"published is reported by the leader once per publication. assembled_bytes, assembled and " +
				"frozen are reported by a worker once per freeze of a Slot's contract on its catalog, not " +
				"once per Slot: the scheduler's taking of the Slot or of an expired range, its finalization, " +
				"each query execution - each slice it reads and each arrival it waits for again, and each " +
				"re-resolve of a recovery - and a supplement's reread each freeze it, so a Slot executed " +
				"counts three at the least; a diagnostic read of a Slot (the CLI's) counts none, its catalog " +
				"heard by no observer. " +
				"published only advances when a publication is actually written, so a flat zero there " +
				"means either that every publication carried none or that there was no publication at " +
				"all -- read it against object_catalog_objects_total{operation=\"write\"}, which is how " +
				"you tell those apart. Across hops read only whether one reads zero; as a ratio, read only " +
				"due against worker_no_data_plans_seen_total over the same window. " +
				"Every label is created at startup, because a hop reporting nothing and a hop reporting " +
				"zero are the whole difference this family exists to show. It exists because three " +
				"releases were spent proving from the call graph that every hop carries the section " +
				"while production read zero at the end of it.",
		}, []string{"hop"}),
		inPlaceWaits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "access_inplace_readiness_waits_total",
			Help: "Slot executions that waited in place, holding their execution slot, for a later query of the Slot to become readable, by their total wait. " +
				"A Slot whose queries become readable at different times is not deferred as a whole; its dispatch waits for each later query while keeping its " +
				"slot, its prepared plan and the input its earlier queries delivered. Its slot_completed line carries the wait (inplace_wait_ms, inplace_waits, " +
				"inplace_longest_ms, inplace_sent_before, inplace_wait_before_any_sent_ms) and what it held: inplace_held_input_bytes is exact, from the Slot's own retention accounting; " +
				"inplace_held_prepared_bytes_estimate is an estimate, the struct sizes of the copies this execution made for itself, not the cached plan they " +
				"reference, which is shared and held without the wait. Every cell exists from the start.",
		}, []string{"wait"}),
		inPlaceHeldInputBytes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Subsystem: metricSubsystem, Name: "access_inplace_held_input_bytes",
			Help: "Retained input bytes a Slot execution held while it waited in place for a later query of the Slot, one observation per execution " +
				"that waited (the ones access_inplace_readiness_waits_total counts). Exact, from the Slot's own retention accounting: the most input " +
				"it held at any of its waits. The same value is inplace_held_input_bytes on the slot_completed line, which log admission mostly " +
				"drops; this is the reading a scrape always has. sum over count is the mean held per waiting execution, and the top buckets reach " +
				"the retained-bytes budget's default.",
			Buckets: inPlaceHeldInputBytesBuckets,
		}),
		segmentContent: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "segment_content_freshness_total",
			Help: "Slots frozen against a Segment, by whether that Segment names the execution object the " +
				"latest publication names for its Query Group. current is what a converged fleet " +
				"reports. stale means the fleet is executing content the control plane no longer " +
				"publishes: a Segment is cut when the schedule changes and carries the object digest it " +
				"was cut with, a publication that changes execution content writes new objects and " +
				"leaves the old ones in place renewed, and a Segment that is never recut keeps the old " +
				"ones indefinitely. legacy is a Segment that names no object and is served from the " +
				"Snapshot. unknown is a comparison that could not be made -- no publication, no " +
				"manifest, or the Query Group is not in it -- and is reported rather than folded into " +
				"current, because 'could not check' and 'checked and current' are the two a reader must " +
				"not confuse. " +
				"Any non-zero stale is worth acting on and nothing else reports it: the objects load, " +
				"the digests verify, the Plans compile and the Slots pass, so the only symptom is that " +
				"a change made in the source never takes effect. This is not about any one field; " +
				"every execution field stops at the Segment the same way.",
		}, []string{"state"}),
		sourceWithheldLines: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "control_source_withheld_lines_total",
			Help: "Source objects whose disposition changed in a refresh round, by whether the round named " +
				"the object in a log line or its line budget cut it. A partition of the changed objects: " +
				"each one is named or dropped, never both, so their sum is how much changed. " +
				"named is what a reader can act on -- each one is a log line at stage source_withheld " +
				"carrying the strategy, what happened to it and why. dropped is what the round decided " +
				"not to write, which happens when more objects changed at once than one round names; the " +
				"objects behind it are withheld all the same and are counted in catalog_withheld_objects. " +
				"Both labels are created at startup, so a steady zero on dropped can be told from a label " +
				"nothing ever wrote, and it is only a computed zero while named moves: on a leader that " +
				"reports neither, nothing changed that round, which is the steady state. Reported by the " +
				"leader only: no other replica refreshes the source.",
		}, []string{"result"}),
		queryAdmission: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "worker_query_admission_total",
			Help: "Process-wide physical query permit admission outcomes by fixed operation and result. " +
				"started is not one of the outcomes and does not partition with them: it is recorded only " +
				"when the acquisition found no free permit and had to join the waiter queue, and the same " +
				"acquisition records its real outcome afterwards. So started over success is the share of " +
				"queries that waited for a permit rather than a failure rate - measured over a settled " +
				"window it is 10.3 against 18.3 a second, which is 56% of normal admissions waiting while " +
				"the container sits at 16% of its CPU. Adding started to the other results double counts " +
				"every query that waited. timeout and failed are the ones that cost a query: timeout is a " +
				"deadline reached while waiting, failed is the waiter queue itself being full or recovery " +
				"permits being off.",
		}, []string{"operation", "result"}),
		queryDownstreamDistress: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "query_downstream_distress_total",
			Help: "Physical queries whose answer said the query service is overloaded or unreachable, by how and by " +
				"whether the query had queued for its permit. class is timeout (no answer in time), throttled (HTTP " +
				"429), unavailable (HTTP 502, 503 or 504) or unreachable (a connection refused, reset or cut short); " +
				"a query the service refused as malformed, or answered, is not counted. contended=\"true\" is a " +
				"query sent when this process's own query budget was full: read the true rate against " +
				"worker_query_admission_total{result=\"started\"} and the false rate against the remaining " +
				"admissions. Distress concentrated in contended queries says this process's own bursts bring it " +
				"on, and is the condition for revisiting how the query budget is derived; distress at the same " +
				"rate either way comes from the service or its other consumers. Every label is created at " +
				"startup, so a zero is a zero.",
		}, []string{"class", "contended"}),
	}
	for _, class := range access.DistressClasses {
		for _, contended := range []string{"true", "false"} {
			metrics.queryDownstreamDistress.WithLabelValues(class, contended)
		}
	}
	metrics.noDataStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_no_data_persistent_skips_total",
		Help: "Plans whose no-data detection stopped rather than missed a round, by the outcome it is " +
			"stuck on. Counted once per stall and not once per round: a Plan skipping for a day and a " +
			"hundred Plans each missing one round are the same increment on " +
			"worker_no_data_slot_plans_total, which is why that family cannot answer this and this one " +
			"exists. A Plan becomes countable again only after it evaluates, so this rising means " +
			"something new has stopped. Read it against worker_no_data_slot_plans_total{outcome}: the " +
			"skips there are a rate and these are the ones that became a state. Every outcome that can " +
			"stall has a label at startup, so a zero is a zero rather than a label nothing wrote.",
	}, []string{"outcome"})
	metrics.noDataMemoryRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_no_data_memory_refusals_total",
		Help: "Absence-memory writes the store refused deterministically, and memories the worker refused for " +
			"what they hold, by reason and by which record was measured when the reason was size. A refusal does not fail the Slot, so nothing else " +
			"in this family moves when it happens: the Plan evaluated, reported and was counted as " +
			"evaluated, and only the record it would have written was lost. That is why this exists - " +
			"without it a Plan whose memory has stopped being writable is indistinguishable from one " +
			"whose memory is fine, for as long as it lasts. Rising and staying up is one object the " +
			"store will not take, and the line beside it carries the bytes and the bound. record is " +
			"empty for a refusal that was not about size. The group bound (record GROUPS) defaults to " +
			"100,000 and may be raised to 1,000,000 for the deployment or one strategy; a raised bound " +
			"costs Redis once per state generation, on the Plan's first whole-record write: measured " +
			"about 120-180 ms at 100,000 groups, 610 ms at 200,000 and 2.9 s at 1,000,000. record BYTES is " +
			"a memory past the share one Query Group's Slot may hold of the retained pool - a whole-record " +
			"write as the worker builds it, or a loaded memory beside what the Slot already holds - refused " +
			"for that Plan alone, its threshold detection unchanged; one within the share that the pool has " +
			"no room for is a RESOURCE_HARD_STOP instead.",
	}, []string{"reason", "record"})
	metrics.noDataMemoryWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_no_data_memory_writes_total",
		Help: "Absence-memory writes by what became of them, counting the ones that worked. " +
			"APPLIED and ALREADY_APPLIED mean the store now holds what the round wanted; " +
			"STALE_VERSION, CONFLICT and RETRYABLE_IO mean it does not, and each is a different " +
			"situation. Read it as the answer to \"is this Plan's memory being kept\", which the " +
			"refusal family cannot answer on its own: a write that lost a race stores nothing just as " +
			"a refused one does, so an absence of refusals is not recovery. This family plus " +
			"worker_no_data_memory_refusals_total is every mutation the store was asked for. " +
			"Every outcome has a label at startup, so a zero is a zero rather than a label nothing wrote.",
	}, []string{"outcome"})
	metrics.noDataMemoryReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_no_data_memory_reads_total",
		Help: "One per Plan per execution that read its absence memory -- a normal round, a replay or a supplement alike, " +
			"so the count runs above Plans times rounds whenever replays or supplements ran -- by which stored shape it came " +
			"from. PER_GROUP is the record this build writes, NONE is a Plan with no memory yet or one " +
			"whose read failed. The two add up to the Plans that were asked for, so the sum is " +
			"checkable rather than assumed, and every label exists at startup so a zero is a zero " +
			"rather than a label nothing wrote.",
	}, []string{"representation"})
	metrics.noDataMemoryRenewals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_no_data_memory_renewals_total",
		Help: "Absence-memory key renewals that reached the store, by result and reason. Under the " +
			"per-group representation a Plan whose groups are steady writes nothing at all, so this " +
			"is the only thing keeping its memory alive and the only signal that says whether that " +
			"is working: the write family is correctly silent for such a Plan, and the memory reads " +
			"fine right up until it is gone. Renewals the process answered from its own gate are not " +
			"counted -- they would bury the ones that reached the store. A failure here does not " +
			"fail the round; it means memories are on their way to expiring.",
	}, []string{"result", "reason"})
	metrics.frozenStateRenewals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_frozen_state_renewals_total",
		Help: "Runtime State keys a Slot read and did not write, by what the renewal found. A key's " +
			"life is set by its write and by nothing else, so a series whose Levels stay frozen -- " +
			"incomplete inputs, a held trigger -- has its state deleted while the Plan is still " +
			"evaluating it every minute. missing is that loss, named for the first time: before " +
			"this it either cost a whole Slot a version conflict, when the expiry landed inside the " +
			"read-to-write window, or cost the series its history with nothing recording it at all. " +
			"renewed is the mechanism working and should be steadily non-zero wherever freezes " +
			"happen; fresh is a key with life to spare, including the ones decided without asking " +
			"Redis; failed does not fail the Slot and means keys are on their way to expiring. The " +
			"four sum to the keys read and not written, which worker_work_total answers " +
			"independently as state_load minus state_apply -- the two disagreeing is the reading " +
			"that says the candidate set is wrong rather than that nothing is frozen.",
	}, []string{"result"})
	metrics.inputSeriesDiscarded = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "input_series_discarded_total",
		Help: "Series a Slot was answered and let go of before evaluating them, by why. " +
			"dependency_without_primary is a series a dependency query (a Plan's history or other non-PRIMARY " +
			"input) answered that no PRIMARY input of the same Plan named: nothing evaluates a dependency " +
			"without its series, so it is let go at the completion rather than held to the Slot's end. " +
			"Steadily non-zero says the dependency query reads wider than the PRIMARY one - a filter or a " +
			"window that differs - not that data was lost. Added from each completed Slot's " +
			"dependency_series_discarded.",
	}, []string{"reason"})
	metrics.inputSeriesDiscarded.WithLabelValues(inputSeriesDiscardedDependencyWithoutPrimary)
	metrics.frozenStateCensus = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_frozen_state_census_total",
		Help: "Where a Slot's series went, counted at the three places the decisions are made, over one " +
			"population: the series the Slot prepared for evaluation, real and synthetic no-data alike. due " +
			"is what it meant to evaluate, read is what it issued a Runtime State preflight for, written is " +
			"what it actually wrote. An attempt that fails reports its census too, at the Slot's end, with " +
			"written what it wrote before it failed, so a Slot retried is counted once per attempt; read " +
			"written against state_series_class_total and state_series_not_written_total, reported in the " +
			"same observation. due-read is the series skipped before the State read -- a PRIMARY " +
			"input that was incomplete never reaches the preflight, so those keys age with nothing " +
			"touching them and a renewal that hangs on the read cannot reach them. read-written is the " +
			"population worker_frozen_state_renewals_total covers. What none of the three can count: a " +
			"Plan folded out of the Slot before any series was prepared -- a round-level gap, a Plan " +
			"withheld at compile -- has keys that age too, and they are upstream of due. Both differences " +
			"are needed and neither derives from the other; sizing that population instead from state_load " +
			"minus state_apply, which holds several other things, put the estimate two orders of magnitude " +
			"out and shipped a renewal that renewed almost nothing.",
	}, []string{"stage"})
	metrics.gapGuardScopeRounds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_gap_guard_scope_rounds_total",
		Help: "One per held gap scope per round that read it, by status, by why it is held, and by " +
			"where its count stands against its requirement. The rate is how many scopes are being " +
			"held; progress=none holding up is a guard that has had no complete round since it was " +
			"raised, which is the state somebody is looking for and the one a changed-only signal " +
			"would say nothing about. It is counted per round rather than gauged because whether a " +
			"guard is moving is a question about a stretch of time, and because a gauge would need a " +
			"memory of the previous round that survives a Query Group changing owner. " +
			"progress=ready should stay near zero: a warming scope cannot persist in that state. " +
			"reason=other is a reason nobody named here. Every combination has a label at startup.",
	}, []string{"status", "reason", "progress"})
	metrics.dueIndex = newDueIndexMetrics()
	metrics.handover = newHandoverMetrics()
	metrics.slotProgress = newSlotProgressMetrics()
	metrics.missedRounds = newMissedRoundsMetrics()
	metrics.sreActions = newSREActionMetrics()
	metrics.cliAuth = newCLIAuthMetrics()
	metrics.controlFacts = newControlFactsMetrics()
	metrics.traceExport = newTraceExportMetrics()
	metrics.startupDependencyWaits = newStartupDependencyWaits()
	metrics.liveness = newLivenessCollector()
	metrics.redisCalls = newRedisCallMetrics()
	metrics.redisHealth = &redisClientHealthBook{}
	metrics.redisFailureListeners = &redisFailureListeners{}
	metrics.controlCache = newControlCacheCollector()
	metrics.dispatchRotation = newDispatchRotationCollector()
	metrics.localView = newLocalViewCollector()
	metrics.viewStream = newViewStreamCollector()
	metrics.viewClient = newViewClientCollector()
	metrics.legacyPodCache = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "legacy_pod_cache_total", Help: "Existing Python Pod cache reads by bounded result."}, []string{"result"})
	metrics.redisPool = newRedisPoolCollector()
	metrics.renewalGate = newRenewalGateCollector()
	metrics.stateCache = newStateCacheCollector()
	metrics.stateWitness = newStateWitnessCollector()
	metrics.stateRedisReads = newStateRedisReadsCollector()
	metrics.canonicalEncoding = newCanonicalEncodingCollector()
	metrics.datasetRecordIDs = newDatasetRecordIDCollector()
	metrics.shortPeriod = newShortPeriodMetrics()
	metrics.queryStatus = newQueryStatusMetrics()
	metrics.flow = newFlowMetrics(metrics.work)
	metrics.queryCodec = newQueryCodecMetrics()
	metrics.queryTruncation = newQueryTruncationMetrics()
	metrics.queryUnavailable = newQueryUnavailableMetrics()
	metrics.queryCooldown = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "query_cooldown_events_total", Help: "External source_backend query cooldown transitions and failed real probes by bounded event. " +
		"What a Query Group's failed query had asked for - its tables, fields and space - is on its query_cooldown, " +
		"query_completed and slot_completed lines and its cooldown record (request_targets), never in a label."}, []string{"event"})
	// Every event and other at zero from the start: a Runner restores its
	// pool record on its first round, before the first scrape, and a series
	// created by that restore would read as no increase.
	for _, event := range observability.QueryCooldownEvents {
		metrics.queryCooldown.WithLabelValues(event)
	}
	metrics.queryCooldown.WithLabelValues("other")
	metrics.slotReadiness = newSlotReadinessMetrics()
	metrics.slotTiming = newSlotTimingMetrics()
	metrics.slotWait = newSlotWaitMetrics()
	for _, wait := range observability.SlotWaits {
		metrics.slotWait.WithLabelValues(wait)
	}
	metrics.workflow = newWorkflowMetrics()
	metrics.activeQGSetCount = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "active_qg_set_query_groups", Help: "Query groups in the current immutable Active Set."})
	metrics.activeQGSetBytes = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "active_qg_set_object_bytes", Help: "Encoded bytes in the current immutable Active Set."})
	metrics.activeQGSetRedis = prometheus.NewHistogramVec(prometheus.HistogramOpts{Subsystem: metricSubsystem, Name: "active_qg_set_redis_duration_seconds", Help: "Active Set Redis operation duration.", Buckets: activeQGSetDurationBuckets}, []string{"operation", "result"})
	metrics.scheduleCutoverPayload = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_payload_bytes", Help: "Bytes the Control Leader sent in the last publication cutover compare-and-set call."})
	metrics.scheduleCutoverTimelineMax = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "schedule_timeline_bytes_max", Help: "Largest Schedule timeline written by the last publication cutover. Rising across cutovers means some timeline is never pruned."})
	metrics.scheduleTimelineBytes = prometheus.NewHistogram(prometheus.HistogramOpts{Subsystem: metricSubsystem, Name: "schedule_timeline_bytes", Help: "Schedule timeline sizes as written by publication cutovers.", Buckets: scheduleTimelineBytesBuckets})
	metrics.scheduleSegmentsPruned = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "schedule_segments_pruned_total", Help: "Closed Schedule Segments dropped by publication cutovers because no Slot in them is read anymore."})
	// Completed Slots at or past the threshold of their one-object share of
	// the retained pool. A counter, not a gauge per object: the objects are
	// named on the page and in fleet.get, and a label per Query Group would
	// grow with the fleet. A Slot applied in windows reaches the share by
	// construction and is counted, so on a replica running a Query Group in
	// windows the rate is above zero every round and says the windows are in
	// use; a Slot near the wall is the page line's, which leaves those out,
	// and the share refusal after it stops a strategy whole.
	// Whether slicing and its read ahead happen at all, which the completion
	// row alone says on a sampled line. Bounded labels only: which Query
	// Group is the control API's.
	metrics.inputSlices = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slices_total", Help: "Slices the input of completed Slots read in slices was read in, by outcome: landed, read and " +
			"evaluated, and discarded, let go past the slice limit while they streamed and split. short counts those " +
			"of landed answered short of whole: their Slot completed degraded, what they did not read not judged. A Slot read " +
			"whole counts nothing. Read beside worker_sliced_slots_total: their ratio is the slices a sliced Slot " +
			"reads."}, []string{"outcome"})
	// The window pipeline's parts of the Slots' clock, which the completion
	// row alone said, on a line the log admission samples: without them a
	// scrape could not tell how much of the Slots' time the pipeline took
	// off, nor what was left waiting on it. No Query Group label: which one
	// is the completion row's.
	metrics.slotApplyWaitSeconds = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "slot_apply_wait_seconds_total", Help: "Seconds completed Slots applied window by window spent on their " +
			"own goroutine waiting on their apply goroutine - to hand it a window, to drain, for the last window and the " +
			"tail - summed as each Slot completes: its completion row's apply_wait_millis (SlotTiming.ApplyWait), a phase " +
			"of the Slot's own partition, whose phases, unattributed among them, add up to its slot_millis. A Slot " +
			"applied whole writes on its own goroutine and adds nothing here, its writes in its " +
			"apply_millis; a Slot that fails, or is retried, adds nothing. Its rate over the rate of " +
			"alarmd_slot_operation_duration_seconds_sum{stage=\"execute\"}, which counts every attempt's execute, is a " +
			"lower bound of the share of Slot time spent so."})
	metrics.slotLandSeconds = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "slot_land_seconds_total", Help: "Seconds completed Slots applied window by window spent on their own " +
			"goroutine taking landed windows back - what each held given back, its inputs let go - summed as each Slot " +
			"completes: its completion row's land_millis (SlotTiming.Land), a phase of the Slot's own partition beside " +
			"apply_wait (alarmd_slot_apply_wait_seconds_total). A Slot applied whole adds nothing here; a Slot that " +
			"fails, or is retried, adds nothing."})
	metrics.slotApplyOverlapSeconds = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "slot_apply_overlap_seconds_total", Help: "Seconds of writes completed Slots applied window by window did " +
			"not wait for: each Slot's apply goroutine's busy time less what its own goroutine waited on it, apply_millis " +
			"less apply_wait_millis on its completion row (SlotTiming.ApplyOverlap), summed as each Slot completes - what " +
			"the window pipeline took off the Slots' time. It is no phase of the Slot's own partition: these writes ran " +
			"beside its phases, so it adds to none of them, and with alarmd_slot_apply_wait_seconds_total it is the " +
			"apply goroutines' busy time. A Slot applied whole adds nothing here; a Slot that fails, or is retried, adds " +
			"nothing."})
	metrics.slicedSlots = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_sliced_slots_total", Help: "Completed Slots whose input was read in more than one slice or had a slice let go: the Slots slicing " +
			"reached. Which Query Group is not a label here."})
	metrics.firstSeenCandidates = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_first_seen_candidates_total", Help: "Plans new to their activation without a gap marker - the ones that could be " +
			"first-seen - by what the Slot that read them made of them: first_seen, judged never to have run and written " +
			"that Slot without warming up; ran_before, found to have run, warmed up; sliced_read, warmed up unjudged because " +
			"the Slot was read in slices, its first window written before every series' State is read. A Plan counts on " +
			"the attempt that judges it: the one warmed up writes its marker and is no candidate on the retry. sliced_read " +
			"is the new strategies a Query Group read in slices starts detecting a period late."}, []string{"verdict"})
	metrics.sliceReadAhead = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_read_ahead_total", Help: "How the slices read ahead - read while the slice before completed - ended, by outcome: replayed, " +
			"handed to the Slot; other_leaf, let go because the next slice was another; yielded, let go for a " +
			"reservation of the Slot's own the share or the pool would otherwise refuse; failed, let go because " +
			"the read failed before it was handed on; context_ended, refused because its read ended with its context " +
			"ended, what it answered then not taken for the slice - read again, or the Slot failed once its series " +
			"were the Slot's. Every slice let go is read again on the Slot's goroutine. " +
			"Counted from completed Slots."}, []string{"outcome"})
	metrics.seriesNotEvaluated = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_series_not_evaluated_total", Help: "PRIMARY series a completed Slot bound to a due Plan from what its " +
			"queries answered that reached no evaluation, no resume and no skip, by the Plan's algorithm family (none: no " +
			"family the algorithm counters name; a Plan of several counts under each) and reason. Zero is the reading: a " +
			"series answered and never decided is lost without any other count. reason is delivered_not_taken_up, the " +
			"one reason."}, []string{"algorithm_family", "reason"})
	for _, family := range observability.SeriesNotEvaluatedFamilies {
		metrics.seriesNotEvaluated.WithLabelValues(family, "delivered_not_taken_up")
	}
	for _, outcome := range []string{"landed", "discarded", "short"} {
		metrics.inputSlices.WithLabelValues(outcome)
	}
	for _, verdict := range observability.FirstSeenVerdicts {
		metrics.firstSeenCandidates.WithLabelValues(verdict)
	}
	for _, outcome := range observability.SliceReadAheadOutcomes {
		metrics.sliceReadAhead.WithLabelValues(outcome)
	}
	metrics.sliceReadAheadYields = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_read_ahead_yields_total", Help: "Slices read ahead that yielded - let go while they held bytes, for a " +
			"reservation of the Slot's own the share would otherwise refuse - by the phase of that reservation: " +
			"normal_input a slice's input, normal_output its State and events, normal_gap its gap facts, " +
			"normal_no_data its no-data memory, slot_output and frames what a write keeps, window_bound a window " +
			"cut to fit beside the reads ahead, query_free a Slot that runs no query, other a phase named nowhere " +
			"here. Together they are worker_slice_read_ahead_total{outcome=yielded}. Each yielded slice is read " +
			"again whole; which phase they yield to says which part of the share the reads ahead stand in. " +
			"Counted from completed Slots, whose rows carry what the yielded reads held " +
			"(read_ahead_yielded_bytes), the farthest from the slice being read (read_ahead_yield_distance_max) " +
			"and the longest any read ahead waited for room (read_ahead_wait_millis_max)."}, []string{"phase"})
	metrics.windowZeroBoundCuts = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "slot_window_zero_bound_cuts_total", Help: "Windows cut while the window bound was zero: what the Slot " +
			"holds outside the window being filled had reached half its Query Group share (the bound is share/2 less " +
			"that), so each series merged was cut into a window of its own. reason is the retained phase holding the " +
			"most of what is outside: input (the series' inputs and the reads ahead), gap (the gap facts), output and " +
			"state (the results, summary and State outside the window). Any increase means a Query Group ran one " +
			"series per window: its output is correct but each series pays its own Sequence and fence check, so the " +
			"Slot is slow; read it beside the group's share and slot_operation_duration_seconds. input points at slices " +
			"too large or reads ahead holding too much, state or output at a share too small. Counted from completed " +
			"Slots. Every reason exists from the start."}, []string{"reason"})
	for _, reason := range observability.WindowZeroBoundReasons {
		metrics.windowZeroBoundCuts.WithLabelValues(reason)
	}
	metrics.windowAccountingClamped = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "slot_window_accounting_clamped_slots_total", Help: "Slots applied window by window in which what the " +
			"window accounting takes off what the Slot holds came to more than the Slot held, by where: window_outside " +
			"(the window bound takes off the window being filled, what the windows in flight give back as they land and " +
			"what the apply side holds) and slice_others (the slice limit takes off the slice being read and the same " +
			"in-flight parts). Should be zero. An increase means a window's give-back was counted twice: the take-off " +
			"was clamped to what the Slot held, and the window bound or the slice limit was larger than its half of the " +
			"Query Group share - shown otherwise only as a merge or an input the share refused. Counted from completed " +
			"Slots, once per Slot and reason. Every reason exists from the start."}, []string{"reason"})
	for _, reason := range observability.WindowAccountingClamps {
		metrics.windowAccountingClamped.WithLabelValues(reason)
	}
	metrics.sliceReadAheadWaits = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_read_ahead_waits_total", Help: "Waits of the slices read ahead for room - a read that has " +
			"an answer's bytes and finds its limit, the pool or the share full waits, keeping what it took and reading " +
			"no more - by how each ended and how long it took. outcome: kept, room came and it took the bytes; passed, " +
			"the Slot took the read on while it waited; stopped, the read was let go; canceled, its context ended. " +
			"duration: lt_1ms, 1ms_10ms, 10ms_100ms, 100ms_1s, ge_1s. Every wait is counted as it ends, under a " +
			"millisecond too, whatever its Slot came to: a read let go as its Slot ends, or as a runner cancels it, " +
			"counts as stopped. Their time is worker_slice_read_ahead_wait_seconds_total, summed over waits, and " +
			"worker_slice_read_ahead_waiting_seconds_total the Slot time with at least one waiting."},
		[]string{"outcome", "duration"})
	for _, outcome := range observability.SliceReadAheadWaitOutcomes {
		for _, duration := range observability.SliceReadAheadWaitDurations {
			metrics.sliceReadAheadWaits.WithLabelValues(outcome, duration)
		}
	}
	metrics.sliceReadsInFlight = prometheus.NewHistogram(prometheus.HistogramOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_reads_in_flight", Buckets: []float64{1, 2, 3, 4, 5},
		Help: "Slice reads of completed Slots read in slices, by how many of their Slot's reads were in flight as each " +
			"began, itself included: the Slot's own read and its reads ahead not yet ended (015 O1). A Slot reads at " +
			"most its read width at once (min(4, query permits / 2)); reads ahead that keep up begin beside one another " +
			"and read near that width, and reads that each wait on the Slot before the next begins read near 1. The " +
			"mean is sum over count; read it against the Slots' slice reads' waits (query_wait_millis over input_millis " +
			"on their rows), which is the reads actually waiting at once. Counted at the Slot's completion."})
	metrics.sliceReadAheadWaitSeconds = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_read_ahead_wait_seconds_total", Help: "Seconds the slices read ahead waited for room, summed " +
			"over every wait as it ends (worker_slice_read_ahead_waits_total), every attempt's. Reads ahead side by " +
			"side wait at once, so this is waiting summed over reads, and its rate over the rate of " +
			"alarmd_slot_operation_duration_seconds_sum{stage=\"execute\"} may pass 1; the share of Slot time with a " +
			"read ahead waiting is worker_slice_read_ahead_waiting_seconds_total's."})
	metrics.sliceReadAheadWaitingSeconds = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_slice_read_ahead_waiting_seconds_total", Help: "Seconds of Slot time with at least one slice read " +
			"ahead waiting for room, the overlap of waits side by side counted once, as the last of them ends, every " +
			"attempt's. Its rate over the rate of alarmd_slot_operation_duration_seconds_sum{stage=\"execute\"} - " +
			"every attempt's execute too, failed and retried ones among them - is the share of Slot time with a read " +
			"ahead waiting, 1 at most but for a wait that outlived its attempt's execute. A wait is on a read's " +
			"goroutine beside the Slot's: it is on the Slot's path only where the Slot then waits for that read."})
	for _, phase := range observability.SliceReadAheadYieldPhases {
		metrics.sliceReadAheadYields.WithLabelValues(phase)
	}
	metrics.inputSliceTimeoutDeepening = prometheus.NewHistogram(prometheus.HistogramOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_timeout_deepening", Buckets: []float64{1, 2, 3, 4, 6, 8, 12, 16, 24, 32},
		Help: "Completed Slots of Query Groups read in a tree cut by prefix that split it a level deeper for a slice the " +
			"provider timed out, by how many Slots in a row did so, this one included - the ones before it failing so. " +
			"With no value of the slice ever delivered there is no common prefix to cut at, and values that share a " +
			"long one are cut a character a Slot (015 C2 section 4.8): a count past 3 or 4 is a Query Group paying " +
			"that, the case for keeping each slice's least and greatest value from round to round. Which Query Group " +
			"is not a label here."})
	metrics.inputSliceConsumers = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_consumers_total", Help: "Completed Slots read in slices side by side, by where " +
			"their number of consumers (input_slice_consumers) came from. from is cores, the process's cores; room, " +
			"lowered by the share's room - a Slot whose share could not take as many consumers as its cores, the case " +
			"its completion line names with the room's limit and floor; or forced, set for a measurement, which a " +
			"running worker never is. Read beside alarmd_worker_sliced_slots_total for the share of sliced " +
			"Slots the room held back: the completion lines that name each are written at a bounded rate. A Slot that " +
			"never chose its consumers, read whole or in slices one at a time, is not counted. Which Query Group is " +
			"not a label here (015 C1, k = 2 share)."}, []string{"from"})
	for _, from := range observability.InputSliceConsumersFromSources {
		metrics.inputSliceConsumers.WithLabelValues(from)
	}
	metrics.inputSliceTimeouts = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_timeouts_total", Help: "Slices of Slots read in slices whose read ran out of time, by how each ended: split_succeeded, split and its " +
			"children read in its place, the Slot's query completing; split_failed, split and the Slot's query failing " +
			"after; not_split, failed as before - the query cooldown held, its time could not be put on its size, the " +
			"window left was too short for its children, or the Slot had split once. A Slot splits so once. Which Query " +
			"Group is not a label here. cause is who timed the read out: provider, the provider answering a timeout before " +
			"alarmd's deadline (504 or 408, or its status saying so), the only one a slice is split for; deadline, alarmd's " +
			"own deadline for the read passing first, never split (the window was short, not the slice large); other, " +
			"neither, which nothing writes today. split_succeeded is provider by construction; not_split by cause tells a " +
			"slow backend from a Slot out of time. Every cell exists from the start."}, []string{"outcome", "cause"})
	for _, outcome := range observability.InputSliceTimeoutOutcomes {
		for _, cause := range observability.InputSliceTimeoutCauses {
			metrics.inputSliceTimeouts.WithLabelValues(outcome, cause)
		}
	}
	metrics.inputSliceValues = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_values_total", Help: "Listings of a Query Group's dimension values asked of the provider " +
			"at its cold start - its read whole timed out by the provider, no value of it ever delivered, nothing to cut " +
			"its starting slices by - by how each came out: complete, every dimension listed within the limit asked less " +
			"two; truncated, a dimension listed past it, cut short by the provider without saying so, each dimension's " +
			"list cut on its own; empty, none listed, a " +
			"route that found nothing told from a dimension of no value by nothing; failed, the provider's error; timeout, " +
			"the listing's budget passing first. cut is what the starting slices were cut by (listed_values on the " +
			"completion row): listed, past the dimensions listed whole of one value, the first listed whole at its values' " +
			"common prefix or the first cut short at its root by the fixed alphabet; fixed, the fixed alphabet on the first " +
			"dimension as with no listing - every outcome but complete and truncated, and those where no dimension told " +
			"two values apart (015 C2 section 4.9). Asked once a cold start: the Slot after it is cut on its root's split. " +
			"Which Query Group is not a label here. Every cell exists from the start."}, []string{"outcome", "cut"})
	for _, outcome := range observability.InputSliceValuesOutcomes {
		for _, cut := range observability.InputSliceValuesCuts {
			metrics.inputSliceValues.WithLabelValues(outcome, cut)
		}
	}
	metrics.inputSliceValuesSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_values_seconds", Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2},
		Help: "How long each listing of a Query Group's dimension values took (worker_input_slice_values_total), its " +
			"budget, 2 s, the last bucket's bound: read beside the timeouts, listings near it are a backend to give a " +
			"longer one."})
	metrics.inputSliceShapes = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_input_slice_shapes_total", Help: "Slots by what they did with their Query Group's shape, the leaves a " +
			"slice that ran out of time for its size was split into, which the next Slot starts in: started, read in it; " +
			"kept, a slice split for its time kept in it; merged, a kept split taken back: its last split kept for " +
			"its time, after three rounds in a row that read each of its leaves whole under half a slice's target, or " +
			"its last split kept for a slice's size (sized_split, sized_kept), after three rounds in a row whose leaves " +
			"of it together held at most half a slice's series and half the input a slice may retain, or all of them, " +
			"after a round whose slices, every one answered whole and together in under half a provider's limit, held no series, nor did the read before; " +
			"voided_revision, voided_dimensions, voided_max_leaves, dropped as the query revision or the dimensions " +
			"changed or it grew past a starting tree's leaves; voided_max_leaves also counts, on the next Slot to " +
			"complete, the shape of a Slot started in it and refused INPUT_SLICE_LEAVES_EXHAUSTED, dropped there so " +
			"that the next Slot starts in slices counted rather than in the same leaves to be refused again, its data alone " +
			"leaving no room for the split refused; kept_after_refusal, the shape of such a Slot compacted for the next read " +
			"and kept instead, room left for that split, counted on the next Slot to complete as well (015 C2 section 4.9); " +
			"room_made_for_size, a slice let go for its size in a tree cut by prefix, split once the slices its Slot read " +
			"empty were folded to make room, and read in that Slot; deferred_for_size, one with no room even so, read " +
			"last in that Slot and split then, refused INPUT_SLICE_LEAVES_EXHAUSTED only if still without room; " +
			"presplit_for_size, a slice of a cold start cut by its listed values split before it was read, its values " +
			"taking past half its limit as the slices read before it said (015 C2 section 4.10); " +
			"refused_not_a_leaf, refused_not_a_partition, " +
			"refused_max_leaves, dropped as its leaves were not a partition of every value. A dropped shape's Slot " +
			"starts in slices counted anew. evicted_idle counts the Query Groups whose slice memory, shape or none, " +
			"was dropped for no Slot started on this replica for ten of their periods and ten minutes at least. A " +
			"slice read whole past a slice's series is kept split for the next Slot: refused_max_leaves (as above), " +
			"refused_condition_budget, refused_single_value (its sample told none of its series apart) and " +
			"refused_split_error count such a split that kept nothing; merge_refused a " +
			"split taken back whose shape would not rebuild without it, the shape kept as it was rather than dropped. " +
			"Two count a split kept for a slice's size that did keep: sized_split, a slice the Slot started in let go " +
			"for its size, its split kept for the next Slot to start in its parts (the completion row's " +
			"input_slice_start_discarded; a Query Group that keeps paying it every round is what the split exists to " +
			"end); sized_kept, a slice read whole past a slice's series kept split for the next Slot. " +
			"Six count the round's judgement of its shape, each a count of the Slot's: split_time, a slice read slower " +
			"than the target split a level deeper for the next Slot; split_held_uniform, one past the target not split, " +
			"no slower than twice the round's median, a backend slow as a whole; split_unhelpful, a split for time taken " +
			"back, its parts no faster; split_held_mark, a slice past the target held by such a split's mark; folded, a " +
			"part that read as an empty slice does for three rounds folded into the rest of its level; " +
			"leaf_cap_reached, a slice to split for its time with no leaves left for it, read as it is; " +
			"refused_single_value and refused_condition_budget count too a slice to split for its time that no split " +
			"separates or whose parts' conditions would pass the budget, read as it is. merged counts " +
			"the splits the judgement took back. switched_to_suffix is a tree cut by prefix a slice of which was let go for " +
			"its size: the Query Group's next Slot is cut from the end of its values, from its root. " +
			"Which Query Group is not a label here."}, []string{"outcome"})
	for _, outcome := range observability.InputSliceShapeOutcomes {
		metrics.inputSliceShapes.WithLabelValues(outcome)
	}
	metrics.noDataStagesAhead = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_no_data_stage_ahead_total", Help: "No-data first writes staged as their windows landed, a Plan each, by how " +
			"the staging ended: carried, the statement put the stage in place with it; differs, the round kept a staged " +
			"group otherwise and wrote every group with the statement; discarded, the round wrote no statement and the " +
			"stage was taken back; stopped, a segment could not be staged and the groups after it went with the statement. " +
			"Counted from completed Slots. Which Query Group is not a label here."}, []string{"outcome"})
	for _, outcome := range observability.NoDataStageAheadOutcomes {
		metrics.noDataStagesAhead.WithLabelValues(outcome)
	}
	metrics.noDataStageAheadDiffers = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_no_data_stage_ahead_differs_total", Help: "No-data first writes staged as their windows landed whose round wrote every group with the statement instead, " +
			"by why: kept_otherwise, a staged group the round kept otherwise or not at all; count_mismatch, the stage's " +
			"groups not the ones the round marked and kept; present_as_of, the round's present-as-of not the one they were " +
			"staged against. A rate above zero is a shape the staging does not cover, held whole to the tail as before. " +
			"Counted from completed Slots."}, []string{"reason"})
	for _, reason := range nodata.StagedDiffersReasons {
		metrics.noDataStageAheadDiffers.WithLabelValues(reason)
	}
	metrics.noDataGroupsStagedAhead = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "worker_no_data_groups_staged_ahead_total", Help: "Groups of no-data first writes staged as their windows " +
			"landed, ahead of the statements: what the worker held no longer to the tail. Counted from completed Slots."})
	metrics.retainedShareApproaching = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem,
		Name: "state_retained_share_approaching_slots_total",
		Help: "Slots whose retained bytes reached at least 95 percent of the one-object share of the retained " +
			"pool they were admitted under: completed Slots at or past the threshold, and Slots given up because " +
			"the share refused them (RESOURCE_SHARE_EXCEEDED), which are past it. The objects are listed by name " +
			"under RETAINED_SHARE_APPROACHING on the page and in fleet.get, except a completed Slot applied in more " +
			"than one window: its windows are bounded by the share, so it reaches the share by construction and is " +
			"counted here but not listed."})
	metrics.schedulePruneSkipped = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "schedule_prune_skipped_total", Help: "Schedule timelines a cutover left unpruned, by reason."}, []string{"reason"})
	metrics.scheduleCutoverDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_duration_seconds", Help: "Publication cutover compare-and-set duration.", Buckets: scheduleCutoverDurationBuckets}, []string{"result"})
	metrics.scheduleCutoverFirstSeen = new(atomic.Bool)
	metrics.scheduleCutoverFirstDuration = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_first_duration_seconds",
		Help: "Exact duration of this process's first successful publication cutover, which reads every timeline: the full read is decided once per process and not again when leadership is lost and regained, so a later term's first cutover does not read everything and is not this one. Set once and never overwritten; see schedule_cutover_first_timelines_read for whether it has run."})
	metrics.scheduleCutoverFirstTimelines = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_first_timelines_read",
		Help: "Timelines this process's first successful publication cutover read; set once with schedule_cutover_first_duration_seconds. Zero means this process has not completed a cutover yet: a successful one reads at least one timeline."})
	for _, reason := range observability.SchedulePruneSkipReasons {
		metrics.schedulePruneSkipped.WithLabelValues(reason)
	}
	metrics.scheduleCutoverQueryGroups = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_query_groups_total", Help: "Query Groups by what a publication cutover did with them: kept (content and contexts unchanged, no write), revised (contexts changed, one output context revision appended), cut (content changed, Segment closed and reopened), retired, added, blocked (a precondition only a write outside the cutover could break failed; this Query Group keeps its records and is judged again at the next cutover, the rest of the publication goes ahead), reopened (the timeline key was gone; a new one was opened), retired_unwritten (left the publication with a timeline that failed a precondition; retired without writing it)."}, []string{"decision"})
	metrics.scheduleCutovers = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "schedule_cutover_total",
		Help: "Publication cutovers by result and, when they failed, why. The cutover is what moves the " +
			"fleet onto newly published execution content: it closes the open Segment of every Query " +
			"Group whose content changed and opens a new one naming the new object. A cutover that " +
			"fails leaves every Segment where it is, so the fleet keeps executing what it was " +
			"executing and every later publication fails the same way at the same place -- the " +
			"leader compiles, publishes and writes objects normally the whole time, and what a reader " +
			"sees is that changes made in the source stop taking effect. " +
			"Read failure by reason: activation_record_missing is the activation and the open Segments " +
			"disagreeing about which Plans exist; segment_conflict is an open Segment not in the state " +
			"the cutover requires; digest_mismatch is stored content that does not hash to its name; " +
			"conflict is losing a compare-and-set, which is expected occasionally and clears itself; " +
			"unavailable is content that is not stored or has expired; invalid_request is being asked " +
			"for something that is not a cutover; io is the store failing underneath. " +
			"other must stay at zero: every failure the cutover can return is named above, so a " +
			"non-zero other is a failure path that was added without a name -- which is the state this " +
			"family was created out of. Every label exists from startup, and a sustained non-zero on " +
			"any reason but conflict means the fleet is frozen on the content it already had. " +
			"Reported by the leader only.",
	}, []string{"result", "reason"})
	metrics.queryFreeCompletions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "query_free_completion_total",
		Help: "Slots finished without querying, by kind and by what an earlier attempt at the same Slot " +
			"was found to have done. STATE_APPLIED means every due Plan was already evaluated and " +
			"alerted and only the bookkeeping was lost, which is not a gap; MIXED means some of them " +
			"were, which still is; NONE_FOUND means no earlier attempt got that far; UNREADABLE means " +
			"the record could not be read, which is not the same as nothing being there; ABSENT means " +
			"this runtime is not recording evidence at all. The five add up to the query-free " +
			"completions, so a reader can check the partition rather than assume it. Read a rising " +
			"{GAP_SKIPPED, STATE_APPLIED} beside a flat {GAP_SKIPPED, NONE_FOUND} as the defect this " +
			"exists for; during a rollout NONE_FOUND also covers Slots an older build wrote, so it " +
			"says nothing until every replica is on this version.",
	}, []string{"kind", "evidence"})
	metrics.poolOverReleases = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "worker_pool_over_releases_total",
		Help: "Releases that would have taken one of the process's reservation counts below zero, by kind: series, " +
			"retained_bytes, states, events, gaps and gap_facts. Each is a release of more than the count held - " +
			"given back twice, or by a stream holding none - and a fault of this build's own: the count stops at " +
			"zero instead of wrapping, which would refuse every Slot of the process until it restarts, and the " +
			"release is said with RESOURCE_POOL_OVER_RELEASE, what it gave back and what the count held. Above " +
			"zero, the counts the pool judges by are low by as much, until the process restarts.",
	}, []string{"kind"})
	for _, kind := range observability.PoolOverReleaseKinds {
		metrics.poolOverReleases.WithLabelValues(kind)
	}
	metrics.executionEvidenceWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "execution_evidence_written_total",
		Help: "Marks left by an attempt that wrote state and then could not write its Slot down, by " +
			"result. It is the only sign the mark-writing works: nothing downstream fails when it " +
			"does not, so without this a deployment where every such write fails looks exactly like " +
			"one that never needed a mark. A failure here does not fail the Slot -- it means a later " +
			"query-free completion will have no evidence and record a gap it does not owe.",
	}, []string{"result"})
	metrics.outputEventsByWireFormat = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "output_events_by_wire_format_total",
		Help: "Events handed to the output sink, by the wire format they were published as: " +
			"python_compatible is the event the Python alert builder reads, standard_raw_event the raw " +
			"event the alert pipeline consumes, _other an event whose word this build does not name or " +
			"that carried none. Counted on every event_acked, the refused batches included -- a batch " +
			"the broker would not take still was what it was -- so read it beside " +
			"event_acked's result for what actually landed. Every format is created at startup: a " +
			"standard_raw_event that reads zero is a deployment where no event went the standard way, " +
			"and it reads zero rather than not at all. The leader's catalog_plans_by_wire_format says " +
			"how many Plans would publish each way; this says how many events did.",
	}, []string{"format"})
	for _, format := range observability.WireFormats {
		metrics.outputEventsByWireFormat.WithLabelValues(format)
	}
	metrics.outputEventsWithoutMessage = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "output_events_without_message_total",
		Help: "Events decided that the protocol has no message for, by the event's resolved wire format " +
			"and kind, counted at the output write that would have carried them. Under python_compatible " +
			"that is every RECOVERY: the Python protocol carries anomaly points and nothing else, so the " +
			"recovery envelope is not built -- the record keeps its identity and is counted here. It says " +
			"how many recoveries a deployment decides that no message carries, one per healthy series per " +
			"round, and stays the same number it was when the envelope was built and dropped. A counter rather than " +
			"the event_acked line's events_without_message summed: log lines are bounded by the " +
			"emitter's limiter, so a sum over them is a lower bound, and a lower bound cannot say " +
			"'not much'. Every format and kind is created at startup; a kind or format this build does " +
			"not name folds to _other. Read against output_events_by_wire_format_total{format}: the " +
			"difference is what the broker was actually handed.",
	}, []string{"format", "event_kind"})
	for _, format := range observability.WireFormats {
		for _, kind := range observability.OutputEventKinds {
			metrics.outputEventsWithoutMessage.WithLabelValues(format, kind)
		}
	}
	metrics.outputEventsRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "output_events_rejected_total",
		Help: "Events the output sink would not write because of their own content, one each, by the " +
			"rule the event broke and the strategy it was decided for. The rest of the batch is written: " +
			"a refused event takes its own series with it (the series' State stays where it was and the " +
			"next round decides it again, so a refusal that keeps holding counts once a round) and no " +
			"other series. Rules are closed; one this build does not name folds to _other. The strategy " +
			"label holds the first OutputRejectedStrategyLabels strategies refused in this process and " +
			"folds the rest to _other, counted apart in output_events_rejected_strategies_overflow_total. " +
			"Every rule is created at startup with strategy=_other, so zero reads as zero.",
	}, []string{"rule", "strategy"})
	for _, rule := range observability.OutputRejectRules {
		metrics.outputEventsRejected.WithLabelValues(rule, observability.OutputRejectOther)
	}
	metrics.outputRejectedStrategyOverflow = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "output_events_rejected_strategies_overflow_total",
		Help: "Rejected events whose strategy did not get a label of its own on output_events_rejected_total " +
			"because OutputRejectedStrategyLabels strategies already had one. Non-zero means the per-strategy " +
			"split is partial: read which strategies through the event_acked lines.",
	})
	metrics.outputRejectedStrategies = &boundedLabels{limit: OutputRejectedStrategyLabels}
	metrics.outputEventsByKind = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "output_events_by_kind_total",
		Help: "Events handed to the output sink, by the wire format they were published as and their " +
			"kind: output_events_by_wire_format_total split once more, the same events counted at the " +
			"same site. It exists for one question the format alone cannot answer: whether a RECOVERY " +
			"left on the standard raw event line -- after a window that held a series filled, the " +
			"recovery the trigger then decides is an event of this kind under that format, and a " +
			"deployment reading only the format count sees the anomaly and the recovery as one number. " +
			"Read {format=\"standard_raw_event\",event_kind=\"RECOVERY\"} against " +
			"output_events_without_message_total for the same pair: on the standard line every " +
			"recovery becomes a message, so the difference is what the broker was handed. Counted on " +
			"every event_acked, refused batches included. Every format and kind is created at startup; " +
			"an unnamed kind or format folds to _other.",
	}, []string{"format", "event_kind"})
	for _, format := range observability.WireFormats {
		for _, kind := range observability.OutputEventKinds {
			metrics.outputEventsByKind.WithLabelValues(format, kind)
		}
	}
	for _, reason := range controlplane.CutoverReasons {
		metrics.scheduleCutovers.WithLabelValues("failure", reason)
	}
	metrics.scheduleCutovers.WithLabelValues("success", "")
	for _, decision := range observability.ScheduleCutoverDecisions {
		metrics.scheduleCutoverQueryGroups.WithLabelValues(decision)
	}
	metrics.scheduleCutoverReadHoldLinks = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_read_hold_links_total", Help: "Moved Plans' links to the Query Group they left, by what a publication cutover did with them: linked (the state generation is unchanged, so the new group's first Slots keep the old group's last deadline), linked_generation_unknown (a generation could not be read; linked to keep ordering), generation_changed (no state shared; no link), dropped_self (a carried link named the group it is in), dropped_expired (a carried link past its lifetime)."}, []string{"decision"})
	for _, decision := range observability.ScheduleCutoverReadHoldLinks {
		metrics.scheduleCutoverReadHoldLinks.WithLabelValues(decision)
	}
	metrics.fleetOverdueEpisodes = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "fleet_overdue_episodes_total", Help: "Objects this replica's rows found overdue, each time one began to be, by its read hold then: zero, positive (its Slots were held), unknown. " +
		"Counted among the objects the rows list: the due index lists only its oldest overdue wakes, and an object past that list is counted when it reaches it, so in a mass overdue the count runs late and low. " +
		"Each replica counts its own objects, and an object handed over begins again on the replica it moves to; the deployment's is the sum. " +
		"Which objects they were is in the diagnosis's overdue_episodes, kept in the replica's memory: a restart or a rollout starts it empty."}, []string{"hold"})
	for _, hold := range fleet.OverdueHoldClasses {
		metrics.fleetOverdueEpisodes.WithLabelValues(hold)
	}
	metrics.fleetRestoreUnread = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "fleet_restore_unread_total", Help: "Objects whose recorded Progress the fleet restore read did not get, by why: redis_error, Redis answered the object's key with an error (LOADING while it loads a dataset, BUSY behind a script); unreached, the read did not reach Redis. " +
		"Such an object spends none of its restore attempts and is read again at the next publish, so a count that keeps rising is restore that is not happening, not records that are bad: a record read and found unusable is not counted here."}, []string{"reason"})
	for _, reason := range FleetRestoreUnreadReasons {
		metrics.fleetRestoreUnread.WithLabelValues(reason)
	}
	metrics.replayExpiries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "replay_expired_total",
		Help: "Slots the scheduler gave up replaying, by reason, counted when a Slot is given up. REPLAY_AGE_EXCEEDED and " +
			"REPLAY_DISTANCE_EXCEEDED are ordinary: the Slot is older than the replay window, or too " +
			"many grid points have passed since it. REPLAY_RANGE_EXPIRED is a persisted range of such " +
			"Slots being finalized after a restart or handoff. QUERY_COOLDOWN_GAP is any of these while " +
			"the degraded pool has the Query Group - its queries did not run, and the gap is the pool's: " +
			"while the pool holds it, a Slot past its distance is held rather than given up and is not " +
			"counted, and the run the hold kept is given up, and counted, when the hold ends. Builds " +
			"without the QUERY_COOLDOWN_GAP series counted a held Slot every grid point it was decided, " +
			"and the pool's gap under REPLAY_DISTANCE_EXCEEDED: the two readings do not compare. " +
			"REPLAY_WAIT_EXCEEDS_DISTANCE is a defect report and must stay at zero: the Slot was " +
			"still inside its replay window and the readiness rule would have held the read until " +
			"after that window closed, so the replay would have been dispatched, made to wait, and " +
			"then abandoned for being late. It means the settling wait and the replay window have " +
			"been derived from settings that disagree, and every Slot of that period which misses " +
			"its live deadline will be skipped for as long as they do. Read with " +
			"short_period_completion_total{completion_kind=\"GAP_SKIPPED\"}: this counter says which " +
			"of the skipped Slots were skipped by a rule rather than by falling behind.",
	}, []string{"reason"})
	for _, reason := range observability.ReplayExpiryReasons {
		metrics.replayExpiries.WithLabelValues(reason)
	}
	metrics.replayTakeovers = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "replay_takeover_slots_total",
		Help: "Slots evaluated before this process took their Query Group over from another owner, by outcome, " +
			"counted once per Slot and outcome however often it is classified, and not for a Query Group the " +
			"degraded pool holds, whose Slots past their distance the hold keeps and gives up when it ends: " +
			"replayed, because nobody here could have run them and they are within the replay age; " +
			"age_exceeded, given up on like any Slot that old; diverted, not yet at its query deadline but with " +
			"less budget left than its query takes (the group's own reading, the previous owner's as the group's read-hold record keeps it, or the configured floor), sent to " +
			"replay before it started instead of a normal attempt that could not finish. The distance rule, which gives up on Slots a " +
			"Query Group fell behind on while it held them, does not apply to these. A rollout's handover " +
			"is read here: replayed near the Slots its restart made the new owners miss, age_exceeded at zero " +
			"while a handover takes less than the replay age. Compared on the Slot's evaluation time, not on " +
			"when it became ready: one evaluated just before the takeover and ready after it counts too.",
	}, []string{"outcome"})
	for _, outcome := range observability.ReplayTakeoverOutcomes {
		metrics.replayTakeovers.WithLabelValues(outcome)
	}
	metrics.slotDiversions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "slot_diversions_total",
		Help: "Slots of Query Groups this process holds that were sent to replay before their normal read " +
			"started, by reason, counted once per Slot: readiness_late, the Slot's readiness - its settling wait " +
			"and read hold - landed so near its query deadline that less time was left than its query takes " +
			"(the group's own reading, the previous owner's as the group's read-hold record keeps it, or the configured floor), so a normal read would have been cut off at " +
			"the deadline with no data; replay reads it late but whole under a deadline of its own. A Slot due " +
			"before a takeover is counted under replay_takeover_slots_total{outcome=\"diverted\"} instead. " +
			"The group's own reading is its last whole first reads, a Slot sent here among them: its replay's whole " +
			"read is timed as the normal round in its place, when it took no longer than that round's whole budget, " +
			"readiness to the query deadline its read is cut at, the live one - longer, no normal round could read it, and the degraded pool, which " +
			"only a normal round decides, judges the group instead of every round being sent here. " +
			"Read with progress_completion_causes_total{cause=\"PRIMARY_INPUT_UNAVAILABLE\",reason=\"QUERY_TIMEOUT\"}: " +
			"the rounds counted here are the ones that no longer appear there.",
	}, []string{"reason"})
	for _, reason := range observability.SlotDiversionReasons {
		metrics.slotDiversions.WithLabelValues(reason)
	}
	// The word each round that gave up on a Slot puts on its range_gate line,
	// as a series: the log had the thirteen words and the metric had none, so
	// "which refusal is holding the Query Groups that never catch up" could
	// be read from one Slot's line and from no counter. Every outcome from
	// startup, applied included -- the rounds that did reach the builder are
	// the denominator the refusals are read against.
	metrics.rangeGateDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "range_gate_total",
		Help: "Rounds that gave up on a Slot, by what the catch-up path did with it. applied is a " +
			"range built and handed on; every other word is the condition that refused one, the same " +
			"word the round's range_gate_decided line carries as reason_code. Read the refusals " +
			"against applied: a Query Group whose rounds are all refused for one condition is a " +
			"Query Group that never catches up, and this says which condition.",
	}, []string{"outcome"})
	for _, outcome := range observability.RangeGateOutcomes {
		metrics.rangeGateDecisions.WithLabelValues(outcome)
	}
	// The preflight's result and reason, as a series: the log line and the
	// fleet's object row named them per object, and fleet-wide there was
	// only the duration histogram's count, which says how many reads ran and
	// nothing about how they ended. Every cell from startup, so a read that
	// has never timed out reads as zero rather than as an absent family.
	metrics.statePreflights = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "state_preflight_total",
		Help: "Runtime State preflight reads by how they ended: success when every series' state came back; " +
			"degraded when some did not for a retryable reason (STATE_READ_TIMEOUT is the connection's own read " +
			"timeout, STATE_READ_DEADLINE a deadline on the call that ran out first, REDIS_UNAVAILABLE the store " +
			"not answering); terminal when some cannot be read " +
			"(STATE_CORRUPT, STATE_BUDGET_EXCEEDED); failed when the store refused the request outright. One " +
			"per preflight call, not per series; the series it covered are in worker_work_total{work_kind=\"state_load\"}.",
	}, []string{"result", "reason"})
	for _, result := range observability.StatePreflightResults {
		for _, reason := range observability.StatePreflightReasons {
			metrics.statePreflights.WithLabelValues(string(result), string(reason))
		}
	}
	// The admission's result and reason, as a series, for the same reason the
	// preflight's are: a Plan whose every round is refused at admission ends
	// each round terminal and moves nothing else fleet-wide.
	metrics.stateAdmissions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "state_admission_total",
		Help: "Runtime State admission calls by how they ended: success when every mutation was admitted; " +
			"terminal when some were refused (STATE_BUDGET_EXCEEDED: the Plan's state lifetime is past the " +
			"store's ceiling or a record is past the value limit; STATE_CORRUPT: the record breaks the framed " +
			"contract); failed when the call did not complete. One per admission call: one per Plan per round " +
			"that has a mutation to write once its stable segments left their members out, more when its " +
			"mutations take more than one call, none for a Plan whose every member was left; the refused Plan, the rule and the " +
			"store's sentence with its numbers are on the state_admission line and the object row.",
	}, []string{"result", "reason"})
	for _, result := range observability.StateAdmissionResults {
		for _, reason := range observability.StateAdmissionReasons {
			metrics.stateAdmissions.WithLabelValues(string(result), string(reason))
		}
	}
	metrics.scheduleCutoverTimelinesRead = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "schedule_cutover_timelines_read", Help: "Schedule timelines the last publication cutover read to decide. Equal to the population on the first cutover of a Control Leader process, the changed set afterwards."})
	// The failure code itself is an open vocabulary and stays in the log and
	// the fleet view; the counter carries the bounded stage and category so a
	// family of failures that produces no completion at all still has a rate.
	metrics.queryFailures = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "query_failure_total", Help: "Slot attempts that failed before producing a completion, by the Coordinator stage that failed and the failure category. The failure code is in the log line and the fleet view."}, []string{"stage", "category"})
	for _, stage := range observability.QueryFailureStages {
		for _, category := range observability.QueryFailureCategories {
			metrics.queryFailures.WithLabelValues(stage, category)
		}
	}
	metrics.objectCatalogObjects = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "object_catalog_objects_total", Help: "Content-addressed catalog objects by what a write or renewal did with them: written, present (already stored under their digest) or missing (referenced but not found on renewal)."}, []string{"operation", "outcome"})
	// Keys, where redis_caller_operation_total under the three catalog
	// renewal callers counts pipelined batches: a renewal that is due for a
	// handful of timelines and one due for every one of them are a batch each.
	metrics.catalogRenewals = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "catalog_renewals_total",
		Help: "Catalog keys the Control Leader renewed, by kind and why: timeline aged (this term last renewed or wrote it a third of " +
			"the catalog TTL ago or more) or first (this term had not); object (the Query Group objects and the manifest) " +
			"and context (the output contexts) periodic, on the first refresh round of the term and every tenth after. A key a " +
			"renewal found missing is counted here and in object_catalog_objects_total{outcome=\"missing\"}."},
		[]string{"kind", "reason"})
	for _, cell := range [][2]string{{"timeline", "aged"}, {"timeline", "first"}, {"object", "periodic"}, {"context", "periodic"}} {
		metrics.catalogRenewals.WithLabelValues(cell[0], cell[1])
	}
	metrics.objectCatalogRedis = prometheus.NewHistogramVec(prometheus.HistogramOpts{Subsystem: metricSubsystem, Name: "object_catalog_redis_duration_seconds", Help: "Object catalog write or renewal duration.", Buckets: activeQGSetDurationBuckets}, []string{"operation", "result"})
	metrics.objectCatalogManifestBytes = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "object_catalog_manifest_bytes", Help: "Encoded bytes of the manifest written for the latest publication."})
	// The bytes behind object_catalog_objects_total{outcome="written"}: what a
	// publication added to the control plane's store. It is the churn rate;
	// the current catalog's objects are renewed and resident on top of it. The count alone could not answer what a longer
	// retention costs or how large a one-off rewrite was; both are bytes.
	metrics.objectCatalogWrittenBytes = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "object_catalog_written_bytes_total",
		Help: "Bytes the Control Leader wrote to the object catalog, by kind: object (Query Group execution objects and output contexts stored for the first time under their digest) and manifest (the manifest of a publication's revision, counted on every successful write, which a revision written again by a new Leader counts twice though the store renewed it). This counts churn: objects the current catalog still references are renewed every round and stay resident, apart from this rate; objects a publication replaced stay for the catalog retention, about this rate times the retention. What the store holds is the current catalog's bytes plus that. Objects stored by a batch whose pipeline then failed as a whole are not counted, so a failed round can undercount."},
		[]string{"kind"})
	for _, kind := range []string{"object", "manifest"} {
		metrics.objectCatalogWrittenBytes.WithLabelValues(kind)
	}
	metrics.objectReads = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "object_read_total", Help: "Catalog object reads by a Worker, by object kind and outcome; for a Segment, whether its Query Group was read by content and if not, why."}, []string{"kind", "result"})
	// Pre-created so that "no skew" reads as zeros, not as an absent family.
	metrics.stateGenerationSkew = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "state_generation_skew_total", Help: "Due Plans whose activation record names a state generation that disagrees with one derived elsewhere: formula (this process compiles the same Plan to another generation than the Control Leader that published it; tolerated, the record's generation governs the Slot; expected while a release rolls, a version mismatch if it persists), record (the record names a generation the Query Group object published with it does not carry; the Slot is refused)."}, []string{"kind"})
	metrics.stateCarry = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "state_generation_carry_total", Help: "History carried across a state generation that moved while its Plan stayed active. scope=plan: the Control Leader's decision per activation that commits, counted once its cutover commits (carried: every Level both versions have is carried and none's detection changed, the Plan warms up for one full Slot and its series keep their results; carried_detect_changed: the same, and some Level's detection changed, its results kept as they were decided, as Python keeps its check results across an edit; none_group_changed: the edit moved the Plan to another Query Group - its query facts changed: the query, its delay, the detection step (detect_interval), shard, named outputs, normalization or global business scope - so its old results are about other data and the Plan warms up whole; none_no_common_level: the previous version was read and shares no Level id with the new one; none_previous_unreadable: the previous version could not be read back or compiled; none_discontinuous: the Query Group is back from retirement; every none_* warms the Plan up whole). scope=series: what a Worker did on each evaluation of a series with no record under the new generation yet - counted per evaluation, not per series: a series is counted again on every evaluation until its first record under the new generation is written, so one series usually counts more than once (carried: the carried Levels' results kept; carried_across_detect: kept, some decided by the Level's previous detection; nothing_kept: none were; skipped_guard_warming and skipped_guard_gapped: a guard other than the activation's own drift guard held a carried Level of the old record WARMING, or GAPPED; each of the two starts the series over - a Level WARMING or GAPPED for its window's own holes, or under its activation's drift guard (CONFIG_DRIFT), is carried, its holes with it; old_missing: the old generation held nothing). scope=no_data_plan: the Control Leader's decision about the Plan's no-data memory and no-data end index, from the two versions of the Plan (carried: the same query, projection and alert identity, and for the memory the same no-data section, so both are read from the old generation while the new one holds none; carried_ends_only: the end index is, the memory is not because the no-data section changed; not_carried_semantics_changed: the query, projection or alert identity changed, or the edit moved the Plan to another Query Group, and the edit decides what the open alerts become; not_carried_previous_unreadable: the previous version could not be read back). scope=no_data_load: what a Worker found reading that state from the old generation (memory_carried and ends_carried: something was read; *_previous_empty: the old generation held nothing; *_previous_unreadable: it could not be read, and the Plan runs on the new generation's own state; ends_previous_not_cleared: carried entries could not be removed from the old index after they were written to the new one)."}, []string{"scope", "result"})
	for _, scope := range observability.StateCarryScopes {
		for _, result := range observability.StateCarryResults[scope] {
			metrics.stateCarry.WithLabelValues(scope, result)
		}
	}
	for _, kind := range observability.StateGenerationSkewKinds {
		metrics.stateGenerationSkew.WithLabelValues(kind)
	}
	for _, result := range sourceCompileResults {
		metrics.sourceCompiles.WithLabelValues(result)
	}
	for _, outcome := range observability.AllSourceReadOutcomes() {
		metrics.sourceReads.WithLabelValues(string(outcome.Mode), string(outcome.Reason))
	}
	for _, build := range observability.SourceRefreshBuilds {
		metrics.sourceRefreshBuilds.WithLabelValues(string(build))
	}
	metrics.drainingCursorPrunedQueryGroups = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "draining_cursor_pruned_query_groups", Help: "Replicated per-Pod view of draining Query Groups whose Progress cursor lies before the earliest Slot their Schedule timeline still holds. Such a Query Group can never find the Slot its cursor asks for, so it cannot drain by itself; the count is reported before anything acts on it. Aggregate replicas with max, not sum."})
	metrics.rebalancePlannedMoves = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "rebalance_planned_moves", Help: "Assignments the latest rebalance round on this Control Leader planned to move from the most to the least loaded ready worker. Read beside assignment_moves_total: planned and not published for more than one stabilisation window is a ready set that keeps changing. Meaningful on the Control Leader only; aggregate replicas with max, not sum."})
	metrics.shardUnawareReadyReplicas = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "shard_unaware_ready_replicas",
		Help: "Ready replicas whose registration does not declare the strategy-split contract (shard-aware.v1), as the latest " +
			"reconcile round on this Control Leader saw them. A split is published only while this is zero, and a split fleet " +
			"is collapsed to one piece per strategy while it is not. Across a rolling release it goes 0, n, 0; a rollback puts " +
			"the rolled-back replica back on it. Which replicas they are is on /api/health rebalance.shard_aware.unaware. " +
			"Meaningful on the Control Leader only; aggregate replicas with max, not sum."})
	metrics.segmentSkipAsked = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "segment_skip_asked",
		Help: "1 while the values ask the Control Leader for the segment skip word (014 B3 stage 3), 0 otherwise, as its " +
			"latest reconcile round read them. Meaningful on the Control Leader only; aggregate replicas with max, not sum."})
	metrics.segmentSkipHeld = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "segment_skip_held",
		Help: "1 while the segment skip word is asked for and held - not set on the records - because a ready replica does " +
			"not declare the contract (segment-skip.v1), 0 otherwise, as the latest reconcile round on this Control Leader " +
			"saw it. Read with segment_skip_unaware_ready_replicas: held at one is a replica a rollout left behind, whose name " +
			"is on the round's rebalance_planned line (segment_skip.unaware). Meaningful on the Control Leader only; " +
			"aggregate replicas with max, not sum."})
	metrics.segmentSkipUnawareReplicas = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "segment_skip_unaware_ready_replicas",
		Help: "Ready replicas whose registration does not declare the segment skip contract (segment-skip.v1), as the " +
			"latest reconcile round on this Control Leader saw them while the word is asked for; zero while it is not, the " +
			"gate not being read then. The word is set only while this is zero. Meaningful on the Control Leader only; " +
			"aggregate replicas with max, not sum."})
	metrics.rebalanceGap = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "rebalance_gap", Help: "Owned Query Groups on the most loaded ready worker minus those on the least loaded, as the latest rebalance round on this Control Leader saw them. Zero is even; a gap that stays above five percent of the even share across rounds is a writer that is not moving. Meaningful on the Control Leader only; aggregate replicas with max, not sum."})
	metrics.assignmentMoves = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "assignment_moves_total", Help: "Assignments the Control Leader moved to another ready worker, by reason: rebalance, a move to even the owned counts out; bytes, a feasibility move off a worker whose Query Groups' retained-byte peaks sum past its share of the pool, one per overloaded worker per round; ineligible, a move off a holder alive and READY but not eligible (a rollout that changed the capability digest); holder_gone, a placement off a holder not in the round's ready set (not READY, registration lapsed, or declining the Query Group). A Query Group placed for the first time is not a move. Each costs the Query Group at most one Slot on the old holder. holder is what held the Query Group's lease: session for a holder holding it under a worker session, no_session for one renewing its own lease (an older binary) or none."}, []string{"reason", "holder"})
	metrics.rebalancePaused = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "rebalance_paused_total", Help: "Rebalance rounds that planned moves and published none, by reason. reason=set_unstable is the ready set having changed within the stabilisation window, which is what a rolling update or a replica joining looks like; rising without end is a set that never settles."}, []string{"reason"})
	for _, reason := range AssignmentMoveReasons {
		for _, holder := range []string{"session", "no_session"} {
			metrics.assignmentMoves.WithLabelValues(reason, holder)
		}
	}
	metrics.byteOverloadedWorkers = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "rebalance_byte_overloaded_workers", Help: "Ready workers whose retained-byte load - concurrent occupancy, or the sum of peaks while a ready worker reports no high-water - is past their share of the pool in the latest round; each gives one Query Group away per round (assignment_moves_total{reason=\"bytes\"}). Meaningful on the Control Leader only; aggregate with max."})
	metrics.byteMostLoadedShare = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "rebalance_byte_most_loaded_share", Help: "The largest judged worker's retained-byte load - concurrent occupancy, or the sum of peaks while a ready worker reports no high-water (a lower bound while rebalance_byte_unread_groups is not zero) - over its share of the pool, in the latest round; above one is overloaded. Control Leader only; aggregate with max."})
	metrics.placementUnfit = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "placement_unfit_total", Help: "Placements the Control Leader made although the Query Group fit no eligible ready worker under the byte constraint's projection (retained-byte peaks reported, each unread Query Group at the round's estimate), so it went to its rendezvous choice: a placement cannot wait on a fit, and the byte constraint moves it on a later round if the worker is then overloaded. Not counted while the round has no estimate, when nothing is judged."})
	metrics.byteUnreadGroups = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "rebalance_byte_unread_groups", Help: "Query Groups with no reported retained-byte peak in the latest round on this Control Leader: they count nothing toward their worker's sum, so the byte readings beside it are lower bounds. Meaningful on the Control Leader only; aggregate replicas with max, not sum."})
	metrics.rebalancePaused.WithLabelValues("set_unstable")
	metrics.controlReadRoundTrips = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "control_read_round_trips_total", Help: "Redis round trips the Control Leader's reconcile round spent reading the records it places Query Groups from, by read: assignment (one Assignment record per Query Group of the population) or registry (the index plus one registration per ready worker). Counted where the calls are issued, so it is this round's own number and not a share of a client-wide total. Read it against control_read_keys_total on the same read: keys rising while round trips stay flat is the batch doing its job, both rising together is a batch that is not batching."}, []string{"read"})
	metrics.controlRecordReads = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "control_record_reads_total",
		Help: "Assignment records the Control Leader read, by why. It keeps a copy of the records for its term and reads one only when the " +
			"copy cannot say: term_start (a new term's first reads), entered (the Query " +
			"Group entered the population), backstop (the round's share of every record, each read at least once in sixty rounds), " +
			"conflict (a publication over it was refused as changed), unknown_outcome (a publication over it failed without saying " +
			"whether it was written), foreign_cutover (another process's activation rewrote its timeline revision, or a delta that " +
			"could not say which it rewrote had every record the copy holds read again)."}, []string{"reason"})
	metrics.controlRecordMismatches = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "control_record_cache_mismatch_total",
		Help: "Fields a backstop read found the Control Leader's copy of a record wrong on, once a record each field; presence is a " +
			"record there that the copy had absent or the other way round. content_scope, pending_content_scope and effective_at_ms " +
			"are written by a Worker promoting its pending content and are expected; any other is a write the copy missed, and the " +
			"control_reads_spent line names the Query Group and both values."}, []string{"field"})
	metrics.controlRecordConflicts = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "control_record_conflicts_total",
		Help: "Records whose publication in a reconcile round was refused because they had changed since read: settled (read again and " +
			"settled in the same round) or again (refused again, left as read for the next round). Only a write that moves the " +
			"record's revision refuses one: a publication whose answer the Leader did not get, another Leader's publication, or a " +
			"sweep that removed the record. A Worker promoting its pending content and an activation writing the timeline revision " +
			"do not, so conflicts are not the usual case of any round."}, []string{"outcome"})
	for _, reason := range observability.RecordReadReasons {
		metrics.controlRecordReads.WithLabelValues(reason)
	}
	for _, field := range observability.RecordFields {
		metrics.controlRecordMismatches.WithLabelValues(field)
	}
	for _, outcome := range []string{"settled", "again"} {
		metrics.controlRecordConflicts.WithLabelValues(outcome)
	}
	metrics.controlReadKeys = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "control_read_keys_total", Help: "Records the Control Leader's reconcile round asked for, by read. The denominator for control_read_round_trips_total; before the reads were batched the two were equal by construction."}, []string{"read"})
	metrics.controlReadDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Subsystem: metricSubsystem, Name: "control_read_duration_seconds", Help: "Wall time one reconcile round spent inside each control-plane read, by read. Reported for failed rounds too: a round that took far longer than the others is the one most likely to have failed, and leaving those out would drop them from the distribution somebody is looking at them in.", Buckets: controlReadDurationBuckets}, []string{"read"})
	for _, read := range ControlReadKinds {
		metrics.controlReadRoundTrips.WithLabelValues(read)
		metrics.controlReadKeys.WithLabelValues(read)
	}
	metrics.assignmentIndexStaleRounds = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "assignment_index_stale_rounds", Help: "Consecutive reconcile rounds in which this worker read the same Assignment index round number. Healthy values are zero and one: the Leader writes once per reconcile interval and workers read on their own interval of the same length, so a reader that runs just before the writer sees the previous round once. Two or more means the index has stopped advancing, which reads exactly like an unchanged fleet otherwise. Per worker; aggregate with max."})
	metrics.assignmentIndexWrites = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "assignment_index_write_total", Help: "Assignment index rounds the Control Leader attempted, by result."}, []string{"result"})
	metrics.assignmentSweeps = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "ownership_assignment_sweeps_total",
		Help: "Sweeps of the Assignment records by the Control Leader, by why its round swept and how it ended. trigger: term, the first round " +
			"of its term, a full sweep; retired, a Query Group of the last round's set gone from this one, a full sweep; owed, a sweep the last " +
			"left owed - a full sweep after a failed one, or a recheck by name of the records a live lease held (no SCAN). result: success or " +
			"failed. A full sweep walks the key space with SCAN, so its cost follows the store's key count, not the records': read with " +
			"ownership_assignment_sweep_scan_pages_total - pages over sweeps{trigger=term|retired} is a full sweep's walk, and an owed sweep " +
			"with no pages beside it is a recheck. Every cell exists from the start."}, []string{"trigger", "result"})
	for _, trigger := range observability.AssignmentSweepTriggers {
		for _, result := range []string{"success", "failed"} {
			metrics.assignmentSweeps.WithLabelValues(trigger, result)
		}
	}
	metrics.assignmentSweepScanPages = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "ownership_assignment_sweep_scan_pages_total",
		Help: "SCAN calls the Control Leader's Assignment sweeps made, a page of up to 500 keys each, summed over sweeps " +
			"(ownership_assignment_sweeps_total): a full sweep walks the whole key space, a recheck of held records by name makes none."})
	metrics.assignmentIndexReads = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "assignment_index_read_total", Help: "Assignment index reads by this worker, by result: fresh (round advanced), stale (same round), missing (no index or no set), invalid (unreadable)."}, []string{"result"})
	metrics.assignmentIndexConfirm = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "assignment_index_confirm_total", Help: "Changes a worker took from the Assignment index and confirmed against the Assignment records, by outcome: opened (a candidate the record confirmed), rejected (a candidate the record refused), released (a held Query Group the record confirmed gone), retained (a held Query Group the index dropped but the record still assigns here). The record always wins; rejected and retained measure how often the index was behind it."}, []string{"result"})
	metrics.assignmentRecordReads = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "assignment_record_read_total", Help: "Assignment records this worker read to learn what it owns, by path: index (only the changes the index named) or full (every record of the population, when no usable index was there). The index exists to keep the index path near zero in a quiet round."}, []string{"path"})
	metrics.scheduleCursorAdvances = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "schedule_cursor_advance_total", Help: "Attempts to move a Progress cursor past Slots nobody evaluated to the earliest Slot its timeline still holds, by outcome and by the word the skip is recorded under (reason: SCHEDULE_PRUNED, PLAN_NOT_ACTIVE, SCHEDULE_REPAIRED, SCHEDULE_REOPENED). An applied attempt is one skipped span, of however many Slots, not one Slot; in_flight says whether it also threw away a Slot in flight - a Slot that ended, named by in_flight_slot on its slot_skipped line - and is false for every other outcome. A conflict also carries the one fact that refused it (refusal), which is empty for every other outcome. Every cell exists from the start, so a zero is a reading."}, []string{"result", "refusal", "reason", "in_flight"})
	// Every outcome, every refusal of a conflict, every reason and, for an
	// applied skip, both in_flight values publish a zero from the start, so a
	// skip that never happens reads as zero and not as absent.
	for _, status := range observability.CursorAdvanceStatuses {
		refusals := []string{""}
		if status == observability.CursorAdvanceConflict {
			refusals = observability.CursorRefusals
		}
		for _, refusal := range refusals {
			for _, reason := range execution.ForwardSkipReasons {
				metrics.scheduleCursorAdvances.WithLabelValues(status, refusal, string(reason), "false")
				if status == observability.CursorAdvanceApplied {
					metrics.scheduleCursorAdvances.WithLabelValues(status, refusal, string(reason), "true")
				}
			}
		}
	}
	metrics.undrainedDrainingQueryGroups = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "undrained_draining_query_groups", Help: "Replicated per-Pod view of retired Query Groups still requiring ownership until their retirement boundary is drained; aggregate replicas with max, not sum."})
	metrics.activationHeldQueryGroups = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "activation_held_query_groups", Help: "Query Groups the publication brings back from retirement that have not drained and were held out of the activation, which went ahead for everyone else. Reported by the Control Leader on every activation attempt and on every reconcile of a publication that still holds some, so it follows the held set down to zero; a value that does not fall is a retirement that is not draining."})
	metrics.sourceStrategiesRead = prometheus.NewCounter(prometheus.CounterOpts{Subsystem: metricSubsystem, Name: "source_strategies_read_total", Help: "Strategy documents source refresh rounds asked the source for. A skipped round adds nothing; a full read adds the whole active set."})
	metrics.sourceChangeSignalAge = prometheus.NewGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "source_change_signal_age_seconds", Help: "How long ago the source's publisher last moved its change signal, in seconds by the Control Leader's clock, as of the latest refresh round. NaN when the latest round found no signal. A value that keeps growing while strategies are being saved means the signal has stopped following the source, and every skipped round since is a round that read nothing for a wrong reason."})
	metrics.activationHeldAgeSecondsMax = newLoadedGauge(prometheus.GaugeOpts{Subsystem: metricSubsystem, Name: "activation_held_age_seconds_max", Help: "How long the oldest held retirement of the latest activation attempt has waited, in seconds; zero when nothing is held."})
	metrics.algorithmEvaluations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "algorithm_evaluation_total",
		Help: "Algorithm evaluation outcomes by fixed source family and result.",
	}, []string{"algorithm_family", "result"})
	metrics.algorithmInputs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "algorithm_input_total",
		Help: "Named algorithm input completion by fixed source family, input, dependency point and result.",
	}, []string{"algorithm_family", "input_name", "dependency_point", "result"})
	// A RECOVERY envelope resolves the alert on its series at the consumer
	// whatever Level the alert stands at, so it goes only once every Level has
	// agreed. The two causes a Level withholds agreement for are the label; a
	// zero for either must be readable as "never held", so both are created.
	// A coverage fact set the observer refused is counted under the rule it
	// broke. Every rule exists from start so that zero is a reading: before
	// this counter the refusal was silent, and a deployment could not say
	// whether the shape had ever occurred, let alone which rule it fell to.
	metrics.historyCoverageRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "history_coverage_rejected_total",
		Help: "Coverage fact sets the observer refused as not describing one run, by the rule they " +
			"broke -- a count that could not have come from counting the same windows, a named window " +
			"that does not add up to its own shortfall, and so on. The refused set leaves no counts " +
			"behind; the row and the log carry the rule in their place. Every rule is created at " +
			"startup, so a zero says the shape has not occurred; a non-zero cell names a producer whose " +
			"counting has drifted from the observer's contract and is the number to read before " +
			"trusting any coverage from that build.",
	}, []string{"rule"})
	for _, rule := range observability.CoverageRejectionRules {
		metrics.historyCoverageRejected.WithLabelValues(string(rule))
	}
	// The series a run handled without summarising a window for them, by the
	// reason it could not. This is the denominator history_coverage's Levels
	// lacks: a run that resumed or could not load most of its series reports a
	// small Levels, and without this counter that reading is the same shape as
	// a small object. Both causes are created at startup, so a zero says the
	// shape has not occurred; a cell that runs with Levels low is the reading
	// that says a round described part of an object rather than all of it.
	metrics.historyCoverageUnsummarised = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "history_coverage_unsummarised_total",
		Help: "Series a run produced Level outcomes for without summarising a detection window, by cause. " +
			"resumed: State was already applied at this Slot's version, so the round was bookkeeping and not an " +
			"evaluation. constrained: State could not be loaded, so there was nothing to evaluate. Read beside " +
			"history_coverage levels -- levels plus these is what the run actually handled, and levels alone is " +
			"not how many Levels the object is watched on.",
	}, []string{"cause"})
	for _, cause := range []string{"resumed", "constrained"} {
		metrics.historyCoverageUnsummarised.WithLabelValues(cause)
	}
	// Level outcomes by kind and, for the two kinds that carry one, by
	// reason. The evaluation line's reason is the Plan's fold - one word for
	// the worst Level - so a Level suppressed by its effective time or held
	// on a warming window had no cell anywhere unless it was that word.
	// Every cell is created at start over the closed lists: the business
	// outcomes with no reason, UNKNOWN and TERMINAL over the observation
	// catalog and other.
	metrics.levelOutcomes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "level_outcome_total",
		Help: "Level outcomes the evaluation concluded, by outcome kind and, for UNKNOWN and TERMINAL, by reason. " +
			"ABNORMAL and RECOVERY carry no reason. NORMAL carries one only where the Level met its recovery windows " +
			"and was held NORMAL on an open alert: the trigger_recovery_withheld_total reason (zero_count, " +
			"no_data_last_point_unknown, source_unknown), origin derived, so a shift from RECOVERY to NORMAL is read on this family " +
			"by the rule that made it; every other NORMAL has reason empty. A reason on NORMAL is not an unjudged " +
			"Level: read UNKNOWN by outcome=\"UNKNOWN\", never by reason!=\"\". UNKNOWN by reason is the reading for a Level that was not " +
			"judged: EFFECTIVE_TIME_INACTIVE is its configured hours, EFFECTIVE_TIME_UNKNOWN a schedule that could not " +
			"be resolved, HISTORY_WARMING a window not yet full, GAP_* a guard. This counts Level outcomes per series " +
			"per evaluation, not alerts and not strategies; read a reason against level_outcome_total summed over " +
			"every cell for its share. origin says whose the reason is: physical for what this round met itself, " +
			"carried for a stored guard's reason repeated on a later round (an UNKNOWN Level held by a guard an " +
			"earlier round raised; the origin Slot is on the evaluation_completed line), derived for alarmd's own " +
			"judgement from configuration, schedule or State (EFFECTIVE_TIME_INACTIVE, HISTORY_WARMING, a withheld " +
			"recovery's reason, ...). Only UNKNOWN is ever carried.",
	}, []string{"outcome", "reason", "origin"})
	for _, outcome := range observability.LevelOutcomeKinds {
		if outcome == "UNKNOWN" || outcome == "TERMINAL" {
			for _, reason := range observability.LevelOutcomeReasons() {
				metrics.levelOutcomes.WithLabelValues(outcome, reason, observability.ReasonOriginOf(observability.ReasonCode(reason), false))
				if outcome == "UNKNOWN" {
					metrics.levelOutcomes.WithLabelValues(outcome, reason, observability.ReasonOriginCarried)
				}
			}
			continue
		}
		metrics.levelOutcomes.WithLabelValues(outcome, "", observability.ReasonOriginPhysical)
		if outcome == "NORMAL" {
			// A withheld recovery's reason, derived (LevelOutcomeLabels).
			for _, reason := range observability.RecoveryWithheldReasons {
				metrics.levelOutcomes.WithLabelValues(outcome, string(reason), observability.ReasonOriginDerived)
			}
		}
	}
	metrics.levelAbnormal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "level_abnormal_total",
		Help: "Level verdicts of ABNORMAL, by whether the detection window they were reached on was " +
			"full. The trigger decides ABNORMAL before it reads completeness: under N-of-M anomalies " +
			"counted across a hole are a lower bound, so an incomplete window never over-fires. An alert " +
			"opened on one closes by a RECOVERY whose own window evidence carries it (decision-022); " +
			"only NORMAL waits for the window to be FULL again. window=incomplete is how much alerting " +
			"rides on incomplete windows; read it against window=full, never alone, because zero of zero and zero of " +
			"ten thousand are different readings. Both series exist from start so zero is a reading. " +
			"This is the number a decision to discard state on leaving the degraded pool is judged " +
			"against: after such a change the incomplete cell should stop moving.",
	}, []string{"window"})
	for _, window := range []string{"full", "incomplete"} {
		metrics.levelAbnormal.WithLabelValues(window)
	}
	// Was trigger_recovery_held_total and
	// trigger_recovery_past_level_without_recovery_total. The gate no longer
	// holds on another Level, so a held count would read zero for ever; what
	// is left to read is how often a RECOVERY goes on beside a Level that
	// used to hold it.
	metrics.recoveryBeside = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "trigger_recovery_beside_level_total",
		Help: "RECOVERY records decided while another Level of the same record was in the named state: " +
			"level_unavailable (its state could not be established this round), level_recovering (it read " +
			"NORMAL with a triggering window still inside its recovery span), level_without_recovery (it read " +
			"NORMAL with recovery disabled). Counted by the first such Level in Level order, unavailable and " +
			"recovering before without-recovery. None of these holds the envelope: a RECOVERY is written as its " +
			"own Level's evaluation, and the alert consumer ends only an alert of that severity, recording any " +
			"other as orphaned. The first two are the records that used to wait for that Level; read them " +
			"against the consumer's orphaned count, which they bound together with the open alert set.",
	}, []string{"beside"})
	for _, cause := range []observability.RecoveryGateCause{observability.RecoveryGateLevelUnavailable, observability.RecoveryGateLevelRecovering, observability.RecoveryGateLevelWithoutRecovery} {
		metrics.recoveryBeside.WithLabelValues(string(cause))
	}
	metrics.recoveryWithheld = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "trigger_recovery_withheld_total",
		Help: "Level outcomes that met their recovery windows and stayed NORMAL while the consumer holds an open " +
			"alert on the series, by why: zero_count (the " +
			"round's own value was a count of zero from an event count, or a log count with no grouping, " +
			"whose zero is no observation; the alert recovers on a round with a count above zero, or ends by " +
			"-nodata or close), no_data_last_point_unknown (the same, on a Level written to end on no data " +
			"whose last real point is not known - opened on a build that did not keep it - so no data ends " +
			"nothing until the next real point), source_unknown (a Level written to end on no data was due to " +
			"end, and the probe of its source - the same table in the same space, the strategy's conditions " +
			"removed - could not show the source alive: an answer with a status, partial, failed, not in " +
			"time, or empty without a status; the alert stays open, and the quiet-group zero count path is " +
			"never probed). Counted per Level per evaluation, so one alert held open adds one " +
			"each round it stays open; a quiet series with no open alert is not counted, though its decision " +
			"window still carries recovery.withheld. A round whose window is not whole is unavailable with its " +
			"history reason instead, and not counted here. A zero here is a reading: every reason exists from start.",
	}, []string{"reason"})
	for _, reason := range observability.RecoveryWithheldReasons {
		metrics.recoveryWithheld.WithLabelValues(string(reason))
	}
	metrics.multiDetectRecoveryHeld = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "multi_detect_recovery_held_total",
		Help: "Recovery windows of Levels detected over several inputs that the recovery walk did not count as quiet " +
			"because of undecided rounds - rounds an input of the item could not be read for - by where the undecided " +
			"round stood: window_end, a window ending on one, stepped over without breaking the run of quiet windows " +
			"(it delays the recovery by that round only); window_inside, a window ending on a decided round whose " +
			"undecided rounds could have been anomalies enough to fire it, counted as possibly anomalous (it holds the " +
			"recovery until the window holds none, so undecided rounds in every window hold it until the data " +
			"improves). Counted per window per evaluation, summed over series: an alert of such an item that stays " +
			"open while this rises is waiting on rounds nobody could judge, and a holes-only wait does not count " +
			"here. Levels of one query never count. Every position exists from the start.",
	}, []string{"position"})
	for _, position := range observability.MultiDetectHeldPositions {
		metrics.multiDetectRecoveryHeld.WithLabelValues(string(position))
	}
	metrics.realtimeEarlyMismatches = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_event_mismatches_total",
		Help: "Records of realtime Plans an event was written for early, as their point first crossed a Level, whose period's Slot wrote another event for them as the period closed, by why (016 B5 section 3): late_point_within_lateness (the record's point is not the one the event was judged on), period_closed_partial (the Plan read the period PARTIAL, its Levels short of a provable trigger UNKNOWN), closing_not_abnormal (the record closed without an ABNORMAL event) or other (ABNORMAL with another event id). Both events reach the consumer, under one dedupe and two event ids. The early judgement waits on every period a Level's result turns on, so every reason but period_closed_partial is meant to stay at zero. A Plan whose output was withheld is not held against its early events. Every reason exists from the start.",
	}, []string{"reason"})
	for _, reason := range observability.RealtimeEarlyMismatchReasons() {
		metrics.realtimeEarlyMismatches.WithLabelValues(reason)
	}
	metrics.realtimeEarlyCompared = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_events_compared_total",
		Help: "Records of realtime Plans an event was written for early, held against the event their period's Slot wrote as the period closed, by how (016 B5 section 3): matched (the same event), mismatched (another, or none: realtime_early_event_mismatches_total says why) or resumed (not held: the Plan resumed series an earlier attempt of the Slot applied, which send no event this attempt). The denominator of the mismatches; a Plan whose output was withheld is not counted. Every result exists from the start.",
	}, []string{"result"})
	for _, result := range observability.RealtimeEarlyComparedResults() {
		metrics.realtimeEarlyCompared.WithLabelValues(result)
	}
	metrics.realtimeEarlyPoints = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_points_total",
		Help: "Realtime points first to cross a Level of their series in their period, handed to the early writer, by how each went (016 B5 section 5): fired (the record's ABNORMAL event was written early), deferred_open_period (a Level's result turns on how a period before it closes, more are open than are judged, or which are open is not known), not_abnormal (every way gives the same results, not ABNORMAL), refused_no_lease (the group's lease is not held here, is past its deadline, or is too near it for the write), state_unread, activation_not_settled (the Plan's activation is not the one its period's Slot is frozen with, or its forced warming is not over), plan_revised (the point crossed the Levels of another revision of the Plan than the Slot is frozen with), dimensions_conflict (two labels of the point are one dimension), judge_failed, write_failed, queue_full (the point found the early queue full and was filed all the same), not_admitted (its period's delivery admits no record of its series: its targets or groups as resolved now leave it out) or slot_applied (its period's Slot applied the series, and wrote its event, before it was judged). Every point not fired is judged by its period's Slot as it closes; fired against deferred_open_period is how much the open periods hold back.",
	}, []string{"result"})
	for _, result := range observability.RealtimeEarlyPointResults() {
		metrics.realtimeEarlyPoints.WithLabelValues(result)
	}
	metrics.realtimeEarlyBatches = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_batches_total",
		Help: "Batches the early writer took its points in: the points of one Query Group's period that arrived together, read for, judged and written together (016 B5 section 10). realtime_early_points_total less its queue_full, which are in none, over this is the points a batch; near 1 while many series cross at once says they are not taken together.",
	})
	metrics.realtimeEarlyFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_failures_total",
		Help: "Realtime points the early writer counted judge_failed or refused_no_lease (alarmd_realtime_early_points_total), by why (016 B5 section 9.5). judge_failed by the step of the judgement that failed: period_slot (its period's Slot, the frozen Plan, could not be read), delivery, revision, bindings, inputs (not built, or not whole), activation (could not be read), state_item, effective_time, evaluation (not asked, or no result known), event, record (the point's record could not be formed), verdict (the judge answered a reason or an event the writer does not take) or other (an error naming no step). refused_no_lease by how the lease refused the write: not_held (not held here), confirm_refused (past its deadline, and a confirmation did not move it on) or sink_deferred (too near it for the batch). Each failure has a line, the first of a result and cause in a minute, the rest of that minute counted on its next (stage realtime_early_failed). Every point counted here is judged by its period's Slot as it closes.",
	}, []string{"result", "cause"})
	for _, cell := range observability.RealtimeEarlyFailureCells() {
		metrics.realtimeEarlyFailures.WithLabelValues(cell[0], cell[1])
	}
	metrics.realtimeHolds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_holds_total",
		Help: "Realtime Query Group holdings by what each came to (016 B6 section 2): held (its buckets held from the period its Progress' next Slot reads, its topic's reader handing it its points), not_realtime (its Slot reads no realtime input), progress_unread or plans_unread (its Progress, or the Plan its next Slot would freeze, could not be read; counted every retry), prime_timed_out (its tenant's CMDB facts were not in hand within the bound; held all the same), hold_refused (the frozen Plan is not one the period source would close, or a Plan of it is not its own), reader_unopened (its topic's reader could not be opened; counted every retry), superseded (let go of before it held), released (let go of as the worker let go of the group) held_again (held again without its holding before let go of - the worker lets go of a group before it holds it again, so this says it did not; the holding before keeps the group's points until the one after is held) or revised (a Slot of the group - or the runtime, a minute after none - froze other Plans than it is held or was refused for: another revision, Plan set, topic or target; it is held again for them, in place on the topic it reads, and what that comes to is counted beside). Where a group long not held waits is the realtime_hold_waiting line.",
	}, []string{"result"})
	for _, result := range realtimeruntime.HoldResults() {
		metrics.realtimeHolds.WithLabelValues(result)
	}
	metrics.realtimeChannelReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_channel_reads_total",
		Help: "The Leader's reads of the realtime channel records, each round with the strategies, by outcome (016 section " +
			"8): ok, absent, schema_unsupported or failed once a read, and record_malformed, " +
			"record_schema_version_unsupported or record_source_kind_unsupported once each record an ok read refused. A " +
			"read not ok keeps the records the last good read returned.",
	}, []string{"result"})
	for _, result := range controlplane.RealtimeChannelReadResults() {
		metrics.realtimeChannelReads.WithLabelValues(result)
	}
	metrics.realtimeEarlySlotReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_early_slot_reads_total",
		Help: "How the early judge came by the Slot of each early point's period (016 section 8): read, from the store, or " +
			"kept, from a point of the period before. A group's period is read about once a period, again after a Slot of " +
			"other revisions, and every few seconds while its Plans are frozen with revisions none of its Slots has come " +
			"with yet. It does not tell a judge shown its Slots' contracts from one shown none: a group never shown one " +
			"takes its first read as confirmed and is read once a period all the same.",
	}, []string{"result"})
	for _, result := range observability.RealtimeEarlySlotReadResults() {
		metrics.realtimeEarlySlotReads.WithLabelValues(result)
	}
	metrics.realtimeLatency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: metricSubsystem, Name: "realtime_latency_seconds",
		Help: "Seconds from a realtime point's message written to Kafka to what came of it, by path (016 section 8): early, " +
			"an event written early, from its point's message, once an event; close, a period handed over to its Slot, " +
			"from the latest message of its points, once a period - mostly the wait for its watermark, its Slot's " +
			"judging and writing not in it. A point whose message's timestamp is not known is not counted; one the clock " +
			"puts before its message is counted as 0 and in realtime_latency_clock_skews_total.",
		Buckets: realtimeLatencyBuckets,
	}, []string{"path"})
	metrics.realtimeLatencyClockSkews = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_latency_clock_skews_total",
		Help: "Realtime latencies the clock put before their message's Kafka timestamp, by path (016 section 8), each counted " +
			"as 0 in realtime_latency_seconds: a producer whose clock runs ahead of the worker's, for a topic whose " +
			"messages carry their CreateTime. While it grows the latency histogram reads short.",
	}, []string{"path"})
	for _, path := range realtimeperiod.LatencyPaths() {
		metrics.realtimeLatency.WithLabelValues(path)
		metrics.realtimeLatencyClockSkews.WithLabelValues(path)
	}
	metrics.realtimePeriodCloses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_period_closes_total",
		Help: "Periods of realtime Query Groups handed over to their Slots, by how each closed (016 section 8): watermark " +
			"(every partition read past the period's end and L) or clock (its watermark had not come ClockLag after that, " +
			"the period read PARTIAL). Each period once.",
	}, []string{"by"})
	for _, by := range realtimeperiod.ClosedByValues() {
		metrics.realtimePeriodCloses.WithLabelValues(by)
	}
	metrics.realtimePartialPeriods = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_partial_periods_total",
		Help: "Periods of realtime Query Groups handed over read PARTIAL, by each reason one of its Plans read it by (016 " +
			"section 8): over_quota, plan_changed, plan_added, period_closed_by_clock, coverage_gap, decode_failed (a " +
			"message of its topic that could not be decoded may have held some of its points), phase_not_ok_vm_present, " +
			"topic_silent_vm_present, crosscheck_failed, vm_read_failed (its stream fell short and the aggregate path, " +
			"read for it, did not answer whole: 016 B13) or salt_switchover (its stream fell short within a salt " +
			"switchover of its table, the aggregate path not read). A period of several reasons counts " +
			"once under each; one its group reads PARTIAL counts under the group's reason for all its Plans.",
	}, []string{"reason"})
	for _, reason := range realtimeperiod.PeriodPartialReasons() {
		metrics.realtimePartialPeriods.WithLabelValues(reason)
	}
	metrics.realtimePoints = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_points_total",
		Help: "Realtime points by what became of each for a group its topic hands it to, once a group (016 B6 section 4): accepted, late_after_close, replay_skipped, over_quota, not_held or plan_revised as its buckets filed it for the Plans of the group that admitted it; otherwise, for the first Plan reading its metric, not_referenced (no Plan of the group reads its metric; a row of a metric no group on the topic reads is not projected and counts once a group, so a flat plugin row is one count, not one a host), not_owned (its series is another piece's of a split group), salt_invalid (the point of a group split by salt has no salt, or one outside 0 to 127), scope_rejected (its series is outside the space its strategy is scoped to: the space route's filter on its table, as the unified query filters the polled read; judged before the conditions), condition_rejected (its labels pass no condition group of the item), target_rejected (the admission chain the point stream runs turns it away: its monitoring target where facts the point has decide it, or its host's status; a host the CMDB cache does not hold yet is left to the Slot) or dimensions_conflict (two labels of it are one dimension).",
	}, []string{"outcome"})
	for _, outcome := range realtimeruntime.PointOutcomes() {
		metrics.realtimePoints.WithLabelValues(outcome)
	}
	metrics.realtimeCatchUps = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_catchups_total",
		Help: "Catch-ups of realtime Query Groups taken over while their topic's reader read ahead of them, each read from the group's start up to where its partitions stood as it registered (016 B6 section 3), by how each ended: done (every partition read up to there), failed (a partition whose placing failed or that the client closed, or the catch-up not opened: what it did not read is a coverage gap of the group) or released (the group let go of first). A topic runs two at once; more wait their turn.",
	}, []string{"result"})
	for _, result := range realtimeruntime.CatchUpResults() {
		metrics.realtimeCatchUps.WithLabelValues(result)
	}
	metrics.realtimeRefreshes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_partition_refreshes_total",
		Help: "Refreshes of realtime topics' shared readers, a third of the freshness apart, by how each went (016 B6 section 7b): ok (the topic's partitions listed, any new one read, and each read partition's end confirmed) or failed (the cluster's metadata or a partition's newest offset could not be read). A partition whose end goes unconfirmed past the freshness reads not caught up and its periods close by the clock, so failed beside periods closed by the clock says why.",
	}, []string{"result"})
	for _, result := range realtimeruntime.RefreshResults() {
		metrics.realtimeRefreshes.WithLabelValues(result)
	}
	metrics.realtimeSaltWidened = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_widened_total",
		Help: "Pieces of realtime Query Groups split by salt that read more than their own partitions for a window, as each was put on its topic, by why (016 section 4): whole_topic (the process knew no P of the topic before - started since, or the topic's first group split by salt - so the piece reads every partition, the rows of its salts possibly in any), previous_partitions (it knew another P, so the piece reads that P's partitions of its salts beside its own); and partitions_mismatch, counted once a whole_topic window, when the partitions the shared reader lists differ from the piece's P - partitions added to as the process started. A window ends once the group committed past it; reading more is read only, the rows of other salts counted not_owned.",
	}, []string{"reason"})
	for _, reason := range realtimeruntime.SaltWidenReasons() {
		metrics.realtimeSaltWidened.WithLabelValues(reason)
	}
	metrics.realtimeDecodeFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_decode_fallbacks_total",
		Help: "Realtime topics a Control Leader held to polling as failing to decode (016 section 5.6, " +
			"REALTIME_DECODE_FAILING), by the reason the first worker by name reported (not_latin1_text, " +
			"not_avro_container, codec_unsupported, block_corrupt or schema_unsupported): each hold begun, a topic held " +
			"anew or let back after its hold and failing again. Which topics are held, since when, until when and how " +
			"many times retried is in fleet.get. Every reason exists from the start on a Control Leader.",
	}, []string{"reason"})
	for _, reason := range realtimeinput.DecodeFailureReasons() {
		metrics.realtimeDecodeFallbacks.WithLabelValues(reason)
	}
	metrics.realtimeDecodeFailingTopics = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "realtime_decode_failing_topics",
		Help: "Realtime topics a Control Leader holds to polling as failing to decode as its latest source round " +
			"decided (016 section 5.6): their REAL_TIME items are polled, REALTIME_DECODE_FAILING, until each hold ends. " +
			"0 while every topic read decodes.",
	})
	metrics.realtimeRouteSwitches = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_route_switches_total",
		Help: "REAL_TIME items a Control Leader's successful publication moved between their two reads, by direction " +
			"(016 B7 section 5): to_realtime, from polled to read from their table's topic in process; to_polled, the " +
			"other way - the realtime input gate closed, the channel stopped applying the item, or its shape changed. " +
			"Counted by item (strategy, item, query_md5) against the last publication the Leader made in its term: a new, " +
			"removed or edited item is no switch, a publication lost to another Leader counts nothing, and a term's first " +
			"publication is its baseline (the realtime_route_baseline line) and counts nothing either.",
	}, []string{"direction"})
	for _, direction := range controlplane.RealtimeRouteDirections() {
		metrics.realtimeRouteSwitches.WithLabelValues(direction)
	}
	metrics.realtimePieceSplits = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_splits_total",
		Help: "Realtime Query Groups a Control Leader's successful publication split into more pieces, by why (016 B9 " +
			"section 11, 3c): observed, its pieces' (series, Plan) records past 0.8 of the least of their bounds; " +
			"n_max_zero, a piece's bound of zero, a share that holds not one, which doubles the pieces and waits for the " +
			"new pieces' readings before another step. A split is not joined back; each is a realtime_piece_split line " +
			"naming the group, the pieces it had and has, and why. A publication lost to another Leader counts nothing.",
	}, []string{"reason"})
	for _, reason := range controlplane.RealtimePieceSplitReasons() {
		metrics.realtimePieceSplits.WithLabelValues(reason)
	}
	metrics.realtimeSaltGroups = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_groups", Help: "Realtime Query Groups the current publication of a Control Leader splits by salt (016 section 4), as its last successful publication set it. Rolling back to a binary that does not read a salt split waits for this to read 0 on every Leader and stay there for 30 minutes (RealtimeSaltSoftHold) after turning salt_mode_acks_key off; fleet.get lists the groups by cluster, topic and table. A replica that does not lead reads 0."})
	metrics.realtimeSaltHeld = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_held_groups", Help: "Realtime Query Groups of more than one piece the current publication of a Control Leader does not split by salt, or keeps split by salt though a soft condition fails, by why (016 section 4): unknown, acks_off, version_short, not_salted, window_open, partitions_unknown, partitions_changed, partitions_too_few, unsalted, salted_short. A hard condition - acks_off, window_open, not_salted, unsalted, partitions_changed, partitions_too_few - sends a group back by series hash at once; a soft one - unknown, version_short, partitions_unknown - keeps one split by salt for up to 30 minutes in a row; salted_short only keeps a group out. fleet.get names each group's reason."}, []string{"reason"})
	metrics.realtimeSaltEntered = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_entered_total", Help: "Realtime Query Groups a Control Leader's successful publication split by salt that its publication before did not (016 section 4): each a re-split, its pieces read anew."})
	metrics.realtimeSaltLeft = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_left_total", Help: "Realtime Query Groups a Control Leader's successful publication no longer splits by salt that its publication before did, by why (RealtimeSaltHeldReasons, 016 section 4): each a re-split back by series hash."}, []string{"reason"})
	for _, reason := range controlplane.RealtimeSaltHeldReasons() {
		metrics.realtimeSaltHeld.WithLabelValues(reason)
		metrics.realtimeSaltLeft.WithLabelValues(reason)
	}
	metrics.realtimeSaltAcksWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_salt_acks_writes_total", Help: "A Control Leader's writes of its confirmations to metadata that a table may turn salt off or change its key (salt_mode_acks_key, 006 design 7.2 item 3), once a source round, by how each went: ok, or failed - the next round writes again, and the hash keeps the last one written until its TTL."}, []string{"result"})
	for _, result := range controlplane.RealtimeSaltAcksWriteResults() {
		metrics.realtimeSaltAcksWrites.WithLabelValues(result)
	}
	metrics.realtimeMetricFieldsOmitted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_metric_fields_omitted_total", Help: "A worker's host basic topics whose metric fields - those every schema of their messages over the last window reads as a number every row has (016 section 5.6) - its registration leaves out, at each renewal, by why: too_many_fields, more than 512; registration_bytes, the registration's room for them spent on the topics before. A topic left out holds no strategy of it to polling (REALTIME_FIELD_UNSUPPORTED): its messages are refused for a metric they cannot give, as before."}, []string{"reason"})
	for _, reason := range ownership.RealtimeMetricFieldsOmittedReasons() {
		metrics.realtimeMetricFieldsOmitted.WithLabelValues(reason)
	}
	metrics.realtimeSeriesPlanReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_series_plan_reads_total",
		Help: "A Control Leader's source rounds' reads of the realtime Query Groups' (series, Plan) readings, by how each " +
			"went (016 B9 section 11, 3c): ok, read from the replicas the last ownership round settled as the groups' " +
			"owners; failed, the fleet store could not be read; owners_unknown, no owners of the Leader's term, older than " +
			"two reconcile intervals or none recorded yet. A round that is not ok has no group's reading: it splits none " +
			"further and joins none back, so a group that should be split and is not is either a read here or readings " +
			"short of the split. Read only while the realtime input is admitted.",
	}, []string{"result"})
	for _, result := range controlplane.SeriesPlanReadResults() {
		metrics.realtimeSeriesPlanReads.WithLabelValues(result)
	}
	metrics.realtimePieceInherited = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_inherited_total",
		Help: "Rounds of a piece's Slot that read its sources for what its Plan stands under, by what it read (016 B9 6.1): kind=gap (the Plan's gap marker) or no_data (its no-data memory); and how it took them up: result=inherited (its sources held a hole, and the Plan stood under it), source_empty (they held nothing to carry: no marker on any level, or one cleared), source_unread (a source could not be read: the Plan stood under its own marker, and starts from nothing where the round writes that; a no-data memory is waited for as an unsettled source is, and counted once the wait ends, or at once where a re-split joined several sources back), source_unsettled (a source group had not settled past the cutover as the wait for it ended, and what it held then was taken), consumed_unread (which of the group's Plans consumed their sources could not be read: the Plan stood under its own marker), source_unreadable (no_data only: a source held a memory this build cannot read, and the Plan started from nothing at once), merged (no_data only: several sources joined back held memories, merged into one record the Plan stood under), truncated_over_limit (no_data only: that merge held more groups than the Plan's bound keeps and dropped the latest-ranked past it, kept and dropped on the realtime_piece_sources_truncated line) or split_uncleared (no_data only: a Plan joined back unsplit could not clear what its split kept of its groups spanning pieces; its sources stay unconsumed and the next round clears again). A Plan reads its sources each round until it has consumed them, and none once its own marker is newer than them; an early judgment's reads are not counted.",
	}, []string{"kind", "result"})
	for _, kind := range observability.PieceInheritedKinds() {
		for _, result := range observability.PieceInheritedResults() {
			metrics.realtimePieceInherited.WithLabelValues(kind, result)
		}
	}
	metrics.realtimePieceNoDataCross = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_no_data_cross_total",
		Help: "Rounds of piece 0 of a split no-data Plan judging its split's groups spanning pieces one period behind its Slot, by how each went (016 B9 section 6.2): result=judged (every piece recorded the period whole and piece 0 judged it), before_cutover (the period was before the split's cutover and no piece of it recorded it: not judged, nothing stuck), or why the watermark stood: record_missing (a piece wrote no record of the period: it has not run it yet, or ran it on a build without the split), record_unreadable (a record this build cannot read, a rolling upgrade's), piece_incomplete (a piece recorded the period incomplete), read_failed (a read of the split failed), groups_unreadable (a piece's hash of groups of a shape this build does not know: refused by name, not read some other way), roster_missing, roster_unreadable, roster_snapshot_skew, roster_digest_mismatch (a target roster's pieces' accounts: one not there, one this build cannot read, accounts of hosts snapshots of different times, of one snapshot and different rosters). The watermark, since when it stood, at which piece and why are on the split's watermark key, for the CLI to read.",
	}, []string{"result"})
	for _, result := range nodata.CrossPieceJudgeResults() {
		metrics.realtimePieceNoDataCross.WithLabelValues(result)
	}
	metrics.realtimePieceCrossConfirmations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_cross_confirmations_total",
		Help: "Reads of a split's confirmed watermark by a piece of a split no-data Plan at its Slot's start, by what they read (016 B9 section 6.2, item 4): result=known (the watermark, and the returned groups it passed), returned_unread (the watermark, its returned hash not read: nothing dropped from it this round), missing (piece 0 has written none for the split, or it expired), unreadable (one this build cannot read) or read_failed (the read failed). All but known and returned_unread are an unknown watermark: the piece forgets nothing this round.",
	}, []string{"result"})
	for _, result := range nodata.CrossPieceConfirmationResults() {
		metrics.realtimePieceCrossConfirmations.WithLabelValues(result)
	}
	metrics.saltSwitchoverReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "salt_switchover_reads_total",
		Help: "Reads of the strategy cache's record of the tables' salt switchovers (<prefix>.salt_switchovers) a worker holds to skip a polled round that reads across one (016 section 5.7), by what each came to: result=ok, absent (no hash: every deployment without salt, as normal as ok), schema_unsupported (a hash of another schema: the copy held kept), failed (the read failed: the copy held kept), or record_malformed (a table's record, or an entry of it, refused by name: the good entries of one kept, the copy held of one refused whole; the table is named on the worker's warning line).",
	}, []string{"result"})
	for _, result := range saltswitch.ReadResults() {
		metrics.saltSwitchoverReads.WithLabelValues(result)
	}
	metrics.saltSwitchoverRounds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "salt_switchover_rounds_total",
		Help: "Due Plans decided against the tables' salt switchovers a worker holds, at each attempt of a polled round (016 section 5.7): result=skipped (an input of it reads across a switchover of a table it reads: the round completes SALT_SWITCHOVER, its input unavailable, nothing judged and its state kept), skipped_tenant (an input of it reads tables not all known - a PromQL expression or a query clause naming a data label the switchovers' publisher does not resolve (__data_labels__) - and it was skipped for a switchover of its tenant's; a resolved label is judged as a table, by its own field), or unresolved (such a Plan whose tenant has switchovers none of which it reads across: judged). A Plan nothing is held against is not counted.",
	}, []string{"result"})
	for _, result := range saltswitch.RoundResults() {
		metrics.saltSwitchoverRounds.WithLabelValues(result)
	}
	metrics.sourceStrategiesRemoved = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_strategies_removed_total",
		Help: "Strategies the control Leader's publications took out of the Catalog for being absent from the strategy list, by what took each out: cause=departed_mark (the list's writer marked it disabled or deleted under <prefix>.departed_strategies, no earlier than the change signal of the last read that listed it, for a change saved after the version last listed, and a round of the writer begun after the mark has completed (<prefix>.strategy_refreshed_at): out on the round that reads both, about a minute after the writer's marking round, REMOVED with reason DEPARTED_MARK), grace_expired (absent for the whole removal grace, ten minutes, under a writer that makes no publication statement) or writer_statement (absent from a list its writer states it holds the last good document for: out at once). Counted on the round that published the removal; the source_withheld line names each strategy with its reason.",
	}, []string{"cause"})
	for _, cause := range controlplane.StrategyRemovalCauses() {
		metrics.sourceStrategiesRemoved.WithLabelValues(cause)
	}
	metrics.sourceDepartedMarkLookups = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_departed_mark_lookups_total",
		Help: "Lookups of an absent strategy's departure mark by the control Leader's source rounds, one per absent strategy per round that asked, by what each came to: result=removed (a mark that ends its removal grace), none (no mark), stale (a mark written before the last listing the strategy left: an earlier departure it came back from), unlisted (a mark, but the listing it left is not known - first found absent on a term's first read), superseded (a mark for a change the version last listed was saved at or after: the writer took out a strategy it had already published again), unversioned (a mark that does not say when its change was saved, or a version whose saving time is not known), unconfirmed (a mark no round of the writer begun two seconds or more after it has completed yet, or a writer that leaves no <prefix>.strategy_refreshed_at: nothing that writes the list has looked at the strategy since it marked it), invalid (a mark that does not decode) or read_failed (the read of the marks, or of the writer's round completion a mark waits on, failed). All but removed leave the strategy to the grace. Asked only for strategies absent from the list, field by field, and never under a writer's publication statement: a round with nothing absent asks nothing; the writer's round completion is read once a round, and only when a mark waits on it.",
	}, []string{"result"})
	for _, result := range controlplane.DepartedMarkLookupResults() {
		metrics.sourceDepartedMarkLookups.WithLabelValues(result)
	}
	metrics.realtimePieceCrossBehind = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_cross_behind_total",
		Help: "Rounds of piece 0 of a split no-data Plan that judged a period two or more periods behind the latest round some piece of its split had written (016 B9 section 6.2): such a piece may have lost a group twice since the period, and keeps the latest gap alone, so a group away in both gaps is read as seen in the period - an absence missed, never one said falsely. Counted where piece 0 read the pieces' memories by name; the rounds are judged as any other.",
	})
	metrics.realtimePieceConsumedReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_piece_consumed_reads_total",
		Help: "Slots that read which of their group's Plans consumed their pieces' sources themselves, their request not saying, by why (016 B9 6.1): reason=supplement (a supplement's request), expired_range (an expired range's) or unknown (any other: a Slot navigated from its Progress carries them, so a hop between dropped them). Each is one more Progress read.",
	}, []string{"reason"})
	for _, reason := range observability.PieceConsumedReadReasons() {
		metrics.realtimePieceConsumedReads.WithLabelValues(reason)
	}
	metrics.realtimeSlotsRefused = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_slots_refused_total",
		Help: "Realtime Slots of groups whose holding was refused, by why (016 B6 section 7b), judged on the query service in the channel's place unless it is hold_refused (016 B17, realtime_vm_reads_total trigger=unconfigured): realtime=input_unconfigured (the worker is configured to read no realtime input), realtime=cluster_unconfigured (the cluster the group's channel names is not one the worker is configured with; the realtime_hold_refused line names it) or realtime=hold_refused (the group's frozen Plan cannot be held). Such a Slot waits for no reader: no wait would hold its group.",
	}, []string{"detail"})
	for _, detail := range realtimeperiod.RefusalDetails() {
		metrics.realtimeSlotsRefused.WithLabelValues(detail)
	}
	metrics.realtimeVMReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_vm_reads_total",
		Help: "Periods of realtime Query Groups read from the aggregation link as they were handed over (016 B13), once a period as it was concluded, by why: trigger=phase_not_ok or topic_silent (the channel not healthy), series_drop (the stream carried fewer series than the group's baseline, the most its last five judged periods were judged on), take_over (the first period a worker closed after taking the group over, read to seed the baseline), or the channel not read whole, the period judged on the link in its place (016 B17): closed_by_clock (its reader behind past the time a period waits for it), coverage_gap (a stretch of the topic gone within it), decode_failed (a message of it not decoded), not_held (its reader not open here) or unconfigured (the worker not configured with its cluster); and by what it was judged on: result=vm_judged (the aggregation link held a series the stream did not carry, and the period was judged on the stream's records merged with its points), realtime_kept (it held none the stream did not: the stream's own), vm_absent (it held none: the stream's own, no data when the stream carried none), vm_short (the channel not read whole and the two together held fewer series than the baseline: judged on what they held, no absence judged, and asked for again), failed (it did not answer whole: the period read PARTIAL vm_read_failed - or unavailable, where the group is not held here - and asked for again where a later read may be answered, or, a take_over read, judged on the stream's own) or switchover_skipped (the period reaches into a salt switchover of its table: not read, the period read PARTIAL salt_switchover). A healthy group whose stream is whole is read for nothing and counts nothing.",
	}, []string{"trigger", "result"})
	for _, trigger := range realtimeperiod.VMReadTriggers() {
		for _, result := range realtimeperiod.VMReadResults() {
			metrics.realtimeVMReads.WithLabelValues(trigger, result)
		}
	}
	metrics.realtimeVMReadFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_vm_read_failures_total",
		Help: "Reads of the aggregation link for a realtime period (016 B13) that did not answer whole, each read once, by why: reason=permit_unavailable (no query permit of the process's by the read's deadline, or its queue full: nothing sent), timeout (the read's own deadline - ten seconds, its permit wait included - passed, or the query service answered 504 or 408), unavailable (the request or its body failed in transport, or another error status), rejected (the query service refused the read as written), partial (the answer said it is partial, or not whether), status (the answer named a status in place of series), response_limit (a series, or the answer, past the query client's response limits), retained_refused (holding a series it read was refused by the Slot's retained share or the pool, as a polled series is), malformed (not an answer to the read) or invalid_request (the read could not be asked). A first read short of a permit is read again at the period's start + 150; every other concludes its period, counted in realtime_vm_reads_total as result=failed.",
	}, []string{"reason"})
	for _, reason := range realtimeperiod.VMReadFailures() {
		metrics.realtimeVMReadFailures.WithLabelValues(reason)
	}
	metrics.realtimeIdentityChecks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_identity_checks_total",
		Help: "Comparisons of a realtime group's series as the stream carried them and as the aggregation link holds them, named by the identity the group's facts derive, made on every read of the aggregation link that answered whole (016 B14): result=consistent (every series alike, or one side short of series altogether), mismatch_structural (no series alike, every pair differing by the same labels the same way, every series of the side with more carrying them), mismatch (pairs differing by labels short of that shape), incomparable_no_realtime, incomparable_no_vm (a side held no series) or incomparable_leftover (series of both sides left and none pairing), or incomparable_label_sets (the series left of a side in more label-name sets than a comparison pairs by, which bounds its cost). A mismatch is the polled and the realtime read naming one series twice.",
	}, []string{"result"})
	for _, result := range realtimeperiod.IdentityResults() {
		metrics.realtimeIdentityChecks.WithLabelValues(result)
	}
	metrics.realtimeCoverageGaps = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_coverage_gaps_total",
		Help: "Coverage gaps realtime Query Groups carried in as they were taken over: what a catch-up could not read of a partition - data the topic no longer held where it was placed, or the span a failed partition did not reach - kept in the group's progress so a period it overlaps reads PARTIAL (coverage_gap). Each is also a line with the group, partition and span.",
	})
	metrics.realtimePartialUnavailable = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "realtime_partial_unavailable_levels_total",
		Help: "Levels of realtime Plans whose point, in a period read PARTIAL, crossed the Level short of its trigger and was " +
			"written as a hole rather than an anomaly. A PARTIAL period proves an ABNORMAL from the points that came back " +
			"but an UNKNOWN Level may write no anomalous fact of an input not whole (016 design B3b, way 2), so such a " +
			"crossing does not count in the windows after it: an alert of a trigger of several in a window can open a " +
			"period later than its points crossed. Counted per series per period; it says how often that delay happens, " +
			"which decides whether the result contract is to take a proven anomalous fact for an UNKNOWN Level.",
	})
	metrics.multiDetectUndecided = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "multi_detect_undecided_total",
		Help: "Rounds of items detected over several inputs that could not be decided, one per series whatever its Levels - the Levels share their inputs, and an input with nothing to judge at the round - not read, or read without the series - leaves every Level undecided alike - by why: " +
			"input_missing, every input read whole and one holding nothing of the series at the round (a pod with no memory " +
			"limit beside its CPU, say); input_partial, an input came back PARTIAL; input_error, an input was not read - timed " +
			"out, unavailable, refused; input_stale and key_ambiguous are kept for inputs of different periods and for series a " +
			"key does not name alone, and stay at zero while every input reads at one period by exactly the common dimensions. " +
			"Such a round neither fires nor recovers its alert, and is written as a point the Level could not use. Levels of " +
			"one query never count. Every reason exists from the start.",
	}, []string{"reason"})
	for _, reason := range observability.MultiDetectUndecidedReasons {
		metrics.multiDetectUndecided.WithLabelValues(string(reason))
	}
	metrics.noDataEnd = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "no_data_end_total",
		Help: "What the no-data end index did, by outcome: sent (series whose end event the sink took, for a level " +
			"written to end on no data, the series absent from complete answers through the recovery span - taken " +
			"by the broker, not ended by the link, which finds no active alert for one already closed), not_open " +
			"(entries removed because the consumer no longer holds their alert - closed by hand, by effective " +
			"time, by the absent or superseded-identity close - nothing sent), overflow (open alerts not indexed, " +
			"the Plan's index full; they stay open while their group is absent), unavailable (Plans whose index " +
			"could not be read or written that round; nothing decided on it), send_failed (series whose end the " +
			"sink did not take; sent again on the next complete round), undecodable (entries this build could not " +
			"read, left to the alert's own end), unjudged (absent entries a complete round could not decide on " +
			"because the consumer's set could not be judged - not read yet after a handover, or no Console; " +
			"nothing sent or removed), source_unknown (absent entries whose end was due and was held because the " +
			"source could not be shown alive; the entry stays, " +
			"nothing is sent, the next round asks again), level_not_open (absent series none of whose due levels is " +
			"the level the alert is at, the lowest open level id: the consumer ends an alert only on its own level, " +
			"so nothing is sent and the entries are removed); and, of an alert closed because its series is gone, " +
			"stale_closed (alerts whose close the sink took), source_fallback (entries closed a day past their " +
			"last point with the source still not shown alive), seeded (alerts open before the index kept them, timed " +
			"from the round that finds no series of theirs), seen_since (due entries whose series' own State says it " +
			"reported since: the index was behind; set right, nothing closed), state_unread (due entries held because " +
			"that State could not be read), across_pieces (due entries a piece of a split strategy holds because " +
			"another piece may be reading a series of their alert: such an alert is not closed while its strategy is " +
			"split), record_missing (absent entries of open alerts that alarmd's own record of its open alerts lacks), " +
			"closed_unrecorded (of the alerts of stale_closed, those that record did not hold as they were closed: it " +
			"lacked them, or it was not known), " +
			"retimed (entries timed anew after a round whose word of their alert is missing - this process's first of " +
			"the Plan, or one the index did not get - the alert seeded or possibly of several series, so that no " +
			"series' State answers for it). " +
			"Counted in series or entries, per round. Every outcome exists from start.",
	}, []string{"outcome"})
	for _, outcome := range observability.NoDataEndOutcomes {
		metrics.noDataEnd.WithLabelValues(outcome)
	}
	// The recovery gate: does the consumer hold an open alert on the series
	// at all. Every outcome is pre-created so
	// a zero reads as "never happened", and not_configured in particular has
	// to be readable at zero: on a production worker it is the wiring having
	// come apart, and an absent series would hide exactly that.
	metrics.openAlertGate = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "trigger_open_alert_gate_total",
		Help: "RECOVERY records, by what alarmd's copy of the consumer's active alerts decided: " +
			"passed (an open alert on the series; the envelope went), passed_one_time_close (the one close of a " +
			"group the target dropped, let through without the consumer's copy vouching for it: about one per " +
			"dropped group, more only when that round's no-data memory write failed and the round ran again; an " +
			"orphan at the consumer where it holds no such alert), held_no_open_alert (none; nothing to " +
			"resolve, no envelope), held_fingerprint_unknown (the series identity the consumer keys alerts by " +
			"could not be built; held and named rather than read as absent), held_level_not_open (every Level the " +
			"record recovers is one the series' open alert does not have open, so the consumer would drop it as an " +
			"orphan; held, no envelope), not_configured (the evaluation ran " +
			"without a set; the envelope went as before the gate -- on a production worker this is a wiring " +
			"fault), protocol_not_gated (the Plan publishes the compatibility protocol, which has no RECOVERY " +
			"message: the set was not asked and the envelope is not built; output_events_without_message_total " +
			"counts it). " +
			"It counts records per evaluation, not alerts. Which of passed and held_no_open_alert " +
			"dominates says nothing on its own; read it against active_copy_lookup_total, whose own_sent " +
			"answers are this process's own knowledge, not the consumer's.",
	}, []string{"outcome"})
	for _, outcome := range observability.OpenAlertGateOutcomes {
		metrics.openAlertGate.WithLabelValues(string(outcome))
	}
	metrics.activeCopy = newActiveCopyCollector()
	metrics.realtimeCrosscheck = newRealtimeCrosscheckCollector()
	metrics.realtimeInput = newRealtimeInputCollector()
	metrics.fleetTracker = newFleetTrackerCollector()
	metrics.effectiveTimeRefresh = newEffectiveTimeRefreshCollector()
	metrics.activationRebuild = newActivationRebuildCollector()
	metrics.timelineRepair = newTimelineRepairCollector()
	metrics.activationSkippedTimelines = newActivationSkippedTimelinesCollector()
	metrics.timelineUnreadableReports = newTimelineUnreadableReports()
	metrics.activationHeader = newActivationHeaderCollector()
	metrics.activationBlocked = newActivationBlockedCollector()
	metrics.liveReserve = newLiveReserveCollector()
	metrics.slotDiverting = newSlotDivertingCollector()
	metrics.outputUnwritten = newOutputUnwrittenCollector()
	metrics.roundMemory = newRoundMemoryCollector()
	metrics.stateSeriesHeld = newStateSeriesHeldCollector()
	metrics.targetGroup = newTargetGroupCollector()
	metrics.cmdbTenants = newCMDBTenantCollector()
	metrics.historyStore = newHistoryStoreCollector()
	metrics.effectiveClose = newEffectiveCloseCollector()
	metrics.logLines = newLogLinesCollector()
	metrics.observerPanics = newObserverPanicsCollector()
	metrics.absentClose = newAbsentCloseCollector()
	metrics.editClose = newEditCloseCollector()
	metrics.noDataCloseAPI = newNoDataCloseAPICollector()
	metrics.linkdFilterClose = newLinkdFilterCloseCollector()
	metrics.linkdFilterCloseRequests = newLinkdFilterCloseRequests()
	metrics.openEpisodeRecord = newOpenEpisodeRecordCollector()
	metrics.openEpisodeGate = newOpenEpisodeGateCollector()
	metrics.newOpens = newNewOpensCollector()
	metrics.frontRefused = newFrontRefusedCollector()
	metrics.processMemory = newProcessMemoryCollector()
	metrics.strategyScopeClose = newStrategyScopeCloseCollector()
	metrics.targetScopeClose = newTargetScopeCloseCollector()
	metrics.strategiesReturnedAfterRemoval = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "catalog_strategy_returned_after_removal_total",
		Help: "Strategies the source listed again after their Plan had already left the Catalog: absent past the " +
			"removal grace, withdrawn, then back. A return inside the grace is not one. Counted by the Control " +
			"Leader's source-set ledger; read it summed over replicas, since only the Leader counts.",
	})
	metrics.queryCooldownSaves = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "query_cooldown_saves_total",
		Help: "Writes of a Query Group's query cooldown pool record, by result: written; superseded (a later " +
			"owner's record is there, so this owner's write was refused -- the successor's pool state stands); " +
			"failed (the runtime store did not take the write, and the pool state it carried is lost to the " +
			"next restart or owner). Written on a change of the pool state only, never per round.",
	}, []string{"result"})
	for _, result := range QueryCooldownSaveResults {
		metrics.queryCooldownSaves.WithLabelValues(result)
	}
	metrics.controlFactsWrites = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_control_facts_writes_total",
		Help: "Writes of the Control Leader's fleet control record, by result: written; invalid (the record " +
			"lacked its identity or term and was not sent); oversized (past the fleet byte budget, refused whole); " +
			"failed (the store did not take it). While the Leader writes none, views fall back to the control facts " +
			"in the replicas' snapshots or the previous term's record.",
	}, []string{"result"})
	for _, result := range ControlFactsWriteResults {
		metrics.controlFactsWrites.WithLabelValues(result)
	}
	metrics.planCarriesReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_plan_carries_reads_total",
		Help: "Reads of where an object's Plans' Runtime State comes from (plan_carries on an object detail), " +
			"from the Query Group's timeline, by result: read; no_open_segment (the timeline holds no open " +
			"Segment, so the object runs no Plan here now); failed (the timeline or an output context it names " +
			"did not read back: the detail answers plan_carries_unavailable read_failed). Made on request only.",
	}, []string{"result"})
	for _, result := range PlanCarriesReadResults {
		metrics.planCarriesReads.WithLabelValues(result)
	}
	metrics.planSegmentsReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_plan_segments_reads_total",
		Help: "Reads of an object's Plans' segment marks (plan_segments on an object detail), on request only, by " +
			"result: read; no_open_segment (no open Segment, no Plan runs); failed (the timeline or a mark's MGET did not answer).",
	}, []string{"result"})
	for _, result := range PlanCarriesReadResults {
		metrics.planSegmentsReads.WithLabelValues(result)
	}
	metrics.queryCooldownLoads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "query_cooldown_loads_total",
		Help: "Reads of a Query Group's query cooldown pool record, made on a Runner's first round holding the " +
			"Query Group, by result: found; absent; undecodable (the record is there and does not decode, read as " +
			"none and replaced by the next write); failed (the runtime store did not answer: the Runner reads " +
			"again on its next round and writes no pool record until a read succeeds, so its pool identity -- " +
			"when it entered, how often it came back -- is not overwritten; this counts once per round while the " +
			"store does not answer). Read with alarmd-cli invoke metrics.get.",
	}, []string{"result"})
	for _, result := range QueryCooldownLoadResults {
		metrics.queryCooldownLoads.WithLabelValues(result)
	}
	metrics.eventBusinessAttribution = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "event_business_attribution_total",
		Help: "Events of global business strategies by where the business they are filed under came from: " +
			"target (the host's business, or the business configured on the matched Kubernetes static target), " +
			"dimension (the record's bk_biz_id aggregation dimension), namespace (the business the platform " +
			"published for the record's namespace of its cluster), cluster (the business published for the " +
			"record's bcs_cluster_id), unmapped (the record named a cluster neither published mapping holds, so " +
			"the strategy's own business), global (nothing answered, so the strategy's own business, " +
			"global or ordinary). A strategy that configures a target or a business dimension and still lands on global or " +
			"unmapped relied on a business the caches or the data did not have. Counted once per event built, " +
			"where it is built and before the output sends it, so this is events built, not events sent; a " +
			"retried Slot counts again. A RECOVERY under the compatibility protocol is not built and is not " +
			"counted. Every other strategy's events are not counted.",
	}, []string{"source"})
	for _, source := range contract.BusinessAttributionSources {
		metrics.eventBusinessAttribution.WithLabelValues(source)
	}
	metrics.detectionSnapshots = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "event_detection_snapshots_total",
		Help: "Detection snapshots built onto events, by result: whole; truncated (past the snapshot's size " +
			"bound, the algorithm facts of the least severe levels were dropped; its ref_values and windows " +
			"never are); dropped (the snapshot was past its size bound with no algorithm facts left to drop, " +
			"so the event was sent without it - detection is never held for it); without_inputs (the snapshot of an " +
			"item detected over several inputs built without them, its detection not handing each over: never " +
			"expected, and its content names the values by reference). Only the ABNORMAL and RECOVERY events of " +
			"strategies with named outputs, and of items detected over several inputs, carry one. " +
			"Counted once per event built, where it is built and before the output sends it, so this is " +
			"snapshots built, not sent; a retried Slot counts again. Every result exists from the start.",
	}, []string{"result"})
	for _, result := range DetectionSnapshotResults {
		metrics.detectionSnapshots.WithLabelValues(result)
	}
	metrics.detectionSnapshotStates = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "event_detection_snapshot_ref_states_total",
		Help: "Named outputs on the detection snapshots of ABNORMAL events, one per output per event, by the " +
			"state the output was in at the decided record: SUCCESS or PARTIAL (it answered there, whole or " +
			"in part), MISSING (it answered, not at the record's time under its labels - an output aggregated " +
			"to other labels than the one detection reads lands here), ERROR (the query service failed to " +
			"compute it), UNSUPPORTED (the query service answered as if no output was asked for), _other a " +
			"state this build does not name. Only snapshots an event carries count; a dropped one counts " +
			"none. Read against event_detection_snapshots_total for the events. " +
			"Every state exists from the start.",
	}, []string{"state"})
	for _, state := range DetectionSnapshotStates {
		metrics.detectionSnapshotStates.WithLabelValues(state)
	}
	metrics.diagnosticRedisFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "diagnostic_redis_failures_total",
		Help: "Calls to Redis by the diagnostic clients that were not answered, by client -- evidence (the CLI's " +
			"store reads), auth (the CLI's authorization store), lifecycle (the start and stop record) -- and by " +
			"reason: connection_closed (the connection was closed under the call; a pooled connection the network " +
			"cut while idle fails so), connection_refused, sentinel_unreachable (no Sentinel answered for the master), " +
			"timeout, pool_timeout, canceled, server_error, " +
			"malformed_reply, other. Every cell exists from startup, so a zero is a count.",
	}, []string{"client", "reason"})
	for _, client := range DiagnosticRedisClients {
		for _, reason := range redisfailure.Reasons {
			metrics.diagnosticRedisFailures.WithLabelValues(client, reason)
		}
	}
	metrics.diagnosticRedisDialRetries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "diagnostic_redis_dial_retries_total",
		Help: "Connections a diagnostic client dialled a second time because the first dial failed, by client and " +
			"by why the first failed, in the words of diagnostic_redis_failures_total. A dial sends no command, so " +
			"the second one repeats nothing; one that fails as well is counted there too, under its own reason. " +
			"The pool's own background dials, which go-redis starts after a run of failed dials, are dialled " +
			"the same way, so while Redis stays unreachable this grows about once a second per client, and the " +
			"client dials twice as often as it would without the second dial. " +
			"Every cell exists from startup, so a zero is a count.",
	}, []string{"client", "reason"})
	for _, client := range DiagnosticRedisClients {
		for _, reason := range redisfailure.Reasons {
			metrics.diagnosticRedisDialRetries.WithLabelValues(client, reason)
		}
	}
	metrics.leaderForward = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: metricSubsystem, Name: "leader_forward_duration_seconds",
		Help: "Requests a replica handed to the Control Leader's listener because it could not answer them itself, " +
			"by route (strategy: one strategy's standing; diagnosis: an environment diagnosis page) and result: " +
			"answered (the Leader replied, whatever its status), timeout (the hop's own bound ran out, which " +
			"includes a Leader still reading what the reply needs), refused (nothing listening at the Leader's " +
			"endpoint), error (any other failure of the hop), no_leader (discovery named none, or none with an " +
			"endpoint), canceled (the reader went away first, so nothing is known of the Leader), self (the Leader discovery named is " +
			"this replica: nothing was sent, the request is answered here). The duration is the replica's wait, the Leader's work included. Before this the hop's " +
			"failure was one word on the reply, FORWARD_FAILED, and which of these it was was not kept anywhere.",
		Buckets: leaderForwardBuckets,
	}, []string{"route", "result"})
	// Every pair exists from the start: the question this answers after a
	// release is whether diagnosis/timeout is zero, and a series that does
	// not exist reads as nothing, not as zero.
	for _, route := range LeaderForwardRoutes {
		for _, result := range LeaderForwardResults {
			metrics.leaderForward.WithLabelValues(route, result)
		}
	}
	metrics.apmCarried = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "apm_app_carried_responses_total",
		Help: "Query responses read with the APM application carried (app_name added to the group-by of a query whose " +
			"clauses all read one APM table), by table kind (metric or trace) and outcome: unique, every identity came back " +
			"once and the series were handed on; not_unique, an identity came back more than once -- a table holding two " +
			"applications, whose extra key split one series -- so the response was discarded and the query read again " +
			"without the application. not_unique above zero is the premise the carry rests on not holding.",
	}, []string{"table", "outcome"})
	metrics.apmCarriedBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: metricSubsystem, Name: "apm_app_carried_response_bytes",
		Help: "Bytes of each query response read with the APM application carried, held whole before its series were " +
			"handed on, by table kind: the cost of checking that the carry split nothing.",
		Buckets: prometheus.ExponentialBuckets(1024, 4, 10),
	}, []string{"table"})
	for _, table := range APMCarriedTables {
		metrics.apmCarriedBytes.WithLabelValues(table)
		for _, outcome := range APMCarriedOutcomes {
			metrics.apmCarried.WithLabelValues(table, outcome)
		}
	}
	metrics.sourceLivenessChecks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_liveness_checks_total",
		Help: "Verdicts on the source of a Level written to end on no data, asked on the round its end is due and on no " +
			"other, by source kind (log, event, time_series), result and reason. alive: the source - the same table in the " +
			"same space, the strategy's conditions removed - has data within the Level's no-data span, read from a " +
			"period after its first empty one to the judged period, at most the span, and never over the last period " +
			"with data; the " +
			"Level ends as configured. unknown: it could not be shown alive, and the Level stays open: status (the answer " +
			"carried a status, such as a table, field or space the query service does not know), partial (a route " +
			"failed), timeout (no answer in time: past the probe's own bound, or not yet back when the round asked - a " +
			"probe runs beside the round, never inside it; this includes probes not started because the in-flight cap " +
			"was full, source_liveness_probe_deferred_total), error (transport, an HTTP status, an answer that does not " +
			"decode or lacks is_partial, or no query facts to probe from), empty_without_status (answered whole with no " +
			"data and no status; the shape a source that stopped should have, not yet confirmed by a real sample, so not " +
			"called silent). unsupported: no probe is expressed for this source in this version, and the Level ends as it " +
			"did before: promql, bkdata, apm, multi_table, data_label, event_sparse (an event source: a quiet event " +
			"table and a broken one answer the probe alike), realtime (a realtime Query Group's Plan, read from its " +
			"table's topic: no query to probe with, and a series present in the round is the source alive; a stale " +
			"close on any unsupported source goes ahead only on a round with a series present). Counted per Level per round, so a probe that serves " +
			"many Levels counts once for each; probes themselves are source_liveness_check_seconds. A Level held unknown " +
			"for longer than its bound is on the fleet's SOURCE_UNKNOWN_HELD line. Every cell exists from start.",
	}, []string{"source_kind", "result", "reason"})
	metrics.sourceLivenessSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: metricSubsystem, Name: "source_liveness_check_seconds",
		Help: "How long each source liveness probe took, by source kind: one per source and period, whichever Levels " +
			"asked, run beside the round. Bounded by the probe's own 20 s, inside the query service's 30 s; a probe at " +
			"the top bucket is one that timed out.",
		Buckets: sourceLivenessBuckets,
	}, []string{"source_kind"})
	metrics.sourceLivenessDeferred = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_liveness_probe_deferred_total",
		Help: "Source liveness probes not started because the process already ran its in-flight cap of them " +
			"(sourceliveness.MaxInFlight, 16): many distinct sources due at once. Each one's round reads unknown by " +
			"timeout in source_liveness_checks_total, though no probe was sent, and the next round asks again. Above " +
			"zero is the cap being reached.",
	})
	metrics.sourceLivenessEvicted = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_liveness_answers_evicted_total",
		Help: "Source liveness answers dropped from the process's cache to keep a newer source's, the cache holding " +
			"its bound of them (sourceliveness.MaxAnswers, 4096 sources): the oldest goes, the one whose window ends " +
			"first. Its source is probed again when next asked. Above zero is more sources due at once than the cache " +
			"holds.",
	})
	metrics.sourceLivenessHeldEvicted = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "source_liveness_held_evicted_total",
		Help: "Held Levels - no-data ends held on a source that could not be shown alive - the process stopped " +
			"remembering to keep a newer one, its account holding its bound of them (sourceliveness.MaxHeldLevels, " +
			"4096): the one asked about least recently goes. Its end stays held; only the fleet's SOURCE_UNKNOWN_HELD " +
			"line no longer counts it until it is asked about again. Above zero is more held Levels than the account " +
			"holds.",
	})
	for _, kind := range sourceliveness.Kinds {
		metrics.sourceLivenessSeconds.WithLabelValues(string(kind))
		for _, result := range sourceliveness.Results {
			for _, reason := range sourceliveness.ReasonsOf(result) {
				metrics.sourceLivenessChecks.WithLabelValues(string(kind), string(result), string(reason))
			}
		}
	}
	metrics.controlSourceRounds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "control_source_refresh_total",
		Help: "Refresh rounds of the control plane's strategy source on this process, every round, by outcome " +
			"and, for a failed round, the exit it stopped at. Counted on the round, not on the transition into " +
			"an episode: the transition counter records one increment for an episode of any length, so a source " +
			"failing every round for hours was one increment there and is one increment per round here. " +
			"outcome succeeded carries exit none. A failed round's exit names the step: change_signal, " +
			"active_set_read (the store refused the read), active_set_missing (no set published), " +
			"active_set_invalid_id and active_set_duplicate (one element refuses the whole set, every round, " +
			"until the publisher fixes it -- the shape a store outage does not have), documents, " +
			"observation_unstable (the set moved under the read; clears itself), and the steps after the read " +
			"(observation_id, last_good, build_catalog, retain_executable, observation_changed, validate_catalog, " +
			"activation, publish); other is an error no step claimed. The cause's text " +
			"is in the log line of the same round. Only the leader runs rounds: a flat zero on a follower is normal.",
	}, []string{"outcome", "exit"})
	metrics.controlSourceRounds.WithLabelValues(observability.ControlSourceRoundSucceeded, string(controlplane.SourceRefreshExitNone))
	for _, exit := range controlplane.SourceRefreshExits {
		if exit == controlplane.SourceRefreshExitNone {
			continue
		}
		metrics.controlSourceRounds.WithLabelValues(observability.ControlSourceRoundFailed, string(exit))
	}
	metrics.controlSource = newControlSourceCollector()
	metrics.leaderRound = newLeaderRoundCollector()
	metrics.lookback = newLookbackCollector()
	metrics.platformSettings = newPlatformSettingsCollector()
	metrics.controlSourceRetainedStale = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "control_source_retained_stale_revisions_total",
		Help: "Last-good Plans a Catalog build refused to retain because their persisted facts no longer hold under " +
			"this binary: the current formula derives another revision from them (disposition " +
			"LAST_GOOD_REVISION_STALE) or the current rules no longer accept them (LAST_GOOD_FACTS_INVALID). Within " +
			"one release this is zero by construction; it rises, for every retained Plan at once, when a release " +
			"changes either, and each such Plan leaves the Catalog under its disposition until its document " +
			"compiles again, instead of the whole Catalog failing to build as it did before.",
	})
	metrics.controlSourceLastGoodIdentity = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "control_source_last_good_identity_changed_total",
		Help: "Last-good Plans a Catalog build refused to retain because the source now states another tenant, " +
			"business, space or global switch for the strategy than the Plan was built for (disposition " +
			"LAST_GOOD_IDENTITY_CHANGED): the number is the same and the strategy is not, as when a writer's " +
			"numbering started over. Counted where a document that did not compile, or compiled and was refused " +
			"whole or in part, would otherwise keep its last good definition. Zero while every writer keeps its " +
			"numbering; each such strategy stays out of the Catalog under its own disposition until its document " +
			"compiles.",
	})
	metrics.catalogComposition = newCatalogCompositionCollector()
	metrics.seriesAdmission = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "series_admission_total",
		Help: "Access-path admission decisions by filter, outcome and bounded reason.",
	}, []string{"filter", "result", "reason"})
	// Both cells exist from start: "about zero" is the reading this exists
	// for, and a missing series is not a zero.
	//
	// Kept as a migration check: the decision is recorded (a known
	// difference, the records' own reporting), and it keeps both counters
	// and the sample row as what is read before a cutover that must
	// continue the alerts Python opened.
	//
	// Retire when: no deployment is left whose Python-opened alerts alarmd
	// would have to continue; both counters and the sample row go together.
	metrics.cmdbAddressDiffers = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "admission_cmdb_address_differs_total",
		Help: "Admitted series a Plan read whose host CMDB placed by bk_host_id or bk_agent_id while the record's own " +
			"bk_target_ip was not that host's address (another one, empty or missing), by whether the Plan's alert " +
			"identity groups by bk_target_ip. Python's fuller overwrites bk_target_ip with the host's address on that " +
			"branch and reads the alert's target from it; alarmd writes nothing back, so under grouped_by_target_ip=" +
			"\"true\" these are the series whose alert identity differs from Python's. Counted per admitted series " +
			"per Plan per round: the rate is distinct (series, Plan) pairs times rounds a second, so for one Plan the " +
			"pairs are about the rate times its period; it says whether this happens and roughly how much, and a " +
			"non-zero true is followed by reading the objects; read against admission_cmdb_placed_by_host_id_total, " +
			"the count these are a part of, which tells a zero here from a branch never taken. The address is " +
			"compared exactly, as Python's dedupe " +
			"sees it; a differing cloud area alone is not counted, a known undercount for Plans grouped by it. " +
			"cause says how it differs: differs (another address), missing (none, or empty), undecodable (not a " +
			"string); fleet.get address_differs_samples names the latest such records, with the strategy, Query " +
			"Group, host and both addresses. " +
			"Reader: the check before a cutover from Python that must continue the alerts Python opened, read on " +
			"that deployment: the alert identity does not follow CMDB's address, a recorded known difference, and " +
			"the series counted here are the ones whose Python-opened alerts alarmd would not recover.",
	}, []string{"grouped_by_target_ip", "cause"})
	metrics.cmdbPlacedByHostID = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "admission_cmdb_placed_by_host_id_total",
		Help: "Admitted series a Plan read whose host CMDB placed by bk_host_id or bk_agent_id, whatever the record's own " +
			"bk_target_ip, by whether the Plan's alert identity groups by bk_target_ip: the branch Python's fuller " +
			"overwrites bk_target_ip on, and the count admission_cmdb_address_differs_total is a part of. Counted at " +
			"the same site, per admitted series per Plan per round. Read beside that counter, so a zero of it tells " +
			"\"placed this way and the address always the host's\" (this one rising) from \"never placed this way\" " +
			"(this one zero too). Reader: the same cutover check, through /metrics. Retired with it.",
	}, []string{"grouped_by_target_ip"})
	for _, grouped := range []string{"true", "false"} {
		for _, cause := range admission.AddressCauses {
			metrics.cmdbAddressDiffers.WithLabelValues(grouped, cause)
		}
		metrics.cmdbPlacedByHostID.WithLabelValues(grouped)
	}
	metrics.cmdbIndexHosts = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_hosts",
		Help: "Hosts in the in-memory CMDB index the target filter decides on.",
	})
	metrics.cmdbIndexServiceInstances = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_service_instance_index_instances",
		Help: "Service instances in the in-memory CMDB index the target filter decides on; zero while a series " +
			"names an instance is an instance cache nobody writes, and such series are admitted with the gap named.",
	})
	metrics.cmdbIndexBusinessMappings = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_index_business_mappings",
		Help: "The published business mappings in the in-memory CMDB index, read in the same load as the hosts: " +
			"bcs_cluster (cluster -> business) and bcs_namespace (cluster + namespace -> business), through which " +
			"a global business strategy's Kubernetes events are attributed. By state: held (entries in use), " +
			"refused (fields whose business was not a positive integer), truncated (entries past the load bound), " +
			"read_failed (1 when the latest load could not read the mapping at all; the hosts still refreshed, " +
			"and the held counts are the last read's, kept until a read succeeds), missing (1 when the latest " +
			"load found no hash under the key, and nothing is held - the writer cannot state an empty mapping, " +
			"so no clusters, a mapping left out of its rounds past its TTL, and a writer that does not publish " +
			"it all read so). Every event that would have used an entry not held is counted as unmapped in " +
			"event_business_attribution_total.",
	}, []string{"mapping", "state"})
	for _, mapping := range CMDBBusinessMappings {
		for _, state := range CMDBBusinessMappingStates {
			metrics.cmdbIndexBusinessMappings.WithLabelValues(mapping, state)
		}
	}
	metrics.cmdbIndexRecordsRefused = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_index_records_refused",
		Help: "What the latest CMDB index load read and could not use, set on every refresh: host (fields of the " +
			"host hash whose record does not decode), service_instance (fields of the service instance hash whose " +
			"record does not decode), topo_node (topology nodes of decoded records that do not decode to an object " +
			"and a numeric instance). Each is taken as absent, as a record the writer deleted is. host counts fields, " +
			"not hosts: the writer publishes every host under two fields, so one bad host is usually 2, and a record " +
			"that does not decode cannot say which host it is. A topology node counts once per record. Back to 0 " +
			"when a load reads clean; the first field of each is on the cmdb_cache dependency's writer evidence.",
	}, []string{"record"})
	for _, record := range CMDBRefusedRecords {
		metrics.cmdbIndexRecordsRefused.WithLabelValues(record)
	}
	// The fleet snapshot this replica publishes, and the snapshots every
	// fleet view read pulls. A view is one MGET over every replica's
	// snapshot on the replica that answers, and it is read on every page
	// load and every native OB invocation; the MGET rode the state store's
	// connection, whose own traffic drowned it -- a load of two hundred
	// views a minute could not be told from the baseline's drift on the
	// per-connection counters. These count only what the fleet store does,
	// so their difference over a window is the views' alone; the gauge is
	// the true size of one replica's snapshot, which the read cost is a
	// multiple of.
	metrics.fleetSnapshotBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "fleet_snapshot_bytes",
		Help: "Bytes of the fleet snapshot this replica last published to the snapshot store, as stored: compressed " +
			"(gzip, about a sixth of its JSON on a replica of a cooldown pool). A fleet view on any replica reads every " +
			"replica's snapshot, so one view costs about the sum of this across the fleet.",
	})
	metrics.fleetViewSnapshotLoads = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_snapshot_loads_total",
		Help: "Fleet snapshot store reads this replica made to build a fleet view: one per /api or OB channel request that " +
			"needed the view. Written only by the fleet store, so a difference over a window is the views' alone.",
	})
	metrics.fleetViewSnapshotBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_snapshot_bytes_total",
		Help: "Bytes of fleet snapshots this replica read from the snapshot store to build fleet views, as stored: " +
			"compressed, or the JSON of a replica on a build before the snapshots were compressed. Divided by " +
			"fleet_view_snapshot_loads_total it is the true per-view read size.",
	})
	// The summaries beside the snapshots, which the health route and the
	// verdict read instead of them: the size of this replica's, and the
	// reads of them and of the owned lists read when the digests disagree.
	// Owned reads over summary reads is how often a view saw a handover or
	// an object nobody held.
	metrics.fleetSummaryBytes = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "fleet_summary_bytes",
		Help: "Bytes of the fleet summary this replica last published beside its snapshot. A summarized fleet view reads " +
			"every replica's summary, so one costs about the sum of this across the fleet.",
	})
	metrics.fleetViewSummaryLoads = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_summary_loads_total",
		Help: "Fleet summary reads this replica made to build a summarized fleet view: the health route and the verdict.",
	})
	metrics.fleetViewSummaryBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_summary_bytes_total",
		Help: "Bytes of fleet summaries this replica read. Divided by fleet_view_summary_loads_total it is the per-view read size.",
	})
	metrics.fleetViewOwnedLoads = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_owned_loads_total",
		Help: "Owned-list reads a summarized fleet view made because the replicas' owned digests did not add up to the " +
			"expected objects' digest: an object held by several replicas, held unexpected, or expected unheld.",
	})
	metrics.fleetViewOwnedBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "fleet_view_owned_bytes_total",
		Help: "Bytes of owned lists this replica read for summarized fleet views.",
	})
	// The heartbeat's cost census: how many Query Groups it holds a reading
	// for, and how many observations it dropped for being full. The census is
	// bounded far above any owned count and pruned to the roster on every
	// report, so the overflow is zero on a replica anything reports to; it
	// is readable here because a number nobody can read is not a bound.
	metrics.retainedPeakCensusGroups = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "retained_peak_census_groups",
		Help: "Query Groups the heartbeat's retained-peak census holds a reading for on this replica, after the roster pruned it.",
	})
	metrics.retainedPeakCensusOverflow = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "retained_peak_census_overflow",
		Help: "Observations the retained-peak census dropped since the process started because it was full. Non-zero is a " +
			"replica whose census no roster has pruned; read as a counter, published from the census's own count.",
	})
	// The list is a transcription of a platform setting an operator can change
	// without alarmd noticing. Publishing how many states it is filtering on
	// makes that drift a one-query check instead of a shadow reconcile.
	metrics.hostDisableMonitorStates = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "host_disable_monitor_states",
		Help: "Host states the access path treats as not monitored; zero means the filter is not installed.",
	})
	// An alert level this build has no name for arrives at the consumer under
	// its default severity: not an error anywhere, just an alert at the wrong
	// level. The platform states its levels in the strategy snapshot and may
	// grow more, so the moment one appears has to be visible here rather than
	// in whatever noticed the alerts looked wrong.
	metrics.unmappedSeverity = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "unmapped_severity_total",
		Help: "Events published with a severity derived from the level number, because no name was known for it.",
	}, []string{"level"})
	metrics.cmdbIndexAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_age_seconds",
		Help: "Age of the CMDB index alarmd holds, by kind: index, since alarmd read it; published, since the " +
			"writer published what was read, which staleness is judged on when the writer says (0 when it does " +
			"not); source, since another writer's last full-pass attempt, shown and not judged on.",
	}, []string{"kind"})
	metrics.cmdbIndexPublish = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_publish_seconds",
		Help: "The CMDB writer's publish cadence as alarmd observes it, by kind: max_gap, the longest gap between " +
			"its last 24 distinct publishes (0 before two were seen, and where the writer publishes no time); " +
			"stale_bound, the published age past which the index is stale - twice max_gap, at least 15 minutes " +
			"and at most 2 hours, and 15 minutes before two publishes were seen.",
	}, []string{"kind"})
	for _, kind := range []string{"stale_bound", "max_gap"} {
		metrics.cmdbIndexPublish.WithLabelValues(kind)
	}
	metrics.cmdbIndexDegraded = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_degraded",
		Help: "Whether the CMDB index is unusable for filtering, by bounded reason.",
	}, []string{"reason"})
	metrics.cmdbIndexReads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_reads_total",
		Help: "Refreshes of the CMDB index, by how they read the cache: full, every hash read into a new " +
			"index; service_instances, the hosts kept - the writer's publish time for them was where the held index " +
			"has it, and there is no second writer - and the service instance hash alone read again; unchanged, " +
			"neither read; failed, a read that failed and kept the held index. A business mapping the last read " +
			"could not read (cmdb_index_business_mappings) is read again beside any of them. Why each did is " +
			"cmdb_host_index_read_reasons_total.",
	}, []string{"result"})
	for _, result := range cmdbIndexReadResults {
		metrics.cmdbIndexReads.WithLabelValues(result)
	}
	metrics.cmdbIndexReadReasons = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "cmdb_host_index_read_reasons_total",
		Help: "Refreshes of the CMDB index, by why they read what they read, one reason each. Every hash was read " +
			"for: first, no index was held; published, the writer published the hosts again; no_publish_time, it " +
			"publishes no time for them; other_writer, another writer's refresh time is there; agents_unreadable, the " +
			"held index could not read the agent hash; marks_unreadable, the publish times could not be read. The " +
			"service instance hash alone was read for: service_instances_published, it was published again; " +
			"service_instances_no_publish_time, it is there, or was, with no publish time, and is read every refresh. " +
			"Nothing was read for: service_instances_absent, it has no publish time and is not there - where the " +
			"deployment has service instances, their writer is failing; none, both were published and neither moved. " +
			"other is a reason this list does not have.",
	}, []string{"reason"})
	for _, reason := range cmdbIndexReadReasons {
		metrics.cmdbIndexReadReasons.WithLabelValues(reason)
	}
	// Publish every class from the first scrape, at zero. A class created only
	// on its first increment is absent until then, and absent and zero read the
	// same way off a graph while meaning opposite things: one says the
	// classifier never ran, the other that it ran and found none. This reading
	// is expected to contain a genuine zero -- identical should stay there while
	// the history window travels with the decision state -- so that distinction
	// is the measurement.
	for _, class := range observability.AllStateWriteReuseClasses() {
		for _, stored := range observability.AllStateWriteReuseStored() {
			metrics.stateWriteReuse.WithLabelValues(string(class), string(stored))
		}
	}
	for _, series := range observability.AllStateSeriesKinds() {
		metrics.stateSegmentMembersLeft.WithLabelValues(string(series))
	}
	for _, class := range observability.AllStateSeriesClasses() {
		for _, series := range observability.AllStateSeriesKinds() {
			metrics.stateSeriesClass.WithLabelValues(string(class), string(series))
		}
	}
	for _, reason := range observability.AllStateNotWrittenReasons() {
		metrics.stateSeriesNotWritten.WithLabelValues(string(reason))
	}
	for _, site := range observability.AllStateAlreadyAppliedSites() {
		for _, kind := range observability.AllStateAlreadyAppliedKinds() {
			metrics.stateAlreadyApplied.WithLabelValues(string(site), string(kind))
		}
		for _, kind := range observability.AllStateVersionConflictKinds() {
			metrics.stateVersionConflict.WithLabelValues(string(site), string(kind))
		}
	}
	for _, site := range observability.AllStateSupersededSites() {
		for _, operation := range observability.StateSupersededOperations {
			metrics.stateSuperseded.WithLabelValues(string(site), string(operation))
		}
	}
	for _, site := range ownershipRefusalSites {
		for _, refusal := range ownership.RefusalReasons {
			metrics.ownershipRefusals.WithLabelValues(site, refusal)
		}
	}
	// A budget that never rejected reads as zero rather than absent, so a
	// rejection rate over this family has a denominator from the first scrape.
	for _, budget := range phaseTwoBudgets {
		for _, result := range phaseTwoCapacityResults {
			metrics.capacity.WithLabelValues(budget, result)
		}
	}
	for _, outcome := range nodata.SlotOutcomes {
		metrics.noDataSlotPlans.WithLabelValues(string(outcome))
	}
	for _, outcome := range observability.NoDataAbsenceOutcomes {
		metrics.noDataAbsences.WithLabelValues(outcome)
	}
	for _, site := range noDataManualCloseReadSites {
		metrics.noDataManualCloseReadFailures.WithLabelValues(site)
	}
	for _, state := range targetplan.ResolutionStates {
		metrics.targetPlanResolutions.WithLabelValues(string(state))
	}
	// The selector cells are created on first observation - four kinds by
	// four states by the reasons is mostly triples that cannot happen - but
	// the ones an operator acts on are created at zero, so a zero there is
	// "has not happened" rather than "nothing ever counted here".
	for _, cell := range [][3]string{
		{targetplan.SelectorKindGroup, string(targetplan.SelectorUnavailable), targetplan.ReasonKeyMissing},
		{targetplan.SelectorKindGroup, string(targetplan.SelectorUnavailable), targetplan.ReasonReadFailed},
		{targetplan.SelectorKindGroup, string(targetplan.SelectorUnavailable), targetplan.ReasonStale},
		{targetplan.SelectorKindGroup, string(targetplan.SelectorIncomplete), targetplan.ReasonMembersDropped},
		{targetplan.SelectorKindTopology, string(targetplan.SelectorUnavailable), targetplan.ReasonIndexUnavailable},
		{targetplan.SelectorKindTopology, string(targetplan.SelectorUnavailable), targetplan.ReasonStale},
		{targetplan.SelectorKindStatic, string(targetplan.SelectorUnavailable), targetplan.ReasonStale},
		{targetplan.SelectorKindTopology, string(targetplan.SelectorOKEmpty), targetplan.ReasonNodeMissing},
		{targetplan.SelectorKindTopology, string(targetplan.SelectorOKEmpty), targetplan.ReasonNodeForeign},
		{targetplan.SelectorKindStatic, string(targetplan.SelectorUnavailable), targetplan.ReasonModelUnresolved},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonModelUnresolved},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonIndexUnavailable},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonIndexIncomplete},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonReadFailed},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonStale},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorUnavailable), targetplan.ReasonAddressUnresolved},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorOK), targetplan.ReasonAddressAmbiguous},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorOK), targetplan.ReasonExcludedAbsent},
		{targetplan.SelectorKindExclude, string(targetplan.SelectorOKEmpty), targetplan.ReasonExcludedAbsent},
	} {
		metrics.targetSelectorResolutions.WithLabelValues(cell[0], cell[1], cell[2])
	}
	for _, outcome := range nodata.SlotOutcomes {
		if outcome == nodata.OutcomeEvaluated {
			// A Plan that evaluated has not stalled, so the label would be a
			// combination that cannot happen rather than a zero worth reading.
			continue
		}
		metrics.noDataStalls.WithLabelValues(string(outcome))
	}
	for _, status := range execution.GapScopeStatuses {
		for _, reason := range append(contract.GapScopeReasons(), contract.GapScopeReasonOther) {
			for _, progress := range contract.GapScopeProgressValues {
				metrics.gapGuardScopeRounds.WithLabelValues(string(status), reason, progress)
			}
		}
	}
	for _, outcome := range execution.NoDataWriteOutcomes {
		metrics.noDataMemoryWrites.WithLabelValues(string(outcome))
	}
	for _, shape := range []struct{ result, reason string }{
		{string(observability.ResultSuccess), string(observability.ReasonNone)},
		{string(observability.ResultDegraded), contract.ReasonBackendCapabilityMissing},
		{string(observability.ResultDegraded), contract.ReasonRedisUnavailable},
	} {
		// Pre-created for the same reason as the rest: the reading is the zero,
		// and here it is the success one -- a deployment whose renewals stopped
		// shows a success series that has stopped rising, which an absent series
		// cannot show.
		metrics.noDataMemoryRenewals.WithLabelValues(shape.result, shape.reason)
	}
	for _, kind := range execution.QueryFreeCompletionKinds {
		for _, reading := range execution.ExecutionEvidenceReadings {
			metrics.queryFreeCompletions.WithLabelValues(string(kind), reading)
		}
	}
	for _, result := range []string{string(observability.ResultSuccess), string(observability.ResultDegraded)} {
		metrics.executionEvidenceWrites.WithLabelValues(result)
	}
	for _, stage := range frozenCensusStages {
		// Pre-created for the reading that started this: a replica reporting
		// nothing and a replica with nothing due looked the same.
		metrics.frozenStateCensus.WithLabelValues(stage)
	}
	for _, outcome := range execution.FrozenRenewalOutcomes {
		// Pre-created, because two of the four readings are zeros somebody
		// acts on: missing staying at zero is what says the mechanism has
		// closed the silent loss, and renewed staying at zero on a deployment
		// that freezes series is what says it never ran. An absent series
		// cannot say either.
		metrics.frozenStateRenewals.WithLabelValues(frozenRenewalLabel(outcome))
	}
	for _, representation := range execution.NoDataRepresentations {
		// Pre-created, so a zero is a zero rather than a label nothing wrote.
		metrics.noDataMemoryReads.WithLabelValues(string(representation))
	}
	for _, refusal := range execution.NoDataRefusals {
		// Pre-created, because the reading this family exists for is the zero.
		// A Plan whose memory the store will not take produces no other signal
		// -- it evaluated, it reported, it was counted as evaluated -- so a
		// series that is absent rather than zero leaves a reader unable to say
		// whether nothing was refused or nothing was looking.
		metrics.noDataMemoryRefusals.WithLabelValues(string(refusal.Reason), string(refusal.Record))
	}
	for _, result := range sourceWithheldLineResults {
		metrics.sourceWithheldLines.WithLabelValues(result)
	}
	for _, hop := range observability.NoDataHops {
		metrics.noDataPlansByHop.WithLabelValues(hop)
	}
	for _, state := range controlplane.SegmentContentStates {
		metrics.segmentContent.WithLabelValues(state)
	}
	for _, bucket := range observability.InPlaceWaitBuckets {
		metrics.inPlaceWaits.WithLabelValues(bucket)
	}

	return metrics
}

// sourceWithheldLineResults is what can happen to one changed object in a
// round: the round named it, or the line budget cut it. A partition, and the
// reason both are pre-created -- dropped is expected to stay at zero, and a
// zero nobody can tell from an absent label says nothing.
var sourceWithheldLineResults = []string{sourceWithheldLineNamed, sourceWithheldLineDropped}

const (
	sourceWithheldLineNamed   = "named"
	sourceWithheldLineDropped = "dropped"
)

func (m phaseTwoMetrics) collectors() []prometheus.Collector {
	return append(append(m.workflow.collectors(), []prometheus.Collector{
		m.shortPeriod.completed, m.shortPeriod.duration, m.shortPeriod.lag,
		m.queryStatus.responses,
		m.flow.queryDuration, m.flow.answerBytes, m.flow.answerSeries, m.flow.answerRecords, m.flow.answerSeconds, m.flow.answerPhaseSeconds, m.flow.sharedFrameWait, m.flow.queryFailures, m.flow.decisionLag, m.flow.outputRejectedAll, m.flow.queryRefusals, m.flow.pointsDropped, m.flow.requestEnd, m.flow.queriesInParts, m.flow.queryParts,
		m.queryCodec.responses,
		m.queryTruncation.truncated,
		m.queryUnavailable.attributions,
		m.queryCooldown,
		m.slotReadiness.slack, m.slotReadiness.boundary,
		m.slotTiming, m.slotWait,
		m.work, m.busy, m.lastProgress, m.capacity, m.stateWriteReuse, m.stateSeriesClass, m.stateSeriesNotWritten, m.stateSegmentMembersLeft, m.stateAlreadyApplied, m.stateVersionConflict, m.stateSuperseded, m.sourceObservations, m.sourceRefreshes, m.sourceCompiles,
		m.sourceReads, m.sourceRefreshBuilds, m.sourceStrategiesRead, m.sourceChangeSignalAge,
		m.activationFailures, m.unmappedSeverity,
		m.ownedQueryGroups, m.ownershipTransitions, m.leaseRenewals, m.ownershipRefusals,
		m.queryAdmission, m.queryDownstreamDistress,
		m.noDataSlotPlans, m.noDataAbsences, m.noDataManualCloseDropped, m.noDataManualCloseReadFailures, m.targetPlanResolutions, m.targetSelectorResolutions, m.targetExcludedAbsentMembers, m.noDataStalls, m.noDataMemoryRefusals, m.noDataMemoryWrites, m.gapGuardScopeRounds, m.noDataPlansSeen, m.noDataPlansByHop, m.segmentContent, m.inPlaceWaits, m.inPlaceHeldInputBytes, m.sourceWithheldLines,
		m.activeQGSetCount, m.activeQGSetBytes, m.activeQGSetRedis,
		m.scheduleCutoverPayload, m.scheduleCutoverTimelineMax, m.scheduleTimelineBytes, m.scheduleSegmentsPruned, m.retainedShareApproaching, m.inputSlices, m.slicedSlots, m.slotApplyWaitSeconds, m.slotLandSeconds, m.slotApplyOverlapSeconds, m.firstSeenCandidates, m.sliceReadAhead, m.seriesNotEvaluated, m.sliceReadAheadYields, m.windowZeroBoundCuts, m.windowAccountingClamped, m.sliceReadAheadWaits, m.sliceReadAheadWaitSeconds, m.sliceReadsInFlight, m.sliceReadAheadWaitingSeconds, m.inputSliceTimeouts, m.inputSliceTimeoutDeepening, m.inputSliceConsumers, m.inputSliceValues, m.inputSliceValuesSeconds, m.inputSliceShapes, m.noDataStagesAhead, m.noDataStageAheadDiffers, m.noDataGroupsStagedAhead, m.schedulePruneSkipped, m.scheduleCutoverDuration,
		m.scheduleCutovers,
		m.scheduleCutoverQueryGroups, m.scheduleCutoverReadHoldLinks, m.fleetOverdueEpisodes, m.fleetRestoreUnread, m.scheduleCutoverTimelinesRead, m.scheduleCutoverFirstDuration,
		m.scheduleCutoverFirstTimelines, m.replayExpiries, m.replayTakeovers, m.slotDiversions, m.rangeGateDecisions, m.statePreflights, m.stateAdmissions,
		m.queryFailures,
		m.objectCatalogObjects, m.catalogRenewals, m.objectCatalogRedis, m.objectCatalogManifestBytes, m.objectCatalogWrittenBytes, m.objectReads, m.stateGenerationSkew, m.stateCarry,
		m.undrainedDrainingQueryGroups, m.drainingCursorPrunedQueryGroups, m.rebalancePlannedMoves, m.shardUnawareReadyReplicas, m.segmentSkipAsked, m.segmentSkipHeld, m.segmentSkipUnawareReplicas, m.rebalanceGap, m.assignmentMoves, m.byteOverloadedWorkers, m.byteMostLoadedShare, m.byteUnreadGroups, m.placementUnfit, m.rebalancePaused, m.controlReadRoundTrips, m.controlReadKeys, m.controlRecordReads, m.controlRecordMismatches, m.controlRecordConflicts, m.controlReadDuration, m.assignmentIndexStaleRounds, m.assignmentIndexWrites, m.assignmentSweeps, m.assignmentSweepScanPages, m.assignmentIndexReads, m.assignmentIndexConfirm, m.assignmentRecordReads, m.scheduleCursorAdvances, m.activationHeldQueryGroups, m.activationHeldAgeSecondsMax,
		m.algorithmEvaluations, m.algorithmInputs, m.levelAbnormal, m.levelOutcomes, m.historyCoverageRejected, m.historyCoverageUnsummarised, m.recoveryBeside, m.recoveryWithheld, m.multiDetectRecoveryHeld, m.realtimePartialUnavailable, m.realtimeEarlyMismatches, m.realtimeEarlyCompared, m.realtimeEarlyPoints, m.realtimeEarlyBatches, m.realtimeEarlyFailures, m.realtimeHolds, m.realtimeChannelReads, m.realtimeEarlySlotReads, m.realtimeLatency, m.realtimeLatencyClockSkews, m.realtimePeriodCloses, m.realtimePartialPeriods, m.realtimePoints, m.realtimeCatchUps, m.realtimeCoverageGaps, m.realtimeRefreshes, m.realtimeSaltWidened, m.realtimeDecodeFallbacks, m.realtimeDecodeFailingTopics, m.realtimeSlotsRefused, m.realtimeVMReads, m.realtimeVMReadFailures, m.realtimeIdentityChecks, m.realtimeRouteSwitches, m.realtimePieceSplits, m.realtimeSaltGroups, m.realtimeSaltHeld, m.realtimeSaltEntered, m.realtimeSaltLeft, m.realtimeSaltAcksWrites, m.realtimeMetricFieldsOmitted, m.realtimeSeriesPlanReads, m.realtimePieceInherited, m.realtimePieceNoDataCross, m.realtimePieceCrossBehind, m.realtimePieceCrossConfirmations, m.saltSwitchoverReads, m.saltSwitchoverRounds, m.sourceStrategiesRemoved, m.sourceDepartedMarkLookups, m.realtimePieceConsumedReads, m.multiDetectUndecided, m.noDataEnd, m.openAlertGate,
	}...), append(append(append(append(m.redisCalls.collectors(), m.dueIndex.collectors()...), append(append(append(m.handover.collectors(), m.slotProgress.collectors()...), m.missedRounds.collectors()...), m.sreActions.actions, m.sreActions.rollouts, m.sreActions.watched, m.sreActions.receipts, m.cliAuth.total, m.cliAuth.rosterApplied)...), append(append(m.controlFacts.collectors(), m.traceExport.collectors()...), m.segmentShadow.collectors()...)...),
		m.startupDependencyWaits, m.liveness, m.controlCache, m.dispatchRotation, m.localView, m.viewStream, m.viewClient, m.activeCopy, m.realtimeCrosscheck, m.realtimeInput, m.fleetTracker, m.slotDiverting, m.outputUnwritten, m.effectiveTimeRefresh, m.activationRebuild, m.timelineRepair, m.activationSkippedTimelines, m.timelineUnreadableReports, m.activationHeader, m.activationBlocked, m.liveReserve, m.roundMemory, m.stateSeriesHeld, m.targetGroup, m.cmdbTenants, m.historyStore, m.effectiveClose, m.logLines, m.observerPanics, m.absentClose, m.editClose, m.noDataCloseAPI, m.linkdFilterClose, m.linkdFilterCloseRequests, m.openEpisodeRecord, m.openEpisodeGate, m.newOpens, m.frontRefused, m.processMemory, m.strategyScopeClose, m.targetScopeClose, m.controlSourceRounds, m.apmCarried, m.apmCarriedBytes, m.sourceLivenessChecks, m.sourceLivenessSeconds, m.sourceLivenessDeferred, m.sourceLivenessEvicted, m.sourceLivenessHeldEvicted, m.strategiesReturnedAfterRemoval, m.queryCooldownSaves, m.controlFactsWrites, m.planCarriesReads, m.planSegmentsReads, m.queryCooldownLoads, m.eventBusinessAttribution, m.detectionSnapshots, m.detectionSnapshotStates, m.diagnosticRedisFailures, m.diagnosticRedisDialRetries, m.leaderForward, m.controlSource, m.leaderRound, m.lookback,
		m.controlSourceRetainedStale, m.controlSourceLastGoodIdentity, m.platformSettings,
		m.redisPool, m.renewalGate, m.stateCache, m.stateWitness, m.stateRedisReads, m.canonicalEncoding, m.datasetRecordIDs, m.legacyPodCache,
		m.seriesAdmission, m.cmdbAddressDiffers, m.cmdbPlacedByHostID, m.cmdbIndexHosts, m.cmdbIndexServiceInstances, m.cmdbIndexBusinessMappings, m.cmdbIndexRecordsRefused, m.hostDisableMonitorStates, m.cmdbIndexAge, m.cmdbIndexPublish,
		m.fleetSnapshotBytes, m.fleetViewSnapshotLoads, m.fleetViewSnapshotBytes,
		m.fleetSummaryBytes, m.fleetViewSummaryLoads, m.fleetViewSummaryBytes, m.fleetViewOwnedLoads, m.fleetViewOwnedBytes, m.retainedPeakCensusGroups, m.retainedPeakCensusOverflow,
		m.cmdbIndexDegraded, m.cmdbIndexReads, m.cmdbIndexReadReasons, m.catalogComposition, m.noDataMemoryReads, m.noDataMemoryRenewals,
		m.queryFreeCompletions, m.executionEvidenceWrites, m.poolOverReleases, m.outputEventsByWireFormat, m.outputEventsWithoutMessage, m.outputEventsByKind, m.outputEventsRejected, m.outputRejectedStrategyOverflow, m.frozenStateRenewals, m.frozenStateCensus, m.inputSeriesDiscarded)...)
}

// inputSeriesDiscardedDependencyWithoutPrimary is input_series_discarded_total's
// one reason.
const inputSeriesDiscardedDependencyWithoutPrimary = "dependency_without_primary"

func (m phaseTwoMetrics) observe(observation observability.Observation) {
	m.workflow.observe(observation)
	m.shortPeriod.observe(observation)
	m.queryStatus.observe(observation)
	m.queryCodec.observe(observation)
	m.queryTruncation.observe(observation)
	m.queryUnavailable.observe(observation)
	if facts := observation.QueryCooldown; facts != nil {
		m.queryCooldown.WithLabelValues(facts.Event).Inc()
	}
	m.slotReadiness.observe(observation)
	m.observeSlotTiming(observation)
	if facts := observation.SourceRefresh; facts != nil {
		m.sourceRefreshes.WithLabelValues(string(facts.Status)).Inc()
		if facts.RetainedStaleRevisions > 0 {
			m.controlSourceRetainedStale.Add(float64(facts.RetainedStaleRevisions))
		}
		if facts.LastGoodIdentityChanged > 0 {
			m.controlSourceLastGoodIdentity.Add(float64(facts.LastGoodIdentityChanged))
		}
		if facts.CompiledStrategies > 0 {
			m.sourceCompiles.WithLabelValues("compiled").Add(float64(facts.CompiledStrategies))
		}
		if facts.ReusedStrategies > 0 {
			m.sourceCompiles.WithLabelValues("reused").Add(float64(facts.ReusedStrategies))
		}
		if slices.Contains(observability.SourceRefreshBuilds, facts.Build) {
			m.sourceRefreshBuilds.WithLabelValues(string(facts.Build)).Inc()
		}
		if observability.ValidSourceReadOutcome(facts.ReadMode, facts.ReadReason) {
			m.sourceReads.WithLabelValues(string(facts.ReadMode), string(facts.ReadReason)).Inc()
			if facts.StrategiesRead > 0 {
				m.sourceStrategiesRead.Add(float64(facts.StrategiesRead))
			}
			if facts.ChangeSignalPresent {
				m.sourceChangeSignalAge.Set(float64(facts.ChangeSignalAgeSeconds))
			} else {
				m.sourceChangeSignalAge.Set(math.NaN())
			}
		}
	}
	if facts := observation.ActivationFailure; facts != nil {
		m.activationFailures.WithLabelValues(string(facts.Stage), string(facts.Class)).Inc()
	}
	if facts := observation.DrainingQG; facts != nil {
		m.undrainedDrainingQueryGroups.Set(float64(facts.Undrained))
		m.drainingCursorPrunedQueryGroups.Set(float64(facts.CursorPruned))
	}
	if facts := observation.ControlReads; facts != nil {
		for read, spent := range map[string]struct {
			keys       int
			roundTrips int
			elapsed    float64
		}{
			"assignment": {facts.AssignmentKeys, facts.AssignmentRoundTrips, facts.AssignmentMilliseconds},
			"registry":   {facts.RegistryKeys, facts.RegistryRoundTrips, facts.RegistryMilliseconds},
		} {
			m.controlReadKeys.WithLabelValues(read).Add(float64(spent.keys))
			m.controlReadRoundTrips.WithLabelValues(read).Add(float64(spent.roundTrips))
			m.controlReadDuration.WithLabelValues(read).Observe(spent.elapsed / 1000)
		}
		for reason, count := range facts.RecordReads {
			m.controlRecordReads.WithLabelValues(reason).Add(float64(count))
		}
		for field, count := range facts.RecordMismatches {
			m.controlRecordMismatches.WithLabelValues(field).Add(float64(count))
		}
		m.controlRecordConflicts.WithLabelValues("settled").Add(float64(facts.RecordConflicts - facts.RecordConflictsAgain))
		m.controlRecordConflicts.WithLabelValues("again").Add(float64(facts.RecordConflictsAgain))
	}
	if facts := observation.Rebalance; facts != nil && observation.Result == observability.ResultSuccess {
		m.rebalancePlannedMoves.Set(float64(facts.PlannedMoves))
		m.rebalanceGap.Set(float64(facts.MostOwned - facts.LeastOwned))
		if facts.ShardAware != nil {
			m.shardUnawareReadyReplicas.Set(float64(len(facts.ShardAware.Unaware)))
		}
		// The segment skip gate, every round: no facts on the round is no
		// ask.
		skip := facts.SegmentSkip
		asked := skip != nil && skip.Asked
		m.segmentSkipAsked.Set(gaugeOne(asked))
		m.segmentSkipHeld.Set(gaugeOne(asked && skip.Held != ""))
		unaware := 0
		if asked {
			unaware = len(skip.Unaware)
		}
		m.segmentSkipUnawareReplicas.Set(float64(unaware))
		m.addAssignmentMoves(AssignmentMoveRebalance, facts.PublishedMoves, facts.PublishedFromSessionHolders)
		m.addAssignmentMoves(AssignmentMoveIneligible, facts.Replaced, facts.ReplacedFromSessionHolders)
		m.addAssignmentMoves(AssignmentMoveHolderGone, facts.Placed, facts.PlacedFromSessionHolders)
		if facts.Unfit > 0 {
			m.placementUnfit.Add(float64(facts.Unfit))
		}
		if bytes := facts.Bytes; bytes != nil {
			m.addAssignmentMoves(AssignmentMoveBytes, bytes.PublishedMoves, bytes.PublishedFromSessionHolders)
			m.byteOverloadedWorkers.Set(float64(len(bytes.Overloaded)))
			m.byteMostLoadedShare.Set(bytes.MostLoadedShare)
			m.byteUnreadGroups.Set(float64(bytes.Unread))
		}
		if facts.Paused {
			m.rebalancePaused.WithLabelValues("set_unstable").Inc()
		}
	}
	if facts := observation.AssignmentSweep; facts != nil && observation.Stage == observability.StageAssignmentSwept {
		result := "failed"
		if observation.Result == observability.ResultSuccess {
			result = "success"
		}
		if facts.Trigger != "" {
			m.assignmentSweeps.WithLabelValues(facts.Trigger, result).Inc()
		}
		m.assignmentSweepScanPages.Add(float64(facts.ScanPages))
	}
	if facts := observation.AssignmentIndex; facts != nil {
		switch observation.Stage {
		case observability.StageAssignmentIndexWritten:
			result := "failed"
			if observation.Result == observability.ResultSuccess {
				result = "success"
			}
			m.assignmentIndexWrites.WithLabelValues(result).Inc()
		case observability.StageAssignmentIndexRead:
			m.assignmentIndexReads.WithLabelValues(facts.Result).Inc()
			m.assignmentIndexStaleRounds.Set(float64(facts.StaleRounds))
			for label, count := range map[string]int{
				observability.AssignmentIndexOpened: facts.Opened, observability.AssignmentIndexRejected: facts.Rejected,
				observability.AssignmentIndexReleased: facts.Released, observability.AssignmentIndexRetained: facts.Retained,
			} {
				if count > 0 {
					m.assignmentIndexConfirm.WithLabelValues(label).Add(float64(count))
				}
			}
			if facts.Reads > 0 {
				path := "index"
				if facts.FullRead {
					path = "full"
				}
				m.assignmentRecordReads.WithLabelValues(path).Add(float64(facts.Reads))
			}
		}
	}
	if facts := observation.CursorAdvance; facts != nil {
		m.missedRounds.observeSkipped(*facts)
		reason := string(observability.ReasonOther)
		for _, known := range execution.ForwardSkipReasons {
			if facts.Reason == string(known) {
				reason = facts.Reason
			}
		}
		inFlight := facts.Status == observability.CursorAdvanceApplied && facts.InFlightSlot != 0
		m.scheduleCursorAdvances.WithLabelValues(facts.Status, facts.Refusal, reason, strconv.FormatBool(inFlight)).Inc()
	}
	if facts := observation.ActivationHold; facts != nil && observation.Stage == observability.StageActivationHold {
		m.activationHeldQueryGroups.Set(float64(facts.Held))
		m.activationHeldAgeSecondsMax.Set(float64(facts.MaxAgeSeconds))
	}
	if facts := observation.ActiveQGSet; facts != nil {
		if facts.Operation == "read" || facts.Operation == "write" || facts.Operation == "renew" {
			m.activeQGSetRedis.WithLabelValues(facts.Operation, facts.Result).Observe(facts.Duration.Seconds())
			if facts.Operation == "renew" && facts.Result == "success" {
				m.activeQGSetCount.Set(float64(facts.QueryGroups))
				m.activeQGSetBytes.Set(float64(facts.ObjectBytes))
			}
		}
		if facts.Operation == "renew" {
			// Counted on failure too: the batches renewed before the one that
			// failed were renewed.
			m.catalogRenewals.WithLabelValues("timeline", "aged").Add(float64(facts.TimelinesAged))
			m.catalogRenewals.WithLabelValues("timeline", "first").Add(float64(facts.TimelinesFirst))
		}
	}
	if facts := observation.QueryFailure; facts != nil && observation.Result == observability.ResultFailed {
		m.queryFailures.WithLabelValues(facts.Stage, facts.Category).Inc()
		if facts.SliceTimeout != "" {
			cause := facts.SliceTimeoutCause
			if cause == "" {
				cause = observability.InputSliceTimeoutCauseOther
			}
			m.inputSliceTimeouts.WithLabelValues(facts.SliceTimeout, cause).Inc()
		}
	}
	if facts := observation.ReplayExpiry; facts != nil {
		m.replayExpiries.WithLabelValues(facts.Reason).Inc()
	}
	if facts := observation.InputSliceValues; facts != nil {
		m.inputSliceValues.WithLabelValues(facts.Outcome, facts.Cut).Inc()
		m.inputSliceValuesSeconds.Observe(facts.Seconds)
	}
	if facts := observation.ReplayTakeover; facts != nil {
		m.replayTakeovers.WithLabelValues(facts.Outcome).Inc()
	}
	if facts := observation.SlotDiversion; facts != nil {
		m.slotDiversions.WithLabelValues(facts.Reason).Inc()
	}
	if facts := observation.RangeGate; facts != nil {
		// The normalized word: an outcome outside the list has already been
		// folded to unexplained, so the label set is the list and no more.
		m.rangeGateDecisions.WithLabelValues(facts.Outcome).Inc()
	}
	if observation.Component == observability.ComponentState && observation.Stage == observability.StageStatePreflight {
		result, reason := observability.NormalizeStatePreflight(observation.Result, observation.ReasonCode)
		m.statePreflights.WithLabelValues(string(result), string(reason)).Inc()
	}
	if observation.Component == observability.ComponentState && observation.Stage == observability.StageStateAdmission {
		result, reason := observability.NormalizeStateAdmission(observation.Result, observation.ReasonCode)
		m.stateAdmissions.WithLabelValues(string(result), string(reason)).Inc()
	}
	if observation.Stage == observability.StageSlotCompleted && observation.Err == nil &&
		observation.Operation != observability.OperationSupplement {
		if usage := observation.SlotBudgetUsage; usage != nil &&
			observability.RetainedShareApproaching(usage.RetainedBytes, usage.RetainedShareBytes) {
			m.retainedShareApproaching.Inc()
		}
		if usage := observation.SlotBudgetUsage; usage != nil {
			m.observeSlicing(usage)
		}
		if timing := observation.SlotTiming; timing != nil {
			m.observeWindowPipeline(timing)
		}
	}
	// A Slot given up at its share is past the threshold, not short of it:
	// counted here too, or an object refused on every Slot - the one this
	// counter exists to warn about - would leave it at zero, since none of
	// its Slots complete. One per Slot given up, not per refused attempt.
	if skipped := observation.SlotSkipped; observation.Stage == observability.StageSlotSkipped && skipped != nil && skipped.Share != nil {
		m.retainedShareApproaching.Add(float64(max(skipped.SlotCount, 1)))
	}
	m.observeSlotWait(observation)
	if facts := observation.ScheduleCutover; facts != nil {
		m.scheduleCutoverDuration.WithLabelValues(facts.Result).Observe(facts.Duration.Seconds())
		m.scheduleCutovers.WithLabelValues(facts.Result, facts.Reason).Inc()
		m.scheduleSegmentsPruned.Add(float64(facts.SegmentsPruned))
		for reason, count := range facts.PrunesSkipped {
			m.schedulePruneSkipped.WithLabelValues(reason).Add(float64(count))
		}
		for _, size := range facts.TimelineBytes {
			m.scheduleTimelineBytes.Observe(float64(size))
		}
		if facts.Result == "success" {
			m.scheduleCutoverPayload.Set(float64(facts.PayloadBytes))
			m.scheduleCutoverTimelineMax.Set(float64(facts.MaxTimelineBytes))
			m.scheduleCutoverTimelinesRead.Set(float64(facts.TimelinesRead))
			if m.scheduleCutoverFirstSeen.CompareAndSwap(false, true) {
				m.scheduleCutoverFirstDuration.Set(facts.Duration.Seconds())
				m.scheduleCutoverFirstTimelines.Set(float64(facts.TimelinesRead))
			}
			for decision, count := range facts.QueryGroups {
				m.scheduleCutoverQueryGroups.WithLabelValues(decision).Add(float64(count))
			}
			for decision, count := range facts.ReadHoldLinks {
				m.scheduleCutoverReadHoldLinks.WithLabelValues(decision).Add(float64(count))
			}
		}
	}
	if facts := observation.ObjectCatalog; facts != nil {
		m.objectCatalogRedis.WithLabelValues(facts.Operation, facts.Result).Observe(facts.Duration.Seconds())
		m.objectCatalogObjects.WithLabelValues(facts.Operation, "written").Add(float64(facts.Written))
		m.objectCatalogObjects.WithLabelValues(facts.Operation, "present").Add(float64(facts.Present))
		m.objectCatalogObjects.WithLabelValues(facts.Operation, "missing").Add(float64(facts.Missing))
		if facts.Operation == "renew" {
			m.catalogRenewals.WithLabelValues("object", "periodic").Add(float64(facts.RenewedObjects))
			m.catalogRenewals.WithLabelValues("context", "periodic").Add(float64(facts.RenewedContexts))
		}
		if facts.Operation == "write" {
			// Objects are counted whenever they were written, success or not:
			// a write that stored them and then failed on the manifest still
			// left them in the store for the retention.
			m.objectCatalogWrittenBytes.WithLabelValues("object").Add(float64(facts.ObjectBytes))
		}
		if facts.Operation == "write" && facts.Result == "success" {
			m.objectCatalogWrittenBytes.WithLabelValues("manifest").Add(float64(facts.ManifestBytes))
			m.objectCatalogManifestBytes.Set(float64(facts.ManifestBytes))
		}
	}
	if facts := observation.ObjectRead; facts != nil {
		m.objectReads.WithLabelValues(facts.Kind, facts.Result).Inc()
	}
	if facts := observation.StateGenerationSkew; facts != nil {
		m.stateGenerationSkew.WithLabelValues(facts.Kind).Inc()
	}
	if facts := observation.StateCarry; facts != nil && facts.Count > 0 {
		m.stateCarry.WithLabelValues(facts.Scope, facts.Result).Add(float64(facts.Count))
	}
	for _, fact := range observation.AlgorithmEvaluations {
		m.algorithmEvaluations.WithLabelValues(
			string(fact.SourceAlgorithmFamily), string(fact.Result),
		).Add(float64(max(1, fact.Count)))
	}
	if rejected := observation.HistoryCoverageRejected; rejected != nil {
		m.historyCoverageRejected.WithLabelValues(string(rejected.Rule)).Inc()
	}
	if facts := observation.HistoryCoverage; facts != nil {
		if facts.Resumed > 0 {
			m.historyCoverageUnsummarised.WithLabelValues("resumed").Add(float64(facts.Resumed))
		}
		if facts.Constrained > 0 {
			m.historyCoverageUnsummarised.WithLabelValues("constrained").Add(float64(facts.Constrained))
		}
	}
	if facts := observation.HistoryCoverage; facts != nil && facts.Abnormal > 0 {
		m.levelAbnormal.WithLabelValues("full").Add(float64(facts.Abnormal - facts.AbnormalOnIncomplete))
		m.levelAbnormal.WithLabelValues("incomplete").Add(float64(facts.AbnormalOnIncomplete))
	}
	for _, fact := range observation.LevelOutcomes {
		reason, origin := observability.LevelOutcomeLabels(fact)
		m.levelOutcomes.WithLabelValues(fact.Outcome, reason, origin).Add(float64(fact.Count))
	}
	for _, fact := range observation.RecoveryGates {
		m.recoveryBeside.WithLabelValues(string(fact.Cause)).Add(float64(fact.Records))
	}
	if observation.Stage == observability.StageNoDataEnd && observation.NoDataEnd != "" {
		m.noDataEnd.WithLabelValues(observation.NoDataEnd).Add(float64(observation.Counts.Keys))
	}
	for _, fact := range observation.RecoveryWithheld {
		m.recoveryWithheld.WithLabelValues(string(fact.Reason)).Add(float64(fact.Levels))
	}
	for _, fact := range observation.OpenAlertGates {
		m.openAlertGate.WithLabelValues(string(fact.Outcome)).Add(float64(fact.Records))
	}
	if facts := observation.ControlSourceRound; facts != nil {
		m.controlSourceRounds.WithLabelValues(facts.Outcome, controlSourceRoundExit(facts)).Inc()
	}
	for _, fact := range observation.AlgorithmInputs {
		m.algorithmInputs.WithLabelValues(
			string(fact.SourceAlgorithmFamily), string(fact.InputName),
			string(fact.DependencyPoint), string(fact.Result),
		).Add(float64(max(1, fact.Count)))
	}
	if observation.Component == observability.ComponentScheduler &&
		observation.Stage == observability.StageQueryAdmission && observation.QueryPermit != nil {
		m.observeQueryPermit(observation)
	}
	if observation.Component == observability.ComponentEvaluation &&
		observation.Stage == observability.StageNoDataDecided {
		m.observeNoDataSlot(observation)
		m.observeNoDataStall(observation)
		m.observeNoDataAbsence(observation)
	}
	if observation.Component == observability.ComponentOutput &&
		observation.Stage == observability.StageNoDataManualCloseChecked {
		m.observeNoDataManualClose(observation)
	}
	if facts := observation.TargetResolution; facts != nil {
		m.observeTargetResolution(facts)
	}
	if facts := observation.NoDataMemoryRefusal; facts != nil {
		m.noDataMemoryRefusals.WithLabelValues(facts.Reason, facts.Record).Inc()
	}
	if facts := observation.NoDataMemoryWrite; facts != nil {
		m.noDataMemoryWrites.WithLabelValues(facts.Outcome).Inc()
	}
	if observation.Stage == observability.StageExecutionEvidenceWritten {
		m.executionEvidenceWrites.WithLabelValues(string(observation.Result)).Inc()
	}
	if facts := observation.PoolOverRelease; facts != nil && slices.Contains(observability.PoolOverReleaseKinds, facts.Kind) {
		m.poolOverReleases.WithLabelValues(facts.Kind).Inc()
	}
	if observation.Stage == observability.StageEventACKed {
		for format, count := range observation.OutputWireFormats {
			m.outputEventsByWireFormat.WithLabelValues(observability.NormalizeWireFormat(format)).Add(float64(count))
		}
		for key, count := range observation.OutputEventKinds {
			m.outputEventsByKind.WithLabelValues(
				observability.NormalizeWireFormat(key.Format), observability.NormalizeOutputEventKind(key.EventKind),
			).Add(float64(count))
		}
		if write := observation.OutputWrite; write != nil {
			for _, rejected := range write.Rejected {
				strategy, labelled := m.outputRejectedStrategies.label(rejected.StrategyID)
				if !labelled {
					m.outputRejectedStrategyOverflow.Inc()
				}
				m.outputEventsRejected.WithLabelValues(observability.NormalizeOutputRejectRule(rejected.Rule), strategy).Inc()
				m.flow.outputRejectedAll.Inc()
			}
			for _, bucket := range write.WithoutMessageBy {
				m.outputEventsWithoutMessage.WithLabelValues(
					observability.NormalizeWireFormat(bucket.Format), observability.NormalizeOutputEventKind(bucket.EventKind),
				).Add(float64(bucket.Events))
			}
		}
	}
	if observation.Stage == observability.StageProgressCommitted &&
		(observation.ProgressCompletionKind == string(execution.CompletionGapSkipped) ||
			observation.ProgressCompletionKind == string(execution.CompletionSnapshotUnavailable)) {
		// Counted here, unconditionally, for every query-free completion --
		// including the ones carrying no evidence. A counter that only fired
		// when there was something to say would leave a runtime that records
		// nothing looking like one where nothing happened.
		m.queryFreeCompletions.WithLabelValues(
			observation.ProgressCompletionKind, readingOf(observation.ExecutionEvidence),
		).Inc()
	}
	if facts := observation.NoDataMemoryRead; facts != nil {
		m.noDataMemoryReads.WithLabelValues(facts.Representation).Inc()
		if facts.ManualClosesUnread {
			m.noDataManualCloseReadFailures.WithLabelValues("memory_load").Inc()
		}
	}
	if observation.Stage == observability.StageNoDataMemoryRenewed && observation.NoDataMemoryRenewal != nil {
		m.noDataMemoryRenewals.WithLabelValues(
			string(observation.Result), string(observation.ReasonCode),
		).Inc()
	}
	if facts := observation.FrozenStateRenewal; facts != nil {
		m.frozenStateCensus.WithLabelValues(frozenCensusDue).Add(float64(facts.Due))
		m.frozenStateCensus.WithLabelValues(frozenCensusRead).Add(float64(facts.Read))
		m.frozenStateCensus.WithLabelValues(frozenCensusWritten).Add(float64(facts.Written))
		for series, counts := range facts.SeriesClasses {
			for class, count := range counts {
				m.stateSeriesClass.WithLabelValues(string(observability.NormalizeStateSeriesClass(class)), string(series)).Add(float64(count))
			}
		}
		for reason, count := range facts.NotWritten {
			m.stateSeriesNotWritten.WithLabelValues(string(observability.NormalizeStateNotWrittenReason(reason))).Add(float64(count))
		}
		for series, count := range facts.MembersLeft {
			m.stateSegmentMembersLeft.WithLabelValues(string(series)).Add(float64(count))
		}
		// Added rather than incremented once: one observation carries a whole
		// Slot's outcomes, and a Slot that renewed two hundred keys is not the
		// same event as one that renewed one.
		m.frozenStateRenewals.WithLabelValues(
			frozenRenewalLabel(execution.FrozenRenewalRenewed)).Add(float64(facts.Renewed))
		m.frozenStateRenewals.WithLabelValues(
			frozenRenewalLabel(execution.FrozenRenewalFresh)).Add(float64(facts.Fresh))
		m.frozenStateRenewals.WithLabelValues(
			frozenRenewalLabel(execution.FrozenRenewalMissing)).Add(float64(facts.Missing))
		m.frozenStateRenewals.WithLabelValues(
			frozenRenewalLabel(execution.FrozenRenewalFailed)).Add(float64(facts.Failed))
	}
	if facts := observation.GapProgress; facts != nil {
		m.gapGuardScopeRounds.WithLabelValues(
			facts.Status, contract.NormalizeGapScopeReason(facts.Reason), facts.Progress,
		).Inc()
	}
	// Dispatched on the facts rather than on a component and stage: the hops
	// are reported from the control plane and from the evaluation, and the
	// point of the family is that one reader sees all of them.
	m.observeNoDataCensus(observation)
	if facts := observation.SegmentContent; facts != nil {
		m.segmentContent.WithLabelValues(facts.State).Inc()
	}
	if facts := observation.InPlaceWait; facts != nil {
		m.inPlaceWaits.WithLabelValues(observability.InPlaceWaitBucket(time.Duration(facts.TotalMillis) * time.Millisecond)).Inc()
		m.inPlaceHeldInputBytes.Observe(float64(facts.HeldInputBytes))
	}
	if observation.Component == observability.ComponentControlPlane &&
		observation.Stage == observability.StageSourceWithheld {
		m.observeSourceWithheld(observation)
	}
	if observation.Component == observability.ComponentControlPlane && observation.SourceKind != "" &&
		(observation.Result == observability.ResultDegraded || observation.Result == observability.Result(observability.ResultRecovered)) {
		m.sourceObservations.WithLabelValues(
			string(observation.SourceKind), string(observation.Result), string(observation.ReasonCode),
		).Inc()
	}
	if observation.Component == observability.ComponentOwnership && isOwnershipTransitionStage(observation.Stage) {
		reasonClass := observability.NormalizeMetricReason(
			observability.ComponentOwnership, observation.ReasonCode, observation.Result,
		)
		m.ownershipTransitions.WithLabelValues(
			string(observation.Stage), string(observation.Result), string(reasonClass),
		).Inc()
	}
	if lease, result, reason, renewal := leaseRenewalCell(observation); renewal {
		m.leaseRenewals.WithLabelValues(lease, result, reason).Inc()
	}
	if site := ownershipRefusalSite(observation); site != "" {
		m.ownershipRefusals.WithLabelValues(site, string(observation.ReasonCode)).Inc()
	}
	if observation.Stage == observability.StageOutputUnapplied && slices.Contains(outputUnappliedReasons(), string(observation.ReasonCode)) {
		m.handover.outputUnapplied.WithLabelValues(string(observation.ReasonCode)).Inc()
	}
	m.segmentShadow.observe(observation.SegmentShadow)
	if facts := observation.StateWriteReuse; facts != nil && !facts.Empty() {
		for key, count := range facts.Counts {
			m.stateWriteReuse.WithLabelValues(string(key.Class), string(key.Stored)).Add(float64(count))
		}
	}
	if facts := observation.StateAlreadyApplied; facts != nil && !facts.Empty() {
		for key, count := range facts.Counts {
			m.stateAlreadyApplied.WithLabelValues(string(key.Site), string(observability.NormalizeStateAlreadyAppliedKind(key.Kind))).Add(float64(count))
		}
	}
	if facts := observation.StateVersionConflict; facts != nil && !facts.Empty() {
		for key, count := range facts.Counts {
			m.stateVersionConflict.WithLabelValues(string(key.Site), string(observability.NormalizeStateVersionConflictKind(key.Kind))).Add(float64(count))
		}
	}
	if facts := observation.StateSuperseded; facts != nil && facts.Count > 0 {
		m.stateSuperseded.WithLabelValues(string(observability.NormalizeStateSupersededSite(facts.Site)),
			string(observability.NormalizeStateSupersededOperation(observation.Operation))).Add(float64(facts.Count))
	}
	if observation.Component == observability.ComponentResource && observation.Stage == observability.StageResourceHard &&
		observation.CapacityBudget != "" {
		// The resource line is a refusal and nothing else.
		m.capacity.WithLabelValues(normalizePhaseTwoBudget(observation.CapacityBudget), "rejected").Inc()
	}
	if usage := observation.SlotBudgetUsage; observation.Stage == observability.StageSlotCompleted && observation.Err == nil &&
		usage != nil {
		if usage.DependencySeriesDiscarded > 0 {
			m.inputSeriesDiscarded.WithLabelValues(inputSeriesDiscardedDependencyWithoutPrimary).Add(float64(usage.DependencySeriesDiscarded))
		}
		for budget, held := range map[observability.CapacityBudget]uint64{
			observability.CapacityBudgetSeries: usage.Series, observability.CapacityBudgetRetainedBytes: usage.RetainedBytes,
			observability.CapacityBudgetStateMutations: usage.StateMutations, observability.CapacityBudgetEvents: usage.Events,
			observability.CapacityBudgetGapMutations: usage.GapMutations,
		} {
			if held > 0 {
				m.capacity.WithLabelValues(string(budget), "admitted").Inc()
			}
		}
	}
	stage := phaseTwoBusyStage(observation.Stage)
	if stage == "" {
		return
	}
	if observation.Duration >= 0 {
		m.busy.WithLabelValues(stage).Add(observation.Duration.Seconds())
	}
	if phaseTwoWorkCompleted(observation) {
		for kind, count := range phaseTwoWork(observation) {
			if count > 0 {
				m.work.WithLabelValues(kind).Add(float64(count))
			}
		}
	}
	// Progress means rounds moving: a supplement keeping these fresh would
	// hide rounds that stopped.
	if kind := phaseTwoProgressKind(observation.Stage); kind != "" && observation.Result == observability.ResultSuccess &&
		observation.Operation != observability.OperationSupplement {
		m.lastProgress.WithLabelValues(kind).Set(float64(time.Now().Unix()))
	}
}

// The three stages of the series census, in the order a reader walks them.
const (
	frozenCensusDue     = "due"
	frozenCensusRead    = "read"
	frozenCensusWritten = "written"
)

var frozenCensusStages = []string{frozenCensusDue, frozenCensusRead, frozenCensusWritten}

// frozenRenewalLabel is the label one renewal outcome is counted under.
//
// Lower case, unlike the contract value it comes from, because it reads beside
// the other result labels of this subsystem rather than beside the Go
// constant. Derived rather than written out as a second list: a map here would
// be a place for a fifth outcome to be missing from, and the contract already
// owns which outcomes exist.
func frozenRenewalLabel(outcome execution.FrozenRenewalOutcome) string {
	return strings.ToLower(string(outcome))
}

// observeTargetResolution counts one Plan's resolution and each of its
// selectors; a target scope's dynamic groups are counted as selectors only,
// the resolution count being target plans'. The labels are closed by the
// resolver's own lists; a word off them lands on other rather than opening a
// series.
func (m phaseTwoMetrics) observeTargetResolution(facts *observability.TargetResolutionFacts) {
	state := "other"
	for _, known := range targetplan.ResolutionStates {
		if string(known) == facts.State {
			state = facts.State
		}
	}
	if !facts.ScopeGroups {
		m.targetPlanResolutions.WithLabelValues(state).Inc()
	}
	for _, selector := range facts.Selectors {
		kind, selectorState, reason := "other", "other", "other"
		switch selector.Kind {
		case targetplan.SelectorKindStatic, targetplan.SelectorKindGroup, targetplan.SelectorKindTopology, targetplan.SelectorKindExclude:
			kind = selector.Kind
		}
		for _, known := range targetplan.SelectorStates {
			if string(known) == selector.State {
				selectorState = selector.State
			}
		}
		for _, known := range targetplan.SelectorReasons {
			if known == selector.Reason {
				reason = selector.Reason
			}
		}
		m.targetSelectorResolutions.WithLabelValues(kind, selectorState, reason).Inc()
		if kind == targetplan.SelectorKindExclude && reason == targetplan.ReasonExcludedAbsent && selector.Dropped > 0 {
			m.targetExcludedAbsentMembers.Add(float64(selector.Dropped))
		}
	}
}

func (m phaseTwoMetrics) observeNoDataSlot(observation observability.Observation) {
	facts := observation.NoDataSlot
	if facts == nil || facts.Plans <= 0 {
		return
	}
	m.noDataSlotPlans.WithLabelValues(facts.Outcome).Add(float64(facts.Plans))
}

// observeNoDataAbsence adds one judging Plan's group counts to each cell. The
// zeros are added too, which changes nothing in the counter and everything in
// what a flat zero means: the label was written by a round that counted none.
func (m phaseTwoMetrics) observeNoDataAbsence(observation observability.Observation) {
	facts := observation.NoDataAbsence
	if facts == nil {
		return
	}
	for outcome, count := range map[string]uint64{
		"expected": facts.Expected, "present": facts.Present, "absent": facts.Absent,
		"unavailable": facts.Unavailable, "dropped": facts.Dropped,
		"expired": facts.Expired, "suppressed": facts.Suppressed, "manual_closed": facts.ManualClosed,
	} {
		m.noDataAbsences.WithLabelValues(outcome).Add(float64(count))
	}
}

// noDataManualCloseReadSites is where a strategy's manual closes are read.
var noDataManualCloseReadSites = []string{"memory_load", "output_check"}

// observeNoDataManualClose counts what the output's manual-close check did
// with one batch, from the check's own line.
func (m phaseTwoMetrics) observeNoDataManualClose(observation observability.Observation) {
	facts := observation.NoDataManualClose
	if facts == nil {
		return
	}
	if facts.Dropped > 0 {
		m.noDataManualCloseDropped.Add(float64(facts.Dropped))
	}
	if facts.CheckFailed {
		m.noDataManualCloseReadFailures.WithLabelValues("output_check").Inc()
	}
}

// observeNoDataStall counts one Plan the round it stopped, not every round it
// stays stopped.
func (m phaseTwoMetrics) observeNoDataStall(observation observability.Observation) {
	facts := observation.NoDataStall
	if facts == nil || facts.Outcome == "" {
		return
	}
	m.noDataStalls.WithLabelValues(facts.Outcome).Inc()
}

// observeNoDataCensus counts the Plans a Slot found, including none. A Slot
// with no such Plan still reports, because that zero is the reading.
func (m phaseTwoMetrics) observeNoDataCensus(observation observability.Observation) {
	facts := observation.NoDataCensus
	if facts == nil {
		return
	}
	if facts.Hop != "" {
		m.noDataPlansByHop.WithLabelValues(facts.Hop).Add(float64(facts.Plans))
	}
	// The unlabelled counter is the due hop and nothing else, kept because it
	// is what the current read-out asks for. One emission feeds both, so they
	// cannot disagree.
	if facts.Hop == observability.NoDataHopDue {
		m.noDataPlansSeen.Add(float64(facts.Plans))
	}
}

// observeSourceWithheld counts one named line, and the cut the round reported
// on its last line. The drop rides on a line rather than on its own
// observation because there is no round with a drop and no line: the budget
// only cuts what did not fit after it was filled.
func (m phaseTwoMetrics) observeSourceWithheld(observation observability.Observation) {
	facts := observation.SourceWithheld
	if facts == nil {
		return
	}
	m.sourceWithheldLines.WithLabelValues(sourceWithheldLineNamed).Inc()
	if facts.Dropped > 0 {
		m.sourceWithheldLines.WithLabelValues(sourceWithheldLineDropped).Add(float64(facts.Dropped))
	}
}

func (m phaseTwoMetrics) observeQueryPermit(observation observability.Observation) {
	facts := observation.QueryPermit
	// Occupancy is no longer published from here. These are permit events, and
	// publishing a level only when it is about to change reports the boundary
	// rather than the interval -- in production the resulting gauge never rose
	// above one while thousands of permits were granted per minute. The permit
	// collector reads the same counters at scrape time instead.
	if facts.Admission && isPhaseTwoQueryOperation(observation.Operation) &&
		isPhaseTwoQueryAdmissionResult(observation.Result) {
		m.queryAdmission.WithLabelValues(string(observation.Operation), string(observation.Result)).Inc()
	}
}

func isPhaseTwoQueryOperation(operation observability.Operation) bool {
	switch operation {
	case observability.OperationNormal, observability.OperationRetry,
		observability.OperationReplay, observability.OperationProbe:
		return true
	default:
		return false
	}
}

func isPhaseTwoQueryAdmissionResult(result observability.Result) bool {
	for _, allowed := range phaseTwoQueryAdmissionResults {
		if result == allowed {
			return true
		}
	}
	return false
}

func (r *Recorder) SetOwnedQueryGroups(count int) {
	if r == nil || r.phaseTwo.ownedQueryGroups == nil {
		return
	}
	if count < 0 {
		count = 0
	}
	r.phaseTwo.ownedQueryGroups.WithLabelValues("complete").Set(float64(count))
}

// ownershipRefusalSites is where a refusal can be met, as the counter's site
// label spells them. One list so the pre-registration and the classifier
// below cannot disagree.
var ownershipRefusalSites = []string{"admission", "state_apply", "lease", "renewal", "control"}

// ownershipRefusalSite classifies an observation for ownership_refusals_total:
// the site when its reason is one of the store's four refusals, "" when it
// is not one to count. The admission check is counted on the fence_checked
// relay and not on the state-side admission line it is relayed from, so one
// refusal is one.
func ownershipRefusalSite(observation observability.Observation) string {
	if !isOwnershipRefusalReason(observation.ReasonCode) {
		return ""
	}
	switch observation.Component {
	case observability.ComponentOwnership:
		switch observation.Stage {
		case observability.StageFenceChecked:
			return "admission"
		case observability.StageLeaseRenewed:
			return "renewal"
		case observability.StageAssignmentAcquired, observability.StageAssignmentLost,
			observability.StageTakeoverStarted, observability.StageTakeoverCompleted:
			return "lease"
		default:
			return "control"
		}
	case observability.ComponentState:
		if observation.Stage == observability.StageStateApplied {
			return "state_apply"
		}
	}
	return ""
}

func isOwnershipRefusalReason(reason observability.ReasonCode) bool {
	for _, refusal := range ownership.RefusalReasons {
		if string(reason) == refusal {
			return true
		}
	}
	return false
}

func isOwnershipTransitionStage(stage observability.Stage) bool {
	for _, transition := range phaseTwoOwnershipTransitions {
		if stage == transition {
			return true
		}
	}
	return false
}

func phaseTwoWorkCompleted(observation observability.Observation) bool {
	if observation.Err != nil {
		return false
	}
	switch observation.Stage {
	case observability.StageEventACKed:
		return observation.Result == observability.ResultSuccess
	case observability.StageProgressCommitted:
		return observation.Result == observability.ResultSuccess || observation.Result == observability.ResultDegraded ||
			observation.Result == observability.ResultTerminal
	default:
		return observation.Result == observability.ResultSuccess || observation.Result == observability.ResultDegraded ||
			observation.Result == observability.ResultTerminal
	}
}

func phaseTwoBusyStage(stage observability.Stage) string {
	switch stage {
	case observability.StageQueryCompleted:
		return "query"
	case observability.StageEvaluationCompleted:
		return "evaluation"
	case observability.StageEventACKed:
		return "event"
	case observability.StageStatePreflight, observability.StageGapLoaded, observability.StageSideEffectAdmission,
		observability.StagePlanActivationChecked, observability.StageGapGuardCommitted, observability.StageMutationCompared,
		observability.StageStateAdmission, observability.StageStateApplied:
		return "state"
	case observability.StageProgressCommitted:
		return "progress"
	default:
		return ""
	}
}

func phaseTwoProgressKind(stage observability.Stage) string {
	switch stage {
	case observability.StageQueryCompleted, observability.StageEvaluationCompleted,
		observability.StageEventACKed, observability.StageStateApplied, observability.StageProgressCommitted:
		return string(stage)
	default:
		return ""
	}
}

func phaseTwoWork(observation observability.Observation) map[string]int64 {
	work := make(map[string]int64, 4)
	switch observation.Stage {
	case observability.StageEvaluationCompleted:
		work["record"] = observation.Counts.Records
	case observability.StageEventACKed:
		work["event_ack"] = observation.Counts.Events
	case observability.StageStatePreflight:
		work["state_load"] = observation.Counts.Keys
	case observability.StageStateApplied:
		work["state_apply"] = observation.Counts.Keys
	case observability.StageProgressCommitted:
		work["progress_commit"] = 1
	}
	return work
}

func normalizePhaseTwoBudget(budget observability.CapacityBudget) string {
	switch budget {
	case observability.CapacityBudgetSeries, observability.CapacityBudgetRetainedBytes,
		observability.CapacityBudgetStateMutations, observability.CapacityBudgetEvents,
		observability.CapacityBudgetGapMutations:
		return string(budget)
	default:
		return "other"
	}
}

// loadedGauge is a Gauge that emits no series until it has been set once.
// The gauges of the observe-only family have zero as their healthy value,
// and a zero emitted before the first computation reads exactly like a
// healthy steady state: a reader checking "is the count below what it
// should be" right after a rollout gets a confident wrong answer. Holding
// the series back until the first Set turns "not loaded yet" from a wrong
// answer into no answer. Describe is unchanged so the descriptor catalogue
// still lists the family.
//
// This trades one ambiguity for another: before, zero meant "healthy" or
// "not loaded yet"; now an absent series means "not loaded yet" or "the
// endpoint was not scraped at all". The trade only pays because the second
// pair is separable by companion series: when the endpoint is missing every
// series is missing, so a reader that sees the rest of this registry but not
// one of these gauges knows it is looking at a process that has not loaded
// that fact yet. Not emitting is therefore readable only while other series
// of the same registry are always present, the principle stated at the top
// of due_index.go for zero-valued counters, now a precondition of this
// family. Acceptance reads must check a companion series before concluding
// anything from an absent one.
type loadedGauge struct {
	gauge  prometheus.Gauge
	loaded atomic.Bool
}

// gaugeOne is a yes-or-no reading as a gauge: 1 or 0.
func gaugeOne(yes bool) float64 {
	if yes {
		return 1
	}
	return 0
}

func newLoadedGauge(opts prometheus.GaugeOpts) *loadedGauge {
	return &loadedGauge{gauge: prometheus.NewGauge(opts)}
}

func (gauge *loadedGauge) Set(value float64) {
	gauge.gauge.Set(value)
	gauge.loaded.Store(true)
}

// Unload takes the gauge off the scrape until something sets it again. For
// a reading that belongs to a role this process has stopped playing: the
// last value it had is not this process's answer any more, and a series
// that keeps reporting it is worse than one that is absent, because the
// absent one is read as "not this replica" and the stale one is read as a
// current answer - and these gauges are aggregated with max across
// replicas, so one replica's stale number outranks the current Leader's.
func (gauge *loadedGauge) Unload() {
	gauge.loaded.Store(false)
}

func (gauge *loadedGauge) Describe(ch chan<- *prometheus.Desc) {
	gauge.gauge.Describe(ch)
}

func (gauge *loadedGauge) Collect(ch chan<- prometheus.Metric) {
	if gauge.loaded.Load() {
		gauge.gauge.Collect(ch)
	}
}

// ControlLeaderStepDown takes this process's Control Leader readings off the
// scrape: it is not the Leader any more, and what it last saw as one is not
// an answer about the fleet now. Every one of these is a leader-round gauge
// whose HELP says to aggregate replicas with max, which is exactly the
// aggregation a stale value wins.
//
// The salt mode's gauges (realtime_salt_groups, realtime_salt_held_groups) are
// set to 0: a replica that never led reads 0 for them too.
//
// The per-replica gauges are not here: a replica reports its own view of
// draining Query Groups, its own index staleness, whether it leads or not,
// and those readings stay true.
// FleetOverdueEpisodeBegan counts one object this replica's rows began to
// find overdue, under its read hold then (fleet.OverdueEpisode.HoldClass).
func (r *Recorder) FleetOverdueEpisodeBegan(hold string) {
	if r == nil || r.phaseTwo.fleetOverdueEpisodes == nil {
		return
	}
	r.phaseTwo.fleetOverdueEpisodes.WithLabelValues(hold).Inc()
}

// The reasons a fleet restore read did not get an object's record, closed.
const (
	FleetRestoreUnreadRedisError = "redis_error"
	FleetRestoreUnreadUnreached  = "unreached"
)

// FleetRestoreUnreadReasons is the closed list fleet_restore_unread_total's
// reason comes from.
var FleetRestoreUnreadReasons = []string{FleetRestoreUnreadRedisError, FleetRestoreUnreadUnreached}

// FleetRestoreUnread counts an object whose record the restore read did not
// get, by reason (FleetRestoreUnreadReasons).
func (r *Recorder) FleetRestoreUnread(reason string) {
	if r == nil || r.phaseTwo.fleetRestoreUnread == nil {
		return
	}
	r.phaseTwo.fleetRestoreUnread.WithLabelValues(reason).Inc()
}

// The reasons assignment_moves_total names, closed.
const (
	AssignmentMoveRebalance  = "rebalance"
	AssignmentMoveBytes      = "bytes"
	AssignmentMoveIneligible = "ineligible"
	AssignmentMoveHolderGone = "holder_gone"
)

// AssignmentMoveReasons is every reason, for closed label sets.
var AssignmentMoveReasons = []string{AssignmentMoveRebalance, AssignmentMoveBytes, AssignmentMoveIneligible, AssignmentMoveHolderGone}

// addAssignmentMoves counts moves of one reason, the part taken from a holder
// under a worker session as session and the rest as no_session.
func (m *phaseTwoMetrics) addAssignmentMoves(reason string, moves, fromSession int) {
	if fromSession > 0 {
		m.assignmentMoves.WithLabelValues(reason, "session").Add(float64(fromSession))
	}
	if rest := moves - fromSession; rest > 0 {
		m.assignmentMoves.WithLabelValues(reason, "no_session").Add(float64(rest))
	}
}

func (r *Recorder) ControlLeaderStepDown() {
	if r == nil {
		return
	}
	for _, gauge := range []*loadedGauge{
		r.phaseTwo.rebalancePlannedMoves, r.phaseTwo.rebalanceGap, r.phaseTwo.shardUnawareReadyReplicas,
		r.phaseTwo.segmentSkipAsked, r.phaseTwo.segmentSkipHeld, r.phaseTwo.segmentSkipUnawareReplicas,
		r.phaseTwo.activationHeldQueryGroups, r.phaseTwo.activationHeldAgeSecondsMax,
		r.phaseTwo.byteOverloadedWorkers, r.phaseTwo.byteMostLoadedShare, r.phaseTwo.byteUnreadGroups,
	} {
		if gauge != nil {
			gauge.Unload()
		}
	}
	// The salt mode's gauges go to 0 rather than off the scrape: every replica reports them from 0, and rolling back
	// reads every Leader's as 0.
	r.SetRealtimeSaltModes(0, nil)
}

// readingOf is the counter's word for one completion's evidence.
//
// It delegates rather than switching here: the split between "every Plan" and
// "some of them" is the same split the gap fold turns on, and two copies of it
// would let the page and the counter disagree about which Slots were gaps.
func readingOf(facts *observability.ExecutionEvidenceFacts) string {
	if facts == nil {
		return execution.EvidenceReadingAbsent
	}
	return execution.ReadEvidence(&execution.ExecutionEvidence{
		Kind:         execution.ExecutionEvidenceKind(facts.Kind),
		PlansApplied: facts.PlansApplied, PlansTotal: facts.PlansTotal,
	})
}

// AddStrategiesReturnedAfterRemoval counts strategies the source-set ledger
// saw listed again after their Plan had left the Catalog.
// QueryCooldownSaveResults is every result of a pool record write, closed.
var QueryCooldownSaveResults = []string{"written", "superseded", "failed"}

// QueryCooldownLoadResults is every result of a pool record read, closed.
var QueryCooldownLoadResults = []string{"found", "absent", "undecodable", "failed"}

// DiagnosticRedisClients are the diagnostic Redis clients whose failures are
// counted by reason.
var DiagnosticRedisClients = []string{"evidence", "auth", "lifecycle", "instance"}

// ObserveDiagnosticRedisFailure counts one unanswered call of a diagnostic
// client by its reason; a client or reason outside the closed sets is
// counted under other rather than creating a series.
func (r *Recorder) ObserveDiagnosticRedisFailure(client, reason string) {
	if r == nil || r.phaseTwo.diagnosticRedisFailures == nil {
		return
	}
	known := func(value string, values []string) bool {
		for _, candidate := range values {
			if value == candidate {
				return true
			}
		}
		return false
	}
	if !known(client, DiagnosticRedisClients) {
		return
	}
	if !known(reason, redisfailure.Reasons) {
		reason = redisfailure.Other
	}
	r.phaseTwo.diagnosticRedisFailures.WithLabelValues(client, reason).Inc()
}

// ObserveDiagnosticRedisDialRetry counts one second dial of a diagnostic
// client by why the first failed; a client or reason outside the closed sets
// is counted as ObserveDiagnosticRedisFailure counts it.
func (r *Recorder) ObserveDiagnosticRedisDialRetry(client, reason string) {
	if r == nil || r.phaseTwo.diagnosticRedisDialRetries == nil || !slices.Contains(DiagnosticRedisClients, client) {
		return
	}
	if !slices.Contains(redisfailure.Reasons, reason) {
		reason = redisfailure.Other
	}
	r.phaseTwo.diagnosticRedisDialRetries.WithLabelValues(client, reason).Inc()
}

// ControlFactsWriteResults is every result of a fleet control record write,
// closed.
var ControlFactsWriteResults = []string{"written", "invalid", "oversized", "failed"}

// ObserveControlFactsWrite counts one fleet control record write by its
// result; a result outside ControlFactsWriteResults is dropped rather than
// creating a series.
func (r *Recorder) ObserveControlFactsWrite(result string) {
	if r == nil || r.phaseTwo.controlFactsWrites == nil {
		return
	}
	for _, known := range ControlFactsWriteResults {
		if result == known {
			r.phaseTwo.controlFactsWrites.WithLabelValues(result).Inc()
			return
		}
	}
}

// PlanCarriesReadResults is every result of a plan carries read, closed.
var PlanCarriesReadResults = []string{"read", "no_open_segment", "failed"}

// ObservePlanCarriesRead counts one plan carries read by its result; a result
// outside PlanCarriesReadResults is dropped rather than creating a series.
func (r *Recorder) ObservePlanCarriesRead(result string) {
	if r == nil || r.phaseTwo.planCarriesReads == nil {
		return
	}
	for _, known := range PlanCarriesReadResults {
		if result == known {
			r.phaseTwo.planCarriesReads.WithLabelValues(result).Inc()
			return
		}
	}
}

// ObservePlanSegmentsRead counts one plan segments read by its result, the
// words of PlanCarriesReadResults; another is dropped rather than creating a
// series.
func (r *Recorder) ObservePlanSegmentsRead(result string) {
	if r == nil || r.phaseTwo.planSegmentsReads == nil {
		return
	}
	for _, known := range PlanCarriesReadResults {
		if result == known {
			r.phaseTwo.planSegmentsReads.WithLabelValues(result).Inc()
			return
		}
	}
}

// ObserveQueryCooldownSave counts one pool record write by its result; a
// result outside QueryCooldownSaveResults is dropped rather than creating a
// series.
func (r *Recorder) ObserveQueryCooldownSave(result string) {
	if r == nil || r.phaseTwo.queryCooldownSaves == nil {
		return
	}
	for _, known := range QueryCooldownSaveResults {
		if result == known {
			r.phaseTwo.queryCooldownSaves.WithLabelValues(result).Inc()
			return
		}
	}
}

// ObserveQueryCooldownLoad counts one pool record read by its result; a
// result outside QueryCooldownLoadResults is dropped rather than creating a
// series.
func (r *Recorder) ObserveQueryCooldownLoad(result string) {
	if r == nil || r.phaseTwo.queryCooldownLoads == nil {
		return
	}
	for _, known := range QueryCooldownLoadResults {
		if result == known {
			r.phaseTwo.queryCooldownLoads.WithLabelValues(result).Inc()
			return
		}
	}
}

// ObserveEventBusinessAttribution counts one global business event by the
// source its business came from; a source outside
// contract.BusinessAttributionSources is dropped rather than creating a
// series.
func (r *Recorder) ObserveEventBusinessAttribution(source string) {
	if r == nil || r.phaseTwo.eventBusinessAttribution == nil {
		return
	}
	for _, known := range contract.BusinessAttributionSources {
		if source == known {
			r.phaseTwo.eventBusinessAttribution.WithLabelValues(source).Inc()
			return
		}
	}
}

// DetectionSnapshotResults and DetectionSnapshotStates are the closed label
// values of the detection snapshot families: a snapshot whole, truncated or
// dropped, and the states a named output can be in on one, with _other for
// a state this build does not name.
var (
	DetectionSnapshotResults = contract.DetectionSnapshotResults
	DetectionSnapshotStates  = []string{string(execution.NamedOutputSuccess), string(execution.NamedOutputPartial),
		string(execution.NamedOutputMissing), string(execution.NamedOutputError), string(execution.NamedOutputUnsupported), "_other"}
)

// ObserveRealtimeEarlyCompared counts the records an event was written
// early for, by how they were held against their closing event (worker's
// Ports.ObserveRealtimeEarlyCompared); a result outside the closed set is
// not counted.
func (r *Recorder) ObserveRealtimeEarlyCompared(result string, records uint64) {
	if r == nil || r.phaseTwo.realtimeEarlyCompared == nil || records == 0 ||
		!slices.Contains(observability.RealtimeEarlyComparedResults(), result) {
		return
	}
	r.phaseTwo.realtimeEarlyCompared.WithLabelValues(result).Add(float64(records))
}

// ObserveRealtimeHold counts a realtime holding's result (realtimeruntime's Config.ObserveHold); a result outside the
// closed set is not counted.
func (r *Recorder) ObserveRealtimeHold(result string) {
	if r == nil || r.phaseTwo.realtimeHolds == nil || !slices.Contains(realtimeruntime.HoldResults(), result) {
		return
	}
	r.phaseTwo.realtimeHolds.WithLabelValues(result).Inc()
}

// ObserveRealtimePeriod counts a realtime period handed over (realtimeperiod's SourceConfig.ObservePeriod): how it
// closed, and each reason its Plans read it PARTIAL by, once a period. Values outside the closed sets are not counted.
func (r *Recorder) ObserveRealtimePeriod(facts realtimeperiod.PeriodFacts) {
	if r == nil || r.phaseTwo.realtimePeriodCloses == nil {
		return
	}
	if slices.Contains(realtimeperiod.ClosedByValues(), facts.ClosedBy) {
		r.phaseTwo.realtimePeriodCloses.WithLabelValues(facts.ClosedBy).Inc()
	}
	for reason, plans := range facts.PartialPlans {
		if plans > 0 && slices.Contains(realtimeperiod.PeriodPartialReasons(), reason) {
			r.phaseTwo.realtimePartialPeriods.WithLabelValues(reason).Inc()
		}
	}
	if facts.LatestCreateTimeMs > 0 && !facts.HandedOverAt.IsZero() {
		r.ObserveRealtimeLatency(realtimeperiod.LatencyClose, facts.HandedOverAt.Sub(time.UnixMilli(facts.LatestCreateTimeMs)))
	}
}

// realtimeLatencyBuckets are the realtime latency's buckets: an early event's
// is seconds, a period's a period and L.
var realtimeLatencyBuckets = []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120, 300}

// ObserveRealtimeChannelRead counts an outcome of the Leader's read of the realtime channel records, the read's or a
// record's; one outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeChannelRead(result string) {
	if r == nil || r.phaseTwo.realtimeChannelReads == nil || !slices.Contains(controlplane.RealtimeChannelReadResults(), result) {
		return
	}
	r.phaseTwo.realtimeChannelReads.WithLabelValues(result).Inc()
}

// ObserveRealtimeEarlySlotRead counts how the early judge came by a point's period's Slot
// (worker.EarlyJudgeConfig.ObserveSlotRead); a result outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeEarlySlotRead(result string) {
	if r == nil || r.phaseTwo.realtimeEarlySlotReads == nil || !slices.Contains(observability.RealtimeEarlySlotReadResults(), result) {
		return
	}
	r.phaseTwo.realtimeEarlySlotReads.WithLabelValues(result).Inc()
}

// ObserveRealtimeLatency counts a realtime latency on path
// (realtimeperiod.LatencyPaths): one below zero, the clock before the
// message's timestamp, as 0 and a clock skew. A path outside the closed set
// is not counted.
func (r *Recorder) ObserveRealtimeLatency(path string, latency time.Duration) {
	if r == nil || r.phaseTwo.realtimeLatency == nil || !slices.Contains(realtimeperiod.LatencyPaths(), path) {
		return
	}
	if latency < 0 {
		r.phaseTwo.realtimeLatencyClockSkews.WithLabelValues(path).Inc()
		latency = 0
	}
	r.phaseTwo.realtimeLatency.WithLabelValues(path).Observe(latency.Seconds())
}

// ObserveRealtimeCatchUp counts a realtime catch-up's result (realtimeruntime's Config.ObserveCatchUp); a result outside
// the closed set is not counted.
func (r *Recorder) ObserveRealtimeCatchUp(result string) {
	if r == nil || r.phaseTwo.realtimeCatchUps == nil || !slices.Contains(realtimeruntime.CatchUpResults(), result) {
		return
	}
	r.phaseTwo.realtimeCatchUps.WithLabelValues(result).Inc()
}

// ObserveRealtimeDecodeHolds counts the holds of topics failing to decode a Control Leader's decision began, by the
// reason each was reported with, and sets how many topics it holds (controlplane.RealtimeDecodeHolds); a reason outside
// the closed set is not counted.
func (r *Recorder) ObserveRealtimeDecodeHolds(begun []controlplane.RealtimeDecodeHold, held int) {
	if r == nil || r.phaseTwo.realtimeDecodeFallbacks == nil {
		return
	}
	for _, hold := range begun {
		if slices.Contains(realtimeinput.DecodeFailureReasons(), hold.Reason) {
			r.phaseTwo.realtimeDecodeFallbacks.WithLabelValues(hold.Reason).Inc()
		}
	}
	r.phaseTwo.realtimeDecodeFailingTopics.Set(float64(held))
}

// ObserveRealtimeRefresh counts how refreshing a realtime topic's shared reader went (realtimeruntime's
// Config.ObserveRefresh); a result outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeRefresh(result string) {
	if r == nil || r.phaseTwo.realtimeRefreshes == nil || !slices.Contains(realtimeruntime.RefreshResults(), result) {
		return
	}
	r.phaseTwo.realtimeRefreshes.WithLabelValues(result).Inc()
}

// ObserveRealtimeSaltWiden counts a piece of a group split by salt reading more than its own partitions, by why
// (realtimeruntime's Config.ObserveSaltWiden); a reason outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeSaltWiden(reason string) {
	if r == nil || r.phaseTwo.realtimeSaltWidened == nil || !slices.Contains(realtimeruntime.SaltWidenReasons(), reason) {
		return
	}
	r.phaseTwo.realtimeSaltWidened.WithLabelValues(reason).Inc()
}

// ObserveRealtimeSlotRefused counts a realtime Slot read at once unavailable for its group's holding refused, by the
// refusal's detail (realtimeperiod's SourceConfig.ObserveRefused); a detail outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeSlotRefused(detail string) {
	if r == nil || r.phaseTwo.realtimeSlotsRefused == nil || !slices.Contains(realtimeperiod.RefusalDetails(), detail) {
		return
	}
	r.phaseTwo.realtimeSlotsRefused.WithLabelValues(detail).Inc()
}

// ObserveRealtimeVMRead counts a realtime period read from the aggregation link as it was concluded, by why and what it
// was judged on (realtimeperiod's SourceConfig.ObserveVMRead); a trigger or result outside its closed set is not
// counted.
func (r *Recorder) ObserveRealtimeVMRead(trigger, result string) {
	if r == nil || r.phaseTwo.realtimeVMReads == nil || !slices.Contains(realtimeperiod.VMReadTriggers(), trigger) ||
		!slices.Contains(realtimeperiod.VMReadResults(), result) {
		return
	}
	r.phaseTwo.realtimeVMReads.WithLabelValues(trigger, result).Inc()
}

// ObserveRealtimeVMReadFailure counts a read of the aggregation link for a realtime period that did not answer whole, by
// why (realtimeperiod's SourceConfig.ObserveVMReadFailure); a reason outside its closed set is not counted.
func (r *Recorder) ObserveRealtimeVMReadFailure(reason string) {
	if r == nil || r.phaseTwo.realtimeVMReadFailures == nil || !slices.Contains(realtimeperiod.VMReadFailures(), reason) {
		return
	}
	r.phaseTwo.realtimeVMReadFailures.WithLabelValues(reason).Inc()
}

// ObserveRealtimeIdentityCheck counts a comparison of a realtime group's series by what it came to; a result outside
// the closed set is not counted.
func (r *Recorder) ObserveRealtimeIdentityCheck(result string) {
	if r == nil || r.phaseTwo.realtimeIdentityChecks == nil || !slices.Contains(realtimeperiod.IdentityResults(), result) {
		return
	}
	r.phaseTwo.realtimeIdentityChecks.WithLabelValues(result).Inc()
}

// ObservePieceInherited counts how a piece's Slot that read its sources took
// them up (worker's Ports.ObservePieceInherited); a kind or result outside
// its closed set is not counted.
func (r *Recorder) ObservePieceInherited(kind, result string) {
	if r == nil || r.phaseTwo.realtimePieceInherited == nil || !slices.Contains(observability.PieceInheritedKinds(), kind) ||
		!slices.Contains(observability.PieceInheritedResults(), result) {
		return
	}
	r.phaseTwo.realtimePieceInherited.WithLabelValues(kind, result).Inc()
}

// ObserveCrossPieceJudged counts how piece 0's round of its split went (worker's Ports.ObserveCrossPieceJudged); a
// result outside nodata.CrossPieceJudgeResults is not counted.
func (r *Recorder) ObserveCrossPieceJudged(result string) {
	if r == nil || r.phaseTwo.realtimePieceNoDataCross == nil || !slices.Contains(nodata.CrossPieceJudgeResults(), result) {
		return
	}
	r.phaseTwo.realtimePieceNoDataCross.WithLabelValues(result).Inc()
}

// ObserveSaltSwitchoverRead counts what a read of the tables' salt switchovers came to (saltswitch.ReadResults); a
// result outside them is not counted.
func (r *Recorder) ObserveSaltSwitchoverRead(result string) {
	if r == nil || r.phaseTwo.saltSwitchoverReads == nil || !slices.Contains(saltswitch.ReadResults(), result) {
		return
	}
	r.phaseTwo.saltSwitchoverReads.WithLabelValues(result).Inc()
}

// ObserveSaltSwitchoverRound counts how a due Plan's polled round was decided against the switchovers held
// (saltswitch.RoundResults); a result outside them is not counted.
func (r *Recorder) ObserveSaltSwitchoverRound(result string) {
	if r == nil || r.phaseTwo.saltSwitchoverRounds == nil || !slices.Contains(saltswitch.RoundResults(), result) {
		return
	}
	r.phaseTwo.saltSwitchoverRounds.WithLabelValues(result).Inc()
}

// ObserveSourceStrategyRemoved counts a strategy a publication took out for being absent, by what took it out
// (controlplane.StrategyRemovalCauses); a cause outside them is not counted.
func (r *Recorder) ObserveSourceStrategyRemoved(cause string) {
	if r == nil || r.phaseTwo.sourceStrategiesRemoved == nil || !slices.Contains(controlplane.StrategyRemovalCauses(), cause) {
		return
	}
	r.phaseTwo.sourceStrategiesRemoved.WithLabelValues(cause).Inc()
}

// ObserveSourceDepartedMarkLookups adds a round's lookups of absent strategies' departure marks that came to result
// (controlplane.DepartedMarkLookupResults); a result outside them, or a count below one, is not counted.
func (r *Recorder) ObserveSourceDepartedMarkLookups(result string, count int) {
	if r == nil || r.phaseTwo.sourceDepartedMarkLookups == nil || count < 1 ||
		!slices.Contains(controlplane.DepartedMarkLookupResults(), result) {
		return
	}
	r.phaseTwo.sourceDepartedMarkLookups.WithLabelValues(result).Add(float64(count))
}

// ObserveCrossPieceBehind counts a round of piece 0 that judged a period two or more behind the latest round some piece
// of its split had written (worker's Ports.ObserveCrossPieceBehind).
func (r *Recorder) ObserveCrossPieceBehind() {
	if r == nil || r.phaseTwo.realtimePieceCrossBehind == nil {
		return
	}
	r.phaseTwo.realtimePieceCrossBehind.Inc()
}

// ObserveCrossPieceConfirmation counts how a piece read its split's watermark (worker's
// Ports.ObserveCrossPieceConfirmation); a result outside nodata.CrossPieceConfirmationResults is not counted.
func (r *Recorder) ObserveCrossPieceConfirmation(result string) {
	if r == nil || r.phaseTwo.realtimePieceCrossConfirmations == nil || !slices.Contains(nodata.CrossPieceConfirmationResults(), result) {
		return
	}
	r.phaseTwo.realtimePieceCrossConfirmations.WithLabelValues(result).Inc()
}

// ObservePieceConsumedRead counts a Slot that read which of its group's Plans
// consumed their sources itself (worker's Ports.ObservePieceConsumedRead); a
// reason outside the closed set is not counted.
func (r *Recorder) ObservePieceConsumedRead(reason string) {
	if r == nil || r.phaseTwo.realtimePieceConsumedReads == nil || !slices.Contains(observability.PieceConsumedReadReasons(), reason) {
		return
	}
	r.phaseTwo.realtimePieceConsumedReads.WithLabelValues(reason).Inc()
}

// ObserveRealtimeSeriesPlanRead counts a source round's read of the realtime groups' readings, by how it went
// (controlplane.SeriesPlanReadResults).
func (r *Recorder) ObserveRealtimeSeriesPlanRead(result string) {
	if r == nil || r.phaseTwo.realtimeSeriesPlanReads == nil {
		return
	}
	r.phaseTwo.realtimeSeriesPlanReads.WithLabelValues(result).Inc()
}

// SetRealtimeSaltModes sets, from a Control Leader's successful publication, the realtime Query Groups it splits by
// salt and those it holds by why (realtime_salt_groups, realtime_salt_held_groups); a reason outside the closed set is
// not set.
func (r *Recorder) SetRealtimeSaltModes(salted int, held map[string]int) {
	if r == nil || r.phaseTwo.realtimeSaltGroups == nil {
		return
	}
	r.phaseTwo.realtimeSaltGroups.Set(float64(salted))
	for _, reason := range controlplane.RealtimeSaltHeldReasons() {
		r.phaseTwo.realtimeSaltHeld.WithLabelValues(reason).Set(float64(held[reason]))
	}
}

// ObserveRealtimeSaltEntered counts a realtime Query Group a publication split by salt that the one before did not.
func (r *Recorder) ObserveRealtimeSaltEntered() {
	if r == nil || r.phaseTwo.realtimeSaltEntered == nil {
		return
	}
	r.phaseTwo.realtimeSaltEntered.Inc()
}

// ObserveRealtimeSaltLeft counts a realtime Query Group a publication no longer splits by salt, by why; a reason
// outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeSaltLeft(reason string) {
	if r == nil || r.phaseTwo.realtimeSaltLeft == nil || !slices.Contains(controlplane.RealtimeSaltHeldReasons(), reason) {
		return
	}
	r.phaseTwo.realtimeSaltLeft.WithLabelValues(reason).Inc()
}

// ObserveRealtimeMetricFieldsOmitted counts a host basic topic's metric fields left out of a worker's registration, by
// why; a reason outside ownership.RealtimeMetricFieldsOmittedReasons is not counted.
func (r *Recorder) ObserveRealtimeMetricFieldsOmitted(reason string) {
	if r == nil || r.phaseTwo.realtimeMetricFieldsOmitted == nil || !slices.Contains(ownership.RealtimeMetricFieldsOmittedReasons(), reason) {
		return
	}
	r.phaseTwo.realtimeMetricFieldsOmitted.WithLabelValues(reason).Inc()
}

// ObserveRealtimeSaltAcksWrite counts a write of the Leader's confirmations to metadata, by how it went; a result
// outside the closed set is not counted.
func (r *Recorder) ObserveRealtimeSaltAcksWrite(result string) {
	if r == nil || r.phaseTwo.realtimeSaltAcksWrites == nil || !slices.Contains(controlplane.RealtimeSaltAcksWriteResults(), result) {
		return
	}
	r.phaseTwo.realtimeSaltAcksWrites.WithLabelValues(result).Inc()
}

// ObserveRealtimePieceSplit counts a realtime Query Group a publication split into more pieces, by why
// (controlplane.RealtimePieceSplitReasons).
func (r *Recorder) ObserveRealtimePieceSplit(reason string) {
	if r == nil || r.phaseTwo.realtimePieceSplits == nil {
		return
	}
	r.phaseTwo.realtimePieceSplits.WithLabelValues(reason).Inc()
}

// ObserveRealtimeRouteSwitches counts a publication's REAL_TIME items switched to their in-process read and to their
// polled one (controlplane.RealtimeRouteSwitches).
func (r *Recorder) ObserveRealtimeRouteSwitches(toRealtime, toPolled int) {
	if r == nil || r.phaseTwo.realtimeRouteSwitches == nil {
		return
	}
	if toRealtime > 0 {
		r.phaseTwo.realtimeRouteSwitches.WithLabelValues(controlplane.RealtimeRouteToRealtime).Add(float64(toRealtime))
	}
	if toPolled > 0 {
		r.phaseTwo.realtimeRouteSwitches.WithLabelValues(controlplane.RealtimeRouteToPolled).Add(float64(toPolled))
	}
}

// ObserveRealtimeCoverageGap counts a coverage gap a realtime group carried in (realtimeruntime's Config.ObserveGap).
func (r *Recorder) ObserveRealtimeCoverageGap() {
	if r == nil || r.phaseTwo.realtimeCoverageGaps == nil {
		return
	}
	r.phaseTwo.realtimeCoverageGaps.Inc()
}

// ObserveRealtimePoint counts a realtime point's outcome for a group its topic hands it to (realtimeruntime's
// Config.ObservePoint); an outcome outside the closed set is not counted.
func (r *Recorder) ObserveRealtimePoint(outcome string) {
	if r == nil || r.phaseTwo.realtimePoints == nil || !slices.Contains(realtimeruntime.PointOutcomes(), outcome) {
		return
	}
	r.phaseTwo.realtimePoints.WithLabelValues(outcome).Inc()
}

// ObserveRealtimeEarlyFailure counts a realtime point the early writer
// counted judge_failed or refused_no_lease, by cause; a cell outside
// observability.RealtimeEarlyFailureCells is not counted.
func (r *Recorder) ObserveRealtimeEarlyFailure(result, cause string) {
	if r == nil || r.phaseTwo.realtimeEarlyFailures == nil || !slices.Contains(observability.RealtimeEarlyFailureCells(), [2]string{result, cause}) {
		return
	}
	r.phaseTwo.realtimeEarlyFailures.WithLabelValues(result, cause).Inc()
}

// ObserveRealtimeEarlyPoint counts a realtime point handed to the early
// writer by how it went (realtimeperiod's EarlyWriterConfig.Observe and
// BucketsConfig.ObserveEarly); a result outside the closed set is not
// counted.
func (r *Recorder) ObserveRealtimeEarlyPoint(result string) {
	if r == nil || r.phaseTwo.realtimeEarlyPoints == nil || !slices.Contains(observability.RealtimeEarlyPointResults(), result) {
		return
	}
	r.phaseTwo.realtimeEarlyPoints.WithLabelValues(result).Inc()
}

// ObserveRealtimeEarlyBatch counts one batch of points the early writer took
// together (realtimeperiod's EarlyWriterConfig.ObserveBatch).
func (r *Recorder) ObserveRealtimeEarlyBatch() {
	if r == nil || r.phaseTwo.realtimeEarlyBatches == nil {
		return
	}
	r.phaseTwo.realtimeEarlyBatches.Inc()
}

// ObserveRealtimeEarlyMismatches counts the records an event was written
// early for that closed with another, by why (worker's
// Ports.ObserveRealtimeEarlyMismatches); a reason outside the closed set is
// not counted.
func (r *Recorder) ObserveRealtimeEarlyMismatches(reason string, records uint64) {
	if r == nil || r.phaseTwo.realtimeEarlyMismatches == nil || records == 0 ||
		!slices.Contains(observability.RealtimeEarlyMismatchReasons(), reason) {
		return
	}
	r.phaseTwo.realtimeEarlyMismatches.WithLabelValues(reason).Add(float64(records))
}

// ObserveRealtimePartialUnavailableLevels counts the Levels of a provable
// PARTIAL round written as a hole (evaluation's
// WithRealtimePartialUnavailableLevels).
func (r *Recorder) ObserveRealtimePartialUnavailableLevels(levels uint32) {
	if r == nil || r.phaseTwo.realtimePartialUnavailable == nil || levels == 0 {
		return
	}
	r.phaseTwo.realtimePartialUnavailable.Add(float64(levels))
}

// ObserveMultiDetectRecoveryHeld counts the recovery windows undecided rounds
// held in one Level's walk, by position (evaluation's
// WithMultiDetectRecoveryHeld).
func (r *Recorder) ObserveMultiDetectRecoveryHeld(end, inside uint32) {
	if r == nil || r.phaseTwo.multiDetectRecoveryHeld == nil {
		return
	}
	if end > 0 {
		r.phaseTwo.multiDetectRecoveryHeld.WithLabelValues(string(observability.MultiDetectHeldWindowEnd)).Add(float64(end))
	}
	if inside > 0 {
		r.phaseTwo.multiDetectRecoveryHeld.WithLabelValues(string(observability.MultiDetectHeldWindowInside)).Add(float64(inside))
	}
}

// ObserveMultiDetectUndecided counts one undecided round of an item detected
// over several inputs, by why (evaluation's WithMultiDetectUndecided).
func (r *Recorder) ObserveMultiDetectUndecided(reason observability.MultiDetectUndecidedReason) {
	if r == nil || r.phaseTwo.multiDetectUndecided == nil || !slices.Contains(observability.MultiDetectUndecidedReasons, reason) {
		return
	}
	r.phaseTwo.multiDetectUndecided.WithLabelValues(string(reason)).Inc()
}

// ObserveDetectionSnapshot counts one detection snapshot an event was to
// carry by its result, and each named output of one it carries by its
// state; a result outside contract.DetectionSnapshotResults is not counted.
func (r *Recorder) ObserveDetectionSnapshot(states []string, result string) {
	if r == nil || r.phaseTwo.detectionSnapshots == nil {
		return
	}
	known := false
	for _, candidate := range DetectionSnapshotResults {
		known = known || candidate == result
	}
	if !known {
		return
	}
	r.phaseTwo.detectionSnapshots.WithLabelValues(result).Inc()
	if result == contract.DetectionSnapshotDropped {
		return
	}
	for _, state := range states {
		label := "_other"
		for _, known := range DetectionSnapshotStates {
			if state == known {
				label = state
				break
			}
		}
		r.phaseTwo.detectionSnapshotStates.WithLabelValues(label).Inc()
	}
}

func (r *Recorder) AddStrategiesReturnedAfterRemoval(n int) {
	if r == nil || r.phaseTwo.strategiesReturnedAfterRemoval == nil || n <= 0 {
		return
	}
	r.phaseTwo.strategiesReturnedAfterRemoval.Add(float64(n))
}

// ObserveLeaderForward records one hop a replica handed to the Control
// Leader, by route and result from the closed lists; a value outside them
// is dropped rather than creating a series.
// APMCarriedTables and APMCarriedOutcomes are the closed label values of
// apm_app_carried_responses_total.
var (
	APMCarriedTables   = []string{"metric", "trace"}
	APMCarriedOutcomes = []string{"unique", "not_unique"}
)

// sourceLivenessBuckets are source_liveness_check_seconds' buckets, up to the
// probe's own bound.
var sourceLivenessBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20}

// SourceLivenessChecked counts one verdict a no-data end was decided on
// (sourceliveness.Observer). A kind, result or reason outside the closed
// sets is dropped rather than creating a series.
func (r *Recorder) SourceLivenessChecked(kind sourceliveness.Kind, verdict sourceliveness.Verdict) {
	if r == nil || r.phaseTwo.sourceLivenessChecks == nil || !slices.Contains(sourceliveness.Kinds, kind) ||
		!slices.Contains(sourceliveness.ReasonsOf(verdict.Result), verdict.Reason) || !slices.Contains(sourceliveness.Results, verdict.Result) {
		return
	}
	r.phaseTwo.sourceLivenessChecks.WithLabelValues(string(kind), string(verdict.Result), string(verdict.Reason)).Inc()
}

// SourceLivenessProbed records how long one probe took (sourceliveness
// .Observer).
func (r *Recorder) SourceLivenessProbed(kind sourceliveness.Kind, elapsed time.Duration) {
	if r == nil || r.phaseTwo.sourceLivenessSeconds == nil || !slices.Contains(sourceliveness.Kinds, kind) {
		return
	}
	r.phaseTwo.sourceLivenessSeconds.WithLabelValues(string(kind)).Observe(elapsed.Seconds())
}

// SourceLivenessDeferred counts a probe not started at the in-flight cap
// (sourceliveness.Observer).
func (r *Recorder) SourceLivenessDeferred(sourceliveness.Kind) {
	if r == nil || r.phaseTwo.sourceLivenessDeferred == nil {
		return
	}
	r.phaseTwo.sourceLivenessDeferred.Inc()
}

// SourceLivenessEvicted counts an answer dropped at the cache's bound
// (sourceliveness.Observer).
func (r *Recorder) SourceLivenessEvicted() {
	if r == nil || r.phaseTwo.sourceLivenessEvicted == nil {
		return
	}
	r.phaseTwo.sourceLivenessEvicted.Inc()
}

// SourceLivenessHeldEvicted counts a held Level let go at the account's
// bound (sourceliveness.Observer).
func (r *Recorder) SourceLivenessHeldEvicted() {
	if r == nil || r.phaseTwo.sourceLivenessHeldEvicted == nil {
		return
	}
	r.phaseTwo.sourceLivenessHeldEvicted.Inc()
}

var _ sourceliveness.Observer = (*Recorder)(nil)

// ObserveAPMCarriedResponse records one response read with the APM
// application carried: its table kind, whether an identity repeated, and
// the bytes held before its series were handed on.
func (r *Recorder) ObserveAPMCarriedResponse(table string, notUnique bool, bytes uint64) {
	if r == nil || r.phaseTwo.apmCarried == nil || !slices.Contains(APMCarriedTables, table) {
		return
	}
	outcome := "unique"
	if notUnique {
		outcome = "not_unique"
	}
	r.phaseTwo.apmCarried.WithLabelValues(table, outcome).Inc()
	r.phaseTwo.apmCarriedBytes.WithLabelValues(table).Observe(float64(bytes))
}

func (r *Recorder) ObserveLeaderForward(route, result string, duration time.Duration) {
	if r == nil || r.phaseTwo.leaderForward == nil || !slices.Contains(LeaderForwardRoutes, route) || !slices.Contains(LeaderForwardResults, result) {
		return
	}
	r.phaseTwo.leaderForward.WithLabelValues(route, result).Observe(duration.Seconds())
}

// observeWindowPipeline adds a completed Slot's window pipeline parts:
// ApplyWait and Land of its own partition, ApplyOverlap beside it. A Slot
// applied whole has all three zero (execution.SlotTiming) and adds nothing.
func (m phaseTwoMetrics) observeWindowPipeline(timing *observability.SlotTimingFacts) {
	m.slotApplyWaitSeconds.Add(float64(timing.ApplyWait) / 1000)
	m.slotLandSeconds.Add(float64(timing.Land) / 1000)
	m.slotApplyOverlapSeconds.Add(float64(timing.ApplyOverlap) / 1000)
}

// observeSlicing counts a completed Slot's slices, its verdicts on the Plans
// that could be first-seen, and how its reads ahead ended.
func (m phaseTwoMetrics) observeSlicing(usage *observability.SlotBudgetUsageFacts) {
	if usage.InputSlices > 1 || usage.InputSlicesDiscarded > 0 {
		m.slicedSlots.Inc()
		m.inputSlices.WithLabelValues("landed").Add(float64(usage.InputSlices))
		m.inputSlices.WithLabelValues("discarded").Add(float64(usage.InputSlicesDiscarded))
		m.inputSlices.WithLabelValues("short").Add(float64(usage.InputSlicesShort))
	}
	for verdict, count := range [...]uint64{usage.FirstSeenJudged, usage.FirstSeenRanBefore, usage.FirstSeenSlicedRead} {
		m.firstSeenCandidates.WithLabelValues(observability.FirstSeenVerdicts[verdict]).Add(float64(count))
	}
	for index, count := range usage.InputSliceReadsInFlight {
		for range count {
			m.sliceReadsInFlight.Observe(float64(index + 1))
		}
	}
	for outcome, count := range [...]uint64{usage.InputSlicesReadAhead, usage.InputSlicesReadAheadOtherLeaf,
		usage.InputSlicesReadAheadYielded, usage.InputSlicesReadAheadFailed, usage.InputSlicesReadAheadContextEnded} {
		m.sliceReadAhead.WithLabelValues(observability.SliceReadAheadOutcomes[outcome]).Add(float64(count))
	}
	for index, count := range usage.SeriesNotEvaluated {
		m.seriesNotEvaluated.WithLabelValues(observability.SeriesNotEvaluatedFamilies[index], "delivered_not_taken_up").Add(float64(count))
	}
	for phase, count := range [...]uint64{usage.ReadAheadYieldsNormalInput, usage.ReadAheadYieldsNormalOutput, usage.ReadAheadYieldsNormalGap, usage.ReadAheadYieldsNormalNoData, usage.ReadAheadYieldsSlotOutput, usage.ReadAheadYieldsFrames, usage.ReadAheadYieldsWindowBound, usage.ReadAheadYieldsQueryFree, usage.ReadAheadYieldsOther} {
		m.sliceReadAheadYields.WithLabelValues(observability.SliceReadAheadYieldPhases[phase]).Add(float64(count))
	}
	for reason, count := range [...]uint64{usage.WindowZeroBoundCutsInput, usage.WindowZeroBoundCutsGap,
		usage.WindowZeroBoundCutsOutput, usage.WindowZeroBoundCutsState} {
		m.windowZeroBoundCuts.WithLabelValues(observability.WindowZeroBoundReasons[reason]).Add(float64(count))
	}
	for reason, clamped := range [...]uint64{usage.WindowOutsideClamped, usage.SliceOthersClamped} {
		if clamped > 0 {
			m.windowAccountingClamped.WithLabelValues(observability.WindowAccountingClamps[reason]).Inc()
		}
	}
	m.inputSliceTimeouts.WithLabelValues(observability.InputSliceTimeoutSplitSucceeded, observability.InputSliceTimeoutCauseProvider).Add(float64(usage.InputSliceTimeouts))
	if usage.InputSliceTimeoutDeepening > 0 {
		m.inputSliceTimeoutDeepening.Observe(float64(usage.InputSliceTimeoutDeepening))
	}
	// Under where its consumers came from, once a Slot, a source outside the
	// closed set not counted: a label value is only ever one of the set.
	if from := usage.InputSliceConsumersFrom; slices.Contains(observability.InputSliceConsumersFromSources[:], from) {
		m.inputSliceConsumers.WithLabelValues(from).Inc()
	}
	for outcome, count := range [...]uint64{usage.InputSliceShapeStarted, usage.InputSliceShapeKept, usage.InputSliceShapeMerged, usage.InputSliceShapeVoidedRevision, usage.InputSliceShapeVoidedDimensions, usage.InputSliceShapeVoidedMaxLeaves, usage.InputSliceShapeRefusedNotALeaf, usage.InputSliceShapeRefusedNotAPartition, usage.InputSliceShapeRefusedMaxLeaves, usage.InputSliceShapeEvictedIdle, usage.InputSliceShapeRefusedCondition, usage.InputSliceShapeRefusedSingleValue, usage.InputSliceShapeRefusedSplitError, usage.InputSliceShapeMergeRefused, usage.InputSliceStartDiscarded, usage.InputSliceShapeSizedKept,
		usage.InputSliceShapeSplitTime, usage.InputSliceShapeSplitHeldUniform, usage.InputSliceShapeSplitUnhelpful,
		usage.InputSliceShapeSplitHeldMark, usage.InputSliceShapeFolded, usage.InputSliceShapeLeafCapReached,
		usage.InputSliceShapeSwitchedToSuffix, usage.InputSliceShapeKeptAfterRefusal, usage.InputSliceShapeRoomMadeForSize,
		usage.InputSliceShapeDeferredForSize, usage.InputSliceShapePresplitForSize} {
		m.inputSliceShapes.WithLabelValues(observability.InputSliceShapeOutcomes[outcome]).Add(float64(count))
	}
	for outcome, count := range [...]uint64{usage.NoDataStagesAheadCarried, usage.NoDataStagesAheadDiffers,
		usage.NoDataStagesAheadDiscarded, usage.NoDataStagesAheadStopped} {
		m.noDataStagesAhead.WithLabelValues(observability.NoDataStageAheadOutcomes[outcome]).Add(float64(count))
	}
	for reason, count := range [...]uint64{usage.NoDataStageAheadDiffersKeptOtherwise,
		usage.NoDataStageAheadDiffersCountMismatch, usage.NoDataStageAheadDiffersPresentAsOf} {
		m.noDataStageAheadDiffers.WithLabelValues(nodata.StagedDiffersReasons[reason]).Add(float64(count))
	}
	m.noDataGroupsStagedAhead.Add(float64(usage.NoDataGroupsStagedAhead))
}

// RecordReadAheadWait counts one wait of a read ahead for room as it ends, by
// how it ended and its band, and adds its time; a word outside the closed
// lists is dropped.
func (r *Recorder) RecordReadAheadWait(outcome, duration string, waited time.Duration) {
	if r == nil || !knownLabel(observability.SliceReadAheadWaitOutcomes[:], outcome) ||
		!knownLabel(observability.SliceReadAheadWaitDurations[:], duration) {
		return
	}
	r.phaseTwo.sliceReadAheadWaits.WithLabelValues(outcome, duration).Inc()
	r.phaseTwo.sliceReadAheadWaitSeconds.Add(max(waited, 0).Seconds())
}

// RecordReadAheadWaiting adds Slot time with at least one read ahead waiting.
func (r *Recorder) RecordReadAheadWaiting(waited time.Duration) {
	if r == nil {
		return
	}
	r.phaseTwo.sliceReadAheadWaitingSeconds.Add(max(waited, 0).Seconds())
}
