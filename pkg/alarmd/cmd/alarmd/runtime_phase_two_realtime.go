// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// realtimeClientID is the Kafka client id a Worker reads realtime input under: alarmd's and the Worker's, so a
// broker's connections say whose they are.
func realtimeClientID(workerID string) string { return "alarmd-realtime-" + workerID }

// realtimeCluster is a configured realtime input cluster as realtimeinput reaches it.
func realtimeCluster(name string, cluster *config.KafkaClusterConfig) realtimeinput.Cluster {
	return realtimeinput.Cluster{Name: name, Brokers: append([]string(nil), cluster.Brokers...), Security: cluster.Security()}
}

// realtimeClusters is the Worker's realtime input clusters by name, each refused at start as its client would be
// configured (realtimeinput.ClientConfig), not at the first group held on it.
func realtimeClusters(input config.RealtimeInputConfig, clientID string) (map[string]realtimeinput.Cluster, error) {
	clusters := make(map[string]realtimeinput.Cluster, len(input.Clusters))
	for _, name := range input.Names() {
		cluster := realtimeCluster(name, input.Clusters[name])
		if _, err := realtimeinput.ClientConfig(cluster, clientID); err != nil {
			return nil, err
		}
		clusters[name] = cluster
	}
	return clusters, nil
}

// realtimeReaders opens the shared readers and the catch-ups of the Worker's clusters (realtimeruntime's OpenReader
// and OpenCatchUp); a cluster it is not configured with opens none, refused as the runtime refuses it.
type realtimeReaders struct {
	clusters map[string]realtimeinput.Cluster
	clientID string
	counts   *realtimeinput.Counts
}

func (readers realtimeReaders) cluster(name string) (realtimeinput.Cluster, error) {
	cluster, ok := readers.clusters[name]
	if !ok {
		return realtimeinput.Cluster{}, fmt.Errorf("%w: %q", realtimeruntime.ErrClusterUnconfigured, name)
	}
	return cluster, nil
}

func (readers realtimeReaders) open(name, topic string, from func() time.Time, decode realtimeinput.Decoder,
	handle func(realtimeinput.Message)) (realtimeruntime.TopicReader, error) {
	cluster, err := readers.cluster(name)
	if err != nil {
		return nil, err
	}
	return realtimeinput.NewReaderDecoding(cluster, readers.clientID, topic, from, decode, handle, readers.counts)
}

func (readers realtimeReaders) catchUp(name, topic string, from time.Time, stops map[int32]realtimeinput.Position,
	decode realtimeinput.Decoder, handle func(realtimeinput.Message)) (realtimeruntime.CatchUpReader, error) {
	cluster, err := readers.cluster(name)
	if err != nil {
		return nil, err
	}
	return realtimeinput.NewCatchUpDecoding(cluster, readers.clientID, topic, from, stops, decode, handle, readers.counts)
}

// noRealtimeProgress is the progress of a Worker reading no realtime input: no topic read.
type noRealtimeProgress struct{}

func (noRealtimeProgress) Progress(execution.QueryGroupIdentity, string, string) (map[int32]realtimeinput.PartitionProgress, bool) {
	return nil, false
}

// realtimePeriodsRelease lets go of the period source's groups for the runtime, which is built before it.
type realtimePeriodsRelease struct {
	periods atomic.Pointer[realtimeperiod.Source]
}

func (release *realtimePeriodsRelease) Release(queryGroup execution.QueryGroupIdentity) {
	if periods := release.periods.Load(); periods != nil {
		periods.Release(queryGroup)
	}
}

