// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/obchannel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/viewstream"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// lookbackTick is how often due rechecks are looked for: inside the window
// of a rung at a ten-second step, so a rung is tried more than once before
// it yields.
const lookbackTick = 5 * time.Second

// lookbackStanding is what lookback.get answers besides the counts: whether
// this process runs the lookback.
type lookbackStanding struct {
	Running bool `json:"running"`
}

// lookbackOwnership answers the lookback's ownership question from the
// bundle, which is built after the query path the lookback sits on; until
// it is bound nothing is owned, and a first read completed before then is
// dropped as owner_lost.
type lookbackOwnership struct {
	bundle atomic.Pointer[phaseTwoWorkerBundle]
}

func (ownership *lookbackOwnership) bind(bundle *phaseTwoWorkerBundle) {
	ownership.bundle.Store(bundle)
}

func (ownership *lookbackOwnership) owns(queryGroup execution.QueryGroupIdentity) bool {
	bundle := ownership.bundle.Load()
	return bundle != nil && bundle.ownsQueryGroup(queryGroup)
}

// ownsQueryGroup says whether this replica holds a Runner for the Query
// Group now.
func (bundle *phaseTwoWorkerBundle) ownsQueryGroup(queryGroup execution.QueryGroupIdentity) bool {
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	_, owned := bundle.runners[queryGroup]
	return owned
}

// supplementRunner is what runs a supplement of one of a Query Group's
// completed Slots. The production Query Group implements it, and must: a
// supplement asked of a Query Group whose runtime does not is never run.
type supplementRunner interface {
	Supplement(context.Context, execution.EvaluationTime, int64, execution.SupplementScope) (execution.SupplementFacts, error)
}

var _ supplementRunner = (*productionPhaseTwoQueryGroup)(nil)

// supplementPlanner freezes a supplement's contract outside its flight
// (scheduler.Runner.SupplementContract).
type supplementPlanner interface {
	SupplementContract(context.Context, execution.EvaluationTime, int64) (execution.FrozenExecutionContractRef, execution.OwnerFence, error)
}

var _ supplementPlanner = (*productionPhaseTwoQueryGroup)(nil)

// lookbackShapeKnown is whether this process has read the Query Group, so
// knows the slices a Slot handed over is read again in
// (worker.RestoredShapeKnown): no store read, and no bundle lock - asked under
// the lookback's.
func lookbackShapeKnown(ownership *lookbackOwnership) func(execution.QueryGroupIdentity) bool {
	return func(queryGroup execution.QueryGroupIdentity) bool {
		bundle := ownership.bundle.Load()
		return bundle != nil && worker.RestoredShapeKnown(bundle.coordinator, queryGroup)
	}
}

// lookbackRespec plans a Slot a Query Group's previous owner handed over
// again (014 B4 H1): its contract frozen as its supplement will freeze it,
// on the Query Group's Runner here; its queries planned by the query source
// - read when called, as the source is built after the lookback; read in
// the slices this process reads the Query Group in now; and keeping only
// the series its supplement would not tell decided by their segments.
func lookbackRespec(ownership *lookbackOwnership, planned func() func(context.Context, execution.FrozenExecutionContractRef) (
	execution.InternalExecutionHeader, []execution.PhysicalQuerySpec, error)) lookback.Respec {
	return func(ctx context.Context, queryGroup execution.QueryGroupIdentity, evaluation execution.EvaluationTime,
		readHoldMillis int64) (lookback.RestoredPlan, error) {
		bundle := ownership.bundle.Load()
		if bundle == nil {
			return lookback.RestoredPlan{}, errors.New("lookback respec: no bundle")
		}
		lifecycle, owned := bundle.enterOwnedWork(queryGroup, workSupplement)
		if !owned {
			return lookback.RestoredPlan{}, errors.New("lookback respec: Query Group not owned")
		}
		defer bundle.exitOwnedWork(lifecycle, workSupplement)
		planner, supported := lifecycle.runner.(supplementPlanner)
		plan := planned()
		if !supported || plan == nil {
			return lookback.RestoredPlan{}, errors.New("lookback respec: no planner")
		}
		contract, fence, err := planner.SupplementContract(ctx, evaluation, readHoldMillis)
		if err != nil {
			return lookback.RestoredPlan{}, err
		}
		header, specs, err := plan(ctx, contract)
		if err != nil {
			return lookback.RestoredPlan{}, err
		}
		request := execution.SlotExecutionRequest{Contract: contract, OwnerFence: fence, Operation: execution.OperationSupplement}
		restored := lookback.RestoredPlan{Specs: specs}
		// The slices first: a Slot with none to be read in waits, and its
		// segments are not read for it.
		if restored.Slices, restored.Shaped = worker.RestoredSlices(bundle.coordinator, request); !restored.Shaped {
			return restored, nil
		}
		restored.Covered = worker.RestoredCoverage(ctx, bundle.coordinator, request, header)
		return restored, nil
	}
}

