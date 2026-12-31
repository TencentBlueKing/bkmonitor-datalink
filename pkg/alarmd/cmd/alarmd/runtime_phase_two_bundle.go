// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
	"google.golang.org/grpc"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/cmdbcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/evaluation"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/legacyoutput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdoutput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/memoryline"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/newopens"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/segment"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategycache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/tracing"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/viewstream"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/viewstream/pb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

type productionStrategySourceFactory func(
	redis.Cmdable,
	string,
) (controlplane.StrategySource, error)

type productionPhaseTwoEventSink interface {
	execution.EventSink
	ConfigureLegacyOutput(enginekafka.LegacyEventConverter, string, int) error
	ConfigureStandardOutput(enginekafka.StandardEventConverter) error
	// ProtocolNegotiation is what the sink and its brokers agreed to speak
	// when it opened, or nil for a sink that asked nobody. Required rather
	// than optional so a sink that forgets it is a compile error, not a
	// dependency entry that quietly reads "not asked yet" forever.
	ProtocolNegotiation() *enginekafka.ProtocolNegotiation
	Shutdown(context.Context) error
	Close() error
}

type phaseTwoProductionExternalDependencies struct {
	// RoleRuntime is the process's role runtime, opened and started by
	// startup. Left nil, the opener builds and starts one the same way and the
	// bundle closes it, so no caller runs the bundle without the wiring
	// production has.
	RoleRuntime *phaseTwoRoleRuntime
	// Now is the clock the bundle schedules and freezes by. It is not the
	// clock every deadline is measured by: access/uq Client.Execute and
	// worker/completion_deadline.go turn a Slot's deadline, derived from this
	// clock, into context.WithDeadline, and Go measures that against the real
	// clock. In production the two agree. A test that injects a clock must
	// only ever set it ahead of the real clock: a Slot whose deadline lies in
	// the real past has its query context expire on entry, and the failure
	// reads as a query timeout rather than as the clock skew it is.
	Now        func() time.Time
	HTTPClient *http.Client
	// QueryClock is the clock the query client times each query on, nil for
	// the real clock as in production. A test whose backend answers on the
	// test's clock sets it to that clock, so a query's elapsed time is the
	// latency the backend was given.
	QueryClock func() time.Time
	// StreamClock is the clock the view stream judges silence by, both ends,
	// nil for the real clock whatever Now is. Silence read off a clock that
	// jumps a minute a Slot is a jump: a Worker's check landing between the
	// jump and the Leader's next heartbeat drops its session, and a real stall
	// between two jumps reads as none. A test that wants silence on its own
	// clock sets it.
	StreamClock func() time.Time
	// PrepareEvents validates the output coordinates and returns the opener
	// that connects; validation errors refuse startup, the opener's errors
	// are retried while the replica reports itself not ready.
	PrepareEvents      func(enginekafka.DecisionSinkConfig) (outputSinkOpener, error)
	AdditionalObserver observability.Observer
	// Placement narrows which workers the Control Leader may place a Query
	// Group on, on top of the compatibility every worker is judged by: the
	// placement, the incumbent it keeps, and both rebalances' destinations
	// all ask it (scheduler.Router's eligibility), so a placement it pins is
	// not undone. nil is production's - rendezvous over every compatible
	// worker. It is set only by a test that has to put two Query Groups on
	// two named workers; nothing in configuration reaches it.
	Placement scheduler.WorkerEligibility
	// OpenRealtimeReader and OpenRealtimeCatchUp open a realtime topic's
	// reader and a group's catch-up in place of the Kafka clients the
	// configured clusters are reached by; nil is production's. Set only by a
	// test that feeds a realtime Query Group's messages itself; nothing in
	// configuration reaches them.
	OpenRealtimeReader  realtimeruntime.OpenReader
	OpenRealtimeCatchUp realtimeruntime.OpenCatchUp
	// StartupWaitInitial overrides the first retry delay of a startup
	// dependency that does not answer; zero is the production delay.
	StartupWaitInitial time.Duration
	// ProbationRounds and EdgeProbeSpan override the lookback's
	// (lookback.Options) when positive; zero is production's. Each round of
	// a probation or a probe is a Slot, so a test that takes a group down
	// through its probes runs them shorter.
	ProbationRounds int
	EdgeProbeSpan   time.Duration
}

func (external phaseTwoProductionExternalDependencies) startupWaiter(
	recorder *metric.Recorder, logger *observability.Logger, health *phaseTwoApplicationHealth,
) startupWaiter {
	waiter := newStartupWaiter(recorder, logger, health)
	if external.StartupWaitInitial > 0 {
		waiter.initial, waiter.ceiling = external.StartupWaitInitial, 4*external.StartupWaitInitial
	}
	return waiter
}

func defaultPhaseTwoProductionExternalDependencies() phaseTwoProductionExternalDependencies {
	return phaseTwoProductionExternalDependencies{
		Now: time.Now, HTTPClient: newPhaseTwoUQHTTPClient(),
		PrepareEvents: func(coordinates enginekafka.DecisionSinkConfig) (outputSinkOpener, error) {
			opener, err := enginekafka.PrepareTriggerEventSink(coordinates)
			if err != nil {
				return nil, err
			}
			return outputSinkOpenerFunc(func() (productionPhaseTwoEventSink, error) { return opener.Open() }), nil
		},
	}
}

// phaseTwoUQDialer bounds connection establishment to the query provider and
// keeps established connections alive between Slot queries.
func phaseTwoUQDialer() *net.Dialer {
	return &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
}

// newPhaseTwoUQHTTPClient returns the client used for query provider
// requests. The zero-value http.Client kept only two idle connections per
// host, so with P concurrent Slot queries most connections were torn down and
// re-established after every request. The idle pool covers every query this
// process can have in flight - the permits never exceed the container's
// execution ceiling (config.DeriveScheduler) - and the lookback's one more,
// so a connection a query returns is kept for the next rather than redialed.
// It was written as 64 per host for the permit tiers of its day, and a budget
// derived above that would have redialed on every request past it with
// nothing reporting why. Requests are bounded by the per-attempt context
// deadline, so no client-level or response-header timeout is set.
func newPhaseTwoUQHTTPClient() *http.Client {
	dialer := phaseTwoUQDialer()
	idle := phaseTwoUQIdleConnections(config.DetectCapacityInputs())
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          idle,
		MaxIdleConnsPerHost:   idle,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 0,
	}}
}

// phaseTwoUQIdleConnections is the idle connections kept to the query
// service: one per query the container can have in flight, and one for the
// lookback.
func phaseTwoUQIdleConnections(inputs config.CapacityInputs) int {
	return config.DeriveScheduler(inputs).ActiveExecutionCeiling + 1
}

func openProductionPhaseTwoBundle(
	ctx context.Context,
	cfg config.Config,
	recorder *metric.Recorder,
	logger *observability.Logger,
	health *phaseTwoApplicationHealth,
) (*phaseTwoWorkerBundle, error) {
	return openProductionPhaseTwoBundleWithDependencies(
		ctx, cfg, recorder, logger, health,
		func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
			return controlplane.NewLegacyRedisStrategySource(client, prefix)
		},
		defaultPhaseTwoProductionExternalDependencies(),
	)
}

// The worker takes back what the lookback captured of a slice it read ahead
// and let go through its query port's DiscardSliceRead; the port is the
// access Source, which has to keep that method.
var _ interface {
	DiscardSliceRead(execution.FrozenExecutionContractRef, execution.InputSlice)
} = (*access.Source)(nil)

// streamClock is the view stream's clock: StreamClock, or the real clock
// without one.
func (external phaseTwoProductionExternalDependencies) streamClock() func() time.Time {
	if external.StreamClock != nil {
		return external.StreamClock
	}
	return time.Now
}

func openProductionPhaseTwoBundleWithDependencies(
	ctx context.Context,
	cfg config.Config,
	recorder *metric.Recorder,
	logger *observability.Logger,
	health *phaseTwoApplicationHealth,
	newStrategySource productionStrategySourceFactory,
	external phaseTwoProductionExternalDependencies,
) (*phaseTwoWorkerBundle, error) {
	if external.RoleRuntime != nil || ctx == nil || recorder == nil || health == nil {
		return openProductionPhaseTwoBundleAssembly(ctx, cfg, recorder, logger, health, newStrategySource, external)
	}
	// Startup opens the role runtime, starts it, then opens the bundle with
	// it (runPhaseTwoApplication); a caller that passes none gets the same.
	runtime, err := openPhaseTwoRoleRuntime(cfg, recorder, nil, logger)
	if err != nil {
		return nil, err
	}
	if external.Now != nil {
		runtime.now = external.Now
	}
	runtime.Start(ctx, health)
	external.RoleRuntime = runtime
	bundle, err := openProductionPhaseTwoBundleAssembly(ctx, cfg, recorder, logger, health, newStrategySource, external)
	if err != nil || bundle == nil {
		return bundle, errors.Join(err, runtime.Close())
	}
	closeResources := bundle.dependencies.CloseResources
	bundle.dependencies.CloseResources = func(shutdownCtx context.Context) error {
		var err error
		if closeResources != nil {
			err = closeResources(shutdownCtx)
		}
		return errors.Join(err, shutdownStep("close role runtime", runtime.Close()))
	}
	return bundle, nil
}