// phaseTwoRealtimeInputs is what a Worker's realtime input is built from.
type phaseTwoRealtimeInputs struct {
	ObserveUnsettled func(execution.QueryGroupIdentity, int64, int, []string)
	Pieces           realtimeperiod.PieceProgress
	PieceLag         func(execution.QueryGroupIdentity, int64)
	Config           config.Config
	// Polled is the polled access source, and Access what it runs under: the period source delivers its periods
	// through an access source of the same admission and observers.
	Polled *access.Source
	Access access.Config
	// Plans resolves a Slot's frozen Plans, the worker's own.
	Plans access.FrozenPlanSource
	// Channels reads the strategy cache's channel records; Presence asks the query service whether a table's metrics
	// have points (the channel crosscheck); Periods reads a realtime period's points from it, where the stream fell
	// short (016 B13).
	Channels controlplane.RealtimeChannelFieldsReader
	Presence realtimecrosscheck.Presence
	Periods  realtimecrosscheck.PeriodReads
	// Permits are the process's query permits, the polled source's: a read of a realtime period from the query
	// service takes one, as every query does (016 B13).
	Permits access.PhysicalQueryPermitAcquirer
	// Switchovers are the salt switchovers held, shared with the polled source: a period within one is not read from
	// the aggregation link. Nil skips none.
	Switchovers realtimecrosscheck.Switchovers
	Detect      *detect.Evaluator
	Admission   realtimeruntime.Admission
	Recorder    *metric.Recorder
	// Observer is where the holding lines are written.
	Observer observability.Observer
	Now      func() time.Time
	// OpenReader and OpenCatchUp replace the configured clusters' Kafka
	// clients when set (phaseTwoProductionExternalDependencies).
	OpenReader  realtimeruntime.OpenReader
	OpenCatchUp realtimeruntime.OpenCatchUp
}

