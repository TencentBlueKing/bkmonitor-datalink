package worker

import (
	"context"
	"errors"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

func (stream *streamedExecution) retainTargets(ctx context.Context, count int, targets any) error {
	return stream.retainTargetBytes(ctx, count, retainedObjectBytes(targets))
}

func (stream *streamedExecution) retainTargetBytes(ctx context.Context, count int, size uint64) error {
	if uint64(count) > stream.coordinator.slotBudget().MaxGapMutations {
		err := &provisionalBudgetExceededError{budget: observability.CapacityBudgetGapMutations}
		stream.coordinator.observeCapacityRejection(ctx, stream.request.Operation, err.budget, err)
		return err
	}
	// Covers target copies, the selected-Plan index and mutation lookup tables.
	// No Dataset or compiled Plan graph is passed into this measurement.
	retained := 4 * size
	if err := stream.reserveProvisionalAt(ctx, 0, retained, stream.reservationPhase("normal_gap"), retainPhaseGap); err != nil {
		return err
	}
	stream.retainedCharged(retainPhaseGap, retained)
	return nil
}

func (stream *streamedExecution) loadGapFacts(ctx context.Context, request execution.GapLoadRequest) (execution.GapLoadResult, error) {
	if err := stream.loadGapFactsInto(ctx, request, &stream.gaps); err != nil {
		return execution.GapLoadResult{}, err
	}
	return stream.gaps, nil
}

// loadSourceGapFacts reads the markers of a piece's sources (takeUpPieceGaps),
// each charged as a marker the Slot read and kept apart from the Slot's own.
func (stream *streamedExecution) loadSourceGapFacts(ctx context.Context, request execution.GapLoadRequest) (execution.GapLoadResult, error) {
	var sources execution.GapLoadResult
	if err := stream.loadGapFactsInto(ctx, request, &sources); err != nil {
		return execution.GapLoadResult{}, err
	}
	return sources, nil
}

// loadGapFactsInto reads request's markers into into, each reserved and
// charged against the Slot's budget, and validates into against request.
func (stream *streamedExecution) loadGapFactsInto(ctx context.Context, request execution.GapLoadRequest, into *execution.GapLoadResult) error {
	err := stream.coordinator.ports.GapGuard.LoadGapsInto(ctx, request, func(snapshot execution.GapGuardSnapshot) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Only one decoded value exists outside the shared retained budget.
		// The Store bounds that value and emits before reading the next key.
		retained := 2 * retainedObjectBytes(snapshot)
		reservations := &stream.coordinator.reservations
		var err error
		for yielded := true; yielded; {
			reservations.mu.Lock()
			yielded = false
			if reservations.gapFacts >= stream.coordinator.budget.MaxGapMutations {
				err = budgetRejection(observability.CapacityBudgetGapMutations, stream.reservationPhase("normal_gap"), reservations.gapFacts, 1, stream.coordinator.budget.MaxGapMutations, stream.ownReservation(stream.gapFacts), stream.ownBudgetUsage(stream.coordinator.budget))
			} else if err = stream.coordinator.judgeRetainedLocked(stream, retained, stream.reservationPhase("normal_gap")); err == nil {
				reservations.gapFacts++
				reservations.retainedBytes += retained
				stream.coordinator.noteRetainedHighLocked()
				stream.chargeRetained(retainPhaseGap, retained)
			}
			reservations.mu.Unlock()
			// A refusal the read ahead may stand behind is judged again once
			// it has yielded.
			if err != nil {
				yielded = stream.yieldReadAhead(stream.reservationPhase("normal_gap"))
			}
		}
		if err != nil {
			var exceeded *provisionalBudgetExceededError
			if errors.As(err, &exceeded) {
				stream.coordinator.observeCapacityRejection(ctx, stream.request.Operation, exceeded.budget, err)
			}
			return err
		}
		stream.gapFacts++
		stream.retainedCharged(retainPhaseGap, retained)
		into.Items = append(into.Items, snapshot)
		return nil
	})
	if err != nil {
		return err
	}
	return execution.ValidateGapLoad(request, *into)
}

func (stream *streamedExecution) retainGapMutation(ctx context.Context, mutation execution.PlanGapMutation) error {
	retained := 2 * retainedObjectBytes(mutation)
	delta := effectCounts{gaps: 1}
	if err := stream.coordinator.acquireEffects(delta, stream, stream.reservationPhase("normal_gap"), retainedCharges{retainPhaseGap: retained}); err != nil {
		var exceeded *provisionalBudgetExceededError
		if errors.As(err, &exceeded) {
			stream.coordinator.observeCapacityRejection(ctx, stream.request.Operation, exceeded.budget, err)
		}
		return err
	}
	stream.addEffects(delta)
	stream.retainedCharged(retainPhaseGap, retained)
	return nil
}

// observeGapProgress reports how far every marker this round read has got
// toward releasing, at the moment it was read.
//
// Reported off the load rather than anywhere later because the load is where
// the marker is: a round that goes on to fail for some other reason has still
// stood under the guard, and a guard holding a strategy down is a fact about
// that strategy whether or not the round that found it finished.
//
// Every scope of every snapshot, with no check on the snapshot's status. That
// is not an oversight and it is not the same as trusting an unreadable marker:
// the store gives a snapshot scopes only when it decoded one and
// ValidateGapLoad accepted it, and every other outcome -- missing, cleared to
// a tombstone, unreadable, refused -- arrives with none. So a Plan with no
// marker and a cleared one both report nothing, which is the right silence:
// there is no guard to be making progress. A status check here would read as a
// rule about which markers are reported while never being able to exclude one.
//
// What is not silent is a held scope on a round that read it, every round,
// whether or not the numbers moved.
//
// Reported under the state component, beside the gap load and the gap commit.
// It was evaluation, which is where the guard has its effect but not where it
// lives: a reader looking for what a guard is doing filters by component, and
// finds gap_loaded and gap_guard_committed under state with this one missing
// from between them.
func (stream *streamedExecution) observeGapProgress(ctx context.Context) {
	for _, snapshot := range stream.gaps.Items {
		stream.observeSnapshotProgress(ctx, snapshot)
	}
}

func (stream *streamedExecution) observeSnapshotProgress(ctx context.Context, snapshot execution.GapGuardSnapshot) {
	for _, scope := range snapshot.Scopes {
		name := "plan"
		if scope.Scope.HasLevel {
			name = strconv.FormatUint(uint64(scope.Scope.LevelID), 10)
		}
		stream.coordinator.emitObservation(ctx, observability.Observation{
			Component: observability.ComponentState, Stage: observability.StageGapGuardProgress,
			Operation: observability.Operation(stream.request.Operation),
			Result:    observability.ResultSuccess,
			Trace: observability.TraceFields{
				StrategyID: snapshot.Identity.Plan.StrategyID,
				BusinessID: snapshot.Identity.Plan.BusinessID,
			},
			GapProgress: &observability.GapProgressFacts{
				Scope: name, Status: string(scope.Status), Reason: string(scope.ReasonCode),
				Required: scope.RequiredFullSlots, Observed: scope.ObservedFullSlots,
				Progress: contract.GapScopeProgress(scope.ObservedFullSlots, scope.RequiredFullSlots),
			},
		})
	}
}