func openProductionPhaseTwoBundleAssembly(
	ctx context.Context,
	cfg config.Config,
	recorder *metric.Recorder,
	logger *observability.Logger,
	health *phaseTwoApplicationHealth,
	newStrategySource productionStrategySourceFactory,
	external phaseTwoProductionExternalDependencies,
) (_ *phaseTwoWorkerBundle, resultErr error) {
	if ctx == nil || recorder == nil || logger == nil || health == nil || newStrategySource == nil ||
		external.Now == nil || external.HTTPClient == nil || external.PrepareEvents == nil {
		return nil, errors.New("phase-two production Bundle dependencies are incomplete")
	}
	wait := external.startupWaiter(recorder, logger, health)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.HasRole(roles.Worker) {
		return openProductionControlRoleBundle(ctx, cfg, recorder, logger, health, newStrategySource, external)
	}
	if !phaseTwoProductionBudgetsFitPlatform(cfg) {
		return nil, errors.New("phase-two production budgets overflow provider limits")
	}
	warnLinkdUnconfigured(cfg, logger)
	logNoDataGroupBound(logger, cfg)
	// Phase two limits repeated diagnostics per (reason, Query Group) bucket
	// and reports suppressed counts; the phase-one per-reason budget hid every
	// other Query Group's coordinates once one object became noisy.
	baseObserver, err := newPhaseTwoRuntimeObserver(recorder, logger)
	if err != nil {
		return nil, err
	}
	traces, err := tracing.New(tracing.Config{Endpoint: cfg.PhaseTwo.Tracing.OTLPEndpoint, Token: cfg.PhaseTwo.Tracing.Token,
		SampleRatio: cfg.TraceSampleRatio(), MaxTracesPerSecond: cfg.TraceMaxTracesPerSecond(),
		ServiceVersion: recorder.Build().Version, InstanceID: cfg.PhaseTwo.Worker.ID,
		ExportFailed: func(err error) {
			observeRuntime(context.Background(), baseObserver, observability.Observation{Component: observability.ComponentRuntime,
				Stage: observability.StageTraceExport, Result: observability.ResultFailed, ReasonCode: observability.ReasonTraceExportFailed, Err: err})
		}}, recorder)
	if err != nil {
		return nil, err
	}
	// Whether this process exports, said in one read: a gauge and the fleet
	// facts, so an export that is off is not read as one with nothing to
	// sample.
	tracingFacts := fleetTracingFacts(cfg, traces != nil)
	recorder.SetTraceExportState(tracingFacts.State)
	defer func() {
		if resultErr != nil {
			_ = shutdownTraces(context.Background(), traces)
		}
	}()
	// The tracker reads the stream the replica already emits, so building the
	// anomaly list costs no reads of its own. It forwards every observation
	// untouched: diagnostics must not change what the pipeline reports.
	fleetTracker := fleet.NewTracker(baseObserver, cfg.PhaseTwo.Worker.ID, external.Now)
	recorder.SetFleetTrackerSource(fleetTracker.Dropped)
	recorder.SetSlotDivertingSource(fleetTracker.SlotsDiverting)
	recorder.SetOutputUnwrittenSource(fleetTracker.OutputUnwritten, external.Now)
	// How long a Query Group may wait for this Worker's view to carry it
	// before the wait is listed: the old Leader's lease running out, a
	// candidate taking the lead (and publishing) on a refresh tick, the
	// refused round asked again within a renewal interval once the view is
	// here, and a moved Query Group opened on the next reconcile. Derived,
	// not configured.
	fleetTracker.SetAwaitingViewBound(cfg.PhaseTwo.Ownership.ControlLeaderTTL.Duration() +
		cfg.PhaseTwo.Control.RefreshInterval.Duration() + cfg.PhaseTwo.Ownership.LeaseRenewInterval.Duration() +
		cfg.PhaseTwo.Control.ReconcileInterval.Duration())
	// A span of Slots given up is attributed to a store outage seen up to one
	// replay window before it: how long after its round a Slot is given up.
	fleetTracker.SetSkipDependencyWindow(cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration())
	listenStoreCalls(recorder, fleetTracker)
	recorder.SetRoundMemorySource(fleetTracker.RoundMemory)
	var observer observability.Observer = fleetTracker
	targetFlow, err := observability.NewTargetFlow(logger)
	if err != nil {
		return nil, err
	}
	// Counted here rather than read back from the metric: the page answers from
	// the replica's snapshot, so "no budget refused anything" must be sayable
	// without collection having run.
	rejectionTally := fleet.NewRejectionTally()
	// Counted in the replica's own snapshot rather than read back from a
	// metric, for the same reason the rejections are: the page answers from the
	// snapshot and has to be right one minute after a restart.
	seriesPullTally := fleet.NewSeriesPullTally()
	// Observation memory takes no share of its own: it grows while the live
	// heap, what the detection budgets may still take and what it was
	// granted since the last collection stay within the soft limit. The
	// detection budgets are reserved on the line as they are built below.
	observationMemory := memoryline.New()
	if err := recorder.BindObservationMemory(observationMemory.Read); err != nil {
		return nil, err
	}
	// The rounds the tracker keeps past the fixed last few grow by how far
	// each object's windows reach back, and take their room under the line.
	fleetTracker.SetRoundAdmission(observationAdmit(observationMemory, memoryline.ConsumerFleetRounds))
	costSummary := observability.NewCostSummary(observationCostOptions(fmt.Sprintf("%s:%d", cfg.PhaseTwo.Worker.ID, external.Now().UnixNano()),
		external.Now, observationAdmit(observationMemory, memoryline.ConsumerCostSummary)))
	// The census beside the summary, not instead of it: the summary is the
	// bounded diagnostic; the census is every owned Query Group's peak for
	// the heartbeat, which has to be a census.
	retainedPeaks := observability.NewRetainedPeakCensus(5*time.Minute, external.Now)
	// A Query Group's last Slot peak is held for two of its own periods and
	// the replay age, so an hourly or daily one stays a reading between Slots.
	retainedPeaks.SetReplayAge(cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration())
	// Whose burst of writes to warming series an hour's busiest minute was:
	// one line an hour, through the observer it is a member of.
	warmingPeak := observability.NewWarmingPeak(external.Now)
	// What each round decided, for the lookback to write beside a round it
	// later finds read early; the lookback is built below and set then.
	decisions := &lookbackDecisionTap{}
	// Each member named, so that a panic in one is counted under it while the
	// others still receive the observation.
	observer = observability.Multi(observability.Named(observability.ObserverTracker, observer),
		observability.Named(observability.ObserverAdditional, external.AdditionalObserver),
		observability.Named(observability.ObserverTargetFlow, targetFlow),
		observability.Named(observability.ObserverRejectionTally, rejectionTally),
		observability.Named(observability.ObserverCostSummary, costSummary),
		observability.Named(observability.ObserverRetainedPeaks, retainedPeaks),
		observability.Named(observability.ObserverWarmingPeak, warmingPeak),
		observability.Named(observability.ObserverLookbackDecisions, decisions))
	observer = phaseTwoRuntimeObserver(observer)
	warmingPeak.SetEmit(observer)

	sourceConnection := cfg.StrategySourceRedis()
	runtimeConnection := cfg.RuntimeStoreRedis()
	cmdbConnection := cfg.CMDBCacheRedis()
	controlClient, err := wait.openRedis(ctx, "redis_source", sourceConnection, recorder.RedisHook("source"))
	if err != nil {
		return nil, err
	}
	controlClosed := false
	defer func() {
		if resultErr != nil && !controlClosed {
			resultErr = errors.Join(resultErr, controlClient.Close())
		}
	}()
	runtimeClient := controlClient
	runtimeClientIsSource := reflect.DeepEqual(runtimeConnection, sourceConnection)
	// The flow reads the runtime store's round trips under the hook label of
	// the client that serves it: the source's when the two share it.
	if runtimeClientIsSource {
		recorder.SetRuntimeRedisClient("source")
	} else {
		recorder.SetRuntimeRedisClient("runtime")
	}
	sharing := endpointSharing{runtimeIsSource: runtimeClientIsSource, compatOutputPresent: true}
	if !runtimeClientIsSource {
		runtimeClient, err = wait.openRedis(ctx, "redis_runtime", runtimeConnection, recorder.RedisHook("runtime"))
		if err != nil {
			return nil, err
		}
		defer func() {
			if resultErr != nil {
				resultErr = errors.Join(resultErr, runtimeClient.Close())
			}
		}()
	}
	// The platform's host cache is a third location, and whether it is a third
	// connection is the deployment's answer, not an assumption: the platform
	// routes its cache backend per module, so this may be the instance the
	// strategy cache is on, the one alarmd's own state is on, or neither.
	cmdbClient := controlClient
	cmdbClientOwned := false
	switch {
	case reflect.DeepEqual(cmdbConnection, sourceConnection):
		sharing.cmdbSharedWith = fleet.EndpointStrategyCache
	case reflect.DeepEqual(cmdbConnection, runtimeConnection):
		cmdbClient = runtimeClient
		sharing.cmdbSharedWith = fleet.EndpointStateRedis
	default:
		cmdbClient, err = wait.openRedis(ctx, "redis_cmdb", cmdbConnection, recorder.RedisHook("cmdb"))
		if err != nil {
			return nil, err
		}
		cmdbClientOwned = true
		defer func() {
			if resultErr != nil {
				resultErr = errors.Join(resultErr, cmdbClient.Close())
			}
		}()
	}
	// The platform's dynamic configuration is a fourth location, rendered or
	// absent: absent means the deployment has no distribution to read and the
	// settings copy says so, rather than reading some other instance as
	// "nothing published".
	var dynamicConfigClient redis.UniversalClient
	dynamicConfigClientOwned := false
	dynamicConfigConnection, dynamicConfigConfigured := cfg.DynamicConfigRedis()
	if dynamicConfigConfigured {
		sharing.dynamicConfigured = true
		switch {
		case reflect.DeepEqual(dynamicConfigConnection, sourceConnection):
			dynamicConfigClient = controlClient
			sharing.dynamicSharedWith = fleet.EndpointStrategyCache
		case reflect.DeepEqual(dynamicConfigConnection, runtimeConnection):
			dynamicConfigClient = runtimeClient
			sharing.dynamicSharedWith = fleet.EndpointStateRedis
		case reflect.DeepEqual(dynamicConfigConnection, cmdbConnection):
			dynamicConfigClient = cmdbClient
			sharing.dynamicSharedWith = fleet.EndpointCMDBCache
		default:
			opened, err := wait.openRedis(ctx, "redis_dynamic_config", dynamicConfigConnection, recorder.RedisHook("dynamic_config"))
			if err != nil {
				return nil, err
			}
			dynamicConfigClient = opened
			dynamicConfigClientOwned = true
			defer func() {
				if resultErr != nil {
					resultErr = errors.Join(resultErr, opened.Close())
				}
			}()
		}
	}
	var targetGroupClient redis.UniversalClient
	targetGroupClientOwned := false
	targetGroupConnection, targetGroupConfigured := cfg.TargetGroupRedis()
	if targetGroupConfigured {
		switch {
		case reflect.DeepEqual(targetGroupConnection, cmdbConnection):
			targetGroupClient = cmdbClient
			sharing.targetGroupSharedWith = fleet.EndpointCMDBCache
		case reflect.DeepEqual(targetGroupConnection, sourceConnection):
			targetGroupClient = controlClient
			sharing.targetGroupSharedWith = fleet.EndpointStrategyCache
		case reflect.DeepEqual(targetGroupConnection, runtimeConnection):
			targetGroupClient = runtimeClient
			sharing.targetGroupSharedWith = fleet.EndpointStateRedis
		case dynamicConfigConfigured && reflect.DeepEqual(targetGroupConnection, dynamicConfigConnection):
			targetGroupClient = dynamicConfigClient
			sharing.targetGroupSharedWith = fleet.EndpointDynamicConfig
		default:
			targetGroupClient, err = wait.openRedis(ctx, "redis_target_group", targetGroupConnection, recorder.RedisHook("target_group"))
			if err != nil {
				return nil, err
			}
			targetGroupClientOwned = true
			defer func() {
				if resultErr != nil {
					resultErr = errors.Join(resultErr, targetGroupClient.Close())
				}
			}()
		}
	}
	// Report each pool by its role. Where two roles resolve to one connection
	// there is a single client, and reporting it twice would double count the
	// same connections.
	recorder.SetRedisPoolSource(func() []metric.RedisPoolCounts {
		counts := []metric.RedisPoolCounts{redisPoolCounts("source", sourceConnection.PoolSize, controlClient)}
		if !runtimeClientIsSource {
			counts = append(counts, redisPoolCounts("runtime", runtimeConnection.PoolSize, runtimeClient))
		}
		if cmdbClientOwned {
			counts = append(counts, redisPoolCounts("cmdb", cmdbConnection.PoolSize, cmdbClient))
		}
		if dynamicConfigClientOwned {
			counts = append(counts, redisPoolCounts("dynamic_config", dynamicConfigConnection.PoolSize, dynamicConfigClient))
		}
		if targetGroupClientOwned {
			counts = append(counts, redisPoolCounts("target_group", targetGroupConnection.PoolSize, targetGroupClient))
		}
		return counts
	})
	// The platform's settings this process evaluates by, read once here so the
	// compiler and the admission filters start on the platform's word where
	// there is one, then kept current by the runtime once a minute.
	platformSettings, err := buildPlatformSettings(ctx, cfg, redisForCaller(dynamicConfigClient, redisfailure.CallerDynamicConfig), external.Now)
	if err != nil {
		return nil, err
	}
	recorder.SetPlatformSettingsSource(platformSettings.Stats)
	hostStatus := newDynamicHostStatusFilter(platformSettings.Current().HostDisableMonitorStates)
	// The same resolved horizon the reconciler freezes into every Plan, read
	// the same way, so a row can say whether a Plan's horizon is the
	// platform's or the strategy's own. A Plan compiled under an earlier value
	// reads as strategy until the reconciler's round key recompiles it, which
	// is the propagation delay and nothing else.
	fleetTracker.SetPlatformNoDataHorizon(func() int64 {
		return platformSettings.Current().NoDataTrackingHorizonSeconds
	})
	spaceRoute, closeSpaceRoute, err := openSpaceRoute(ctx, cfg, wait, recorder, sourceConnection, runtimeConnection,
		redisForCaller(controlClient, redisfailure.CallerSpaceRoute), redisForCaller(runtimeClient, redisfailure.CallerSpaceRoute))
	if err != nil {
		return nil, err
	}
	sharing.spaceRouteSharedWith = spaceRoute.sharedWith
	if closeSpaceRoute != nil {
		defer func() {
			if resultErr != nil {
				resultErr = errors.Join(resultErr, closeSpaceRoute())
			}
		}()
	}
	core, err := openPhaseTwoCoreResources(ctx, cfg, recorder, observer, controlClient, runtimeClient, platformSettings, external.Now,
		wait, observationMemory, newStrategySource, func() error { controlClosed = true; return controlClient.Close() }, spaceRoute)
	if err != nil {
		return nil, err
	}
	repository := core.Repository
	catalog := core.Catalog
	ownershipStore := core.Ownership
	progressStore := core.Progress
	control := core.Control
	reconciler := core.Reconciler
	activator := core.Activator
	timelineRepairs := core.TimelineRepairs
	timelineCache := core.TimelineCache
	recoveryLimits := core.RecoveryLimits
	retention := core.Retention
	storageRouter := core.StorageRouter
	executionStore := core.ExecutionStore
	strategySource := core.StrategySource
	frozen, err := newProductionFrozenExecution(catalog, repository, external.Now)
	if err != nil {
		return nil, err
	}
	queryClient, err := accessuq.NewClientWithLimits(
		cfg.PhaseTwo.Access.UQEndpoint, cfg.PhaseTwo.Access.QuerySource, external.HTTPClient, phaseTwoUQLimits(cfg),
	)
	if err != nil {
		return nil, err
	}
	queryClient.WithNow(external.QueryClock)
	queryClient.WithAPMObserver(func(response accessuq.APMCarriedResponse) {
		recorder.ObserveAPMCarriedResponse(response.Table, response.NotUnique, response.Bytes)
	})
	// Every point an answer's normalization lets go is counted by reason:
	// data that arrived and was not evaluated is not left silent.
	queryClient.WithPointsDroppedObserver(recorder.RecordQueryPointsDropped)
	// Every request says how its end was asked: a step before the window's
	// end, or why not (access_query_request_end_total).
	queryClient.WithRequestEndObserver(recorder.RecordQueryRequestEnd)
	flights, err := scheduler.NewFlightCoordinatorWithRecovery(recoveryLimits, external.Now, observer)
	if err != nil {
		return nil, err
	}
	// A query for the highest series that the storage refuses for its samples,
	// or does not answer in the time it has, is read in parts, beside the first
	// on permits nobody is waiting for.
	queryClient.WithParts(func() (accessuq.PartPermit, bool) {
		permit, _ := flights.TryAcquireLookbackPermit()
		return permit, permit != nil
	}, recorder.RecordQueryInParts)
	// A series is evaluated for a strategy only inside that strategy's
	// monitoring target. The facts it is decided on come from the platform's
	// CMDB host cache, on the database this client already uses.
	seriesAdmission, cmdbIndex, err := buildSeriesAdmission(ctx, cfg, redisForCaller(cmdbClient, redisfailure.CallerCMDBCache), recorder, logger, hostStatus, wait)
	if err != nil {
		return nil, err
	}
	// The index outlives the constructor's context and is stopped with the
	// rest of the Bundle's resources.
	cmdbIndexCtx, stopCMDBIndex := context.WithCancel(context.Background())
	defer func() {
		if resultErr != nil {
			stopCMDBIndex()
		}
	}()
	go maintainCMDBIndex(cmdbIndexCtx, cmdbIndex, recorder)
	recorder.SetCMDBTenantSource(func() []metric.CMDBTenantReading { return cmdbTenantReadings(cmdbIndex.Healths()) })
	// What a target plan's dynamic references resolve against, once per
	// Plan per Slot (decision-017). The group store, when there is one,
	// refreshes on the same cadence as the host index and stops with it.
	targetResolver, groupStore, err := buildTargetResolver(cfg, redisForCaller(targetGroupClient, redisfailure.CallerTargetGroup), cmdbIndex,
		timelineCache.MaxBytes)
	if err != nil {
		return nil, err
	}
	if groupStore != nil {
		go groupStore.Run(cmdbIndexCtx)
		recorder.SetTargetGroupSource(func() metric.TargetGroupReading {
			return targetGroupReading(groupStore.Health())
		})
	}
	// What a target scope's dynamic group conditions match: the platform's
	// own group hash beside the host hash, read on the same connection, as
	// Python reads it when it matches such a target. Nothing is read until a
	// strategy names a group.
	scopeGroups, err := buildScopeGroups(cfg, redisForCaller(cmdbClient, redisfailure.CallerCMDBCache), timelineCache.MaxBytes)
	if err != nil {
		return nil, err
	}
	go scopeGroups.Run(cmdbIndexCtx)
	// The superseded-identity close hears the old fingerprints of admitted
	// series from the query path below; the open set it judges them against
	// and the producer it closes through are bound once they exist. It
	// exists only with the alert link's Console, as the absent-strategy
	// close does; see targetScopeCloseFor.
	scopeClose, superseded := targetScopeCloseFor(cfg, external.Now)
	lookbackOwner := &lookbackOwnership{}
	readHolds, err := newProductionReadHolds(cfg, ownershipStore, repository, catalog, external.Now, logger)
	if err != nil {
		return nil, err
	}
	// A Slot a previous owner handed over is planned again by the query
	// source, built after the lookback and read when a reread is due.
	var plannedQueries *access.Source
	respec := lookbackRespec(lookbackOwner, func() func(context.Context, execution.FrozenExecutionContractRef) (
		execution.InternalExecutionHeader, []execution.PhysicalQuerySpec, error) {
		if plannedQueries == nil {
			return nil
		}
		return plannedQueries.PlannedExecution
	})
	lookbackEngine, lookbackState, err := buildLookback(queryClient.Recheck, flights, lookbackOwner, logger,
		external.Now, observationAdmit(observationMemory, memoryline.ConsumerLookback), func(options *lookback.Options) {
			external.lookbackRounds(options)
			options.Respec, options.LeastForLater = respec, queryClient.LeastForLater
			options.ShapeKnown = lookbackShapeKnown(lookbackOwner)
		}, readHolds)
	if err != nil {
		return nil, err
	}
	decisions.engine.Store(lookbackEngine)
	historyKeeper, err := newHistoryKeeper(redisForCaller(runtimeClient, redisfailure.CallerHistoryStore), cfg.Redis.StatePrefix,
		queryClient.Recheck, queryClient.LeastForLater, flights, lookbackEngine, external.Now, recorder)
	if err != nil {
		return nil, err
	}
	// The latest records whose address is not their host's, for fleet.get to
	// name beside the count.
	addressDiffers := &fleet.AddressDiffersSamples{}
	// One runtime, one measured post-query tail: its shaper publishes it, its
	// access source sizes query deadlines from it.
	liveReserve := newRuntimeLiveReserve(flights, recorder)
	// The salt switchovers held: a polled round reading across one is skipped, and a realtime period the stream fell
	// short of within one is not read from the aggregation link (016 section 5.7, B13 section 7).
	saltSwitchovers := saltswitch.NewReader(redisForCaller(controlClient, redisfailure.CallerStrategySource),
		cfg.PhaseTwo.Control.StrategyCachePrefix, saltSwitchoverReadInterval, external.Now,
		saltSwitchoverReadObserver(recorder, logger, external.Now))
	accessConfig := access.Config{
		MinReadyDelay:             cfg.PhaseTwo.Access.MinReadyDelay.Duration(),
		Now:                       external.Now,
		Observer:                  observer,
		Admission:                 seriesAdmission,
		ObserveAdmission:          recorder.RecordSeriesAdmission,
		ObserveHostPlacement:      hostPlacementObserver(recorder, addressDiffers, external.Now),
		ObserveDownstreamDistress: recorder.RecordDownstreamDistress,
		ObserveQuery:              recorder.RecordPhysicalQuery,
		ObserveQueryAnswer:        recorder.RecordPhysicalQueryAnswer,
		Superseded:                superseded,
		ObserveSeriesPulled:       seriesPullTally.Add,
		Lookback:                  lookbackEngine,
		History:                   historyKeeper,
		LiveReserve:               liveReserve,
		MissedReadPermit:          missedReadPermit(flights),
		PlanSkips: &saltswitch.Skips{
			Reader:  saltSwitchovers,
			Observe: recorder.ObserveSaltSwitchoverRound,
			Skipped: saltSwitchoverSkipLogger(logger, external.Now),
		},
	}
	querySource, err := access.NewSource(frozen, queryClient, productionQueryPermitAcquirer{flights: flights}, accessConfig)
	if err != nil {
		return nil, err
	}
	plannedQueries = querySource
	detector, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		return nil, err
	}
	// The worker's realtime input (016 B6 section 7b): the query port reads a realtime Slot by its period source, the
	// polled source reading every other as before; its runtime when the worker is configured with a cluster.
	realtime, err := newPhaseTwoRealtime(phaseTwoRealtimeInputs{Config: cfg, Pieces: progressStore, PieceLag: func(group execution.QueryGroupIdentity, start int64) {
		logger.WarnEvent("realtime_previous_piece_unconfirmed", "degraded", 1, slog.String("query_group", string(group)), slog.Int64("period_start", start))
	}, ObserveUnsettled: func(group execution.QueryGroupIdentity, start int64, n int, samples []string) {
		logger.WarnEvent("realtime_stream_records_unsettled", "degraded", n, slog.String("query_group", string(group)), slog.Int64("period_start", start), slog.Any("tenant_business_strategy_series", samples))
	}, Polled: querySource, Access: accessConfig,
		Plans: frozen, Channels: redisForCaller(controlClient, redisfailure.CallerStrategySource), Presence: queryClient, Periods: queryClient,
		Permits: productionQueryPermitAcquirer{flights: flights}, Switchovers: saltSwitchovers,
		Detect: detector, Admission: seriesAdmission, Recorder: recorder, Observer: observer, Now: external.Now,
		OpenReader: external.OpenRealtimeReader, OpenCatchUp: external.OpenRealtimeCatchUp})
	if err != nil {
		return nil, err
	}
	evaluator, err := evaluation.New(detector, evaluation.Limits{
		MaxLevels: uint64(cfg.Limits.Compiler.MaxLevelsPerPlan), Trigger: cfg.TriggerLimits(),
	})
	if err != nil {
		return nil, err
	}
	// One lookup over the CMDB index for both readers of a host's business -
	// the no-data roster and a global business Plan's event attribution -
	// and for the cluster mapping read in the same snapshot.
	hostBusiness := tenantHostLookup{cmdbcache.NewHostBusinessLookup(cmdbIndex)}
	evaluator.WithBusinessAttribution(businessAttributionLookups(hostBusiness.HostBusinessLookup), recorder.ObserveEventBusinessAttribution)
	evaluator.WithDetectionSnapshots(recorder.ObserveDetectionSnapshot)
	evaluator.WithMultiDetectRecoveryHeld(recorder.ObserveMultiDetectRecoveryHeld)
	evaluator.WithRealtimePartialUnavailableLevels(recorder.ObserveRealtimePartialUnavailableLevels)
	evaluator.WithMultiDetectUndecided(recorder.ObserveMultiDetectUndecided)
	// Before a Level written to end on no data ends, its source is asked
	// whether it is alive, by a probe that runs beside the round and is
	// kept in this process only. The evaluator asks it for a present
	// series, the worker for an absent one; the probes stop with the Bundle.
	livenessCtx, stopLiveness := context.WithCancel(context.Background())
	defer func() {
		if resultErr != nil {
			stopLiveness()
		}
	}()
	sourceLiveness, err := sourceliveness.NewChecker(livenessCtx, queryClient, recorder)
	if err != nil {
		return nil, err
	}
	evaluator.WithSourceLiveness(sourceLiveness)
	sequencer, err := worker.NewKeyedSideEffectSequencer(cfg.PhaseTwo.Coordinator.MaxSequencerReservations)
	if err != nil {
		return nil, err
	}
	// The coordinates are checked here and refuse startup when wrong; the
	// connection is made by Start below, after the converters are configured
	// and the bundle exists to be told, and is retried if it fails.
	eventsOpener, err := external.PrepareEvents(cfg.Kafka.TriggerEventCoordinates())
	if err != nil {
		return nil, err
	}
	events, err := newLazyOutputSink(eventsOpener, external.Now)
	if err != nil {
		return nil, err
	}
	eventsClosed := false
	defer func() {
		if resultErr != nil && !eventsClosed {
			resultErr = errors.Join(resultErr, events.Close())
		}
	}()
	var legacyClients []redis.UniversalClient
	var compatOutputClient redis.UniversalClient
	stopDiagnosticWriter := func() {}
	closeLegacyClients := func() error {
		return closeClients("close legacy client", legacyClients)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, closeLegacyClients())
		}
	}()
	{
		// Conversion is built in; these settings provide environment coordinates,
		// never an enable switch. Native events do not access the snapshot store.
		//
		// The protocol is chosen per event from the strategy's frozen revision,
		// which this process does not control and which can stop being present
		// between two refreshes, so the compatibility protocol is always
		// reachable. Configuration validation has already established that the
		// topic is permitted and the coordinates are complete; what is left here
		// is the one thing configuration cannot check, that the service Redis
		// answers. Discovering that at the first event is what turned a release
		// into twenty-five minutes of failed emissions while Slots kept
		// completing, and control-plane state written in those minutes then made
		// the rollback worse than the defect.
		serviceRedis, err := wait.openRedis(ctx, "redis_legacy_output", cfg.Kafka.LegacyAdapter.ServiceRedis, recorder.RedisHook("legacy_output"))
		if err != nil {
			return nil, fmt.Errorf("open kafka.legacy_adapter.service_redis: %w", err)
		}
		legacyClients = append(legacyClients, serviceRedis)
		compatOutputClient = serviceRedis
		converter := &legacyoutput.Converter{
			Store:          legacyoutput.RedisSnapshotStore{Client: redisForCaller(serviceRedis, redisfailure.CallerLegacyOutput)},
			SnapshotPrefix: cfg.Kafka.LegacyAdapter.SnapshotPrefix,
			Now:            external.Now,
			PluginID:       cfg.Kafka.LegacyAdapter.PluginID,
			Language:       alertLanguage(cfg, platformSettings),
		}
		if podConfig := cfg.Kafka.LegacyAdapter.PodCache; podConfig != nil {
			// Enrichment is optional: do not require a successful cache Ping to start.
			podClient := redis.NewUniversalClient(productionRedisOptions(podConfig.Connection))
			podClient.AddHook(recorder.RedisHook("legacy_pod_cache"))
			legacyClients = append(legacyClients, podClient)
			resolver, err := legacyoutput.NewDjangoPodResolver(redisForCaller(podClient, redisfailure.CallerLegacyPodCache), legacyoutput.PodCacheConfig{KeyPrefix: podConfig.KeyPrefix, Version: podConfig.Version, Observe: recorder.RecordLegacyPodCache, OnFallback: func(reason string) {
				observer.Observe(context.Background(), observability.Observation{Component: observability.ComponentRuntime, Stage: observability.StageLegacyPodCache, Result: observability.ResultDegraded, Err: fmt.Errorf("legacy Pod cache fallback: %s", reason)})
			}})
			if err != nil {
				return nil, err
			}
			converter.Pods = resolver
		}
		standard, standardErr := linkdoutput.NewConverter(recorder.RecordUnmappedSeverity)
		if standardErr != nil {
			return nil, standardErr
		}
		standard.Language = alertLanguage(cfg, platformSettings)
		if err := events.ConfigureStandardOutput(standard); err != nil {
			return nil, err
		}
		if err := events.ConfigureLegacyOutput(converter, cfg.Kafka.LegacyAdapter.Topic, cfg.Kafka.TriggerEvent.MaxMessageBytes); err != nil {
			return nil, err
		}
	}
	activation := productionPhaseTwoActivation{source: repository}
	admitter, err := ownership.NewAdmitter(ownershipStore, activation)
	if err != nil {
		return nil, err
	}
	// The link's control plane: the copy the recovery gate and the no-data
	// end read, refreshed through its search, and every close.
	linkdManage, err := newLinkdManage(cfg, external.Now)
	if err != nil {
		return nil, err
	}
	openAlertCopy, err := newActiveCopy(cfg, linkdManage, external.Now, logger)
	if err != nil {
		return nil, err
	}
	recorder.SetActiveCopySource(openAlertCopy.Stats)
	// Without the link the gate answers from the record of the alerts alarmd
	// opened, kept in the runtime Redis (activecopy.Own).
	var ownOpens *activecopy.Own
	gate := activecopy.GateCopy
	if openAlertCopy == nil {
		ownStore, err := activecopy.NewOwnStore(redisForCaller(runtimeClient, redisfailure.CallerOpenAlertRecord), cfg.Redis.StatePrefix)
		if err != nil {
			return nil, err
		}
		ownOpens, gate = activecopy.NewOwn(ownStore, external.Now), activecopy.GateOwn
		recorder.SetOwnOpenAlertsSource(ownOpens.Stats)
	}
	// Said at startup, by name: on Own an alert is seen only as long as its
	// record is.
	recorder.SetRecoveryGate(gate)
	logger.InfoEvent(observability.StageStartup, observability.ResultSuccess, 0, slog.String("recovery_gate", gate))
	// What own holds and what the lookback had go with each Query Group this
	// process lets go of, to its next owner (014 B4 H5, H1), own's record by
	// Redis (019) and for this version in the ledger too; the link's copy is
	// the link's. So does how its queries are read in parts.
	handoverLedger := newProductionHandoverLedger(ownershipStore, ownOpens, lookbackEngine, external.Now, recorder.RecordHandoverLedger)
	var holdLookbackHandover func(execution.QueryGroupIdentity, *lookback.Handover)
	if handoverLedger != nil {
		handoverLedger.parts = queryClient
		handoverLedger.periods = realtime.periods
		handoverLedger.lostShort = func(group execution.QueryGroupIdentity, at execution.EvaluationTime, reason string) {
			logger.WarnEvent("realtime_short_handover_lost", "degraded", 1, slog.String("query_group", string(group)), slog.Int64("evaluation_time", int64(at)), slog.String("reason", reason))
		}
		holdLookbackHandover = handoverLedger.holdLookback
	}
	episodeWriter, err := newEpisodeWriter(cfg, linkdManage, redisForCaller(runtimeClient, redisfailure.CallerLinkd), external.Now, recorder)
	if err != nil {
		return nil, err
	}
	// The next owner reads the record of open alerts as well as the ledger.
	writeHandoverLedger := func(ctx context.Context, qg execution.QueryGroupIdentity) {
		if holding, ok := realtimeruntime.LifecycleOf(ctx); ok {
			episodeWriter.ReensureBeforeRelease(uint64(holding))
		}
		episodeWriter.Flush(ctx)
		handoverLedger.handOver(ctx, qg)
	}
	episodeGate, err := newEpisodeGate(cfg, linkdManage, redisForCaller(runtimeClient, redisfailure.CallerLinkd), external.Now, recorder)
	if err != nil {
		return nil, err
	}
	recorder.SetActivationRebuildSource(repository.ActivationRebuildCounts)
	recorder.SetActivationRebuildUnreadSource(repository.ActivationRebuildUnreadCounts)
	recorder.SetTimelineRepairSource(repository.TimelineRepairCounts)
	recorder.SetActivationSkippedTimelinesSource(repository.SkippedTimelinesReading)
	recorder.SetActivationHeaderSource(repository.ActivationHeaderReading)
	recorder.SetActivationBlockedSource(repository.ActivationBlockedReading)
	recorder.SetActivationBodyBytesSource(repository.ActivationBodyBytes)
	linkdBudget := config.DeriveLinkdCapacity(config.DetectCapacityInputs())
	calendarEntries, calendarBytes := config.DeriveCalendarCacheCapacity(config.DetectCapacityInputs())
	legacyTime := strategycache.NewLegacyEffectiveTime(redisForCaller(controlClient, redisfailure.CallerLegacyEffectiveTime),
		redisForCaller(cmdbClient, redisfailure.CallerLegacyEffectiveTime), cfg.PlatformKeyPrefix(), external.Now, calendarEntries, calendarBytes)
	legacyTime.SetFailureLine(effectiveTimeFailureLine(logger))
	recorder.SetEffectiveTimeRefreshSource(legacyTime.RefreshCounts)
	// The mark a failed attempt leaves behind. Wired here and asserted by a
	// test on this function: the port is allowed to be nil, and a production
	// runtime that left it nil would lose every query-free completion's
	// evidence without failing anything -- which is the shape that cost two
	// releases when the deadline port was implemented by every fake and by no
	// production runtime.
	slotAppliedMarks, err := state.NewSlotAppliedMarkStore(cfg.Redis.StatePrefix, storageRouter)
	if err != nil {
		return nil, err
	}
	// Each strategy's opens in the hour, for the fleet's NEW_ALERTS_BURST
	// line: named, never limited.
	newOpens := newopens.New(external.Now)
	recorder.SetNewOpensSource(newopens.Outcomes, newOpens.Stats)
	// The worker stages a first write's groups as its windows land only on
	// a store that can (execution.PlanNoDataStager), and writes it whole at
	// the statement otherwise: the store it is handed has to be one.
	var _ execution.PlanNoDataStager = executionStore
	// The view client is built after the ports; the Slots read its epoch
	// through this once it is set.
	installedEpoch := &installedControlEpoch{}
	workerPorts := worker.Ports{
		AlertWindows: executionStore,
		PassedPieces: func(ctx context.Context, slot execution.SlotIdentity, plan execution.PlanIdentity) string {
			return realtime.buckets.PassedPieces(ctx, slot, plan, controlplane.RealtimePieceGroups, progressStore)
		},
		KeepShort:        realtime.periods.KeepShort,
		RealtimeSelected: realtime.buckets.Selected,
		// The process's clock, the one its State store, its Progress and its
		// watchdog keep: the Slot's page renewals, effective-time decisions and
		// window deadlines are read against theirs.
		Now:           external.Now,
		EffectiveTime: legacyTime.Provider(),
		Finalization:  frozen, Activation: repository, Query: realtime.router, Sequencer: sequencer,
		Evaluator: evaluator, Admission: admitter, GapGuard: executionStore, Events: events,
		NoData: executionStore, CrossPieces: executionStore, NoDataMerges: executionStore, NoDataEnds: executionStore, NoDataManualCloses: executionStore, Hosts: hostBusiness, State: executionStore, Progress: progressStore, Observer: observer,
		SourceLiveness:    sourceLiveness,
		ExecutionEvidence: slotAppliedMarks,
		// How each BeginSlot went, and why a begun Slot was not written down.
		SlotCounts: recorder,
		// Every wait of a read ahead for room, as it ends.
		ReadAheadWaits: recorder,
		// A round's missed rounds, read by the round's own source, and what
		// became of them.
		MissedRounds: realtime.router, MissedRoundCounts: recorder, PostQueryTail: liveReserve.PostQueryTail,
		// Linked only with the link's control plane: without it the copy is
		// never refreshed and can never judge, and the worker keeps no
		// no-data end index.
		OpenAlerts: &openAlertCopyPort{copy: openAlertCopy, own: ownOpens, record: episodeWriter, episodes: episodeGate, opens: newOpens,
			handover: handoverLedger, logger: logger, replayAge: cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration()},
		// The horizon the platform settings copy resolves now, read per Slot:
		// runtime state lives at most this long past a series' last write.
		StateHorizon:          func() int64 { return platformSettings.Current().NoDataTrackingHorizonSeconds },
		InstalledControlEpoch: installedEpoch.read,
		// Early events held against their records' closing ones (016 B5).
		RealtimeCommitted:              realtime.committed,
		ObserveRealtimeEarlyMismatches: recorder.ObserveRealtimeEarlyMismatches,
		ObserveRealtimeEarlyCompared:   recorder.ObserveRealtimeEarlyCompared,
		// How a piece took up its sources, and a Slot's own read of what its
		// group consumed (016 B9 6.1).
		ObservePieceInherited:    recorder.ObservePieceInherited,
		ObservePieceConsumedRead: recorder.ObservePieceConsumedRead,
		ObserveCrossPieceJudged:  recorder.ObserveCrossPieceJudged, ObserveCrossPieceConfirmation: recorder.ObserveCrossPieceConfirmation,
		ObserveCrossPieceBehind: recorder.ObserveCrossPieceBehind,
		Targets:                 targetResolver,
		ScopeGroups:             scopeGroups,
		// The State cache borrows what no Slot has reserved of the retained
		// pool and gives it back when a Slot needs it.
		RetainedBorrower: executionStore.StateCacheBorrower(),
	}
	coordinator, err := worker.NewSlotExecutionCoordinator(workerPorts, phaseTwoProvisionalBudget(cfg))
	if err != nil {
		return nil, err
	}
	// The retained-byte pool's usage, read from the coordinator that owns it
	// at scrape time, beside the ceiling capacity_budget carries.
	// What the stores hold by key family, weighed by the stores: one census
	// for the deployment, the Control Leader's, of each store it writes to -
	// the strategy source, the runtime store, and the service Redis the
	// compatibility output keeps its strategy snapshots in - each once.
	census := &storeCensus{now: external.Now, stores: censusStoresOf(cfg, controlClient, runtimeClient, compatOutputClient),
		vocabulary: censusVocabulary(cfg)}
	if err := recorder.BindStoreCensus(census.read); err != nil {
		return nil, err
	}
	if err := recorder.BindRetainedReservation(func() uint64 { return worker.RetainedReserved(coordinator) }); err != nil {
		return nil, err
	}
	if err := recorder.BindSliceMemory(func() metric.SliceMemoryReading {
		reading := worker.SliceMemory(coordinator)
		return metric.SliceMemoryReading{Remembered: reading.Remembered, Unswept: reading.Unswept,
			Leaves: reading.Leaves, LeafSeries: reading.LeafSeries, Deferred: reading.Deferred, LeavesMax: reading.LeavesMax}
	}); err != nil {
		return nil, err
	}
	if err := recorder.BindWindowedSlots(func() metric.WindowedSlotsReading {
		reading := worker.WindowedSlots(coordinator)
		return metric.WindowedSlotsReading{Completed: reading.Completed, Failed: reading.Failed, Retried: reading.Retried}
	}); err != nil {
		return nil, err
	}
	// Sized by what the owned Query Groups were measured to retain, once
	// every one of them has been: the cost source reads the census for the
	// Leader's heartbeat, and the reservation from the same reading.
	workerCosts := newWorkerCostSource(retainedPeaks, recorder, external.Now)
	if err := recorder.BindComputeCost(workerCosts.ComputeCost); err != nil {
		return nil, err
	}
	observationMemory.Reserve(memoryline.BudgetRetained, func() (uint64, uint64) {
		held := worker.RetainedReserved(coordinator)
		return workerCosts.RetainedReservation(cfg.PhaseTwo.Coordinator.MaxRetainedBytes, held), held
	})
	// Only the static compatibility is read from this one; the heartbeat that
	// carries acknowledgement and load is written by the bundle once it exists.
	// The view stream this process serves as Leader and joins as Worker
	// (decision-016): one identity per process, written into the
	// registration; one server, led and stepped down with the control
	// authority; the desired set of every round published through it.
	var streamIdentity viewStreamIdentity
	if external.RoleRuntime != nil {
		streamIdentity = external.RoleRuntime.StreamIdentity
	} else {
		streamIdentity, err = newViewStreamIdentity(cfg.HTTP.Listen, viewStreamRoutes(cfg.RuntimeStoreRedis())...)
		if err != nil {
			return nil, err
		}
	}
	if streamIdentity.Unadvertised != "" {
		// Said once here, by the process that cannot be reached, rather than
		// on every other Worker at every reconnect as LEADER_NO_ENDPOINT.
		observer.Observe(ctx, observability.Observation{
			Component: observability.ComponentOwnership, Stage: observability.StageViewSession, Result: observability.ResultDegraded,
			ViewStream: &observability.ViewStreamFacts{Event: "endpoint_unadvertised", WorkerID: cfg.PhaseTwo.Worker.ID, Reason: streamIdentity.Unadvertised},
		})
	}
	// The Leader's ledger of what each Worker's heartbeat reports its
	// Query Groups cost, fed by the stream and judged by the reconcile
	// round for the byte constraint (decision-020 section 5.7).
	costs := scheduler.NewCostLedger(external.Now)
	viewServer, err := viewstream.NewServer(viewStreamAdmission{registry: ownershipStore, now: external.Now}, observer,
		viewstream.ServerOptions{Now: external.streamClock(), Costs: costLedgerSink{ledger: costs}})
	if err != nil {
		return nil, err
	}
	expectedCompatibility, err := phaseTwoExpectedWorkerCompatibility(cfg)
	if err != nil {
		return nil, err
	}
	eligibility, err := phaseTwoWorkerEligibility(expectedCompatibility, core.RealtimePlacement, external.Placement)
	if err != nil {
		return nil, err
	}
	assignmentReconciler, err := scheduler.NewReconciler(scheduler.NewRouter(eligibility), ownershipStore)
	if err != nil {
		return nil, err
	}
	// A placement names the timeline revision on the record it creates, read
	// from the catalog; a record that already says it is not asked about.
	assignmentReconciler.WithTimelineRevisions(repository)
	var executor scheduler.Executor = coordinator
	var dropWitnesses func(execution.QueryGroupIdentity, execution.EvaluationTime)
	if executionStore != nil {
		dropWitnesses = executionStore.DropRuntimeWitnesses
	}
	productionOwnership, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
		Roles:                cfg.EffectiveRoles(),
		ControlCandidate:     phaseTwoControlCandidacy(cfg) == ownership.ControlCandidacyFallback,
		SegmentSkip:          cfg.PhaseTwo.Control.SegmentSkip,
		ReadyWorkers:         core.ReadyWorkers,
		RealtimePlacement:    core.RealtimePlacement,
		RealtimeGroups:       currentRealtimeGroups(repository),
		SteppedDownAsLeader:  controlLeaderSteppedDown(reconciler, recorder),
		QueryCooldowns:       newProductionQueryCooldownStore(cfg, redisForCaller(runtimeClient, redisfailure.CallerQueryCooldown), recorder, observer),
		ReadHolds:            readHolds,
		HandoverLedger:       handoverLedger,
		LeaseShort:           newLeaseShortLines(recorder.RecordLeaseShort, observer, cfg.PhaseTwo.Worker.ID, external.Now),
		DropRuntimeWitnesses: dropWitnesses,
		ForgetQueryGroup:     func(queryGroup execution.QueryGroupIdentity) { worker.ForgetQueryGroup(coordinator, queryGroup) },
		Traces:               traces,
		DecisionLag:          recorder.RecordDecisionLag,
		Store:                ownershipStore, WorkerID: cfg.PhaseTwo.Worker.ID, Catalog: catalog, Progress: progressStore,
		Executor: executor, Now: external.Now, ControlLeaderTTL: cfg.PhaseTwo.Ownership.ControlLeaderTTL.Duration(),
		Observer: observer, Reconcile: assignmentReconciler, Activations: repository, Flights: flights, RecoveryLimits: recoveryLimits,
		QueryLatency:              lookbackQueryLatency(lookbackEngine),
		LookbackBusy:              lookbackBusy(lookbackEngine),
		InheritedQueryLatency:     readHoldInheritedQueryLatency(readHolds),
		PostRecoveryTerminalDelay: retention.TerminalDelay,
		QueryDeadlineReserve:      retention.QueryReserve,
		SettlingWait:              cfg.PhaseTwo.Access.MinReadyDelay.Duration(),
		// The bound the admission served the Plan under, not the catalog
		// retention: a Plan past a day's cadence is admitted up to this limit
		// and its content kept that long, and a Slot source checking the
		// shorter figure refused every Slot of it for ever.
		SnapshotRetention:         phaseTwoObjectRetentionLimit(cfg),
		PublicationDelayAllowance: phaseTwoPublicationDelayAllowance(cfg),
		LeaseTTL:                  cfg.PhaseTwo.Ownership.LeaseTTL.Duration(),
		ReconcileInterval:         cfg.PhaseTwo.Control.ReconcileInterval.Duration(),
		ContentScopes:             currentContentScopes(repository),
		ViewStream:                viewServer, ViewSource: repository, Costs: costs,
		TimelineRepairs: timelineRepairs,
	})
	if err != nil {
		return nil, err
	}
	controlStream := grpc.NewServer()
	pb.RegisterControlServiceServer(controlStream, viewServer)
	recorder.SetViewStreamSource(func() metric.ViewStreamCounts { return viewStreamCounts(viewServer.Stats()) })
	// This Worker's side of the same stream: it finds the Leader from the
	// lease and the Leader's registration, installs what it is sent, and
	// asks the catalog whether the objects a view names are there.
	var incarnation string
	if external.RoleRuntime != nil {
		incarnation = external.RoleRuntime.Incarnation
	} else {
		incarnation, err = newViewStreamIncarnation()
		if err != nil {
			return nil, err
		}
	}
	// Batch 4a of decision-016: each Slot read decides, from the installed
	// view and the lease the renewal last brought, whether the Query Group
	// is executed from the view; the receipt counts those that are.
	viewGate := newViewExecutionGate()
	viewGate.retryWithin = cfg.PhaseTwo.Ownership.LeaseRenewInterval.Duration()
	viewClient, err := viewstream.NewClient(
		viewstream.ClientIdentity{WorkerID: cfg.PhaseTwo.Worker.ID, Incarnation: incarnation, StreamToken: streamIdentity.Token},
		viewStreamDiscovery{store: ownershipStore}, repository, observer, viewstream.ClientOptions{Now: external.streamClock(), Switched: viewGate,
			Costs: workerCosts, LookbackPlans: lookbackPlansInto(lookbackEngine)},
	)
	if err != nil {
		return nil, err
	}
	viewGate.attach(viewClient)
	installedEpoch.client.Store(viewClient)
	productionOwnership.WithViewExecutionGate(viewGate)
	// A Runner admits its attempts from the installed view while the Leader
	// was heard within a heartbeat and a renewal interval (015 R1): past it
	// a view a silent Leader left behind is not trusted, and every attempt
	// checks its fence with the store.
	productionOwnership.WithLocalOwnership(viewClient,
		viewstream.HeartbeatInterval+cfg.PhaseTwo.Ownership.LeaseRenewInterval.Duration(), recorder.RecordOwnershipLocalCheck)
	recorder.SetViewClientSource(func() metric.ViewClientCounts {
		counts := viewClientCounts(viewClient.Stats())
		counts.ExecutedFromView = viewGate.Counts()
		counts.GateRenewals, counts.GateRenewalsSettled, counts.GateRenewalsFailed = viewGate.Renewals()
		return counts
	})
	// The cutover names each changing Query Group's content in its record
	// before it cuts the Segment that carries it (decision-016 batch 3).
	activator.WithContentScopeWriter(productionOwnership)
	// Retention is derived from the publish cadence rather than fixed, because
	// the cadence is configurable and the relationship between the two is what
	// makes the states meaningful. A constant retention against a configurable
	// cadence has a breaking point: past a reconcile interval of about a minute
	// every snapshot would expire before its replica published the next one, and
	// the whole view would sit at UNKNOWN forever with no validation error to say
	// why. Deriving it means the same three states hold at any cadence.
	fleetRetention := 4 * cfg.PhaseTwo.Control.ReconcileInterval.Duration()
	if fleetRetention < fleet.DefaultTTL {
		fleetRetention = fleet.DefaultTTL
	}
	// Same client and prefix convention as the catalog and ownership stores:
	// these snapshots are phase-two runtime state, not a separate channel.
	fleetStore, err := fleet.NewRedisStore(redisForCaller(runtimeClient, redisfailure.CallerFleet), productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "fleet"), fleetRetention, 0)
	if err != nil {
		return nil, err
	}
	// The fleet store's own meters (it shares the runtime client with everything else on this connection, so its
	// traffic is invisible in the per-connection counters), an operator's view reads, the series-plan readings the
	// source round splits realtime groups by, and the lookback planning a fallback Leader pauses: all the Leader's
	// rounds read from the store, installed as every assembly that may lead installs them (wireLeaderFleetStore).
	wireLeaderFleetStore(core, productionOwnership, fleetStore, phaseTwoControlCandidacy(cfg) == ownership.ControlCandidacyPreferred,
		recorder, observationMemory)
	// Freshness has to be shorter than the snapshot TTL, or a replica that
	// stops publishing goes straight from fresh to absent and the stale branch
	// never fires. The two say different things: stale means alive but stuck,
	// absent means gone, and an operator acts differently on each.
	fleetFreshness := 6 * cfg.PhaseTwo.Control.ReconcileInterval.Duration()
	fleetService, err := fleet.NewService(
		controlPlaneExpectation{repository: repository},
		registryReplicas{store: ownershipStore},
		fleetStore,
		fleetFreshness,
		external.Now,
	)
	if err != nil {
		return nil, err
	}
	fleetService.SetReplica(cfg.PhaseTwo.Worker.ID)
	if err := wireRoleControlFacts(fleetService, ownershipStore, fleetStore, external.RoleRuntime); err != nil {
		return nil, err
	}
	// A healthy object's row is in no snapshot; this replica builds it on
	// request for the objects it tracks.
	fleetService.SetLocalRows(fleetTracker.TrackedRow)
	fleetService.SetLocalQueryRanges(fleetTracker.QueryRanges)
	fleetService.SetLocalQueryPhases(fleetTracker.QueryPhases)
	// Where an object's Plans' Runtime State comes from, read from its
	// timeline on request: any replica can answer it.
	fleetService.SetPlanCarries(func(ctx context.Context, queryGroup string) (controlplane.PlanCarriesReading, error) {
		reading, err := repository.PlanCarries(ctx, execution.QueryGroupIdentity(queryGroup), controlplane.MaxPlanCarries)
		recorder.ObservePlanCarriesRead(planCarriesReadResult(err))
		return reading, err
	})
	// An object's Plans' segment marks, read on request: any replica reads
	// the marks, and what was last done with them is the answering one's.
	if executionStore != nil {
		fleetService.SetPlanSegments(func(ctx context.Context, queryGroup string) (segment.PlansReading, error) {
			reading, err := readPlanSegments(ctx, repository, executionStore, execution.QueryGroupIdentity(queryGroup))
			recorder.ObservePlanSegmentsRead(planCarriesReadResult(err))
			return reading, err
		})
	}
	// Windows live under the same phase-two prefix as the rest of the runtime
	// objects, and every replica reads them on the reconcile tick it already
	// runs, so opening one needs neither a restart nor a release.
	windowStore, err := fleet.NewWindowStore(redisForCaller(runtimeClient, redisfailure.CallerFleet), productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "fleet"))
	if err != nil {
		return nil, err
	}
	// The stall budget is the scheduler's own replay age rather than a page
	// constant: past it the deployment has already promised to terminate a Slot
	// that cannot complete, so an object still failing beyond it is one nothing
	// will resolve on its own.
	stallAfter := cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration()
	// An observation window's output comes back where the window was opened.
	// Its client and pool are separate from the control plane's even though the
	// connection is the same: a diagnostic burst must not consume connections
	// the pipeline sized for query permits, and the small pool below is what
	// keeps that true.
	diagnosticsClient, err := openProductionRedisOptionsWithHook(ctx,
		observationRedisOptions(runtimeConnection), recorder.RedisHook("diagnostics"))
	if err != nil {
		// Reaching the store is not a startup requirement: losing it costs the
		// window read-back and nothing else, and refusing to start would let a
		// diagnostic dependency stop the pipeline it only describes.
		observer.Observe(ctx, observability.Observation{
			Component: observability.ComponentRuntime, Stage: observability.StageStartup,
			Result: observability.ResultDegraded, Err: fmt.Errorf("open diagnostics redis: %w", err),
		})
		diagnosticsClient = nil
	}
	var diagnostics *fleet.DiagnosticStore
	var seriesSampler *observability.SeriesSampler
	if diagnosticsClient != nil {
		legacyClients = append(legacyClients, diagnosticsClient)
		diagnostics, err = fleet.NewDiagnosticStore(diagnosticsClient,
			productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "fleet"))
		if err != nil {
			return nil, err
		}
		// One encode buffer per open sample window, each admitted by the line.
		seriesSampler = observability.NewAdmittedSeriesSampler(observationAdmit(observationMemory, memoryline.ConsumerSeriesSampler))
		if err = diagnostics.AttachSeriesSampler(seriesSampler, fleet.DiagnosticRecordsPerObject); err != nil {
			return nil, err
		}
		evaluator.SetSeriesSampler(seriesSampler)
		// The writer outlives the constructor's context and is stopped with the
		// rest of the Bundle's resources.
		diagnosticsCtx, stopDiagnostics := context.WithCancel(context.Background())
		defer func() {
			if resultErr != nil {
				stopDiagnostics()
			}
		}()
		stopDiagnosticWriter = stopDiagnostics
		go diagnostics.Run(diagnosticsCtx)
		targetFlow.SetSink(diagnostics.Record)
	}
	// Declared before the API is wrapped: the strategy point read's refusal
	// reads the control plane's live state through it, and the wrapping
	// happens before the bundle that owns that state is built.
	var bundle *phaseTwoWorkerBundle
	fleetAPI, err := fleet.NewHandler(fleetService, windowStore, external.Now, stallAfter,
		fleetTrends(queryClient, config.ProcessNamespace(), external.Now), diagnostics,
		cfg.PhaseTwo.Access.MonitorWebBaseURL)
	if err != nil {
		return nil, err
	}
	// The strategy directory is the control Leader's view over the catalog it
	// published: no copy, no refresh, rows built for the page asked. A
	// follower forwards to the Leader; a Leader before its first round
	// answers not ready.
	directoryView, err := controlplane.NewDirectoryView(reconciler, repository)
	if err != nil {
		return nil, err
	}
	var directory fleet.StrategyDirectory = directoryView
	directoryForward := leaderForwarderWithin(viewStreamDiscovery{store: ownershipStore}, cfg.PhaseTwo.Worker.ID, nil,
		directoryForwardTimeout, "directory", recorder.ObserveLeaderForward)
	catalogAbsence := catalogAbsenceSource(func() *phaseTwoWorkerBundle { return bundle })
	fleetAPI = fleet.WithStrategyDirectory(fleetAPI, directory, directoryForward, catalogAbsence,
		strategyStandingReplica(cfg.PhaseTwo.Worker.ID), external.Now)
	// One strategy's standing by id, from the Leader's catalog memory: no
	// Redis, no copy, no background work; a follower forwards the one
	// request to the Leader's listener, found the way the view stream's
	// clients find it.
	fleetAPI = fleet.WithStrategyStanding(fleetAPI, fleetService, strategyLookupSource(reconciler),
		leaderForwarder(viewStreamDiscovery{store: ownershipStore}, cfg.PhaseTwo.Worker.ID, nil, recorder.ObserveLeaderForward),
		strategyObjectLoader(repository), catalogAbsence,
		strategyStandingReplica(cfg.PhaseTwo.Worker.ID), external.Now, stallAfter)
	// The environment diagnosis: every strategy of the source's active set,
	// one row each, answered where the catalog is the way a standing is.
	// The warmer reads one first page through the same readers when this
	// process takes the catalog over, on the fleet publish cadence below, so
	// the first page asked after a hand-over is not the process's first read.
	diagnosisWarmer := fleet.NewDiagnosisWarmer(fleetService, strategyLookupSource(reconciler),
		diagnosisUniverse(strategySource), diagnosisProgress(progressStore, operatorProgressReads(observationMemory)), external.Now, stallAfter)
	fleetAPI = fleet.WithDiagnosis(fleetAPI, fleetService, strategyLookupSource(reconciler),
		leaderForwarderWithin(viewStreamDiscovery{store: ownershipStore}, cfg.PhaseTwo.Worker.ID, nil, diagnosisForwardTimeout, "diagnosis", recorder.ObserveLeaderForward),
		diagnosisUniverse(strategySource), diagnosisProgress(progressStore, operatorProgressReads(observationMemory)),
		strategyStandingReplica(cfg.PhaseTwo.Worker.ID), external.Now, stallAfter, diagnosisWarmer)
	costCandidatesCache := fleet.NewCostCandidatesCache(external.Now, 3*cfg.PhaseTwo.Control.RefreshInterval.Duration())
	var costRefresh *observationCostRefresh
	if diagnosticsClient != nil {
		limits := observationProjectionLimits(cfg.PhaseTwo.Control.RefreshInterval.Duration())
		projection, projectionErr := fleet.NewCostProjectionStore(diagnosticsClient, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "fleet"), limits)
		if projectionErr != nil {
			return nil, projectionErr
		}
		projection.AdmitReads(observationAdmit(observationMemory, memoryline.ConsumerCostProjection))
		// The registry page is every registration, as far as the timeout
		// reaches; the cursor carries the rest to the next refresh.
		costRefresh = &observationCostRefresh{store: projection, registry: ownershipStore, reader: diagnosticsClient, cache: costCandidatesCache, limits: limits,
			registryLimits: ownership.ObservationRegistryLimits{Timeout: time.Second},
			replica:        cfg.PhaseTwo.Worker.ID, interval: cfg.PhaseTwo.Control.RefreshInterval.Duration()}
	}
	fleetAPI = fleet.WithCostCandidates(fleetAPI, costCandidatesCache)
	// The absent close's candidate page, answered from the control leader's
	// loop, which is made further down and only with the alert link's
	// Console; a follower forwards the one request. Without a Console there
	// is no loop and the page says not_configured.
	absentPage := &absentCandidatePage{}
	fleetAPI = fleet.WithAbsentCandidates(fleetAPI, absentPage.source,
		leaderForwarderWithin(viewStreamDiscovery{store: ownershipStore}, cfg.PhaseTwo.Worker.ID, nil, absentForwardTimeout, absentForwardRoute, recorder.ObserveLeaderForward),
		cfg.PhaseTwo.Worker.ID)
	fleetAPI = fleet.WithSeriesSamples(fleetAPI, directory, directoryForward, windowStore, diagnostics, seriesSampler, external.Now)
	// A request a follower handed on answers by the deadline its hop carries.
	fleetAPI = fleet.WithForwardedDeadline(fleetAPI)
	observationRefresh := &observationRefresh{cost: costSummary, now: external.Now,
		interval: cfg.PhaseTwo.Control.RefreshInterval.Duration(), identity: repository.CachedExecutionIdentity}
	// The same judgment the page shows, exported so the host writes alert rules
	// against it instead of reimplementing the arithmetic. The deadline is a
	// ceiling on hanging, not a tuning knob: the read is one control plane fetch
	// over a snapshot set the size of the replica count, so it finishes in
	// milliseconds or something is wrong -- and a scrape that blocks takes every
	// other metric down with it.
	if err := recorder.BindFleet(fleetVerdictSource(
		fleetService, external.Now, stallAfter, fleetVerdictScrapeCeiling,
	)); err != nil {
		return nil, err
	}
	// How full the query permit budget is, read when the metric is scraped
	// rather than pushed when a permit changes hands. It is bound here because
	// this is where the coordinator that owns the budget is available.
	if err := recorder.BindQueryPermits(queryPermitOccupancySource(flights)); err != nil {
		return nil, err
	}
	var publisher fleetPublisher
	maintenanceReadings := &maintenanceSource{}
	fleetAPI = withLookbackAPI(fleetAPI, lookbackEngine, lookbackState, readHolds, external.Now)
	readFacts := func() *observability.RuntimeConfigFacts {
		if bundle == nil {
			return nil
		}
		return bundle.runtimeConfig
	}
	cliBinding := cliControlBinding{Rejections: fleetTracker.LocalRejection, Incarnation: incarnation, StreamToken: streamIdentity.Token, Server: viewServer, Metrics: recorder.Gatherer(),
		PublicWindows: fleet.NewPublicWindowsHandler(windowStore, external.Now), RedisFailures: cliRedisFailures(recorder, observer),
		RedisDialRetries: recorder.ObserveDiagnosticRedisDialRetry, AuthEvents: cliAuthEvents(recorder), RosterApplied: recorder.SetCLIRosterApplied,
		Lookback: lookbackEngine, LookbackStanding: lookbackState, ReadHolds: readHolds, Maintenance: maintenanceReadings,
		LinkdSearch: linkdManage, LinkdSource: cfg.PhaseTwo.Linkd.ControlPlane.Source()}
	var closeCLI func() error
	var publicRestricted bool
	var channelBinding *ChannelBinding
	if external.RoleRuntime != nil {
		channelBinding = &ChannelBinding{Native: fleetAPI, Catalog: repository, Progress: progressStore,
			Settings: platformSettings, Control: cliBinding}
		fleetAPI, publicRestricted = external.RoleRuntime.Channel.Handler, external.RoleRuntime.Channel.Restricted
		closeCLI = func() error { return nil }
	} else {
		fleetAPI, closeCLI, publicRestricted = buildPhaseTwoCLI(cfg, fleetAPI, repository, progressStore, platformSettings, readFacts, cliBinding)
	}
	defer func() {
		if resultErr != nil {
			_ = closeCLI()
		}
	}()
	surface := publicSurfaceStandingOf(cfg, publicRestricted)
	surface.warn(logger)
	// The series this replica's Query Groups bind: the tracker's per-Plan
	// counts over the Query Groups this replica runs now, read for the State
	// cache's metric (its budget follows what the groups read a round).
	heldSeries := func() uint64 {
		owned := bundle.ownedQueryGroups()
		held := make(map[string]struct{}, len(owned))
		for _, queryGroup := range owned {
			held[string(queryGroup)] = struct{}{}
		}
		return fleetTracker.SeriesMatchedIn(held, phaseTwoMaxSupportedEvaluationInterval)
	}
	bundle, err = newPhaseTwoWorkerBundle(phaseTwoWorkerBundleDependencies{
		RealtimeHoldings:      realtime.holdings(),
		RealtimeForget:        realtime.forget,
		RealtimeDecodeFailing: realtime.decodeFailing(),
		RealtimeSalt:          realtime.saltReadings(),
		RealtimeMetricFields:  realtime.metricFields(),
		FrozenPlans:           frozen,
		Flights:               flights,
		LiveReserve:           liveReserve,
		Lookback:              lookbackEngine,
		HistoryKeeper:         historyKeeper,
		ReadHolds:             readHolds,
		ActivationBlocked:     repository.ActivationBlockedReading,
		ActivationSkipped:     repository.SkippedTimelinesReading,
		ActivationHeader:      repository.ActivationHeaderReading,
		Config:                cfg, Health: health, Control: control, Ownership: productionOwnership,
		Recorder: recorder, Observer: observer, TargetFlow: targetFlow, Now: external.Now,
		FleetAPI: fleetAPI, PublicSurfaceRestricted: publicRestricted,
		NoDataCloseAPI:        noDataCloseAPIOf(core.NoDataCloses, external.Now),
		DropStateCache:        executionStore.DropStateCacheQueryGroup,
		ForgetOpenAlertMisses: forgetOpenAlertMissesOf(openAlertCopy, episodeGate, fleetTracker.StrategiesFor),
		// The State cache's budget follows what the held Query Groups read
		// a round (014 next9 1), and the cache gives back what the soft
		// limit is passed by (014 next7 3.4).
		SizeStateCache: func() {
			reading := observationMemory.Read()
			past := uint64(0)
			if !reading.LimitUnlimited && reading.HeadroomBytes < 0 {
				past = uint64(-reading.HeadroomBytes)
			}
			executionStore.SizeStateCache(past)
		},
		WriteHandoverLedger:  writeHandoverLedger,
		HoldLookbackHandover: holdLookbackHandover,
		ControlStream:        controlStream, StreamIdentity: streamIdentity, ViewStreamStats: viewServer.Stats, ViewClient: viewClient,
		PublishFleet: func(ctx context.Context) {
			publishRoleControlFacts(ctx, bundle, fleetStore, external.RoleRuntime)
			observationRefresh.publish(ctx)
			publisher.publishOnce(ctx)
			if costRefresh != nil {
				costRefresh.publish(ctx, external.Now(), costSummary.Snapshot())
			}
			// Off the cadence: the warm-up is bounded by a first page's read
			// timeout, and a publish must not wait on it.
			if warm := diagnosisWarmer.Tick(); warm != nil {
				go warm(ctx)
			}
		},
		RunOpenAlerts: func(runCtx context.Context) error {
			if openAlertCopy == nil {
				<-runCtx.Done()
				return nil
			}
			if episodeWriter != nil {
				go episodeWriter.Run(runCtx)
			}
			if episodeGate != nil {
				go episodeGate.Run(runCtx)
			}
			// Without the copy nothing is counted; with it, quiet strategies'
			// counts are let go once a minute.
			go newOpens.Run(runCtx)
			openAlertCopy.Run(runCtx)
			return nil
		},
		RefreshPlatformSettings: platformSettingsRefresher(platformSettings, hostStatus, recorder),
		MeasureStores:           census.measure,
		ApplyObservationWindows: observationWindowApplier{
			store: windowStore, flow: targetFlow, samples: seriesSampler, now: external.Now,
			observe: observationWindowObserver(observer),
		}.applyOnce,
		ProbeControlRedis: func(probeCtx context.Context) error {
			return controlClient.Ping(probeCtx).Err()
		},
		CloseResources: func(shutdownCtx context.Context) error {
			// First: the realtime readers closed, nothing filed after, and the early writer stopped before the
			// events it writes to are shut down.
			realtimeErr := realtime.stop()
			observationMemory.Close()
			stopDiagnosticWriter()
			stopCMDBIndex()
			stopLiveness()
			viewServer.Close()
			eventsClosed = true
			closers := []error{shutdownStep("stop realtime", realtimeErr), shutdownStep("shut down events", events.Shutdown(shutdownCtx)),
				shutdownStep("close cli", closeCLI()), shutdownStep("shut down traces", shutdownTraces(shutdownCtx, traces))}
			if !runtimeClientIsSource {
				closers = append(closers, closeStep("close runtime client", runtimeClient.Close()))
			}
			if cmdbClientOwned {
				closers = append(closers, closeStep("close cmdb client", cmdbClient.Close()))
			}
			if dynamicConfigClientOwned {
				closers = append(closers, closeStep("close dynamic config client", dynamicConfigClient.Close()))
			}
			if closeSpaceRoute != nil {
				closers = append(closers, closeStep("close space route client", closeSpaceRoute()))
			}
			if targetGroupClientOwned {
				closers = append(closers, closeStep("close target group client", targetGroupClient.Close()))
			}
			return errors.Join(append(closers, closeLegacyClients())...)
		},
	})
	if err != nil {
		return nil, err
	}
	bundle.addressDiffers = addressDiffers
	// The series this replica's Query Groups bind, for the State cache's
	// budget to be read against: the tracker's per-Plan counts over the Query
	// Groups this replica runs now, at scrape time.
	recorder.SetStateSeriesHeldSource(heldSeries)
	lookbackOwner.bind(bundle)
	// A Slot a supplement or maintenance turned away from its flight runs as
	// soon as the hold ends, not at its next turn.
	flights.OnTurnedAwayReleased(bundle.noticeFlightReleased)
	bundle.workerPorts = workerPorts
	bundle.coordinator = coordinator
	bundle.retained = func() (uint64, time.Duration, uint64) {
		high, window := worker.RetainedHigh(coordinator)
		return high, window, worker.RetainedShare(coordinator)
	}
	// Bound once the bundle holds its coordinator: the early writer judges by it, and the runtime sizes a group's
	// share from it.
	if err := realtime.start(bundle, evaluator, events, recorder); err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, realtime.stop())
		}
	}()
	bundle.cmdbIndex, bundle.targetGroups = cmdbIndex, groupStore
	// The link's close by filter, where its control plane is named: the
	// inactive and scope closes send through it, and the control leader's
	// absent and edit closes decide through it.
	filterCloser, err := newFilterCloser(cfg, linkdManage, redisForCaller(runtimeClient, redisfailure.CallerLinkd), external.Now, recorder, logger)
	if err != nil {
		return nil, err
	}
	route := newFilterRoute(cfg, filterCloser)
	maintenance := &effectiveMaintenance{bundle: bundle, catalog: catalog, capacity: linkdBudget, legacy: legacyTime.Provider(),
		legacyCache: legacyTime, filter: route, logger: logger}
	bundle.dependencies.RunEffectiveTime = maintenance.run
	maintenanceReadings.bind(maintenance)
	bundle.maintenance = maintenanceReadings
	bindTargetScopeClose(bundle, scopeClose, openAlertCopy, route, recorder)
	activeCopyFacts := withTargetScopeClose(activeCopyFactsSource(openAlertCopy), scopeClose)
	// The control leader's difference against the strategies that no longer
	// exist. It runs on every replica's loop and does nothing on a follower;
	// the leader check is inside the round, so a failover needs no wiring of
	// its own. It exists only with the link's control plane: the difference
	// is the strategies the link's search finds alerts of minus the
	// snapshot, and a deployment without it can neither find nor close them.
	if absentCloseWired(cfg, route != nil) {
		absentClose := newAbsentStrategyCloseOf(bundle, core, route)
		absentClose.documents, _ = strategySource.(controlplane.StrategyDocumentPresence)
		absentClose.logger = logger
		if statement, ok := strategySource.(controlplane.PublicationStatementSource); ok {
			absentClose.statementKey = statement.PublicationStatementKey()
		}
		// The writer's departure marks (the fast path) where the source keeps
		// them, and the candidates kept across terms under the Control
		// Leader's lease where the ownership store can fence a hash.
		absentClose.marks, _ = strategySource.(departedMarkReader)
		if ownershipStore != nil && productionOwnership != nil {
			absentClose.memory = &redisAbsentMemory{store: ownershipStore, fence: productionOwnership}
		}
		absentClose.edits = newEditStrategyClose(bundle, reconciler, route)
		recorder.SetEditCloseSource(absentClose.edits.Stats)
		// The leader's close of each strategy's alerts outside its current
		// targets, on its start and on each change of the scope.
		absentClose.scopes = newStrategyScopeClose(bundle, reconciler, targetResolver, route)
		recorder.SetStrategyScopeCloseSource(scopeCloseOutcomes, absentClose.scopes.Stats)
		absentPage.bind(absentClose)
		bundle.dependencies.RunAbsentClose = absentClose.run
		recorder.SetAbsentCloseSource(absentClose.Stats, absentClose.RoundsOf, absentClose.Difference)
	}
	recorder.SetEffectiveCloseSource(maintenance.Stats)
	// The walk's counts, from the same published facts the verdict page reads.
	//
	// None of them were on /metrics, so the one signal that says this replica
	// stopped covering its objects -- truncated climbing while completed does
	// not -- could not be alerted on, and the only count that answers "was
	// anything turned away for lack of a place" could be read only by a person
	// opening a page. Bound to rotationFacts rather than counted a second time
	// here, so the metric and the page cannot disagree about one walk.
	recorder.SetDispatchRotationSource(func() *metric.DispatchRotationCounts {
		facts := bundle.rotationFacts()
		if facts == nil {
			return nil
		}
		return &metric.DispatchRotationCounts{
			Completed: facts.Completed, Truncated: facts.Truncated,
			Offered: facts.Offered, Queued: facts.Queued,
			DeferredQueueFull: facts.DeferredQueueFull,
			DeferredNotBetter: facts.DeferredNotBetter,
		}
	})
	// The view this Worker holds by content, summed over what it owns right
	// now. Bound after the bundle exists for the same reason as the fleet
	// snapshot below: only the bundle knows the owned set, and the view is
	// defined over it, not over what the object cache happens to retain.
	recorder.SetLocalViewSource(func() metric.LocalViewCounts {
		view := repository.LocalView(bundle.ownedQueryGroups())
		return metric.LocalViewCounts{QueryGroups: view.QueryGroups, ObjectBytes: view.ObjectBytes, OutputContextBytes: view.OutputContextBytes}
	})
	// Bound after the bundle exists: the snapshot reports what this replica
	// currently owns, which only the bundle knows.
	var pooled *pooledStrategies
	if catalog != nil {
		// The catalog the Runners read their frozen schedules from.
		pooled = newPooledStrategies(catalog)
	}
	publisher = fleetPublisher{
		tracker: fleetTracker, store: fleetStore, replica: cfg.PhaseTwo.Worker.ID,
		owned: bundle.ownedQueryGroups, now: external.Now, contentScope: bundle.ownedContentScope, pooled: pooled,
		// Captured once, here, rather than read per publish. It is the ceiling
		// on every duration this replica reports, and a ceiling that moves is
		// not one.
		startedAt: external.Now(),
		// The same three facts the recorder puts on build_info, so the page and
		// the metric cannot name different builds for one process.
		build:   fleetBuildFacts(recorder.Build()),
		observe: publishOutcomeObserver(observer),
		// What survived the restart is read back rather than re-learned. The
		// staleness bound is the deployment's own replay age: past it a Slot
		// that cannot complete has already been promised an end, so a Progress
		// cursor older than that describes an object that stopped rather than
		// one between rounds.
		capacity:  capacitySnapshotSource(flights, cfg, rejectionTally, bundle.rotationFacts, seriesPullTally, bundle.shaper.facts),
		flow:      flowFactsSource(recorder, cfg.EffectiveRoles()),
		readEarly: lookbackReadEarly(lookbackEngine, readHolds), lateSeries: lookbackLateSeries(lookbackEngine, readHolds),
		lookbackLate: lookbackLateRungs(lookbackEngine), lookbackUncovered: lookbackUncovered(lookbackEngine),
		historyStore: historyStoreFacts(historyKeeper),
		queryParts:   queryPartsFacts(queryClient.PartsReadings),
		seriesPlans:  realtime.seriesPlans,
		readHolds:    readHolds.fleetFacts,
		holdOf:       readHolds.holdOf, onOverdue: overdueEpisodeObserver(logger, recorder),
		onRestoreUnread: recorder.FleetRestoreUnread,
		applied:         repository.AppliedActivationRevision,
		// The due index is the only thing that knows an object was passed over
		// rather than evaluated. It lives on the bundle precisely so a reader
		// outside the dispatch loop can ask it.
		overdue:  bundle.ensureDueIndex(),
		schedule: bundle.ensureDueIndex(),
		// The census just taken, as the series the trends chart late objects
		// from: the same counts the snapshot carries, at the same instant.
		scheduleObjects: recorder.SetScheduleObjects,
		strategies:      fleetTracker.StrategiesFor,
		// Whether anything can be parked at all, from the same bundle. The
		// overdue count above is only readable next to this: on a build that
		// suppresses nothing it can only be zero.
		dispatch:            bundle.dispatchSuppressionFacts,
		addressDiffers:      addressDiffers.Latest,
		effectiveTimeUnread: legacyTime.Unread,
		restore:             progressRestoreSource(progressStore, observationAdmit(observationMemory, memoryline.ConsumerFleetRestore)),
		staleAfter:          stallAfter,
		restoreBudget:       fleetRestoreBudgetPerPublish,
		activeCopy:          activeCopyFacts,
		controlSource:       bundle.controlSourceFleetFacts,
		platformSettings:    platformSettingsFactsSource(platformSettings, external.Now),
		publicSurface:       surface,
		activation:          bundle.activationFleetFacts,
		activationHeader:    bundle.activationHeaderFleetFacts,
		rebalance:           bundle.rebalanceFleetFacts,
		assignmentScope:     bundle.assignmentScopeFleetFacts,
		assignmentSweep:     bundle.assignmentSweepFleetFacts,
		leaderRound:         bundle.leaderRoundFleetFacts,
		viewStream:          viewStreamFleetFacts(bundle.dependencies.ViewStreamStats, external.Now),
		source:              bundle.sourceFleetFacts,
		endpoints: withCMDBTenants(withTargetGroups(endpointFactsSource(cfg, sharing, recorder, cmdbIndex.Default(), platformSettings,
			bundle.sourceFleetFacts, events.State, external.Now), groupStore, external.Now), cmdbIndex, scopeGroups, external.Now),
		onTargetTransitions: targetTransitionLines(logger, external.Now),
		// The same snapshot the readiness endpoint serves, so the fleet and
		// the probe cannot disagree about one replica.
		readiness: readinessFactsSource(health),
		// The same set the registration names its declines from.
		declines: bundle.declineFleetFacts,
		// The same word the reconciler above was configured with.
		outputProtocol: fleetOutputProtocolFacts(cfg),
		// The same facts the runtime profile reports, from the same
		// functions the Slot source and admission are assembled with.
		retention: fleetRetentionFacts(cfg),
		// The export built above, on or off.
		tracing: tracingFacts,
		// The coordinator that owns the pool the retained gauge reads.
		retainedHolders: retainedHolderFacts(coordinator, fleetTracker.StrategiesFor),
		// The realtime input's holdings and readers, nil on a worker reading none.
		realtimeWorker: realtime.fleetFacts(),
	}
	// The heartbeat reports the same acknowledgement and occupancy the fleet
	// snapshot publishes, from the same sources.
	observationRefresh.owned = bundle.ownedLeases
	workerCosts.boundByOwned(bundle.ownedQueryGroups)
	bundle.workerCosts = workerCosts
	bundle.applied = publisher.applied
	bundle.capacity = publisher.capacity
	bundle.fleetTracker = fleetTracker
	// Where an object stands in its cycle, for the object detail: from the
	// due index the publisher puts on every listed row, so a healthy object,
	// which no column lists, reads its next Slot the same way.
	fleetService.SetLocalWake(bundle.ensureDueIndex().WakeOf)
	// The first attempt runs now, so a broker that answers is open before the
	// worker registers, as it always was; one that does not leaves the sink
	// retrying and the bundle told, which is what keeps this replica out of
	// the ready set until it can publish.
	bundle.askOutputAgain = events.AskAgain
	events.SetOnChange(bundle.outputSinkChanged)
	events.Start()
	if channelBinding != nil {
		external.RoleRuntime.Channel.Bind(*channelBinding)
	}
	return bundle, nil
}