// phaseTwoRealtime is a Worker's realtime input (016 B6 section 7b): its buckets and period source, its runtime when it
// is configured with a cluster, the query port reading by provider, and - once the bundle is built - its early
// writer. Until then the runtime holds nothing: no Runner runs before the bundle starts.
type phaseTwoRealtime struct {
	buckets *realtimeperiod.PeriodBuckets
	periods *realtimeperiod.Source
	runtime *realtimeruntime.Runtime
	router  *phaseTwoRealtimeRouter
	bundle  atomic.Pointer[phaseTwoWorkerBundle]
	// counts are the shared readers' counts the runtime reads through, their lag among them.
	counts *realtimeinput.Counts
	// periodLines writes its periods' lines, counting a reason's periods in a row by group.
	periodLines *realtimePeriodLines
	// earlyFailures counts and writes the early points counted judge_failed or refused_no_lease, by cause.
	earlyFailures *realtimeEarlyFailureLines
	// stalls is where the stream falls short of its groups' periods: its lines, and its topics for each fleet publish.
	stalls *realtimeStalls
	// identities is where the stream and the aggregation link name a table's series differently (016 B14).
	identities *realtimeIdentities
	// early is the early judge as it is shown each realtime Slot's contract, bound as the realtime input starts.
	early atomic.Pointer[earlyContractsBox]
	// omitted counts a host basic topic's metric fields left out of the registration, by why.
	omitted func(reason string)

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// earlyContracts is the early judge as it is shown a realtime Slot's contract as the Slot is read
// (worker.EarlyJudge's SlotContract).
type earlyContracts interface {
	SlotContract(queryGroup execution.QueryGroupIdentity, contract execution.FrozenExecutionContractRef)
	Forget(queryGroup execution.QueryGroupIdentity)
}

// earlyContractsBox holds the early judge for phaseTwoRealtime.early.
type earlyContractsBox struct{ judge earlyContracts }

// showEarlyContract shows the early judge, once bound, a realtime Slot's contract as the router reads the Slot: a
// group frozen for other revisions is judged early by its Plans as they are frozen now from its next point on (016
// B6 section 7b).
//
// Only a Slot of the lifecycle its group is held under now, as a realtime Slot holds its group (holdRealtime): a Slot
// of the lifecycle before, still running as the group was taken again here, would have the judge let go of the
// group's period's Slot and take the revisions it was read with as the group's.
func (realtime *phaseTwoRealtime) showEarlyContract(ctx context.Context, contract execution.FrozenExecutionContractRef) {
	box := realtime.early.Load()
	if box == nil {
		return
	}
	if bundle := realtime.bundle.Load(); bundle == nil || !bundle.realtimeLifecycleCurrent(ctx, contract.Slot.QueryGroup) {
		return
	}
	box.judge.SlotContract(contract.Slot.QueryGroup, contract)
}

// committed wakes only the holding that ran this Slot. A detached
// worker can finish while the same group is being acquired again.
func (realtime *phaseTwoRealtime) committed(ctx context.Context, group execution.QueryGroupIdentity, start int64, missed bool) {
	bundle := realtime.bundle.Load()
	lifecycle, ok := realtimeruntime.LifecycleOf(ctx)
	if bundle == nil || !ok {
		return
	}
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	if current := bundle.runners[group]; current != nil && current.realtime == lifecycle {
		// A short answer leaves a missed round even when its seen rows
		// committed. Retire only the answer this holding actually used.
		if missed && realtime.periods != nil {
			realtime.periods.CommitShort(group, start)
		}
		realtime.buckets.Committed(group, start, missed)
	}
}

// forget drops what the realtime input knows of a group let go of: what its query port resolved of it, and what its
// early judge keeps of it.
func (realtime *phaseTwoRealtime) forget(queryGroup execution.QueryGroupIdentity) {
	realtime.router.Forget(queryGroup)
	// A group the runtime never held is let go of here alone.
	realtime.periods.Release(queryGroup)
	realtime.periodLines.forget(queryGroup)
	realtime.stalls.forget(queryGroup)
	realtime.identities.forget(queryGroup)
	if box := realtime.early.Load(); box != nil {
		box.judge.Forget(queryGroup)
	}
}

// errRealtimeUnbound is the runtime asking of a bundle not built yet.
var errRealtimeUnbound = errors.New("alarmd: the realtime input is not bound to its bundle yet")

func newPhaseTwoRealtime(in phaseTwoRealtimeInputs) (*phaseTwoRealtime, error) {
	if in.Polled == nil || in.Plans == nil || in.Channels == nil || in.Presence == nil || in.Periods == nil || in.Permits == nil ||
		in.Detect == nil || in.Admission == nil || in.Now == nil {
		return nil, errors.New("alarmd: the realtime input is built by the polled source, frozen Plans, channel records, " +
			"presence, period reads and their query permits, detection, admission and a clock")
	}
	realtime := &phaseTwoRealtime{omitted: in.Recorder.ObserveRealtimeMetricFieldsOmitted}
	realtime.buckets = realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{Now: in.Now,
		ObserveEarly: in.Recorder.ObserveRealtimeEarlyPoint})
	channels := controlplane.NewRealtimeChannelStates(in.Channels, in.Config.PhaseTwo.Control.StrategyCachePrefix)
	crosscheck := realtimecrosscheck.New(channels, in.Presence)
	in.Recorder.SetRealtimeCrosscheckSource(crosscheck.Counts)
	var progress realtimeperiod.TopicProgress = noRealtimeProgress{}
	var holdings realtimeperiod.Holdings = realtimeperiod.InputUnconfigured{}
	periodsRelease := &realtimePeriodsRelease{}
	if input := in.Config.PhaseTwo.RealtimeInput; input.Configured() {
		clientID := realtimeClientID(in.Config.PhaseTwo.Worker.ID)
		clusters, err := realtimeClusters(input, clientID)
		if err != nil {
			return nil, err
		}
		readers := realtimeReaders{clusters: clusters, clientID: clientID, counts: realtimeinput.NewCounts()}
		realtime.counts = readers.counts
		openReader, openCatchUp := realtimeruntime.OpenReader(readers.open), realtimeruntime.OpenCatchUp(readers.catchUp)
		if in.OpenReader != nil {
			openReader = in.OpenReader
		}
		if in.OpenCatchUp != nil {
			openCatchUp = in.OpenCatchUp
		}
		lines := realtimeLines{observer: in.Observer, recorder: in.Recorder, workerID: in.Config.PhaseTwo.Worker.ID}
		in.Recorder.SetRealtimeInputSource(readers.counts.Snapshot)
		runtime, err := realtimeruntime.New(realtimeruntime.Config{
			Buckets: realtime.buckets, Periods: periodsRelease,
			NextSlot: func(ctx context.Context, queryGroup execution.QueryGroupIdentity) (execution.EvaluationTime, error) {
				bundle := realtime.bundle.Load()
				if bundle == nil {
					return 0, errRealtimeUnbound
				}
				return bundle.realtimeNextSlot(ctx, queryGroup)
			},
			FrozenPlanAt: func(ctx context.Context, queryGroup execution.QueryGroupIdentity, at execution.EvaluationTime) (
				execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
				bundle := realtime.bundle.Load()
				if bundle == nil {
					return execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errRealtimeUnbound
				}
				return bundle.FrozenPlanAt(ctx, queryGroup, at)
			},
			Detect: in.Detect, Admission: in.Admission, OpenReader: openReader, OpenCatchUp: openCatchUp,
			Counts: readers.counts,
			// The worker's per-group share of its retained pool, as a Slot reserves it.
			Share: func(execution.QueryGroupIdentity) uint64 {
				bundle := realtime.bundle.Load()
				if bundle == nil || bundle.coordinator == nil {
					return 0
				}
				return worker.RetainedShare(bundle.coordinator)
			},
			// The (series, Plan) records a Slot of the group fits in that share, the bound its buckets are held under
			// (016 B9 section 3).
			SeriesPlanBound: func(queryGroup execution.QueryGroupIdentity) uint64 {
				bundle := realtime.bundle.Load()
				if bundle == nil || bundle.coordinator == nil {
					return 0
				}
				return worker.SeriesPlanBound(bundle.coordinator, queryGroup)
			},
			Clusters: func(name string) bool {
				_, ok := clusters[name]
				return ok
			},
			ObserveHold: in.Recorder.ObserveRealtimeHold, ObservePoint: in.Recorder.ObserveRealtimePoint,
			ObserveCatchUp: in.Recorder.ObserveRealtimeCatchUp, ObserveRefresh: in.Recorder.ObserveRealtimeRefresh,
			ObserveWaiting: lines.waiting, ObserveHeld: lines.held, ObserveRefused: lines.refused, ObserveGap: lines.gap,
			ObserveSaltWiden: in.Recorder.ObserveRealtimeSaltWiden, Now: in.Now,
		})
		if err != nil {
			return nil, err
		}
		realtime.runtime, progress, holdings = runtime, runtime, runtime
	}
	closed := newRealtimePeriodLines(realtimeLines{observer: in.Observer, recorder: in.Recorder, workerID: in.Config.PhaseTwo.Worker.ID})
	realtime.periodLines = closed
	realtime.identities = newRealtimeIdentities(realtimeLines{observer: in.Observer, recorder: in.Recorder,
		workerID: in.Config.PhaseTwo.Worker.ID}, in.Recorder.ObserveRealtimeIdentityCheck)
	realtime.stalls = newRealtimeStalls(realtimeLines{observer: in.Observer, recorder: in.Recorder, workerID: in.Config.PhaseTwo.Worker.ID}, in.Now)
	realtime.earlyFailures = newRealtimeEarlyFailureLines(realtimeLines{observer: in.Observer, recorder: in.Recorder,
		workerID: in.Config.PhaseTwo.Worker.ID}, in.Now)
	periods, err := realtimeperiod.NewSource(realtime.buckets, realtimeperiod.SourceConfig{Plans: in.Plans, Progress: progress,
		PieceGroups: controlplane.RealtimePieceGroups, ReadPieces: in.Pieces, PieceLag: in.PieceLag, ObserveUnsettled: in.ObserveUnsettled,
		MaxReplaySlots: in.Config.PhaseTwo.Scheduler.MaxReplaySlots,
		Access:         in.Access, Now: in.Now, Channels: channels, Crosscheck: crosscheck, Holdings: holdings,
		// A period the stream fell short of is read from the aggregation link and judged on the two together (016 B13);
		// the crosscheck is the channel's health alone.
		// So is one whose channel this worker cannot read, on the link alone (016 B17).
		VMReader: realtimecrosscheck.NewVMReader(in.Periods, in.Switchovers), Permits: in.Permits, Health: crosscheck, Detect: in.Detect,
		ObserveVMRead: in.Recorder.ObserveRealtimeVMRead, ObserveVMReadFailure: in.Recorder.ObserveRealtimeVMReadFailure,
		ObserveStall: realtime.stalls.observe, ObserveIdentity: realtime.identities.observeCheck,
		ObserveRefused: func(_ execution.QueryGroupIdentity, detail string) { in.Recorder.ObserveRealtimeSlotRefused(detail) },
		ObservePeriod: func(facts realtimeperiod.PeriodFacts) {
			in.Recorder.ObserveRealtimePeriod(facts)
			closed.observe(facts)
		}})
	if err != nil {
		return nil, err
	}
	periodsRelease.periods.Store(periods)
	realtime.periods = periods
	realtime.router, err = newPhaseTwoRealtimeRouter(in.Polled, periods, in.Plans,
		func(ctx context.Context, queryGroup execution.QueryGroupIdentity) {
			if bundle := realtime.bundle.Load(); bundle != nil {
				bundle.holdRealtime(ctx, queryGroup)
			}
		},
		func(ctx context.Context, queryGroup execution.QueryGroupIdentity) {
			if bundle := realtime.bundle.Load(); bundle != nil {
				bundle.unholdRealtime(ctx, queryGroup)
			}
		})
	if err != nil {
		return nil, err
	}
	realtime.router.contracts = realtime.showEarlyContract
	return realtime, nil
}

