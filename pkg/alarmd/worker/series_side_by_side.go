// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// seriesEvaluation is one series of a preflight batch prepared for its
// evaluation: the request, made in the batch's order on the Slot's goroutine,
// and once evaluated (evaluateSideBySide) what the evaluation came to.
type seriesEvaluation struct {
	entry      completedSeries
	request    execution.EvaluationRequest
	stateItems []execution.StatePreflightItem
	loaded     execution.StatePreflightResult
	// incomplete is the inputs' bindings the guard reads as incomplete; a
	// series with any is validated after its marker is set, on the Slot's
	// goroutine (finishSeriesEvaluation).
	incomplete []execution.NamedInputBinding

	evaluated execution.EvaluationResult
	// err is the evaluation's own failure; invalid is a result that failed
	// its validation, checked beside the evaluation when no marker is to be
	// set first.
	err, invalid error
	validated    bool
	took         time.Duration
	// retained is the series' retained size and observation its evaluation
	// line, made beside the evaluation from the job alone (014 next9 3,
	// (ii-a)) when it evaluated - the line only when it validated there too
	// - and said on the Slot's goroutine in the order the series were
	// prepared; sized and observed say which were made.
	retained        uint64
	sized, observed bool
	observation     observability.Observation
}

// mergeResumedSeries merges a series this attempt finds already written at
// this Slot without evaluating it again.
func (stream *streamedExecution) mergeResumedSeries(ctx context.Context, entry completedSeries, view execution.RuntimeStateView) error {
	defer stream.enter(slotPhaseSeries)()
	due := entry.due
	resumed, gapSuperseded, err := resumedSeriesResult(stream.header, due, view, stream.gaps)
	if err != nil {
		return err
	}
	// Its key was loaded, and its witness is held as any loaded key's is,
	// to the landing of the window it is merged into.
	if err := stream.mergeMeasured(ctx, resumed, stream.measureMerge(resumed, 0, loadedKeyHeldBytes)); err != nil {
		return err
	}
	stream.fill.readBeside = append(stream.fill.readBeside, entry.item.Identity)
	stream.noteResumed(due.Identity)
	if gapSuperseded {
		stream.noteSupersededGap(ctx, due.GapIdentity())
	}
	stream.coordinator.observe(ctx, observability.ComponentState, observability.StageMutationCompared,
		stream.request.Operation, time.Now(), observability.ResultSuccess,
		observability.ReasonStateAlreadyAppliedBeforeEvaluation, nil)
	return nil
}

// seriesEvaluationHeader is header as a series of stateItems, of kind, is
// evaluated under at the decision: the effective time facts prepared
// judged again, by legacy, only if they no longer hold at decision, and
// bound. prepared is the facts prepared again, nil when they held - given
// back even when binding them fails, for the caller to keep. It reads and
// writes no Slot: the Slot and an early judgement of a realtime point
// decide a series' effective time by the same code (016 B5 4b).
func seriesEvaluationHeader(ctx context.Context, header execution.InternalExecutionHeader, legacy strategy.EffectiveTimeProvider,
	effective map[execution.ConsumerRef]strategy.EffectiveTimeFact, decision int64, stateItems []execution.StatePreflightItem,
	kind execution.SeriesKind) (execution.InternalExecutionHeader, map[execution.ConsumerRef]strategy.EffectiveTimeFact, error) {
	var prepared map[execution.ConsumerRef]strategy.EffectiveTimeFact
	if !effectiveFactsHoldAt(effective, decision) {
		var err error
		prepared, err = PrepareEffectiveTimeFacts(ctx, header, legacy, decision)
		if err != nil {
			return execution.InternalExecutionHeader{}, nil, fmt.Errorf("alarmd worker: prepare EffectiveTime facts at the decision: %w", err)
		}
		effective = prepared
	}
	evaluationHeader, err := bindAlwaysEffectiveTimeFacts(header, stateItems, effective, kind)
	if err != nil {
		return execution.InternalExecutionHeader{}, prepared, fmt.Errorf("alarmd worker: bind series EffectiveTime facts: %w", err)
	}
	evaluationHeader.DecisionTime = decision
	return evaluationHeader, prepared, nil
}