// supplementRunner is the owned Query Group's, when this replica holds its
// Runner and the Runner runs supplements, with the supplement counted in
// flight on the Query Group's lifecycle until done is called: a handover
// waits for it before releasing the lease the supplement writes under.
func (ownership *lookbackOwnership) supplementRunner(queryGroup execution.QueryGroupIdentity) (runner supplementRunner, done func(), found bool) {
	bundle := ownership.bundle.Load()
	if bundle == nil {
		return nil, nil, false
	}
	lifecycle, owned := bundle.enterOwnedWork(queryGroup, workSupplement)
	if !owned {
		return nil, nil, false
	}
	done = func() { bundle.exitOwnedWork(lifecycle, workSupplement) }
	runner, supported := lifecycle.runner.(supplementRunner)
	if !supported {
		done()
		return nil, nil, false
	}
	return runner, done, true
}

// lookbackSupplement runs the lookback's supplements on the Runners of the
// Query Groups they are of, with the late series and the read they came in.
//
// A Query Group whose Slot is executing is tried once more, after half the
// time the rung the read was made at has left, and not after it: a
// supplement never waits for a Slot, and a Slot it could not get past is
// counted flight_busy. A Slot past being supplemented is contract_expired;
// anything else is failed, and logged, since a supplement that failed for a
// reason it could not name is what the log is for.
func lookbackSupplement(
	ownership *lookbackOwnership,
	logger *observability.Logger,
	now func() time.Time,
	wait func(context.Context, time.Duration) error,
) func(context.Context, lookback.SupplementJob) lookback.SupplementOutcome {
	return func(ctx context.Context, job lookback.SupplementJob) lookback.SupplementOutcome {
		ctx = scheduler.WithSupplementGuard(execution.WithKeptRead(ctx, job.Read), job.Guard)
		scope := execution.SupplementScope{Series: job.Series, All: job.All}
		for retried := false; ; retried = true {
			// Counted per attempt, not across the wait between them: a
			// handover waits for a supplement writing, not for one waiting
			// for the Slot to finish.
			runner, done, found := ownership.supplementRunner(job.QueryGroup)
			if !found {
				return lookback.SupplementOutcome{Refused: lookback.DirectedFailed}
			}
			started := now()
			var facts execution.SupplementFacts
			var err error
			func() {
				defer done()
				facts, err = runner.Supplement(ctx, job.EvaluationTime, job.ReadHoldMillis, scope)
			}()
			// A call that was not refused for the flight held it this long:
			// the time the Query Group's own Slot waited behind it.
			held := now().Sub(started)
			switch {
			case err == nil:
				return lookback.SupplementOutcome{Ran: true, Facts: facts, Held: held}
			case errors.Is(err, scheduler.ErrSupplementFlightBusy):
				if left := job.Deadline.Sub(now()) / 2; !retried && left > 0 && wait(ctx, left) == nil {
					continue
				}
				return lookback.SupplementOutcome{Refused: lookback.DirectedFlightBusy}
			case errors.Is(err, scheduler.ErrSupplementContractExpired):
				return lookback.SupplementOutcome{Refused: lookback.DirectedContractExpired, Held: held}
			case errors.Is(err, scheduler.ErrSupplementOvertaken):
				return lookback.SupplementOutcome{Refused: lookback.SupplementOvertaken, Held: held}
			case errors.Is(err, execution.ErrSupplementKeptReadAbsent):
				// Named, and on the supplement's own completion line at WARN:
				// not a failure this line has to explain.
				return lookback.SupplementOutcome{Refused: lookback.DirectedKeptReadAbsent, Held: held}
			default:
				if logger != nil {
					logger.WarnEvent("lookback", "supplement_failed", 0, slog.String("query_group", string(job.QueryGroup)),
						slog.Int64("evaluation_time", int64(job.EvaluationTime)), slog.String("error", err.Error()))
				}
				return lookback.SupplementOutcome{Refused: lookback.DirectedFailed, Held: held}
			}
		}
	}
}