// publishOutcomeObserver reports whether this replica is still contributing to
// the aggregated view.
//
// A replica whose publish keeps failing disappears from that view, and the
// aggregate can then say only that a replica is missing. Missing and failing to
// publish call for different actions, and nothing else in the process can tell
// them apart, because the evidence that would distinguish them is precisely the
// write that failed.
//
// Only transitions are reported, matching the registration renewal: a Redis
// outage lasting an hour is one fact, not one per reconcile tick. The observer
// runs on the single publishing goroutine, so the transition flag needs no lock.
// observationWindowObserver reports what this replica actually observes.
//
// Only changes are reported, because the applier runs on every reconcile tick
// and a steady selection is one fact, not one per tick. A shortfall repeats,
// though: while windows are being dropped for want of budget, every tick says
// so, because the person waiting on that window has no other way to find out.
func observationWindowObserver(observer observability.Observer) func(int, int, int, error) {
	applied, requested, failing := -1, -1, false
	return func(nowApplied, nowRequested, dropped int, err error) {
		switch {
		case err != nil:
			failing = true
			observeRuntime(context.Background(), observer, observability.Observation{
				Component: observability.ComponentRuntime, Stage: observability.StageObservationWindow,
				Result: observability.ResultFailed, Err: err,
			})
		case dropped > 0:
			failing = false
			applied, requested = nowApplied, nowRequested
			observeRuntime(context.Background(), observer, observability.Observation{
				Component: observability.ComponentRuntime, Stage: observability.StageObservationWindow,
				Result: observability.ResultDegraded,
				Err:    fmt.Errorf("observation windows exceed the diagnostic budget: %d of %d requested objects are not observed", dropped, nowRequested),
			})
		case failing || nowApplied != applied || nowRequested != requested:
			failing = false
			applied, requested = nowApplied, nowRequested
			observeRuntime(context.Background(), observer, observability.Observation{
				Component: observability.ComponentRuntime, Stage: observability.StageObservationWindow,
				Result: observability.Result(observability.ResultSuccess),
			})
		}
	}
}