// seriesRequest is a series' evaluation request: its header, inputs and
// loaded State, the Slot's loaded markers, its host overlay and its
// primary query's named outputs. The Slot and an early judgement of a
// realtime point make it alike (016 B5 4b).
func seriesRequest(header execution.InternalExecutionHeader, inputs []execution.SeriesEvaluationInputRequest,
	loaded execution.StatePreflightResult, gaps execution.GapLoadResult, hostOverlay map[string]json.RawMessage,
	namedOutputs *execution.NamedOutputRecords) execution.EvaluationRequest {
	return execution.EvaluationRequest{Header: header, Inputs: inputs, State: loaded, Gaps: gaps, HostOverlay: hostOverlay,
		NamedOutputs: namedOutputs}
}

// prepareSeriesEvaluation makes one series' request, on the Slot's goroutine
// and in the batch's order: the effective time at the decision, the record
// ids its window reads, and the open alert set. A window the record ids would
// overfill is cut as before, after settle has evaluated and merged every
// series prepared before this one: the cut lands the series before it.
func (stream *streamedExecution) prepareSeriesEvaluation(
	ctx context.Context, entry completedSeries, view execution.RuntimeStateView, settle func() error,
) (*seriesEvaluation, error) {
	defer stream.enter(slotPhaseSeries)()
	due, series, inputs := entry.due, entry.series, entry.inputs
	job := &seriesEvaluation{entry: entry, stateItems: []execution.StatePreflightItem{entry.item},
		loaded: execution.StatePreflightResult{Items: []execution.RuntimeStateView{view}}}
	// The effective time is judged at the decision: the facts prepared when
	// the Slot began are judged again only if a window boundary has passed
	// since, which is when they stop holding.
	decision := stream.coordinator.now().Unix()
	stream.sharedMu.Lock()
	effective := stream.effective
	stream.sharedMu.Unlock()
	evaluationHeader, prepared, err := seriesEvaluationHeader(ctx, stream.header, stream.coordinator.ports.EffectiveTime, effective,
		decision, job.stateItems, entry.kind())
	if prepared != nil {
		stream.addShared(func() { stream.effective = prepared })
	}
	if err != nil {
		return nil, err
	}
	// The window that evaluates the series is the one that reads its ids:
	// derived here, once a point, and gone when the window lands. A cut
	// needs every series before this one merged, and this one's Plan in
	// progress.
	if stream.recordIDsWouldCut(inputs) {
		if err := settle(); err != nil {
			return nil, err
		}
		stream.beginEvaluating(due.Identity)
	}
	if err := stream.materializeRecordIDs(ctx, entry.position, inputs); err != nil {
		return nil, err
	}
	job.request = seriesRequest(evaluationHeader, inputs, job.loaded, stream.gaps, stream.hostOverlays[due.Identity][series],
		primaryNamedOutputs(stream.namedOutputs, inputs))
	// The constructor requires the port; the guard is for tests that build
	// the struct.
	if openAlerts := stream.coordinator.ports.OpenAlerts; openAlerts != nil {
		job.request.OpenAlerts = openAlerts
		job.request.AbsenceHeld = stream.absenceHeld[due.Identity]
		if entry.closing {
			job.request.OpenAlerts = oneTimeClose{}
		} else if port, ok := openAlerts.(priorOpenings); ok && entry.kind() == execution.SeriesKindReal &&
			due.CompiledPlan != nil && due.CompiledPlan.Realtime() != nil && due.CompiledPlan.Levels().Len() == 1 && port.Linked() {
			if priorHigh(view) {
				job.request.OpenAlerts = &priorGate{port: port, ctx: ctx, prior: view.History[len(view.History)-1].SourceTime}
			} else if _, split := alertWindow(stream.request.Contract.Slot, due); split && stream.coordinator.ports.AlertWindows != nil {
				// A different spelling of this identity can be the only
				// series that crossed. Ask only for real recovery candidates.
				for _, input := range inputs {
					if low, ok := lastPrimaryPoint(input.Inputs); ok {
						job.request.OpenAlerts = &priorGate{port: port, ctx: ctx, prior: low, peerOnly: true}
						break
					}
				}
			} else if !due.Shard.IsZero() && (stream.supplement != nil || stream.request.Operation == execution.OperationReplay) {
				// A second low must not close an episode opened by a
				// later, locally acknowledged high on another piece.
				for _, input := range inputs {
					if low, ok := lastPrimaryPoint(input.Inputs); ok {
						job.request.OpenAlerts = &priorGate{port: port, ctx: ctx, prior: low, vetoOnly: true}
						break
					}
				}
			}
		}
	}
	for _, input := range inputs {
		for _, binding := range input.Inputs {
			// The same predicate the fold reads, so the marker proposed here
			// covers exactly the Levels whose outcomes will name its reason.
			if execution.InputIncompleteForGuard(binding) {
				job.incomplete = append(job.incomplete, binding)
			}
		}
	}
	return job, nil
}