// waitWithin waits for delay, or until ctx ends.
func waitWithin(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// count is how many Query Groups the bound bundle owns: the lookback's
// coverage denominator.
func (ownership *lookbackOwnership) count() int {
	bundle := ownership.bundle.Load()
	if bundle == nil {
		return 0
	}
	bundle.mu.RLock()
	defer bundle.mu.RUnlock()
	return len(bundle.runners)
}

// buildLookback builds this process's lookback. Nothing configures it and
// it takes no share of memory: it keeps one summary per owned Query Group,
// and its rechecks read through the same query client as the formal reads,
// one lookback permit at a time, never queued behind them and yielded the
// moment a formal query waits. Its sources are the ones a query can be
// compiled from; a fault, which normal running never meets, is logged.
func buildLookback(
	recheck lookback.Recheck,
	flights *scheduler.FlightCoordinator,
	ownership *lookbackOwnership,
	logger *observability.Logger,
	now func() time.Time,
	memory func(bytes uint64) bool,
	rounds func(*lookback.Options),
	holds ...*productionReadHolds,
) (*lookback.Engine, lookbackStanding, error) {
	options := lookbackOptions(recheck, flights, ownership, logger, now, memory)
	if rounds != nil {
		rounds(&options)
	}
	if len(holds) > 0 && holds[0] != nil {
		holds[0].bindLookback(&options)
	}
	engine, err := lookback.New(options)
	if err != nil {
		return nil, lookbackStanding{}, err
	}
	if len(holds) > 0 && holds[0] != nil {
		measure := engine.QueryDuration
		holds[0].queryDuration.Store(&measure)
	}
	return engine, lookbackStanding{Running: true}, nil
}

// lookbackRounds gives the lookback the probation and edge-probe span the
// external dependencies override, none in production.
func (external phaseTwoProductionExternalDependencies) lookbackRounds(options *lookback.Options) {
	options.ProbationRounds, options.EdgeProbeSpan = external.ProbationRounds, external.EdgeProbeSpan
}

// lookbackOptions wire the lookback to this process: its query client, its
// permits, its Runner set, its log and the observation memory line its
// series tables grow under.
func lookbackOptions(
	recheck lookback.Recheck,
	flights *scheduler.FlightCoordinator,
	ownership *lookbackOwnership,
	logger *observability.Logger,
	now func() time.Time,
	memory func(bytes uint64) bool,
) lookback.Options {
	return lookback.Options{Now: now, Recheck: recheck, Owns: ownership.owns, Owned: ownership.count,
		Refusals: scheduler.LookbackRefusals, Permit: lookbackPermit(flights), Memory: memory,
		FreePermits: freeQueryPermits(flights),
		Supplement:  lookbackSupplement(ownership, logger, now, waitWithin),
		OnFault: func(reason string, queryGroup execution.QueryGroupIdentity) {
			if logger != nil {
				logger.WarnEvent("lookback", "fault", 0, slog.String("reason", reason), slog.String("query_group", string(queryGroup)))
			}
		}}
}

// lookbackPermit is the lookback's permit from the process's query budget:
// granted only from a permit nobody is waiting for, and yielded the moment a
// formal query has to wait for one.
// freeQueryPermits is how many of the process's query permits are free now:
// the budget less every permit held, the lookback's and missed reads' included.
func freeQueryPermits(flights *scheduler.FlightCoordinator) func() int {
	return func() int {
		occupancy := flights.QueryPermitOccupancy()
		held := occupancy.LookbackInflight + occupancy.MissedInflight
		for _, count := range occupancy.Inflight {
			held += count
		}
		return occupancy.Budget - held
	}
}

func lookbackPermit(flights *scheduler.FlightCoordinator) lookback.Permit {
	return func() (func(), <-chan struct{}, string) {
		permit, refused := flights.TryAcquireLookbackPermit()
		if permit == nil {
			return nil, nil, refused
		}
		return permit.Release, permit.Yield(), ""
	}
}

// lookbackReadEarly is the lookback's report of the objects read before
// their data was complete, as the fleet snapshot carries it; nil without a
// lookback.
func lookbackReadEarly(engine *lookback.Engine, holds ...*productionReadHolds) func() map[string]fleet.ReadEarlyFacts {
	if engine == nil {
		return nil
	}
	return func() map[string]fleet.ReadEarlyFacts {
		readings := engine.ReadEarly()
		facts := make(map[string]fleet.ReadEarlyFacts, len(readings))
		for _, reading := range readings {
			// The samples ride with the values: the suggestion and what it
			// rests on are one read, bounded by the fleet's row.
			row := fleet.ReadEarlyFacts{StepSeconds: reading.StepSeconds,
				CurrentDelaySeconds: reading.CurrentDelaySeconds, SuggestedDelaySeconds: reading.SuggestedDelaySeconds,
				Since: reading.Since}
			if len(holds) > 0 && holds[0] != nil {
				row.ReadHoldMillis, row.ReadHoldUnknown, _ = holds[0].rowHold(reading.QueryGroup)
			}
			for _, sample := range reading.Samples {
				row.Samples = append(row.Samples, fleet.ReadEarlySample{EvaluationTime: int64(sample.EvaluationTime),
					FirstReadAgeSeconds: sample.FirstReadAgeSeconds, CompletionAgeSeconds: sample.CompletionAgeSeconds,
					Rung: sample.Rung, ChangedAgeSeconds: sample.ChangedAgeSeconds, Buckets: sample.Buckets,
					PartialRevised: sample.PartialRevised})
			}
			facts[string(reading.QueryGroup)] = row
		}
		return facts
	}
}

// runLookback rechecks due samples until the bundle stops.
func runLookback(ctx context.Context, engine *lookback.Engine) {
	engine.Run(ctx, lookbackTick)
}

// cliLookbackReading is lookback.get's answer: this process's lookback as it
// stands, its counts since the process started, and the recent differing
// rechecks with bounded examples.
type cliLookbackReading struct {
	Scope  string    `json:"scope"`
	ReadAt time.Time `json:"read_at"`
	lookbackStanding
	Stats     *lookback.Stats    `json:"stats,omitempty"`
	ReadHolds *lookbackGroupPage `json:"read_holds,omitempty"`
}

// cliLookbackOperation reads the answering process's lookback. Every replica
// keeps its own; the operation is targetable so each can be read in turn.
func cliLookbackOperation(engine *lookback.Engine, standing lookbackStanding, holds ...*productionReadHolds) obchannel.Operation {
	one, maxLimit := int64(1), int64(200)
	return obchannel.Operation{ID: "lookback.get",
		Summary:       "读取实际回答进程的晚到数据回看：拥有的查询组有新鲜测量的覆盖率（覆盖数 ÷（拥有数 − 从未有过完整首读的组数），目标 100%；从未有过完整首读的组单列计数，并按查询组列出不完整首读的次数，最多 32 个）；按来源给出每档复查与上一次读有变化的窗口数、按变化类别的桶数、到齐时刻的分布与最大值、未观测比例（unobserved 占已结束样本）、深探结果（干净、有变化、未读到）与深探才发现迟到的样本比例（probe_changed 占已结束样本，不进到齐分布）、首读完整但为空的样本后来是否到数及其到齐时刻、按事实分的四类样本数（整窗读早、部分序列迟到、完整、未分类：序列表被内存安全线拒绝而分不出，按原因计）与连续两次整窗读早的查询组（read_early：当前有效 time_delay、建议值（上界）、依据的样本与变化的桶）、各深度的查询组数与平均休息期、首读与复查的次数和字节（额外查询量）、取不出回看的样本数、让出与许可拒绝；部分序列迟到的查询组逐个 Slot 定向复查并补充检测（supplements：每组的迟到档、窗口结局——已补、无迟到、Slot 在跑未补、合同已过期、失败、未观测按原因——补充里每对（Plan、序列）的结局与补上的点数、覆盖率＝已补/(已补＋未观测)；按来源的合计与定向复查字节）；到齐最晚的查询组与最近有变化的复查；可指定实例。",
		EvidenceScope: "process", Targetable: true, Fields: map[string]obchannel.Field{
			"after": {Type: "string", MaxLength: 256, Description: "下一页用 read_holds.next；查询组按 ID 排序。"},
			"limit": {Type: "integer", Minimum: &one, Maximum: &maxLimit, Description: "每页查询组数，默认 32，最多 200。"},
		},
		OutputSchema: obchannel.SchemaOf(cliLookbackReading{}),
		Limits:       map[string]any{"redis_commands": 0, "scope": "answering_replica", "recent": 32, "latest": 32},
		Run: func(_ context.Context, params obchannel.Params) obchannel.Outcome {
			reading := cliLookbackReading{Scope: "answering_replica", ReadAt: time.Now().UTC(), lookbackStanding: standing}
			if len(holds) > 0 && holds[0] != nil {
				page := holds[0].groupPage(engine, params.String("after"), params.Int("limit", 32))
				reading.ReadHolds = &page
			}
			if engine != nil {
				stats := engine.Stats()
				if len(holds) > 0 && holds[0] != nil {
					stats = productionLookbackStats(engine, holds[0])
				}
				reading.Stats = &stats
			}
			outcome := obchannel.Outcome{Value: reading, Complete: true, Limitations: []string{
				"Counts are this process's since it started; use meta.answered_by, and target each replica for the deployment.",
				"Each rung is compared with the read before it; a window is complete at the last rung that changed, or at the first read when none did. Only rechecks with outcome compared are windows observed; every other outcome is a window not observed, not a window that did not change.",
				"Rungs are at 1.5, 3.5, 7.5, 15.5, 31.5 and 63.5 of the Query Group's data steps. Each Query Group learns from its own samples how many to read and how long to rest between samples, at most an hour; a source only sums its groups. A recheck reads and compares only the window's last 65 steps - the whole of a shorter window - from the query's own lookback before them.",
				"A Query Group's first sample and one in four after it are read once more at the deepest rung after the rungs the group reads; data found there makes that sample probe_changed, with no completion, and the group reads every rung and settles from its next sample. A window still changing at the deepest rung has its completion counted there, and lateness past it is not measured; its class is unclassified (unsettled), not complete, because no later read agrees with that last one.",
				"Each completed sample is classed by the facts of its series against the first read, as its data settled: the read of its last change, which a later rung read again the same, so a change that came back is not one; values are compared to one part in 2^28 (about 3.7e-9 of the value), so reads that differ only in the order the store summed them are one read: window_read_early when the first read was empty and data came later, or a series it had came back with other points or values or not at all (the strategy's time_delay moves the read; a value revised after it was judged is not judged again); partial_revised when some series it had came back with other points or values and a value, and others with a value came back as they were - the series were late, not the window, and a series zero or without a value in both reads decides nothing (still carried by the read_early run, marked partial_revised on its sample); series_late when every series it had came back as it was and others came later (supplementary detection's); unclassified when a rung changed and its series could not be compared because the memory line refused a series table (memory_refused), or the deepest rung still changed so no later read says the data settled (unsettled) (counted by reason under unclassified, not a fault); complete otherwise. read_early lists the Query Groups read early - read early or partially revised - in two of their latest three classified samples, with the time_delay they run under and the one that would have read their samples complete: the largest completion past the first read added, aligned up to the step as a strategy's time_delay is compiled. A completion is the age of the recheck that first read the data whole, so the suggestion is an upper bound.",
				"A series_late Query Group has every Slot read again at the rung its late series were seen at - the Slot's frozen query whole, not a tail - and the series that read has and the first read did not are supplemented at the Slot on the read they came in: the query service is asked once for both. A Slot of more than one physical query is not read (unobserved, multi_query). One Slot of a Query Group at a time, the oldest first; a supplement never waits for its Query Group's Slot, is tried once more within its rung when that Slot is executing, and is counted flight_busy otherwise. Coverage is supplemented Slots over supplemented and unobserved ones; Slots with nothing late are in neither. The series outcomes are the supplement's own: admitted, crossed_t (State already at the Slot or past it), no_data_fact (its no-data group recorded absent at the Slot), config_drift, input_incomplete, withheld.",
				"A sample waiting for its deep recheck does not hold its group's next sample back: a punctual Query Group settles at 1 to 1.25 rechecks an hour, about a fifth of them deep (simulated: 1.23 at a ten-second step, 1.21 at a minute, 1.02 at five minutes - a group rests from its first rung, 1.5 steps after its read, and waits for its next first read).",
				"A recheck reads through the same query service as the first read. The query service keeps no result cache by its source (its caches hold routing metadata and reload coordination); the deployed version is read from its workload image, not from here. A storage-layer cache that answers until its next refresh, such as a search engine's request cache, is a known boundary: it can return the first read again.",
			}}
			if reading.ReadHolds != nil && reading.ReadHolds.Next != "" {
				outcome.Complete = false
				outcome.Next = []obchannel.Call{{Operation: "lookback.get", Params: obchannel.Params{"after": reading.ReadHolds.Next, "limit": json.Number(strconv.Itoa(params.Int("limit", 32)))}, Reason: "read the next owned query groups"}}
			}
			return outcome
		}}
}

// lookbackLateSeries is what the lookback's supplements could not recover,
// as the fleet snapshot carries it. Nil without a lookback.
func lookbackLateSeries(engine *lookback.Engine, holds ...*productionReadHolds) func() (map[string]fleet.LatePastRoundFacts, map[string]fleet.LateSeriesMissedFacts) {
	if engine == nil {
		return nil
	}
	return func() (map[string]fleet.LatePastRoundFacts, map[string]fleet.LateSeriesMissedFacts) {
		past, residual := lateSeriesFacts(engine.LatePastRound(), engine.ResidualMisses())
		if len(holds) > 0 && holds[0] != nil {
			for qg, reading := range past {
				id := execution.QueryGroupIdentity(qg)
				if millis, unknown, owned := holds[0].rowHold(id); owned {
					reading.ReadHoldMillis, reading.ReadHoldUnknown = millis, unknown
					past[qg] = reading
				}
			}
		}
		return past, residual
	}
}

// lateSeriesFacts is the lookback's readings as the fleet rows carry them:
// the objects whose late series had crossed their Slots window after window,
// and the residual misses of the windows recovered in part, by object, with
// their samples.
func lateSeriesFacts(pastRound []lookback.LatePastRoundReading, residual []lookback.ResidualMissReading) (
	map[string]fleet.LatePastRoundFacts, map[string]fleet.LateSeriesMissedFacts) {
	past := make(map[string]fleet.LatePastRoundFacts, len(pastRound))
	for _, reading := range pastRound {
		row := fleet.LatePastRoundFacts{StepSeconds: reading.StepSeconds, CurrentDelaySeconds: reading.CurrentDelaySeconds,
			SuggestedDelaySeconds: reading.SuggestedDelaySeconds, Since: reading.Since}
		for _, sample := range reading.Samples {
			row.Samples = append(row.Samples, fleet.LatePastRoundSample{EvaluationTime: int64(sample.EvaluationTime),
				Rung: sample.Rung, SeenAgeSeconds: sample.SeenAgeSeconds, ReadHoldSeconds: sample.ReadHoldSeconds,
				OnTimeSeries: sample.OnTimeSeries, LateSeries: sample.LateSeries,
				CrossedSeries: sample.CrossedSeries})
		}
		past[string(reading.QueryGroup)] = row
	}
	missed := make(map[string]fleet.LateSeriesMissedFacts, len(residual))
	for _, reading := range residual {
		row := fleet.LateSeriesMissedFacts{Windows: reading.Windows, CrossedSeries: reading.CrossedSeries, Since: reading.Since}
		for _, sample := range reading.Samples {
			row.Samples = append(row.Samples, fleet.LateSeriesMissedSample{EvaluationTime: int64(sample.EvaluationTime),
				OnTimeSeries: sample.OnTimeSeries, LateSeries: sample.LateSeries, AdmittedSeries: sample.AdmittedSeries,
				CrossedSeries: sample.CrossedSeries})
		}
		missed[string(reading.QueryGroup)] = row
	}
	return past, missed
}

// lookbackPlansInto hands every plan set the control plane sends to the
// lookback engine, which replaces its last one with it; nil when there is no
// engine.
func lookbackPlansInto(engine *lookback.Engine) viewstream.LookbackPlansHandler {
	if engine == nil {
		return nil
	}
	return func(plans []viewstream.LookbackPlan) {
		converted := make([]lookback.Plan, 0, len(plans))
		for _, plan := range plans {
			converted = append(converted, lookback.Plan{QueryGroup: plan.QueryGroup, Rung: plan.Rung, ExpiresAt: plan.ExpiresAt})
		}
		engine.ApplyPlans(converted)
	}
}

// lookbackUncovered is the given owned Query Groups the lookback has no
// fresh measurement of, each with why, for the snapshot to rank and name; nil
// on a process that runs no lookback.
func lookbackUncovered(engine *lookback.Engine) func([]execution.QueryGroupIdentity) []fleet.LookbackUncoveredFacts {
	if engine == nil {
		return nil
	}
	return func(owned []execution.QueryGroupIdentity) []fleet.LookbackUncoveredFacts {
		groups := engine.Uncovered(owned)
		facts := make([]fleet.LookbackUncoveredFacts, 0, len(groups))
		for _, group := range groups {
			facts = append(facts, fleet.LookbackUncoveredFacts{QueryGroup: string(group.QueryGroup), Reason: group.Reason,
				Since: group.Since, NextAt: group.NextAt})
		}
		return facts
	}
}

// lookbackLateRungs is the Query Groups the lookback reads directed on its
// own evidence, by the rung their late series were seen at, keyed as the
// fleet keys objects; nil when there is no engine.
func lookbackLateRungs(engine *lookback.Engine) func() map[string]int {
	if engine == nil {
		return nil
	}
	return func() map[string]int {
		rungs := engine.SeriesLateRungs()
		late := make(map[string]int, len(rungs))
		for queryGroup, rung := range rungs {
			late[string(queryGroup)] = rung
		}
		return late
	}
}

// lookbackQueryLatency is the lookback's reading of each Query Group's query
// duration, as the slot source asks it; none without a lookback. It is what
// the query takes, not the reread bound: that is RecheckTimeout at least, and
// a round that still has time for its quick query would be sent to replay.
func lookbackQueryLatency(engine *lookback.Engine) scheduler.QueryLatency {
	if engine == nil {
		return nil
	}
	return queryLatencyOf(engine)
}

// lookbackBusy is what the lookback has of a Query Group in flight or
// reserved, read when a Slot of it is finalised as skipped; none without a
// lookback.
func lookbackBusy(engine *lookback.Engine) scheduler.LookbackBusy {
	if engine == nil {
		return nil
	}
	return lookbackBusyOf(engine)
}

// lookbackBusyReading is the lookback's read of what it holds of a group.
type lookbackBusyReading interface {
	Busy(execution.QueryGroupIdentity) (lookback.Busy, bool)
}

func lookbackBusyOf(engine lookbackBusyReading) scheduler.LookbackBusy {
	return func(queryGroup execution.QueryGroupIdentity) (observability.LookbackBusyFacts, bool) {
		busy, known := engine.Busy(queryGroup)
		return observability.LookbackBusyFacts{
			Capturing: busy.Capturing, SamplePending: busy.SamplePending, ProbePending: busy.ProbePending,
			ProbationRereads: busy.ProbationRereads, DirectedPending: busy.DirectedPending,
			ReadsInFlight: busy.ReadsInFlight, TrialPrepared: busy.TrialPrepared,
		}, known
	}
}

// lookbackReadings is what the lookback reads of a Query Group's queries:
// how long its whole first reads took, and how long a read again is given.
type lookbackReadings interface {
	QueryDuration(execution.QueryGroupIdentity) (time.Duration, bool)
	RereadBound(execution.QueryGroupIdentity) (time.Duration, bool)
}

// queryLatencyOf is the reading the slot source judges a round's time by:
// the query duration, never the reread bound.
func queryLatencyOf(readings lookbackReadings) scheduler.QueryLatency {
	return readings.QueryDuration
}

// newRuntimeLiveReserve is the runtime's one measured post-query tail: its
// shaper publishes it, its access source cuts each read at it, through
// flights its slot sources judge a round short of time by it, and recorder
// exports it.
func newRuntimeLiveReserve(flights *scheduler.FlightCoordinator, recorder *metric.Recorder) *execution.LiveReserve {
	live := &execution.LiveReserve{}
	flights.SetLiveReserve(live)
	recorder.SetLiveReserveSource(live.Reserve)
	return live
}

// missedReadPermit is the process's query budget as a read of missed rounds
// takes of it: behind every query and re-read, for a part of it only.
func missedReadPermit(flights *scheduler.FlightCoordinator) access.MissedReadPermit {
	return func(ctx context.Context, until time.Time) (func(), error) {
		permit, err := flights.AcquireMissedReadPermit(ctx, until)
		if err != nil {
			return nil, err
		}
		return permit.Release, nil
	}
}

// slotSourceLiveReserve is the measured post-query tail a slot source judges
// a round short of time by: the one access cuts the round's read at.
func slotSourceLiveReserve(flights *scheduler.FlightCoordinator) *execution.LiveReserve {
	return flights.LiveReserve()
}

// lookbackDecisionTap hands the lookback what each round decided, as the worker reports it on its own observations -
// a round's completion with its events and state mutations, each Plan's evaluation with its strategy and its Levels'
// outcomes - so a round the lookback later finds read early is written with its decision
// (lookback.Engine.NoteSlotDecision). The lookback keeps it only for a group in probation. The observer chain is built
// before the lookback; the engine is set once it is, and a round before that hands nothing on.
type lookbackDecisionTap struct {
	engine atomic.Pointer[lookback.Engine]
}

func (tap *lookbackDecisionTap) Observe(ctx context.Context, observation observability.Observation) {
	engine := tap.engine.Load()
	if engine == nil {
		return
	}
	// The worker puts the Slot's identity on the context, a Plan's evaluation
	// line only its own strategy and series.
	trace, slot := observation.Trace, observability.TraceFieldsFromContext(ctx)
	if trace.QueryGroupKey == "" {
		trace.QueryGroupKey = slot.QueryGroupKey
	}
	if trace.EvaluationTime <= 0 {
		trace.EvaluationTime = slot.EvaluationTime
	}
	if trace.StrategyID == "" {
		trace.StrategyID = slot.StrategyID
	}
	// Nearly every series is of a group not in probation, whose decision is
	// not kept: turned away before the report is built, without the
	// engine's lock.
	if trace.QueryGroupKey == "" || trace.EvaluationTime <= 0 ||
		!engine.KeepsDecisions(execution.QueryGroupIdentity(trace.QueryGroupKey)) {
		return
	}
	if report, decided := slotDecisionReportOf(observation, trace); decided {
		engine.NoteSlotDecision(report)
	}
}

// slotDecisionReportOf is what one line says of its Slot's decision: a
// completed Slot's events and mutations, or an evaluation's Level outcomes,
// summed by outcome - over a line merged from routine evaluations
// (observability.MergeRoutineEvaluation) what the lines summed, which
// NoteSlotDecision adds up.
func slotDecisionReportOf(observation observability.Observation, trace observability.TraceFields) (lookback.SlotDecisionReport, bool) {
	report := lookback.SlotDecisionReport{QueryGroup: execution.QueryGroupIdentity(trace.QueryGroupKey),
		Slot: execution.EvaluationTime(trace.EvaluationTime)}
	switch {
	case observation.Stage == observability.StageSlotCompleted:
		report.Completed = true
		if usage := observation.SlotBudgetUsage; usage != nil {
			report.Events, report.StateMutations = usage.Events, usage.StateMutations
		}
	case observation.Component == observability.ComponentEvaluation && observation.Stage == observability.StageEvaluationCompleted:
		report.Strategy = trace.StrategyID
		report.Levels = map[string]uint64{}
		for _, level := range observation.LevelOutcomes {
			report.Levels[level.Outcome] += level.Count
		}
	default:
		return report, false
	}
	return report, true
}