// holdings is the runtime as the bundle holds its groups by it; nil on a Worker reading no realtime input.
// fleetFacts reads the worker's realtime input for each fleet publish (016 B8 section 5); nil on a worker configured
// with no cluster, whose runtime holds nothing.
func (realtime *phaseTwoRealtime) fleetFacts() func() *fleet.RealtimeWorkerFacts {
	if realtime == nil || realtime.runtime == nil || realtime.counts == nil {
		return nil
	}
	return newRealtimeFleetFacts(realtime.runtime.Census, realtime.counts.Snapshot, realtimeperiod.ClockLag, realtime.stalls.facts,
		realtime.stalls.offChannel, realtime.identities.facts).read
}

// decodeFailing reads the topics the runtime reads failing to decode, as the worker's registration names them (016
// section 5.6); nil on a worker configured with no cluster.
func (realtime *phaseTwoRealtime) decodeFailing() func() []ownership.RealtimeDecodeFailing {
	if realtime == nil || realtime.runtime == nil {
		return nil
	}
	runtime := realtime.runtime
	return func() []ownership.RealtimeDecodeFailing {
		topics := runtime.DecodeFailing()
		if len(topics) == 0 {
			return nil
		}
		out := make([]ownership.RealtimeDecodeFailing, 0, len(topics))
		for _, topic := range topics {
			out = append(out, ownership.RealtimeDecodeFailing{Cluster: topic.Cluster, Topic: topic.Topic, Reason: topic.Reason,
				Since: topic.Since.UTC()})
		}
		return out
	}
}