// evaluateSideBySide evaluates the prepared series on up to GOMAXPROCS
// goroutines, then finishes and merges each in the order they were prepared.
// An evaluation reads only its request: the Evaluator already runs for many
// Slots at once, the open alert set is a lookup in memory, and the stage
// marker is atomic. What a series' result does to the Slot - the marker its
// incomplete inputs set, the observation, the merge and the window it may
// cut - happens here, one series after another, as it did when each series
// was evaluated alone: the windows, the events and the State come out the
// same. The first series that fails ends the batch, as before; the results
// after it are not merged.
func (stream *streamedExecution) evaluateSideBySide(ctx context.Context, jobs []*seriesEvaluation) error {
	if len(jobs) == 0 {
		return nil
	}
	leave := stream.enter(slotPhaseEvaluate)
	execution.MarkStage(ctx, execution.SlotStageEvaluate)
	evaluator := stream.coordinator.ports.Evaluator
	// The Plans' series counts the evaluation lines carry, read here: the
	// first read of a Plan's fills the stream's cache, and the lines made
	// beside the evaluations only read it.
	for _, job := range jobs {
		stream.planSeriesMatched(job.entry.due)
	}
	evaluate := func(job *seriesEvaluation) {
		started := time.Now()
		job.evaluated, job.err = evaluator.Evaluate(ctx, job.request)
		if job.err == nil {
			// Its retained size reads its own State alone.
			if retained, err := evaluationRetainedSize(job.loaded, execution.EvaluationResult{}); err == nil {
				job.retained, job.sized = retained, true
			}
		}
		if job.err == nil && len(job.incomplete) == 0 {
			job.invalid, job.validated = job.evaluated.Validate(job.request), true
			if job.invalid == nil {
				// Its line reads the job, its Plan and what the stream froze
				// for the Slot; it is said, or not, in finishSeriesEvaluation.
				job.observation, job.observed = stream.evaluationObservation(started, job.entry.due, job.entry.series,
					job.request.Inputs, job.evaluated)
			}
		}
		job.took = time.Since(started)
	}
	// No floor on the batch: the fan-out costs a few microseconds a batch
	// (BenchmarkSideBySideFanOut), a series' evaluation about 139 on the
	// slowest node measured (decision-020 throughput design 3.1), so even a
	// batch of two gains from a second core.
	if recovered := stream.evaluatePool().sideBySide(len(jobs), func(index int) { evaluate(jobs[index]) }); recovered != nil {
		// A panic in an evaluation is raised again on the Slot's goroutine,
		// as an evaluation's panic always was: the process ends, and the
		// value prints the evaluation's stack.
		leave()
		panic(*recovered)
	}
	priorErr := confirmPrior(ctx, jobs, evaluate, stream.coordinator.ports.AlertWindows, stream.request.Contract.Slot)
	leave()
	if priorErr != nil {
		return priorErr
	}
	for _, job := range jobs {
		if err := stream.finishSeriesEvaluation(ctx, job); err != nil {
			return err
		}
	}
	return nil
}