func publishOutcomeObserver(observer observability.Observer) func(error) {
	failing := false
	return func(err error) {
		switch {
		case err != nil:
			failing = true
			observeRuntime(context.Background(), observer, observability.Observation{
				Component: observability.ComponentRuntime, Stage: observability.StageFleetSnapshotPublish,
				Result: observability.ResultFailed, Err: err,
			})
		case failing:
			failing = false
			observeRuntime(context.Background(), observer, observability.Observation{
				Component: observability.ComponentRuntime, Stage: observability.StageFleetSnapshotPublish,
				Result: observability.ResultResumed,
			})
		}
	}
}

// newProductionOwnershipStore is the ownership store a production process
// leads and works through. A named step, so the owner epoch retention its
// sweep depends on is wiring a test runs.
func newProductionOwnershipStore(cfg config.Config, client redis.UniversalClient) (*ownership.RedisStore, error) {
	store, err := ownership.NewRedisStoreWithClient(client, productionPhaseTwoPrefix(cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		return nil, err
	}
	if err := store.ConfigureEpochRetention(phaseTwoOwnerEpochRetention(cfg)); err != nil {
		return nil, err
	}
	if err := store.ConfigureLeaseTTL(cfg.PhaseTwo.Ownership.LeaseTTL.Duration()); err != nil {
		return nil, err
	}
	return store, nil
}

// phaseTwoOwnerEpochRetention is how long a retired Query Group's owner
// epoch outlives the sweep that reclaims its Assignment record. 02 section
// 6.3 rule 7 keeps it at least until the retirement recovery period ends:
// the draining termination window, past which none of the Query Group's
// Slots can execute. The pool record is ordered by owner epoch and
// outlives its last write by queryCooldownRecordTTL, far longer. That write
// came from an owner of the earlier life, and the sweep reclaims only once
// no lease is live, so an epoch kept this long after the sweep outlives the
// record: the owner that brings the Query Group back can write its own.
func phaseTwoOwnerEpochRetention(cfg config.Config) time.Duration {
	return maxDuration(controlplane.DrainingTerminationWindow(cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration()), queryCooldownRecordTTL)
}

func phaseTwoPostRecoveryTerminalDelay(cfg config.Config) time.Duration {
	takeover := maxDuration(cfg.PhaseTwo.Worker.RegistrationTTL.Duration(), cfg.PhaseTwo.Ownership.LeaseTTL.Duration()) +
		cfg.PhaseTwo.Control.ReconcileInterval.Duration() + cfg.PhaseTwo.Scheduler.TickInterval.Duration()
	drain := cfg.ShutdownTimeout.Duration() + cfg.PhaseTwo.Ownership.LeaseTTL.Duration() +
		cfg.PhaseTwo.Control.ReconcileInterval.Duration() + cfg.PhaseTwo.Scheduler.TickInterval.Duration()
	terminal := maxDuration(cfg.PhaseTwo.Scheduler.TickInterval.Duration()+cfg.PhaseTwo.Control.ReconcileInterval.Duration(), takeover, drain)
	safety := maxDuration(cfg.PhaseTwo.Control.RefreshInterval.Duration(), cfg.PhaseTwo.Ownership.LeaseRenewInterval.Duration(),
		cfg.PhaseTwo.Worker.RegistrationRenewInterval.Duration(), cfg.PhaseTwo.Scheduler.RetryMaxDelay.Duration())
	return terminal + safety
}

func phaseTwoPublicationDelayAllowance(cfg config.Config) time.Duration {
	return cfg.PhaseTwo.Ownership.ControlLeaderTTL.Duration() + 2*cfg.PhaseTwo.Control.RefreshInterval.Duration()
}

// phaseTwoMaxSupportedEvaluationInterval is the cadence the catalog keys other
// than content -- manifests, timelines, the active set -- are kept for. It is
// no longer the longest cadence a Plan may have: a Plan evaluated every sixty
// hours reads its content by digest when its Slot completes, and the content
// objects are kept for as long as the publication's longest Plan needs
// (Catalog.ObjectRetention, bounded by phaseTwoObjectRetentionLimit). It was
// the only bound once, and it refused a sixty-hour strategy for a retention
// the deployment could have given it at the cost of a few megabytes, where
// stretching every catalog key would have cost a quarter of a gigabyte in
// manifests alone.
const phaseTwoMaxSupportedEvaluationInterval = 24 * time.Hour

// phaseTwoCatalogRetention is how long published Catalogs are kept: long
// enough for the longest cadence the deployment supports, never shorter than
// the configured floor.
//
// It is derived and not configured because the number is not an opinion.
// It was a 24 hour constant, and a single strategy evaluated once a day
// needed 24h13m -- thirteen minutes more than the constant -- so every
// Catalog build was refused, for every strategy, and the deployment ran on
// the last good Catalog while reporting healthy. A constant chosen to clear
// today's longest strategy would be the same defect waiting for tomorrow's.
func phaseTwoCatalogRetention(cfg config.Config) time.Duration {
	supported := phaseTwoMaxSupportedEvaluationInterval - cfg.PhaseTwo.Access.DownstreamExecutionReserve.Duration()
	return maxDuration(cfg.PhaseTwo.Control.CatalogTTL.Duration(), phaseTwoSnapshotMinimumRetention(cfg, supported))
}

// phaseTwoObjectRetentionLimit is the longest a Plan's content is kept for
// it: the state store's own ceiling on how long a series' state may live. A
// Plan whose frozen Slot would need its content past it could not keep its
// state across one of its own periods either, so it is refused by name here
// rather than admitted to run on state that expires between its rounds. Never
// below the catalog retention, which every Plan up to a day's cadence needs.
func phaseTwoObjectRetentionLimit(cfg config.Config) time.Duration {
	return maxDuration(cfg.Redis.MaxTTL.Duration(), phaseTwoCatalogRetention(cfg))
}

func phaseTwoSnapshotMinimumRetention(cfg config.Config, queryDeadlineOffset time.Duration) time.Duration {
	return phaseTwoPublicationDelayAllowance(cfg) + queryDeadlineOffset +
		cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration() + phaseTwoPostRecoveryTerminalDelay(cfg)
}

// phaseTwoCatalogRetentionAdmission withholds the Plans this deployment cannot
// serve and publishes the rest.
//
// Two conditions, both of them properties of one Plan: a completion offset that
// does not clear the downstream execution reserve, which leaves the Plan with
// no time to query in; and a Plan whose recovery contract needs a Snapshot kept
// longer than the deployment's Catalog retention, which would let a Slot be
// replayed after the content it names is gone.
//
// Both used to refuse the whole Catalog. One strategy asking for sixty hours of
// retention stopped every strategy in the deployment from publishing, every
// round, for as long as it existed -- the fleet went stale, no cutover was
// attempted, nothing was written, and the account of it was one sentence naming
// a strategy nobody had touched. The retention is the deployment's capacity and
// does not follow a Plan; a Plan that asks for more than there is, is the Plan
// that cannot run.
//
// A Plan's retention need is met up to phaseTwoObjectRetentionLimit by keeping
// its content longer, and only a Plan past that limit is withheld, with both
// numbers named. The limit is the state store's own ceiling, so the action is
// the strategy's -- a shorter cadence -- and not a deployment parameter.
func phaseTwoCatalogRetentionAdmission(cfg config.Config) controlplane.CatalogAdmission {
	return func(catalog controlplane.Catalog) (controlplane.Catalog, error) {
		reserve := cfg.PhaseTwo.Access.DownstreamExecutionReserve.Duration()
		retention := phaseTwoCatalogRetention(cfg)
		limit := phaseTwoObjectRetentionLimit(cfg)
		// The longest any accepted Plan's frozen Slot may still read its
		// content, which is what the content objects are then kept for.
		objectRetention := retention
		// One record per withheld source, in the order they were met, because
		// the dispositions are a partition: every object counted once. The
		// compiler has already recorded an ACCEPTED for each source it
		// compiled, so a withheld source's record replaces that one rather
		// than joining it -- appending both would count the object twice, put
		// it in two partitions at once, and leave the ACCEPTED total unmoved
		// while the strategy stopped running.
		withheld := map[string]controlplane.ObjectDisposition{}
		order := make([]string, 0)
		withhold := func(plan controlplane.FrozenPlan, reason, detail string) {
			if _, already := withheld[plan.Identity.StrategyID]; already {
				// A source with several Plans is still one object. The first
				// reason met is the one reported; the rest are the same
				// verdict about the same strategy.
				return
			}
			order = append(order, plan.Identity.StrategyID)
			withheld[plan.Identity.StrategyID] = controlplane.ObjectDisposition{
				SourceID: plan.Identity.StrategyID, Scope: "PLAN",
				Disposition: controlplane.DispositionUnsupported, Reason: reason, FieldPath: detail,
			}
		}

		groups := make([]controlplane.QueryGroup, 0, len(catalog.QueryGroups))
		for _, group := range catalog.QueryGroups {
			kept := make([]controlplane.FrozenPlan, 0, len(group.Plans))
			for _, plan := range group.Plans {
				completion := time.Duration(plan.ScheduleSpec.CompletionOffsetSeconds()) * time.Second
				offset := completion - reserve
				if offset <= 0 {
					withhold(plan, contract.ReasonCompletionOffsetBelowReserve,
						fmt.Sprintf("completion_offset=%s downstream_execution_reserve=%s", completion, reserve))
					continue
				}
				required := phaseTwoSnapshotMinimumRetention(cfg, offset)
				if required > limit {
					withhold(plan, contract.ReasonSnapshotRetentionInsufficient,
						fmt.Sprintf("required_retention=%s retention_limit=%s", required, limit))
					continue
				}
				objectRetention = maxDuration(objectRetention, required)
				kept = append(kept, plan)
			}
			if len(kept) == 0 {
				// Every Plan of this Query Group was withheld, so the group has
				// nothing to execute. Publishing it empty would put a Query
				// Group on the fleet that no worker can do anything with.
				continue
			}
			group.Plans = kept
			groups = append(groups, group)
		}
		catalog.QueryGroups = groups
		catalog.ObjectRetention = objectRetention
		if len(withheld) == 0 {
			return catalog, nil
		}
		dispositions := make([]controlplane.ObjectDisposition, 0, len(catalog.Dispositions)+len(withheld))
		for _, disposition := range catalog.Dispositions {
			if _, replaced := withheld[disposition.SourceID]; replaced && disposition.Scope == "PLAN" {
				continue
			}
			dispositions = append(dispositions, disposition)
		}
		for _, sourceID := range order {
			dispositions = append(dispositions, withheld[sourceID])
		}
		catalog.Dispositions = dispositions
		return catalog, nil
	}
}

func maxDuration(values ...time.Duration) time.Duration {
	var maximum time.Duration
	for _, value := range values {
		if value > maximum {
			maximum = value
		}
	}
	return maximum
}

// activeCopyFactsSource is what this replica publishes about its copy.
// forgetOpenAlertMissesOf lets go of copy's misses for the strategies a
// Query Group's rounds named here (strategiesFor), when this process lets
// it go, and has the record of what is open of them (episodes) read again
// should it come back; nil without a copy.
func forgetOpenAlertMissesOf(copy *activecopy.Copy, episodes *openepisodes.Gate, strategiesFor func(string) []fleet.StrategyRef) func(execution.QueryGroupIdentity) {
	if copy == nil || strategiesFor == nil {
		return nil
	}
	return func(queryGroup execution.QueryGroupIdentity) {
		strategies := strategiesFor(string(queryGroup))
		ids := make([]string, 0, len(strategies))
		for _, strategy := range strategies {
			ids = append(ids, strategy.StrategyID)
		}
		copy.ForgetMisses(ids)
		episodes.LetGo(string(queryGroup))
	}
}

func activeCopyFactsSource(copy *activecopy.Copy) func() *fleet.ActiveCopyFacts {
	return func() *fleet.ActiveCopyFacts {
		stats := copy.Stats()
		facts := &fleet.ActiveCopyFacts{Configured: copy != nil, Known: stats.Known, Queued: stats.Queued, Unsupported: stats.Unsupported,
			Answers: make(map[string]uint64, len(stats.Answers)), Outcomes: stats.Outcomes}
		for answer, n := range stats.Answers {
			facts.Answers[string(answer)] = n
		}
		if copy != nil {
			held := &fleet.RecoveriesHeldFacts{Held: stats.Held.Held, Again: stats.Held.Again, LinkActive: stats.Held.AgainOpen,
				OldestSeconds: int64(stats.Held.AgainOldest / time.Second)}
			for _, sample := range stats.Held.Samples {
				held.Samples = append(held.Samples, fleet.RecoveriesHeldSample{TenantID: sample.TenantID, StrategyID: sample.StrategyID,
					Fingerprint: sample.Fingerprint, Since: sample.Since.UTC(), Rounds: sample.Rounds, LinkActive: sample.Open})
			}
			facts.RecoveriesHeld = held
		}
		return facts
	}
}

func productionPhaseTwoPrefix(prefix, component string) string {
	return prefix + ":phase-two:" + component
}

// phaseTwoWorkerEligibility is which workers the Leader may place on: every
// worker of the expected compatibility, a realtime Query Group only on one
// that reads realtime input (realtimePlacement), narrowed by placement when a
// test injects one. With neither it is the compatibility alone, as it always
// was.
func phaseTwoWorkerEligibility(expected ownership.WorkerCompatibility, realtime *realtimePlacement,
	placement scheduler.WorkerEligibility) (scheduler.WorkerEligibility, error) {
	compatible, err := scheduler.NewStaticWorkerEligibility(expected)
	if err != nil {
		return nil, err
	}
	var realtimeEligibility scheduler.WorkerEligibility
	if realtime != nil {
		realtimeEligibility = realtime
	}
	return scheduler.AllEligible(compatible, realtimeEligibility, placement), nil
}

func phaseTwoUQLimits(cfg config.Config) accessuq.Limits {
	// An answer is decoded series by series, so it is bounded by its series:
	// each at most the pool, and at most the per-series default. There is no
	// bound on the whole body - it holds no memory, and a byte cap on it
	// would refuse a Query Group the pool can hold. The counts are what the
	// pool can hold at the smallest a series and a record encode; they stop
	// only an answer whose counting has gone wrong.
	pool := cfg.PhaseTwo.Coordinator.MaxRetainedBytes
	maximumSeries := int64(min(pool, uint64(accessuq.DefaultLimits().MaxSeriesBytes)))
	return accessuq.Limits{
		MaxSeriesBytes: max(maximumSeries, 1),
		MaxSeries:      max(pool/config.MinimumSeriesBytes, 1), MaxRecords: max(pool/config.MinimumRecordBytes, 1),
	}
}

func phaseTwoProductionBudgetsFitPlatform(cfg config.Config) bool {
	return cfg.PhaseTwo.Coordinator.MaxRetainedBytes <= math.MaxInt64
}

// businessAttributionLookups is what a global business Plan's events are
// attributed through: the host business and the published cluster and
// namespace mappings, all answered from the one CMDB index lookup, so a host,
// a cluster and a namespace are never attributed from two snapshots - the
// index of the event's tenant.
func businessAttributionLookups(index *cmdbcache.HostBusinessLookup) admission.BusinessLookups {
	lookups := admission.BusinessLookups{Hosts: index, Clusters: index, Namespaces: index, Addresses: index}
	lookups.Tenant = func(tenant string) admission.BusinessLookups {
		bound := index.ForTenant(tenant)
		return admission.BusinessLookups{Hosts: bound, Clusters: bound, Namespaces: bound, Addresses: bound}
	}
	return lookups
}

// tenantHostLookup is the host lookup as the worker's port: each tenant's
// Plans are answered from that tenant's index (execution.TenantHostBusiness).
type tenantHostLookup struct{ *cmdbcache.HostBusinessLookup }

func (lookup tenantHostLookup) ForTenant(tenant string) execution.HostBusiness {
	return lookup.HostBusinessLookup.ForTenant(tenant)
}

// controlLeaderSteppedDown is what losing the Control Leader authority takes
// with it: the catalog memory the strategy directory and the strategy
// lookups answer from, at once rather than at this process's next follower
// tick - a former Leader answered from its old term until then - and the
// readings that belong to the role.
func controlLeaderSteppedDown(reconciler interface{ StepDown() }, recorder *metric.Recorder) func() {
	return func() {
		reconciler.StepDown()
		recorder.ControlLeaderStepDown()
	}
}

// traceShutdownBound is how long shutdown waits for the span export to send
// what it has queued: a part of the shutdown, so a collector that does not
// answer costs the spans and not the process's exit.
const traceShutdownBound = 3 * time.Second

func shutdownTraces(ctx context.Context, traces *tracing.Exporter) error {
	ctx, cancel := context.WithTimeout(ctx, traceShutdownBound)
	defer cancel()
	return traces.Shutdown(ctx)
}

// planCarriesReadResult is the plan carries read counter's result for a read's
// error, the same split the object detail names in plan_carries_unavailable.
func planCarriesReadResult(err error) string {
	switch {
	case err == nil:
		return "read"
	case errors.Is(err, controlplane.ErrScheduleUnavailable):
		return "no_open_segment"
	default:
		return "failed"
	}
}

// listenStoreCalls hands the tracker the replica's own store calls failing,
// as the Redis call hooks name them: a span given up while they were is the
// store outage's even when its object's rounds never named the store. The
// tracker keeps only the jobs whose data is this deployment's
// (fleet.StoreOwnCallers).
func listenStoreCalls(recorder *metric.Recorder, tracker *fleet.Tracker) {
	recorder.OnRedisCallerFailure(func(caller, reason string, at time.Time) {
		tracker.ObserveStoreCall(fleet.StoreCallFailure{Caller: caller, Reason: reason, At: at})
	})
}

// phaseTwoProvisionalBudget is the Slot coordinator's budget under cfg.
func phaseTwoProvisionalBudget(cfg config.Config) worker.ProvisionalBudget {
	return worker.ProvisionalBudget{
		MaxSeries: cfg.PhaseTwo.Coordinator.MaxSeries, MaxRetainedBytes: cfg.PhaseTwo.Coordinator.MaxRetainedBytes,
		MaxStateMutations: cfg.PhaseTwo.Coordinator.MaxStateMutations, MaxEvents: cfg.PhaseTwo.Coordinator.MaxEvents,
		MaxGapMutations: cfg.PhaseTwo.Coordinator.MaxGapMutations, StoreMaxItems: uint64(cfg.Limits.Store.MaxKeysPerBatch),
		QueryPermits: cfg.PhaseTwo.Scheduler.ProcessQueryPermits, PieceSeriesPlansCap: cfg.PhaseTwo.RealtimeInput.PieceSeriesPlansCap,
	}
}

// saltSwitchoverReadInterval is how often a worker reads the tables' salt switchovers again: well inside the publishing
// round a switchover's from is written ahead of its table's salt change by (016 section 5.7).
const saltSwitchoverReadInterval = 10 * time.Second

// saltSwitchoverLogStage is the stage the worker's warning line of a salt switchover record it refused is written under.
const saltSwitchoverLogStage = "salt_switchover_read"

// saltSwitchoverWarnInterval is how often a table whose record is refused read after read is named again: the counter
// counts every read, and the line need only say which table, not once a read interval for as long as it stays so.
const saltSwitchoverWarnInterval = 10 * time.Minute

// saltSwitchoverSkipStage is the stage the worker's line of a round skipped for a salt switchover is written under.
const saltSwitchoverSkipStage = "salt_switchover_skip"

// saltSwitchoverSkipInterval is how often a switchover of a table that skips round after round is named again: the
// counter counts every round, and the line need only say which table and switchover skip them and what read crossed it.
const saltSwitchoverSkipInterval = 10 * time.Minute

// saltSwitchoverSkipLogger names on an info line each round skipped for a salt switchover - the table, the switchover,
// the seconds the read spans, the Plan and the round - once a skip interval for each switchover of a table.
func saltSwitchoverSkipLogger(logger *observability.Logger, now func() time.Time) func(saltswitch.Skip) {
	var mu sync.Mutex
	named := map[string]time.Time{}
	return func(skip saltswitch.Skip) {
		if logger == nil {
			return
		}
		key := skip.Table + "|" + strconv.FormatInt(skip.Switchover.From, 10)
		at := now()
		mu.Lock()
		last, seen := named[key]
		if seen && at.Sub(last) < saltSwitchoverSkipInterval {
			mu.Unlock()
			return
		}
		named[key] = at
		mu.Unlock()
		logger.InfoEvent(saltSwitchoverSkipStage, skip.Result, 0, slog.String("table", skip.Table),
			slog.String("kind", skip.Switchover.Kind), slog.Int64("from", skip.Switchover.From),
			slog.Int64("to", skip.Switchover.To), slog.Bool("applied", skip.Switchover.Applied),
			slog.Int64("read_start", skip.ReadStart), slog.Int64("read_end", skip.ReadEnd),
			slog.Int64("evaluation_time", int64(skip.EvaluationTime)), slog.String("tenant", skip.Plan.TenantID),
			slog.String("bk_biz_id", skip.Plan.BusinessID), slog.String("strategy_id", skip.Plan.StrategyID))
	}
}

// saltSwitchoverReadObserver counts what each read of the salt switchovers came to, and names on a warning line each
// table whose record, or an entry of it, it refused, once a warning interval. The reader calls it under its lock.
func saltSwitchoverReadObserver(recorder *metric.Recorder, logger *observability.Logger, now func() time.Time,
) func(result, table string) {
	warned := map[string]time.Time{}
	return func(result, table string) {
		recorder.ObserveSaltSwitchoverRead(result)
		if result != saltswitch.RecordMalformed || logger == nil {
			return
		}
		at := now()
		if last, named := warned[table]; named && at.Sub(last) < saltSwitchoverWarnInterval {
			return
		}
		warned[table] = at
		logger.WarnEvent(saltSwitchoverLogStage, result, 0, slog.String("table", table))
	}
}