// realtimeMetricFieldsBytes is the room a registration gives the metric fields of its host basic topics, as their
// JSON: a worker's topics of a schema of some tens of fields take a few hundred bytes each.
const realtimeMetricFieldsBytes = 64 << 10

// metricFieldsRegistration is topics as a registration names them: those reported, in order, while they fit in
// realtimeMetricFieldsBytes. Each one left out - too many fields, or no room left - is told to omitted by why
// (ownership.RealtimeMetricFieldsOmittedReasons); the registration is written whatever is left out.
func metricFieldsRegistration(topics []realtimeruntime.TopicMetricFields, omitted func(reason string)) []ownership.RealtimeMetricFields {
	var out []ownership.RealtimeMetricFields
	room := realtimeMetricFieldsBytes - len("[]")
	for _, topic := range topics {
		if topic.Omitted != "" {
			omitted(topic.Omitted)
			continue
		}
		named := ownership.RealtimeMetricFields{Cluster: topic.Cluster, Topic: topic.Topic, Fields: topic.Fields}
		encoded, err := json.Marshal(named)
		if err != nil || len(encoded)+len(",") > room {
			omitted(ownership.RealtimeMetricFieldsRegistrationBytes)
			continue
		}
		room -= len(encoded) + len(",")
		out = append(out, named)
	}
	return out
}

// metricFields reads the metric fields of each host basic topic the runtime reads, as the worker's registration names
// them (016 section 5.6); nil on a worker configured with no cluster.
func (realtime *phaseTwoRealtime) metricFields() func() []ownership.RealtimeMetricFields {
	if realtime == nil || realtime.runtime == nil {
		return nil
	}
	runtime, omitted := realtime.runtime, realtime.omitted
	if omitted == nil {
		omitted = func(string) {}
	}
	return func() []ownership.RealtimeMetricFields {
		return metricFieldsRegistration(runtime.MetricFields(), omitted)
	}
}