// finishSeriesEvaluation is what follows one series' evaluation, on the
// Slot's goroutine: the marker its incomplete inputs set, the validation,
// the observation and the merge.
func (stream *streamedExecution) finishSeriesEvaluation(ctx context.Context, job *seriesEvaluation) error {
	defer stream.enter(slotPhaseSeries)()
	due, series, inputs := job.entry.due, job.entry.series, job.request.Inputs
	stream.beginEvaluating(due.Identity)
	// Its own time, not the time it waited for the others.
	started := time.Now().Add(-job.took)
	if job.err != nil {
		stream.observeEvaluationFailure(ctx, started, due, job.err)
		return wrapEvaluationError(codeEvaluationFailed, fmt.Errorf("alarmd worker: evaluate series: %w", job.err))
	}
	evaluated := job.evaluated
	if len(job.incomplete) != 0 {
		if len(evaluated.Plans) != 1 || evaluated.Plans[0].Plan != due.Identity {
			return errors.New("alarmd worker: incomplete named input produced an invalid Plan result")
		}
		mutation, mutationErr := stream.completionGapMutationFor(due, job.incomplete)
		if mutationErr != nil {
			return mutationErr
		}
		evaluated.Plans[0].GuardBeforeEvents = []execution.PlanGapMutation{mutation}
		evaluated.Plans[0].GuardAfterState = nil
	}
	invalid := job.invalid
	if !job.validated {
		invalid = evaluated.Validate(job.request)
	}
	if invalid != nil {
		stream.observeEvaluationFailure(ctx, started, due, invalid)
		return wrapEvaluationError(codeEvaluationResultInvalid, fmt.Errorf("alarmd worker: invalid series evaluation: %w", invalid))
	}
	if job.observed {
		stream.sayEvaluation(ctx, due, job.observation)
	} else {
		stream.observeEvaluationCompleted(ctx, started, due, series, inputs, evaluated)
	}
	retained := job.retained
	if !job.sized {
		var err error
		if retained, err = evaluationRetainedSize(job.loaded, execution.EvaluationResult{}); err != nil {
			return fmt.Errorf("alarmd worker: measure evaluated retention: %w", err)
		}
	}
	if stream.supplement != nil {
		stream.noteSupplementEvaluated(due, series, inputs, &evaluated)
	}
	return stream.mergeEvaluatedSeries(ctx, job.entry.position, evaluated, retained, job.loaded.Items, job.stateItems)
}

// sideBySidePanic is a panic one of sideBySide's goroutines raised, with the
// stack it was raised on: raised again on the Slot's goroutine, the value
// prints both, so the line that panicked can still be read.
type sideBySidePanic struct {
	value any
	stack []byte
}

func (recovered *sideBySidePanic) Error() string {
	return fmt.Sprintf("%v\n\ngoroutine of the side-by-side evaluation:\n%s", recovered.value, recovered.stack)
}

// evaluatePool is the goroutines a Slot evaluates its series side by side on
// (014 next9 4): GOMAXPROCS of them for the whole Slot, started at its first
// batch and ended with it (releaseProvisional), in place of as many started
// for each batch. One stream of series uses them as each batch did; the pool
// is what several streams of one Slot would share.
type evaluatePool struct {
	workers int
	jobs    chan func()
	ended   sync.Once
}

// evaluatePool is the Slot's pool, started on first use.
func (stream *streamedExecution) evaluatePool() *evaluatePool {
	stream.poolMu.Lock()
	defer stream.poolMu.Unlock()
	if stream.evaluating == nil {
		pool := &evaluatePool{workers: runtime.GOMAXPROCS(0), jobs: make(chan func())}
		if pool.workers > 1 {
			for range pool.workers {
				go func() {
					for job := range pool.jobs {
						job()
					}
				}()
			}
		}
		stream.evaluating = pool
	}
	return stream.evaluating
}

// end lets the pool's goroutines go once the Slot no longer evaluates.
func (pool *evaluatePool) end() {
	if pool != nil {
		pool.ended.Do(func() { close(pool.jobs) })
	}
}

// sideBySide runs do for every index below n on up to the pool's workers, or
// on this goroutine for a single worker, and returns the first panic one
// raised - a *sideBySidePanic with the stack it was raised on - after which
// no index is started. It returns once every do has returned.
func (pool *evaluatePool) sideBySide(n int, do func(index int)) *any {
	return sideBySideOn(n, pool.workers, func(run func()) { pool.jobs <- run }, do)
}

// sideBySide runs do for every index below n on up to workers goroutines of
// its own, as evaluatePool.sideBySide does on the pool's.
func sideBySide(n, workers int, do func(index int)) *any {
	return sideBySideOn(n, workers, func(run func()) { go run() }, do)
}

func sideBySideOn(n, workers int, start func(func()), do func(index int)) *any {
	workers = min(workers, n)
	if workers <= 1 {
		for index := range n {
			do(index)
		}
		return nil
	}
	var next atomic.Int64
	var wait sync.WaitGroup
	var panicked atomic.Pointer[any]
	for range workers {
		wait.Add(1)
		start(func() {
			defer wait.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					var wrapped any = &sideBySidePanic{value: recovered, stack: debug.Stack()}
					panicked.CompareAndSwap(nil, &wrapped)
				}
			}()
			for index := next.Add(1) - 1; index < int64(n) && panicked.Load() == nil; index = next.Add(1) - 1 {
				do(int(index))
			}
		})
	}
	wait.Wait()
	return panicked.Load()
}