// saltReadings reads what the runtime read of each topic, as the worker's registration names it for the Leader to
// split a group by salt on (016 section 4); nil on a worker configured with no cluster.
func (realtime *phaseTwoRealtime) saltReadings() func() []ownership.RealtimeSaltReading {
	if realtime == nil || realtime.runtime == nil {
		return nil
	}
	runtime := realtime.runtime
	return func() []ownership.RealtimeSaltReading {
		topics := runtime.SaltReadings()
		if len(topics) == 0 {
			return nil
		}
		out := make([]ownership.RealtimeSaltReading, 0, len(topics))
		for _, topic := range topics {
			out = append(out, ownership.RealtimeSaltReading{Cluster: topic.Cluster, Topic: topic.Topic,
				Partitions: topic.Partitions, Salted: topic.Salted, Unsalted: topic.Unsalted})
		}
		return out
	}
}

func (realtime *phaseTwoRealtime) holdings() phaseTwoRealtimeHoldings {
	if realtime == nil || realtime.runtime == nil {
		return nil
	}
	return realtime.runtime
}

// start binds the realtime input to its bundle, and runs the runtime's refreshes and rechecks and the early writer
// - judging by the bundle's coordinator, writing to events under the bundle's leases - until stop.
func (realtime *phaseTwoRealtime) start(bundle *phaseTwoWorkerBundle, evaluator worker.EarlyEvaluator,
	events execution.EventSink, recorder *metric.Recorder) error {
	realtime.bundle.Store(bundle)
	judge, err := worker.NewEarlyJudge(bundle.coordinator, worker.EarlyJudgeConfig{Evaluator: evaluator,
		Delivery: realtime.periods, ObserveSlotRead: recorder.ObserveRealtimeEarlySlotRead,
		FrozenPlans: func(ctx context.Context, queryGroup execution.QueryGroupIdentity, periodStart int64) (
			execution.EvaluationTime, execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
			return realtimeperiod.FrozenPlanOfPeriod(ctx, func(ctx context.Context, at execution.EvaluationTime) (
				execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
				return bundle.FrozenPlanAt(ctx, queryGroup, at)
			}, periodStart)
		},
		Now: bundle.dependencies.Now})
	if err != nil {
		return err
	}
	realtime.early.Store(&earlyContractsBox{judge: judge})
	pieces, _ := bundle.workerPorts.Progress.(realtimeperiod.PieceProgress)
	writer, err := realtimeperiod.NewEarlyWriter(realtime.buckets, realtimeperiod.EarlyWriterConfig{Leases: bundle, AlertWindows: bundle.workerPorts.AlertWindows,
		Judge: judge, Sink: events, PieceGroups: controlplane.RealtimePieceGroups, LoadProgress: bundle.workerPorts.Progress.LoadProgress, ReadPieces: pieces,
		Observe: recorder.ObserveRealtimeEarlyPoint, ObserveFailure: realtime.earlyFailures.observe,
		ObserveBatch: recorder.ObserveRealtimeEarlyBatch, ObserveLatency: recorder.ObserveRealtimeLatency, Now: bundle.dependencies.Now})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	realtime.mu.Lock()
	realtime.cancel = cancel
	realtime.mu.Unlock()
	realtime.wg.Add(1)
	go func() {
		defer realtime.wg.Done()
		writer.Run(ctx)
	}()
	if realtime.runtime != nil {
		realtime.wg.Add(1)
		go func() {
			defer realtime.wg.Done()
			realtime.runtime.Run(ctx)
		}()
	}
	return nil
}

// stop stops the realtime input as the worker stops: the runtime closed first - its readers and catch-ups, so nothing
// is filed after - then the early writer and the runtime's loops, waited for.
func (realtime *phaseTwoRealtime) stop() error {
	if realtime == nil {
		return nil
	}
	var err error
	if realtime.runtime != nil {
		err = realtime.runtime.Close()
	}
	realtime.mu.Lock()
	cancel := realtime.cancel
	realtime.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	realtime.wg.Wait()
	return err
}

// seriesPlans is the fleet's series plan readings of this worker's realtime
// Query Groups (realtimeSeriesPlans): none before the worker is bound.
func (realtime *phaseTwoRealtime) seriesPlans() map[string]fleet.SeriesPlanReading {
	if realtime == nil || realtime.buckets == nil {
		return nil
	}
	bundle := realtime.bundle.Load()
	if bundle == nil || bundle.coordinator == nil {
		return nil
	}
	return realtimeSeriesPlans(realtime.buckets.SeriesPlansObservedByGroup(), func(group execution.QueryGroupIdentity) uint64 {
		return worker.SeriesPlanBound(bundle.coordinator, group)
	})
}
